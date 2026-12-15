package jupiter

import (
	"bytes"
	"encoding/binary"

	"tradingbot/venue-quotes/internal/solana_balance"
)

// BuildVenue selects one supported, independently verified Metis CPI leg.
// The empty value preserves existing Raydium policy documents.
type BuildVenue string

const (
	OrcaWhirlpoolVenue BuildVenue = "orca_whirlpool"
	FluxBeamVenue      BuildVenue = "fluxbeam"
)

type BuildRoute struct {
	Pool        string
	Venue       BuildVenue
	MaxAccounts uint8
}

func (venue BuildVenue) Supported() bool {
	return venue.Label() != ""
}

func (venue BuildVenue) Label() string {
	switch venue {
	case "":
		return "Raydium CLMM"
	case OrcaWhirlpoolVenue:
		return "Whirlpool"
	case FluxBeamVenue:
		return "FluxBeam"
	default:
		return ""
	}
}

// MatchExactInRouteV2 checks both economic arguments and the full Borsh plan.
// Whirlpool's return value is the encoded A-to-B direction. Account roles
// and the expected direction are checked by the independent verifier.
func MatchExactInRouteV2(data []byte, venue BuildVenue, input, output uint64, slippage uint16) (bool, bool) {
	// Jupiter's RouteV2 discriminator and one full-size step from slot 0 to 1.
	if len(data) < 35 || !bytes.Equal(data[:8], []byte{187, 100, 250, 204, 49, 196, 175, 20}) ||
		binary.LittleEndian.Uint64(data[8:16]) != input || binary.LittleEndian.Uint64(data[16:24]) != output ||
		binary.LittleEndian.Uint16(data[24:26]) != slippage || !bytes.Equal(data[26:34], []byte{0, 0, 0, 0, 1, 0, 0, 0}) {
		return false, false
	}
	switch venue {
	case "":
		return false, bytes.Equal(data[34:], []byte{40, 0x10, 0x27, 0, 1})
	case FluxBeamVenue:
		return false, bytes.Equal(data[34:], []byte{30, 0x10, 0x27, 0, 1})
	case OrcaWhirlpoolVenue:
		// WhirlpoolSwapV2 { a_to_b, remaining_accounts_info: None }.
		if len(data) == 41 && data[34] == 47 && data[35] <= 1 && bytes.Equal(data[36:], []byte{0, 0x10, 0x27, 0, 1}) {
			return data[35] == 1, true
		}
	}
	return false, false
}

func (venue BuildVenue) poolAccounts() (program string, poolIndex int, writable bool) {
	switch venue {
	case OrcaWhirlpoolVenue:
		return solana_balance.OrcaWhirlpoolProgram, 15, true
	case FluxBeamVenue:
		return solana_balance.FluxBeamProgram, 11, false
	default:
		return solana_balance.RaydiumCLMMProgram, 13, true
	}
}
