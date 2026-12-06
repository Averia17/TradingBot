package jupiter_verify

import (
	"context"
	"encoding/base64"
	"errors"
	"math"
	"strconv"
	"time"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/quotes"
)

// SigningPreflight reads the fee and blockhash validity independently of Jupiter.
type SigningPreflight interface {
	FeeForMessage(context.Context, string) (uint64, error)
	CheckSubmission(context.Context, string, uint64) error
}

// VerifyForSigning checks the candidate and queries the chain before releasing
// the verified message to the signer. The route policy must already be trusted.
func VerifyForSigning(ctx context.Context, checker SigningPreflight, prepared jupiter.PreparedSwap, policy RoutePolicy) (VerifiedSwap, error) {
	if prepared.SlippageBPS > jupiter.LiveSlippageLimitBPS {
		return VerifiedSwap{}, errors.New("Jupiter swap exceeds the live slippage limit")
	}
	if checker == nil {
		return VerifiedSwap{}, errors.New("Jupiter signing preflight is required")
	}
	now := time.Now().UTC()
	var verified VerifiedSwap
	var err error
	if policy.NVDAxCLMM != nil {
		chain, supported := checker.(xStockSigningChain)
		if !supported {
			return VerifiedSwap{}, errors.New("xStock signing requires lookup-table and Token-2022 state reads")
		}
		verified, err = verifyXStockForSigning(ctx, chain, prepared, policy, now)
	} else {
		verified, err = Verify(prepared, policy, now)
	}
	if err != nil {
		return VerifiedSwap{}, err
	}
	tx, err := verified.UnsignedTransaction()
	if err != nil {
		return VerifiedSwap{}, err
	}
	message, err := tx.Message.MarshalBinary()
	if err != nil {
		return VerifiedSwap{}, err
	}
	actualFee, err := checker.FeeForMessage(ctx, base64.StdEncoding.EncodeToString(message))
	if err != nil {
		return VerifiedSwap{}, err
	}
	expectedFee, _ := quotes.PositiveAmount(prepared.SignatureFeeLamports)
	priority, err := strconv.ParseUint(prepared.PriorityFeeLamports, 10, 64)
	if err != nil || math.MaxUint64-expectedFee < priority {
		return VerifiedSwap{}, errors.New("invalid Jupiter total fee")
	}
	expectedFee += priority
	if actualFee != expectedFee {
		return VerifiedSwap{}, errors.New("Jupiter fee disagrees with the Solana message fee")
	}
	height, _ := quotes.PositiveAmount(prepared.LastValidBlockHeight)
	if err := checker.CheckSubmission(ctx, tx.Message.RecentBlockhash.String(), height); err != nil {
		return VerifiedSwap{}, err
	}
	now = time.Now().UTC()
	if !now.Before(policy.ExpiresAt) ||
		(prepared.ProviderExpiresAt != nil && !now.Before(*prepared.ProviderExpiresAt)) {
		return VerifiedSwap{}, errors.New("Jupiter candidate or policy expired during preflight")
	}
	return verified, nil
}
