package jupiter_execution

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/solana_balance"
)

func TestPostgresKeepsUnknownAttemptAcrossConcurrentReplayAndRestart(t *testing.T) {
	dsn := prepareTestDatabase(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	store, err := OpenPostgres(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	wallet := solana.NewWallet()
	expectation := testSettlementExpectation("")
	encoded := signedTestTransaction(t, wallet, &expectation)
	transaction, err := jupiter.ValidateSignedSwap(encoded, wallet.PublicKey().String())
	if err != nil {
		t.Fatal(err)
	}
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	expectation.SignedTransactionSHA256 = transaction.SHA256
	approval := Approval{
		SchemaVersion: "2", Network: "solana-mainnet", Owner: wallet.PublicKey().String(), IntentID: intentID,
		ReservationID: reservationID, PolicySHA256: strings.Repeat("1", 64),
		SignedTransactionSHA256: transaction.SHA256, ProviderRequestID: "example-request",
		LastValidBlockHeight: "312345678", ExpiresAt: time.Now().UTC().Add(time.Minute), Settlement: &expectation,
	}
	req := signedApproval(t, key, approval)
	req.SignedTransaction = encoded
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	provider := executeFunc(func(ctx context.Context, signed jupiter.SignedTransaction, requestID, height string) jupiter.ExecuteObservation {
		if calls.Add(1) != 1 || signed.Signature != transaction.Signature || requestID != approval.ProviderRequestID || height != approval.LastValidBlockHeight {
			t.Error("unexpected provider submission")
			return jupiter.ExecuteObservation{Status: "unknown"}
		}
		close(entered)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return jupiter.ExecuteObservation{Status: "unknown", Code: new(-1001)}
	})
	preflightEntered, preflightRelease := make(chan struct{}, 2), make(chan struct{})
	rpc := &stubChain{preflight: func(ctx context.Context) error {
		select {
		case preflightEntered <- struct{}{}:
		case <-preflightRelease:
		case <-ctx.Done():
			return ctx.Err()
		}
		select {
		case <-preflightRelease:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}}
	service := Service{owner: approval.Owner, policyHash: approval.PolicySHA256, key: pub, journal: store, provider: provider, chain: rpc}
	legacy := approval
	legacy.SchemaVersion, legacy.Settlement = "1", nil
	legacyRequest := signedApproval(t, key, legacy)
	legacyRequest.SignedTransaction = encoded
	if _, err := service.Submit(ctx, legacyRequest); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("legacy approval started a new submission: %v", err)
	}
	wrongAccount := approval
	wrongAccountTerms := expectation
	wrongAccountTerms.OutputAccount = wallet.PublicKey().String()
	wrongAccount.Settlement = &wrongAccountTerms
	invalid := signedApproval(t, key, wrongAccount)
	invalid.SignedTransaction = encoded
	if _, err := service.Submit(ctx, invalid); !errors.Is(err, ErrInvalid) || len(preflightEntered) != 0 {
		t.Fatalf("incompatible account reached preflight: %v", err)
	}
	expired := approval
	expired.ExpiresAt = time.Now().UTC().Add(-time.Second)
	invalid = signedApproval(t, key, expired)
	invalid.SignedTransaction = encoded
	if _, err := service.Submit(ctx, invalid); !errors.Is(err, ErrExpired) {
		t.Fatalf("expired approval reached submission: %v", err)
	}
	wrongPayload := approval
	wrongPayload.SignedTransactionSHA256 = strings.Repeat("3", 64)
	wrongTerms := expectation
	wrongTerms.SignedTransactionSHA256 = wrongPayload.SignedTransactionSHA256
	wrongPayload.Settlement = &wrongTerms
	invalid = signedApproval(t, key, wrongPayload)
	invalid.SignedTransaction = encoded
	if _, err := service.Submit(ctx, invalid); !errors.Is(err, ErrUnauthorized) || calls.Load() != 0 {
		t.Fatalf("altered transaction binding reached submission: %v", err)
	}
	type outcome struct {
		receipt Receipt
		err     error
	}
	results := make(chan outcome, 2)
	for range 2 {
		go func() {
			got, err := service.Submit(ctx, req)
			results <- outcome{got, err}
		}()
	}
	for range 2 {
		select {
		case <-preflightEntered:
		case early := <-results:
			t.Fatalf("submit ended before concurrent claims: %+v", early)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	close(preflightRelease)
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case duplicate := <-results:
		if duplicate.err != nil || duplicate.receipt.ProviderStatus != "unknown" ||
			duplicate.receipt.Signature != transaction.Signature || duplicate.receipt.ProviderCode != nil {
			t.Fatalf("durable claim not visible during send: %+v", duplicate)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	changed := approval
	changed.ProviderRequestID = "different-request"
	conflict := signedApproval(t, key, changed)
	conflict.SignedTransaction = encoded
	if _, err := service.Submit(ctx, conflict); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed approval was accepted: %v", err)
	}
	changed = approval
	changed.IntentID = "8264245a-4f43-4e3c-8ed7-9cb4f3ee3aca"
	conflict = signedApproval(t, key, changed)
	conflict.SignedTransaction = encoded
	if _, err := service.Submit(ctx, conflict); !errors.Is(err, ErrConflict) {
		t.Fatalf("transaction claimed for a second intent: %v", err)
	}
	close(release)
	first := <-results
	if first.err != nil || first.receipt.ProviderStatus != "unknown" || first.receipt.ProviderCode == nil || *first.receipt.ProviderCode != -1001 {
		t.Fatalf("transport uncertainty was not retained: %+v", first)
	}
	reopened, err := OpenPostgres(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	service.journal = reopened
	replay, err := service.Submit(ctx, req)
	if err != nil || replay.ProviderStatus != "unknown" || replay.ProviderObservedAt == nil || calls.Load() != 1 {
		t.Fatalf("restart lost attempt or re-sent it: %+v / %v", replay, err)
	}
	receipt, err := service.Receipt(ctx, intentID)
	if err != nil || receipt.ChainStatus == nil || receipt.ChainStatus.State != "finalized_success" ||
		receipt.ProviderStatus != "unknown" || rpc.invalidations.Load() != 3 {
		t.Fatalf("chain observation did not reconcile uncertainty: %+v / %v", receipt, err)
	}
	if _, err := service.Settlement(ctx, intentID); !errors.Is(err, solana_balance.ErrSettlementPending) {
		t.Fatalf("pending evidence produced a settlement: %v", err)
	}
	proof := solana_balance.Settlement{
		Signature: transaction.Signature, SignedTransactionSHA256: transaction.SHA256,
		TransactionSlot: 100, ContextSlot: 120, InputAmount: expectation.InputAmount, OutputAmount: "103",
		FeeLamports: "5000", ObservedAt: time.Now().UTC(),
	}
	rpc.settlement = func(signature string, expected solana_balance.SettlementExpectation) (solana_balance.Settlement, error) {
		if signature != transaction.Signature || expected != expectation {
			t.Fatalf("settlement expectation lost after restart: %+v", expected)
		}
		return proof, nil
	}
	settled, err := service.Settlement(ctx, intentID)
	if err != nil || settled != proof {
		t.Fatalf("verified settlement was not recorded: %+v / %v", settled, err)
	}
	rpc.settlement = nil
	service.journal = store
	settled, err = service.Settlement(ctx, intentID)
	if err != nil || settled != proof || calls.Load() != 1 {
		t.Fatalf("durable settlement was not replayed: %+v / %v", settled, err)
	}
	claimed, err := store.lookup(ctx, approval.Owner, intentID)
	if err != nil {
		t.Fatal(err)
	}
	proof.OutputAmount = "104"
	if _, err := store.saveSettlement(ctx, claimed, proof); !errors.Is(err, solana_balance.ErrSettlementMismatch) {
		t.Fatalf("conflicting finalized proof rewrote settlement: %v", err)
	}
}

func TestPostgresReplaysLegacyAttemptWithoutSettlement(t *testing.T) {
	store, err := OpenPostgres(t.Context(), prepareTestDatabase(t))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	wallet := solana.NewWallet()
	encoded := signedTestTransaction(t, wallet, nil)
	transaction, err := jupiter.ValidateSignedSwap(encoded, wallet.PublicKey().String())
	if err != nil {
		t.Fatal(err)
	}
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	approval := Approval{
		SchemaVersion: "1", Network: "solana-mainnet", Owner: wallet.PublicKey().String(),
		IntentID: intentID, ReservationID: reservationID, PolicySHA256: strings.Repeat("1", 64),
		SignedTransactionSHA256: transaction.SHA256, ProviderRequestID: "legacy-request",
		LastValidBlockHeight: "312345678", ExpiresAt: time.Now().UTC().Add(-time.Minute),
	}
	request := signedApproval(t, key, approval)
	request.SignedTransaction = encoded
	_, hash, err := validateApproval(request, pub, approval.Owner, approval.PolicySHA256)
	if err != nil {
		t.Fatal(err)
	}
	receipt := Receipt{
		Owner: approval.Owner, IntentID: approval.IntentID, ReservationID: approval.ReservationID,
		ProviderRequestID: approval.ProviderRequestID, Signature: transaction.Signature, ProviderStatus: "unknown",
		LastValidBlockHeight: approval.LastValidBlockHeight, ClaimedAt: approval.ExpiresAt.Add(-time.Minute),
	}
	// Seed a row with exactly the pre-migration columns.
	if _, err := store.pool.Exec(t.Context(), `INSERT INTO jupiter_execution_attempts
		(owner, intent_id, reservation_id, provider_request_id, signature, approval_hash, last_valid_block_height, provider_status, claimed_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		receipt.Owner, receipt.IntentID, receipt.ReservationID, receipt.ProviderRequestID, receipt.Signature,
		hash, receipt.LastValidBlockHeight, receipt.ProviderStatus, receipt.ClaimedAt); err != nil {
		t.Fatalf("seed legacy attempt: %v", err)
	}
	service := Service{owner: approval.Owner, policyHash: approval.PolicySHA256, key: pub, journal: store}
	replayed, err := service.Submit(t.Context(), request)
	if err != nil || replayed.Signature != transaction.Signature || replayed.ProviderStatus != "unknown" {
		t.Fatalf("legacy replay did not recover its receipt: %+v, %v", replayed, err)
	}
	if _, err := service.Settlement(t.Context(), approval.IntentID); !errors.Is(err, ErrUnverifiable) {
		t.Fatalf("legacy attempt returned settlement: %v", err)
	}
}

func TestPostgresRejectsMissingSignatureUniqueness(t *testing.T) {
	dsn := prepareTestDatabase(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal("test PostgreSQL unavailable")
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, "ALTER TABLE jupiter_execution_attempts DROP CONSTRAINT jupiter_execution_attempts_signature_key"); err != nil {
		t.Fatal(err)
	}
	store, err := OpenPostgres(ctx, dsn)
	if store != nil {
		store.Close()
	}
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("journal accepted without unique signature constraint: %v", err)
	}
}

func prepareTestDatabase(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("TRADINGBOT_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TRADINGBOT_TEST_DATABASE_URL is required for PostgreSQL integration")
	}
	uri, err := url.Parse(dsn)
	if err != nil {
		t.Fatal("invalid test database URL")
	}
	var nonce [8]byte
	_, _ = rand.Read(nonce[:])
	schema := "jupiter_test_" + hex.EncodeToString(nonce[:])
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	db, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal("test PostgreSQL unavailable")
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := db.Exec(cleanup, "DROP SCHEMA "+schema+" CASCADE")
		if err != nil {
			t.Error("failed to remove isolated test schema")
		}
		_ = db.Close(cleanup)
	})
	for _, statement := range []string{"CREATE SCHEMA " + schema, "SET search_path TO " + schema} {
		if _, err := db.Exec(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{"001_attempts.sql", "002_settlement.sql"} {
		migration, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(ctx, string(migration)); err != nil {
			t.Fatal(err)
		}
	}
	query := uri.Query()
	query.Set("search_path", schema)
	uri.RawQuery = query.Encode()
	return uri.String()
}

func signedTestTransaction(t *testing.T, wallet *solana.Wallet, expectation *solana_balance.SettlementExpectation) string {
	t.Helper()
	var accounts []*solana.AccountMeta
	if expectation != nil {
		for _, term := range []struct {
			mint    string
			account *string
		}{{expectation.InputMint, &expectation.InputAccount}, {expectation.OutputMint, &expectation.OutputAccount}} {
			account, _, err := solana.FindAssociatedTokenAddress(wallet.PublicKey(), solana.MustPublicKeyFromBase58(term.mint))
			if err != nil {
				t.Fatal(err)
			}
			*term.account = account.String()
			accounts = append(accounts, solana.Meta(account).WRITE())
		}
	}
	instruction := solana.NewInstruction(solana.SystemProgramID, accounts, []byte{1, 2, 3, 4})
	tx, err := solana.NewTransaction([]solana.Instruction{instruction}, solana.Hash{1}, solana.TransactionPayer(wallet.PublicKey()))
	if err != nil {
		t.Fatal(err)
	}
	tx.Message.SetVersion(solana.MessageVersionV0)
	_, err = tx.Sign(func(key solana.PublicKey) *solana.PrivateKey {
		if key == wallet.PublicKey() {
			return &wallet.PrivateKey
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := tx.ToBase64()
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

type executeFunc func(context.Context, jupiter.SignedTransaction, string, string) jupiter.ExecuteObservation

func (execute executeFunc) Execute(ctx context.Context, signed jupiter.SignedTransaction, requestID, height string) jupiter.ExecuteObservation {
	return execute(ctx, signed, requestID, height)
}

type stubChain struct {
	invalidations atomic.Int32
	preflight     func(context.Context) error
	settlement    func(string, solana_balance.SettlementExpectation) (solana_balance.Settlement, error)
}

func (chain *stubChain) CheckSubmission(ctx context.Context, _ string, _ uint64) error {
	return chain.preflight(ctx)
}

func (chain *stubChain) TransactionStatus(_ context.Context, signature string) (solana_balance.TransactionStatus, error) {
	return solana_balance.TransactionStatus{State: "finalized_success", Signature: signature}, nil
}

func (chain *stubChain) ObserveSettlement(_ context.Context, signature string, expected solana_balance.SettlementExpectation) (solana_balance.Settlement, error) {
	if chain.settlement == nil {
		return solana_balance.Settlement{}, solana_balance.ErrSettlementPending
	}
	return chain.settlement(signature, expected)
}

func (chain *stubChain) Invalidate() { chain.invalidations.Add(1) }
