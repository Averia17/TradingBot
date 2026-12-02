package phoenix

import (
	"context"
	"errors"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/short-execution/internal/execution"
)

var fillIDPattern = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)

type tradePage struct {
	Data       []tradeRow `json:"data"`
	NextCursor string     `json:"nextCursor"`
	HasMore    *bool      `json:"hasMore"`
}

type tradeRow struct {
	Signature   string       `json:"signature"`
	FillID      string       `json:"fillId"`
	PDAIndex    exactDecimal `json:"traderPdaIndex"`
	Subaccount  exactDecimal `json:"subaccountIndex"`
	Market      string       `json:"marketSymbol"`
	Slot        exactDecimal `json:"slot"`
	Instruction string       `json:"instructionType"`
	TradeType   string       `json:"tradeType"`
	Liquidity   string       `json:"liquidity"`
	Before      string       `json:"baseLotsBefore"`
	After       string       `json:"baseLotsAfter"`
	Delta       string       `json:"baseLotsDelta"`
	Price       string       `json:"price"`
	Fees        string       `json:"fees"`
}

// Fills reads venue-indexed evidence for an independently finalized
// transaction. An empty result means the complete fill set is unavailable.
func (c *Client) Fills(ctx context.Context, intent execution.Intent, signature string) ([]execution.Fill, error) {
	requested, limit := execution.Amount(intent.Quantity), execution.Amount(intent.LimitPriceUSD)
	if !validMarketIntent(intent) || requested == nil || requested.Sign() <= 0 ||
		limit == nil || limit.Sign() <= 0 || !validSignature(signature) {
		return nil, execution.ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 22*time.Second)
	defer cancel()
	query := url.Values{"market_symbol": {intent.Symbol}, "limit": {"100"}}
	path := "/v1/traders/" + c.traderPDA + "/trades_v2"
	total := new(big.Rat)
	var fills []execution.Fill
	var fillSlot uint64
	seen := map[string]bool{}
	for range 5 {
		var page tradePage
		if _, err := c.request(ctx, http.MethodGet, path, query, nil, &page); err != nil {
			return nil, err
		}
		if page.Data == nil || len(page.Data) > 100 || page.HasMore == nil {
			return nil, errors.New("invalid Phoenix trade history page")
		}
		for _, row := range page.Data {
			if row.Signature != signature {
				continue
			}
			slot, ok := exactUnsigned(row.Slot)
			if !ok || slot == 0 || (fillSlot != 0 && fillSlot != slot) || seen[row.FillID] {
				return nil, errors.New("Phoenix fill coordinates are ambiguous")
			}
			fill, magnitude, err := c.attributedFill(row, intent, limit)
			if err != nil {
				return nil, err
			}
			fillSlot, seen[row.FillID] = slot, true
			total.Add(total, magnitude)
			if total.Cmp(requested) > 0 {
				return nil, errors.New("Phoenix fills exceed the submitted IOC quantity")
			}
			fills = append(fills, fill)
		}
		if total.Cmp(requested) == 0 {
			return fills, nil
		}
		if !*page.HasMore {
			return nil, nil
		}
		if page.NextCursor == "" || len(page.NextCursor) > 512 || page.NextCursor == query.Get("cursor") {
			return nil, errors.New("invalid Phoenix trade history cursor")
		}
		query.Set("cursor", page.NextCursor)
	}
	return nil, nil
}

func (c *Client) attributedFill(row tradeRow, intent execution.Intent, limit *big.Rat) (execution.Fill, *big.Rat, error) {
	pda, pdaOK := exactUnsigned(row.PDAIndex)
	child, childOK := exactUnsigned(row.Subaccount)
	price, fee := execution.Amount(row.Price), execution.Amount(row.Fees)
	before, after, delta := signedAmount(row.Before), signedAmount(row.After), signedAmount(row.Delta)
	if !pdaOK || pda != uint64(c.pdaIndex) || !childOK || child != uint64(c.subaccountIndex) ||
		row.Market != intent.Symbol || !fillIDPattern.MatchString(row.FillID) ||
		row.Instruction != "PlaceMarketOrder" || row.TradeType != "market" || row.Liquidity != "taker" ||
		price == nil || price.Sign() <= 0 || fee == nil || before == nil || after == nil || delta == nil ||
		before.Sign() > 0 || after.Sign() > 0 || new(big.Rat).Sub(after, before).Cmp(delta) != 0 {
		return execution.Fill{}, nil, errors.New("Phoenix fill is not attributable to the isolated IOC order")
	}
	opening := intent.Action == execution.OpenShort
	if (opening && (delta.Sign() >= 0 || price.Cmp(limit) < 0)) ||
		(!opening && (delta.Sign() <= 0 || price.Cmp(limit) > 0)) {
		return execution.Fill{}, nil, errors.New("Phoenix fill direction or price conflicts with the signed IOC")
	}
	quantity := new(big.Rat).Abs(delta)
	return execution.Fill{
		ID: row.FillID, Quantity: fixed(quantity, 8), PriceUSD: fixed(price, 8), FeeUSDC: fixed(fee, 8),
	}, quantity, nil
}

func signedAmount(raw string) *big.Rat {
	value := execution.Amount(strings.TrimPrefix(raw, "-"))
	if value != nil && strings.HasPrefix(raw, "-") {
		value.Neg(value)
	}
	return value
}

func exactUnsigned(value exactDecimal) (uint64, bool) {
	if value.Value == nil || !value.Value.IsInt() || !value.Value.Num().IsUint64() {
		return 0, false
	}
	return value.Value.Num().Uint64(), true
}

func validSignature(value string) bool {
	if len(value) < 64 || len(value) > 88 {
		return false
	}
	signature, err := solana.SignatureFromBase58(value)
	return err == nil && signature != (solana.Signature{}) && signature.String() == value
}
