package trading_api

import (
	"encoding/json"
	"regexp"
	"strings"
	"time"
)

const (
	portfolioResearchChartsHeader = "X-TradingBot-Research-Charts"
	chartSessions                 = 60
	maxArchivedCloseSessions      = 126
)

var archivedAdjustedClose = regexp.MustCompile(`^[0-9]{1,20}\.[0-9]{8}$`)

type researchPriceChart struct {
	CompletedAt time.Time  `json:"completed_at"`
	Closes      [][]string `json:"closes"`
}

func archivedPriceChart(raw, symbol string, asOf, completedAt time.Time) *researchPriceChart {
	var evidence struct {
		Records []struct {
			Kind     string    `json:"kind"`
			Provider string    `json:"provider"`
			RecordID string    `json:"record_id"`
			Symbol   string    `json:"symbol"`
			Ingested time.Time `json:"ingested_at"`
			Payload  struct {
				Currency       string     `json:"currency"`
				TimeBasis      string     `json:"event_time_basis"`
				SessionDate    string     `json:"session_date"`
				AdjustedCloses [][]string `json:"yahoo_adjusted_closes"`
			} `json:"payload"`
		} `json:"records"`
	}
	marketZone, err := time.LoadLocation("America/New_York")
	if err != nil || completedAt.Before(asOf) || json.Unmarshal([]byte(raw), &evidence) != nil {
		return nil
	}
	cutoff := asOf.In(marketZone).Format(time.DateOnly)
	var closes [][]string
	var latestIngest time.Time
	var latestSession string
	for _, record := range evidence.Records {
		payload := record.Payload
		if record.Kind != "bar" || record.Provider != "yahoo-finance" || record.RecordID != "completed-daily-technical" ||
			record.Symbol != symbol || record.Ingested.IsZero() || record.Ingested.After(asOf) ||
			payload.Currency != "USD" || payload.TimeBasis != "daily_bar_label" || payload.SessionDate > cutoff ||
			payload.SessionDate < latestSession || payload.SessionDate == latestSession && !record.Ingested.After(latestIngest) ||
			!validArchivedCloses(payload.AdjustedCloses, payload.SessionDate) {
			continue
		}
		closes, latestSession, latestIngest = payload.AdjustedCloses, payload.SessionDate, record.Ingested
	}
	if len(closes) == 0 {
		return nil
	}
	return &researchPriceChart{CompletedAt: completedAt.UTC(), Closes: closes[max(0, len(closes)-chartSessions):]}
}

func validArchivedCloses(closes [][]string, lastSession string) bool {
	if len(closes) < 2 || len(closes) > maxArchivedCloseSessions {
		return false
	}
	previous := ""
	for _, close := range closes {
		if len(close) != 2 || close[0] <= previous || !archivedAdjustedClose.MatchString(close[1]) ||
			strings.Trim(close[1], "0.") == "" {
			return false
		}
		if _, err := time.Parse(time.DateOnly, close[0]); err != nil {
			return false
		}
		previous = close[0]
	}
	return previous == lastSession
}
