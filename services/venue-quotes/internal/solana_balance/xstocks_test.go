package solana_balance

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"reflect"
	"testing"

	solana "github.com/solana-foundation/solana-go/v2"
)

// Captured from Solana's public mainnet RPC getMultipleAccounts at finalized
// slot 475907287. All data are public mint and Clock sysvar bytes.
const (
	xStockMintFixtureSlot = 475907287
	xStockMintFixtureUnix = 1796072834
	xStockNVDAFixture     = "AQAAAGVqQkIv6okUBqQZ0dHeCPQqhHlBtaGulevOYZrDFyk00gNgBxswAAAIAQEAAAD/3+wbzSzTg5PITaoIyRzA041nf/jQq3tdAz8A9zLMMAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAARIAQABD+fHuLje4B+pFy3TmAJcivsAJKWAm5ORVi0NeJKXpxgfopQ4UD9pXkfRWapV/064/hz5qNGb/wT15EZ36mrUKDAAgAEP58e4uN7gH6kXLdOYAlyK+wAkpYCbk5FWLQ14kpenGBgABAAEZADgABm9ZIlHMR3R4JaWa0UIupDVz9SjaXe4q94ErMU+ZReM/9BuswgPwPwj6oWoAAAAAqf6J1fcG8D8aACEA/9/sG80s04OTyE2qCMkcwNONZ3/40Kt7XQM/APcyzDAABABBAEP58e4uN7gH6kXLdOYAlyK+wAkpYCbk5FWLQ14kpenGAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAADgBAAEP58e4uN7gH6kXLdOYAlyK+wAkpYCbk5FWLQ14kpenGAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAATAKYAQ/nx7i43uAfqRct05gCXIr7ACSlgJuTkVYtDXiSl6cYH6KUOFA/aV5H0VmqVf9OuP4c+ajRm/8E9eRGd+pq1Cg0AAABOVklESUEgeFN0b2NrBQAAAE5WREF4RAAAAGh0dHBzOi8veHN0b2Nrcy1tZXRhZGF0YS5iYWNrZWQuZmkvdG9rZW5zL1NvbGFuYS9OVkRBeC9tZXRhZGF0YS5qc29uAAAAAA=="
	xStockTSLAFixture     = "AQAAAGVqQkIv6okUBqQZ0dHeCPQqhHlBtaGulevOYZrDFyk09ESvjuIUAAAIAQEAAAD/3+wbzSzTg5PITaoIyRzA041nf/jQq3tdAz8A9zLMMAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAARIAQABD+fHuLje4B+pFy3TmAJcivsAJKWAm5ORVi0NeJKXpxgfoNYJBH+oUgvCZS4CqUSqXyU8l3yg77Fpno4H8hitKDAAgAEP58e4uN7gH6kXLdOYAlyK+wAkpYCbk5FWLQ14kpenGBgABAAEZADgABm9ZIlHMR3R4JaWa0UIupDVz9SjaXe4q94ErMU+ZReMAAAAAAADwPwAAAAAAAAAAAAAAAAAA8D8aACEA/9/sG80s04OTyE2qCMkcwNONZ3/40Kt7XQM/APcyzDAABABBAEP58e4uN7gH6kXLdOYAlyK+wAkpYCbk5FWLQ14kpenGAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAADgBAAEP58e4uN7gH6kXLdOYAlyK+wAkpYCbk5FWLQ14kpenGAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAATAKUAQ/nx7i43uAfqRct05gCXIr7ACSlgJuTkVYtDXiSl6cYH6DWCQR/qFILwmUuAqlEql8lPJd8oO+xaZ6OB/IYrSgwAAABUZXNsYSB4U3RvY2sFAAAAVFNMQXhEAAAAaHR0cHM6Ly94c3RvY2tzLW1ldGFkYXRhLmJhY2tlZC5maS90b2tlbnMvU29sYW5hL1RTTEF4L21ldGFkYXRhLmpzb24AAAAA"
	xStockClockFixture    = "18RdHAAAAAAy/wxrAAAAAE0EAAAAAAAATgQAAAAAAACC5Q1rAAAAAA=="
)

