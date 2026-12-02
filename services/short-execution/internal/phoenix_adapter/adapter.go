// Package phoenix_adapter connects verified Phoenix IOC orders to Solana mainnet.
package phoenix_adapter

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"math/big"
	"net/url"
	"strings"
	"time"

	"github.com/solana-foundation/solana-go/v2"
	loaderv3 "github.com/solana-foundation/solana-go/v2/programs/loader-v3"
	"github.com/solana-foundation/solana-go/v2/rpc"

	"tradingbot/short-execution/internal/execution"
	"tradingbot/short-execution/internal/phoenix"
	"tradingbot/short-execution/internal/phoenix_verify"
)

const mainnetGenesisPrefix = "5eykt4UsFv8P8NJdTREpY1vzqKqZKvdp"

type Market struct {
	Accounts        phoenix_verify.MarketAccounts `json:"accounts"`
	MaxQuantity     string                        `json:"max_quantity"`
	PriceTickUSD    string                        `json:"price_tick_usd"`
	BaseLotDecimals *int                          `json:"base_lot_decimals"`
}

type Config struct {
	Authority             string            `json:"authority"`
	TraderAccount         string            `json:"trader_account"`
	TraderPDAIndex        uint8             `json:"trader_pda_index"`
	SubaccountIndex       uint8             `json:"subaccount_index"`
	MaxCollateralUSDC     string            `json:"max_collateral_usdc"`
	MaxLeverage           int               `json:"max_leverage"`
	MaxNetworkFeeLamports uint64            `json:"max_network_fee_lamports"`
	ProgramDataSHA256     string            `json:"program_data_sha256"`
	Markets               map[string]Market `json:"markets"`
}

type Adapter struct {
	client      *phoenix.Client
	chain       *rpc.Client
	owner       solana.PublicKey
	config      Config
	collateral  *big.Rat
	programData solana.PublicKey
}

func New(ctx context.Context, config Config, rpcURL string) (*Adapter, error) {
	endpoint, err := url.Parse(rpcURL)
	if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" ||
		endpoint.User != nil || endpoint.Fragment != "" {
		return nil, errors.New("Phoenix execution requires an HTTPS mainnet RPC endpoint")
	}
	owner, err := solana.PublicKeyFromBase58(config.Authority)
	collateral := execution.Amount(config.MaxCollateralUSDC)
	programDigest, digestErr := hex.DecodeString(config.ProgramDataSHA256)
	if err != nil || owner.IsZero() || config.SubaccountIndex == 0 || collateral == nil ||
		collateral.Sign() <= 0 || config.MaxLeverage < 1 || config.MaxLeverage > 100 ||
		config.MaxNetworkFeeLamports == 0 || digestErr != nil || len(programDigest) != 32 ||
		strings.ToLower(config.ProgramDataSHA256) != config.ProgramDataSHA256 ||
		len(config.Markets) < 1 || len(config.Markets) > 16 {
		return nil, errors.New("invalid Phoenix isolated execution policy")
	}
	for _, market := range config.Markets {
		a := market.Accounts
		limit := execution.Amount(market.MaxQuantity)
		tick := execution.Amount(market.PriceTickUSD)
		if limit == nil || limit.Sign() <= 0 || tick == nil || tick.Sign() <= 0 ||
			market.BaseLotDecimals == nil || *market.BaseLotDecimals < 0 || *market.BaseLotDecimals > 8 ||
			a.Authority != config.Authority ||
			a.TraderAccount != config.TraderAccount || a.TraderPDAIndex != config.TraderPDAIndex ||
			a.SubaccountIndex != config.SubaccountIndex {
			return nil, errors.New("Phoenix market is outside the configured trader policy")
		}
	}
	venue, err := phoenix.New(config.Authority, config.TraderPDAIndex, config.SubaccountIndex, config.TraderAccount)
	if err != nil {
		return nil, err
	}
	chain := rpc.New(rpcURL)
	genesis, err := chain.GetGenesisHash(ctx)
	if err != nil || !strings.HasPrefix(genesis.String(), mainnetGenesisPrefix) {
		return nil, errors.New("Solana mainnet could not be verified")
	}
	programData, _, err := loaderv3.GetProgramDataAddress(solana.MustPublicKeyFromBase58(phoenix_verify.MainnetProgramID))
	if err != nil {
		return nil, errors.New("cannot derive Phoenix program data account")
	}
	adapter := &Adapter{client: venue, chain: chain, config: config, owner: owner, collateral: collateral, programData: programData}
	if err := adapter.verifyProgram(ctx); err != nil {
		return nil, err
	}
	return adapter, nil
}

func (a *Adapter) Venue() string { return "phoenix" }
func (a *Adapter) Scope() string { return "phoenix-" + a.config.Authority }

func (a *Adapter) verifyProgram(ctx context.Context) error {
	out, err := a.chain.GetAccountInfoWithOpts(ctx, a.programData, &rpc.GetAccountInfoOpts{
		Encoding: solana.EncodingBase64, Commitment: rpc.CommitmentFinalized,
	})
	if err != nil || out == nil || out.Value == nil || out.Value.Owner != solana.BPFLoaderUpgradeableProgramID ||
		execution.Digest(out.GetBinary()) != a.config.ProgramDataSHA256 {
		return errors.New("deployed Phoenix program data differs from the owner pin")
	}
	return nil
}

