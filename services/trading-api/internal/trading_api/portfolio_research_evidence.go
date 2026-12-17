package trading_api

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	maxPaperNews    = 5
	maxPaperFilings = 4
)

var evidenceDecimal = regexp.MustCompile(`^-?(0|[1-9][0-9]{0,20})(\.[0-9]{1,8})?$`)

type archivedMarketValues struct {
	Currency   string            `json:"currency"`
	QuoteType  string            `json:"quote_type"`
	Price      string            `json:"price_usd"`
	Open       string            `json:"open"`
	High       string            `json:"high"`
	Low        string            `json:"low"`
	Close      string            `json:"close"`
	Volume     json.Number       `json:"volume"`
	Indicators map[string]string `json:"indicators"`
}

type archivedEquityPrice struct {
	Session    string    `json:"session"`
	Status     string    `json:"status"`
	Currency   string    `json:"currency"`
	Price      string    `json:"price_usd"`
	Basis      string    `json:"basis"`
	ObservedAt time.Time `json:"observed_at"`
}

type archivedStatementFact struct {
	Concept string `json:"concept"`
	Unit    string `json:"unit"`
	Start   string `json:"period_start"`
	End     string `json:"period_end"`
	Value   string `json:"value"`
}

func renderEvidenceSection(raw, symbol, kind string, asOf time.Time) string {
	records := archivedSourceRecords(raw, symbol, kind, asOf)
	var content string
	switch kind {
	case "bar":
		content = renderPaperMarket(records, archivedCurrentEquityPrice(raw), asOf)
	case "filing":
		content = renderPaperFilings(records, asOf)
	case "news":
		content = renderPaperPublications(records, asOf, maxPaperNews)
	}
	if content == "" {
		content = "В сохранённом снимке нет данных для этого раздела."
	}
	return fmt.Sprintf("Снимок на %s МСК\n\n%s", asOf.In(sourceTimeZone).Format("02.01.2006 15:04"), content)
}

func archivedCurrentEquityPrice(raw string) *archivedEquityPrice {
	var report struct {
		Price *archivedEquityPrice `json:"current_equity_price"`
	}
	if json.Unmarshal([]byte(raw), &report) != nil {
		return nil
	}
	return report.Price
}

func renderCurrentEquityPrice(price *archivedEquityPrice, asOf time.Time) string {
	if price == nil {
		return ""
	}
	if price.Status == "unavailable" {
		return "Свежая цена базовой акции для текущей сессии недоступна."
	}
	if price.Status != "available" || price.Currency != "USD" || !positiveEvidenceAmount(price.Price) ||
		price.ObservedAt.IsZero() || price.ObservedAt.After(asOf) {
		return ""
	}
	var label string
	switch {
	case price.Session == "pre" && price.Basis == "completed_minute_close":
		label = "Премаркет · закрытие минутного бара"
	case price.Session == "regular" && price.Basis == "regular_market_last_trade":
		label = "Основная сессия · последняя сделка"
	case price.Session == "post" && price.Basis == "completed_minute_close":
		label = "Постмаркет · закрытие минутного бара"
	default:
		return ""
	}
	return fmt.Sprintf("%s — %s USD\n%s МСК",
		label, displayEvidenceAmount(price.Price), price.ObservedAt.In(sourceTimeZone).Format("02.01.2006 15:04"))
}

