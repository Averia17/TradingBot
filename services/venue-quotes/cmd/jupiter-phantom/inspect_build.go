package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/jupiter_signing"
	"tradingbot/venue-quotes/internal/jupiter_verify"
	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/solana_balance"
)

func inspectBuildRoute(ctx context.Context, getenv func(string) string, side, amount string, output io.Writer) error {
	if _, ok := quotes.PositiveAmount(amount); !ok || (side != "BUY" && side != "SELL") {
		return errors.New("inspection requires BUY or SELL and a positive raw amount")
	}
	owner := getenv("TRADINGBOT_JUPITER_WALLET")
	if !solana_balance.ValidAddress(owner) || getenv(jupiter_signing.WalletSeedEnv) != "" {
		return errors.New("inspection requires a configured public wallet address")
	}
	apiKey, err := jupiter.ReadAPIKey(getenv)
	if err != nil || apiKey == "" {
		return errors.New("inspection requires the Jupiter API key")
	}
	chain, err := solana_balance.New(getenv("TRADINGBOT_SOLANA_RPC_URL"), owner, 0)
	if err != nil {
		return errors.New("mainnet Solana RPC is not configured")
	}
	defer chain.CloseIdleConnections()
	client := jupiter.New(apiKey)
	defer client.CloseIdleConnections()
	market, err := jupiter.NewBuildMarket(client, chain)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	prepared, err := market.PrepareSwap(ctx, owner, jupiter.SwapRequest{
		Side: side, AssetMint: solana_balance.XStockNVDAMint, InAmount: amount, MinOutAmount: "1", SlippageBPS: jupiter.LiveSlippageLimitBPS,
	})
	if err != nil {
		return err
	}
	draft, err := jupiter_verify.InspectBuildProfile(ctx, chain, prepared)
	if err != nil {
		return err
	}
	profile, err := jupiter_signing.RouteProfileSHA256(draft)
	if err != nil {
		return err
	}
	return json.NewEncoder(output).Encode(struct {
		Status        string                     `json:"status"`
		ProfileSHA256 string                     `json:"profile_sha256"`
		Route         jupiter_verify.RoutePolicy `json:"route"`
	}{"unsigned_draft", profile, draft})
}
