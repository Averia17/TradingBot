package jupiter_autotrade

import (
	"context"
	"encoding/json"
	"time"

	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/solana_balance"
)

const shadowPhaseTimeout = 15 * time.Second

type shadowBefore struct {
	Version        string            `json:"schema_version"`
	Scope          string            `json:"quote_scope"`
	SnapshotAt     time.Time         `json:"snapshot_at"`
	SnapshotSHA256 string            `json:"wallet_snapshot_sha256"`
	Manifest       ResearchReference `json:"data_manifest"`
	USDC           string            `json:"probe_usdc_raw"`
	Baseline       ShadowAsset       `json:"baseline"`
	Screening      shadowSelection   `json:"screening"`
	SampledAt      *time.Time        `json:"sampled_at,omitempty"`
	Quotes         []shadowQuotePair `json:"quotes,omitempty"`
}

type shadowAfter struct {
	Status             string            `json:"research_status"`
	CompletedAt        *time.Time        `json:"research_completed_at,omitempty"`
	DecisionID         string            `json:"decision_id,omitempty"`
	Action             string            `json:"action,omitempty"`
	BeforeWasTimely    *bool             `json:"before_sample_preceded_completion,omitempty"`
	SampledAt          time.Time         `json:"sampled_at"`
	Quotes             []shadowQuotePair `json:"quotes,omitempty"`
	Comparison         *shadowComparison `json:"comparison,omitempty"`
	Usage              *ShadowModelUsage `json:"model_usage,omitempty"`
	ExecutionWalletSHA string            `json:"execution_wallet_sha256,omitempty"`
	ExecutionQuote     *shadowQuote      `json:"execution_quote,omitempty"`
}

type ShadowWindow struct {
	Slot             time.Time             `json:"slot_utc"`
	JobID            string                `json:"research_job_id"`
	Before           json.RawMessage       `json:"before"`
	After            json.RawMessage       `json:"after,omitempty"`
	Exit             json.RawMessage       `json:"exit,omitempty"`
	ExitExperiment   *shadowExitExperiment `json:"exit_experiment,omitempty"`
	EntryExperiments json.RawMessage       `json:"entry_experiments,omitempty"`
}

