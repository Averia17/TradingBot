package jupiter_signing

import (
	"context"
	_ "embed"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed signer_budget/schema.sql
var signerBudgetMigration string

// A per-database lock also serializes ID collisions across different policies.
const signerBudgetLock = `SELECT pg_advisory_xact_lock(6045477560138657755)`

const signerBudgetColumns = `intent_id, reservation_id, policy_sha256, candidate_sha256, input_mint, input_amount, fee_lamports`

// PostgresBudget belongs to the signing service and uses its dedicated database.
type PostgresBudget struct{ db *pgxpool.Pool }

func MigratePostgresBudget(ctx context.Context, dsn string) error {
	if dsn == "" {
		return ErrAutomationBudget
	}
	db, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return ErrAutomationBudget
	}
	defer db.Close(ctx)
	if err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, signerBudgetLock); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, signerBudgetMigration)
		return err
	}); err != nil {
		return ErrAutomationBudget
	}
	return nil
}

func OpenPostgresBudget(ctx context.Context, dsn string) (*PostgresBudget, error) {
	if dsn == "" {
		return nil, ErrAutomationBudget
	}
	db, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, ErrAutomationBudget
	}
	if _, err := db.Exec(ctx, `SELECT `+signerBudgetColumns+` FROM jupiter_signer_budget_charges LIMIT 0`); err != nil {
		db.Close()
		return nil, ErrAutomationBudget
	}
	return &PostgresBudget{db: db}, nil
}

func (budget *PostgresBudget) Close() { budget.db.Close() }

func (budget *PostgresBudget) Charge(ctx context.Context, limits AutomationBudget, charge BudgetCharge) error {
	if !limits.valid() || !charge.valid() {
		return ErrAutomationBudget
	}
	// Each statement after the lock must see the previous holder's commit.
	err := pgx.BeginTxFunc(ctx, budget.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, signerBudgetLock); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SET LOCAL synchronous_commit = on`); err != nil {
			return err
		}
		retry, err := checkPostgresBudgetCharge(ctx, tx, limits, charge)
		if err != nil || retry {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO jupiter_signer_budget_charges (`+signerBudgetColumns+`)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`, charge.IntentID, charge.ReservationID, charge.PolicySHA256,
			charge.CandidateSHA256, charge.InputMint, charge.InputAmount, charge.FeeLamports)
		return err
	})
	if errors.Is(err, ErrAutomationBudgetExhausted) {
		return ErrAutomationBudgetExhausted
	}
	if err != nil {
		return ErrAutomationBudget
	}
	return nil
}

func checkPostgresBudgetCharge(ctx context.Context, tx pgx.Tx, limits AutomationBudget, charge BudgetCharge) (bool, error) {
	rows, err := tx.Query(ctx, `SELECT `+signerBudgetColumns+` FROM jupiter_signer_budget_charges
		WHERE (NOT $4 AND policy_sha256 = $1) OR intent_id = $2 OR reservation_id = $3`,
		charge.PolicySHA256, charge.IntentID, charge.ReservationID, limits.WalletBalanceOnly)
	if err != nil {
		return false, err
	}
	check := newBudgetChargeCheck(limits, charge)
	var found BudgetCharge
	_, err = pgx.ForEachRow(rows, []any{&found.IntentID, &found.ReservationID, &found.PolicySHA256, &found.CandidateSHA256,
		&found.InputMint, &found.InputAmount, &found.FeeLamports}, func() error {
		if !found.valid() {
			return ErrAutomationBudget
		}
		return check.apply(found)
	})
	if err != nil {
		return false, err
	}
	return check.result()
}
