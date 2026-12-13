package jupiter_autotrade

import (
	"time"
	_ "time/tzdata" // Include IANA time zones in the scratch production image.
)

// XStocksResearchInterval is the cadence of regular portfolio research in whole minutes.
const XStocksResearchInterval = time.Hour

const XStocksResearchOffset = (7 * time.Minute) % XStocksResearchInterval

var newYork, newYorkError = time.LoadLocation("America/New_York")

// Published NYSE calendar through 2028. Dates use the session's trade date.
const marketCalendarLastYear = 2028

var marketHolidays = map[string]struct{}{
	"2026-01-01": {}, "2026-01-19": {}, "2026-02-16": {}, "2026-04-03": {}, "2026-05-25": {},
	"2026-06-19": {}, "2026-07-03": {}, "2026-09-07": {}, "2026-11-26": {}, "2026-12-25": {},
	"2027-01-01": {}, "2027-01-18": {}, "2027-02-15": {}, "2027-03-26": {}, "2027-05-31": {},
	"2027-06-18": {}, "2027-07-05": {}, "2027-09-06": {}, "2027-11-25": {}, "2027-12-24": {},
	"2028-01-17": {}, "2028-02-21": {}, "2028-04-14": {}, "2028-05-29": {}, "2028-06-19": {},
	"2028-07-04": {}, "2028-09-04": {}, "2028-11-23": {}, "2028-12-25": {},
}

var marketEarlyCloses = map[string]struct{}{
	"2026-11-27": {}, "2026-12-24": {}, "2027-11-26": {}, "2028-07-03": {}, "2028-11-24": {},
}

// XStocksResearchOpen gates scheduled research on the published underlying
// NYSE Arca session, including overnight, extended and shortened sessions.
func XStocksResearchOpen(at time.Time) bool {
	if newYorkError != nil {
		return false
	}
	local := at.In(newYork)
	tradeDate := local
	if local.Hour() >= 21 {
		tradeDate = local.AddDate(0, 0, 1)
	}
	if tradeDate.Year() < 2026 || tradeDate.Year() > marketCalendarLastYear ||
		tradeDate.Weekday() == time.Saturday || tradeDate.Weekday() == time.Sunday {
		return false
	}
	day := tradeDate.Format(time.DateOnly)
	if _, holiday := marketHolidays[day]; holiday {
		return false
	}
	// The current overnight session was introduced on Dec 6, 2026 for Dec 7.
	if day < "2026-12-07" && (local.Hour() < 4 || local.Hour() >= 20) {
		return false
	}
	if local.Hour() >= 21 {
		return true
	}
	if _, short := marketEarlyCloses[day]; short {
		return local.Hour() < 17
	}
	return local.Hour() < 20
}

// shadowRegularSession limits the equity reference to the regular NYSE
// session. The wider xStocks trading session has different price availability.
func shadowRegularSession(at time.Time) bool {
	if !XStocksResearchOpen(at) {
		return false
	}
	local := at.In(newYork)
	minute := local.Hour()*60 + local.Minute()
	closeMinute := 16 * 60
	if _, short := marketEarlyCloses[local.Format(time.DateOnly)]; short {
		closeMinute = 13 * 60
	}
	return minute >= 9*60+30 && minute < closeMinute
}

// XStocksResearchSlot identifies the regular portfolio occurrence for at.
func XStocksResearchSlot(at time.Time) time.Time {
	return at.UTC().Truncate(XStocksResearchInterval)
}

// NextXStocksResearchRun returns the next open slot, or zero when calendar
// coverage ends. It does not replay passed slots after downtime.
func NextXStocksResearchRun(after time.Time) time.Time {
	if newYorkError != nil {
		return time.Time{}
	}
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, newYork)
	if after.Before(start) {
		after = start.Add(-time.Nanosecond)
	}
	next := XStocksResearchSlot(after).Add(XStocksResearchOffset)
	if !next.After(after) {
		next = next.Add(XStocksResearchInterval)
	}
	end := time.Date(marketCalendarLastYear+1, 1, 1, 0, 0, 0, 0, newYork)
	for ; next.Before(end); next = next.Add(XStocksResearchInterval) {
		if XStocksResearchOpen(next) {
			return next
		}
	}
	return time.Time{}
}
