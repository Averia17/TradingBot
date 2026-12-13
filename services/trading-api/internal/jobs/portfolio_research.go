package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"

	"tradingbot/trading-api/internal/contract"
)

const MaxPortfolioResearchTargets = 30

var (
	reportSecurityID     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	reportInstrumentPart = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9:._-]{0,127}$`)
)

// ReportTarget identifies either a watched security or an exact held instrument.
type ReportTarget struct {
	Symbol          string `json:"symbol,omitempty"`
	SecurityID      string `json:"security_id,omitempty"`
	InstrumentID    string `json:"instrument_id,omitempty"`
	RegistryVersion string `json:"registry_version,omitempty"`
	Decimals        int    `json:"decimals"`
}

func (t ReportTarget) valid() bool {
	if t.InstrumentID != "" {
		return t.Symbol == "" && t.SecurityID == "" && reportInstrumentPart.MatchString(t.InstrumentID) &&
			reportInstrumentPart.MatchString(t.RegistryVersion) && t.Decimals >= 0 && t.Decimals <= 18
	}
	return contract.CheckSymbols([]string{t.Symbol}) == nil && reportSecurityID.MatchString(t.SecurityID) &&
		t.RegistryVersion == "" && t.Decimals == 0
}

type PortfolioResearch struct {
	Latest        *CompletedPaperResearch
	ByTarget      []*CompletedPaperResearch // Entries follow target order. Nil means the target has no report.
	LatestRefresh *PortfolioRefreshReceipt
}

// ReadPortfolioResearch selects archived provider results from durable owner
// dispatches and standalone refreshes in the same read-only snapshot.
func (s *Store) ReadPortfolioResearch(ctx context.Context, accountID, registrySHA string, targets []ReportTarget) (PortfolioResearch, error) {
	if !paperDispatchUUID.MatchString(accountID) || !registryDigest.MatchString(registrySHA) || len(targets) > MaxPortfolioResearchTargets {
		return PortfolioResearch{}, errors.New("invalid portfolio research scope")
	}
	for _, target := range targets {
		if !target.valid() {
			return PortfolioResearch{}, errors.New("invalid portfolio research target")
		}
	}
	if targets == nil {
		targets = []ReportTarget{}
	}
	targetJSON, err := json.Marshal(targets)
	if err != nil {
		return PortfolioResearch{}, err
	}
	selection := PortfolioResearch{ByTarget: make([]*CompletedPaperResearch, len(targets))}
	err = pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, selectPortfolioResearchIDs, accountID, registrySHA, targetJSON, ProviderAnalysisMode)
		if err != nil {
			return fmt.Errorf("select portfolio research: %w", err)
		}
		matches, err := pgx.CollectRows(rows, pgx.RowToStructByPos[portfolioResearchMatch])
		if err != nil {
			return fmt.Errorf("read portfolio research matches: %w", err)
		}
		byID := make(map[string]*CompletedPaperResearch, len(matches))
		remaining := maxResearchReplayBytes
		for _, match := range matches {
			receipt := byID[match.JobID]
			if receipt == nil {
				item, err := readCompletedPaperResearch(ctx, tx, match.JobID)
				if err != nil {
					return err
				}
				if item.Dispatch == nil || item.Dispatch.AccountID != accountID {
					return errors.New("portfolio research did not match its owner account")
				}
				remaining -= len(item.Job.Request) + len(item.Result.Payload) + len(item.Dispatch.Request)
				if remaining < 0 {
					return errors.New("portfolio research selection exceeds its payload limit")
				}
				receipt = &item
				byID[match.JobID] = receipt
			}
			if match.Position == 0 {
				selection.Latest = receipt
			} else {
				selection.ByTarget[match.Position-1] = receipt
			}
		}
		selection.LatestRefresh, err = readLatestPortfolioRefresh(ctx, tx, accountID, registrySHA)
		return err
	})
	if err != nil {
		return PortfolioResearch{}, err
	}
	return selection, nil
}

func readLatestPortfolioRefresh(ctx context.Context, tx pgx.Tx, accountID, registrySHA string) (*PortfolioRefreshReceipt, error) {
	var id string
	var snapshotAt, marketAsOf time.Time
	err := tx.QueryRow(ctx, `SELECT j.id::text, p.snapshot_at, p.market_as_of
		FROM research_portfolio_refresh p JOIN research_jobs j ON j.id=p.job_id
		JOIN research_job_results r ON r.job_id=j.id AND r.attempt=j.attempt_count
		WHERE p.account_id=$1 AND j.identity_registry_sha256=$2 AND j.analysis_mode=$3 AND j.status='completed'
		ORDER BY p.snapshot_at DESC, r.completed_at DESC, j.id DESC LIMIT 1`,
		accountID, registrySHA, ProviderAnalysisMode).Scan(&id, &snapshotAt, &marketAsOf)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("select completed portfolio refresh: %w", err)
	}
	receipt, err := readPortfolioRefreshReceipt(ctx, tx, id, snapshotAt, marketAsOf)
	if err != nil {
		return nil, err
	}
	return &receipt, nil
}

type portfolioResearchMatch struct {
	Position int
	JobID    string
}

// Position zero selects the portfolio-wide result. Remaining positions select
// their newest exact match by immutable snapshot cutoff, then durable receipt.
// PostgreSQL 17 preserves the sort order of the materialized candidates, so
// each target can stop at its first match without sorting the archive again.
const selectPortfolioResearchIDs = `WITH candidates AS MATERIALIZED (
	SELECT j.id, r.completed_at, (convert_from(s.payload, 'UTF8')::jsonb->>'as_of')::timestamptz AS snapshot_at,
		convert_from(j.request, 'UTF8')::jsonb->'security_bindings' AS securities,
		convert_from(d.request, 'UTF8')::jsonb#>'{identity_binding,security_bindings}' AS instruments
	FROM research_paper_dispatch d
	JOIN research_jobs j ON j.id = d.job_id
	JOIN research_snapshots s ON s.id = j.snapshot_id
	JOIN research_job_results r ON r.job_id = j.id AND r.attempt = j.attempt_count
	WHERE d.account_id = $1 AND j.identity_registry_sha256 = $2 AND j.analysis_mode = $4 AND j.status = 'completed'
	ORDER BY snapshot_at DESC, r.completed_at DESC, j.id DESC
), requested AS MATERIALIZED (
	SELECT 0::bigint AS position, false AS held, NULL::jsonb AS binding
	UNION ALL
	SELECT ordinality, target ? 'instrument_id',
		CASE WHEN target ? 'instrument_id' THEN jsonb_build_array(jsonb_build_object('instrument', target))
			ELSE jsonb_build_array(target - 'decimals') END
	FROM jsonb_array_elements($3::jsonb) WITH ORDINALITY AS item(target, ordinality)
)
SELECT t.position, match.id::text FROM requested t
JOIN LATERAL (
	SELECT c.id FROM candidates c
	WHERE CASE
		WHEN t.position = 0 THEN true
		WHEN t.held THEN c.instruments @> t.binding
		ELSE c.securities @> t.binding
	END
	ORDER BY c.snapshot_at DESC, c.completed_at DESC, c.id DESC
	LIMIT 1
) match ON true`
