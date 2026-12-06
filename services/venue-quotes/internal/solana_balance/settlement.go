package solana_balance

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"
)

const maxSettlementTransactionBytes = 1232
const settlementNativeUSDC = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"

var (
	ErrSettlementPending  = errors.New("Solana transaction settlement is pending finality")
	ErrSettlementMismatch = errors.New("Solana transaction settlement differs from the approved terms")
	ErrSettlementFailed   = errors.New("Solana transaction finalized with failure")
)

// SettlementExpectation binds a signed transaction to two pre-existing
// associated token accounts and exact-in limits in raw units.
type SettlementExpectation struct {
	SignedTransactionSHA256 string                     `json:"signed_transaction_sha256"`
	InputAccount            string                     `json:"input_account"`
	InputMint               string                     `json:"input_mint"`
	InputDecimals           uint8                      `json:"input_decimals"`
	OutputAccount           string                     `json:"output_account"`
	OutputMint              string                     `json:"output_mint"`
	OutputDecimals          uint8                      `json:"output_decimals"`
	InputAmount             string                     `json:"input_amount"`
	MinimumOutputAmount     string                     `json:"minimum_output_amount"`
	MaximumFeeLamports      string                     `json:"maximum_fee_lamports"`
	LoadedAddresses         *SettlementLoadedAddresses `json:"loaded_addresses,omitempty"`
}

// SettlementLoadedAddresses pins the writable and readonly lookup keys in v0
// message order. Lookup settlement supports native USDC and a registered xStock.
type SettlementLoadedAddresses struct {
	Writable []string `json:"writable"`
	Readonly []string `json:"readonly"`
}

func (expect SettlementExpectation) Valid() bool {
	return validSettlementHash(expect.SignedTransactionSHA256) &&
		validSettlementAddress(expect.InputAccount) && validSettlementAddress(expect.OutputAccount) && expect.InputAccount != expect.OutputAccount &&
		validSettlementAddress(expect.InputMint) && validSettlementAddress(expect.OutputMint) && expect.InputMint != expect.OutputMint &&
		expect.InputMint != solana.WrappedSol.String() && expect.OutputMint != solana.WrappedSol.String() &&
		positiveSettlementAmount(expect.InputAmount) && positiveSettlementAmount(expect.MinimumOutputAmount) && positiveSettlementAmount(expect.MaximumFeeLamports) &&
		(expect.LoadedAddresses == nil || (expect.validXStockPair() && expect.LoadedAddresses.valid()))
}

func validSettlementHash(value string) bool {
	hash, err := hex.DecodeString(value)
	return err == nil && len(hash) == sha256.Size && hex.EncodeToString(hash) == value
}

func (expect SettlementExpectation) validXStockPair() bool {
	if expect.InputMint == settlementNativeUSDC && expect.InputDecimals == 6 {
		return xStockSymbol(expect.OutputMint) != "" && expect.OutputDecimals == xStockDecimals
	}
	return xStockSymbol(expect.InputMint) != "" && expect.InputDecimals == xStockDecimals &&
		expect.OutputMint == settlementNativeUSDC && expect.OutputDecimals == 6
}

func (addresses SettlementLoadedAddresses) valid() bool {
	count := len(addresses.Writable) + len(addresses.Readonly)
	if addresses.Writable == nil || addresses.Readonly == nil || count == 0 || count >= maxResolvedV0Accounts {
		return false
	}
	seen := make(map[string]bool, count)
	for _, list := range [][]string{addresses.Writable, addresses.Readonly} {
		for _, key := range list {
			if !ValidAddress(key) || seen[key] {
				return false
			}
			seen[key] = true
		}
	}
	return true
}

// MatchesSignedTransaction checks the exact signed bytes, static writable ATAs
// and lookup shape. Independently resolve lookups to verify their ordered keys.
func (expect SettlementExpectation) MatchesSignedTransaction(encoded, signature, owner string) bool {
	if !expect.Valid() {
		return false
	}
	tx, err := decodeSettlementTransaction([]string{encoded, "base64"}, signature, owner, expect.SignedTransactionSHA256)
	if err != nil {
		return false
	}
	_, _, valid := expect.writableAccounts(tx.Message, owner)
	return valid
}

