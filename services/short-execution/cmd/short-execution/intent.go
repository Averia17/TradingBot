package main

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"math/big"
	"os"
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
			NetBPS      int       `json:"conservative_net_return_bps"`
			Observation string    `json:"observation_sha256"`
			Liquidation *struct {
				Model      string `json:"model"`
				EntryPrice string `json:"entry_price_usd"`
				Quantity   string `json:"quantity"`
			} `json:"liquidation"`
			Inputs *struct {
				MarketObservation string    `json:"market_observation_sha256"`
				MarketObservedAt  time.Time `json:"market_observed_at"`
				MarketAvailableAt time.Time `json:"market_available_at"`
			} `json:"hyperliquid_inputs"`
		} `json:"short_signal"`
	}
	if json.Unmarshal(checked, &report) != nil || report.Short == nil {
		return errors.New("research did not select a short")
	}
	signal := report.Short
	if report.Route != "PERP_SHORT" || signal.Version != "0.2" || signal.Mode != "research" ||
		signal.Source != "observed_market" || signal.Action != execution.OpenShort || signal.ExpectedBPS >= 0 || signal.NetBPS <= 0 ||
		signal.AsOf.IsZero() || signal.AsOf.After(now) ||
		signal.ReviewHours < 1 || signal.ReviewHours > 720 ||
		signal.Leverage < 1 || signal.Leverage > 100 ||
		signal.MarketID != "xyz:"+signal.Symbol ||
		signal.Liquidation == nil || signal.Liquidation.Model != "hyperliquid_isolated_usdc_v1" ||
		signal.Inputs == nil || signal.Inputs.MarketObservation != signal.Observation {
		return errors.New("expected a Trade[XYZ] short recommendation with observed-market provenance")
	}
	observation, err := hex.DecodeString(signal.Observation)
	inputs := signal.Inputs
	if err != nil || len(observation) != 32 || hex.EncodeToString(observation) != signal.Observation ||
		inputs.MarketObservedAt.IsZero() || inputs.MarketAvailableAt.Before(inputs.MarketObservedAt) ||
		inputs.MarketAvailableAt.After(signal.AsOf) || now.Sub(inputs.MarketObservedAt) >= 5*time.Minute {
		return errors.New("stale or invalid Hyperliquid research observation")
	}
	deadline := signal.AsOf.Add(time.Duration(signal.ReviewHours) * time.Hour)
	if !deadline.After(now) {
		return errors.New("research signal is past its review deadline")
	}
	notional, entry := execution.Amount(signal.Notional), execution.Amount(signal.Liquidation.EntryPrice)
	limit, funds := execution.Amount(*price), execution.Amount(*collateral)
	if notional == nil || notional.Sign() <= 0 || entry == nil || entry.Sign() <= 0 ||
		limit == nil || limit.Cmp(entry) < 0 || funds == nil || funds.Sign() <= 0 {
		return errors.New("owner limit or collateral is invalid for the selected short")
	}
	quantity := execution.Amount(signal.Liquidation.Quantity)
	if quantity == nil || quantity.Sign() <= 0 || new(big.Rat).Mul(quantity, entry).Cmp(notional) != 0 {
		return errors.New("Hyperliquid quote does not match the research size")
	}
	required := new(big.Rat).Mul(quantity, limit)
	if required.Cmp(new(big.Rat).Mul(funds, big.NewRat(int64(signal.Leverage), 1))) > 0 {
		return errors.New("isolated collateral is below the proposed exposure")
	}
	expiry := now.Add(2 * time.Minute)
	if deadline.Before(expiry) {
		expiry = deadline
	}
	intent := execution.Intent{
		Version: execution.Version, Mode: "live", Venue: "hyperliquid", Action: execution.OpenShort,
		ID: *id, Symbol: signal.Symbol, MarketID: signal.MarketID, Quantity: signal.Liquidation.Quantity,
		LimitPriceUSD: *price, CollateralUSDC: *collateral, Leverage: signal.Leverage,
		ResearchSHA256: execution.Digest(raw), ExpiresAt: expiry.UTC(),
	}
	if err := intent.Validate(now); err != nil {
		return err
	}
	return json.NewEncoder(output).Encode(intent)
}
