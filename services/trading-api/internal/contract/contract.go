// Package contract validates our research wire protocol, never execution authority.
package contract

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// BatchVersion identifies the supported research result contract.
const BatchVersion = "0.1"

//go:embed schema.json
var batchSchema []byte

//go:embed portfolio.schema.json
var portfolioSchema []byte

//go:embed paper-account.schema.json
var paperSchema []byte

var (
	decimalPattern = regexp.MustCompile(`^(?:0|[1-9][0-9]{0,11})(?:\.[0-9]{1,8})?$`)
	symbolPattern  = regexp.MustCompile(`^[A-Z][A-Z0-9.\-]{0,15}$`)
)

type Horizon struct {
	Min              int  `json:"min_hours"`
	Max              int  `json:"max_hours"`
	ReviewAfterHours *int `json:"review_after_hours,omitempty"`
}
type Intent struct {
	Symbol       string        `json:"symbol"`
	Action       string        `json:"action"`
	Notional     string        `json:"notional_usd"`
	Confidence   *float64      `json:"confidence"`
	Expected     *float64      `json:"expected_return_pct"`
	Horizon      Horizon       `json:"horizon"`
	Thesis       []string      `json:"thesis"`
	Invalidation []string      `json:"invalidation_conditions"`
	Evidence     []string      `json:"evidence_ids"`
	CostBPS      int           `json:"max_execution_cost_bps"`
	FollowUp     *FollowUpPlan `json:"follow_up,omitempty"`
	HoldWatch    *HoldWatch    `json:"hold_watch,omitempty"`
	ID           string        `json:"decision_id"`
}

type HoldWatch struct {
	Rank                int    `json:"rank"`
	ExpiresAfterSeconds int    `json:"expires_after_seconds"`
	Confirmation        string `json:"confirmation"`
}
type Batch struct {
	Version    string            `json:"schema_version"`
	Mode       string            `json:"execution_mode"`
	RunID      string            `json:"run_id"`
	SnapshotID string            `json:"portfolio_snapshot_id"`
	AsOf       time.Time         `json:"as_of"`
	Created    time.Time         `json:"created_at"`
	Expires    time.Time         `json:"expires_at"`
	Evidence   map[string]string `json:"evidence_hashes"`
	Intents    []Intent          `json:"intents"`
}
type Position struct {
	Symbol     string `json:"symbol"`
	Instrument string `json:"instrument_id"`
	Quantity   string `json:"quantity"`
	Mark       string `json:"mark_price_usd"`
}
type Portfolio struct {
	ID          string     `json:"snapshot_id"`
	AsOf        time.Time  `json:"as_of"`
	Currency    string     `json:"currency"`
	CashAsset   string     `json:"cash_asset"`
	Cash        string     `json:"cash_usd"`
	Reserved    string     `json:"reserved_cash_usd"`
	MaxPosition string     `json:"max_position_pct"`
	Positions   []Position `json:"positions"`
}

type schemaResource struct {
	url  string
	data []byte
}

func compile(data []byte, reference string, linked ...schemaResource) *jsonschema.Schema {
	v, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
	if err != nil {
		panic(err)
	}
	c := jsonschema.NewCompiler()
	c.AssertFormat()
	for _, resource := range linked {
		value, err := jsonschema.UnmarshalJSON(bytes.NewReader(resource.data))
		if err != nil {
			panic(err)
		}
		if err := c.AddResource(resource.url, value); err != nil {
			panic(err)
		}
	}
	if err = c.AddResource("https://tradingbot.local/schema", v); err != nil {
		panic(err)
	}
	s, err := c.Compile("https://tradingbot.local/schema" + reference)
	if err != nil {
		panic(err)
	}
	return s
}

var batchValidator = compile(batchSchema, "")
var portfolioValidator = compile(portfolioSchema, "")

var ResearchJobs = compile(researchJobSchema, "",
	schemaResource{"https://tradingbot.local/portfolio.schema.json", portfolioSchema})
