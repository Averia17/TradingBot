package tests

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"tradingbot/venue-quotes/internal/jupiter_autotrade"
)

func TestResearchFollowUpQueue(t *testing.T) {
	dsn := fixtureJournalURL(t)
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	if err := jupiter_autotrade.MigratePostgres(ctx, dsn); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	_, _, profiles := shadowResearchJob(t, now, 0)
	config := profiles[0]
	config.TradableMints = []string{nvdaMint, shadowAppleMint}
	wallet := jupiter_autotrade.ResearchSnapshot{
		Owner: fixtureOwner, SnapshotSHA256: strings.Repeat("a", 64),
		AsOf: now, Slot: jupiter_autotrade.XStocksResearchSlot(now), MarkObservedAt: now,
		USDC: 100_000_000, USDCUSD: "1",
	}
	parent, err := jupiter_autotrade.BuildResearchJob(config, wallet)
	if err != nil {
		t.Fatal(err)
	}
	operator, threshold := "at_or_below", "103.17"
	timer := &jupiter_autotrade.FollowUpPlan{DelaySeconds: 3, IntervalSeconds: 5, MaxChecks: 2}
	pricePlan := &jupiter_autotrade.FollowUpPlan{DelaySeconds: 2, IntervalSeconds: 7, MaxChecks: 2,
		PriceOperator: &operator, PriceUSD: &threshold}
	plans := map[string]*jupiter_autotrade.FollowUpPlan{"NVDA": pricePlan, "AAPL": timer}
	parentAPI := portfolioChoiceAPI(t, parent, now, []string{"HOLD", "BUY"}, plans)
	parentSource, err := jupiter_autotrade.NewResearchSource(parentAPI.URL, strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	defer parentSource.CloseIdleConnections()
	if err := parentSource.Start(ctx, parent); err != nil {
		t.Fatal(err)
	}
	poll, err := parentSource.Result(ctx, parent, now, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	journal, err := jupiter_autotrade.OpenPostgres(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := journal.ScheduleResearchFollowUps(ctx, parent, poll, jupiter_autotrade.ResearchNoticeOptions{}); err != nil {
			journal.Close()
			t.Fatal(err)
		}
	}
	journal.Close()
	journal, err = jupiter_autotrade.OpenPostgres(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(journal.Close)
	type researchRequest struct {
		JobID     string `json:"job_id"`
		Portfolio struct {
			AsOf time.Time `json:"as_of"`
		} `json:"portfolio"`
		Symbols     []string                              `json:"requested_symbols"`
		Observation jupiter_autotrade.FollowUpObservation `json:"follow_up_observation"`
	}
	requests := make(chan researchRequest, 5)
	var submitted sync.Map
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var raw json.RawMessage
		var request researchRequest
		if r.Method != http.MethodPost || r.URL.Path != "/v1/research/jobs" ||
			json.NewDecoder(r.Body).Decode(&raw) != nil || json.Unmarshal(raw, &request) != nil {
			http.Error(w, "unexpected research request", http.StatusBadRequest)
			return
		}
		submitted.Store(request.JobID, true)
		requests <- request
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"job_id": request.JobID, "request": raw, "created_at": request.Portfolio.AsOf, "status": "queued",
		})
	}))
	t.Cleanup(api.Close)
	source, err := jupiter_autotrade.NewResearchSource(api.URL, strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	defer source.CloseIdleConnections()
	notices := make(chan string, 5)
	type checkObservation struct {
		task jupiter_autotrade.FollowUpTask
		at   time.Time
	}
	checks := make(chan checkObservation, 8)
	prepare := func(_ context.Context, task jupiter_autotrade.FollowUpTask) (*jupiter_autotrade.ResearchJob, error) {
		checks <- checkObservation{task, time.Now().UTC()}
		if task.Symbol == "AAPL" && task.Check == 1 {
			return nil, errors.New("fixture quote unavailable")
		}
		price := threshold
		if task.Mint == nvdaMint && task.Check == 1 {
			price = "103.18"
		}
		amount, _ := new(big.Rat).SetString(price)
		if !task.Plan.Matches(amount) {
			return nil, nil
		}
		selected := profiles[0]
		if task.Symbol == "AAPL" {
			selected = profiles[1]
		}
		selected.Scope = &jupiter_autotrade.ResearchScope{WatchlistRevision: 1,
			Securities: []jupiter_autotrade.ResearchSecurityBinding{{Symbol: task.Symbol, SecurityID: task.SecurityID}}}
		selected.TradableMints = []string{task.Mint}
		at := time.Now().UTC().Truncate(time.Microsecond)
		snapshot := wallet
		snapshot.AsOf, snapshot.MarkObservedAt = at, at
		job, err := jupiter_autotrade.BuildResearchJob(selected, snapshot)
		if err != nil {
			return nil, err
		}
		job, err = job.ForFollowUp(jupiter_autotrade.FollowUpObservation{
			ParentJobID: task.ParentJobID, ExpiresAt: task.ExpiresAt, ObservedAt: at,
			ObservedPriceUSD: price, Trigger: task.Plan, ParentDecision: task.Parent,
		})
		return &job, err
	}
	worker, stop := context.WithCancel(ctx)
	stopped := make(chan error, 1)
	go func() {
		stopped <- journal.RunResearchFollowUps(worker, prepare, source.Start, func(_ context.Context, id, brief string) error {
			notices <- brief
			return nil
		}, jupiter_autotrade.FollowUpResultObserver{
			Read: func(_ context.Context, job jupiter_autotrade.ResearchJob) (jupiter_autotrade.ResearchPoll, error) {
				if _, exists := submitted.Load(job.ID); !exists {
					return jupiter_autotrade.ResearchPoll{Status: "queued"}, nil
				}
				return jupiter_autotrade.ResearchPoll{Status: "completed", Action: "HOLD",
					Decisions: []jupiter_autotrade.ResearchDecision{{Action: "HOLD", Summary: "Повторный тезис"}}}, nil
			},
		})
	}()
	defer func() {
		stop()
		if err := <-stopped; err != nil && !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	}()
	select {
	case brief := <-notices:
		buy := strings.Index(brief, "🟢 AAPL · BUY")
		hold := strings.Index(brief, "HOLD (1) — NVDA")
		if buy < 0 || hold <= buy || !strings.Contains(brief, "Заявка не создана") ||
			!strings.Contains(brief, "fixture thesis") || !strings.Contains(brief, "NVDA, AAPL") {
			t.Fatalf("unexpected brief %q", brief)
		}
	case <-ctx.Done():
		t.Fatal("no durable notice")
	}
	firstAt := map[string]time.Time{}
	got := map[string]string{}
	checkCounts := map[string]int{}
	nextPortfolioSlot := parent.Slot.Add(jupiter_autotrade.XStocksResearchInterval + jupiter_autotrade.XStocksResearchOffset)
	for len(got) < 2 || checkCounts["NVDA"] < 2 || checkCounts["AAPL"] < 2 {
		select {
		case request := <-requests:
			if len(request.Symbols) != 1 || request.Observation.ParentJobID != parent.ID ||
				request.Observation.ExpiresAt.After(nextPortfolioSlot) || request.JobID == parent.ID {
				t.Fatalf("unexpected scoped job: %+v", request)
			}
			symbol := request.Symbols[0]
			if got[symbol] != "" || !reflect.DeepEqual(plans[symbol], &request.Observation.Trigger) ||
				request.Observation.ObservedPriceUSD != threshold || request.Observation.ParentDecision == nil ||
				request.Observation.ParentDecision.Thesis != "fixture thesis" {
				t.Fatalf("duplicate job or changed provider plan: %+v", request)
			}
			got[symbol] = request.JobID
		case observation := <-checks:
			check := observation.task
			if !reflect.DeepEqual(plans[check.Symbol], &check.Plan) {
				t.Fatalf("queue changed the provider plan: %+v", check)
			}
			if check.Check == 1 {
				if observation.at.Add(100 * time.Millisecond).Before(now.Add(time.Duration(check.Plan.DelaySeconds) * time.Second)) {
					t.Fatalf("check ran before the provider's delay: %+v", check)
				}
				firstAt[check.Symbol] = observation.at
			}
			checkCounts[check.Symbol]++
			if check.Check != checkCounts[check.Symbol] || check.Check > check.Plan.MaxChecks || check.Check == 2 &&
				observation.at.Sub(firstAt[check.Symbol]) < time.Duration(check.Plan.IntervalSeconds-1)*time.Second {
				t.Fatalf("check ran outside the provider's cadence: %+v", check)
			}
		case <-ctx.Done():
			t.Fatalf("missing price or timer research job: %v", got)
		}
	}
	if got["AAPL"] == "" || got["NVDA"] == "" || got["AAPL"] == got["NVDA"] {
		t.Fatalf("unexpected research jobs: %v", got)
	}
	results := make(map[string]bool)
	for len(results) < 2 {
		select {
		case brief := <-notices:
			if !strings.Contains(brief, "Повторный тезис") || results[brief] ||
				!strings.Contains(brief, "Было BUY → стало HOLD") && !strings.Contains(brief, "Было HOLD → стало HOLD") {
				t.Fatalf("unexpected result notice %s", brief)
			}
			results[brief] = true
		case <-ctx.Done():
			t.Fatal("missing terminal follow-up notice")
		}
	}
	select {
	case extra := <-requests:
		t.Fatalf("duplicate request %+v", extra)
	case duplicate := <-notices:
		t.Fatalf("duplicate notice %s", duplicate)
	case <-time.After(1500 * time.Millisecond):
	}
}

