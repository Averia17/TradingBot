package jupiter

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"math"
	"math/bits"
	"net/url"
	"slices"
	"strconv"

	solana "github.com/solana-foundation/solana-go/v2"
	computebudget "github.com/solana-foundation/solana-go/v2/programs/compute-budget"

	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/solana_balance"
)

const (
	SolanaRPCTransport = "solana_rpc"
	// BuildComputeUnitLimit is an explicit ceiling for the single CLMM leg.
	// The separate owner profile still caps compute and all transaction fees.
	BuildComputeUnitLimit = 400_000
	buildPath             = "/swap/v2/build"
	nvdaxBuildPool        = "49iMatQtoyabsYAQc8GafVq6aeBFVDxSRH44oiatyyw6"
	buildCLMMLabel        = "Raydium CLMM"
	buildBasisPoints      = 10_000
	buildBaseFeeLamports  = 5_000
)

var (
	buildAggregatorProgram = solana.MustPublicKeyFromBase58("JUP6LkbZbjS1jKKwapdHNy74zcZ3tLUZoi5QNyVTaV4")
	buildCLMMProgram       = solana.MustPublicKeyFromBase58(solana_balance.RaydiumCLMMProgram)
)

type buildRPC interface {
	LatestBlockhash(context.Context) (solana.Hash, uint64, error)
	LookupTableAddresses(context.Context, solana.PublicKey) (solana.PublicKeySlice, error)
	FeeForMessage(context.Context, string) (uint64, error)
}

// BuildMarket compiles an unsigned candidate for one configured xStock pool.
// A caller must separately check it against the signed owner profile before
// exposing the message to a wallet or sending it to the executor.
type BuildMarket struct {
	client      *Client
	rpc         buildRPC
	assetMint   string
	pool        string
	maxAccounts uint8
}

func NewBuildMarket(client *Client, rpc *solana_balance.Client) (*BuildMarket, error) {
	return NewBuildMarketForXStock(client, rpc, solana_balance.XStockNVDAMint, nvdaxBuildPool, 0)
}

// NewBuildMarketForXStock pins the market to one xStock and one Raydium pool.
// The signed verifier separately approves and checks the actual instruction.
func NewBuildMarketForXStock(client *Client, rpc *solana_balance.Client, mint, pool string, maxAccounts uint8) (*BuildMarket, error) {
	poolKey, err := solana.PublicKeyFromBase58(pool)
	if client == nil || client.apiKey == "" || rpc == nil || !solana_balance.IsXStockMint(mint) || err != nil || poolKey.IsZero() || maxAccounts > 64 {
		return nil, ErrInvalidRequest
	}
	return &BuildMarket{client: client, rpc: rpc, assetMint: mint, pool: pool, maxAccounts: maxAccounts}, nil
}

// BuildMarkets selects independently pinned direct pools for the two swap sides.
type BuildMarkets struct {
	buy, sell *BuildMarket
}

func NewBuildMarkets(client *Client, rpc *solana_balance.Client, mint, buyPool, sellPool string, buyMaxAccounts, sellMaxAccounts uint8) (BuildMarkets, error) {
	if mint == solana_balance.XStockNVDAMint && buyPool == "" && sellPool == "" && buyMaxAccounts == 0 && sellMaxAccounts == 0 {
		market, err := NewBuildMarket(client, rpc)
		return BuildMarkets{buy: market, sell: market}, err
	}
	buy, err := NewBuildMarketForXStock(client, rpc, mint, buyPool, buyMaxAccounts)
	if err != nil {
		return BuildMarkets{}, err
	}
	sell, err := NewBuildMarketForXStock(client, rpc, mint, sellPool, sellMaxAccounts)
	if err != nil {
		return BuildMarkets{}, err
	}
	return BuildMarkets{buy: buy, sell: sell}, nil
}

func (markets BuildMarkets) PrepareSwap(ctx context.Context, owner string, request SwapRequest) (PreparedSwap, error) {
	switch request.Side {
	case "BUY":
		return markets.buy.PrepareSwap(ctx, owner, request)
	case "SELL":
		return markets.sell.PrepareSwap(ctx, owner, request)
	default:
		return PreparedSwap{}, ErrInvalidRequest
	}
}