var ResearchProviderJob = compile(researchJobSchema, "#/$defs/ProviderJobRequest",
	schemaResource{"https://tradingbot.local/portfolio.schema.json", portfolioSchema})
var ResearchIdentityJobs = compile(researchJobSchema, "#/$defs/IdentityJobs",
	schemaResource{"https://tradingbot.local/portfolio.schema.json", portfolioSchema})
var ResearchAttemptFailureRequest = compile(researchJobSchema, "#/$defs/FailAttemptRequest",
	schemaResource{"https://tradingbot.local/portfolio.schema.json", portfolioSchema})

var PaperAccountCreate = compile(paperSchema, "#/$defs/CreateAccount")
var PaperReserve = compile(paperSchema, "#/$defs/Reserve")
var PaperResolve = compile(paperSchema, "#/$defs/Resolve")

// Decode rejects duplicate keys, trailing values and unknown fields. Numbers
// remain json.Number during schema validation; monetary fields must be strings.
func Decode(data []byte, validator *jsonschema.Schema, out any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	if err := walk(d, validator != nil); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("trailing JSON")
	}
	d = json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(out); err != nil || validator == nil {
		return err
	}
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
	if err != nil {
		return err
	}
	if err := validator.Validate(value); err != nil {
		return errors.New("schema violation")
	}
	return nil
}

