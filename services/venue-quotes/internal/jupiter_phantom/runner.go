package jupiter_phantom

import (
	"context"
	"errors"
	"math"
	"reflect"
	"strconv"
	"sync"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/jupiter_signing"
	"tradingbot/venue-quotes/internal/jupiter_verify"
	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/solana_balance"
)

const usdcMint = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"
const nvdaxMint = solana_balance.XStockNVDAMint

var ErrStage = errors.New("manual swap action is not available in this stage")
var ErrWallet = errors.New("connected wallet differs from the signed policy")
var ErrWalletAccounts = errors.New("wallet lacks initialized swap accounts or funds")

type Market interface {
	PrepareSwap(context.Context, string, jupiter.SwapRequest) (jupiter.PreparedSwap, error)
}

type Executor interface {
	Submit(context.Context, jupiter_execution.Request) (jupiter_execution.Receipt, error)
	Settlement(context.Context, string) (solana_balance.Settlement, error)
	FailedSettlement(context.Context, string) (solana_balance.FailedSettlement, error)
}

type BalanceReader interface {
	jupiter_verify.SigningPreflight
	Balances(context.Context, bool) (solana_balance.Snapshot, error)
}

// Runner drives one owner-controlled round trip. The SQL stage is authoritative
// across processes and restarts, while the lock avoids concurrent local actions.
type Runner struct {
	mu       sync.Mutex
	runs     *Postgres
	accounts *jupiter_signing.PostgresReservations
	market   Market
	chain    BalanceReader
	executor Executor
	signer   *jupiter_signing.Signer
	config   Config
	policy   jupiter_signing.OwnerPolicy
}

type Config struct {
	ID              RunIDs                     `json:"ids"`
	BuyAmount       string                     `json:"buy_amount"`
	Buy             jupiter_verify.RoutePolicy `json:"buy_route"`
	Sell            jupiter_verify.RoutePolicy `json:"sell_route"`
	BuyMaxAccounts  uint8                      `json:"buy_max_accounts,omitempty"`
	SellMaxAccounts uint8                      `json:"sell_max_accounts,omitempty"`
}

type State struct {
	Owner string                     `json:"owner"`
	Phase string                     `json:"phase"`
	Asset string                     `json:"asset,omitempty"`
	Buy   *solana_balance.Settlement `json:"buy,omitempty"`
	Sell  *solana_balance.Settlement `json:"sell,omitempty"`
}

type WalletRequest struct {
	Side              string `json:"side"`
	TransactionBase64 string `json:"transaction_base64"`
	InAmount          string `json:"in_amount"`
	MinOutAmount      string `json:"min_out_amount"`
	FeeLamports       string `json:"fee_lamports"`
}

func NewRunner(ctx context.Context, runs *Postgres, accounts *jupiter_signing.PostgresReservations,
	market Market, chain BalanceReader, executor Executor, signer *jupiter_signing.Signer,
	config Config, policy jupiter_signing.OwnerPolicy,
) (*Runner, error) {
	if runs == nil || accounts == nil || market == nil || chain == nil || executor == nil || signer == nil ||
		!validConfig(config, policy) {
		return nil, errors.New("invalid xStock round trip configuration")
	}
	run, err := runs.Start(ctx, config.ID)
	if err != nil {
		return nil, err
	}
	if run.Prepared != nil && (run.Prepared.ExecutionTransport != config.Buy.ExecutionTransport ||
		run.Prepared.AssetMint != config.Buy.OutputMint) {
		return nil, errors.New("saved Phantom run uses another asset or execution transport")
	}
	return &Runner{runs: runs, accounts: accounts, market: market, chain: chain,
		executor: executor, signer: signer, config: config, policy: policy}, nil
}