type buildAccount struct {
	Pubkey     string `json:"pubkey"`
	IsSigner   bool   `json:"isSigner"`
	IsWritable bool   `json:"isWritable"`
}

type buildInstruction struct {
	ProgramID string         `json:"programId"`
	Accounts  []buildAccount `json:"accounts"`
	Data      string         `json:"data"`
}

type buildSwapInfo struct {
	AMMKey     string `json:"ammKey"`
	Label      string `json:"label"`
	InputMint  string `json:"inputMint"`
	OutputMint string `json:"outputMint"`
	InAmount   string `json:"inAmount"`
	OutAmount  string `json:"outAmount"`
}

type buildStep struct {
	SwapInfo buildSwapInfo `json:"swapInfo"`
	BPS      uint16        `json:"bps"`
}

type buildResponse struct {
	InputMint                     string              `json:"inputMint"`
	OutputMint                    string              `json:"outputMint"`
	InAmount                      string              `json:"inAmount"`
	OutAmount                     string              `json:"outAmount"`
	OtherAmountThreshold          string              `json:"otherAmountThreshold"`
	SwapMode                      string              `json:"swapMode"`
	SlippageBPS                   *uint16             `json:"slippageBps"`
	TransactionVersion            *uint8              `json:"transactionVersion"`
	RoutePlan                     []buildStep         `json:"routePlan"`
	ComputeBudgetInstructions     []buildInstruction  `json:"computeBudgetInstructions"`
	SetupInstructions             []buildInstruction  `json:"setupInstructions"`
	SwapInstruction               buildInstruction    `json:"swapInstruction"`
	CleanupInstruction            *buildInstruction   `json:"cleanupInstruction"`
	OtherInstructions             []buildInstruction  `json:"otherInstructions"`
	TipInstruction                *buildInstruction   `json:"tipInstruction"`
	AddressesByLookupTableAddress map[string][]string `json:"addressesByLookupTableAddress"`
}

type buildToken struct {
	mint    solana.PublicKey
	program solana.PublicKey
	ata     solana.PublicKey
}