func TestReadsPublicXStockMintFixtureAndNormalizesExactUnits(t *testing.T) {
	for _, test := range []struct {
		mint, symbol, fixture, supply, effective string
	}{
		{XStockNVDAMint, "NVDAx", xStockNVDAFixture, "52892645983186", "1.0017011968010740563528315760777331888675689697265625"},
		{XStockTSLAMint, "TSLAx", xStockTSLAFixture, "22963289015540", "1"},
	} {
		t.Run(test.symbol, func(t *testing.T) {
			client := xStockFixtureClient(t, test.mint, test.fixture, xStockClockFixture, token2022Program)
			got, err := client.XStockMint(t.Context(), test.mint)
			if err != nil {
				t.Fatal(err)
			}
			if got.Symbol != test.symbol || got.Mint != test.mint || got.TokenProgram != token2022Program ||
				got.Decimals != 8 || got.SupplyRaw != test.supply || got.ContextSlot != xStockMintFixtureSlot ||
				got.ChainUnixTimestamp != xStockMintFixtureUnix || got.ObservedAt.IsZero() || len(got.MintDataSHA256) != 64 ||
				got.Scale.EffectiveMultiplier != test.effective || len(got.Extensions) != 8 {
				t.Fatalf("unexpected mint observation: %+v", got)
			}
			if got.Permissions.Paused || got.Permissions.TransferHookProgram != nil ||
				got.Permissions.PermanentDelegate == nil || got.Permissions.FreezeAuthority == nil ||
				got.Permissions.TransferHookAuthority == nil || got.Permissions.ConfidentialTransferAutoApprove ||
				got.Permissions.DefaultAccountState != "initialized" {
				t.Fatalf("unexpected issuer permissions: %+v", got.Permissions)
			}
			if amount, err := got.NormalizeAmount("100000000"); err != nil || amount != test.effective {
				t.Fatalf("one unscaled token normalized to %q / %v", amount, err)
			}
			for _, invalid := range []string{"01", "-1", "1.5", "18446744073709551616"} {
				if _, err := got.NormalizeAmount(invalid); err == nil {
					t.Fatalf("accepted noncanonical raw amount %q", invalid)
				}
			}
			if test.symbol == "TSLAx" {
				if amount, err := got.NormalizeAmount("18446744073709551615"); err != nil || amount != "184467440737.09551615" {
					t.Fatalf("uint64 raw amount lost digits: %q / %v", amount, err)
				}
			}
		})
	}
}

func TestXStockMintUsesChainTimeAndReportsTransferRestrictions(t *testing.T) {
	for _, test := range []struct {
		time int64
		want string
	}{{xStockMintFixtureUnix - 1, "2"}, {xStockMintFixtureUnix, "3"}} {
		mint := xStockFixtureBytes(t, xStockTSLAFixture)
		scale := xStockTestExtension(t, mint, xStockScaledUIExtension)
		binary.LittleEndian.PutUint64(scale[32:], math.Float64bits(2))
		binary.LittleEndian.PutUint64(scale[40:], xStockMintFixtureUnix)
		binary.LittleEndian.PutUint64(scale[48:], math.Float64bits(3))
		xStockTestExtension(t, mint, xStockPausableExtension)[32] = 1
		hook := xStockTestExtension(t, mint, xStockTransferHookExtension)
		copy(hook[32:], solana.TokenProgramID.Bytes())
		clock := xStockFixtureBytes(t, xStockClockFixture)
		binary.LittleEndian.PutUint64(clock[32:], uint64(test.time))
		client := xStockFixtureClient(t, XStockTSLAMint, base64.StdEncoding.EncodeToString(mint), base64.StdEncoding.EncodeToString(clock), token2022Program)
		got, err := client.XStockMint(t.Context(), XStockTSLAMint)
		if err != nil || got.Scale.EffectiveMultiplier != test.want || !got.Permissions.Paused ||
			got.Permissions.TransferHookProgram == nil || *got.Permissions.TransferHookProgram != tokenProgram {
			t.Fatalf("mutated fixture did not report known restrictions/chain effective scale: %+v / %v", got, err)
		}
	}
}

