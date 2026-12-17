package jupiter_autotrade

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/goware/pgqueue"

	"tradingbot/venue-quotes/internal/solana_balance"
)

type FollowUpResultObserver struct {
	Read            func(context.Context, ResearchJob) (ResearchPoll, error)
	Market          ShadowQuoter
	EarlyShadowUSDC string
}

func (store *Postgres) FollowUpShadowQuotes(ctx context.Context, owner, jobID string) (json.RawMessage, error) {
	if !solana_balance.ValidAddress(owner) || !researchUUIDPattern.MatchString(jobID) {
		return nil, ErrStoreInvalid
	}
	var observation json.RawMessage
	err := store.pool.QueryRow(ctx, `SELECT jsonb_build_object('job_id', job->>'id', 'symbol', job->>'execution_symbol',
		'trigger', job#>'{request,follow_up_observation,archive_event}', 'quotes', shadow_quotes)
		FROM jupiter_research_follow_up_handoffs
		WHERE job->>'owner'=$1 AND job->>'id'=$2 AND shadow_quotes IS NOT NULL`, owner, jobID).Scan(&observation)
	return observation, err
}

type followUpResultTask struct {
	JobID string `json:"job_id"`
	Key   string `json:"handoff_key"`
	Poll  int    `json:"poll,omitempty"`
}

// Polls read the existing job receipt without changing the model's schedule.
const followUpReceiptInterval = 5 * time.Second

var followUpResultJob = pgqueue.JobSpec[followUpResultTask]{
	Queue: "jupiter_research_follow_up_result", PollInterval: time.Second,
	MaxRetries: 5, RetryDelay: 2 * time.Second, LeaseDuration: 45 * time.Second, FinalizeBuffer: 8 * time.Second,
	HashFn: func(t followUpResultTask) *string {
		key := fmt.Sprintf("%s/%d", t.JobID, t.Poll)
		return &key
	},
}

type followUpResultHandler struct {
	store    *Postgres
	observer FollowUpResultObserver
}

func (h followUpResultHandler) RunTask(ctx context.Context, task *pgqueue.Job[followUpResultTask]) pgqueue.Result {
	id := task.Payload.JobID
	var raw []byte
	if err := h.store.pool.QueryRow(ctx, `SELECT job FROM jupiter_research_follow_up_handoffs
		WHERE follow_up_key=$1`, task.Payload.Key).Scan(&raw); err != nil {
		return pgqueue.Retry(err)
	}
	var job ResearchJob
	if json.Unmarshal(raw, &job) != nil || !job.valid() || job.ID != id || job.Request.FollowUpObservation == nil {
		return pgqueue.Fail(ErrResearchResultInvalid)
	}
	result, err := h.observer.Read(ctx, job)
	if err != nil {
		if time.Now().Before(job.ValidUntil) {
			return h.waitForReceipt(ctx, task.Payload, job.ValidUntil)
		}
		result.Status = "unconfirmed"
	}
	if result.Status == "queued" || result.Status == "leased" {
		if time.Now().Before(job.ValidUntil) {
			return h.waitForReceipt(ctx, task.Payload, job.ValidUntil)
		}
		result.Status = "expired"
	}
	brief := followUpResultBrief(job, result)
	var measurement *followUpOutcome
	if result.Status == "completed" && h.observer.Market != nil {
		sample := captureFollowUpBaseline(ctx, h.observer.Market, job, result)
		measurement = &sample
	}
	tx, err := h.store.pool.Begin(ctx)
	if err != nil {
		return pgqueue.Retry(err)
	}
	defer rollbackFollowUp(tx, ctx)
	if measurement != nil {
		if err := h.store.recordFollowUpBaseline(ctx, tx, *measurement); err != nil {
			return pgqueue.Retry(err)
		}
	}
	if _, err := pgqueue.EnqueueTx(ctx, h.store.queue, tx, researchNoticeJob, researchNotice{id, brief},
		pgqueue.WithIgnoreDuplicates()); err != nil {
		return pgqueue.Retry(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return pgqueue.Retry(err)
	}
	return pgqueue.Done()
}

func (h followUpResultHandler) waitForReceipt(ctx context.Context, task followUpResultTask, expires time.Time) pgqueue.Result {
	task.Poll++
	runAt := earlierResearchTime(time.Now().UTC().Add(followUpReceiptInterval), expires)
	if _, err := pgqueue.Enqueue(ctx, h.store.queue, followUpResultJob, task,
		pgqueue.WithRunAt(runAt), pgqueue.WithIgnoreDuplicates()); err != nil {
		return pgqueue.Retry(err)
	}
	return pgqueue.Done()
}

func followUpResultBrief(job ResearchJob, result ResearchPoll) string {
	o := job.Request.FollowUpObservation
	trigger := "наступило время проверки"
	switch o.Trigger.TriggerSource() {
	case "jupiter_bid":
		trigger = "индикативный bid Jupiter $" + o.ObservedPriceUSD
	case "session_close":
		trigger = "закрытие регулярной сессии $" + o.ArchiveEvent.PriceUSD
	case "sec_earnings":
		trigger = "опубликована отчётность SEC " + o.ArchiveEvent.RecordID
	case IntradayBreakout:
		trigger = "закрылась минута выше максимума предыдущих 30 минут и VWAP · $" + o.ArchiveEvent.PriceUSD
	}
	brief := fmt.Sprintf("Повторный анализ TradingAgents · %s\nПовод — %s", job.ExecutionSymbol, trigger)
	if result.Status != "completed" || len(result.Decisions) != 1 {
		switch result.Status {
		case "failed":
			return brief + "\nАнализ завершился ошибкой."
		case "expired":
			return brief + "\nЧасовое окно закончилось до получения результата."
		default:
			return brief + "\nРезультат не удалось подтвердить."
		}
	}
	decision := result.Decisions[0]
	if o.ParentDecision != nil {
		brief += "\nБыло " + o.ParentDecision.Action + " → стало " + decision.Action
	} else {
		brief += "\nРешение — " + decision.Action
	}
	if summary := safeResearchSummary(decision.Summary); summary != "" {
		brief += "\n" + followUpText(summary, 1024)
	}
	return brief
}

func safeResearchSummary(summary string) string {
	return strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, summary)), " ")
}