// Settlement is observed after finality, with amounts attributed to one exact
// signed transaction rather than a difference between wallet snapshots.
type Settlement struct {
	Signature               string    `json:"signature"`
	SignedTransactionSHA256 string    `json:"signed_transaction_sha256"`
	TransactionSlot         uint64    `json:"transaction_slot"`
	ContextSlot             uint64    `json:"context_slot"`
	InputAmount             string    `json:"input_amount"`
	OutputAmount            string    `json:"output_amount"`
	FeeLamports             string    `json:"fee_lamports"`
	ObservedAt              time.Time `json:"observed_at"`
}

type settlementRPCTransaction struct {
	Slot        uint64             `json:"slot"`
	Version     *uint8             `json:"version"`
	Transaction []string           `json:"transaction"`
	Meta        *settlementRPCMeta `json:"meta"`
}

type settlementRPCMeta struct {
	Error             json.RawMessage            `json:"err"`
	Fee               *uint64                    `json:"fee"`
	PreBalances       []*uint64                  `json:"preBalances"`
	PostBalances      []*uint64                  `json:"postBalances"`
	PreTokenBalances  []settlementRPCToken       `json:"preTokenBalances"`
	PostTokenBalances []settlementRPCToken       `json:"postTokenBalances"`
	LoadedAddresses   *SettlementLoadedAddresses `json:"loadedAddresses"`
}

type settlementRPCToken struct {
	Index   *uint8 `json:"accountIndex"`
	Owner   string `json:"owner"`
	Mint    string `json:"mint"`
	Program string `json:"programId"`
	Amount  struct {
		Raw      string `json:"amount"`
		Decimals *uint8 `json:"decimals"`
	} `json:"uiTokenAmount"`
}

type settlementToken struct {
	owner    string
	mint     string
	program  string
	decimals uint8
	amount   uint64
}

// ObserveSettlement verifies one finalized transaction against the approved
// terms. Missing or contradictory RPC evidence produces no settlement.
func (client *Client) ObserveSettlement(ctx context.Context, signature string, expected SettlementExpectation) (Settlement, error) {
	observed, err := client.observeFinalizedSettlement(ctx, signature, expected, 1)
	if err != nil {
		return Settlement{}, err
	}
	if observed.failure != nil {
		return Settlement{}, ErrSettlementFailed
	}
	inputAmount, outputAmount, err := observed.meta.amounts(observed.accountCount, observed.inputIndex, observed.outputIndex, client.owner, expected)
	if err != nil {
		return Settlement{}, err
	}
	return Settlement{
		Signature: signature, SignedTransactionSHA256: expected.SignedTransactionSHA256,
		TransactionSlot: observed.slot, ContextSlot: observed.contextSlot,
		InputAmount: strconv.FormatUint(inputAmount, 10), OutputAmount: strconv.FormatUint(outputAmount, 10),
		FeeLamports: strconv.FormatUint(*observed.meta.Fee, 10), ObservedAt: time.Now().UTC(),
	}, nil
}

type finalizedSettlement struct {
	slot, contextSlot                                       uint64
	accountCount, inputIndex, outputIndex, instructionCount int
	meta                                                    *settlementRPCMeta
	failure                                                 json.RawMessage
}

