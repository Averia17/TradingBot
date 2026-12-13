package tests

import (
	"testing"
	"time"

	"tradingbot/venue-quotes/internal/jupiter_autotrade"
)

func marketTime(t *testing.T, text string) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339, text)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

func TestXStocksResearchHours(t *testing.T) {
	for _, tc := range []struct {
		name, at string
		open     bool
	}{
		{"sunday_before_open", "2026-12-13T20:59:59-05:00", false},
		{"sunday_open", "2026-12-13T21:00:00-05:00", true},
		{"weekday_overnight", "2026-12-08T03:07:00-05:00", true},
		{"weekday_pause_starts", "2026-12-08T20:00:00-05:00", false},
		{"weekday_pause_ends", "2026-12-08T21:00:00-05:00", true},
		{"friday_close", "2026-12-11T20:00:00-05:00", false},
		{"saturday", "2026-12-12T15:07:00-05:00", false},
		{"holiday_eve_no_overnight", "2026-12-24T21:00:00-05:00", false},
		{"holiday", "2026-12-25T13:07:00-05:00", false},
		{"short_session_after_core_close", "2026-12-24T16:59:59-05:00", true},
		{"short_session_late_close", "2026-12-24T17:00:00-05:00", false},
		{"holiday_evening_reopen", "2027-01-18T21:00:00-05:00", true},
		{"summer_pause_utc", "2027-06-08T00:07:00Z", false},
		{"summer_reopen_utc", "2027-06-08T01:07:00Z", true},
		{"unknown_calendar_year", "2029-01-03T12:07:00-05:00", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := jupiter_autotrade.XStocksResearchOpen(marketTime(t, tc.at)); got != tc.open {
				t.Fatalf("market open = %t, want %t", got, tc.open)
			}
		})
	}
	if got := jupiter_autotrade.NextXStocksResearchRun(marketTime(t, "2028-12-29T19:07:00-05:00")); !got.IsZero() {
		t.Fatalf("next run outside the published calendar = %s", got)
	}
}

func TestNextXStocksResearchRun(t *testing.T) {
	for _, tc := range []struct{ name, after, want string }{
		{"maintenance_hour", "2026-12-07T19:07:00-05:00", "2026-12-07T21:07:00-05:00"},
		{"weekend", "2026-12-11T19:07:00-05:00", "2026-12-13T21:07:00-05:00"},
		{"holiday_and_weekend", "2026-12-24T16:07:00-05:00", "2026-12-27T21:07:00-05:00"},
		{"spring_time_change", "2027-03-12T19:07:00-05:00", "2027-03-14T21:07:00-04:00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := marketTime(t, tc.want)
			if got := jupiter_autotrade.NextXStocksResearchRun(marketTime(t, tc.after)); !got.Equal(want) {
				t.Fatalf("next run = %s, want %s", got, want)
			}
		})
	}
}

func TestXStocksResearchSlotsUseThePortfolioInterval(t *testing.T) {
	at := marketTime(t, "2026-12-08T15:00:00Z")
	first := jupiter_autotrade.NextXStocksResearchRun(at)
	next := jupiter_autotrade.NextXStocksResearchRun(first)
	interval := jupiter_autotrade.XStocksResearchInterval
	if next.Sub(first) != interval {
		t.Fatalf("next portfolio run = %s after the previous run, want %s", next.Sub(first), interval)
	}
	if jupiter_autotrade.XStocksResearchSlot(next).Sub(jupiter_autotrade.XStocksResearchSlot(first)) != interval {
		t.Fatal("consecutive runs must occupy different portfolio slots")
	}
}
