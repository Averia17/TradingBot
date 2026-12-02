package main

import (
	"encoding/json"
	"errors"
	"flag"
	"io"
	"math/big"
	"os"
	"strings"
	"time"

	"tradingbot/short-execution/internal/execution"
)

func liveIntent(args []string, output io.Writer, now time.Time) error {
	flags := flag.NewFlagSet("intent", flag.ContinueOnError)
	path := flags.String("signal", "", "equity-theses --recommend-route JSON output")
	id := flags.String("id", "", "unique live intent ID")
	price := flags.String("limit-price-usd", "", "owner's minimum short entry price in USD")
	collateral := flags.String("collateral-usdc", "", "actual funded isolated subaccount's USDC")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *path == "" || *id == "" || len(*id) > 96 || flags.NArg() != 0 {
		return errors.New("intent requires --signal, --id, --limit-price-usd and --collateral-usdc")
	}
	file, err := os.Open(*path)
	if err != nil {
		return err
	}
	defer file.Close()
	const maximum = 512 << 10
	raw, err := io.ReadAll(io.LimitReader(file, maximum+1))
	if err != nil || len(raw) > maximum {
		return errors.New("invalid or oversized research signal")
	}
	var checked json.RawMessage
	if execution.Decode(raw, &checked) != nil {
		return errors.New("invalid research signal JSON")
	}
	var report struct {
		Route string `json:"route_action"`
		Short *struct {
			Version     string    `json:"schema_version"`
			Mode        string    `json:"execution_mode"`
			Source      string    `json:"source_mode"`
			Action      string    `json:"action"`
			Symbol      string    `json:"symbol"`
			MarketID    string    `json:"market_id"`
			Notional    string    `json:"notional_usd"`
			Leverage    int       `json:"leverage"`
			AsOf        time.Time `json:"as_of"`
			ReviewHours int       `json:"review_in_hours"`
			ExpectedBPS int       `json:"expected_price_return_bps"`
			Observation string    `json:"observation_sha256"`
			Liquidation *struct {
				Model      string `json:"model"`
				EntryPrice string `json:"entry_price_usd"`
			} `json:"liquidation"`
			Inputs *struct {
				MarketObservation string `json:"market_observation_sha256"`
			} `json:"phoenix_inputs"`
		} `json:"short_signal"`
	}
	if json.Unmarshal(checked, &report) != nil || report.Short == nil {
		return errors.New("research did not select a short")
	}
	signal := report.Short
	if report.Route != "PERP_SHORT" || signal.Version != "0.1" || signal.Mode != "research" ||
		signal.Source != "observed_market" || signal.Action != execution.OpenShort || signal.ExpectedBPS >= 0 ||
		signal.AsOf.IsZero() || signal.AsOf.After(now) ||
		signal.ReviewHours < 1 || signal.ReviewHours > 720 ||
		signal.Leverage < 1 || signal.Leverage > 100 ||
		!strings.HasPrefix(signal.MarketID, "phoenix-") ||
		signal.Liquidation == nil || signal.Liquidation.Model != "phoenix_isolated_usdc_v1" ||
		signal.Inputs == nil || len(signal.Observation) != 64 || signal.Inputs.MarketObservation != signal.Observation {
		return errors.New("expected a Phoenix short recommendation with observed-market provenance")
	}
	deadline := signal.AsOf.Add(time.Duration(signal.ReviewHours) * time.Hour)
	if !deadline.After(now) {
		return errors.New("Phoenix research signal is past its review deadline")
	}
	notional, entry := execution.Amount(signal.Notional), execution.Amount(signal.Liquidation.EntryPrice)
	limit, funds := execution.Amount(*price), execution.Amount(*collateral)
	if notional == nil || notional.Sign() <= 0 || entry == nil || entry.Sign() <= 0 ||
		limit == nil || limit.Cmp(entry) < 0 || funds == nil || funds.Sign() <= 0 {
		return errors.New("owner limit or collateral is invalid for the selected short")
	}
	quantity := new(big.Rat).Quo(notional, entry)
	if !quantity.IsInt() || !quantity.Num().IsInt64() || quantity.Num().Int64() > 1_000_000 {
		return errors.New("Phoenix quote does not match the research size")
	}
	required := new(big.Rat).Mul(quantity, limit)
	if required.Cmp(new(big.Rat).Mul(funds, big.NewRat(int64(signal.Leverage), 1))) > 0 {
		return errors.New("isolated collateral is below the proposed exposure")
	}
	expiry := now.Add(2 * time.Minute)
	if deadline.Before(expiry) {
		expiry = deadline
	}
	return json.NewEncoder(output).Encode(execution.Intent{
		Version: execution.Version, Mode: "live", Venue: "phoenix", Action: execution.OpenShort,
		ID: *id, Symbol: signal.Symbol, MarketID: signal.MarketID, Quantity: quantity.Num().String(),
		LimitPriceUSD: *price, CollateralUSDC: *collateral, Leverage: signal.Leverage,
		ResearchSHA256: execution.Digest(raw), ExpiresAt: expiry.UTC(),
	})
}