// PrepareSwap uses the documented Metis Build API. Provider blockhash metadata
// is ignored in favor of a current request to the pinned Solana RPC.
// https://developers.jup.ag/docs/api-reference/swap/build
func (market *BuildMarket) PrepareSwap(ctx context.Context, owner string, request SwapRequest) (PreparedSwap, error) {
	payer, err := solana.PublicKeyFromBase58(owner)
	inAmount, validIn := quotes.PositiveAmount(request.InAmount)
	minimum, validMinimum := quotes.PositiveAmount(request.MinOutAmount)
	if err != nil || payer.IsZero() || !payer.IsOnCurve() || !validIn || !validMinimum ||
		request.AssetMint != market.assetMint || request.SlippageBPS >= buildBasisPoints {
		return PreparedSwap{}, ErrInvalidRequest
	}
	input := buildToken{mint: solana.MustPublicKeyFromBase58(nativeUSDC), program: solana.TokenProgramID}
	output := buildToken{mint: solana.MustPublicKeyFromBase58(market.assetMint), program: solana.Token2022ProgramID}
	switch request.Side {
	case "BUY":
	case "SELL":
		input, output = output, input
	default:
		return PreparedSwap{}, ErrInvalidRequest
	}
	inputATA, _, inputErr := solana.FindAssociatedTokenAddressWithProgram(payer, input.mint, input.program)
	outputATA, _, outputErr := solana.FindAssociatedTokenAddressWithProgram(payer, output.mint, output.program)
	if inputErr != nil || outputErr != nil {
		return PreparedSwap{}, ErrInvalidRequest
	}
	input.ata, output.ata = inputATA, outputATA
	params := url.Values{
		"inputMint": {input.mint.String()}, "outputMint": {output.mint.String()}, "amount": {request.InAmount},
		"taker": {owner}, "slippageBps": {strconv.FormatUint(uint64(request.SlippageBPS), 10)},
		"transactionVersion": {"0"}, "mode": {"fast"}, "dexes": {buildCLMMLabel}, "wrapAndUnwrapSol": {"false"},
	}
	if market.maxAccounts != 0 {
		params.Set("maxAccounts", strconv.FormatUint(uint64(market.maxAccounts), 10))
		params.Del("mode")
	}
	var response buildResponse
	requestedAt, observedAt, err := market.client.fetchJSON(ctx, buildPath, params, &response)
	if err != nil {
		return PreparedSwap{}, err
	}
	outAmount, floor, err := response.validateQuote(input, output, request, market.pool)
	if err != nil {
		return PreparedSwap{}, err
	}
	if floor < minimum {
		return PreparedSwap{}, ErrMinimumOutput
	}
	instructions, priorityFee, err := response.instructions(payer, input, output, request, inAmount, outAmount, market.pool)
	if err != nil {
		return PreparedSwap{}, err
	}
	lookup, err := market.lookup(ctx, response.AddressesByLookupTableAddress)
	if err != nil {
		return PreparedSwap{}, fmt.Errorf("resolve finalized lookup table: %w", err)
	}
	blockhash, height, err := market.rpc.LatestBlockhash(ctx)
	if err != nil {
		return PreparedSwap{}, fmt.Errorf("read finalized blockhash: %w", err)
	}
	transaction, err := solana.NewTransaction(instructions, blockhash,
		solana.TransactionPayer(payer), solana.TransactionAddressTables(lookup))
	if err != nil || transaction.Message.GetVersion() != solana.MessageVersionV0 ||
		len(transaction.Message.AddressTableLookups) != 1 || transaction.Message.Header.NumRequiredSignatures != 1 {
		return PreparedSwap{}, fmt.Errorf("invalid compiled Jupiter Build layout: %w", quotes.ErrUnavailable)
	}
	transaction.Signatures = []solana.Signature{{}}
	wire, err := transaction.ToBase64()
	if err != nil || !validTransactionEncoding(wire) {
		return PreparedSwap{}, fmt.Errorf("compiled Jupiter Build packet exceeds Solana limits: %w", quotes.ErrUnavailable)
	}
	message, err := transaction.Message.MarshalBinary()
	if err != nil {
		return PreparedSwap{}, quotes.ErrUnavailable
	}
	fee, err := market.rpc.FeeForMessage(ctx, base64.StdEncoding.EncodeToString(message))
	if err != nil {
		return PreparedSwap{}, fmt.Errorf("read Solana transaction fee: %w", err)
	}
	if priorityFee > math.MaxUint64-buildBaseFeeLamports || fee != buildBaseFeeLamports+priorityFee {
		return PreparedSwap{}, fmt.Errorf("Jupiter Build fee disagrees with Solana RPC: %w", quotes.ErrUnavailable)
	}
	return PreparedSwap{
		SchemaVersion: "2", State: "prepared", Network: quotes.SolanaMainnet, Owner: owner, Side: request.Side,
		AssetMint: request.AssetMint, InputMint: response.InputMint, OutputMint: response.OutputMint,
		InAmount: response.InAmount, OutAmount: response.OutAmount, MinOutAmount: strconv.FormatUint(floor, 10),
		RequestedMinOutAmount: request.MinOutAmount, SlippageBPS: request.SlippageBPS,
		SignatureFeeLamports: strconv.Itoa(buildBaseFeeLamports), PriorityFeeLamports: strconv.FormatUint(priorityFee, 10),
		RentFeeLamports: "0", Router: "metis", ExecutionTransport: SolanaRPCTransport,
		TransactionVersion: 0, TransactionBase64: wire, LastValidBlockHeight: strconv.FormatUint(height, 10),
		RequestedAt: requestedAt, ObservedAt: observedAt,
	}, nil
}

