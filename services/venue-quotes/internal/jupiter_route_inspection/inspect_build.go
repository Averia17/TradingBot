package jupiter_route_inspection

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"time"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/jupiter_signing"
	"tradingbot/venue-quotes/internal/jupiter_verify"
	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/secret_file"
	"tradingbot/venue-quotes/internal/solana_balance"
)

func Run(ctx context.Context, args []string, getenv func(string) string, output io.Writer) error {
	slippage := uint16(jupiter.LiveSlippageLimitBPS)
	if len(args) > 0 && args[0] == "--exact-price" {
		slippage, args = 0, args[1:]
	}
	if len(args) == 2 {
		return inspectBuildRoute(ctx, getenv, args[0], args[1], solana_balance.XStockNVDAMint, jupiter.BuildRoute{}, slippage, output)
	}
	if len(args) < 4 || len(args) > 6 {
		return errors.New("usage: jupiter-autotrade --inspect-build-route [--exact-price] BUY|SELL RAW_AMOUNT ASSET_MINT POOL [MAX_ACCOUNTS] [orca_whirlpool|fluxbeam]")
	}
	route := jupiter.BuildRoute{Pool: args[3]}
	if venue := jupiter.BuildVenue(args[len(args)-1]); len(args) > 4 && venue.Supported() && venue != "" {
		route.Venue = venue
		args = args[:len(args)-1]
	}
	if route.Venue == jupiter.FluxBeamVenue && slippage != 0 {
		return errors.New("FluxBeam inspection requires --exact-price")
	}
	if len(args) > 5 {
		return errors.New("unsupported Jupiter Build venue")
	}
	if len(args) == 5 {
		maxAccounts, err := strconv.ParseUint(args[4], 10, 8)
		if err != nil || maxAccounts == 0 || maxAccounts > 64 {
			return errors.New("Jupiter Build max accounts must be between 1 and 64")
		}
		route.MaxAccounts = uint8(maxAccounts)
	}
	return inspectBuildRoute(ctx, getenv, args[0], args[1], args[2], route, slippage, output)
}

func inspectBuildRoute(ctx context.Context, getenv func(string) string, side, amount, mint string, route jupiter.BuildRoute, slippage uint16, output io.Writer) error {
	if _, ok := quotes.PositiveAmount(amount); !ok || (side != "BUY" && side != "SELL") {
		return errors.New("inspection requires BUY or SELL and a positive raw amount")
	}
	owner := getenv("TRADINGBOT_JUPITER_WALLET")
	if !solana_balance.ValidAddress(owner) || getenv(jupiter_signing.WalletSeedEnv) != "" {
		return errors.New("inspection requires a configured public wallet address")
	}
	apiKey, err := secret_file.Value(getenv, jupiter.APIKeyEnv)
	if err != nil {
		return err
	}
	if apiKey == "" && getenv(jupiter.EnvironmentEnv) != "prod" {
		apiKey, err = jupiter.ReadAPIKey(getenv)
	}
	if err != nil || apiKey == "" {
		return errors.New("inspection requires the Jupiter API key")
	}
	rpcURL, err := secret_file.Value(getenv, "TRADINGBOT_SOLANA_RPC_URL")
	if err != nil {
		return err
	}
	chain, err := solana_balance.New(rpcURL, owner, 0)
	if err != nil {
		return errors.New("mainnet Solana RPC is not configured")
	}
	defer chain.CloseIdleConnections()
	client := jupiter.New(apiKey)
	defer client.CloseIdleConnections()
	var market *jupiter.BuildMarket
	if route.Pool == "" && route.Venue == "" {
		market, err = jupiter.NewBuildMarket(client, chain)
	} else {
		market, err = jupiter.NewBuildMarketForRoute(client, chain, mint, route)
	}
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	prepared, err := market.PrepareSwap(ctx, owner, jupiter.SwapRequest{
		Side: side, AssetMint: mint, InAmount: amount, MinOutAmount: "1", SlippageBPS: slippage,
	})
	if err != nil {
		return fmt.Errorf("prepare unsigned direct swap: %w", err)
	}
	draft, err := jupiter_verify.InspectXStockBuildRoute(ctx, chain, prepared, route)
	if err != nil {
		return fmt.Errorf("verify unsigned direct swap against finalized chain state: %w", err)
	}
	profile, err := jupiter_signing.RouteProfileSHA256(draft)
	if err != nil {
		return err
	}
	return json.NewEncoder(output).Encode(struct {
		Status        string                     `json:"status"`
		ProfileSHA256 string                     `json:"profile_sha256"`
		Route         jupiter_verify.RoutePolicy `json:"route"`
		Quote         quoteObservation           `json:"quote"`
	}{"unsigned_draft", profile, draft, quoteObservation{
		Side: prepared.Side, InAmount: prepared.InAmount, OutAmount: prepared.OutAmount,
		MinOutAmount: prepared.MinOutAmount, SlippageBPS: prepared.SlippageBPS, SwapFeeBPS: prepared.SwapFeeBPS,
		SwapFeeMint: prepared.SwapFeeMint, SignatureFeeLamports: prepared.SignatureFeeLamports,
		PriorityFeeLamports: prepared.PriorityFeeLamports, RentFeeLamports: prepared.RentFeeLamports, ObservedAt: prepared.ObservedAt,
	}})
}

type quoteObservation struct {
	Side                 string    `json:"side"`
	InAmount             string    `json:"in_amount"`
	OutAmount            string    `json:"out_amount"`
	MinOutAmount         string    `json:"min_out_amount"`
	SlippageBPS          uint16    `json:"slippage_bps"`
	SwapFeeBPS           *uint16   `json:"swap_fee_bps"`
	SwapFeeMint          *string   `json:"swap_fee_mint"`
	SignatureFeeLamports string    `json:"signature_fee_lamports"`
	PriorityFeeLamports  string    `json:"priority_fee_lamports"`
	RentFeeLamports      string    `json:"rent_fee_lamports"`
	ObservedAt           time.Time `json:"observed_at"`
}
