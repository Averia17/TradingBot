package jupiter_autotrade

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/goware/pgqueue"
	"github.com/jackc/pgx/v5"

	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/solana_balance"
)

var ErrFollowUpObsolete = errors.New("the follow-up no longer matches an eligible position or entry")

// FollowUpTask is a single instrument check. A nonmatching price schedules the
// next check of the same plan, without occupying a worker between observations.
type FollowUpTask struct {
	Owner       string          `json:"owner"`
	ParentJobID string          `json:"parent_job_id"`
	Symbol      string          `json:"symbol"`
	SecurityID  string          `json:"security_id"`
	Mint        string          `json:"mint"`
	ExpiresAt   time.Time       `json:"expires_at"`
	RequireHeld bool            `json:"require_held"`
	Check       int             `json:"check"`
	Plan        FollowUpPlan    `json:"plan"`
	Parent      *FollowUpParent `json:"parent_decision,omitempty"`
}

func (t FollowUpTask) key() string { return t.ParentJobID + "/" + t.Mint }

func (t FollowUpTask) valid() bool {
	return solana_balance.ValidAddress(t.Owner) && researchUUIDPattern.MatchString(t.ParentJobID) &&
		solana_balance.IsXStockMint(t.Mint) && strings.TrimSuffix(solana_balance.XStockSymbol(t.Mint), "x") == t.Symbol &&
		researchIDPattern.MatchString(t.SecurityID) && !t.ExpiresAt.IsZero() &&
		t.Check > 0 && t.Check <= t.Plan.MaxChecks && t.Plan.valid()
}

type researchNotice struct {
	JobID string `json:"job_id"`
	Brief string `json:"brief"`
}

// The job handler schedules each subsequent check from the model's plan.
// The queue must not redeliver checks using a separate retry policy.
var followUpJob = pgqueue.JobSpec[FollowUpTask]{
	Queue: "jupiter_research_follow_up", PollInterval: time.Second,
	LeaseDuration: 45 * time.Second, FinalizeBuffer: 8 * time.Second,
	HashFn: func(t FollowUpTask) *string {
		key := fmt.Sprintf("%s/%d", t.key(), t.Check)
		if t.Plan.TriggerSource() == IntradayBreakout {
			key += "/intraday"
		}
		return &key
	},
}

var researchNoticeJob = pgqueue.JobSpec[researchNotice]{
	Queue: "jupiter_research_notice", PollInterval: time.Second,
	MaxRetries: 15, RetryDelay: 10 * time.Second, LeaseDuration: 30 * time.Second, FinalizeBuffer: 5 * time.Second,
	HashFn: func(n researchNotice) *string { return &n.JobID },
}

type ResearchNoticeOptions struct {
	WatchEarly  bool
	TradeStatus string
}