func (response buildResponse) validateQuote(input, output buildToken, request SwapRequest, pool string) (uint64, uint64, error) {
	if response.InputMint != input.mint.String() || response.OutputMint != output.mint.String() ||
		response.InAmount != request.InAmount || response.SwapMode != "ExactIn" ||
		response.SlippageBPS == nil || *response.SlippageBPS != request.SlippageBPS ||
		response.TransactionVersion == nil || *response.TransactionVersion != 0 ||
		len(response.RoutePlan) != 1 || response.RoutePlan[0].BPS != buildBasisPoints ||
		response.RoutePlan[0].SwapInfo != (buildSwapInfo{
			AMMKey: pool, Label: buildCLMMLabel, InputMint: response.InputMint,
			OutputMint: response.OutputMint, InAmount: response.InAmount, OutAmount: response.OutAmount,
		}) {
		return 0, 0, fmt.Errorf("Jupiter Build did not return the pinned exact-in route: %w", quotes.ErrUnavailable)
	}
	out, validOut := quotes.PositiveAmount(response.OutAmount)
	threshold, validThreshold := quotes.PositiveAmount(response.OtherAmountThreshold)
	if !validOut || !validThreshold {
		return 0, 0, quotes.ErrUnavailable
	}
	scale := buildBasisPoints - uint64(request.SlippageBPS)
	partial := (out % buildBasisPoints) * scale
	floor := (out/buildBasisPoints)*scale + partial/buildBasisPoints
	// Jupiter reports a rounded-up quote threshold. Keep the conservative
	// floor that the independent transaction verifier computes from the wire.
	if floor == 0 || (threshold != floor && (partial%buildBasisPoints == 0 || threshold != floor+1)) {
		return 0, 0, fmt.Errorf("unexpected Jupiter Build output threshold: %w", quotes.ErrUnavailable)
	}
	return out, floor, nil
}

func (response buildResponse) instructions(payer solana.PublicKey, input, output buildToken,
	request SwapRequest, inAmount, outAmount uint64, pool string,
) ([]solana.Instruction, uint64, error) {
	if response.CleanupInstruction != nil || response.TipInstruction != nil || len(response.OtherInstructions) != 0 ||
		len(response.ComputeBudgetInstructions) != 1 || !validBuildSetup(response.SetupInstructions, payer, input, output) {
		return nil, 0, fmt.Errorf("unexpected auxiliary Jupiter Build instructions: %w", quotes.ErrUnavailable)
	}
	priceInstruction := response.ComputeBudgetInstructions[0]
	priceData, ok := buildInstructionData(priceInstruction, 9)
	if !ok || priceInstruction.ProgramID != solana.ComputeBudget.String() ||
		len(priceInstruction.Accounts) != 0 || priceData[0] != 3 {
		return nil, 0, fmt.Errorf("invalid Jupiter Build compute price: %w", quotes.ErrUnavailable)
	}
	price := binary.LittleEndian.Uint64(priceData[1:])
	const microLamports = 1_000_000
	high, low := bits.Mul64(price, BuildComputeUnitLimit)
	if high >= microLamports {
		return nil, 0, quotes.ErrUnavailable
	}
	priorityFee, remainder := bits.Div64(high, low, microLamports)
	if remainder != 0 {
		if priorityFee == math.MaxUint64 {
			return nil, 0, quotes.ErrUnavailable
		}
		priorityFee++
	}
	swap, err := response.SwapInstruction.swap(payer, input, output, inAmount, outAmount, request.SlippageBPS, pool)
	if err != nil {
		return nil, 0, err
	}
	return []solana.Instruction{
		computebudget.NewSetComputeUnitLimitInstruction(BuildComputeUnitLimit).Build(),
		computebudget.NewSetComputeUnitPriceInstruction(price).Build(), swap,
	}, priorityFee, nil
}

func validBuildSetup(setup []buildInstruction, payer solana.PublicKey, tokens ...buildToken) bool {
	if len(setup) > len(tokens) {
		return false
	}
	seen := make(map[string]bool, len(setup))
	for _, instruction := range setup {
		if instruction.ProgramID != solana.SPLAssociatedTokenAccountProgramID.String() || instruction.Data != "AQ==" {
			return false
		}
		matches := false
		for _, token := range tokens {
			expected := []buildAccount{
				{payer.String(), true, true}, {token.ata.String(), false, true}, {payer.String(), false, false},
				{token.mint.String(), false, false}, {solana.SystemProgramID.String(), false, false},
				{token.program.String(), false, false},
			}
			if slices.Equal(instruction.Accounts, expected) && !seen[token.ata.String()] {
				matches = true
				seen[token.ata.String()] = true
				break
			}
		}
		if !matches {
			return false
		}
	}
	// The wallet preflight requires these ATAs to already exist. The
	// candidate excludes even canonical setup to avoid changing rent.
	return true
}

