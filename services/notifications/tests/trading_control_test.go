package tests

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tradingbot/notifications/internal/notifications"
)

func TestTradingControlCommandsAndOwnerApproval(t *testing.T) {
	const id = "62251901-c771-4317-bc46-8fa72bdd36d4"
	const sellID = "4316de23-e638-4d7f-ac16-a3d8d8a93620"
	token := strings.Repeat("c", 64)
	var confirmed, modeChanges atomic.Int32
	var manual atomic.Bool
	manual.Store(true)
	control := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /v2/trading-control/reviews":
			reviewID, side, input, output := id, "BUY", "10000000", "23456789"
			result := "null"
			if confirmed.Load() > 0 {
				reviewID, side, input, output = sellID, "SELL", "23456789", "10000000"
				result = fmt.Sprintf(`{"id":%q,"status":"price_limit_not_met"}`, id)
			}
			fmt.Fprintf(w, `{"review":{"id":%q,"side":%q,"asset":"Xsc9qvGR1efVDFGLrVsmkzv3qi45LTBjeUKSPmx9qEh","symbol":"NVDAx","in_amount":%q,"out_amount":%q,"fee_lamports":"5020"},"result":%s}`,
				reviewID, side, input, output, result)
		case "PUT /v2/trading-control/mode/manual":
			var body struct{ Enabled bool }
			if json.NewDecoder(r.Body).Decode(&body) != nil || body.Enabled {
				t.Error("expected manual mode to be turned off")
			}
			modeChanges.Add(1)
			manual.Store(false)
			fallthrough
		case "GET /v2/trading-control/mode":
			fmt.Fprintf(w, `{"manual":%t,"live":true,"revision":1}`, manual.Load())
		case "POST /v2/trading-control/reviews/" + id:
			var body struct{ Approve bool }
			if json.NewDecoder(r.Body).Decode(&body) != nil || !body.Approve {
				t.Error("expected approval for the exact review")
			}
			confirmed.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected control request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	bot, stub := telegramCommands(t)
	wrongChat, err := notifications.NewPortfolioCommands(bot, "", strconv.Itoa(ownerID))
	if err != nil {
		t.Fatal(err)
	}
	target := control.URL + "/v2/trading-control/"
	if wrongChat.ConfigureTradingControl(target, token) == nil {
		t.Fatal("enabled trades outside the owner's private chat")
	}
	commands, err := notifications.NewPortfolioCommands(bot, "", strconv.FormatInt(chatID, 10))
	if err != nil {
		t.Fatal(err)
	}
	if err := commands.ConfigureTradingControl(target, token); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	stopped := make(chan struct{})
	defer func() { cancel(); <-stopped }()
	go func() { defer close(stopped); commands.Run(ctx) }()
	notice := reply(t, ctx, stub)
	if !strings.Contains(notice.Text, "10 USDC → минимум 0.23456789 NVDAx") ||
		!strings.Contains(notice.Text, "Цена по котировке ≈ 42.631581 USDC за NVDAx") ||
		!strings.Contains(notice.Text, "по этой цене или дешевле") || !strings.Contains(notice.Text, "проверит текущую цену") ||
		!strings.Contains(notice.Text, "0.00000502 SOL") || strings.Contains(notice.Text, "Котировка до") {
		t.Fatalf("incorrect price or fee in notice: %q", notice.Text)
	}
	approve := findButton(t, notice, "Подтвердить покупку")
	_ = findButton(t, notice, "Отклонить заявку")
	stub.click(1, ownerID, approve)
	stub.command(2, ownerID, "/trade manual off")
	stub.command(3, chatID, "/trade status")
	if got := reply(t, ctx, stub).Text; !strings.Contains(got, "Manual ON · Live ON") || !strings.Contains(got, "Ручное подтверждение") {
		t.Fatalf("manual priority missing: %q", got)
	}
	if confirmed.Load() != 0 || modeChanges.Load() != 0 {
		t.Fatal("non-owner changed trading state")
	}
	stub.clickMessage(4, chatID, approve, notice.Text)
	var sell telegramMessage
	edited, priceChecked := false, false
	for !edited || !priceChecked || sell.Text == "" {
		card := reply(t, ctx, stub)
		if !card.Edited {
			if strings.Contains(card.Text, "Текущая цена хуже подтверждённой. Сделка не отправлена.") {
				priceChecked = true
			} else {
				sell = card
			}
			continue
		}
		if !strings.Contains(card.Text, "Подтверждение принято") || len(card.Keyboard.Rows) != 1 ||
			findButton(t, card, "Режим торговли") != "menu:trade" {
			t.Fatalf("unexpected handled review card: %+v", card)
		}
		edited = true
	}
	if !strings.Contains(sell.Text, "0.23456789 NVDAx → минимум 10 USDC") ||
		!strings.Contains(sell.Text, "по этой цене или дороже") || findButton(t, sell, "Подтвердить продажу") != "trade:approve:"+sellID {
		t.Fatalf("incorrect price protection in SELL notice: %q", sell.Text)
	}
	stub.command(5, chatID, "/trade manual off")
	if got := reply(t, ctx, stub).Text; !strings.Contains(got, "Manual OFF · Live ON") || !strings.Contains(got, "Автоматические покупки и продажи") {
		t.Fatalf("switch to automatic mode missing: %q", got)
	}
	if confirmed.Load() != 1 || modeChanges.Load() != 1 || stub.clicks.Load() != 1 {
		t.Fatal("owner actions did not reach trading control exactly once")
	}
}

