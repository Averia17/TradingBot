// Package execution defines the common, live-only order boundary.
package execution

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"regexp"
	"strings"
	"time"
)

const (
	Version    = "1.0"
	OpenShort  = "OPEN_SHORT"
	CloseShort = "CLOSE_SHORT"
)

var (
	ErrInvalid    = errors.New("invalid live short intent")
	amountPattern = regexp.MustCompile(`^(?:0|[1-9][0-9]{0,11})(?:\.[0-9]{1,8})?$`)
	idPattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,95}$`)
	symbolPattern = regexp.MustCompile(`^[A-Z][A-Z0-9.\-]{0,15}$`)
	digestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

type Intent struct {
	Version        string    `json:"schema_version"`
	Mode           string    `json:"execution_mode"`
	ID             string    `json:"id"`
	Venue          string    `json:"venue"`
	Action         string    `json:"action"`
	Symbol         string    `json:"symbol"`
	MarketID       string    `json:"market_id"`
	Quantity       string    `json:"quantity"`
	LimitPriceUSD  string    `json:"limit_price_usd"`
	CollateralUSDC string    `json:"collateral_usdc"`
	Leverage       int       `json:"leverage"`
	ResearchSHA256 string    `json:"research_sha256,omitempty"`
	ExpiresAt      time.Time `json:"expires_at"`
}

func (i Intent) hasWireFields(raw []byte) bool {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return false
	}
	required := []string{"schema_version", "execution_mode", "id", "venue", "action", "symbol",
		"market_id", "quantity", "limit_price_usd", "collateral_usdc", "leverage", "expires_at"}
	if i.Action == OpenShort {
		required = append(required, "research_sha256")
	} else if value, ok := fields["research_sha256"]; ok && string(value) == `""` {
		delete(fields, "research_sha256")
	}
	if len(fields) != len(required) {
		return false
	}
	for _, name := range required {
		if value, ok := fields[name]; !ok || string(value) == "null" {
			return false
		}
	}
	return true
}

func (i Intent) validate(now time.Time) error {
	quantity, price, collateral := Amount(i.Quantity), Amount(i.LimitPriceUSD), Amount(i.CollateralUSDC)
	if i.Version != Version || i.Mode != "live" || !idPattern.MatchString(i.ID) ||
		!idPattern.MatchString(i.Venue) || !idPattern.MatchString(i.MarketID) ||
		!symbolPattern.MatchString(i.Symbol) || quantity == nil || price == nil || collateral == nil ||
		quantity.Sign() <= 0 || price.Sign() <= 0 ||
		!i.ExpiresAt.After(now) || i.ExpiresAt.Sub(now) > 5*time.Minute {
		return ErrInvalid
	}
	switch i.Action {
	case OpenShort:
		if i.Leverage < 1 || i.Leverage > 100 || collateral.Sign() <= 0 || !digestPattern.MatchString(i.ResearchSHA256) {
			return ErrInvalid
		}
	case CloseShort:
		if i.Leverage != 0 || collateral.Sign() != 0 || i.ResearchSHA256 != "" {
			return ErrInvalid
		}
	default:
		return ErrInvalid
	}
	return nil
}

type Prepared struct {
	Intent               Intent    `json:"intent"`
	MessageBase64        string    `json:"message_base64"`
	MessageSHA256        string    `json:"message_sha256"`
	ExpiresAt            time.Time `json:"expires_at"`
	LiquidationPriceUSD  string    `json:"estimated_liquidation_price_usd,omitempty"`
	NetworkFeeLamports   uint64    `json:"network_fee_lamports"`
	BlockhashSlot        uint64    `json:"blockhash_slot,omitempty"`
	LastValidBlockHeight uint64    `json:"last_valid_block_height,omitempty"`
}

type Signed struct {
	Signature string
	SHA256    string
	Payload   []byte
}

type Fill struct {
	ID       string `json:"id"`
	Quantity string `json:"quantity"`
	PriceUSD string `json:"price_usd"`
	FeeUSDC  string `json:"fee_usdc"`
}

type Reconciliation struct {
	Signature           string `json:"signature"`
	Finalized           bool   `json:"finalized"`
	Failed              bool   `json:"failed"`
	Expired             bool   `json:"expired_without_confirmation,omitempty"`
	ObservedBlockHeight uint64 `json:"observed_block_height,omitempty"`
	Fills               []Fill `json:"fills,omitempty"`
}

// Adapter is the sole source of unsigned venue messages and final execution evidence.
type Adapter interface {
	Venue() string
	Scope() string
	Prepare(context.Context, Intent) (Prepared, error)
	VerifySigned(Prepared, string) (Signed, error)
	Recheck(context.Context, Prepared) error
	Broadcast(context.Context, Signed) error
	Reconcile(context.Context, Prepared, string) (Reconciliation, error)
}

func Amount(raw string) *big.Rat {
	if !amountPattern.MatchString(raw) {
		return nil
	}
	value, _ := new(big.Rat).SetString(raw)
	return value
}

func Digest(raw []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

// Decode rejects unrecognized, duplicate and trailing fields at the order boundary.
func Decode(raw []byte, out any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if err := walk(d, 0); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return ErrInvalid
	}
	d = json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return d.Decode(out)
}

func walk(d *json.Decoder, depth int) error {
	if depth > 24 {
		return ErrInvalid
	}
	token, err := d.Token()
	if err != nil {
		return err
	}
	delimiter, nested := token.(json.Delim)
	if !nested {
		return nil
	}
	fields := map[string]bool{}
	for d.More() {
		if delimiter == '{' {
			key, err := d.Token()
			name, ok := key.(string)
			folded := strings.ToLower(name)
			if err != nil || !ok || fields[folded] {
				return ErrInvalid
			}
			fields[folded] = true
		}
		if err := walk(d, depth+1); err != nil {
			return err
		}
	}
	_, err = d.Token()
	return err
}
