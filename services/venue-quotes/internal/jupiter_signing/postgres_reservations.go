package jupiter_signing

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/jupiter_verify"
	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/solana_balance"
)

var (
	ErrReservationStoreUnavailable  = errors.New("Jupiter reservation PostgreSQL store unavailable")
	ErrReservationConflict          = errors.New("Jupiter reservation identity or binding conflict")
	ErrInsufficientReservationFunds = errors.New("Jupiter wallet does not cover reservations")
)

// PostgresReservations stores single-owner wallet snapshots and durable holds.
// The account writer is the sole importer and reserving authority. The signing
// service consumes only the ReservationSource interface.
type PostgresReservations struct {
	pool    *pgxpool.Pool
	owner   solana.PublicKey
	genesis string
}

// FinalizedSettlementReader is the trusted execution reader that authenticates
// finalized transaction bytes and account deltas for a durable intent.
type FinalizedSettlementReader interface {
	Settlement(context.Context, string) (solana_balance.Settlement, error)
}

// FinalizedFailureReader authenticates a finalized failed transaction for a durable intent.
type FinalizedFailureReader interface {
	FailedSettlement(context.Context, string) (solana_balance.FailedSettlement, error)
}

var _ WalletExposureSource = (*PostgresReservations)(nil)

// OpenPostgresReservations opens a migrated store pinned to Solana mainnet.
func OpenPostgresReservations(ctx context.Context, databaseURL, owner string) (*PostgresReservations, error) {
	return OpenPinnedPostgresReservations(ctx, databaseURL, owner, solana_balance.MainnetGenesisHash)
}

// OpenPinnedPostgresReservations sets the expected genesis in failure proofs.
// The reservation migrations must already be applied.
func OpenPinnedPostgresReservations(ctx context.Context, databaseURL, owner, genesis string) (*PostgresReservations, error) {
	publicKey, ok := reservationPublicKey(owner)
	config, err := pgxpool.ParseConfig(databaseURL)
	if databaseURL == "" || err != nil || !ok || !publicKey.IsOnCurve() || !solana_balance.ValidAddress(genesis) {
		return nil, ErrReservation
	}
	config.MaxConns = 4
	config.ConnConfig.RuntimeParams["synchronous_commit"] = "on"
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, ErrReservationStoreUnavailable
	}
	var storedOwner string
	if err := readReservationOwner(ctx, pool, &storedOwner); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		pool.Close()
		return nil, ErrReservationStoreUnavailable
	}
	if storedOwner != "" && storedOwner != owner {
		pool.Close()
		return nil, ErrReservationConflict
	}
	if _, err := pool.Exec(ctx, "SELECT intent_id, reservation_id, signed_binding, settled_proof, failed_proof, wallet_exposure FROM jupiter_swap_reservations LIMIT 0"); err != nil {
		pool.Close()
		return nil, ErrReservationStoreUnavailable
	}
	return &PostgresReservations{pool: pool, owner: publicKey, genesis: genesis}, nil
}