func TestTradingModeButtons(t *testing.T) {
	token := strings.Repeat("c", 64)
	var writes, failure atomic.Int32
	var mu sync.Mutex
	manual, live, revision := true, true, 1
	control := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		switch r.Method + " " + r.URL.Path {
		case "GET /v2/trading-control/reviews":
			fmt.Fprint(w, `{"review":null,"result":null}`)
			return
		case "PUT /v2/trading-control/mode/manual", "PUT /v2/trading-control/mode/live":
			var body struct{ Enabled *bool }
			if json.NewDecoder(r.Body).Decode(&body) != nil || body.Enabled == nil {
				t.Error("expected an explicit enabled value")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			writes.Add(1)
			if status := failure.Load(); status != 0 {
				w.WriteHeader(int(status))
				return
			}
			current := &manual
			if strings.HasSuffix(r.URL.Path, "/live") {
				current = &live
			}
			if *current != *body.Enabled {
				*current = *body.Enabled
				revision++
			}
		case "GET /v2/trading-control/mode":
		default:
			t.Errorf("unexpected control request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		fmt.Fprintf(w, `{"manual":%t,"live":%t,"revision":%d}`, manual, live, revision)
	})
	bot, stub := telegramCommands(t)
	commands, err := notifications.NewPortfolioCommands(bot, "", strconv.FormatInt(chatID, 10))
	if err != nil {
		t.Fatal(err)
	}
	if err := commands.ConfigureTradingControl(control.URL+"/v2/trading-control/", token); err != nil {
		t.Fatal(err)
	}
	ctx := runCommands(t, commands)

	// This is also the callback carried by the old «Обновить режим» button.
	stub.click(1, chatID, "menu:trade")
	card := reply(t, ctx, stub)
	manualOff := findButton(t, card, "Выключить ручное подтверждение")
	findButton(t, card, "Выключить Live")
	if !card.Edited || writes.Load() != 0 {
		t.Fatal("opening the mode screen must only read the current settings")
	}
	stub.click(2, ownerID, manualOff)
	stub.click(3, chatID, manualOff)
	card = reply(t, ctx, stub)
	if !card.Edited || !strings.Contains(card.Text, "Автоматические покупки и продажи") || writes.Load() != 1 {
		t.Fatalf("switch to automatic mode did not update the screen exactly once: %+v", card)
	}
	stub.click(4, chatID, findButton(t, card, "Выключить Live"))
	card = reply(t, ctx, stub)
	if !card.Edited || !strings.Contains(card.Text, "Пауза") || writes.Load() != 2 {
		t.Fatalf("switch to pause did not update the screen: %+v", card)
	}
	stub.click(5, chatID, findButton(t, card, "Включить ручное подтверждение"))
	card = reply(t, ctx, stub)
	if !strings.Contains(card.Text, "Manual ON · Live OFF") || writes.Load() != 3 {
		t.Fatalf("switch to manual mode did not update the screen: %+v", card)
	}
	failure.Store(http.StatusConflict)
	stub.click(6, chatID, findButton(t, card, "Включить Live"))
	card = reply(t, ctx, stub)
	if !card.Edited || !strings.Contains(card.Text, "Обрабатывается сделка") {
		t.Fatalf("conflict was not shown on the mode screen: %+v", card)
	}
	stub.click(7, chatID, findButton(t, card, "Проверить статус"))
	card = reply(t, ctx, stub)
	if !strings.Contains(card.Text, "Manual ON · Live OFF") {
		t.Fatalf("refresh after a conflict did not load the current mode: %+v", card)
	}
	failure.Store(0)
	stub.click(8, chatID, findButton(t, card, "Включить Live"))
	card = reply(t, ctx, stub)
	if !strings.Contains(card.Text, "Manual ON · Live ON") || !strings.Contains(card.Text, "Ручное подтверждение") {
		t.Fatalf("enabling Live must leave manual confirmation in effect: %+v", card)
	}
	failure.Store(http.StatusServiceUnavailable)
	stub.click(9, chatID, findButton(t, card, "Выключить ручное подтверждение"))
	card = reply(t, ctx, stub)
	if !card.Edited || !strings.Contains(card.Text, "Смена режима не подтверждена") {
		t.Fatalf("unavailable control should not report a mode change: %+v", card)
	}
	findButton(t, card, "Проверить статус")
}

func TestTradingManualBuyCommand(t *testing.T) {
	token := strings.Repeat("c", 64)
	var requests atomic.Int32
	control := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /v2/trading-control/reviews":
			fmt.Fprint(w, `{"review":null,"result":null}`)
		case "POST /v2/trading-control/buy-requests":
			var body struct {
				ID        string `json:"request_id"`
				Symbol    string `json:"symbol"`
				RawAmount string `json:"raw_amount"`
			}
			if json.NewDecoder(r.Body).Decode(&body) != nil || len(body.ID) != 36 ||
				body.Symbol != "PLTR" || body.RawAmount != "25000001" {
				t.Errorf("incorrect manual purchase terms: %+v", body)
			}
			requests.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("manual quote attempted to call %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	bot, stub := telegramCommands(t)
	commands, err := notifications.NewPortfolioCommands(bot, "", strconv.FormatInt(chatID, 10))
	if err != nil {
		t.Fatal(err)
	}
	if err := commands.ConfigureTradingControl(control.URL+"/v2/trading-control/", token); err != nil {
		t.Fatal(err)
	}
	ctx := runCommands(t, commands)
	stub.command(1, ownerID, "/trade buy PLTR 25")
	stub.command(2, chatID, "/trade buy PLTR 1.0000001")
	if got := reply(t, ctx, stub).Text; !strings.Contains(got, "шести знаков") {
		t.Fatalf("invalid USDC precision accepted: %q", got)
	}
	stub.command(3, chatID, "/trade buy pltr 25,000001")
	if got := reply(t, ctx, stub).Text; !strings.Contains(got, "Запрос котировки PLTR принят") {
		t.Fatalf("missing quote request acknowledgement: %q", got)
	}
	if requests.Load() != 1 {
		t.Fatalf("sent %d purchase requests", requests.Load())
	}
}
