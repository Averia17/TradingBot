package tests

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"tradingbot/portfolio-analytics/internal/analytics"
)

var instrument = analytics.Instrument{InstrumentID: "equity:ABC", RegistryVersion: "v1"}

func scenario(account string, start time.Time) []analytics.AccountEvent {
	id := func(number int) string { return fmt.Sprintf("7c4d4963-94e7-498b-8869-4e46feacbd%02d", number) }
	position := func(quantity, reserved string) *analytics.Balance {
		return &analytics.Balance{Instrument: instrument, QuantityRaw: quantity, ReservedQuantityRaw: reserved}
	}
	rows := []analytics.AccountEvent{
		{Kind: "paper_account.created", CashUSD: "1000", ReservedCashUSD: "0"},
		{Kind: "paper_order.reserved", CashUSD: "1000.00000000", ReservedCashUSD: "202", Position: position("0", "0")},
		{Kind: "paper_order.partially_filled", CashUSD: "923", ReservedCashUSD: "121", Position: position("4", "0"),
			Fill: &analytics.Fill{Side: "BUY", QuantityRaw: "4", GrossUSD: "76", FeeUSD: "1", OrderID: id(1), DecisionID: id(4), QuoteID: id(5)}},
		{Kind: "paper_order.unknown", CashUSD: "923", ReservedCashUSD: "121.00000000", Position: position("4", "0")},
		{Kind: "paper_order.cancelled", CashUSD: "923", ReservedCashUSD: "0", Position: position("4", "0")},
		{Kind: "paper_order.reserved", CashUSD: "923", ReservedCashUSD: "0", Position: position("4", "1")},
		{Kind: "paper_order.filled", CashUSD: "947.5", ReservedCashUSD: "0", Position: position("3", "0"),
			Fill: &analytics.Fill{Side: "SELL", QuantityRaw: "1", GrossUSD: "25", FeeUSD: "0.5", OrderID: id(5), DecisionID: id(3), QuoteID: id(4)}},
	}
	for i := range rows {
		row := &rows[i]
		row.Version, row.AccountID, row.EventID, row.AccountVersion = analytics.WireVersion, account, id(i), int64(i+1)
		row.RecordedAt = start.Add(time.Duration(i) * time.Hour)
		if row.Fill != nil {
			row.Fill.ObservedAt = row.RecordedAt.Add(-time.Minute)
		}
	}
	rows[0].EventID = account
	return rows
}

func valuationRecords(t *testing.T, account string, day, start time.Time) []analytics.Valuation {
	t.Helper()
	at := func(id, kind string, timestamp time.Time) analytics.Valuation {
		return analytics.Valuation{
			Version: analytics.WireVersion, AccountID: account, ID: id, Kind: kind, SourceID: "test-archive",
			SourceKind: "synthetic_fixture", ObservedAt: timestamp, AvailableAt: timestamp,
		}
	}
	raw, err := os.ReadFile("testdata/valid-paper-valuation-event.json")
	if err != nil {
		t.Fatal(err)
	}
	var mark analytics.Valuation
	if err := json.Unmarshal(raw, &mark); err != nil {
		t.Fatal(err)
	}
	mark.AccountID, mark.ObservedAt = account, start.Add(8*time.Hour)
	mark.AvailableAt = mark.ObservedAt.Add(10 * time.Second)
	before := at("bench-start", "benchmark", start.Add(-time.Hour))
	before.Benchmark = &analytics.Benchmark{SeriesID: "test-total-return", Level: "100"}
	after := at("bench-close", "benchmark", start.Add(30*time.Hour))
	after.Benchmark = &analytics.Benchmark{SeriesID: "test-total-return", Level: "101"}
	expense := at("expense", "operating_cost", start.Add(2*time.Hour))
	expense.Cost = &analytics.Cost{Category: "llm", AmountUSD: "1"}
	coverage := at("closure", "cost_coverage", day)
	coverage.Coverage = &analytics.Coverage{
		FirstDay: day.AddDate(0, 0, -2).Format(time.DateOnly), LastDay: day.AddDate(0, 0, -1).Format(time.DateOnly),
		Categories: map[string]string{"llm": "complete", "data": "zero", "additional_execution_fees": "zero", "chain_fees": "zero",
			"fx": "zero", "infrastructure": "zero", "issuer_drag": "zero", "other_operating": "zero"},
	}
	return []analytics.Valuation{mark, before, after, expense, coverage}
}
