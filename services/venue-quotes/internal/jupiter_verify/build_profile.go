package jupiter_verify

import (
	"context"
	"errors"
	"math"
	"slices"
	"strconv"
	"time"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/quotes"
)

// InspectBuildProfile verifies a current unsigned Build observation and returns
// a draft route with an unset expiration. Approval is separate and the draft
// cannot be used as a live route as returned.
func InspectBuildProfile(ctx context.Context, chain xStockSigningChain, prepared jupiter.PreparedSwap) (RoutePolicy, error) {
	return InspectXStockBuildProfile(ctx, chain, prepared, "")
}

// InspectXStockBuildProfile binds the draft to the explicitly selected CLMM
// pool, which must match the finalized Raydium accounts and transaction.
func InspectXStockBuildProfile(ctx context.Context, chain xStockSigningChain, prepared jupiter.PreparedSwap, pool string) (RoutePolicy, error) {
	return InspectXStockBuildRoute(ctx, chain, prepared, jupiter.BuildRoute{Pool: pool})
}

func InspectXStockBuildRoute(ctx context.Context, chain xStockSigningChain, prepared jupiter.PreparedSwap, route jupiter.BuildRoute) (RoutePolicy, error) {
	tx, _, err := decodeUnsignedV0(prepared.TransactionBase64, true)
	if err != nil {
		return RoutePolicy{}, err
	}
	message := tx.Message
	if chain == nil || prepared.ExecutionTransport != jupiter.SolanaRPCTransport ||
		len(message.Instructions) != 3 || len(message.AddressTableLookups) != 1 {
		return RoutePolicy{}, errors.New("expected an unsigned direct xStock Build")
	}
	layout, err := NVDAxMessageLayoutSHA256(message)
	if err != nil {
		return RoutePolicy{}, err
	}
	budget, err := EvaluateComputeBudget(message, ComputeBudgetCaps{
		MaximumUnits: 1_400_000, MaximumMicroLamportsPerUnit: math.MaxUint64, MaximumPriorityFeeLamports: math.MaxUint64,
	})
	baseFee, feeOK := quotes.PositiveAmount(prepared.SignatureFeeLamports)
	if err != nil || !feeOK || math.MaxUint64-baseFee < budget.PriorityFeeLamports {
		return RoutePolicy{}, errors.New("cannot establish the Build fee")
	}
	lookup, err := chain.ResolveLookupTables(ctx, message)
	if err != nil {
		return RoutePolicy{}, err
	}
	mint, err := chain.XStockTransferPolicy(ctx, prepared.AssetMint)
	if err != nil {
		return RoutePolicy{}, err
	}
	policy := RoutePolicy{
		Owner: prepared.Owner, InputMint: prepared.InputMint, OutputMint: prepared.OutputMint,
		InputDecimals: 6, OutputDecimals: 8, InputAmount: prepared.InAmount,
		MinimumOutputAmount: prepared.MinOutAmount, MaximumSlippageBPS: prepared.SlippageBPS,
		MaximumFeeLamports:       strconv.FormatUint(baseFee+budget.PriorityFeeLamports, 10),
		ReadonlyUnsignedAccounts: message.Header.NumReadonlyUnsignedAccounts,
		InstructionAccounts:      slices.Clone(message.Instructions[2].Accounts), ExecutionTransport: jupiter.SolanaRPCTransport,
		ExpiresAt: time.Now().UTC().Add(time.Minute),
		NVDAxCLMM: &NVDAxCLMMProfile{
			RouteInstructionFormat: NVDAxRouteV2Format, MessageLayoutSHA256: layout, MintDataSHA256: mint.MintDataSHA256,
			Pool: route.Pool, Venue: route.Venue,
			ComputeBudgetCaps: ComputeBudgetCaps{
				MaximumUnits: budget.Units, MaximumMicroLamportsPerUnit: budget.MicroLamportsPerUnit,
				MaximumPriorityFeeLamports: budget.PriorityFeeLamports,
			},
		},
	}
	if prepared.Side == "SELL" {
		policy.InputDecimals, policy.OutputDecimals = 8, 6
	}
	for _, key := range message.AccountKeys {
		policy.AccountKeys = append(policy.AccountKeys, key.String())
	}
	for _, key := range lookup.Writable {
		policy.NVDAxCLMM.LoadedAddresses.Writable = append(policy.NVDAxCLMM.LoadedAddresses.Writable, key.String())
	}
	for _, key := range lookup.Readonly {
		policy.NVDAxCLMM.LoadedAddresses.Readonly = append(policy.NVDAxCLMM.LoadedAddresses.Readonly, key.String())
	}
	if _, err := VerifyForSigning(ctx, chain, prepared, policy); err != nil {
		return RoutePolicy{}, err
	}
	policy.ExpiresAt = time.Time{}
	return policy, nil
}
