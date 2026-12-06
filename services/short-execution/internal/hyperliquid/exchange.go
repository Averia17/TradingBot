package hyperliquid

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"

	"tradingbot/short-execution/internal/execution"
)

type OrderAction struct {
	Type     string         `json:"type"`
	Orders   []OrderRequest `json:"orders"`
	Grouping string         `json:"grouping"`
}

type OrderRequest struct {
	Asset      uint32    `json:"a"`
	IsBuy      bool      `json:"b"`
	Price      string    `json:"p"`
	Size       string    `json:"s"`
	ReduceOnly bool      `json:"r"`
	Type       OrderType `json:"t"`
	CLOID      string    `json:"c,omitempty"`
}

type OrderType struct {
	Limit LimitOrderType `json:"limit"`
}
type LimitOrderType struct {
	TIF string `json:"tif"`
}

type Signature struct {
	R string `json:"r"`
	S string `json:"s"`
	V int    `json:"v"`
}

type ExchangeRequest struct {
	Action       OrderAction `json:"action"`
	Nonce        uint64      `json:"nonce"`
	Signature    Signature   `json:"signature"`
	VaultAddress *string     `json:"vaultAddress"`
	ExpiresAfter uint64      `json:"expiresAfter"`
}

type ExchangeResult struct {
	Status   string
	Order    *OrderAcknowledgment
	Rejected bool
}

type OrderAcknowledgment struct {
	OID                uint64
	Filled             bool
	Size, AveragePrice string
}

var signatureScalar = regexp.MustCompile(`^0x[0-9a-f]{1,64}$`)

// Submit sends the exact verified envelope once. A transport or protocol error
// leaves the outcome unknown. A response acknowledgment is not fill evidence.
func (c *Client) Submit(ctx context.Context, signed []byte) (ExchangeResult, error) {
	var validated ExchangeRequest
	if len(signed) == 0 || len(signed) > 4096 || execution.Decode(signed, &validated) != nil || !validated.valid() {
		return ExchangeResult{}, errors.New("invalid Hyperliquid signed IOC envelope")
	}
	var response struct {
		Status   string          `json:"status"`
		Response json.RawMessage `json:"response"`
	}
	if _, err := c.post(ctx, "/exchange", signed, &response); err != nil {
		return ExchangeResult{}, err
	}
	var wire struct {
		Type string `json:"type"`
		Data struct {
			Statuses []map[string]json.RawMessage `json:"statuses"`
		} `json:"data"`
	}
	if response.Status != "ok" || json.Unmarshal(response.Response, &wire) != nil || wire.Type != "order" ||
		len(wire.Data.Statuses) != 1 || len(wire.Data.Statuses[0]) != 1 {
		return ExchangeResult{}, errors.New("Hyperliquid exchange acknowledgement is unknown")
	}
	status := wire.Data.Statuses[0]
	if raw, ok := status["error"]; ok {
		var message string
		if json.Unmarshal(raw, &message) == nil && strings.TrimSpace(message) != "" {
			return ExchangeResult{Status: "rejected", Rejected: true}, nil
		}
	}
	if raw, ok := status["filled"]; ok {
		var filled struct {
			OID   uint64 `json:"oid"`
			Size  string `json:"totalSz"`
			Price string `json:"avgPx"`
		}
		if json.Unmarshal(raw, &filled) == nil && filled.OID != 0 && positive(filled.Size) && positive(filled.Price) {
			return ExchangeResult{Status: "filled", Order: &OrderAcknowledgment{OID: filled.OID, Filled: true, Size: filled.Size, AveragePrice: filled.Price}}, nil
		}
	}
	if raw, ok := status["resting"]; ok {
		var resting struct {
			OID uint64 `json:"oid"`
		}
		if json.Unmarshal(raw, &resting) == nil && resting.OID != 0 {
			return ExchangeResult{Status: "resting", Order: &OrderAcknowledgment{OID: resting.OID}}, nil
		}
	}
	return ExchangeResult{}, errors.New("Hyperliquid exchange acknowledgement is unknown")
}

func (request ExchangeRequest) valid() bool {
	now := uint64(time.Now().UnixMilli())
	if request.Action.Type != "order" || len(request.Action.Orders) != 1 || request.Action.Grouping != "na" ||
		request.VaultAddress != nil || request.Nonce == 0 || request.Nonce > now+2000 ||
		request.ExpiresAfter <= now || request.ExpiresAfter <= request.Nonce || request.ExpiresAfter-request.Nonce > 300_000 ||
		(request.Signature.V != 27 && request.Signature.V != 28) || !validScalar(request.Signature.R) || !validScalar(request.Signature.S) {
		return false
	}
	order := request.Action.Orders[0]
	return order.Asset >= 110_000 && order.Asset < 100_000_000 && order.Type.Limit.TIF == "Ioc" &&
		order.CLOID == "" && positive(order.Size) && positive(order.Price)
}

func validScalar(value string) bool {
	return signatureScalar.MatchString(value) && strings.Trim(value[2:], "0") != ""
}
