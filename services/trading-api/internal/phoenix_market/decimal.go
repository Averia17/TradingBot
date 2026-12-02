package phoenix_market

import (
	"encoding/json"
	"errors"
	"math/big"
	"regexp"
	"strconv"
	"strings"
)

var decimalPattern = regexp.MustCompile(`^-?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]{1,2})?$`)

type decimalText struct{ value *big.Rat }

func (d *decimalText) UnmarshalJSON(raw []byte) error {
	const maxScale = 24
	value, err := scalar(raw)
	if err != nil || !decimalPattern.MatchString(value) {
		return errors.New("invalid Phoenix decimal")
	}
	rat, ok := new(big.Rat).SetString(value)
	if !ok {
		return errors.New("invalid Phoenix decimal")
	}
	serialized := formatDecimal(rat, maxScale)
	exact, ok := new(big.Rat).SetString(serialized)
	if !ok || exact.Cmp(rat) != 0 || len(serialized) > 48 {
		return errors.New("Phoenix decimal exceeds exact scale or range")
	}
	d.value = rat
	return nil
}

func (d decimalText) positive() bool { return d.value != nil && d.value.Sign() > 0 }

func (d decimalText) nonnegative() bool { return d.value != nil && d.value.Sign() >= 0 }

func (d decimalText) String() string { return formatDecimal(d.value, 24) }

func formatDecimal(value *big.Rat, scale int) string {
	return strings.TrimRight(strings.TrimRight(value.FloatString(scale), "0"), ".")
}

type uintText uint64

func (u *uintText) UnmarshalJSON(raw []byte) error {
	value, err := scalar(raw)
	if err != nil {
		return err
	}
	digits, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		return errors.New("invalid Phoenix unsigned integer")
	}
	*u = uintText(digits)
	return nil
}

func scalar(raw []byte) (string, error) {
	if len(raw) == 0 || len(raw) > 64 {
		return "", errors.New("invalid Phoenix numeric value length")
	}
	if raw[0] != '"' {
		return string(raw), nil
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", errors.New("invalid Phoenix numeric string")
	}
	return value, nil
}