func (client *Client) observeFinalizedSettlement(ctx context.Context, signature string, expected SettlementExpectation, minimumSlot uint64) (finalizedSettlement, error) {
	if !validBase58(signature, 64, 88) {
		return finalizedSettlement{}, ErrInvalidSignature
	}
	if minimumSlot == 0 || !expected.Valid() {
		return finalizedSettlement{}, ErrSettlementMismatch
	}
	ctx, cancel := context.WithTimeout(ctx, rpcTimeout)
	defer cancel()
	if err := client.checkGenesis(ctx); err != nil {
		return finalizedSettlement{}, err
	}
	history := struct {
		SearchTransactionHistory bool `json:"searchTransactionHistory"`
	}{SearchTransactionHistory: true}
	contextSlot, statuses, err := rpcValue[[]*rpcSignatureStatus](ctx, client, "getSignatureStatuses", []string{signature}, history)
	if err != nil {
		return finalizedSettlement{}, err
	}
	if len(statuses) != 1 {
		return finalizedSettlement{}, ErrUnavailable
	}
	status := statuses[0]
	if status == nil {
		return finalizedSettlement{}, ErrSettlementPending
	}
	statusError, valid := decodeTransactionError(status.Error)
	if !valid || status.Slot == 0 || status.Slot > contextSlot {
		return finalizedSettlement{}, ErrUnavailable
	}
	switch status.ConfirmationStatus {
	case "processed", "confirmed":
		return finalizedSettlement{}, ErrSettlementPending
	case "finalized":
	default:
		return finalizedSettlement{}, ErrUnavailable
	}
	if status.Slot < minimumSlot {
		return finalizedSettlement{}, ErrSettlementMismatch
	}

	options := struct {
		Commitment                     string `json:"commitment"`
		Encoding                       string `json:"encoding"`
		MaxSupportedTransactionVersion uint8  `json:"maxSupportedTransactionVersion"`
	}{Commitment: commitment, Encoding: "base64", MaxSupportedTransactionVersion: 0}
	result, err := rpcCall[settlementRPCTransaction](ctx, client, "getTransaction", signature, options)
	if err != nil {
		return finalizedSettlement{}, err
	}
	if result.Slot != status.Slot || result.Version == nil || *result.Version != 0 || result.Meta == nil || result.Meta.Fee == nil {
		return finalizedSettlement{}, ErrUnavailable
	}
	txError, valid := decodeTransactionError(result.Meta.Error)
	if !valid || !reflect.DeepEqual(statusError, txError) {
		return finalizedSettlement{}, ErrUnavailable
	}
	tx, err := decodeSettlementTransaction(result.Transaction, signature, client.owner, expected.SignedTransactionSHA256)
	if err != nil {
		return finalizedSettlement{}, err
	}
	inputIndex, outputIndex, valid := expected.writableAccounts(tx.Message, client.owner)
	if !valid {
		return finalizedSettlement{}, ErrSettlementMismatch
	}
	if err := client.verifySettlementLookups(ctx, tx.Message, result.Slot, result.Meta.LoadedAddresses, expected.LoadedAddresses); err != nil {
		return finalizedSettlement{}, err
	}
	var failure json.RawMessage
	if statusError != nil {
		failure = status.Error
	}
	return finalizedSettlement{
		slot: result.Slot, contextSlot: contextSlot, meta: result.Meta, failure: failure,
		accountCount: len(tx.Message.AccountKeys) + tx.Message.GetAddressTableLookups().NumLookups(),
		inputIndex:   inputIndex, outputIndex: outputIndex, instructionCount: len(tx.Message.Instructions),
	}, nil
}

func decodeSettlementTransaction(encoded []string, signature, owner, expectedHash string) (*solana.Transaction, error) {
	if len(encoded) != 2 || encoded[1] != "base64" || len(encoded[0]) > base64.StdEncoding.EncodedLen(maxSettlementTransactionBytes) {
		return nil, ErrUnavailable
	}
	raw, err := base64.StdEncoding.Strict().DecodeString(encoded[0])
	if err != nil || len(raw) > maxSettlementTransactionBytes || base64.StdEncoding.EncodeToString(raw) != encoded[0] {
		return nil, ErrUnavailable
	}
	tx, err := solana.TransactionFromBytes(raw)
	if err != nil || tx.Message.GetVersion() != solana.MessageVersionV0 || tx.Sanitize() != nil ||
		len(tx.Signatures) != 1 || tx.Signatures[0].String() != signature || tx.VerifySignatures() != nil {
		return nil, ErrUnavailable
	}
	canonical, err := tx.MarshalBinary()
	if err != nil || !bytes.Equal(raw, canonical) {
		return nil, ErrUnavailable
	}
	hash := sha256.Sum256(raw)
	if hex.EncodeToString(hash[:]) != expectedHash || tx.Message.AccountKeys[0].String() != owner ||
		tx.UsesDurableNonce() || tx.Message.RecentBlockhash == (solana.Hash{}) {
		return nil, ErrSettlementMismatch
	}
	seen := make(map[solana.PublicKey]bool, len(tx.Message.AccountKeys))
	for _, key := range tx.Message.AccountKeys {
		if seen[key] {
			return nil, ErrUnavailable
		}
		seen[key] = true
	}
	return tx, nil
}

