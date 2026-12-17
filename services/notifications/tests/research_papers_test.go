package tests

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image/color"
	"image/png"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestResearchPaperReport(t *testing.T) {
	const lastSourceURL = "https://news.example.test/releases/additional"
	var report struct {
		Version  string              `json:"schema_version"`
		Status   string              `json:"status"`
		ID       string              `json:"report_id"`
		AsOf     string              `json:"as_of"`
		Sections []map[string]string `json:"sections"`
	}
	if err := json.Unmarshal(fixture(t, "valid-research-portfolio-report"), &report); err != nil {
		t.Fatal(err)
	}
	for i := range 11 {
		report.Sections = append(report.Sections, map[string]string{
			"title": fmt.Sprintf("B%02d • Решение TradingAgents", i),
			"text":  "Ещё одна бумага",
		})
	}
	for _, section := range report.Sections {
		if section["title"] == "NVDA • Рынок" {
			section["text"] += "\n" + strings.Repeat("📈", 1800) + "\nКонец рыночного раздела"
		}
		if section["title"] == "NVDA • Источники решения" {
			for i := range 5 {
				section["text"] += fmt.Sprintf("\n\n• Запись %d\nОпубликовано 18.10.2026\nhttps://news.example.test/%d/%s", i, i, strings.Repeat("x", 680))
			}
			section["text"] += "\n\n• Последняя архивная запись\n" + lastSourceURL
		}
	}
	var reads atomic.Int32
	research := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/research/portfolio-report" || r.URL.RawQuery != "" ||
			r.Header.Get("X-TradingBot-Research-Views") != "1" || r.Header.Get("X-TradingBot-Research-Sources") != "1" {
			t.Errorf("unexpected research request %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		reads.Add(1)
		_ = json.NewEncoder(w).Encode(report)
	})
	bot, stub := telegramCommands(t)
	ctx := startCommands(t, bot, "", research.URL, strings.Repeat("a", 64))

	stub.command(1, ownerID+1, "/research_report NVDA")
	stub.command(2, ownerID, "/research_report AAPL NVDA")
	if invalid := reply(t, ctx, stub); !strings.Contains(invalid.Text, "Укажите один тикер") || reads.Load() != 0 {
		t.Fatalf("invalid or unauthorized command read a report: %q, reads=%d", invalid.Text, reads.Load())
	}
	stub.command(3, ownerID, "/research_report nvda")
	assertPaper := func(out telegramMessage) {
		t.Helper()
		if out.Edited || !strings.Contains(out.Text, "Тезис по NVDA") || strings.Contains(out.Text, "AAPL") {
			t.Fatalf("expected a separate NVDA card, got %+v", out)
		}
	}
	assertPaper(reply(t, ctx, stub))
	stub.command(4, ownerID, "/research report TSLA")
	if missing := reply(t, ctx, stub); !strings.Contains(missing.Text, "нет деталей по TSLA") {
		t.Fatalf("unexpected missing report response %q", missing.Text)
	}
	stub.command(5, ownerID, "/research_report")
	summary := reply(t, ctx, stub)
	stub.click(6, ownerID, findButton(t, summary, "Детали по бумаге"))
	picker := reply(t, ctx, stub)
	findButton(t, picker, "AAPL")
	if !picker.Edited || !strings.Contains(picker.Text, "Страница 1 из 2") {
		t.Fatalf("unexpected picker %+v", picker)
	}
	stub.click(7, ownerID, findButton(t, picker, "Следующая →"))
	nextPicker := reply(t, ctx, stub)
	stub.click(8, ownerID, findButton(t, nextPicker, "NVDA"))
	paper := reply(t, ctx, stub)
	assertPaper(paper)
	stub.click(9, ownerID, findButton(t, paper, "Рынок"))
	market := reply(t, ctx, stub)
	stub.click(10, ownerID, findButton(t, market, "Следующая →"))
	if continuation := reply(t, ctx, stub); !continuation.Edited || !strings.Contains(continuation.Text, "Конец рыночного раздела") {
		t.Fatalf("market section was not paged: %q", continuation.Text)
	}
	stub.click(11, ownerID, findButton(t, market, "Новости"))
	if news := reply(t, ctx, stub); !news.Edited || !strings.Contains(news.Text, "Новости по NVDA") {
		t.Fatalf("unexpected news page %q", news.Text)
	}
	stub.click(12, ownerID, findButton(t, nextPicker, "К краткому анализу"))
	if back := reply(t, ctx, stub); !back.Edited || back.Text != summary.Text || reads.Load() != 3 {
		t.Fatalf("return to summary = %q, reads=%d", back.Text, reads.Load())
	}
	stub.click(13, ownerID, findButton(t, paper, "План пересмотра"))
	if plan := reply(t, ctx, stub); !plan.Edited || !strings.Contains(plan.Text, "Закрытие ниже поддержки") ||
		!strings.Contains(plan.Text, "Горизонт пересмотра по модели — 48 ч") {
		t.Fatalf("unexpected review plan %q", plan.Text)
	}
	stub.click(14, ownerID, findButton(t, summary, "Что изменилось"))
	changes := reply(t, ctx, stub)
	if !changes.Edited || !strings.Contains(changes.Text, "NVDA · BUY → HOLD · 20 → 0 USD") {
		t.Fatalf("unexpected comparison %q", changes.Text)
	}
	stub.click(15, ownerID, findButton(t, changes, "К краткому анализу"))
	if back := reply(t, ctx, stub); !back.Edited || back.Text != summary.Text || reads.Load() != 3 {
		t.Fatalf("comparison did not return to its saved report: %q, reads=%d", back.Text, reads.Load())
	}
	stub.click(16, ownerID, findButton(t, paper, "Источники решения"))
	sources := reply(t, ctx, stub)
	if !sources.Edited || !sources.Preview.Disabled || !strings.Contains(sources.Text, "Опубликовано 19.10.2026 · nvidia-newsroom") ||
		!strings.Contains(sources.Text, "https://news.example.test/releases/nvda") {
		t.Fatalf("decision sources omitted the date or publication URL: %q", sources.Text)
	}
	stub.click(17, ownerID, findButton(t, sources, "Следующая →"))
	if next := reply(t, ctx, stub); !next.Edited || !strings.Contains(next.Text, "Последняя архивная запись\n"+lastSourceURL) || reads.Load() != 3 {
		t.Fatalf("second source page did not preserve the publication link: %q, reads=%d", next.Text, reads.Load())
	}
}