func (a *Adapter) expectedOrder(intent execution.Intent) (Market, phoenix_verify.Order, error) {
	market, ok := a.config.Markets[intent.Symbol]
	quantity, price, collateral := execution.Amount(intent.Quantity), execution.Amount(intent.LimitPriceUSD),
		execution.Amount(intent.CollateralUSDC)
	if !ok || quantity == nil || price == nil || collateral == nil ||
		intent.MarketID != "phoenix-"+market.Accounts.Orderbook ||
		quantity.Cmp(execution.Amount(market.MaxQuantity)) > 0 ||
		intent.Leverage > a.config.MaxLeverage || collateral.Cmp(a.collateral) > 0 {
		return Market{}, phoenix_verify.Order{}, errors.New("Phoenix intent is outside the owner policy")
	}
	if intent.Action == execution.OpenShort &&
		new(big.Rat).Mul(quantity, price).Cmp(new(big.Rat).Mul(collateral, big.NewRat(int64(intent.Leverage), 1))) > 0 {
		return Market{}, phoenix_verify.Order{}, errors.New("Phoenix intent exceeds approved leverage")
	}
	scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(*market.BaseLotDecimals)), nil)
	lots := new(big.Rat).Mul(quantity, new(big.Rat).SetInt(scale))
	ticks := new(big.Rat).Quo(price, execution.Amount(market.PriceTickUSD))
	if !lots.IsInt() || !lots.Num().IsUint64() || !ticks.IsInt() || !ticks.Num().IsUint64() {
		return Market{}, phoenix_verify.Order{}, errors.New("Phoenix intent is outside the pinned price and size units")
	}
	return market, phoenix_verify.Order{Action: intent.Action, BaseLots: lots.Num().Uint64(), PriceTicks: ticks.Num().Uint64()}, nil
}

func (a *Adapter) Prepare(ctx context.Context, intent execution.Intent) (execution.Prepared, error) {
	market, expected, err := a.expectedOrder(intent)
	if err != nil {
		return execution.Prepared{}, err
	}
	if err := a.verifyProgram(ctx); err != nil {
		return execution.Prepared{}, err
	}
	built, err := a.client.Build(ctx, intent)
	if err != nil {
		return execution.Prepared{}, err
	}
	if built.Order != expected {
		return execution.Prepared{}, errors.New("Phoenix market units differ from the owner policy")
	}
	instruction, err := phoenix_verify.Verify(built.Instructions, market.Accounts, expected)
	if err != nil {
		return execution.Prepared{}, err
	}
	latest, err := a.chain.GetLatestBlockhash(ctx, rpc.CommitmentFinalized)
	if err != nil || latest == nil || latest.Value == nil ||
		latest.Context.Slot == 0 || latest.Value.LastValidBlockHeight == 0 {
		return execution.Prepared{}, errors.New("Solana blockhash is unavailable")
	}
	tx, err := solana.NewTransaction([]solana.Instruction{instruction}, latest.Value.Blockhash,
		solana.TransactionPayer(a.owner))
	if err != nil || tx.Message.Header.NumRequiredSignatures != 1 {
		return execution.Prepared{}, errors.New("Phoenix transaction signer set is invalid")
	}
	message, err := tx.Message.MarshalBinary()
	if err != nil || len(message) > 1167 {
		return execution.Prepared{}, errors.New("Phoenix transaction exceeds Solana's wire limit")
	}
	encoded := base64.StdEncoding.EncodeToString(message)
	fee, err := a.chain.GetFeeForMessage(ctx, encoded, rpc.CommitmentFinalized)
	if err != nil || fee == nil || fee.Value == nil || *fee.Value > a.config.MaxNetworkFeeLamports {
		return execution.Prepared{}, errors.New("Solana network fee is unavailable or above the owner limit")
	}
	return execution.Prepared{
		Intent: intent, MessageBase64: encoded,
		MessageSHA256: execution.Digest(message), ExpiresAt: minDeadline(intent.ExpiresAt, time.Now().UTC().Add(35*time.Second)),
		LiquidationPriceUSD: built.LiquidationPriceUSD, NetworkFeeLamports: *fee.Value,
		BlockhashSlot: latest.Context.Slot, LastValidBlockHeight: latest.Value.LastValidBlockHeight,
	}, nil
}

func (a *Adapter) Recheck(ctx context.Context, prepared execution.Prepared) error {
	_, expected, err := a.expectedOrder(prepared.Intent)
	if err != nil {
		return err
	}
	current, err := a.client.Preflight(ctx, prepared.Intent)
	if err != nil || current != expected {
		return errors.New("Phoenix no longer admits the verified order")
	}
	return a.verifyProgram(ctx)
}