func buildInstructionData(instruction buildInstruction, length int) ([]byte, bool) {
	if len(instruction.Data) != base64.StdEncoding.EncodedLen(length) {
		return nil, false
	}
	data, err := base64.StdEncoding.Strict().DecodeString(instruction.Data)
	return data, err == nil && len(data) == length && base64.StdEncoding.EncodeToString(data) == instruction.Data
}

func (instruction buildInstruction) swap(payer solana.PublicKey, input, output buildToken,
	inAmount, outAmount uint64, slippage uint16, pool string,
) (solana.Instruction, error) {
	invalid := fmt.Errorf("invalid Raydium CLMM RouteV2 candidate: %w", quotes.ErrUnavailable)
	data, ok := buildInstructionData(instruction, 39)
	if !ok || instruction.ProgramID != buildAggregatorProgram.String() ||
		!bytes.Equal(data[:8], []byte{187, 100, 250, 204, 49, 196, 175, 20}) ||
		binary.LittleEndian.Uint64(data[8:16]) != inAmount || binary.LittleEndian.Uint64(data[16:24]) != outAmount ||
		binary.LittleEndian.Uint16(data[24:26]) != slippage ||
		!bytes.Equal(data[26:], []byte{0, 0, 0, 0, 1, 0, 0, 0, 40, 0x10, 0x27, 0, 1}) ||
		len(instruction.Accounts) < 14 || len(instruction.Accounts) > 40 {
		return nil, invalid
	}
	// Jupiter describes the owner as a readonly signer of the swap
	// instruction. The Solana compiler makes the explicit fee payer writable
	// when it constructs the full message.
	owner := instruction.Accounts[0]
	prefix := []buildAccount{
		{input.ata.String(), false, true}, {output.ata.String(), false, true},
		{input.mint.String(), false, false}, {output.mint.String(), false, false},
		{input.program.String(), false, false}, {output.program.String(), false, false},
		{buildAggregatorProgram.String(), false, false},
	}
	if owner.Pubkey != payer.String() || !owner.IsSigner ||
		!slices.Equal(instruction.Accounts[1:1+len(prefix)], prefix) ||
		instruction.Accounts[9] != (buildAccount{buildAggregatorProgram.String(), false, false}) ||
		instruction.Accounts[10] != (buildAccount{buildCLMMProgram.String(), false, false}) ||
		instruction.Accounts[13] != (buildAccount{pool, false, true}) {
		return nil, invalid
	}
	accounts := make(solana.AccountMetaSlice, len(instruction.Accounts))
	for i, account := range instruction.Accounts {
		key, err := solana.PublicKeyFromBase58(account.Pubkey)
		// SystemProgram's public key is the valid all-zero key.
		if err != nil || (account.IsSigner && key != payer) {
			return nil, invalid
		}
		accounts[i] = &solana.AccountMeta{PublicKey: key, IsSigner: account.IsSigner, IsWritable: account.IsWritable}
	}
	return solana.NewInstruction(buildAggregatorProgram, accounts, data), nil
}

func (market *BuildMarket) lookup(ctx context.Context, claimed map[string][]string) (map[solana.PublicKey]solana.PublicKeySlice, error) {
	invalid := fmt.Errorf("Jupiter Build lookup differs from finalized RPC: %w", quotes.ErrUnavailable)
	if len(claimed) != 1 {
		return nil, invalid
	}
	for rawTable, addresses := range claimed {
		table, err := solana.PublicKeyFromBase58(rawTable)
		if err != nil || table.IsZero() || len(addresses) == 0 || len(addresses) > 256 {
			return nil, invalid
		}
		resolved, err := market.rpc.LookupTableAddresses(ctx, table)
		if err != nil {
			return nil, err
		}
		if len(resolved) < len(addresses) {
			return nil, invalid
		}
		for i, claim := range addresses {
			if claim != resolved[i].String() {
				return nil, invalid
			}
		}
		// Use only the independently verified prefix offered by Jupiter.
		return map[solana.PublicKey]solana.PublicKeySlice{table: resolved[:len(addresses)]}, nil
	}
	return nil, invalid
}