func TestResearchPaperFromOlderCompletedJob(t *testing.T) {
	const first = "9a7e35e4-7fae-40be-9d96-c586cb95bad2"
	const second = "9a7e35e4-7fae-40be-9d96-c586cb95bad3"
	token := strings.Repeat("a", 64)
	var reads atomic.Int32
	fixtureBody := string(fixture(t, "valid-research-portfolio-report"))
	research := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		id, ok := strings.CutPrefix(r.URL.Path, "/v1/research/portfolio-refresh/")
		if !ok || (id != first && id != second) || r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer "+token ||
			r.Header.Get("X-TradingBot-Research-Sources") != "1" {
			t.Errorf("unexpected research request %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		reads.Add(1)
		report := strings.Replace(fixtureBody, "Тезис по NVDA", "Тезис по NVDA из задания "+id, 1)
		fmt.Fprintf(w, `{"schema_version":"1.0","status":"completed","job_id":%q,"report":%s}`, id, report)
	})
	bot, stub := telegramCommands(t)
	ctx := startCommands(t, bot, "", research.URL, token)
	stub.click(1, ownerID, "research:job:"+first)
	stub.click(2, ownerID, findButton(t, reply(t, ctx, stub), "Детали по бумаге"))
	openPaper := findButton(t, reply(t, ctx, stub), "NVDA")
	stub.click(3, ownerID, "research:job:"+second)
	_ = reply(t, ctx, stub)
	stub.click(4, ownerID, openPaper)
	if detail := reply(t, ctx, stub); detail.Edited || !strings.Contains(detail.Text, first) || reads.Load() != 3 {
		t.Fatalf("older job did not reopen its own paper: %+v, reads=%d", detail, reads.Load())
	}
}

