package jupiter_autotrade

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"time"

	"github.com/goware/pgqueue"
	"github.com/jackc/pgx/v5"

	"tradingbot/venue-quotes/internal/quotes"
)

type outcomeBalances struct {
	CashRaw  string `json:"cash_usdc_raw"`
	AssetRaw string `json:"asset_raw"`
}

type FollowUpNAVComparison struct {
	HoldReturnBPS   string `json:"hold_return_bps,omitempty"`
	FollowReturnBPS string `json:"follow_up_return_bps,omitempty"`
	ExcessBPS       string `json:"follow_up_minus_hold_bps,omitempty"`
}

// CompareFollowUpNAV normalizes both hypothetical outcomes to the same
// initial account value. Every amount is exact USDC in the same units.
func CompareFollowUpNAV(initialRaw, holdRaw, followRaw string) (FollowUpNAVComparison, bool) {
	initial, ok := new(big.Int).SetString(initialRaw, 10)
	hold, holdOK := new(big.Int).SetString(holdRaw, 10)
	follow, followOK := new(big.Int).SetString(followRaw, 10)
	if !ok || initial.Sign() <= 0 || !holdOK || hold.Sign() < 0 || !followOK || follow.Sign() < 0 {
		return FollowUpNAVComparison{}, false
	}
	delta := new(big.Int).Sub(follow, hold)
	excess := new(big.Rat).SetFrac(delta.Mul(delta, big.NewInt(10000)), initial)
	return FollowUpNAVComparison{
		HoldReturnBPS:   shadowReturnBPS(initialRaw, holdRaw).FloatString(4),
		FollowReturnBPS: shadowReturnBPS(initialRaw, followRaw).FloatString(4),
		ExcessBPS:       excess.FloatString(4),
	}, true
}

type followUpOutcome struct {
	JobID           string          `json:"job_id"`
	Owner           string          `json:"owner"`
	Symbol          string          `json:"symbol"`
	Mint            string          `json:"mint"`
	Action          string          `json:"action"`
	HorizonHours    int             `json:"horizon_hours"`
	DueAt           time.Time       `json:"due_at"`
	Status          string          `json:"status"`
	Hold            outcomeBalances `json:"hold"`
	Follow          outcomeBalances `json:"follow"`
	StartEquityRaw  string          `json:"start_equity_usdc_raw,omitempty"`
	StartHold       *shadowQuote    `json:"start_hold_quote,omitempty"`
	ProposedTrade   *shadowQuote    `json:"proposed_trade_quote,omitempty"`
	EndHold         *shadowQuote    `json:"end_hold_quote,omitempty"`
	EndFollow       *shadowQuote    `json:"end_follow_quote,omitempty"`
	HoldEquityRaw   string          `json:"hold_equity_usdc_raw,omitempty"`
	FollowEquityRaw string          `json:"follow_equity_usdc_raw,omitempty"`
	FollowUpNAVComparison
}

type followUpOutcomeJobPayload struct {
	JobID string `json:"job_id"`
}

var followUpOutcomeJob = pgqueue.JobSpec[followUpOutcomeJobPayload]{
	Queue: "jupiter_research_follow_up_outcome", PollInterval: 5 * time.Second,
	MaxRetries: 3, RetryDelay: 10 * time.Second, LeaseDuration: 45 * time.Second, FinalizeBuffer: 8 * time.Second,
	HashFn: func(t followUpOutcomeJobPayload) *string { return &t.JobID },
}

func captureFollowUpBaseline(ctx context.Context, market ShadowQuoter, job ResearchJob, result ResearchPoll) followUpOutcome {
	base := outcomeBalances{strconv.FormatUint(job.USDC, 10), strconv.FormatUint(job.NVDAx, 10)}
	out := followUpOutcome{JobID: job.ID, Owner: job.Owner, Symbol: job.ExecutionSymbol,
		Mint: job.mintForSymbol(job.ExecutionSymbol), Action: result.Action, Hold: base, Follow: base,
		DueAt: result.CompletedAt, Status: "invalid_horizon"}
	if len(result.Decisions) != 1 {
		return out
	}
	out.HorizonHours = result.Decisions[0].MaxHours
	if out.HorizonHours <= 0 || int64(out.HorizonHours) > math.MaxInt64/int64(time.Hour) {
		return out
	}
	out.DueAt = result.CompletedAt.Add(time.Duration(out.HorizonHours) * time.Hour)
	out.Status = "baseline_window_missed"
	cutoff := earlierResearchTime(result.CompletedAt.Add(shadowEntryWindow), result.ExpiresAt)
	if !time.Now().Before(cutoff) {
		return out
	}
	sampling, cancel := context.WithDeadline(ctx, cutoff)
	defer cancel()
	ref := result.CompletedAt
	var ok bool
	out.Status = "baseline_quote_unavailable"
	out.StartHold, out.StartEquityRaw, ok = valueOutcomeBalances(sampling, market, out.Mint, base, ref, cutoff)
	if !ok || out.StartEquityRaw == "0" {
		return out
	}
	if result.Action != "HOLD" {
		out.Status = "trade_quote_unavailable"
		out.Follow, out.ProposedTrade, ok = quoteOutcomeTrade(sampling, market, out.Mint, result, base, cutoff)
		if !ok {
			return out
		}
		if out.StartHold != nil && !shadowNear(out.StartHold.Quote.ObservedAt, out.ProposedTrade.Quote.ObservedAt, shadowSideSkew) {
			out.Status = "quote_times_unaligned"
			return out
		}
	}
	out.Status = "pending"
	return out
}

