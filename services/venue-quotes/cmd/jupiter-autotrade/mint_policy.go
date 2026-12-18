package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"tradingbot/venue-quotes/internal/jupiter_signer_runtime"
	"tradingbot/venue-quotes/internal/jupiter_signing"
	"tradingbot/venue-quotes/internal/jupiter_verify"
	"tradingbot/venue-quotes/internal/secret_file"
	"tradingbot/venue-quotes/internal/solana_balance"
)

// writeMintPolicyDraft only reads the authorized settings, policy and finalized
// mint accounts. The output requires an independent owner signature.
func writeMintPolicyDraft(ctx context.Context, getenv func(string) string, output io.Writer) error {
	policy, err := jupiter_signer_runtime.ReadOwnerPolicy(getenv)
	if err != nil {
		return err
	}
	config, err := readConfig(getenv(configEnv), policy.Owner())
	if err != nil {
		return err
	}
	if config.SchemaVersion != "2" {
		return errors.New("mint policy preparation requires multi-asset settings")
	}
	rawPolicy, err := os.Open(getenv(jupiter_signer_runtime.PolicyPathEnv))
	if err != nil {
		return errors.New("owner policy file unavailable")
	}
	defer rawPolicy.Close()
	raw, err := io.ReadAll(io.LimitReader(rawPolicy, (16<<10)+1))
	if err != nil {
		return errors.New("could not read owner policy file")
	}
	hash := sha256.Sum256(jupiter_signing.OwnerPolicyMessage(raw))
	var document jupiter_signing.OwnerPolicyDocument
	if hex.EncodeToString(hash[:]) != policy.SHA256() || json.Unmarshal(raw, &document) != nil ||
		len(document.Routes) != 2*len(config.Assets) {
		return errors.New("owner policy must match all configured routes")
	}
	limits := make(map[string]*jupiter_signing.RouteLimits, len(document.Routes))
	for index := range document.Routes {
		limit := &document.Routes[index]
		limits[limit.ProfileSHA256] = limit
	}
	rpcURL, err := secret_file.Value(getenv, rpcEnv)
	if err != nil {
		return err
	}
	chain, err := solana_balance.New(rpcURL, config.Owner, 0)
	if err != nil {
		return err
	}
	defer chain.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()

	type mintReport struct {
		SecurityID   string `json:"security_id"`
		BuyMismatch  bool   `json:"buy_mismatch"`
		SellMismatch bool   `json:"sell_mismatch"`
	}
	report := make([]mintReport, 0, len(config.Assets))
	for index := range config.Assets {
		asset := &config.Assets[index]
		mint, err := chain.XStockTransferPolicy(ctx, asset.Buy.OutputMint)
		if err != nil {
			return fmt.Errorf("%s finalized mint: %w", asset.Identity.Security, err)
		}
		if mint.TransferConfigHash == "" || mint.Permissions.Paused || mint.Permissions.TransferHookProgram != nil ||
			mint.Permissions.DefaultAccountState != "initialized" {
			return fmt.Errorf("%s: %w", asset.Identity.Security, jupiter_verify.ErrXStockMintStateChanged)
		}
		buyMismatch, err := updateMintRoute(&asset.Buy, policy, limits, mint)
		if err != nil {
			return fmt.Errorf("%s buy: %w", asset.Identity.Security, err)
		}
		sellMismatch, err := updateMintRoute(&asset.Sell, policy, limits, mint)
		if err != nil {
			return fmt.Errorf("%s sell: %w", asset.Identity.Security, err)
		}
		report = append(report, mintReport{asset.Identity.Security, buyMismatch, sellMismatch})
	}

	if err := jupiter_signing.ValidateOwnerPolicyDocument(document, time.Now()); err != nil {
		return err
	}
	settingsBytes, err := json.Marshal(config)
	if err != nil {
		return err
	}
	policyBytes, err := json.Marshal(document)
	if err != nil {
		return err
	}
	return json.NewEncoder(output).Encode(struct {
		Settings []byte       `json:"settings_base64"`
		Policy   []byte       `json:"policy_base64"`
		Mints    []mintReport `json:"mints"`
	}{settingsBytes, policyBytes, report})
}

func updateMintRoute(route *jupiter_verify.RoutePolicy, policy jupiter_signing.OwnerPolicy,
	limits map[string]*jupiter_signing.RouteLimits, mint solana_balance.XStockTransferPolicy,
) (bool, error) {
	oldHash, err := jupiter_signing.RouteProfileSHA256(*route)
	limit := limits[oldHash]
	if err != nil || limit == nil || !policy.AllowsAutomationRoute(*route) {
		return false, errors.New("route is not authorized by the current policy")
	}
	profile := *route.NVDAxCLMM
	if profile.MintDataHashMode != "" &&
		(profile.MintDataHashMode != solana_balance.XStockTransferConfigV1 || profile.MintDataSHA256 != mint.TransferConfigHash) {
		return false, jupiter_verify.ErrXStockMintStateChanged
	}
	mismatch := profile.MintDataHashMode == "" && profile.MintDataSHA256 != mint.MintDataSHA256
	profile.MintDataHashMode, profile.MintDataSHA256 = solana_balance.XStockTransferConfigV1, mint.TransferConfigHash
	route.NVDAxCLMM = &profile
	newHash, err := jupiter_signing.RouteProfileSHA256(*route)
	if err != nil {
		return false, err
	}
	delete(limits, oldHash)
	limit.ProfileSHA256 = newHash
	return mismatch, nil
}
