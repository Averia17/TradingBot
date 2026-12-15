package main

import (
	"errors"
	"strings"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/jupiter_autotrade"
	"tradingbot/venue-quotes/internal/solana_balance"
)

func portfolioResearchConfig(config settings, wallet jupiter_autotrade.Wallet) (jupiter_autotrade.ResearchConfig, error) {
	profile, err := config.profileForMint(wallet.AssetMint)
	if err != nil {
		return jupiter_autotrade.ResearchConfig{}, err
	}
	research := profile.Research
	if err := readMarketReference(research.ArchiveRoot, config.MarketInputRef, &research); err != nil {
		return jupiter_autotrade.ResearchConfig{}, err
	}
	return bindPortfolioScope(research, config.Profiles, wallet.NVDAx != 0)
}

func bindPortfolioScope(research jupiter_autotrade.ResearchConfig, profiles []assetProfile, held bool) (jupiter_autotrade.ResearchConfig, error) {
	mints := make([]string, len(research.Scope.Securities))
	var first jupiter_autotrade.ResearchConfig
	anchor := false
	for i, binding := range research.Scope.Securities {
		for _, profile := range profiles {
			mint := profile.Research.AssetMint()
			symbol := strings.TrimSuffix(solana_balance.XStockSymbol(mint), "x")
			if symbol != binding.Symbol && profile.Research.SecurityID != binding.SecurityID {
				continue
			}
			if symbol != binding.Symbol || profile.Research.SecurityID != binding.SecurityID {
				return research, errors.New("signed asset does not match the published watchlist identity")
			}
			if first.InstrumentID == "" {
				first = profile.Research
			}
			mints[i] = mint
			anchor = anchor || mint == research.AssetMint()
			break
		}
	}
	if first.InstrumentID == "" || (held && !anchor) {
		return research, errors.New("the portfolio lacks an eligible watchlist or the held asset is missing")
	}
	if !anchor {
		research.InstrumentID = first.InstrumentID
		research.SecurityID = first.SecurityID
		research.IdentityRegistry = first.IdentityRegistry
	}
	research.TradableMints = mints
	return research, nil
}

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
		jupiter.BuildRoute{Pool: profile.Buy.NVDAxCLMM.Pool, Venue: profile.Buy.NVDAxCLMM.Venue, MaxAccounts: profile.BuyMaxAccounts},
		jupiter.BuildRoute{Pool: profile.Sell.NVDAxCLMM.Pool, Venue: profile.Sell.NVDAxCLMM.Venue, MaxAccounts: profile.SellMaxAccounts})
}