func quoteOutcomeTrade(ctx context.Context, market ShadowQuoter, mint string, result ResearchPoll,
	base outcomeBalances, cutoff time.Time,
) (outcomeBalances, *shadowQuote, bool) {
	amount, ok := quotes.PositiveAmount(result.OutcomeAmountRaw)
	cash, cashOK := new(big.Int).SetString(base.CashRaw, 10)
	asset, assetOK := new(big.Int).SetString(base.AssetRaw, 10)
	if !ok || !cashOK || !assetOK {
		return base, nil, false
	}
	isBuy := result.Action == "BUY" || result.Action == "ADD"
	input, output := mint, USDCMint
	if isBuy {
		input, output = USDCMint, mint
	}
	quote := readShadowQuote(ctx, market, quotes.Request{Network: quotes.SolanaMainnet,
		InputMint: input, OutputMint: output, InAmount: result.OutcomeAmountRaw}, result.CompletedAt)
	if quote.Quote == nil || !quote.Quote.ObservedAt.Before(cutoff) {
		return base, &quote, false
	}
	in := new(big.Int).SetUint64(amount)
	out, _ := new(big.Int).SetString(quote.Quote.OutAmount, 10)
	if isBuy {
		cash.Sub(cash, in)
		asset.Add(asset, out)
	} else {
		asset.Sub(asset, in)
		cash.Add(cash, out)
	}
	if cash.Sign() < 0 || asset.Sign() < 0 || !asset.IsUint64() {
		return base, &quote, false
	}
	return outcomeBalances{cash.String(), asset.String()}, &quote, true
}

func valueOutcomeBalances(ctx context.Context, market ShadowQuoter, mint string, book outcomeBalances, from, until time.Time) (*shadowQuote, string, bool) {
	cash, ok := new(big.Int).SetString(book.CashRaw, 10)
	if !ok || cash.Sign() < 0 {
		return nil, "", false
	}
	if book.AssetRaw == "0" {
		return nil, cash.String(), true
	}
	quote := readShadowQuote(ctx, market, quotes.Request{Network: quotes.SolanaMainnet,
		InputMint: mint, OutputMint: USDCMint, InAmount: book.AssetRaw}, from)
	if quote.Quote == nil || !quote.Quote.ObservedAt.Before(until) {
		return &quote, "", false
	}
	proceeds, _ := new(big.Int).SetString(quote.Quote.OutAmount, 10)
	return &quote, cash.Add(cash, proceeds).String(), true
}

func (store *Postgres) recordFollowUpBaseline(ctx context.Context, tx pgx.Tx, out followUpOutcome) error {
	raw, err := json.Marshal(out)
	if err != nil {
		return err
	}
	var measuredAt *time.Time
	if out.Status != "pending" {
		now := time.Now().UTC()
		measuredAt = &now
	}
	insert, err := tx.Exec(ctx, `INSERT INTO jupiter_research_follow_up_outcomes
		(job_id, owner, due_at, measurement, measured_at) VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (job_id) DO NOTHING`, out.JobID, out.Owner, out.DueAt, raw, measuredAt)
	if err != nil || insert.RowsAffected() == 0 {
		return err
	}
	if measuredAt != nil {
		_, err = pgqueue.EnqueueTx(ctx, store.queue, tx, researchNoticeJob,
			researchNotice{out.JobID + ":outcome", followUpOutcomeBrief(out)}, pgqueue.WithIgnoreDuplicates())
		return err
	}
	_, err = pgqueue.EnqueueTx(ctx, store.queue, tx, followUpOutcomeJob,
		followUpOutcomeJobPayload{out.JobID}, pgqueue.WithRunAt(out.DueAt), pgqueue.WithIgnoreDuplicates())
	return err
}

type followUpOutcomeHandler struct {
	store  *Postgres
	market ShadowQuoter
}