func readReservationOwner(ctx context.Context, pool *pgxpool.Pool, owner *string) error {
	for {
		err := pool.QueryRow(ctx, "SELECT owner FROM jupiter_reservation_wallet WHERE singleton").Scan(owner)
		var connect *pgconn.ConnectError
		if !errors.As(err, &connect) {
			return err
		}
		var server *pgconn.PgError
		var network net.Error
		if errors.As(err, &server) {
			if server.Code != "57P03" && server.Code != "57P01" {
				return err
			}
		} else if !errors.As(err, &network) && !pgconn.Timeout(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func (store *PostgresReservations) Close() { store.pool.Close() }

func (store *PostgresReservations) Ping(ctx context.Context) error { return store.pool.Ping(ctx) }

// ReservedSPLInput reads outstanding holds on the owner's canonical SPL token account.
func (store *PostgresReservations) ReservedSPLInput(ctx context.Context, mint string) (uint64, error) {
	key, ok := reservationPublicKey(mint)
	if !ok {
		return 0, ErrReservation
	}
	address, _, err := solana.FindAssociatedTokenAddressWithProgram(store.owner, key, solana.TokenProgramID)
	if err != nil {
		return 0, ErrReservation
	}
	read, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	input, _, err := reservationHolds(read, store.pool, store.owner.String(), address.String(), time.Now().UTC())
	if err != nil {
		return 0, err
	}
	held, ok := reservationAmount(input)
	if !ok {
		return 0, ErrReservationStoreUnavailable
	}
	return held, nil
}

// ImportWalletSnapshot accepts a complete snapshot fetched independently by the
// account writer from its pinned chain. Commitments, component slots and expiry
// remain separate because the three finalized balance reads need not share a slot.
func (store *PostgresReservations) ImportWalletSnapshot(ctx context.Context, snapshot solana_balance.Snapshot) error {
	if snapshot.ObservedAt.After(time.Now()) {
		return ErrReservation
	}
	snapshot, err := normalizeReservationSnapshot(snapshot, store.owner.String())
	if err != nil {
		return err
	}
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		return ErrReservation
	}
	return store.transact(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO jupiter_reservation_wallet (owner, snapshot)
			VALUES ($1, $2) ON CONFLICT (singleton) DO NOTHING`, store.owner.String(), encoded); err != nil {
			return reservationDatabaseError(err)
		}
		previous, now, err := store.lockWallet(ctx, tx)
		if err != nil {
			return err
		}
		if !reservationSnapshotFresh(snapshot, now, 1) || !walletSnapshotFollows(previous, snapshot) {
			return ErrReservationConflict
		}
		_, err = tx.Exec(ctx, "UPDATE jupiter_reservation_wallet SET snapshot = $1 WHERE singleton", encoded)
		return reservationDatabaseError(err)
	})
}

// ReserveSwap accounts for the complete input and maximum native fee under the
// same lock used for snapshot import and signature fencing. minimumSnapshotSlot
// is an inclusive lower bound for each of the three finalized component slots.
func (store *PostgresReservations) ReserveSwap(ctx context.Context, reservation Reservation, minimumSnapshotSlot uint64) error {
	terms, encoded, err := store.encodeReservation(reservation)
	if err != nil || minimumSnapshotSlot == 0 {
		return ErrReservation
	}
	return store.transact(ctx, func(tx pgx.Tx) error {
		snapshot, now, err := store.lockWallet(ctx, tx)
		if err != nil {
			return err
		}
		if !now.Before(reservation.Route.ExpiresAt) || !reservationSnapshotFresh(snapshot, now, minimumSnapshotSlot) {
			return ErrReservation
		}
		prior, err := readSwapReservation(ctx, tx, reservation.IntentID, reservation.ReservationID)
		if err == nil {
			if !bytes.Equal(prior.encoded, encoded) || prior.minimumSlot != minimumSnapshotSlot {
				return ErrReservationConflict
			}
			if prior.closed() {
				return ErrReservation
			}
			return checkHeldFunds(ctx, tx, snapshot, now, reservation.Route, terms, false)
		}
		if !errors.Is(err, ErrReservation) {
			return err
		}
		if err := checkHeldFunds(ctx, tx, snapshot, now, reservation.Route, terms, true); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO jupiter_swap_reservations
			(intent_id, reservation_id, owner, terms, input_account, input_amount, maximum_fee_lamports, minimum_slot, expires_at)
			VALUES ($1, $2, $3, $4, $5, $6::text::numeric, $7::text::numeric, $8::text::numeric, $9)`,
			reservation.IntentID, reservation.ReservationID, store.owner.String(), encoded, terms.inputAccount,
			reservation.Route.InputAmount, reservation.Route.MaximumFeeLamports, strconv.FormatUint(minimumSnapshotSlot, 10),
			timestampCeiling(reservation.Route.ExpiresAt))
		return reservationDatabaseError(err)
	})
}

func (store *PostgresReservations) ActiveSwap(ctx context.Context, intentID, reservationID string) (Reservation, error) {
	if !jupiter_execution.ValidID(intentID) || !jupiter_execution.ValidID(reservationID) {
		return Reservation{}, ErrReservation
	}
	var reservation Reservation
	err := store.transact(ctx, func(tx pgx.Tx) error {
		snapshot, now, err := store.lockWallet(ctx, tx)
		if err != nil {
			return err
		}
		stored, err := readSwapReservation(ctx, tx, intentID, reservationID)
		if err != nil {
			return err
		}
		if stored.closed() {
			return ErrReservation
		}
		if err := json.Unmarshal(stored.encoded, &reservation); err != nil || reservation.IntentID != intentID || reservation.ReservationID != reservationID {
			return ErrReservationStoreUnavailable
		}
		terms, _, err := store.encodeReservation(reservation)
		if err != nil || !now.Before(reservation.Route.ExpiresAt) || !reservationSnapshotFresh(snapshot, now, stored.minimumSlot) {
			return ErrReservation
		}
		return checkHeldFunds(ctx, tx, snapshot, now, reservation.Route, terms, false)
	})
	if err != nil {
		return Reservation{}, err
	}
	return reservation, nil
}