func (a *Adapter) VerifySigned(prepared execution.Prepared, encoded string) (execution.Signed, error) {
	raw, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil || len(raw) == 0 || len(raw) > 1232 {
		return execution.Signed{}, errors.New("invalid signed Phoenix transaction")
	}
	tx, err := solana.TransactionFromBytes(raw)
	if err != nil || len(tx.Signatures) != 1 || len(tx.Message.AccountKeys) == 0 ||
		tx.Message.AccountKeys[0] != a.owner || tx.UsesDurableNonce() || tx.VerifySignatures() != nil {
		return execution.Signed{}, errors.New("invalid Phoenix trading signature")
	}
	expected, err := base64.StdEncoding.Strict().DecodeString(prepared.MessageBase64)
	if err != nil || execution.Digest(expected) != prepared.MessageSHA256 {
		return execution.Signed{}, errors.New("corrupt prepared Phoenix message")
	}
	actual, err := tx.Message.MarshalBinary()
	canonical, canonicalErr := tx.MarshalBinary()
	if err != nil || canonicalErr != nil || !bytes.Equal(expected, actual) || !bytes.Equal(canonical, raw) {
		return execution.Signed{}, errors.New("signed Phoenix message differs from the verified order")
	}
	return execution.Signed{Signature: tx.Signatures[0].String(), SHA256: execution.Digest(raw), Payload: raw}, nil
}

func (a *Adapter) Broadcast(ctx context.Context, signed execution.Signed) error {
	retries := uint(0)
	signature, err := a.chain.SendRawTransactionWithOpts(ctx, signed.Payload, rpc.TransactionOpts{
		PreflightCommitment: rpc.CommitmentConfirmed,
		MaxRetries:          &retries,
	})
	if err != nil || signature.String() != signed.Signature {
		return errors.New("Solana submission outcome is unknown")
	}
	return nil
}

func (a *Adapter) Reconcile(ctx context.Context, prepared execution.Prepared, signature string) (execution.Reconciliation, error) {
	out := execution.Reconciliation{Signature: signature}
	sig, err := solana.SignatureFromBase58(signature)
	if err != nil {
		return out, err
	}
	status, err := a.chain.GetSignatureStatuses(ctx, true, sig)
	if errors.Is(err, rpc.ErrNotFound) {
		return a.reconcileExpired(ctx, prepared, sig, out)
	}
	if err != nil {
		return out, err
	}
	if len(status.Value) != 1 {
		return out, errors.New("invalid Solana signature response")
	}
	if status.Value[0] == nil {
		return a.reconcileExpired(ctx, prepared, sig, out)
	}
	if status.Value[0].ConfirmationStatus != rpc.ConfirmationStatusFinalized {
		return out, nil
	}
	out.Finalized = true
	out.Failed = status.Value[0].Err != nil
	if out.Failed {
		return out, nil
	}
	fills, err := a.client.Fills(ctx, prepared.Intent, signature)
	if err != nil {
		return out, err
	}
	total := new(big.Rat)
	limit := execution.Amount(prepared.Intent.LimitPriceUSD)
	for _, fill := range fills {
		quantity, price, fee := execution.Amount(fill.Quantity), execution.Amount(fill.PriceUSD), execution.Amount(fill.FeeUSDC)
		if quantity == nil || quantity.Sign() <= 0 || price == nil || price.Sign() <= 0 || fee == nil {
			return out, errors.New("invalid Phoenix execution amounts")
		}
		if (prepared.Intent.Action == execution.OpenShort && price.Cmp(limit) < 0) ||
			(prepared.Intent.Action == execution.CloseShort && price.Cmp(limit) > 0) {
			return out, errors.New("Phoenix fill is outside the verified price limit")
		}
		total.Add(total, quantity)
	}
	if comparison := total.Cmp(execution.Amount(prepared.Intent.Quantity)); comparison > 0 {
		return out, errors.New("Phoenix fills exceed the verified IOC order size")
	} else if comparison == 0 {
		out.Fills = fills
	}
	return out, nil
}

func (a *Adapter) reconcileExpired(ctx context.Context, plan execution.Prepared, sig solana.Signature,
	out execution.Reconciliation,
) (execution.Reconciliation, error) {
	if plan.BlockhashSlot == 0 || plan.LastValidBlockHeight == 0 {
		return out, nil
	}
	height, err := a.chain.GetBlockHeight(ctx, rpc.CommitmentFinalized)
	if err != nil || height <= plan.LastValidBlockHeight {
		return out, err
	}
	firstSlot, err := a.chain.GetFirstAvailableBlock(ctx)
	if err != nil || firstSlot > plan.BlockhashSlot {
		return out, err
	}
	// Query the complete history after observing finalized expiry.
	result, err := a.chain.GetSignatureStatuses(ctx, true, sig)
	if err != nil {
		return out, err
	}
	if len(result.Value) != 1 || result.Value[0] != nil || result.Context.Slot < plan.BlockhashSlot {
		return out, nil
	}
	out.Finalized, out.Expired, out.ObservedBlockHeight = true, true, height
	return out, nil
}

func minDeadline(left, right time.Time) time.Time {
	if left.Before(right) {
		return left
	}
	return right
}