func validConfig(config Config, policy jupiter_signing.OwnerPolicy) bool {
	_, amountOK := quotes.PositiveAmount(config.BuyAmount)
	mint := config.Buy.OutputMint
	if !solana_balance.IsXStockMint(mint) || config.BuyMaxAccounts > 64 || config.SellMaxAccounts > 64 {
		return false
	}
	if mint != nvdaxMint && (config.Buy.ExecutionTransport != jupiter.SolanaRPCTransport ||
		config.Buy.NVDAxCLMM == nil || !solana_balance.ValidAddress(config.Buy.NVDAxCLMM.Pool) ||
		config.Sell.NVDAxCLMM == nil || !solana_balance.ValidAddress(config.Sell.NVDAxCLMM.Pool)) {
		return false
	}
	return amountOK && policy.SHA256() != "" && config.ID.Owner == policy.Owner() &&
		validRoute(config.Buy, policy.Owner(), usdcMint, mint, 6, 8) &&
		validRoute(config.Sell, policy.Owner(), mint, usdcMint, 8, 6) &&
		config.Buy.ExecutionTransport == config.Sell.ExecutionTransport
}

func validRoute(policy jupiter_verify.RoutePolicy, owner, input, output string, inDecimals, outDecimals uint8) bool {
	return policy.Owner == owner && policy.NVDAxCLMM != nil && policy.InputMint == input && policy.OutputMint == output &&
		policy.InputDecimals == inDecimals && policy.OutputDecimals == outDecimals && !policy.ExpiresAt.IsZero() &&
		(policy.ExecutionTransport == "" || (policy.ExecutionTransport == jupiter.SolanaRPCTransport &&
			policy.NVDAxCLMM.RouteInstructionFormat == jupiter_verify.NVDAxRouteV2Format))
}

func (runner *Runner) State(ctx context.Context) (State, error) {
	run, err := runner.runs.Get(ctx, runner.config.ID.RunID)
	return runner.state(run), err
}

func (runner *Runner) state(run Run) State {
	result := State{Owner: run.IDs.Owner, Asset: solana_balance.XStockSymbol(runner.config.Buy.OutputMint),
		Buy: run.Buy, Sell: run.Sell, Phase: "blocked"}
	switch run.Stage {
	case StageStarted:
		result.Phase = "buy_ready"
	case StageBuyPrepared:
		result.Phase = "buy_wallet"
	case StageBuySigned, StageBuySubmitting:
		result.Phase = "buy_pending"
	case StageBuySettled:
		result.Phase = "sell_ready"
	case StageSellPrepared:
		result.Phase = "sell_wallet"
	case StageSellSigned, StageSellSubmitting:
		result.Phase = "sell_pending"
	case StageComplete:
		result.Phase = "complete"
	}
	return result
}

func (runner *Runner) Prepare(ctx context.Context, owner string) (WalletRequest, error) {
	runner.mu.Lock()
	defer runner.mu.Unlock()
	if owner != runner.config.ID.Owner {
		return WalletRequest{}, ErrWallet
	}
	run, err := runner.runs.Get(ctx, runner.config.ID.RunID)
	if err != nil {
		return WalletRequest{}, err
	}
	side, amount, route := "BUY", runner.config.BuyAmount, runner.config.Buy
	switch run.Stage {
	case StageStarted, StageBuyPrepared:
	case StageBuySettled, StageSellPrepared:
		if run.Buy == nil {
			return WalletRequest{}, ErrStage
		}
		side, amount, route = "SELL", run.Buy.OutputAmount, runner.config.Sell
	default:
		return WalletRequest{}, ErrStage
	}
	if run.Prepared == nil {
		prepared, err := prepareCandidate(ctx, runner.market, runner.chain, runner.policy, route, side, amount, true)
		if err != nil {
			return WalletRequest{}, err
		}
		run, err = runner.runs.RecordPrepared(ctx, run.IDs.RunID, run.Stage, prepared)
		if err != nil {
			return WalletRequest{}, err
		}
	}
	request, err := runner.reserve(ctx, run, route)
	if err != nil {
		return WalletRequest{}, err
	}
	wire, err := runner.signer.WalletTransaction(ctx, request)
	if err != nil {
		return WalletRequest{}, err
	}
	baseFee, valid := quotes.PositiveAmount(request.Prepared.SignatureFeeLamports)
	priorityFee, err := strconv.ParseUint(request.Prepared.PriorityFeeLamports, 10, 64)
	if !valid || err != nil || math.MaxUint64-baseFee < priorityFee {
		return WalletRequest{}, ErrStage
	}
	return WalletRequest{Side: side, TransactionBase64: wire, InAmount: request.Prepared.InAmount,
		MinOutAmount: request.Prepared.MinOutAmount, FeeLamports: strconv.FormatUint(baseFee+priorityFee, 10)}, nil
}