func (client *Client) verifySettlementLookups(ctx context.Context, message solana.Message, txSlot uint64,
	metadata, expected *SettlementLoadedAddresses,
) error {
	if expected == nil {
		if metadata != nil && (len(metadata.Writable) != 0 || len(metadata.Readonly) != 0) {
			return ErrUnavailable
		}
		return nil
	}
	if metadata == nil || !metadata.valid() {
		return ErrUnavailable
	}
	resolved, err := client.ResolveLookupTables(ctx, message)
	if err != nil {
		return err
	}
	writable, readonly := resolved.Writable.ToBase58(), resolved.Readonly.ToBase58()
	if resolved.ContextSlot < txSlot || !slices.Equal(writable, metadata.Writable) || !slices.Equal(readonly, metadata.Readonly) {
		return ErrUnavailable
	}
	if !slices.Equal(writable, expected.Writable) || !slices.Equal(readonly, expected.Readonly) {
		return ErrSettlementMismatch
	}
	return nil
}

func (meta settlementRPCMeta) amounts(accountCount, inputIndex, outputIndex int, owner string, expected SettlementExpectation) (uint64, uint64, error) {
	if len(meta.PreBalances) != accountCount || len(meta.PostBalances) != accountCount {
		return 0, 0, ErrUnavailable
	}
	alt := expected.LoadedAddresses != nil
	for i := range accountCount {
		if meta.PreBalances[i] == nil || meta.PostBalances[i] == nil {
			return 0, 0, ErrUnavailable
		}
		if alt && i != 0 && *meta.PreBalances[i] != *meta.PostBalances[i] {
			return 0, 0, ErrSettlementMismatch
		}
	}
	preTokens, okPre := readSettlementTokens(meta.PreTokenBalances, accountCount)
	postTokens, okPost := readSettlementTokens(meta.PostTokenBalances, accountCount)
	if !okPre || !okPost {
		return 0, 0, ErrUnavailable
	}

	inputPre, gotInputPre := preTokens[inputIndex]
	inputPost, gotInputPost := postTokens[inputIndex]
	outputPre, gotOutputPre := preTokens[outputIndex]
	outputPost, gotOutputPost := postTokens[outputIndex]
	if !gotInputPre || !gotInputPost || !gotOutputPre || !gotOutputPost {
		return 0, 0, ErrUnavailable
	}
	inputProgram, outputProgram := expected.tokenProgram(expected.InputMint), expected.tokenProgram(expected.OutputMint)
	if !inputPre.matches(owner, expected.InputMint, inputProgram, expected.InputDecimals) ||
		!inputPost.matches(owner, expected.InputMint, inputProgram, expected.InputDecimals) ||
		!outputPre.matches(owner, expected.OutputMint, outputProgram, expected.OutputDecimals) ||
		!outputPost.matches(owner, expected.OutputMint, outputProgram, expected.OutputDecimals) {
		return 0, 0, ErrSettlementMismatch
	}
	for i := range accountCount {
		pre, before := preTokens[i]
		post, after := postTokens[i]
		if pre.owner != owner && post.owner != owner {
			continue
		}
		if !before || !after {
			return 0, 0, ErrUnavailable
		}
		if !post.matches(owner, pre.mint, pre.program, pre.decimals) || pre.owner != owner ||
			(!alt && pre.program != tokenProgram) ||
			*meta.PreBalances[i] == 0 || *meta.PreBalances[i] != *meta.PostBalances[i] ||
			(i != inputIndex && i != outputIndex && (alt || pre.amount != post.amount)) {
			return 0, 0, ErrSettlementMismatch
		}
	}

	maximumFee, _ := parseSettlementAmount(expected.MaximumFeeLamports)
	payerPre, payerPost := *meta.PreBalances[0], *meta.PostBalances[0]
	if *meta.Fee == 0 || *meta.Fee > maximumFee || payerPre < payerPost || payerPre-payerPost != *meta.Fee ||
		inputPre.amount <= inputPost.amount || outputPost.amount <= outputPre.amount {
		return 0, 0, ErrSettlementMismatch
	}
	input, output := inputPre.amount-inputPost.amount, outputPost.amount-outputPre.amount
	minimumOutput, _ := parseSettlementAmount(expected.MinimumOutputAmount)
	if strconv.FormatUint(input, 10) != expected.InputAmount || output < minimumOutput {
		return 0, 0, ErrSettlementMismatch
	}
	return input, output, nil
}

