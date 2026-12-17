package trading_api

import (
	"encoding/json"
	"fmt"
	"html"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"tradingbot/trading-api/internal/contract"
)

const (
	maxSourceRecordsPerSection = 5
	maxSourceRecordTextBytes   = 6000
	maxSourceURLBytes          = 768
)

var researchEvidenceSections = [...]struct{ field, title, kind string }{
	{"market_report", "Рынок", "bar"},
	{"fundamentals_report", "Фундаментальные данные", "filing"},
	{"news_report", "Новости", "news"},
}

var (
	sourceEmbeddedURL = regexp.MustCompile(`(?i)\b(?:https?://|tg://|www\.)[^\s]+`)
	sourceTimeZone    = time.FixedZone("МСК", 3*60*60)
)

type archivedSourceRecord struct {
	Kind      string                `json:"kind"`
	Provider  string                `json:"provider"`
	ID        string                `json:"record_id"`
	Symbol    string                `json:"symbol"`
	EventAt   time.Time             `json:"event_time"`
	Available time.Time             `json:"available_at"`
	Ingested  time.Time             `json:"ingested_at"`
	Payload   archivedSourcePayload `json:"payload"`
}

type archivedSourcePayload struct {
	Headline      string `json:"headline"`
	Title         string `json:"title"`
	Summary       string `json:"summary"`
	URL           string `json:"url"`
	SourceURL     string `json:"source_url"`
	Form          string `json:"form"`
	FilingDate    string `json:"filing_date"`
	SessionDate   string `json:"session_date"`
	TimestampKind string `json:"timestamp_kind"`
	archivedMarketValues
	StatementPeriodEnd string                  `json:"statement_period_end"`
	StatementFacts     []archivedStatementFact `json:"statement_facts"`
}

func (a archivedPortfolioResearch) decisionSources(intent contract.Intent) researchSection {
	var text strings.Builder
	seen := make(map[string]bool)
	remaining := maxSourceRecordTextBytes
	for _, id := range intent.Evidence {
		if seen[id] {
			continue
		}
		seen[id] = true
		symbol, field, ok := strings.Cut(id, ":")
		raw := a.Reports[symbol][field]
		if !ok || raw == "" {
			continue
		}
		for _, group := range researchEvidenceSections {
			if field != group.field {
				continue
			}
			if text.Len() == 0 {
				text.WriteString("Модель указала разделы ниже. Записи показаны из архива этих разделов.")
			}
			fmt.Fprintf(&text, "\n\n%s · %s", symbol, group.title)
			records := archivedSourceRecords(raw, symbol, group.kind, a.checkedBatch.AsOf)
			if len(records) == 0 {
				text.WriteString("\nАрхивные записи для показа недоступны.")
				break
			}
			shown := 0
			for _, record := range records[:min(len(records), maxSourceRecordsPerSection)] {
				entry := describeSourceRecord(record, a.checkedBatch.AsOf, "")
				if len(entry)+2 > remaining {
					break
				}
				fmt.Fprintf(&text, "\n\n%s", entry)
				remaining -= len(entry) + 2
				shown++
			}
			if shown < len(records) {
				fmt.Fprintf(&text, "\nЕщё %d записей в архивном разделе.", len(records)-shown)
			}
			break
		}
	}
	if text.Len() == 0 {
		text.WriteString("TradingAgents не указал источники для этого решения.")
	}
	return researchSection{Title: intent.Symbol + " • Источники решения", Text: text.String()}
}

func archivedSourceRecords(raw, symbol, kind string, asOf time.Time) []archivedSourceRecord {
	var report struct {
		Records []json.RawMessage `json:"records"`
	}
	if json.Unmarshal([]byte(raw), &report) != nil {
		return nil
	}
	var records []archivedSourceRecord
	for _, item := range report.Records {
		var record archivedSourceRecord
		if json.Unmarshal(item, &record) != nil || record.Symbol != symbol || record.Kind != kind ||
			record.EventAt.IsZero() || record.Available.Before(record.EventAt) ||
			record.Ingested.Before(record.Available) || record.Ingested.After(asOf) {
			continue
		}
		records = append(records, record)
	}
	slices.SortStableFunc(records, func(a, b archivedSourceRecord) int {
		if order := b.EventAt.Compare(a.EventAt); order != 0 {
			return order
		}
		return b.Ingested.Compare(a.Ingested)
	})
	return records
}