func renderPaperMarket(records []archivedSourceRecord, current *archivedEquityPrice, asOf time.Time) string {
	var trade, daily *archivedSourceRecord
	for i := range records {
		record := &records[i]
		payload := record.Payload
		if record.Provider != "yahoo-finance" || payload.Currency != "USD" {
			continue
		}
		switch record.ID {
		case "market-price":
			if trade == nil && payload.QuoteType == "regular_market_last_trade" && positiveEvidenceAmount(payload.Price) {
				trade = record
			}
		case "completed-daily-technical":
			if sessionDate, err := time.Parse(time.DateOnly, payload.SessionDate); daily == nil && err == nil && !sessionDate.After(asOf) {
				daily = record
			}
		}
	}
	var blocks []string
	var link string
	currentText := renderCurrentEquityPrice(current, asOf)
	if currentText != "" {
		blocks = append(blocks, currentText)
	}
	if trade != nil {
		if currentText == "" || current.Status != "available" || current.Session != "regular" ||
			current.Price != trade.Payload.Price || !current.ObservedAt.Equal(trade.EventAt) {
			blocks = append(blocks, fmt.Sprintf("Последняя сделка в основной сессии — %s USD\n%s МСК",
				displayEvidenceAmount(trade.Payload.Price), trade.EventAt.In(sourceTimeZone).Format("02.01.2006 15:04")))
		}
		link = archivedSourceLink(trade.Payload.SourceURL)
	}
	if daily != nil {
		payload := daily.Payload
		lines := []string{sourceRecordDate(*daily, asOf)}
		for _, price := range []struct{ label, amount string }{
			{"Открытие", payload.Open}, {"Максимум", payload.High}, {"Минимум", payload.Low}, {"Закрытие", payload.Close},
		} {
			if positiveEvidenceAmount(price.amount) {
				lines = append(lines, price.label+" — "+displayEvidenceAmount(price.amount)+" USD")
			}
		}
		if volume := payload.Volume.String(); !strings.ContainsAny(volume, ".-") {
			if formatted := displayEvidenceAmount(volume); formatted != "" {
				lines = append(lines, "Объём — "+formatted+" акций")
			}
		}
		var indicators []string
		for _, item := range []struct{ key, label, unit string }{
			{"sma20", "Средняя за 20 сессий", " USD"}, {"sma50", "Средняя за 50 сессий", " USD"},
			{"sma200", "Средняя за 200 сессий", " USD"}, {"rsi14", "RSI (14)", ""}, {"atr14", "ATR (14)", " USD"},
		} {
			if formatted := displayEvidenceAmount(payload.Indicators[item.key]); formatted != "" {
				indicators = append(indicators, item.label+" — "+formatted+item.unit)
			}
		}
		blocks = append(blocks, strings.Join(lines, "\n"))
		if len(indicators) > 0 {
			blocks = append(blocks, "Дневные индикаторы\n"+strings.Join(indicators, "\n"))
		}
		if dailyLink := archivedSourceLink(payload.SourceURL); dailyLink != "" {
			link = dailyLink
		}
	}
	if link != "" {
		blocks = append(blocks, "Источник · Yahoo Finance\n"+link)
	}
	return strings.Join(blocks, "\n\n")
}

func renderPaperFilings(records []archivedSourceRecord, asOf time.Time) string {
	if len(records) == 0 {
		return ""
	}
	statement := -1
	latestPeriod := ""
	var facts string
	for i, record := range records {
		payload := record.Payload
		if payload.StatementPeriodEnd <= latestPeriod {
			continue
		}
		if text := renderStatementFacts(payload, asOf); text != "" {
			statement, latestPeriod, facts = i, payload.StatementPeriodEnd, text
		}
	}
	if statement == -1 {
		return "Числовые показатели отчётности в этом снимке отсутствуют.\n\n" +
			renderPaperPublications(records, asOf, maxPaperFilings)
	}
	main := records[statement]
	details := []string{facts}
	if form := compactSourceLabel(main.Payload.Form, 24); form != "" {
		details = append([]string{"Форма " + form}, details...)
	}
	text := describeSourceRecord(main, asOf, strings.Join(details, "\n\n"))
	// Keep the newest filings alongside the most recent reporting period with usable figures.
	other := append(slices.Clone(records[:statement]), records[statement+1:]...)
	if len(other) != 0 {
		text += "\n\nДругие публикации\n\n" + renderPaperPublications(other, asOf, maxPaperFilings-1)
	}
	return text
}

func renderPaperPublications(records []archivedSourceRecord, asOf time.Time, limit int) string {
	entries := make([]string, 0, min(len(records), limit))
	for _, record := range records[:min(len(records), limit)] {
		summary := compactSourceLabel(record.Payload.Summary, 280)
		if summary == compactSourceLabel(record.Payload.Headline, 280) || summary == compactSourceLabel(record.Payload.Title, 280) {
			summary = ""
		}
		entries = append(entries, describeSourceRecord(record, asOf, summary))
	}
	return strings.Join(entries, "\n\n")
}