func (h followUpOutcomeHandler) RunTask(ctx context.Context, task *pgqueue.Job[followUpOutcomeJobPayload]) pgqueue.Result {
	var raw []byte
	err := h.store.pool.QueryRow(ctx, `SELECT measurement FROM jupiter_research_follow_up_outcomes
		WHERE job_id=$1 AND measured_at IS NULL`, task.Payload.JobID).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return pgqueue.Done()
	}
	if err != nil {
		return pgqueue.Retry(err)
	}
	var out followUpOutcome
	if err := json.Unmarshal(raw, &out); err != nil {
		return pgqueue.Fail(err)
	}
	if time.Now().Before(out.DueAt) {
		return pgqueue.Retry(nil)
	}
	out.measure(ctx, h.market)
	if (out.Status == "horizon_quote_unavailable" || out.Status == "quote_times_unaligned") &&
		task.Task.Try <= followUpOutcomeJob.MaxRetries &&
		time.Now().Add(time.Duration(task.Task.Try)*followUpOutcomeJob.RetryDelay).Before(out.DueAt.Add(shadowExitWindow)) {
		return pgqueue.Retry(nil)
	}
	raw, err = json.Marshal(out)
	if err != nil {
		return pgqueue.Fail(err)
	}
	tx, err := h.store.pool.Begin(ctx)
	if err != nil {
		return pgqueue.Retry(err)
	}
	defer rollbackFollowUp(tx, ctx)
	update, err := tx.Exec(ctx, `UPDATE jupiter_research_follow_up_outcomes SET measurement=$2, measured_at=clock_timestamp()
		WHERE job_id=$1 AND measured_at IS NULL`, out.JobID, raw)
	if err != nil {
		return pgqueue.Retry(err)
	}
	if update.RowsAffected() != 0 {
		if _, err := pgqueue.EnqueueTx(ctx, h.store.queue, tx, researchNoticeJob,
			researchNotice{out.JobID + ":outcome", followUpOutcomeBrief(out)}, pgqueue.WithIgnoreDuplicates()); err != nil {
			return pgqueue.Retry(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return pgqueue.Retry(err)
	}
	return pgqueue.Done()
}

func (o *followUpOutcome) measure(ctx context.Context, market ShadowQuoter) {
	now := time.Now().UTC()
	until := o.DueAt.Add(shadowExitWindow)
	o.Status = "measurement_window_missed"
	if now.Before(o.DueAt) || !now.Before(until) {
		return
	}
	if (o.Hold.AssetRaw != "0" || o.Follow.AssetRaw != "0") &&
		(!XStocksResearchOpen(o.DueAt) || !XStocksResearchOpen(now)) {
		o.Status = "market_closed"
		return
	}
	sampling, cancel := context.WithDeadline(ctx, until)
	defer cancel()
	var ok bool
	o.Status = "horizon_quote_unavailable"
	o.EndHold, o.HoldEquityRaw, ok = valueOutcomeBalances(sampling, market, o.Mint, o.Hold, o.DueAt, until)
	if !ok {
		return
	}
	if o.Hold == o.Follow {
		o.EndFollow, o.FollowEquityRaw = o.EndHold, o.HoldEquityRaw
	} else if o.EndHold != nil && o.Hold.AssetRaw == o.Follow.AssetRaw {
		proceeds, _ := new(big.Int).SetString(o.EndHold.Quote.OutAmount, 10)
		cash, _ := new(big.Int).SetString(o.Follow.CashRaw, 10)
		o.EndFollow, o.FollowEquityRaw = o.EndHold, cash.Add(cash, proceeds).String()
	} else {
		o.EndFollow, o.FollowEquityRaw, ok = valueOutcomeBalances(sampling, market, o.Mint, o.Follow, o.DueAt, until)
		if !ok {
			return
		}
	}
	if o.EndHold != nil && o.EndFollow != nil &&
		!shadowNear(o.EndHold.Quote.ObservedAt, o.EndFollow.Quote.ObservedAt, shadowSideSkew) {
		o.Status = "quote_times_unaligned"
		return
	}
	o.FollowUpNAVComparison, ok = CompareFollowUpNAV(o.StartEquityRaw, o.HoldEquityRaw, o.FollowEquityRaw)
	if !ok {
		o.Status = "invalid_measurement"
		return
	}
	o.Status = "measured"
}

func followUpOutcomeBrief(o followUpOutcome) string {
	if o.Status == "measured" {
		return fmt.Sprintf("Замер повторного анализа · %s\nГоризонт — %d ч\n%s — %s б.п. · Удержание — %s б.п.\nРазница — %s б.п.\nОценка по котировкам Jupiter в USDC. Сетевые сборы и расходы модели не включены.",
			o.Symbol, o.HorizonHours, o.Action, o.FollowReturnBPS, o.HoldReturnBPS, o.ExcessBPS)
	}
	cause := map[string]string{
		"invalid_horizon":            "модель не указала пригодный горизонт",
		"baseline_window_missed":     "пропущено окно исходной котировки",
		"baseline_quote_unavailable": "не удалось оценить исходную позицию",
		"trade_quote_unavailable":    "нет котировки для предложенного объёма",
		"measurement_window_missed":  "пропущено окно замера",
		"market_closed":              "на горизонте рынок был закрыт",
		"horizon_quote_unavailable":  "нет подтверждённой котировки на горизонте",
		"invalid_measurement":        "неполные данные для сравнения",
		"quote_times_unaligned":      "котировки получены в разное время",
	}[o.Status]
	return fmt.Sprintf("Замер повторного анализа · %s\nРезультат недоступен — %s.", o.Symbol, cause)
}
