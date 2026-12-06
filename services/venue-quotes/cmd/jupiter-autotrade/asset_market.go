package main

import (
	"errors"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/solana_balance"
)

func (config settings) portfolioMints() []string {
	if config.SchemaVersion == "1" {
		return nil
	}
	mints := make([]string, len(config.Profiles))
	for i, profile := range config.Profiles {
		mints[i] = profile.Research.AssetMint()
	}
	return mints
}

func (config settings) profileForMint(mint string) (assetProfile, error) {
	for _, profile := range config.Profiles {
		if profile.Research.AssetMint() == mint {
			return profile, nil
		}
	}
	return assetProfile{}, errors.New("wallet selected an asset outside the approved settings")
}

func buildForAsset(market *jupiter.Client, chain *solana_balance.Client, profile assetProfile) (jupiter.BuildMarkets, error) {
	if profile.Buy.NVDAxCLMM == nil || profile.Sell.NVDAxCLMM == nil {
		return jupiter.BuildMarkets{}, errors.New("direct CLMM profiles are required for both sides")
	}
	return jupiter.NewBuildMarkets(market, chain, profile.Research.AssetMint(),
		profile.Buy.NVDAxCLMM.Pool, profile.Sell.NVDAxCLMM.Pool, profile.BuyMaxAccounts, profile.SellMaxAccounts)
}
