package jupiter_signing

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/venue-quotes/internal/jupiter_verify"
	"tradingbot/venue-quotes/internal/solana_balance"
)

func TestPostgresReservations(t *testing.T) {
	ctx := t.Context()
	owner := solana.NewWallet().PublicKey()
	inputMint := solana.NewWallet().PublicKey()
	outputMint := solana.NewWallet().PublicKey()
	input, _, err := solana.FindAssociatedTokenAddress(owner, inputMint)
	if err != nil {
		t.Fatal(err)
	}
	output, _, err := solana.FindAssociatedTokenAddress(owner, outputMint)
	if err != nil {
		t.Fatal(err)
	}
	dsn := reservationTestDatabase(t)
	store, err := OpenPostgresReservations(ctx, dsn, owner.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	reservation := Reservation{
		IntentID: "6d917fb2-445f-4f54-8f1b-eb56cf138251", ReservationID: "df9303c1-e102-4dab-b860-f44342227f48",
		PolicySHA256: strings.Repeat("a", 64), CandidateSHA256: strings.Repeat("b", 64),
		Route: jupiter_verify.RoutePolicy{
			Owner: owner.String(), InputMint: inputMint.String(), OutputMint: outputMint.String(),
			InputDecimals: 6, OutputDecimals: 9, InputAmount: "61", MinimumOutputAmount: "1", MaximumFeeLamports: "70",
			AccountKeys: []string{owner.String(), input.String(), output.String()}, InstructionAccounts: []uint16{0, 0, 1, 2},
			ExpiresAt: time.Now().Add(time.Minute),
		},
	}
	second := reservation
	second.IntentID = "20c923af-4a2d-4c5d-8a46-7e773d0219dc"
	second.ReservationID = "eca7ca4c-d7cb-475b-84ff-917593df891c"
	if err := store.ReserveSwap(ctx, reservation, 99); err == nil {
		t.Fatal("reservation opened before snapshot import")
	}
	now := time.Now()
	snapshot := solana_balance.Snapshot{
		SchemaVersion: "1", Network: "solana-mainnet", Owner: owner.String(), Commitment: "finalized",
		RequestedAt: now, ObservedAt: now, ExpiresAt: now.Add(time.Minute),
		Native: solana_balance.NativeSnapshot{Slot: 101, AmountLamports: "100"},
		TokenPrograms: []solana_balance.TokenProgramSnapshot{
			{ProgramID: solana.TokenProgramID.String(), Slot: 100, Accounts: []solana_balance.TokenAccount{
				{Address: input.String(), Mint: inputMint.String(), AmountRaw: "100", Decimals: 6, State: "initialized"},
				{Address: output.String(), Mint: outputMint.String(), AmountRaw: "100", Decimals: 9, State: "initialized"},
			}},
			{ProgramID: solana.Token2022ProgramID.String(), Slot: 99, Accounts: []solana_balance.TokenAccount{}},
		},
	}
	incomplete := snapshot
	incomplete.TokenPrograms = incomplete.TokenPrograms[:1]
	if err := store.ImportWalletSnapshot(ctx, incomplete); err == nil {
		t.Fatal("accepted incomplete token program snapshot")
	}
	future := snapshot
	future.ObservedAt = now.Add(30 * time.Second)
	if err := store.ImportWalletSnapshot(ctx, future); err == nil {
		t.Fatal("accepted a snapshot from the future")
	}
	if !reservationSnapshotFresh(snapshot, now.Add(-time.Second), 99) {
		t.Fatal("database clock trailing account writer rejected a recent observation")
	}
	if err := store.ImportWalletSnapshot(ctx, snapshot); err != nil {
		t.Fatal(err)
	}
	if err := store.ReserveSwap(ctx, reservation, 100); err == nil {
		t.Fatal("ignored lagging finalized Token-2022 slot")
	}
	wrongSource := reservation
	wrongSource.Route.AccountKeys = []string{owner.String(), output.String(), input.String()}
	if err := store.ReserveSwap(ctx, wrongSource, 99); err == nil {
		t.Fatal("reserved for a different source account")
	}
	var other [2]Reservation
	other[0], other[1] = reservation, second
	start := make(chan struct{})
	result := make(chan Reservation, 2)
	for _, candidate := range other {
		go func(candidate Reservation) {
			<-start
			if store.ReserveSwap(ctx, candidate, 99) == nil {
				result <- candidate
				return
			}
			result <- Reservation{}
		}(candidate)
	}
	close(start)
	first, failed := <-result, <-result
	if first.IntentID == "" {
		first, failed = failed, first
	}
	if first.IntentID == "" || failed.IntentID != "" {
		t.Fatal("concurrent reservations must have exactly one winner")
	}
	if err := store.ReserveSwap(ctx, first, 99); err != nil {
		t.Fatal("exact retry", err)
	}
	conflict := first
	conflict.CandidateSHA256 = strings.Repeat("d", 64)
	if err := store.ReserveSwap(ctx, conflict, 99); err == nil {
		t.Fatal("accepted changed reservation binding")
	}
	active, err := store.ActiveSwap(ctx, first.IntentID, first.ReservationID)
	if err != nil || active.CandidateSHA256 != first.CandidateSHA256 {
		t.Fatalf("read active reservation: %v", err)
	}
	regressed := snapshot
	regressed.ObservedAt = time.Now()
	regressed.Native.Slot--
	if err := store.ImportWalletSnapshot(ctx, regressed); err == nil {
		t.Fatal("accepted regressing finalized SOL slot")
	}
	regressed.Native.Slot++
	regressed.Native.AmountLamports = "99"
	if err := store.ImportWalletSnapshot(ctx, regressed); err == nil {
		t.Fatal("accepted changed SOL at the same finalized slot")
	}
	binding := SignedBinding{SignedTransactionSHA256: strings.Repeat("c", 64),
		Signature: (solana.Signature{1}).String(), LastValidBlockHeight: "320000", ApprovalExpiresAt: first.Route.ExpiresAt}
	if err := store.FenceSignedSwap(ctx, active, binding); err != nil {
		t.Fatal(err)
	}
	if err := store.FenceSignedSwap(ctx, active, binding); err != nil {
		t.Fatal("exact fence retry", err)
	}
	badBinding := binding
	badBinding.LastValidBlockHeight = "320001"
	if err := store.FenceSignedSwap(ctx, active, badBinding); err == nil {
		t.Fatal("accepted different fence binding")
	}
	// Move the persisted capacity cutoff behind the database clock to test
	// that even an elapsed signed row is still included in the reserved totals.
	if _, err := store.pool.Exec(ctx, "UPDATE jupiter_swap_reservations SET expires_at = clock_timestamp() - interval '1 second'"); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenPostgresReservations(ctx, dsn, owner.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reopened.Close)
	refresh := snapshot
	refresh.ObservedAt = time.Now()
	refresh.Native.Slot++
	if err := reopened.ImportWalletSnapshot(ctx, refresh); err != nil {
		t.Fatal(err)
	}
	other[0].IntentID = "99173b7d-cbe0-4af3-84fd-d71dc85bcab9"
	other[0].ReservationID = "5aad87e9-bb38-4dd3-aca7-be2256eb64db"
	other[0].Route.InputMint, other[0].Route.OutputMint = outputMint.String(), inputMint.String()
	other[0].Route.InputDecimals, other[0].Route.OutputDecimals = 9, 6
	other[0].Route.AccountKeys = []string{owner.String(), output.String(), input.String()}
	if err := reopened.ReserveSwap(ctx, other[0], 99); err == nil {
		t.Fatal("elapsed signed reservation lost the shared SOL budget across refresh and database reopen")
	}
	other[0].Route.MaximumFeeLamports = "30"
	if err := reopened.ReserveSwap(ctx, other[0], 99); err != nil {
		t.Fatal("failed to reserve distinct reverse token using available SOL", err)
	}
	if err := reopened.FenceSignedSwap(ctx, other[0], binding); err == nil {
		t.Fatal("reused a signature and signed hash across reservations")
	}
	proof := solana_balance.Settlement{
		Signature: binding.Signature, SignedTransactionSHA256: binding.SignedTransactionSHA256,
		TransactionSlot: 102, ContextSlot: 103, InputAmount: "61", OutputAmount: "25", FeeLamports: "5", ObservedAt: time.Now(),
	}
	reconcile := func(proof solana_balance.Settlement) error {
		t.Helper()
		return reopened.ReconcileSwap(ctx, first.IntentID, first.ReservationID, reservationProofReader(func(_ context.Context, intent string) (solana_balance.Settlement, error) {
			if intent != first.IntentID {
				t.Errorf("unexpected settlement intent %s", intent)
			}
			return proof, nil
		}))
	}
	if err := reconcile(proof); err == nil {
		t.Fatal("released a signed hold while token balance snapshots predated the transaction")
	}
	postTrade := snapshot
	postTrade.ObservedAt = time.Now()
	postTrade.Native = solana_balance.NativeSnapshot{Slot: 104, AmountLamports: "95"}
	postTrade.TokenPrograms = []solana_balance.TokenProgramSnapshot{
		{ProgramID: solana.TokenProgramID.String(), Slot: 104, Accounts: []solana_balance.TokenAccount{
			{Address: input.String(), Mint: inputMint.String(), AmountRaw: "39", Decimals: 6, State: "initialized"},
			{Address: output.String(), Mint: outputMint.String(), AmountRaw: "125", Decimals: 9, State: "initialized"},
		}},
		{ProgramID: solana.Token2022ProgramID.String(), Slot: 102, Accounts: []solana_balance.TokenAccount{}},
	}
	if err := reopened.ImportWalletSnapshot(ctx, postTrade); err != nil {
		t.Fatal(err)
	}
	wrongProof := proof
	wrongProof.FeeLamports = "71"
	if err := reconcile(wrongProof); err == nil {
		t.Fatal("accepted settlement fee above the reservation")
	}
	wrongProof = proof
	wrongProof.SignedTransactionSHA256 = strings.Repeat("d", 64)
	if err := reconcile(wrongProof); err == nil {
		t.Fatal("accepted a settlement for another signed transaction")
	}
	after := reservation
	after.IntentID = "9f99f121-adcf-4250-bf64-913f768eac40"
	after.ReservationID = "eec9df0f-87fd-487d-b2f4-a64a32345c2b"
	after.Route.InputAmount = "39"
	after.Route.MaximumFeeLamports = "65"
	if err := reopened.ReserveSwap(ctx, after, 102); err == nil {
		t.Fatal("released a signed hold before accepting valid finalized evidence")
	}
	if err := reconcile(proof); err != nil {
		t.Fatal("reconcile valid settlement", err)
	}
	if err := reconcile(proof); err != nil {
		t.Fatal("retry valid settlement", err)
	}
	wrongProof = proof
	wrongProof.OutputAmount = "26"
	if err := reconcile(wrongProof); err == nil {
		t.Fatal("accepted conflicting finalized output")
	}
	if _, err := reopened.ActiveSwap(ctx, first.IntentID, first.ReservationID); err == nil {
		t.Fatal("settlement allowed re-signing a closed reservation")
	}
	if err := reopened.ReserveSwap(ctx, first, 99); err == nil {
		t.Fatal("settlement allowed recreating a closed reservation")
	}
	if err := reopened.FenceSignedSwap(ctx, active, binding); err == nil {
		t.Fatal("settlement allowed fencing a closed reservation again")
	}
	if err := reopened.ReserveSwap(ctx, after, 102); err != nil {
		t.Fatal("settlement failed to make the actual remaining balances available", err)
	}
}

type reservationProofReader func(context.Context, string) (solana_balance.Settlement, error)

func (read reservationProofReader) Settlement(ctx context.Context, intentID string) (solana_balance.Settlement, error) {
	return read(ctx, intentID)
}

func reservationTestDatabase(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("TRADINGBOT_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TRADINGBOT_TEST_DATABASE_URL is required for PostgreSQL integration")
	}
	uri, err := url.Parse(dsn)
	if err != nil {
		t.Fatal("invalid test PostgreSQL URL")
	}
	var nonce [8]byte
	_, _ = rand.Read(nonce[:])
	schema := "reservations_test_" + hex.EncodeToString(nonce[:])
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal("test PostgreSQL unavailable")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := conn.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error("failed to remove isolated test schema")
		}
		_ = conn.Close(ctx)
	})
	if _, err := conn.Exec(ctx, "CREATE SCHEMA "+schema+"; SET search_path TO "+schema); err != nil {
		t.Fatal(err)
	}
	migration, err := os.ReadFile("001_reservations.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, string(migration)); err != nil {
		t.Fatal(err)
	}
	query := uri.Query()
	query.Set("search_path", schema)
	uri.RawQuery = query.Encode()
	return uri.String()
}