func prepareCandidate(ctx context.Context, market Market, chain BalanceReader, policy jupiter_signing.OwnerPolicy,
	route jupiter_verify.RoutePolicy, side, amount string, checkFunds bool,
) (jupiter.PreparedSwap, error) {
	floor, err := policy.MinimumOutputFor(route, amount, time.Now().UTC())
	if err != nil {
		return jupiter.PreparedSwap{}, err
	}
	route.MaximumSlippageBPS = min(route.MaximumSlippageBPS, jupiter.LiveSlippageLimitBPS)
	if checkFunds {
		snapshot, err := chain.Balances(ctx, true)
		if err != nil {
			return jupiter.PreparedSwap{}, err
		}
		if !walletCoversSwap(snapshot, route, amount) {
			return jupiter.PreparedSwap{}, ErrWalletAccounts
		}
	}
	prepared, err := market.PrepareSwap(ctx, route.Owner, jupiter.SwapRequest{
		Side: side, AssetMint: assetMint(route), InAmount: amount, MinOutAmount: floor, SlippageBPS: route.MaximumSlippageBPS,
	})
	if err != nil {
		return jupiter.PreparedSwap{}, err
	}
	if prepared.Owner != route.Owner || prepared.Side != side || prepared.InAmount != amount ||
		prepared.InputMint != route.InputMint || prepared.OutputMint != route.OutputMint {
		return jupiter.PreparedSwap{}, ErrStage
	}
	route.InputAmount, route.MinimumOutputAmount = amount, floor
	if _, err := jupiter_verify.VerifyForSigning(ctx, chain, prepared, route); err != nil {
		return jupiter.PreparedSwap{}, err
	}
	return prepared, nil
}

func assetMint(route jupiter_verify.RoutePolicy) string {
	if route.InputMint == usdcMint {
		return route.OutputMint
	}
	return route.InputMint
}

// CheckManualBuild verifies the configured buy and indicative sell without
// creating a run, reserving funds, soliciting a signature or submitting.
func CheckManualBuild(ctx context.Context, market Market, chain BalanceReader, policy jupiter_signing.OwnerPolicy, config Config) error {
	if !validConfig(config, policy) || config.Buy.ExecutionTransport != jupiter.SolanaRPCTransport {
		return errors.New("invalid direct RPC round trip configuration")
	}
	buy, err := prepareCandidate(ctx, market, chain, policy, config.Buy, "BUY", config.BuyAmount, true)
	if err != nil {
		return err
	}
	// The production SELL uses the finalized output of BUY. This check uses
	// the authorized minimum only to verify both signed routes are usable.
	_, err = prepareCandidate(ctx, market, chain, policy, config.Sell, "SELL", buy.MinOutAmount, false)
	return err
}