func renderStatementFacts(payload archivedSourcePayload, asOf time.Time) string {
	end, err := time.Parse(time.DateOnly, payload.StatementPeriodEnd)
	if err != nil || end.After(asOf) {
		return ""
	}
	// Each row keeps the period reported for that exact figure.
	byPeriod := make(map[string]map[string]string)
	for _, fact := range payload.StatementFacts {
		if fact.Unit != "USD" || fact.End != payload.StatementPeriodEnd {
			continue
		}
		if fact.Start != "" {
			if start, err := time.Parse(time.DateOnly, fact.Start); err != nil || start.After(end) {
				continue
			}
		}
		if value := displayEvidenceAmount(fact.Value); value != "" {
			if byPeriod[fact.Start] == nil {
				byPeriod[fact.Start] = make(map[string]string)
			}
			byPeriod[fact.Start][fact.Concept] = value
		}
	}
	periods := make([]string, 0, len(byPeriod))
	for period := range byPeriod {
		periods = append(periods, period)
	}
	slices.SortFunc(periods, func(a, b string) int { return strings.Compare(b, a) })
	var blocks []string
	for _, period := range periods {
		values := byPeriod[period]
		lines := []string{"Баланс на " + end.Format("02.01.2006")}
		if period != "" {
			start, _ := time.Parse(time.DateOnly, period)
			lines[0] = fmt.Sprintf("Период с %s по %s", start.Format("02.01.2006"), end.Format("02.01.2006"))
			for _, metric := range []struct{ label, value string }{
				{"Выручка", statementRevenue(values)}, {"Валовая прибыль", values["GrossProfit"]},
				{"Операционная прибыль", values["OperatingIncomeLoss"]}, {"Чистая прибыль", values["NetIncomeLoss"]},
				{"Операционный денежный поток", values["NetCashProvidedByUsedInOperatingActivities"]},
				{"Капитальные затраты", values["PaymentsToAcquirePropertyPlantAndEquipment"]},
			} {
				if metric.value != "" {
					lines = append(lines, metric.label+" — "+metric.value+" USD")
				}
			}
		} else {
			for _, metric := range []struct{ label, value string }{
				{"Активы", values["Assets"]}, {"Обязательства", values["Liabilities"]},
				{"Денежные средства и эквиваленты", values["CashAndCashEquivalentsAtCarryingValue"]},
			} {
				if metric.value != "" {
					lines = append(lines, metric.label+" — "+metric.value+" USD")
				}
			}
		}
		if len(lines) > 1 {
			blocks = append(blocks, strings.Join(lines, "\n"))
		}
	}
	return strings.Join(blocks, "\n\n")
}

func statementRevenue(values map[string]string) string {
	for _, concept := range []string{
		"Revenues", "RevenueFromContractWithCustomerExcludingAssessedTax", "RevenueFromContractWithCustomerIncludingAssessedTax",
	} {
		if value := values[concept]; value != "" {
			return value
		}
	}
	return ""
}

func positiveEvidenceAmount(value string) bool {
	return evidenceDecimal.MatchString(value) && !strings.HasPrefix(value, "-") && strings.Trim(value, "0.") != ""
}

func displayEvidenceAmount(value string) string {
	if !evidenceDecimal.MatchString(value) {
		return ""
	}
	whole, fraction, hasFraction := strings.Cut(value, ".")
	digits := strings.TrimPrefix(whole, "-")
	var display strings.Builder
	if len(digits) != len(whole) {
		display.WriteByte('-')
	}
	for i := range len(digits) {
		if i > 0 && (len(digits)-i)%3 == 0 {
			display.WriteByte(' ')
		}
		display.WriteByte(digits[i])
	}
	if hasFraction {
		display.WriteByte('.')
		display.WriteString(fraction)
	}
	return display.String()
}
