package notifications

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const tradingHelp = "/trade status — статус торговли\n/trade buy ТИКЕР СУММА — запросить покупку за USDC\n/trade manual on|off — ручное подтверждение\n/trade live on|off — автоматическая торговля"

var (
	tradeTokenPattern = regexp.MustCompile(`^[A-Za-z0-9._~+/-]{32,256}=*$`)
	tradeReviewID     = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
	tradeAssetMint    = regexp.MustCompile(`^[1-9A-HJ-NP-Za-km-z]{32,44}$`)
	tradeAssetSymbol  = regexp.MustCompile(`^[A-Z][A-Z.]{0,9}x$`)
	tradeUSDCAmount   = regexp.MustCompile(`^[0-9]{1,14}([.,][0-9]{1,6})?$`)
	errTradeConflict  = errors.New("trading control conflict")
	errTradeControl   = errors.New("Jupiter trading control unavailable")
)

type tradeControlClient struct {
	base  string
	token string
	http  *http.Client
}

type tradingMode struct {
	Manual   bool  `json:"manual"`
	Live     bool  `json:"live"`
	Revision int64 `json:"revision"`
}

type tradeReview struct {
	ID          string `json:"id"`
	Side        string `json:"side"`
	Asset       string `json:"asset"`
	Symbol      string `json:"symbol"`
	InAmount    string `json:"in_amount"`
	OutAmount   string `json:"out_amount"`
	FeeLamports string `json:"fee_lamports"`
}

type tradeResult struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