func TestXStockMintRefusesUntrustedIdentityOrIncompleteEvidence(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*[]byte, *[]byte, *string)
		want   error
	}{
		{"wrong token program", func(_ *[]byte, _ *[]byte, program *string) { *program = tokenProgram }, ErrUnavailable},
		{"wrong official mint", func(mint *[]byte, _ *[]byte, _ *string) { *mint = xStockFixtureBytes(t, xStockNVDAFixture) }, ErrUnsupportedXStockState},
		{"wrong decimals", func(mint *[]byte, _ *[]byte, _ *string) { (*mint)[44] = 9 }, ErrUnsupportedXStockState},
		{"noncanonical mint option", func(mint *[]byte, _ *[]byte, _ *string) { (*mint)[0] = 2 }, ErrUnavailable},
		{"invalid padding", func(mint *[]byte, _ *[]byte, _ *string) { (*mint)[82] = 1 }, ErrUnavailable},
		{"unknown mint extension", func(mint *[]byte, _ *[]byte, _ *string) { *mint = append(*mint, 99, 0, 0, 0) }, ErrUnsupportedXStockState},
		{"unrecognized extension hidden by padding", func(mint *[]byte, _ *[]byte, _ *string) { *mint = append(*mint, 0, 0, 99, 0) }, ErrUnavailable},
		{"duplicate extension", func(mint *[]byte, _ *[]byte, _ *string) { *mint = append(*mint, (*mint)[166:234]...) }, ErrUnavailable},
		{"truncated extension", func(mint *[]byte, _ *[]byte, _ *string) { *mint = (*mint)[:len(*mint)-1] }, ErrUnavailable},
		{"nonfinite multiplier", func(mint *[]byte, _ *[]byte, _ *string) {
			scale := xStockTestExtension(t, *mint, xStockScaledUIExtension)
			binary.LittleEndian.PutUint64(scale[48:], math.Float64bits(math.Inf(1)))
		}, ErrUnsupportedXStockState},
		{"clock comes from a different slot", func(_ *[]byte, clock *[]byte, _ *string) { (*clock)[0]++ }, ErrUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			mint, clock, program := xStockFixtureBytes(t, xStockTSLAFixture), xStockFixtureBytes(t, xStockClockFixture), token2022Program
			test.change(&mint, &clock, &program)
			client := xStockFixtureClient(t, XStockTSLAMint, base64.StdEncoding.EncodeToString(mint), base64.StdEncoding.EncodeToString(clock), program)
			got, err := client.XStockMint(t.Context(), XStockTSLAMint)
			if !errors.Is(err, test.want) || !reflect.DeepEqual(got, XStockMintObservation{}) {
				t.Fatalf("invalid data produced %+v / %v, want %v", got, err, test.want)
			}
		})
	}
	client := fixtureClient(t, 0, func(http.ResponseWriter, *http.Request) {
		t.Error("unrecognized mint reached RPC")
	})
	if _, err := client.XStockMint(t.Context(), "NVDAx"); !errors.Is(err, ErrUnsupportedXStockMint) {
		t.Fatalf("unsupported mint returned %v", err)
	}
}

func xStockFixtureClient(t *testing.T, mint, mintData, clockData, mintOwner string) *Client {
	t.Helper()
	return transactionClient(t, func(method string, params []json.RawMessage) string {
		if method != "getMultipleAccounts" || len(params) != 2 ||
			string(params[0]) != "[\""+mint+"\",\""+solana.SysVarClockPubkey.String()+"\"]" ||
			string(params[1]) != `{"commitment":"finalized","encoding":"base64"}` {
			t.Errorf("unexpected mint RPC request: %s %s", method, params)
			return `null`
		}
		entry := func(data, owner string) map[string]any {
			return map[string]any{
				"data": []string{data, "base64"}, "owner": owner, "executable": false,
				"space": len(xStockFixtureBytes(t, data)), "lamports": 1,
			}
		}
		response, err := json.Marshal(map[string]any{
			"context": map[string]uint64{"slot": xStockMintFixtureSlot},
			"value":   []any{entry(mintData, mintOwner), entry(clockData, solana.SysVarPubkey.String())},
		})
		if err != nil {
			t.Error(err)
		}
		return string(response)
	})
}

func xStockFixtureBytes(t *testing.T, data string) []byte {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func xStockTestExtension(t *testing.T, data []byte, kind uint16) []byte {
	t.Helper()
	extensions, err := xStockMintExtensions(data[xStockMintTLVOffset:])
	if err != nil {
		t.Fatal(err)
	}
	found, ok := extensions[kind]
	if !ok {
		t.Fatalf("missing test extension %d", kind)
	}
	return found
}