func (token settlementToken) matches(owner, mint, program string, decimals uint8) bool {
	return token.owner == owner && token.mint == mint && token.program == program && token.decimals == decimals
}

func readSettlementTokens(rows []settlementRPCToken, accounts int) (map[int]settlementToken, bool) {
	if rows == nil || len(rows) > accounts {
		return nil, false
	}
	tokens := make(map[int]settlementToken, len(rows))
	for _, row := range rows {
		amount, ok := parseSettlementAmount(row.Amount.Raw)
		if row.Index == nil || *row.Index == 0 || int(*row.Index) >= accounts || !ValidAddress(row.Owner) || !validSettlementAddress(row.Mint) ||
			(row.Program != tokenProgram && row.Program != token2022Program) || row.Amount.Decimals == nil || !ok {
			return nil, false
		}
		index := int(*row.Index)
		if _, duplicate := tokens[index]; duplicate {
			return nil, false
		}
		tokens[index] = settlementToken{owner: row.Owner, mint: row.Mint, program: row.Program, decimals: *row.Amount.Decimals, amount: amount}
	}
	return tokens, true
}

func settlementATA(owner solana.PublicKey, account, mint, program string) (solana.PublicKey, bool) {
	mintKey, _ := solana.PublicKeyFromBase58(mint)
	programKey, _ := solana.PublicKeyFromBase58(program)
	key, _, err := solana.FindAssociatedTokenAddressWithProgram(owner, mintKey, programKey)
	return key, err == nil && key.String() == account
}

func (expect SettlementExpectation) tokenProgram(mint string) string {
	if expect.LoadedAddresses != nil && xStockSymbol(mint) != "" {
		return token2022Program
	}
	return tokenProgram
}

func (expect SettlementExpectation) writableAccounts(message solana.Message, owner string) (int, int, bool) {
	lookups := message.GetAddressTableLookups()
	if (expect.LoadedAddresses == nil) != (len(lookups) == 0) {
		return 0, 0, false
	}
	if loaded := expect.LoadedAddresses; loaded != nil {
		if !validLookupMessage(message) || lookups.NumWritableLookups() != len(loaded.Writable) ||
			lookups.NumLookups()-lookups.NumWritableLookups() != len(loaded.Readonly) {
			return 0, 0, false
		}
		for _, key := range message.AccountKeys {
			address := key.String()
			if slices.Contains(loaded.Writable, address) || slices.Contains(loaded.Readonly, address) {
				return 0, 0, false
			}
		}
	}
	ownerKey, err := solana.PublicKeyFromBase58(owner)
	if err != nil {
		return 0, 0, false
	}
	input, validIn := settlementATA(ownerKey, expect.InputAccount, expect.InputMint, expect.tokenProgram(expect.InputMint))
	output, validOut := settlementATA(ownerKey, expect.OutputAccount, expect.OutputMint, expect.tokenProgram(expect.OutputMint))
	if !validIn || !validOut || !message.IsWritableStatic(input) || !message.IsWritableStatic(output) {
		return 0, 0, false
	}
	return slices.Index(message.AccountKeys, input), slices.Index(message.AccountKeys, output), true
}

func validSettlementAddress(address string) bool {
	return ValidAddress(address) && address != solana.SystemProgramID.String()
}

func positiveSettlementAmount(raw string) bool {
	amount, ok := parseSettlementAmount(raw)
	return ok && amount > 0
}

func parseSettlementAmount(raw string) (uint64, bool) {
	amount, err := strconv.ParseUint(raw, 10, 64)
	return amount, err == nil && strconv.FormatUint(amount, 10) == raw
}