func (c *PortfolioCommands) ConfigureTradingControl(address, token string) error {
	target, err := url.Parse(address)
	if err != nil || target.Hostname() == "" || target.User != nil || target.RawQuery != "" ||
		target.ForceQuery || target.Fragment != "" || target.EscapedPath() != "/v2/trading-control/" ||
		(target.Scheme != "https" && target.Scheme != "http") {
		return errors.New("invalid Telegram trading control URL")
	}
	if c.telegram.chatID != c.ownerID {
		return errors.New("trading approvals require the owner's private Telegram chat")
	}
	if len(token) > 256 || !tradeTokenPattern.MatchString(token) {
		return errors.New("invalid Telegram trading control credential")
	}
	c.trading = &tradeControlClient{base: target.String(), token: token, http: &http.Client{
		Timeout:       4 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	return nil
}

func (c *tradeControlClient) request(ctx context.Context, method, path string, input, output any) error {
	var body io.Reader
	if input != nil {
		raw, err := json.Marshal(input)
		if err != nil {
			return errTradeControl
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return errTradeControl
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	response, err := c.http.Do(req)
	if err != nil {
		return errTradeControl
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusConflict {
		return errTradeConflict
	}
	if output == nil && response.StatusCode == http.StatusNoContent {
		return nil
	}
	if output == nil || response.StatusCode != http.StatusOK {
		return errTradeControl
	}
	decoder := json.NewDecoder(io.LimitReader(response.Body, 4097))
	decoder.DisallowUnknownFields()
	if decoder.Decode(output) != nil || decoder.Decode(new(any)) != io.EOF {
		return errTradeControl
	}
	return nil
}

func (c *PortfolioCommands) handleTradingCommand(ctx context.Context, args []string, messageID int64) error {
	switch {
	case len(args) == 0 || (len(args) == 1 && args[0] == "status"):
		return c.sendTradingScreen(ctx, 0)
	case len(args) == 2 && validTradingSetting(args[0], args[1]):
		return c.setTradingMode(ctx, 0, args[0], args[1])
	case len(args) == 3 && args[0] == "buy" && messageID > 0:
		return c.requestManualBuy(ctx, messageID, strings.ToUpper(args[1]), args[2])
	default:
		return c.telegram.Send(ctx, tradingHelp)
	}
}

func (c *PortfolioCommands) requestManualBuy(ctx context.Context, messageID int64, symbol, amount string) error {
	if !tradeAssetSymbol.MatchString(symbol+"x") || !tradeUSDCAmount.MatchString(amount) {
		return c.telegram.Send(ctx, "Укажите тикер и сумму USDC с точностью до шести знаков. Пример команды — /trade buy PLTR 25.")
	}
	whole, fraction, _ := strings.Cut(strings.ReplaceAll(amount, ",", "."), ".")
	raw, err := strconv.ParseUint(whole+fraction+strings.Repeat("0", 6-len(fraction)), 10, 64)
	if err != nil || raw == 0 {
		return c.telegram.Send(ctx, "Укажите положительную сумму USDC.")
	}
	input := struct {
		ID        string `json:"request_id"`
		Symbol    string `json:"symbol"`
		RawAmount string `json:"raw_amount"`
	}{c.researchRequestID(fmt.Sprintf("trade-buy:%d", messageID)), symbol, strconv.FormatUint(raw, 10)}
	err = c.trading.request(ctx, http.MethodPost, "buy-requests", input, nil)
	if errors.Is(err, errTradeConflict) {
		return c.telegram.Send(ctx, "Запрос недоступен. Проверьте ручной режим и завершите открытую заявку, если она есть.")
	}
	if err != nil {
		return c.telegram.Send(ctx, "Сервер не подтвердил приём запроса котировки.")
	}
	return c.telegram.Send(ctx, "Запрос котировки "+symbol+" принят. Если проверки пройдут, появится карточка с ценой и кнопками подтверждения.")
}

func validTradingSetting(field, value string) bool {
	return (field == "manual" || field == "live") && (value == "on" || value == "off")
}

func (c *PortfolioCommands) setTradingMode(ctx context.Context, messageID int64, field, value string) error {
	input := struct {
		Enabled bool `json:"enabled"`
	}{value == "on"}
	var mode tradingMode
	err := c.trading.request(ctx, http.MethodPut, "mode/"+field, input, &mode)
	if errors.Is(err, errTradeConflict) {
		return c.renderTradingScreen(ctx, messageID, tradingMode{}, "Обрабатывается сделка. Проверьте статус через несколько секунд.")
	}
	if err != nil || mode.Revision <= 0 {
		return c.renderTradingScreen(ctx, messageID, tradingMode{}, "Смена режима не подтверждена. Проверьте текущий статус.")
	}
	return c.renderTradingScreen(ctx, messageID, mode, "")
}

func (c *PortfolioCommands) sendTradingScreen(ctx context.Context, messageID int64) error {
	var mode tradingMode
	if c.trading == nil {
		return c.renderTradingScreen(ctx, messageID, mode, "")
	}
	if err := c.trading.request(ctx, http.MethodGet, "mode", nil, &mode); err != nil || mode.Revision <= 0 {
		return c.renderTradingScreen(ctx, messageID, tradingMode{}, "Режим торговли сейчас недоступен.")
	}
	return c.renderTradingScreen(ctx, messageID, mode, "")
}

func (c *PortfolioCommands) renderTradingScreen(ctx context.Context, messageID int64, mode tradingMode, notice string) error {
	var rows [][]telegramButton
	text := "Торговля Jupiter"
	if mode.Revision > 0 {
		text = tradingModeText(mode) + "\nПри Manual ON сделки требуют подтверждения, даже если Live включён."
		if mode.Manual {
			text += "\nЗапросить покупку — /trade buy ТИКЕР СУММА"
		}
		rows = append(rows,
			[]telegramButton{tradingSettingButton("ручное подтверждение", "manual", mode.Manual)},
			[]telegramButton{tradingSettingButton("Live", "live", mode.Live)},
		)
	}
	if notice != "" {
		text += "\n" + notice
	}
	if c.trading != nil {
		rows = append(rows, []telegramButton{menuButton("Проверить статус", "trade")})
	}
	if c.phantomReview != "" {
		rows = append(rows, []telegramButton{{Text: "Проверить сделку в Phantom", URL: c.phantomReview, Style: "primary"}})
		if mode.Revision <= 0 {
			text += "\nУсловия сделки и подпись доступны в браузере с Phantom."
		}
	}
	return c.showScreen(ctx, messageID, text, rows)
}

func tradingSettingButton(label, field string, enabled bool) telegramButton {
	action, value := "Включить", "on"
	if enabled {
		action, value = "Выключить", "off"
	}
	return telegramButton{Text: action + " " + label, CallbackData: "trade:mode:" + field + ":" + value}
}

func tradingModeText(mode tradingMode) string {
	state := "Пауза"
	if mode.Manual {
		state = "Ручное подтверждение покупок и продаж"
	} else if mode.Live {
		state = "Автоматические покупки и продажи"
	}
	flag := func(enabled bool) string {
		if enabled {
			return "ON"
		}
		return "OFF"
	}
	return fmt.Sprintf("Jupiter · %s\nManual %s · Live %s", state, flag(mode.Manual), flag(mode.Live))
}

func (c *PortfolioCommands) handleTradingCallback(ctx context.Context, callback, data string, messageID int64, messageText string) error {
	if setting, ok := strings.CutPrefix(data, "trade:mode:"); ok {
		field, value, found := strings.Cut(setting, ":")
		if !found || !validTradingSetting(field, value) || messageID <= 0 {
			return c.answerCallback(ctx, callback, "Настройка недоступна. Откройте /trade.")
		}
		c.acknowledgeCallback(ctx, callback, "Сохраняю режим торговли…")
		return c.setTradingMode(ctx, messageID, field, value)
	}
	action, id, found := strings.Cut(strings.TrimPrefix(data, "trade:"), ":")
	if !found || (action != "approve" && action != "decline") || !tradeReviewID.MatchString(id) {
		return c.answerCallback(ctx, callback, "Заявка недоступна.")
	}
	input := struct {
		Approve bool `json:"approve"`
	}{action == "approve"}
	err := c.trading.request(ctx, http.MethodPost, "reviews/"+id, input, nil)
	if errors.Is(err, errTradeConflict) {
		return c.answerCallback(ctx, callback, "Заявка недоступна или уже обработана.")
	}
	if err != nil {
		return c.answerCallback(ctx, callback, "Ответ не подтверждён. Можно повторить нажатие.")
	}
	result := "Сделка отклонена."
	if input.Approve {
		result = "Подтверждение принято. Проверяю текущую цену перед отправкой."
	}
	answerErr := c.answerCallback(ctx, callback, result)
	if messageID > 0 && messageText != "" {
		text := strings.SplitN(messageText, "\n\nСтатус заявки\n", 2)[0]
		editErr := c.telegram.editScreen(ctx, messageID, text+"\n\nСтатус заявки\n"+result, &telegramKeyboard{
			Rows: [][]telegramButton{{menuButton("Режим торговли", "trade")}},
		})
		if editErr != nil && !errors.Is(editErr, errMessageUnchanged) && !errors.Is(editErr, errMessageNotEditable) {
			return errors.Join(answerErr, editErr)
		}
	}
	return answerErr
}

func (c *PortfolioCommands) pollTradeReviews(ctx context.Context) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	var sentID, sentResultID string
	var failed bool
	for {
		var data struct {
			Review *tradeReview `json:"review"`
			Result *tradeResult `json:"result"`
		}
		err := c.trading.request(ctx, http.MethodGet, "reviews", nil, &data)
		if review := data.Review; err == nil && review != nil && review.ID != sentID {
			err = c.sendTradeReview(ctx, *review)
			if err == nil {
				sentID = review.ID
			}
		}
		if result := data.Result; err == nil && result != nil && result.ID != sentResultID {
			err = c.sendTradeResult(ctx, *result)
			if err == nil {
				sentResultID = result.ID
			}
		}
		if err != nil && !failed && ctx.Err() == nil {
			slog.Warn("Telegram trading approvals unavailable", "error", err)
		}
		failed = err != nil
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (c *PortfolioCommands) sendTradeReview(ctx context.Context, review tradeReview) error {
	in, inErr := strconv.ParseUint(review.InAmount, 10, 64)
	out, outErr := strconv.ParseUint(review.OutAmount, 10, 64)
	fee, feeErr := strconv.ParseUint(review.FeeLamports, 10, 64)
	if inErr != nil || outErr != nil || feeErr != nil || in == 0 || out == 0 ||
		!tradeReviewID.MatchString(review.ID) || !tradeAssetMint.MatchString(review.Asset) || !tradeAssetSymbol.MatchString(review.Symbol) {
		return errTradeControl
	}
	side, from, to := "Покупка", "USDC", review.Symbol
	priceLimit := "Покупка по этой цене или дешевле."
	input, output := tradeDecimal(in, 6), tradeDecimal(out, 8)
	price := quotePriceUSDC(in, out)
	if review.Side == "SELL" {
		side, from, to = "Продажа", review.Symbol, "USDC"
		priceLimit = "Продажа по этой цене или дороже."
		input, output = tradeDecimal(in, 8), tradeDecimal(out, 6)
		price = quotePriceUSDC(out, in)
	} else if review.Side != "BUY" {
		return errTradeControl
	}
	message := fmt.Sprintf("Jupiter · %s %s\n%s %s → минимум %s %s\nЦена по котировке ≈ %s USDC за %s\n%s\nПри подтверждении бот проверит текущую цену.\nСетевая комиссия на момент предложения %s SOL\nMint %s",
		side, review.Symbol, input, from, output, to, price, review.Symbol, priceLimit, tradeDecimal(fee, 9), review.Asset)
	approve := "Подтвердить покупку"
	if review.Side == "SELL" {
		approve = "Подтвердить продажу"
	}
	keyboard := &telegramKeyboard{Rows: [][]telegramButton{
		{{Text: approve, CallbackData: "trade:approve:" + review.ID, Style: "primary"}},
		{{Text: "Отклонить заявку", CallbackData: "trade:decline:" + review.ID}},
	}}
	return c.telegram.sendMessage(ctx, message, keyboard)
}

func quotePriceUSDC(rawUSDC, rawXStock uint64) string {
	cash := new(big.Int).Mul(new(big.Int).SetUint64(rawUSDC), big.NewInt(100))
	return new(big.Rat).SetFrac(cash, new(big.Int).SetUint64(rawXStock)).FloatString(6)
}

func (c *PortfolioCommands) sendTradeResult(ctx context.Context, result tradeResult) error {
	var message string
	switch result.Status {
	case "price_limit_not_met":
		message = "Текущая цена хуже подтверждённой. Сделка не отправлена."
	case "candidate_rejected":
		message = "Сделка не прошла проверки и не была отправлена."
	case "settled":
		message = "Сделка исполнена и подтверждена в Solana."
	case "failed":
		message = "Транзакция завершилась без обмена."
	case "pending":
		message = "Результат отправки уточняется по Solana."
	case "unavailable":
		message = "Отправка по заявке не подтверждена."
	case "manual_buy_expired":
		message = "Истёк срок запроса котировки. Заявка не создана."
	case "manual_buy_blocked":
		message = "Запрос котировки закрыт. Проверьте торговую сессию, ручной режим и открытые заявки."
	case "manual_buy_position_limit":
		message = "Заявка не создана. В кошельке уже открыта позиция по другой бумаге."
	case "manual_buy_route_unavailable":
		message = "Заявка не создана. Для бумаги нет разрешённого маршрута из текущего списка."
	case "manual_buy_insufficient_cash":
		message = "Заявка не создана. В кошельке недостаточно USDC."
	case "manual_buy_quote_unavailable":
		message = "Заявка не создана. Не удалось получить котировку, которая проходит проверки Jupiter."
	default:
		return errTradeControl
	}
	if !tradeReviewID.MatchString(result.ID) {
		return errTradeControl
	}
	return c.telegram.Send(ctx, "Jupiter · "+message+"\nЗаявка "+result.ID)
}

func tradeDecimal(raw uint64, scale int) string {
	digits := strconv.FormatUint(raw, 10)
	if len(digits) <= scale {
		digits = strings.Repeat("0", scale+1-len(digits)) + digits
	}
	cut := len(digits) - scale
	return strings.TrimSuffix(strings.TrimRight(digits[:cut]+"."+digits[cut:], "0"), ".")
}