// FenceWalletExposure records the exact unsigned transaction before the
// wallet can sign it. Local expiration prevents new signing approvals while
// the retained hold still protects funds from an externally submitted swap.
func (store *PostgresReservations) FenceWalletExposure(ctx context.Context, reservation Reservation, exposure WalletExposure) error {
	terms, encoded, err := store.encodeReservation(reservation)
	if err != nil {
		return err
	}
	exposure, encodedExposure, err := encodeWalletExposure(exposure, reservation.Route.ExpiresAt)
	if err != nil {
		return err
	}
	return store.transact(ctx, func(tx pgx.Tx) error {
		snapshot, now, err := store.lockWallet(ctx, tx)
		if err != nil {
			return err
		}
		stored, err := readSwapReservation(ctx, tx, reservation.IntentID, reservation.ReservationID)
		if err != nil {
			return err
		}
		if !bytes.Equal(stored.encoded, encoded) || (stored.walletExposure != nil && !bytes.Equal(stored.walletExposure, encodedExposure)) ||
			(stored.walletExposure == nil && stored.signedBinding != nil) {
			return ErrReservationConflict
		}
		if stored.closed() || !now.Before(exposure.ApprovalExpiresAt) || !reservationSnapshotFresh(snapshot, now, stored.minimumSlot) {
			return ErrReservation
		}
		if err := checkHeldFunds(ctx, tx, snapshot, now, reservation.Route, terms, false); err != nil {
			return err
		}
		if stored.walletExposure != nil {
			return nil
		}
		_, err = tx.Exec(ctx, "UPDATE jupiter_swap_reservations SET wallet_exposure = $1 WHERE intent_id = $2", encodedExposure, reservation.IntentID)
		return reservationDatabaseError(err)
	})
}

func encodeWalletExposure(exposure WalletExposure, routeExpiry time.Time) (WalletExposure, []byte, error) {
	blockhash, err := solana.HashFromBase58(exposure.RecentBlockhash)
	_, validHeight := quotes.PositiveAmount(exposure.LastValidBlockHeight)
	if err != nil || blockhash == (solana.Hash{}) || blockhash.String() != exposure.RecentBlockhash ||
		!validHeight || !reservationHash(exposure.UnsignedTransactionSHA256) ||
		exposure.ApprovalExpiresAt.IsZero() || exposure.ApprovalExpiresAt.After(routeExpiry) {
		return WalletExposure{}, nil, ErrReservation
	}
	exposure.ApprovalExpiresAt = exposure.ApprovalExpiresAt.UTC()
	encoded, err := json.Marshal(exposure)
	if err != nil {
		return WalletExposure{}, nil, ErrReservation
	}
	return exposure, encoded, nil
}