// ScheduleResearchFollowUps commits the checks and the recap of the same
// portfolio result, including whether the scheduler staged its proposal.
func (store *Postgres) ScheduleResearchFollowUps(ctx context.Context, job ResearchJob, result ResearchPoll, options ResearchNoticeOptions) error {
	if job.Request.StrategyProfile != portfolioStrategy || job.Request.FollowUpObservation != nil ||
		result.Status != "completed" || result.CompletedAt.IsZero() {
		return nil
	}
	now := time.Now().UTC()
	nextSlot := XStocksResearchSlot(job.Slot).Add(XStocksResearchInterval + XStocksResearchOffset)
	expires := earlierResearchTime(nextSlot, result.CompletedAt.Add(XStocksResearchInterval))
	tx, err := store.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer rollbackFollowUp(tx, ctx)
	early := options.WatchEarly && job.NVDAx == 0 && result.Action == "HOLD"
	var queued, outsideWindow, watched []string
	for _, decision := range result.Decisions {
		plan := decision.FollowUp
		if decision.Action == "SELL" || decision.RouteUnavailable || plan == nil || !plan.valid() ||
			(job.NVDAx != 0 && decision.Symbol != job.ExecutionSymbol) {
			continue
		}
		intraday := plan.TriggerSource() == IntradayBreakout
		if intraday && (!early || decision.Action != "HOLD" || plan.IntervalSeconds < 60) {
			continue
		}
		for _, binding := range job.Request.Bindings {
			if binding.Symbol != decision.Symbol {
				continue
			}
			task := FollowUpTask{Owner: job.Owner, ParentJobID: job.ID, Symbol: binding.Symbol,
				SecurityID: binding.SecurityID, Mint: job.mintForSymbol(binding.Symbol),
				ExpiresAt: expires, RequireHeld: job.NVDAx != 0, Check: 1, Plan: *plan,
				Parent: followUpParent(job.Request.Portfolio.AsOf, decision)}
			runAt := result.CompletedAt.Add(time.Duration(plan.DelaySeconds) * time.Second)
			if !runAt.Before(expires) || !now.Before(expires) {
				outsideWindow = append(outsideWindow, task.Symbol)
				break
			}
			if err := enqueueFollowUp(ctx, store.queue, tx, task, runAt); err != nil {
				return err
			}
			if intraday {
				watched = append(watched, task.Symbol)
			} else {
				queued = append(queued, task.Symbol)
			}
			break
		}
	}
	available, _ := solana_balance.UnreservedAmount(job.USDC, job.ReservedUSDC)
	notice := researchNotice{job.ID, formatResearchNotice(job, result, queued, outsideWindow, watched, expires, available, options.TradeStatus)}
	if _, err := pgqueue.EnqueueTx(ctx, store.queue, tx, researchNoticeJob, notice, pgqueue.WithIgnoreDuplicates()); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func enqueueFollowUp(ctx context.Context, queue *pgqueue.Queue, tx pgx.Tx, task FollowUpTask, runAt time.Time) error {
	if !task.valid() {
		return ErrResearchResultInvalid
	}
	_, err := pgqueue.EnqueueTx(ctx, queue, tx, followUpJob, task, pgqueue.WithRunAt(runAt), pgqueue.WithIgnoreDuplicates())
	return err
}

func followUpParent(asOf time.Time, decision ResearchDecision) *FollowUpParent {
	conditions := make([]string, 0, min(len(decision.Invalidation), 4))
	for _, condition := range decision.Invalidation[:min(len(decision.Invalidation), 4)] {
		conditions = append(conditions, followUpText(condition, 512))
	}
	return &FollowUpParent{DecisionID: decision.ID, Action: decision.Action, AsOf: asOf,
		Thesis: followUpText(decision.Summary, 1024), Invalidation: conditions}
}

func followUpText(value string, limit int) string {
	for end := range value {
		if end >= limit-3 {
			return value[:end] + "…"
		}
	}
	return value
}

func rollbackFollowUp(tx pgx.Tx, ctx context.Context) {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	_ = tx.Rollback(cleanup)
}

var noticeActionPresentation = map[string]struct {
	priority int
	marker   string
}{
	"BUY": {0, "🟢 "}, "SELL": {0, "🔴 "},
	"ADD": {1, "🟢 "}, "REDUCE": {1, "🔴 "},
	"HOLD": {2, ""},
}

func formatResearchNotice(job ResearchJob, result ResearchPoll, queued, outsideWindow, watched []string, expires time.Time, available uint64, status string) string {
	const maxDetailBytes = 3500
	const noticeTime = "02.01 15:04:05 UTC"
	var footer string
	if len(queued) == 0 && len(watched) == 0 {
		footer = "\nДополнительных проверок в этом окне нет."
	}
	if len(queued) != 0 {
		footer = "\nПоставлены задачи дополнительной проверки — " + researchNoticeSymbols(queued, 180)
	}
	if len(outsideWindow) != 0 {
		footer += "\nЗа пределами окна проверки — " + researchNoticeSymbols(outsideWindow, 180)
	}
	if len(watched) != 0 {
		footer += "\nМинутное наблюдение HOLD — " + researchNoticeSymbols(watched, 180)
	}
	footer = "\n" + footer
	bodyLimit := maxDetailBytes - len(footer)
	var brief strings.Builder
	fmt.Fprintf(&brief, "Краткий анализ\n\nПортфель Jupiter · бумаг в анализе %d", len(result.Decisions))
	if !result.StartedAt.IsZero() {
		fmt.Fprintf(&brief, "\nСтарт — %s", result.StartedAt.UTC().Format(noticeTime))
	}
	fmt.Fprintf(&brief, "\nЗавершён — %s", result.CompletedAt.UTC().Format(noticeTime))
	fmt.Fprintf(&brief, "\nСнимок — %s · Свободно — %s USDC", job.Request.Portfolio.AsOf.UTC().Format(noticeTime), settlementDecimal(available, 6))

	decisions := slices.Clone(result.Decisions)
	slices.SortStableFunc(decisions, func(a, b ResearchDecision) int {
		return noticeActionPresentation[a.Action].priority - noticeActionPresentation[b.Action].priority
	})
	var holds []string
	var candidates []ResearchDecision
	for _, decision := range decisions {
		if decision.HoldWatch != nil {
			candidates = append(candidates, decision)
		}
		if decision.Action == "HOLD" {
			holds = append(holds, decision.Symbol)
			continue
		}
		var line strings.Builder
		fmt.Fprintf(&line, "\n\n%s%s · %s\n%s", noticeActionPresentation[decision.Action].marker,
			decision.Symbol, decision.Action, researchTradeNote(decision, result.Signal, status))
		if decision.NotionalUSD != "" {
			fmt.Fprintf(&line, "\nРазмер по анализу — %s USD", decision.NotionalUSD)
		}
		if decision.MinHours > 0 {
			fmt.Fprintf(&line, "\nГоризонт — %d–%d ч", decision.MinHours, decision.MaxHours)
		}
		if summary := safeResearchSummary(decision.Summary); summary != "" {
			line.WriteString("\nПричина — " + researchNoticeText(summary, 340))
		}
		if len(decision.Invalidation) != 0 {
			line.WriteString("\nОтмена идеи — " + researchNoticeText(safeResearchSummary(decision.Invalidation[0]), 190))
		}
		if brief.Len()+line.Len() <= bodyLimit {
			brief.WriteString(line.String())
		}
	}
	if result.Action == "HOLD" {
		brief.WriteString("\n\nПо этому анализу заявок нет.")
	}
	slices.SortFunc(candidates, func(a, b ResearchDecision) int { return a.HoldWatch.Rank - b.HoldWatch.Rank })
	const rankingTitle = "\n\nКандидаты TradingAgents при HOLD"
	for i, candidate := range candidates {
		var entry strings.Builder
		if i == 0 {
			entry.WriteString(rankingTitle)
		}
		watch := candidate.HoldWatch
		deadline := earlierResearchTime(expires, result.CompletedAt.Add(time.Duration(watch.ExpiresAfterSeconds)*time.Second))
		fmt.Fprintf(&entry, "\n%d. %s · до %s UTC", watch.Rank, candidate.Symbol, deadline.UTC().Format("02.01 15:04"))
		switch {
		case candidate.RouteUnavailable:
			entry.WriteString(" · нет маршрута Jupiter")
		case slices.Contains(watched, candidate.Symbol):
			entry.WriteString(" · проверка по минуткам")
		}
		entry.WriteString("\n   Подтверждение — " + researchNoticeText(safeResearchSummary(watch.Confirmation), 210))
		if len(candidate.Invalidation) != 0 {
			entry.WriteString("\n   Отмена идеи — " + researchNoticeText(safeResearchSummary(candidate.Invalidation[0]), 140))
		}
		// Reserve room for the HOLD count and an abbreviated ticker list.
		if brief.Len()+entry.Len() > bodyLimit-95 {
			fmt.Fprintf(&brief, "\nЕщё кандидатов — %d", len(candidates)-i)
			break
		}
		brief.WriteString(entry.String())
	}
	if len(holds) != 0 {
		label := fmt.Sprintf("\n\nHOLD (%d) — ", len(holds))
		brief.WriteString(label + researchNoticeSymbols(holds, min(500, bodyLimit-brief.Len()-len(label))))
	}
	brief.WriteString(footer)
	return brief.String()
}

func researchNoticeText(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	short := strings.TrimSuffix(followUpText(value, limit), "…")
	if split := strings.LastIndexByte(short, ' '); split >= len(short)*3/4 {
		short = short[:split]
	}
	return strings.TrimRight(short, " ,.;:") + "…"
}

func researchNoticeSymbols(symbols []string, limit int) string {
	list := strings.Join(symbols, ", ")
	if len(list) <= limit {
		return list
	}
	size := 0
	for i, symbol := range symbols {
		if i != 0 {
			size += 2
		}
		size += len(symbol)
		if size+len(fmt.Sprintf(" · ещё %d", len(symbols)-i-1)) > limit {
			if i == 0 {
				return "…"
			}
			return strings.Join(symbols[:i], ", ") + fmt.Sprintf(" · ещё %d", len(symbols)-i)
		}
	}
	return list
}

func researchTradeNote(decision ResearchDecision, signal *Signal, status string) string {
	if decision.RouteUnavailable {
		return "Заявка не создана · нет разрешённого маршрута Jupiter"
	}
	if signal == nil || signal.ID != decision.ID {
		return "Заявка не создана"
	}
	switch status {
	case "awaiting_approval":
		note := "Ждёт подтверждения"
		if amount, ok := quotes.PositiveAmount(signal.RawAmount); ok && (signal.Side == "BUY" || signal.Side == "ADD") {
			note += " · " + settlementDecimal(amount, 6) + " USDC"
		}
		return note
	case "settled":
		return "Исполнено"
	case "pending", "already_claimed":
		return "Ожидается сверка исполнения"
	case "wallet_changed":
		return "Заявка не создана · кошелёк или актуальность решения изменились"
	case "candidate_rejected", "research_rejected":
		return "Заявка отклонена проверкой"
	case "review_unconfirmed":
		return "Создание заявки не подтверждено"
	case "review_unavailable", "mode_changed":
		return "Заявка недоступна · проверьте режим торговли и открытое предложение"
	default:
		return "Заявка не создана"
	}
}

type followUpHandler struct {
	store    *Postgres
	prepare  func(context.Context, FollowUpTask) (*ResearchJob, error)
	start    func(context.Context, ResearchJob) error
	observer FollowUpResultObserver
}

func (store *Postgres) RunResearchFollowUps(ctx context.Context,
	prepare func(context.Context, FollowUpTask) (*ResearchJob, error),
	start func(context.Context, ResearchJob) error,
	notify func(context.Context, string, string) error,
	observer ...FollowUpResultObserver,
) error {
	worker := pgqueue.NewWorker(store.queue, pgqueue.WithReapInterval(5*time.Second))
	var followUpObserver FollowUpResultObserver
	if len(observer) != 0 {
		followUpObserver = observer[0]
	}
	if err := pgqueue.Register(worker, followUpJob, followUpHandler{store, prepare, start, followUpObserver}); err != nil {
		return err
	}
	if err := pgqueue.Register(worker, researchNoticeJob, researchNoticeHandler{notify}); err != nil {
		return err
	}
	if len(observer) != 0 {
		if err := pgqueue.Register(worker, followUpResultJob, followUpResultHandler{store, observer[0]}); err != nil {
			return err
		}
		if err := pgqueue.Register(worker, followUpOutcomeJob, followUpOutcomeHandler{store, observer[0].Market}); err != nil {
			return err
		}
	}
	return worker.Start(ctx)
}

type researchNoticeHandler struct {
	notify func(context.Context, string, string) error
}

func (h researchNoticeHandler) RunTask(ctx context.Context, job *pgqueue.Job[researchNotice]) pgqueue.Result {
	n := job.Payload
	if err := h.notify(ctx, n.JobID, n.Brief); err != nil {
		return pgqueue.Retry(err)
	}
	return pgqueue.Done()
}

func (h followUpHandler) RunTask(ctx context.Context, job *pgqueue.Job[FollowUpTask]) pgqueue.Result {
	task := job.Payload
	if !task.valid() {
		return pgqueue.Fail(ErrResearchResultInvalid)
	}
	checkedAt := time.Now().UTC()
	if !checkedAt.Before(task.ExpiresAt) {
		return pgqueue.Done()
	}
	ctx, cancel := context.WithDeadline(ctx, task.ExpiresAt)
	defer cancel()
	var raw []byte
	err := h.store.pool.QueryRow(ctx, `SELECT job FROM jupiter_research_follow_up_handoffs
		WHERE follow_up_key=$1`, task.key()).Scan(&raw)
	if !errors.Is(err, pgx.ErrNoRows) && err != nil {
		return h.advance(ctx, task, checkedAt, err)
	}
	if raw == nil {
		research, err := h.prepare(ctx, task)
		if errors.Is(err, ErrFollowUpObsolete) {
			return pgqueue.Done()
		}
		if err != nil || research == nil {
			return h.advance(ctx, task, checkedAt, err)
		}
		if !research.valid() || research.Request.FollowUpObservation == nil ||
			research.Request.FollowUpObservation.Trigger.TriggerSource() != task.Plan.TriggerSource() {
			return pgqueue.Fail(ErrResearchResultInvalid)
		}
		payload, err := json.Marshal(research)
		if err != nil {
			return pgqueue.Fail(err)
		}
		// Store the exact HTTP request before an ambiguous submit. Every
		// redelivery uses the original hash and snapshot.
		var sample []byte
		if task.Plan.TriggerSource() == IntradayBreakout && h.observer.Market != nil && h.observer.EarlyShadowUSDC != "" {
			quoteCtx, stopQuotes := context.WithTimeout(ctx, 8*time.Second)
			quotes := sampleShadowQuotes(quoteCtx, h.observer.Market, []ShadowAsset{{Symbol: task.Symbol, Mint: task.Mint}},
				h.observer.EarlyShadowUSDC, research.Request.FollowUpObservation.ArchiveEvent.IngestedAt)
			stopQuotes()
			sample, err = json.Marshal(quotes[0])
			if err != nil {
				return pgqueue.Fail(err)
			}
		}
		raw, err = h.recordHandoff(ctx, task, payload, sample)
		if err != nil {
			return h.advance(ctx, task, checkedAt, err)
		}
	}
	var research ResearchJob
	if json.Unmarshal(raw, &research) != nil || !research.valid() || research.Owner != task.Owner ||
		research.Request.FollowUpObservation == nil || research.Request.FollowUpObservation.ParentJobID != task.ParentJobID ||
		research.mintForSymbol(task.Symbol) != task.Mint {
		return pgqueue.Fail(ErrResearchResultInvalid)
	}
	if ctx.Err() != nil || !time.Now().Before(research.ValidUntil) {
		return pgqueue.Done()
	}
	if err := h.start(ctx, research); err != nil {
		if errors.Is(err, ErrFollowUpObsolete) {
			return pgqueue.Done()
		}
		if errors.Is(err, ErrResearchJobConflict) || errors.Is(err, ErrResearchResultInvalid) {
			return pgqueue.Fail(err)
		}
		return h.advance(ctx, task, checkedAt, err)
	}
	slog.Info("Jupiter follow-up research queued", "job_id", research.ID, "parent_job_id", task.ParentJobID, "symbol", task.Symbol)
	return pgqueue.Done()
}

func (h followUpHandler) recordHandoff(ctx context.Context, task FollowUpTask, payload, sample []byte) ([]byte, error) {
	tx, err := h.store.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer rollbackFollowUp(tx, ctx)
	var raw []byte
	var persistedID string
	err = tx.QueryRow(ctx, `INSERT INTO jupiter_research_follow_up_handoffs
		(follow_up_key, job, expires_at, shadow_quotes) VALUES ($1, $2, $3, $4)
		ON CONFLICT (follow_up_key) DO UPDATE SET follow_up_key=EXCLUDED.follow_up_key
		RETURNING job, job->>'id'`, task.key(), payload, task.ExpiresAt, sample).Scan(&raw, &persistedID)
	if err != nil {
		return nil, err
	}
	if h.observer.Read != nil {
		if _, err := pgqueue.EnqueueTx(ctx, h.store.queue, tx, followUpResultJob,
			followUpResultTask{JobID: persistedID, Key: task.key()}, pgqueue.WithIgnoreDuplicates()); err != nil {
			return nil, err
		}
	}
	return raw, tx.Commit(ctx)
}

func (h followUpHandler) advance(ctx context.Context, task FollowUpTask, checkedAt time.Time, cause error) pgqueue.Result {
	next := checkedAt.Add(time.Duration(task.Plan.IntervalSeconds) * time.Second)
	if task.Check == task.Plan.MaxChecks || !next.Before(task.ExpiresAt) || !time.Now().Before(task.ExpiresAt) {
		if cause != nil {
			return pgqueue.Fail(cause)
		}
		return pgqueue.Done()
	}
	task.Check++
	if _, err := pgqueue.Enqueue(ctx, h.store.queue, followUpJob, task, pgqueue.WithRunAt(next),
		pgqueue.WithIgnoreDuplicates()); err != nil {
		return pgqueue.Fail(errors.Join(cause, err))
	}
	return pgqueue.Done()
}