func walk(d *json.Decoder, schemaValidation bool) error {
	tok, err := d.Token()
	if err != nil {
		return err
	}
	if number, ok := tok.(json.Number); ok && schemaValidation {
		return checkSchemaNumber(number.String())
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	if delim != '{' && delim != '[' {
		return errors.New("unexpected delimiter")
	}
	keys := map[string]bool{}
	for d.More() {
		if delim == '{' {
			k, err := d.Token()
			if err != nil {
				return err
			}
			key, ok := k.(string)
			if !ok || keys[key] {
				return errors.New("duplicate JSON key")
			}
			keys[key] = true
		}
		if err := walk(d, schemaValidation); err != nil {
			return err
		}
	}
	_, err = d.Token()
	return err
}

func checkSchemaNumber(number string) error {
	// Bound exact rational conversion inside the schema validator. These
	// limits cover serialized float64 estimates and integer fields.
	const maxLength = 64
	const maxExponent = 400
	if len(number) > maxLength {
		return errors.New("numeric literal exceeds wire range")
	}
	if i := strings.IndexAny(number, "eE"); i >= 0 {
		exponent, err := strconv.Atoi(number[i+1:])
		if err != nil || exponent < -maxExponent || exponent > maxExponent {
			return errors.New("numeric literal exceeds wire range")
		}
	}
	return nil
}

func Amount(s string) (*big.Rat, error) {
	if !decimalPattern.MatchString(s) {
		return nil, errors.New("invalid exact decimal")
	}
	n, ok := new(big.Rat).SetString(s)
	if !ok {
		return nil, errors.New("invalid amount")
	}
	return n, nil
}
func ParseBatch(data []byte, now time.Time, maxAge time.Duration) (Batch, error) {
	batch, err := decodeResearchBatch(data)
	if err != nil {
		return batch, err
	}
	if err := batch.CheckFreshness(now, maxAge); err != nil {
		return batch, err
	}
	return batch, batch.checkDecisions()
}

// DecodeBatch validates the immutable batch content. Call CheckFreshness with
// the authoritative clock before accepting a result against a research job.
func DecodeBatch(data []byte) (Batch, error) {
	batch, err := decodeResearchBatch(data)
	if err != nil {
		return batch, err
	}
	return batch, batch.checkDecisions()
}

func decodeResearchBatch(data []byte) (Batch, error) {
	var b Batch
	if err := Decode(data, batchValidator, &b); err != nil {
		return b, err
	}
	if b.Version != BatchVersion || b.Mode != "research" {
		return b, errors.New("unsupported protocol")
	}
	return b, nil
}

func (b Batch) CheckFreshness(now time.Time, maxAge time.Duration) error {
	if b.AsOf.After(b.Created) || b.Created.After(now) || !b.Expires.After(now) || !b.Expires.After(b.Created) || now.Sub(b.AsOf) > maxAge {
		return errors.New("expired, stale or future batch")
	}
	return nil
}

func (b Batch) checkDecisions() error {
	symbols, ids := map[string]bool{}, map[string]bool{}
	ranks := map[int]bool{}
	var changed, watchesBreakout bool
	for _, i := range b.Intents {
		changed = changed || i.Action != "HOLD"
		if i.FollowUp != nil {
			early := i.FollowUp.IsIntradayBreakout()
			if i.Action == "SELL" || !i.FollowUp.Valid() || early && i.FollowUp.IntervalSeconds < 60 {
				return errors.New("invalid follow-up plan")
			}
			watchesBreakout = watchesBreakout || early
		}
		if watch := i.HoldWatch; watch != nil {
			if ranks[watch.Rank] || strings.TrimSpace(watch.Confirmation) == "" || len(i.Evidence) == 0 {
				return errors.New("invalid HOLD candidate")
			}
			ranks[watch.Rank] = true
		}
		decisionID := strings.ToLower(i.ID)
		if symbols[i.Symbol] || ids[decisionID] {
			return errors.New("duplicate decision")
		}
		symbols[i.Symbol] = true
		ids[decisionID] = true
		positiveNotional := nonzeroWireAmount(i.Notional)
		if i.Horizon.Min > i.Horizon.Max ||
			(i.Horizon.ReviewAfterHours != nil && (*i.Horizon.ReviewAfterHours < 1 || *i.Horizon.ReviewAfterHours > 8760)) {
			return errors.New("invalid horizon")
		}
		if i.Action == "HOLD" {
			if positiveNotional {
				return errors.New("HOLD amount")
			}
		} else if !positiveNotional || i.Confidence == nil || i.Expected == nil || len(i.Evidence) == 0 {
			return errors.New("incomplete intent")
		}
		for _, ref := range i.Evidence {
			if _, ok := b.Evidence[ref]; !ok {
				return errors.New("unknown evidence")
			}
		}
	}
	if changed && (len(ranks) != 0 || watchesBreakout) {
		return errors.New("HOLD candidates and intraday breakout checks require a portfolio HOLD")
	}
	for rank := 1; rank <= len(ranks); rank++ {
		if !ranks[rank] {
			return errors.New("HOLD candidate ranks must be consecutive")
		}
	}
	return nil
}

// nonzeroWireAmount is only used after the schema validates the decimal grammar.
func nonzeroWireAmount(value string) bool {
	return strings.ContainsAny(value, "123456789")
}

func ParsePortfolio(data []byte) (Portfolio, error) {
	var p Portfolio
	if err := Decode(data, portfolioValidator, &p); err != nil {
		return p, err
	}
	cash, err := Amount(p.Cash)
	if err != nil {
		return p, err
	}
	reserved, err := Amount(p.Reserved)
	if err != nil {
		return p, err
	}
	cap, ok := new(big.Rat).SetString(p.MaxPosition)
	if !ok || cap.Sign() <= 0 || cap.Cmp(big.NewRat(1, 1)) > 0 || reserved.Cmp(cash) > 0 {
		return p, errors.New("invalid portfolio limits")
	}
	seen := map[string]bool{}
	for _, pos := range p.Positions {
		if seen[pos.Symbol] {
			return p, errors.New("duplicate position")
		}
		seen[pos.Symbol] = true
		if !nonzeroWireAmount(pos.Quantity) || !nonzeroWireAmount(pos.Mark) {
			return p, errors.New("invalid position amount")
		}
	}
	return p, nil
}

// CheckAllocation is an exact research precheck against a validated snapshot.
// It does not reserve cash and cannot authorize paper or live orders.
func CheckAllocation(b Batch, p Portfolio, symbols []string) error {
	return CheckAllocationWithReserve(b, p, symbols, 0)
}

// CheckAllocationWithReserve protects part of equity for adding to existing positions.
// Pending orders and proposed buys or sales do not unlock that cash.
func CheckAllocationWithReserve(b Batch, p Portfolio, symbols []string, addOnlyBPS AddOnlyCashReserveBPS) error {
	if addOnlyBPS < 0 || addOnlyBPS > 9999 {
		return errors.New("invalid add-only cash reserve")
	}
	if !strings.EqualFold(b.SnapshotID, p.ID) || !b.AsOf.Equal(p.AsOf) {
		return errors.New("snapshot mismatch")
	}
	requested := map[string]bool{}
	for _, s := range symbols {
		if requested[s] {
			return errors.New("duplicate requested symbol")
		}
		requested[s] = true
	}
	if len(requested) != len(b.Intents) {
		return errors.New("symbol count mismatch")
	}
	cash, _ := Amount(p.Cash)
	reserve, _ := Amount(p.Reserved)
	equity := new(big.Rat).Set(cash)
	holdings := map[string]*big.Rat{}
	for _, pos := range p.Positions {
		q, _ := Amount(pos.Quantity)
		m, _ := Amount(pos.Mark)
		v := new(big.Rat).Mul(q, m)
		holdings[pos.Symbol] = v
		equity.Add(equity, v)
	}
	cap, _ := new(big.Rat).SetString(p.MaxPosition)
	limit := new(big.Rat).Mul(equity, cap)
	buys := new(big.Rat)
	entries := new(big.Rat)
	for _, i := range b.Intents {
		if !requested[i.Symbol] {
			return errors.New("unrequested symbol")
		}
		held := holdings[i.Symbol]
		switch i.Action {
		case "HOLD":
			continue
		case "BUY":
			if held != nil {
				return errors.New("BUY requires unheld asset")
			}
		case "ADD", "SELL", "REDUCE":
			if held == nil {
				return errors.New("missing held instrument")
			}
		}
		n, _ := Amount(i.Notional)
		if i.Action == "BUY" || i.Action == "ADD" {
			existing := new(big.Rat)
			if held != nil {
				existing.Set(held)
			}
			if existing.Add(existing, n).Cmp(limit) > 0 {
				return errors.New("concentration exceeded")
			}
			buys.Add(buys, n)
			if i.Action == "BUY" {
				entries.Add(entries, n)
			}
		}
		if i.Action == "SELL" && n.Cmp(held) != 0 {
			return errors.New("SELL must close position")
		}
		if i.Action == "REDUCE" && n.Cmp(held) >= 0 {
			return errors.New("REDUCE must be partial")
		}
	}
	available := new(big.Rat).Sub(cash, reserve)
	if buys.Cmp(available) > 0 {
		return errors.New("cash exceeded")
	}
	if addOnlyBPS != 0 {
		target := new(big.Rat).Mul(equity, big.NewRat(int64(addOnlyBPS), 10000))
		entryCash := new(big.Rat).Sub(available, target)
		if entryCash.Sign() < 0 {
			entryCash.SetInt64(0)
		}
		if entries.Cmp(entryCash) > 0 || (cash.Cmp(target) > 0 && buys.Cmp(entryCash) > 0) {
			return errors.New("add-only cash reserve exceeded")
		}
	}
	return nil
}

func CheckSymbols(symbols []string) error {
	if len(symbols) == 0 || len(symbols) > 100 {
		return errors.New("invalid symbol count")
	}
	seen := make(map[string]bool, len(symbols))
	for _, symbol := range symbols {
		if !symbolPattern.MatchString(symbol) || seen[symbol] {
			return fmt.Errorf("invalid symbol %s", strings.TrimSpace(symbol))
		}
		seen[symbol] = true
	}
	return nil
}