func describeSourceRecord(record archivedSourceRecord, asOf time.Time, details string) string {
	payload := record.Payload
	name := compactSourceLabel(payload.Headline, 180)
	if name == "" {
		name = compactSourceLabel(payload.Title, 180)
	}
	if name == "" {
		switch {
		case record.Kind == "filing" && payload.Form != "":
			name = "Форма " + compactSourceLabel(payload.Form, 24)
		case record.Kind == "filing":
			name = "Отчётность"
		case record.ID == "completed-daily-technical":
			name = "Дневные данные рынка"
		case record.ID == "market-price":
			name = "Рыночная цена"
		case record.Kind == "bar":
			name = "Рыночные данные"
		default:
			name = "Публикация"
		}
	}
	date := sourceRecordDate(record, asOf)
	if provider := compactSourceLabel(record.Provider, 60); provider != "" {
		date += " · " + provider
	}
	text := fmt.Sprintf("• %s\n%s", name, date)
	if details != "" {
		text += "\n" + details
	}
	if link := archivedSourceLink(payload.URL, payload.SourceURL); link != "" {
		text += "\n" + link
	}
	return text
}

func sourceRecordDate(record archivedSourceRecord, asOf time.Time) string {
	date := record.EventAt.In(sourceTimeZone).Format("02.01.2006")
	var label, day string
	switch {
	case record.Kind == "bar":
		label, day = "Торговая сессия", record.Payload.SessionDate
	case record.Payload.FilingDate != "":
		label, day = "Подано", record.Payload.FilingDate
	case record.Payload.TimestampKind == "atom_published" || record.Payload.TimestampKind == "rss_pub_date":
		return "Опубликовано " + date
	case record.Payload.TimestampKind == "atom_updated":
		return "Обновлено " + date
	}
	if parsed, err := time.Parse(time.DateOnly, day); err == nil && !parsed.After(asOf) {
		return label + " " + parsed.Format("02.01.2006")
	}
	return "Дата записи " + date
}

func compactSourceLabel(raw string, limit int) string {
	raw = sourceEmbeddedURL.ReplaceAllString(html.UnescapeString(raw), " ")
	return shortenRussianReason(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, raw), limit)
}

func archivedSourceLink(candidates ...string) string {
	for _, raw := range candidates {
		if len(raw) > maxSourceURLBytes || strings.ContainsRune(raw, '\\') || strings.ContainsFunc(raw, func(r rune) bool {
			return unicode.IsControl(r) || unicode.IsSpace(r) || unicode.Is(unicode.Cf, r)
		}) {
			continue
		}
		link, err := url.Parse(raw)
		if err != nil || (link.Scheme != "https" && link.Scheme != "http") || link.Hostname() == "" ||
			link.User != nil || !publicSourceParameters(link.RawQuery) ||
			(strings.Contains(link.Fragment, "=") && !publicSourceParameters(link.Fragment)) {
			continue
		}
		if canonical := link.String(); len(canonical) <= maxSourceURLBytes {
			return canonical
		}
	}
	return ""
}

func publicSourceParameters(raw string) bool {
	values, err := url.ParseQuery(raw)
	if err != nil {
		return false
	}
	for key := range values {
		key = strings.ToLower(key)
		if strings.HasPrefix(key, "x-amz-") || strings.HasPrefix(key, "x-goog-") {
			return false
		}
		switch strings.NewReplacer("-", "", "_", "").Replace(key) {
		case "key", "apikey", "auth", "authorization", "token", "accesstoken", "refreshtoken", "idtoken",
			"password", "passwd", "secret", "clientsecret", "signature", "sig":
			return false
		}
	}
	return true
}
