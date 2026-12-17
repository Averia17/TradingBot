package jupiter_autotrade

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"time"
)

// FindFollowUpArchiveEvent evaluates the current pinned publication using the
// news or close visible after the parent portfolio snapshot.
func FindFollowUpArchiveEvent(config ResearchConfig, source string, after, now time.Time) (*FollowUpArchiveEvent, error) {
	root, err := os.OpenRoot(config.ArchiveRoot)
	if err != nil {
		return nil, errResearchArchive
	}
	defer root.Close()
	identity, err := readResearchRegistry(root, config, now)
	if err != nil {
		return nil, err
	}
	if source == "sec_earnings" && identity.SECCIK == nil {
		return nil, errResearchArchive
	}
	rows, err := readResearchArchive(root, config.DataManifest)
	if err != nil {
		return nil, err
	}
	var selected *FollowUpArchiveEvent
	for _, row := range rows {
		if row.Symbol != identity.Symbol || row.EventTime.Before(identity.EffectiveAt) ||
			(source != "sec_earnings" && !slices.Contains(identity.Providers, row.Provider)) ||
			!researchIDPattern.MatchString(row.ID) ||
			row.Revision < 1 || row.IngestedAt.After(now) ||
			row.AvailableAt.Before(row.EventTime) || row.IngestedAt.Before(row.AvailableAt) {
			continue
		}
		event := followUpArchiveFact(row, identity, source)
		if event == nil || !event.OccurredAt.After(after) || event.OccurredAt.After(row.AvailableAt) {
			continue
		}
		if selected == nil || event.OccurredAt.After(selected.OccurredAt) ||
			event.OccurredAt.Equal(selected.OccurredAt) && event.Revision > selected.Revision {
			selected = event
		}
	}
	return selected, nil
}

func followUpArchiveFact(row researchArchiveBar, identity researchRegistryEntry, source string) *FollowUpArchiveEvent {
	var payload struct {
		SecurityID  string          `json:"security_id"`
		CIK         string          `json:"cik"`
		Form        string          `json:"form"`
		Items       json.RawMessage `json:"items"`
		Close       string          `json:"close"`
		Price       string          `json:"price_usd"`
		PriorHigh   string          `json:"previous_30m_high_usd"`
		VWAP        string          `json:"vwap_estimate_usd"`
		Currency    string          `json:"currency"`
		SessionDate string          `json:"session_date"`
		EventBasis  string          `json:"event_time_basis"`
	}
	if json.Unmarshal(row.Payload, &payload) != nil || payload.SecurityID != identity.SecurityID {
		return nil
	}
	event := &FollowUpArchiveEvent{Provider: row.Provider, RecordID: row.ID, Revision: row.Revision,
		OccurredAt: row.EventTime, IngestedAt: row.IngestedAt}
	switch source {
	case "session_close":
		price, ok := parseResearchAmount(payload.Close)
		if row.Provider != "yahoo-finance" || row.Kind != "bar" || row.ID != "completed-daily-technical" ||
			payload.Currency != "USD" || payload.EventBasis != "daily_bar_label" || !ok || price.Sign() <= 0 {
			return nil
		}
		event.OccurredAt = regularSessionClose(payload.SessionDate)
		event.PriceUSD = payload.Close
	case IntradayBreakout:
		price, priceOK := parseResearchAmount(payload.Price)
		high, highOK := parseResearchAmount(payload.PriorHigh)
		vwap, vwapOK := parseResearchAmount(payload.VWAP)
		if row.Provider != "yahoo-finance" || row.Kind != "bar" || row.ID != "intraday-breakout" ||
			payload.Currency != "USD" || payload.EventBasis != "completed_minute_end" ||
			!row.EventTime.Equal(row.EventTime.Truncate(time.Minute)) || !shadowRegularSession(row.EventTime.Add(-time.Second)) ||
			!priceOK || !highOK || !vwapOK || high.Sign() <= 0 || vwap.Sign() <= 0 || price.Cmp(high) <= 0 || price.Cmp(vwap) <= 0 {
			return nil
		}
		event.PriceUSD = payload.Price
	case "sec_earnings":
		if row.Provider != "sec-edgar" || row.Kind != "filing" || payload.Form != "8-K" ||
			identity.SECCIK == nil || payload.CIK != *identity.SECCIK || !earningsItem(payload.Items) {
			return nil
		}
	default:
		return nil
	}
	return event
}

func earningsItem(raw json.RawMessage) bool {
	var items string
	if json.Unmarshal(raw, &items) == nil {
		for _, item := range strings.Split(items, ",") {
			if strings.TrimSpace(item) == "2.02" {
				return true
			}
		}
		return false
	}
	var list []string
	return json.Unmarshal(raw, &list) == nil && slices.Contains(list, "2.02")
}

func regularSessionClose(day string) time.Time {
	if newYorkError != nil {
		return time.Time{}
	}
	session, err := time.ParseInLocation(time.DateOnly, day, newYork)
	if err != nil {
		return time.Time{}
	}
	hour := 16
	if _, short := marketEarlyCloses[day]; short {
		hour = 13
	}
	closeAt := time.Date(session.Year(), session.Month(), session.Day(), hour, 0, 0, 0, newYork)
	if !shadowRegularSession(closeAt.Add(-time.Second)) {
		return time.Time{}
	}
	return closeAt.UTC()
}

func RegularCloseSince(after, now time.Time) bool {
	if newYorkError != nil {
		return false
	}
	closeAt := regularSessionClose(now.In(newYork).Format(time.DateOnly))
	return closeAt.After(after) && !closeAt.After(now)
}

func RegularEquitySessionOpen(at time.Time) bool { return shadowRegularSession(at) }