func (store *PostgresReservations) FenceSignedSwap(ctx context.Context, reservation Reservation, binding SignedBinding) error {
	terms, encoded, err := store.encodeReservation(reservation)
	if err != nil {
		return err
	}
	binding.ApprovalExpiresAt = binding.ApprovalExpiresAt.UTC()
	signature, signatureErr := solana.SignatureFromBase58(binding.Signature)
	if signatureErr != nil || signature == (solana.Signature{}) || signature.String() != binding.Signature ||
		!reservationHash(binding.SignedTransactionSHA256) || binding.ApprovalExpiresAt.IsZero() ||
		binding.ApprovalExpiresAt.After(reservation.Route.ExpiresAt) {
		return ErrReservation
	}
	if _, ok := quotes.PositiveAmount(binding.LastValidBlockHeight); !ok {
		return ErrReservation
	}
	var encodedExposure []byte
	if binding.WalletExposure != nil {
		exposure, wire, err := encodeWalletExposure(*binding.WalletExposure, reservation.Route.ExpiresAt)
		if err != nil || exposure.LastValidBlockHeight != binding.LastValidBlockHeight || !exposure.ApprovalExpiresAt.Equal(binding.ApprovalExpiresAt) {
			return ErrReservation
		}
		binding.WalletExposure, encodedExposure = &exposure, wire
	}
	encodedBinding, err := json.Marshal(binding)
	if err != nil {
		return ErrReservation
	}
	return store.transact(ctx, func(tx pgx.Tx) error {
		snapshot, now, err := store.lockWallet(ctx, tx)
		if err != nil {
			return err
		}
		stored, err := readSwapReservation(ctx, tx, reservation.IntentID, reservation.ReservationID)
		if err != nil {
			return err
		}
		if !bytes.Equal(stored.encoded, encoded) || !bytes.Equal(stored.walletExposure, encodedExposure) {
			return ErrReservationConflict
		}
		if stored.closed() {
			return ErrReservation
		}
		if stored.signedBinding != nil {
			if !bytes.Equal(stored.signedBinding, encodedBinding) {
				return ErrReservationConflict
			}
			return nil
		}
		if !now.Before(binding.ApprovalExpiresAt) || !reservationSnapshotFresh(snapshot, now, stored.minimumSlot) {
			return ErrReservation
		}
		if err := checkHeldFunds(ctx, tx, snapshot, now, reservation.Route, terms, false); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE jupiter_swap_reservations SET signed_hash = $1, signature = $2, signed_binding = $3
			WHERE intent_id = $4`, binding.SignedTransactionSHA256, binding.Signature, encodedBinding, reservation.IntentID)
		return reservationDatabaseError(err)
	})
}

// ReconcileSwap closes a signed hold only when the trusted execution reader
// confirms the exact execution and the current wallet snapshot includes its slot.
// A refreshed balance is the new spendable baseline. No amounts are credited
// or debited using the reported deltas themselves.
func (store *PostgresReservations) ReconcileSwap(ctx context.Context, intentID, reservationID string, reader FinalizedSettlementReader) error {
	if reader == nil || !jupiter_execution.ValidID(intentID) || !jupiter_execution.ValidID(reservationID) {
		return ErrReservation
	}
	proof, err := reader.Settlement(ctx, intentID)
	if err != nil {
		return err
	}
	if proof.ObservedAt.After(time.Now()) {
		return solana_balance.ErrSettlementMismatch
	}
	proof.ObservedAt = proof.ObservedAt.UTC()
	return store.transact(ctx, func(tx pgx.Tx) error {
		snapshot, now, err := store.lockWallet(ctx, tx)
		if err != nil {
			return err
		}
		stored, err := readSwapReservation(ctx, tx, intentID, reservationID)
		if err != nil {
			return err
		}
		if stored.failedProof != nil {
			return ErrReservationConflict
		}
		if stored.signedBinding == nil {
			return ErrReservation
		}
		var reservation Reservation
		var binding SignedBinding
		if json.Unmarshal(stored.encoded, &reservation) != nil || json.Unmarshal(stored.signedBinding, &binding) != nil {
			return ErrReservationStoreUnavailable
		}
		if !reservationSettlementMatches(reservation.Route, binding, proof) {
			return solana_balance.ErrSettlementMismatch
		}
		if stored.settledProof != nil {
			var previous solana_balance.Settlement
			if json.Unmarshal(stored.settledProof, &previous) != nil {
				return ErrReservationStoreUnavailable
			}
			if previous.Signature != proof.Signature || previous.SignedTransactionSHA256 != proof.SignedTransactionSHA256 ||
				previous.TransactionSlot != proof.TransactionSlot || previous.InputAmount != proof.InputAmount ||
				previous.OutputAmount != proof.OutputAmount || previous.FeeLamports != proof.FeeLamports {
				return ErrReservationConflict
			}
			return nil
		}
		if !reservationSnapshotFresh(snapshot, now, max(stored.minimumSlot, proof.TransactionSlot)) {
			return ErrReservation
		}
		encoded, err := json.Marshal(proof)
		if err != nil {
			return solana_balance.ErrSettlementMismatch
		}
		_, err = tx.Exec(ctx, "UPDATE jupiter_swap_reservations SET settled_proof = $1 WHERE intent_id = $2", encoded, intentID)
		return reservationDatabaseError(err)
	})
}

// ReconcileFailedSwap releases a signed hold only with authenticated on-chain
// rollback evidence and a finalized snapshot covering the actual fee debit.
func (store *PostgresReservations) ReconcileFailedSwap(ctx context.Context, intentID, reservationID string, reader FinalizedFailureReader) error {
	if reader == nil || !jupiter_execution.ValidID(intentID) || !jupiter_execution.ValidID(reservationID) {
		return ErrReservation
	}
	proof, err := reader.FailedSettlement(ctx, intentID)
	if err != nil {
		return err
	}
	if proof.GenesisHash != store.genesis {
		return solana_balance.ErrSettlementMismatch
	}
	return store.transact(ctx, func(tx pgx.Tx) error {
		snapshot, now, err := store.lockWallet(ctx, tx)
		if err != nil {
			return err
		}
		stored, err := readSwapReservation(ctx, tx, intentID, reservationID)
		if err != nil {
			return err
		}
		if stored.settledProof != nil {
			return ErrReservationConflict
		}
		if stored.signedBinding == nil {
			return ErrReservation
		}
		var reservation Reservation
		var binding SignedBinding
		if json.Unmarshal(stored.encoded, &reservation) != nil || json.Unmarshal(stored.signedBinding, &binding) != nil {
			return ErrReservationStoreUnavailable
		}
		if !proof.Matches(binding.Signature, binding.SignedTransactionSHA256, reservation.Route.MaximumFeeLamports, stored.minimumSlot) {
			return solana_balance.ErrSettlementMismatch
		}
		if stored.failedProof != nil {
			var previous solana_balance.FailedSettlement
			if json.Unmarshal(stored.failedProof, &previous) != nil {
				return ErrReservationStoreUnavailable
			}
			if !previous.SameExecution(proof) {
				return ErrReservationConflict
			}
			return nil
		}
		if !reservationSnapshotFresh(snapshot, now, proof.TransactionSlot) {
			return ErrReservation
		}
		proof.ObservedAt = proof.ObservedAt.UTC()
		encoded, err := json.Marshal(proof)
		if err != nil {
			return solana_balance.ErrSettlementMismatch
		}
		_, err = tx.Exec(ctx, "UPDATE jupiter_swap_reservations SET failed_proof = $1 WHERE intent_id = $2", encoded, intentID)
		return reservationDatabaseError(err)
	})
}

func reservationSettlementMatches(route jupiter_verify.RoutePolicy, binding SignedBinding, proof solana_balance.Settlement) bool {
	output, outputOK := quotes.PositiveAmount(proof.OutputAmount)
	minimum, minimumOK := quotes.PositiveAmount(route.MinimumOutputAmount)
	fee, feeOK := quotes.PositiveAmount(proof.FeeLamports)
	maximum, maximumOK := quotes.PositiveAmount(route.MaximumFeeLamports)
	return proof.Signature == binding.Signature && proof.SignedTransactionSHA256 == binding.SignedTransactionSHA256 &&
		proof.InputAmount == route.InputAmount && proof.TransactionSlot > 0 && proof.ContextSlot >= proof.TransactionSlot &&
		!proof.ObservedAt.IsZero() && outputOK && minimumOK && output >= minimum && feeOK && maximumOK && fee <= maximum
}

type storedSwapReservation struct {
	encoded, signedBinding, settledProof, failedProof, walletExposure []byte
	minimumSlot                                                       uint64
}

func (stored storedSwapReservation) closed() bool {
	return stored.settledProof != nil || stored.failedProof != nil
}

func readSwapReservation(ctx context.Context, tx pgx.Tx, intentID, reservationID string) (storedSwapReservation, error) {
	var stored storedSwapReservation
	var slot string
	err := tx.QueryRow(ctx, `SELECT terms, signed_binding, settled_proof, failed_proof, wallet_exposure, minimum_slot::text FROM jupiter_swap_reservations
		WHERE intent_id = $1 AND reservation_id = $2`, intentID, reservationID).
		Scan(&stored.encoded, &stored.signedBinding, &stored.settledProof, &stored.failedProof, &stored.walletExposure, &slot)
	if errors.Is(err, pgx.ErrNoRows) {
		return storedSwapReservation{}, ErrReservation
	}
	if err != nil {
		return storedSwapReservation{}, ErrReservationStoreUnavailable
	}
	var ok bool
	stored.minimumSlot, ok = quotes.PositiveAmount(slot)
	if !ok {
		return storedSwapReservation{}, ErrReservationStoreUnavailable
	}
	return stored, nil
}

func (store *PostgresReservations) transact(ctx context.Context, run func(pgx.Tx) error) error {
	tx, err := store.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return ErrReservationStoreUnavailable
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = tx.Rollback(cleanup)
	}()
	if err := run(tx); err != nil {
		return err
	}
	return reservationDatabaseError(tx.Commit(ctx))
}

func (store *PostgresReservations) lockWallet(ctx context.Context, tx pgx.Tx) (solana_balance.Snapshot, time.Time, error) {
	var encoded []byte
	err := tx.QueryRow(ctx, "SELECT snapshot FROM jupiter_reservation_wallet WHERE singleton AND owner = $1 FOR UPDATE", store.owner.String()).Scan(&encoded)
	if errors.Is(err, pgx.ErrNoRows) {
		return solana_balance.Snapshot{}, time.Time{}, ErrReservation
	}
	var snapshot solana_balance.Snapshot
	var now time.Time
	if err != nil || json.Unmarshal(encoded, &snapshot) != nil || snapshot.Owner != store.owner.String() ||
		len(snapshot.TokenPrograms) != 2 || snapshot.TokenPrograms[0].ProgramID != solana.TokenProgramID.String() ||
		snapshot.TokenPrograms[1].ProgramID != solana.Token2022ProgramID.String() || tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&now) != nil {
		return solana_balance.Snapshot{}, time.Time{}, ErrReservationStoreUnavailable
	}
	return snapshot, now, nil
}

func reservationDatabaseError(err error) error {
	if err == nil {
		return nil
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return ErrReservationConflict
	}
	return ErrReservationStoreUnavailable
}

type reserveTerms struct {
	inputAccount, outputAccount string
	inputProgram, outputProgram string
	input, fee                  uint64
}

func (store *PostgresReservations) encodeReservation(reservation Reservation) (reserveTerms, []byte, error) {
	route := reservation.Route
	inputMint, inputOK := reservationPublicKey(route.InputMint)
	outputMint, outputOK := reservationPublicKey(route.OutputMint)
	input, amountOK := quotes.PositiveAmount(route.InputAmount)
	fee, feeOK := quotes.PositiveAmount(route.MaximumFeeLamports)
	_, minimumOK := quotes.PositiveAmount(route.MinimumOutputAmount)
	if !jupiter_execution.ValidID(reservation.IntentID) || !jupiter_execution.ValidID(reservation.ReservationID) ||
		!reservationHash(reservation.PolicySHA256) || !reservationHash(reservation.CandidateSHA256) ||
		route.Owner != store.owner.String() || !inputOK || !outputOK || inputMint == outputMint ||
		inputMint == solana.WrappedSol || outputMint == solana.WrappedSol ||
		!amountOK || !feeOK || !minimumOK || route.MaximumSlippageBPS > 10_000 ||
		route.ExpiresAt.IsZero() || len(route.AccountKeys) < 3 || len(route.AccountKeys) > 256 ||
		len(route.InstructionAccounts) < 4 || len(route.InstructionAccounts) > 256 || route.AccountKeys[0] != route.Owner {
		return reserveTerms{}, nil, ErrReservation
	}
	inputProgram, outputProgram := solana.TokenProgramID, solana.TokenProgramID
	if route.NVDAxCLMM != nil {
		switch {
		case solana_balance.IsXStockMint(route.InputMint) && route.OutputMint == "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v" &&
			route.InputDecimals == 8 && route.OutputDecimals == 6:
			inputProgram = solana.Token2022ProgramID
		case solana_balance.IsXStockMint(route.OutputMint) && route.InputMint == "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v" &&
			route.OutputDecimals == 8 && route.InputDecimals == 6:
			outputProgram = solana.Token2022ProgramID
		default:
			return reserveTerms{}, nil, ErrReservation
		}
	}
	inputATA, _, inputErr := solana.FindAssociatedTokenAddressWithProgram(store.owner, inputMint, inputProgram)
	outputATA, _, outputErr := solana.FindAssociatedTokenAddressWithProgram(store.owner, outputMint, outputProgram)
	if inputErr != nil || outputErr != nil || !routeWalletAccountsMatch(route, inputATA.String(), outputATA.String()) {
		return reserveTerms{}, nil, ErrReservation
	}
	reservation.Route.ExpiresAt = route.ExpiresAt.UTC()
	encoded, err := json.Marshal(reservation)
	if err != nil {
		return reserveTerms{}, nil, ErrReservation
	}
	return reserveTerms{
		inputAccount: inputATA.String(), outputAccount: outputATA.String(),
		inputProgram: inputProgram.String(), outputProgram: outputProgram.String(), input: input, fee: fee,
	}, encoded, nil
}

func routeWalletAccountsMatch(route jupiter_verify.RoutePolicy, input, output string) bool {
	// Legacy Route starts with the token program. RouteV2 starts with the owner.
	first := 1
	if profile := route.NVDAxCLMM; profile != nil {
		switch profile.RouteInstructionFormat {
		case "":
		case jupiter_verify.NVDAxRouteV2Format:
			first = 0
		default:
			return false
		}
	}
	if len(route.InstructionAccounts) < first+3 {
		return false
	}
	for position, address := range []string{route.Owner, input, output} {
		index := route.InstructionAccounts[position+first]
		if int(index) >= len(route.AccountKeys)-int(route.ReadonlyUnsignedAccounts) || route.AccountKeys[index] != address {
			return false
		}
	}
	return true
}

func checkHeldFunds(ctx context.Context, tx pgx.Tx, snapshot solana_balance.Snapshot, now time.Time,
	route jupiter_verify.RoutePolicy, terms reserveTerms, additional bool,
) error {
	var source, destination *solana_balance.TokenAccount
	for _, program := range snapshot.TokenPrograms {
		for i := range program.Accounts {
			account := &program.Accounts[i]
			switch {
			case account.Address == terms.inputAccount && program.ProgramID == terms.inputProgram:
				source = account
			case account.Address == terms.outputAccount && program.ProgramID == terms.outputProgram:
				destination = account
			}
		}
	}
	if !reservationTokenMatches(source, route.InputMint, route.InputDecimals) ||
		!reservationTokenMatches(destination, route.OutputMint, route.OutputDecimals) {
		return ErrReservation
	}
	heldInput, heldFee, err := reservationHolds(ctx, tx, snapshot.Owner, terms.inputAccount, now)
	if err != nil {
		return err
	}
	var extraInput, extraFee uint64
	if additional {
		extraInput, extraFee = terms.input, terms.fee
	}
	if !reservationCapacity(source.AmountRaw, heldInput, extraInput) ||
		!reservationCapacity(snapshot.Native.AmountLamports, heldFee, extraFee) {
		return ErrInsufficientReservationFunds
	}
	return nil
}

type reservationQueryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func reservationHolds(ctx context.Context, db reservationQueryer, owner, inputAccount string, now time.Time) (string, string, error) {
	var heldInput, heldFee string
	if err := db.QueryRow(ctx, `SELECT COALESCE(SUM(input_amount) FILTER (WHERE input_account = $2), 0)::text,
		COALESCE(SUM(maximum_fee_lamports), 0)::text FROM jupiter_swap_reservations
		WHERE owner = $1 AND settled_proof IS NULL AND failed_proof IS NULL
		AND (signed_hash IS NOT NULL OR wallet_exposure IS NOT NULL OR expires_at > $3)`,
		owner, inputAccount, now).Scan(&heldInput, &heldFee); err != nil {
		return "", "", ErrReservationStoreUnavailable
	}
	return heldInput, heldFee, nil
}

func reservationTokenMatches(account *solana_balance.TokenAccount, mint string, decimals uint8) bool {
	return account != nil && account.Mint == mint && account.Decimals == decimals && account.State == "initialized"
}

func reservationCapacity(balanceText, heldText string, extra uint64) bool {
	balance, balanceOK := reservationAmount(balanceText)
	held, heldOK := reservationAmount(heldText)
	available, availableOK := solana_balance.UnreservedAmount(balance, held)
	return balanceOK && heldOK && availableOK && extra <= available
}

func reservationAmount(value string) (uint64, bool) {
	amount, err := strconv.ParseUint(value, 10, 64)
	return amount, err == nil && strconv.FormatUint(amount, 10) == value
}

func reservationHash(value string) bool {
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == sha256.Size && hex.EncodeToString(decoded) == value
}

func reservationPublicKey(value string) (solana.PublicKey, bool) {
	key, err := solana.PublicKeyFromBase58(value)
	return key, err == nil && !key.IsZero() && key.String() == value
}

func timestampCeiling(value time.Time) time.Time {
	truncated := value.Truncate(time.Microsecond)
	if truncated.Before(value) {
		return truncated.Add(time.Microsecond)
	}
	return truncated
}

func normalizeReservationSnapshot(snapshot solana_balance.Snapshot, owner string) (solana_balance.Snapshot, error) {
	if snapshot.SchemaVersion != "1" || snapshot.Network != quotes.SolanaMainnet || snapshot.Owner != owner ||
		snapshot.Commitment != "finalized" || len(snapshot.TokenPrograms) != 2 || snapshot.Native.Slot == 0 ||
		snapshot.RequestedAt.IsZero() || snapshot.ObservedAt.Before(snapshot.RequestedAt) ||
		!snapshot.ExpiresAt.After(snapshot.ObservedAt) {
		return solana_balance.Snapshot{}, ErrReservation
	}
	if _, ok := reservationAmount(snapshot.Native.AmountLamports); !ok {
		return solana_balance.Snapshot{}, ErrReservation
	}
	programs := make([]solana_balance.TokenProgramSnapshot, 2)
	seen := make(map[string]bool)
	for _, program := range snapshot.TokenPrograms {
		var index int
		switch program.ProgramID {
		case solana.TokenProgramID.String():
			index = 0
		case solana.Token2022ProgramID.String():
			index = 1
		default:
			return solana_balance.Snapshot{}, ErrReservation
		}
		if programs[index].Slot != 0 || program.Slot == 0 || program.Accounts == nil {
			return solana_balance.Snapshot{}, ErrReservation
		}
		program.Accounts = slices.Clone(program.Accounts)
		for _, account := range program.Accounts {
			_, addressOK := reservationPublicKey(account.Address)
			_, mintOK := reservationPublicKey(account.Mint)
			_, amountOK := reservationAmount(account.AmountRaw)
			if !addressOK || !mintOK || !amountOK || seen[account.Address] ||
				(account.State != "initialized" && account.State != "frozen") {
				return solana_balance.Snapshot{}, ErrReservation
			}
			seen[account.Address] = true
		}
		slices.SortFunc(program.Accounts, func(a, b solana_balance.TokenAccount) int { return strings.Compare(a.Address, b.Address) })
		programs[index] = program
	}
	snapshot.TokenPrograms = programs
	snapshot.RequestedAt, snapshot.ObservedAt, snapshot.ExpiresAt = snapshot.RequestedAt.UTC(), snapshot.ObservedAt.UTC(), snapshot.ExpiresAt.UTC()
	return snapshot, nil
}

func walletSnapshotFollows(previous, current solana_balance.Snapshot) bool {
	if current.ObservedAt.Before(previous.ObservedAt) || current.Native.Slot < previous.Native.Slot ||
		(current.Native.Slot == previous.Native.Slot && current.Native.AmountLamports != previous.Native.AmountLamports) {
		return false
	}
	for index, before := range previous.TokenPrograms {
		after := current.TokenPrograms[index]
		if after.Slot < before.Slot || (after.Slot == before.Slot && !slices.Equal(after.Accounts, before.Accounts)) {
			return false
		}
	}
	return true
}

func reservationSnapshotFresh(snapshot solana_balance.Snapshot, now time.Time, minimumSlot uint64) bool {
	// The writer validates the observation time against its clock on import.
	// Either clock seeing expiry is enough to reject an already imported snapshot.
	return now.Before(snapshot.ExpiresAt) && time.Now().Before(snapshot.ExpiresAt) && len(snapshot.TokenPrograms) == 2 &&
		snapshot.Native.Slot >= minimumSlot && snapshot.TokenPrograms[0].Slot >= minimumSlot && snapshot.TokenPrograms[1].Slot >= minimumSlot
}