// ObserveShadow writes one comparison for a normal research occurrence. It
// uses only the observation interface and has no path to execution or signing.
func (store *Postgres) ObserveShadow(ctx context.Context, market ShadowQuoter, job ResearchJob, root string,
	profiles []ResearchConfig, budget string, outcome <-chan ResearchPoll, reference *ShadowReferenceSource) error {
	amount, amountOK := quotes.PositiveAmount(budget)
	if !amountOK || !job.valid() || len(profiles) == 0 || len(profiles) > solana_balance.MaxXStockPortfolio || outcome == nil || market == nil {
		return ErrStoreInvalid
	}
	available, _ := solana_balance.UnreservedAmount(job.USDC, job.ReservedUSDC)
	if amount > available {
		return nil
	}
	binding, ok := job.executionBinding()
	if !ok {
		return ErrStoreInvalid
	}
	baseline := ShadowAsset{Symbol: binding.Symbol, SecurityID: binding.SecurityID, IdentityRegistry: job.Request.IdentityRegistry}
	for _, profile := range profiles {
		if profile.symbol() == binding.Symbol && profile.SecurityID == binding.SecurityID {
			baseline.Mint = profile.AssetMint()
			break
		}
	}
	if baseline.Mint == "" {
		return ErrStoreInvalid
	}
	selection := selectShadow(job, root, profiles, baseline)
	assets := []ShadowAsset{baseline}
	if selection.Selected != nil && selection.Selected.Mint != baseline.Mint {
		assets = append(assets, *selection.Selected)
	}
	before := shadowBefore{
		Version: "1.0", Scope: "jupiter_aggregated_indicative", SnapshotAt: job.Request.Portfolio.AsOf,
		SnapshotSHA256: job.SnapshotSHA256,
		Manifest:       job.Request.DataManifest, USDC: budget, Baseline: baseline, Screening: selection,
	}
	write, cancelWrite := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	tag, err := store.pool.Exec(write, `INSERT INTO jupiter_research_shadow_windows
		(owner, slot_utc, job_id, before_observation) VALUES ($1, $2, $3, $4::jsonb) ON CONFLICT DO NOTHING`,
		job.Owner, job.Slot, job.ID, before)
	cancelWrite()
	if err != nil || tag.RowsAffected() == 0 {
		return storeDatabaseError(err)
	}
	pre, cancelPre := context.WithTimeout(context.WithoutCancel(ctx), shadowPhaseTimeout)
	before.Quotes = sampleShadowQuotes(pre, market, assets, budget, job.Request.Portfolio.AsOf)
	cancelPre()
	beforeAt := time.Now().UTC()
	before.SampledAt = &beforeAt
	write, cancelWrite = context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	_, err = store.pool.Exec(write, `UPDATE jupiter_research_shadow_windows SET before_observation = $4::jsonb
		WHERE owner = $1 AND slot_utc = $2 AND job_id = $3`, job.Owner, job.Slot, job.ID, before)
	cancelWrite()
	if err != nil {
		return storeDatabaseError(err)
	}
	var result ResearchPoll
	select {
	case result = <-outcome:
	case <-ctx.Done():
		// The scheduler can report the terminal status while its deadline is ending.
		select {
		case result = <-outcome:
		default:
			result.Status = "research_interrupted"
		}
	}
	after := shadowAfter{Status: result.Status}
	if after.Status == "" {
		after.Status = "research_interrupted"
	}
	if after.Status == "completed" && (result.CompletedAt.IsZero() || result.DecisionID == "" || result.Action == "") {
		after.Status = "poll_failed"
	}
	if after.Status == "completed" {
		after.CompletedAt, after.DecisionID, after.Action = &result.CompletedAt, result.DecisionID, result.Action
		after.Usage = result.Usage
		ordered := beforeAt.Before(result.CompletedAt)
		after.BeforeWasTimely = &ordered
		post, cancelPost := context.WithTimeout(context.WithoutCancel(ctx), shadowPhaseTimeout)
		if result.Signal != nil && result.ExecutionWalletSHA != "" {
			signal := result.Signal
			input, output := USDCMint, signal.AssetMint
			if signal.Side == "SELL" || signal.Side == "REDUCE" {
				input, output = output, input
			}
			quote := readShadowQuote(post, market, quotes.Request{
				Network: quotes.SolanaMainnet, InputMint: input, OutputMint: output, InAmount: signal.RawAmount,
			}, result.CompletedAt)
			after.ExecutionWalletSHA, after.ExecutionQuote = result.ExecutionWalletSHA, &quote
		}
		after.Quotes = sampleShadowQuotes(post, market, assets, budget, result.CompletedAt)
		after.Comparison = compareShadowEntries(post, market, job, before, result, after.Quotes)
		cancelPost()
		if reference != nil && after.Comparison != nil {
			marks, cancelMarks := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			after.Comparison.sampleReferences(marks, reference, append(after.Quotes, after.Comparison.ExtraQuotes...))
			cancelMarks()
		}
	}
	after.SampledAt = time.Now().UTC()
	var due *time.Time
	var variants []shadowVariantPlan
	hasEntry := false
	if after.Comparison != nil && job.NVDAx == 0 {
		due = &after.Comparison.ExitAt
		for _, entry := range after.Comparison.entries() {
			hasEntry = hasEntry || entry != nil && entry.Buy != nil
		}
		variants = planShadowVariants(job, result, after.Comparison)
	}
	write, cancelWrite = context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancelWrite()
	_, err = store.pool.Exec(write, `WITH recorded AS (
		UPDATE jupiter_research_shadow_windows SET after_observation = $4::jsonb, exit_due_at = $5
		WHERE owner = $1 AND slot_utc = $2 AND job_id = $3 AND after_observation IS NULL
		RETURNING owner, slot_utc, exit_due_at
	), checkpoints AS (
		INSERT INTO jupiter_research_shadow_checkpoints (owner, slot_utc, due_at)
		SELECT owner, slot_utc, exit_due_at - checkpoint * ($7::int * INTERVAL '1 minute')
		FROM recorded CROSS JOIN generate_series(1, $8::int) AS checkpoint WHERE $6::boolean
	)
	INSERT INTO jupiter_research_shadow_entry_variants (owner, slot_utc, name, due_at, exit_due_at, plan)
	SELECT owner, slot_utc, item->>'name', (item->>'due_at')::timestamptz, exit_due_at, item
	FROM recorded CROSS JOIN jsonb_array_elements(COALESCE(NULLIF($9::jsonb, 'null'::jsonb), '[]'::jsonb)) item`,
		job.Owner, job.Slot, job.ID, after, due, hasEntry,
		int(shadowCheckpointInterval/time.Minute), int(shadowHorizon/shadowCheckpointInterval)-1, variants)
	return storeDatabaseError(err)
}

func (store *Postgres) RecentShadowWindows(ctx context.Context, owner string, before *time.Time) ([]ShadowWindow, error) {
	if !validStoreOwner(owner) {
		return nil, ErrStoreInvalid
	}
	rows, err := store.pool.Query(ctx, `SELECT w.slot_utc, w.job_id::text, w.before_observation, w.after_observation, w.exit_observation,
		(SELECT jsonb_agg(jsonb_build_object('due_at', p.due_at, 'observation', p.observation) ORDER BY p.due_at)
		 FROM jupiter_research_shadow_checkpoints p WHERE p.owner = w.owner AND p.slot_utc = w.slot_utc),
		(SELECT jsonb_agg(jsonb_build_object('plan', v.plan, 'entry', v.entry_observation, 'exit', v.exit_observation) ORDER BY v.due_at, v.name)
		 FROM jupiter_research_shadow_entry_variants v WHERE v.owner = w.owner AND v.slot_utc = w.slot_utc)
		FROM jupiter_research_shadow_windows w WHERE w.owner = $1 AND ($2::timestamptz IS NULL OR w.slot_utc < $2)
		ORDER BY w.slot_utc DESC LIMIT 100`, owner, before)
	if err != nil {
		return nil, storeDatabaseError(err)
	}
	defer rows.Close()
	windows := make([]ShadowWindow, 0)
	for rows.Next() {
		var window ShadowWindow
		var checkpoints []shadowCheckpoint
		if err := rows.Scan(&window.Slot, &window.JobID, &window.Before, &window.After, &window.Exit, &checkpoints, &window.EntryExperiments); err != nil {
			return nil, storeDatabaseError(err)
		}
		window.Slot = window.Slot.UTC()
		if len(checkpoints) > 0 {
			experiment, err := shadowExitComparison(window, checkpoints)
			if err != nil {
				return nil, err
			}
			window.ExitExperiment = experiment
		}
		windows = append(windows, window)
	}
	return windows, storeDatabaseError(rows.Err())
}