func walletCoversSwap(snapshot solana_balance.Snapshot, route jupiter_verify.RoutePolicy, amount string) bool {
	native, _ := strconv.ParseUint(snapshot.Native.AmountLamports, 10, 64)
	maxFee, validFee := quotes.PositiveAmount(route.MaximumFeeLamports)
	inputAmount, validAmount := quotes.PositiveAmount(amount)
	owner, err := solana.PublicKeyFromBase58(route.Owner)
	if !validFee || !validAmount || native < maxFee || err != nil || snapshot.Owner != route.Owner {
		return false
	}
	for _, token := range []struct {
		mint    string
		program solana.PublicKey
	}{{usdcMint, solana.TokenProgramID}, {assetMint(route), solana.Token2022ProgramID}} {
		mint, _ := solana.PublicKeyFromBase58(token.mint)
		address, _, err := solana.FindAssociatedTokenAddressWithProgram(owner, mint, token.program)
		if err != nil {
			return false
		}
		found := false
		for _, group := range snapshot.TokenPrograms {
			if group.ProgramID != token.program.String() {
				continue
			}
			for _, account := range group.Accounts {
				balance, err := strconv.ParseUint(account.AmountRaw, 10, 64)
				if err == nil && account.Address == address.String() && account.Mint == token.mint && account.State == "initialized" &&
					(token.mint != route.InputMint || balance >= inputAmount) {
					found = true
				}
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func (runner *Runner) reserve(ctx context.Context, run Run, route jupiter_verify.RoutePolicy) (jupiter_signing.Request, error) {
	if run.Prepared == nil || run.Prepared.ExecutionTransport != route.ExecutionTransport ||
		run.Prepared.SlippageBPS > jupiter.LiveSlippageLimitBPS {
		return jupiter_signing.Request{}, ErrStage
	}
	request := signingRequest(run)
	route.InputAmount = request.Prepared.InAmount
	route.MinimumOutputAmount = request.Prepared.RequestedMinOutAmount
	digest, err := jupiter_signing.PreparedSHA256(request.Prepared)
	if err != nil {
		return jupiter_signing.Request{}, err
	}
	reservation := jupiter_signing.Reservation{
		IntentID: request.IntentID, ReservationID: request.ReservationID, Route: route,
		PolicySHA256: runner.policy.SHA256(), CandidateSHA256: digest,
	}
	slot, err := runner.importSnapshot(ctx)
	if err != nil {
		return jupiter_signing.Request{}, err
	}
	active, err := runner.accounts.ActiveSwap(ctx, request.IntentID, request.ReservationID)
	switch {
	case err == nil:
		reservation.Route.ExpiresAt = reservation.Route.ExpiresAt.UTC()
		if !reflect.DeepEqual(active, reservation) {
			return jupiter_signing.Request{}, jupiter_signing.ErrReservationConflict
		}
	case errors.Is(err, jupiter_signing.ErrReservation):
		if err := runner.accounts.ReserveSwap(ctx, reservation, slot); err != nil {
			return jupiter_signing.Request{}, err
		}
	default:
		return jupiter_signing.Request{}, err
	}
	return request, nil
}

func signingRequest(run Run) jupiter_signing.Request {
	request := jupiter_signing.Request{IntentID: run.IDs.BuyIntentID, ReservationID: run.IDs.BuyReservationID, Prepared: *run.Prepared}
	if run.Prepared.Side == "SELL" {
		request.IntentID, request.ReservationID = run.IDs.SellIntentID, run.IDs.SellReservationID
	}
	return request
}

func (runner *Runner) importSnapshot(ctx context.Context) (uint64, error) {
	snapshot, err := runner.chain.Balances(ctx, true)
	if err != nil {
		return 0, err
	}
	if err := runner.accounts.ImportWalletSnapshot(ctx, snapshot); err != nil {
		return 0, err
	}
	slot := snapshot.Native.Slot
	for _, program := range snapshot.TokenPrograms {
		slot = min(slot, program.Slot)
	}
	return slot, nil
}

func (runner *Runner) Complete(ctx context.Context, signedTransaction string) (State, error) {
	runner.mu.Lock()
	defer runner.mu.Unlock()
	run, err := runner.runs.Get(ctx, runner.config.ID.RunID)
	if err != nil {
		return State{}, err
	}
	if run.Prepared == nil || run.Prepared.ExecutionTransport != runner.config.Buy.ExecutionTransport ||
		(run.Stage != StageBuyPrepared && run.Stage != StageSellPrepared) {
		return State{}, ErrStage
	}
	if _, err := runner.importSnapshot(ctx); err != nil {
		return State{}, err
	}
	signed, err := runner.signer.ApproveWalletTransaction(ctx, signingRequest(run), signedTransaction)
	if err != nil {
		return State{}, err
	}
	run, err = runner.runs.RecordSigned(ctx, run.IDs.RunID, run.Stage, signed)
	if err != nil {
		return State{}, err
	}
	return runner.submit(ctx, run)
}

func (runner *Runner) submit(ctx context.Context, run Run) (State, error) {
	if run.Signed == nil || run.Prepared == nil || run.Prepared.ExecutionTransport != runner.config.Buy.ExecutionTransport {
		return State{}, ErrStage
	}
	claimed, err := runner.runs.ClaimSubmission(ctx, run.IDs.RunID, run.Stage)
	if err != nil {
		return State{}, err
	}
	if _, err := runner.executor.Submit(ctx, *run.Signed); err != nil {
		return runner.state(claimed), err
	}
	return runner.state(claimed), nil
}

func (runner *Runner) Reconcile(ctx context.Context) (State, error) {
	runner.mu.Lock()
	defer runner.mu.Unlock()
	run, err := runner.runs.Get(ctx, runner.config.ID.RunID)
	if err != nil {
		return State{}, err
	}
	// If approval was stored before a crash, the durable claim decides the
	// sole sender. Once claimed, even an unknown HTTP result never resubmits.
	if run.Stage == StageBuySigned || run.Stage == StageSellSigned {
		return runner.submit(ctx, run)
	}
	if run.Prepared == nil || (run.Stage != StageBuySubmitting && run.Stage != StageSellSubmitting) {
		return runner.state(run), nil
	}
	if run.Prepared.ExecutionTransport != runner.config.Buy.ExecutionTransport {
		return runner.state(run), ErrStage
	}
	request := signingRequest(run)
	proof, err := runner.executor.Settlement(ctx, request.IntentID)
	if errors.Is(err, solana_balance.ErrSettlementPending) {
		return runner.state(run), nil
	}
	if errors.Is(err, jupiter_execution.ErrNotFound) {
		if run.Signed == nil {
			return runner.state(run), ErrStage
		}
		// The separate execution journal inserts its claim before any send.
		// Its missing intent permits only the same durable signed payload.
		_, retryErr := runner.executor.Submit(ctx, *run.Signed)
		if errors.Is(retryErr, jupiter_execution.ErrExpired) {
			return runner.state(run), nil
		}
		return runner.state(run), retryErr
	}
	if errors.Is(err, solana_balance.ErrSettlementFailed) {
		if _, err := runner.importSnapshot(ctx); err != nil {
			return runner.state(run), err
		}
		failure, err := runner.executor.FailedSettlement(ctx, request.IntentID)
		if err != nil {
			return runner.state(run), err
		}
		if err := runner.accounts.ReconcileFailedSwap(ctx, request.IntentID, request.ReservationID, runner.executor); err != nil {
			return runner.state(run), err
		}
		finished, err := runner.runs.RecordFailure(ctx, run.IDs.RunID, run.Stage, failure)
		return runner.state(finished), err
	}
	if err != nil {
		return runner.state(run), err
	}
	if _, err := runner.importSnapshot(ctx); err != nil {
		return runner.state(run), err
	}
	if err := runner.accounts.ReconcileSwap(ctx, request.IntentID, request.ReservationID, runner.executor); err != nil {
		return runner.state(run), err
	}
	finished, err := runner.runs.RecordSettlement(ctx, run.IDs.RunID, run.Stage, proof)
	return runner.state(finished), err
}