func TestResearchPaperPriceChart(t *testing.T) {
	var report struct {
		Version  string           `json:"schema_version"`
		Status   string           `json:"status"`
		ID       string           `json:"report_id"`
		AsOf     string           `json:"as_of"`
		Sections []map[string]any `json:"sections"`
	}
	if err := json.Unmarshal(fixture(t, "valid-research-portfolio-report"), &report); err != nil {
		t.Fatal(err)
	}
	var prices [][]string
	last := time.Date(2026, 10, 19, 0, 0, 0, 0, time.UTC)
	for i := 59; i >= 0; i-- {
		prices = append(prices, []string{last.AddDate(0, 0, -i).Format(time.DateOnly), fmt.Sprintf("%d.12345678", 200-i+i%7*2)})
	}
	for _, section := range report.Sections {
		if section["title"] == "NVDA • Рынок" {
			section["price_chart"] = map[string]any{"completed_at": "2026-10-19T20:13:46Z", "closes": prices}
		}
	}
	var reads atomic.Int32
	research := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/research/portfolio-report" || r.Header.Get("X-TradingBot-Research-Charts") != "1" {
			t.Errorf("unexpected chart report request %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		reads.Add(1)
		_ = json.NewEncoder(w).Encode(report)
	})
	bot, stub := telegramCommands(t)
	ctx := startCommands(t, bot, "", research.URL, strings.Repeat("a", 64))
	stub.command(1, ownerID, "/research_report NVDA")
	button := findButton(t, reply(t, ctx, stub), "График")
	stub.click(2, ownerID+1, button)
	stub.click(3, ownerID, button)
	var photo telegramPhoto
	select {
	case photo = <-stub.photos:
	case <-ctx.Done():
		t.Fatal("Telegram chart was not uploaded")
	}
	if photo.Filename != "NVDA-price.png" || !strings.Contains(photo.Caption, "60 торговых сессий") ||
		!strings.Contains(photo.Caption, "19.10.2026 в 23:13:46 МСК") {
		t.Fatalf("unexpected chart filename %q or caption %q", photo.Filename, photo.Caption)
	}
	if !strings.Contains(photo.Reply, `"message_id":10`) {
		t.Fatalf("photo did not reply to the research card: %s", photo.Reply)
	}
	chart, err := png.Decode(bytes.NewReader(photo.Data))
	if err != nil || chart.Bounds().Dx() < 600 || chart.Bounds().Dy() < 350 {
		t.Fatalf("Telegram did not receive a readable chart: %v", err)
	}
	colors := map[color.Color]int{}
	for y := range chart.Bounds().Dy() {
		for x := range chart.Bounds().Dx() {
			colors[chart.At(x, y)]++
		}
	}
	if colors[color.RGBA{82, 222, 194, 255}] <= 100 || colors[color.RGBA{255, 195, 109, 255}] <= 100 {
		t.Fatal("chart is missing a price trace or the completion marker")
	}
	stub.command(4, ownerID, "/research_report AAPL")
	for _, row := range reply(t, ctx, stub).Keyboard.Rows {
		for _, button := range row {
			if button.Text == "График" {
				t.Fatal("AAPL showed a chart without archived prices")
			}
		}
	}
	if reads.Load() != 2 || len(stub.photos) != 0 {
		t.Fatalf("unexpected extra chart reads or uploads: %d reads, %d pending photos", reads.Load(), len(stub.photos))
	}
}