func TestResearchNoticeShowsActionAndProposalStatus(t *testing.T) {
	dsn := fixtureJournalURL(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := jupiter_autotrade.MigratePostgres(ctx, dsn); err != nil {
		t.Fatal(err)
	}
	journal, err := jupiter_autotrade.OpenPostgres(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	now := time.Now().UTC().Truncate(time.Microsecond)
	const decisionID = "00000000-0000-4000-8000-000000000022"
	scenarios := []struct{ action, status, marker, note string }{
		{"BUY", "awaiting_approval", "🟢", "Ждёт подтверждения · 25 USDC"},
		{"SELL", "wallet_changed", "🔴", "Заявка не создана · кошелёк или актуальность решения изменились"},
		{"BUY", "review_unconfirmed", "🟢", "Создание заявки не подтверждено"},
	}
	expected := make(map[string]int, len(scenarios))
	for i, tc := range scenarios {
		instant := now.Add(-time.Duration(i) * time.Hour)
		_, _, profiles := shadowResearchJob(t, instant, 0)
		config := profiles[0]
		config.TradableMints = []string{nvdaMint}
		config.Scope = &jupiter_autotrade.ResearchScope{WatchlistRevision: 1,
			Securities: []jupiter_autotrade.ResearchSecurityBinding{{Symbol: "NVDA", SecurityID: config.SecurityID}}}
		parent, err := jupiter_autotrade.BuildResearchJob(config, jupiter_autotrade.ResearchSnapshot{
			Owner: fixtureOwner, SnapshotSHA256: strings.Repeat("a", 64),
			AsOf: instant, Slot: instant.Truncate(time.Hour), MarkObservedAt: instant,
			USDC: 89_740_000, ReservedUSDC: 1_000_000, USDCUSD: "1",
		})
		if err != nil {
			t.Fatal(err)
		}
		poll := jupiter_autotrade.ResearchPoll{Status: "completed", Action: tc.action, CompletedAt: instant,
			Signal:    &jupiter_autotrade.Signal{ID: decisionID, Side: tc.action, RawAmount: "25000000"},
			Decisions: []jupiter_autotrade.ResearchDecision{{ID: decisionID, Symbol: "NVDA", Action: tc.action}}}
		if err := journal.ScheduleResearchFollowUps(ctx, parent, poll, jupiter_autotrade.ResearchNoticeOptions{TradeStatus: tc.status}); err != nil {
			t.Fatal(err)
		}
		expected[parent.ID] = i
	}
	notices := make(chan [2]string, len(scenarios))
	worker, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		done <- journal.RunResearchFollowUps(worker, nil, nil, func(_ context.Context, id, text string) error {
			notices <- [2]string{id, text}
			return nil
		})
	}()
	defer func() {
		stop()
		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	}()
	for range scenarios {
		select {
		case item := <-notices:
			i, ok := expected[item[0]]
			tc := scenarios[i]
			brief := item[1]
			if !ok || !strings.Contains(brief, "Свободно — 88.74 USDC") ||
				!strings.Contains(brief, tc.marker+" NVDA · "+tc.action+"\n"+tc.note) ||
				strings.Contains(brief, "Старт —") {
				t.Fatalf("incorrect recommendation notice for %q: %q", tc.status, brief)
			}
		case <-ctx.Done():
			t.Fatal("no durable Jupiter notice")
		}
	}
}

func TestResearchFollowUpSkipsChecksOutsidePortfolioCycle(t *testing.T) {
	dsn := fixtureJournalURL(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := jupiter_autotrade.MigratePostgres(ctx, dsn); err != nil {
		t.Fatal(err)
	}
	journal, err := jupiter_autotrade.OpenPostgres(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	now := time.Now().UTC().Truncate(time.Second)
	_, _, profiles := shadowResearchJob(t, now, 0)
	config := profiles[0]
	config.TradableMints = []string{nvdaMint}
	config.Scope = &jupiter_autotrade.ResearchScope{WatchlistRevision: 1,
		Securities: []jupiter_autotrade.ResearchSecurityBinding{{Symbol: "NVDA", SecurityID: config.SecurityID}}}
	timer := func(delay time.Duration) *jupiter_autotrade.FollowUpPlan {
		return &jupiter_autotrade.FollowUpPlan{DelaySeconds: int(delay / time.Second), IntervalSeconds: 30, MaxChecks: 3}
	}
	plans := []*jupiter_autotrade.FollowUpPlan{nil, timer(jupiter_autotrade.XStocksResearchInterval), timer(55 * time.Hour)}
	planned := make(map[string]bool, len(plans))
	for i, plan := range plans {
		parent, err := jupiter_autotrade.BuildResearchJob(config, jupiter_autotrade.ResearchSnapshot{
			Owner: fixtureOwner, SnapshotSHA256: strings.Repeat("a", 64), AsOf: now,
			Slot: now.Add(-time.Duration(i) * time.Second), MarkObservedAt: now, USDC: 100_000_000, USDCUSD: "1",
		})
		if err != nil {
			t.Fatal(err)
		}
		poll := jupiter_autotrade.ResearchPoll{Status: "completed", Action: "HOLD", CompletedAt: now,
			Signal:    &jupiter_autotrade.Signal{Side: "HOLD", ReviewAfterHours: 55},
			Decisions: []jupiter_autotrade.ResearchDecision{{Symbol: "NVDA", Action: "HOLD", FollowUp: plan}},
		}
		if err := journal.ScheduleResearchFollowUps(ctx, parent, poll, jupiter_autotrade.ResearchNoticeOptions{WatchEarly: true}); err != nil {
			t.Fatal(err)
		}
		planned[parent.ID] = plan != nil
	}
	notices := make(chan [2]string, len(plans))
	worker, stop := context.WithCancel(ctx)
	stopped := make(chan error, 1)
	go func() {
		stopped <- journal.RunResearchFollowUps(worker,
			func(_ context.Context, task jupiter_autotrade.FollowUpTask) (*jupiter_autotrade.ResearchJob, error) {
				t.Errorf("unexpected follow-up check: %+v", task)
				return nil, jupiter_autotrade.ErrFollowUpObsolete
			},
			func(_ context.Context, job jupiter_autotrade.ResearchJob) error {
				t.Errorf("unexpected follow-up job: %s", job.ID)
				return nil
			},
			func(_ context.Context, id, brief string) error {
				notices <- [2]string{id, brief}
				return nil
			})
	}()
	defer func() {
		stop()
		if err := <-stopped; err != nil && !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	}()
	for range plans {
		select {
		case notice := <-notices:
			id, brief := notice[0], notice[1]
			if !strings.Contains(brief, "Дополнительных проверок в этом окне нет.") || strings.Contains(brief, "Минутное наблюдение HOLD") {
				t.Fatalf("unexpected scheduled follow-up in %q", brief)
			}
			if strings.Contains(brief, "Кандидаты TradingAgents при HOLD") {
				t.Fatalf("notice added a ranking absent from the model result: %q", brief)
			}
			if strings.Contains(brief, "За пределами окна проверки — NVDA") != planned[id] {
				t.Fatalf("unexpected follow-up outcome in %q", brief)
			}
		case <-ctx.Done():
			t.Fatal("missing notice for skipped follow-up")
		}
	}
}

func TestResearchFollowUpRunsAfterModelRankingExpires(t *testing.T) {
	dsn := fixtureJournalURL(t)
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	if err := jupiter_autotrade.MigratePostgres(ctx, dsn); err != nil {
		t.Fatal(err)
	}
	journal, err := jupiter_autotrade.OpenPostgres(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	now := time.Now().UTC().Truncate(time.Microsecond)
	_, _, profiles := shadowResearchJob(t, now, 0)
	config := profiles[0]
	config.TradableMints = []string{nvdaMint}
	config.Scope = &jupiter_autotrade.ResearchScope{WatchlistRevision: 1,
		Securities: []jupiter_autotrade.ResearchSecurityBinding{{Symbol: "NVDA", SecurityID: config.SecurityID}}}
	parent, err := jupiter_autotrade.BuildResearchJob(config, jupiter_autotrade.ResearchSnapshot{
		Owner: fixtureOwner, SnapshotSHA256: strings.Repeat("a", 64), AsOf: now,
		Slot: now.Truncate(time.Hour), MarkObservedAt: now, USDC: 100_000_000, USDCUSD: "1",
	})
	if err != nil {
		t.Fatal(err)
	}
	plan := &jupiter_autotrade.FollowUpPlan{DelaySeconds: 2, IntervalSeconds: 60, MaxChecks: 1}
	watch := &jupiter_autotrade.HoldWatch{Rank: 1, ExpiresAfterSeconds: 1, Confirmation: "Fixture confirmation"}
	poll := jupiter_autotrade.ResearchPoll{Status: "completed", Action: "HOLD", CompletedAt: now,
		Decisions: []jupiter_autotrade.ResearchDecision{{Symbol: "NVDA", Action: "HOLD", FollowUp: plan, HoldWatch: watch}}}
	if err := journal.ScheduleResearchFollowUps(ctx, parent, poll, jupiter_autotrade.ResearchNoticeOptions{}); err != nil {
		t.Fatal(err)
	}
	started := make(chan jupiter_autotrade.FollowUpTask, 1)
	notices := make(chan string, 1)
	worker, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		done <- journal.RunResearchFollowUps(worker,
			func(_ context.Context, task jupiter_autotrade.FollowUpTask) (*jupiter_autotrade.ResearchJob, error) {
				started <- task
				return nil, jupiter_autotrade.ErrFollowUpObsolete
			}, nil, func(_ context.Context, _ string, brief string) error {
				notices <- brief
				return nil
			})
	}()
	defer func() {
		stop()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	select {
	case brief := <-notices:
		if !strings.HasPrefix(brief, "Краткий анализ\n\nПортфель Jupiter") ||
			!strings.Contains(brief, "По этому анализу заявок нет.") ||
			!strings.Contains(brief, "1. NVDA") || !strings.Contains(brief, "Поставлены задачи дополнительной проверки — NVDA") {
			t.Fatalf("the expiration of the ranking affected the planned check: %q", brief)
		}
	case <-ctx.Done():
		t.Fatal("missing model ranking and follow-up notice")
	}
	select {
	case task := <-started:
		if task.Plan != *plan || !task.ExpiresAt.After(now.Add(time.Duration(plan.DelaySeconds)*time.Second)) {
			t.Fatalf("the model plan was altered by its ranking: %+v", task)
		}
	case <-ctx.Done():
		t.Fatal("missing model follow-up after the ranking expired")
	}
}

func TestFollowUpCanStartInALongerPortfolioCycle(t *testing.T) {
	asOf := time.Now().UTC().Truncate(time.Microsecond)
	_, _, profiles := shadowResearchJob(t, asOf, 0)
	config := profiles[0]
	config.TradableMints = []string{nvdaMint}
	config.Scope = &jupiter_autotrade.ResearchScope{WatchlistRevision: 1,
		Securities: []jupiter_autotrade.ResearchSecurityBinding{{Symbol: "NVDA", SecurityID: config.SecurityID}}}
	job, err := jupiter_autotrade.BuildResearchJob(config, jupiter_autotrade.ResearchSnapshot{
		Owner: fixtureOwner, SnapshotSHA256: strings.Repeat("a", 64), AsOf: asOf,
		Slot: asOf.Truncate(time.Minute), MarkObservedAt: asOf, USDC: 100_000_000, USDCUSD: "1",
	})
	if err != nil {
		t.Fatal(err)
	}
	job, err = job.ForFollowUp(jupiter_autotrade.FollowUpObservation{
		ParentJobID: "8a7ff54f-511b-4ce8-92c7-d43ec8e5e3d4", ExpiresAt: asOf.Add(2 * time.Hour),
		ObservedAt: asOf, ObservedPriceUSD: "100",
		Trigger: jupiter_autotrade.FollowUpPlan{DelaySeconds: 30, IntervalSeconds: 30, MaxChecks: 3},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := job.Request.FollowUpObservation.ExpiresAt; !got.Equal(asOf.Add(time.Hour)) {
		t.Fatalf("submission deadline = %s, want at most one hour from the observation", got)
	}
}

func TestFollowUpHistoricalReceiptHasNoExecutionSignal(t *testing.T) {
	asOf := time.Now().UTC().Truncate(time.Microsecond).Add(-2 * time.Minute)
	_, _, profiles := shadowResearchJob(t, asOf, 0)
	config := profiles[0]
	config.TradableMints = []string{nvdaMint}
	config.Scope = &jupiter_autotrade.ResearchScope{WatchlistRevision: 1,
		Securities: []jupiter_autotrade.ResearchSecurityBinding{{Symbol: "NVDA", SecurityID: config.SecurityID}}}
	job, err := jupiter_autotrade.BuildResearchJob(config, jupiter_autotrade.ResearchSnapshot{
		Owner: fixtureOwner, SnapshotSHA256: strings.Repeat("a", 64),
		AsOf: asOf, Slot: asOf.Truncate(time.Hour), MarkObservedAt: asOf, USDC: 100_000_000, USDCUSD: "1",
	})
	if err != nil {
		t.Fatal(err)
	}
	job, err = job.ForFollowUp(jupiter_autotrade.FollowUpObservation{
		ParentJobID: "8a7ff54f-511b-4ce8-92c7-d43ec8e5e3d4", ExpiresAt: asOf.Add(30 * time.Second),
		ObservedAt: asOf, ObservedPriceUSD: "100",
		Trigger: jupiter_autotrade.FollowUpPlan{DelaySeconds: 5, IntervalSeconds: 15, MaxChecks: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	api := portfolioChoiceAPI(t, job, asOf.Add(5*time.Second), []string{"BUY"})
	source, err := jupiter_autotrade.NewResearchSource(api.URL, strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	defer source.CloseIdleConnections()
	if _, err := source.Result(t.Context(), job, time.Now(), time.Hour); !errors.Is(err, jupiter_autotrade.ErrResearchResultInvalid) {
		t.Fatalf("historical job could still be read as a current signal: %v", err)
	}
	report, err := source.FollowUpResult(t.Context(), job)
	if err != nil || report.Action != "BUY" || report.OutcomeAmountRaw != "12345678" || report.Signal != nil {
		t.Fatalf("historical result or simulated notional was invalid: %+v %v", report, err)
	}
}

func TestCompareFollowUpNAVUsesTheSameInitialValue(t *testing.T) {
	report, ok := jupiter_autotrade.CompareFollowUpNAV("100000001", "108400001", "103150001")
	if !ok || report.HoldReturnBPS != "840.0000" || report.FollowReturnBPS != "315.0000" ||
		report.ExcessBPS != "-525.0000" {
		t.Fatalf("unexpected USDC return comparison: %+v %v", report, ok)
	}
	if _, ok := jupiter_autotrade.CompareFollowUpNAV("0", "100", "90"); ok {
		t.Fatal("published return for a zero starting value")
	}
}
