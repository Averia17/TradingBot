package jupiter_verify

import (
	"encoding/binary"
	"errors"
	"math"
	"math/bits"

	solana "github.com/solana-foundation/solana-go/v2"
)

const (
	// https://solana.com/developers/docs/core/fees
	protocolMaximumComputeUnits = 1_400_000
	microLamportsPerLamport     = 1_000_000
	// https://github.com/anza-xyz/solana-sdk/blob/master/compute-budget-interface/src/lib.rs
	setComputeUnitLimit = 2
	setComputeUnitPrice = 3
)

type ComputeBudgetCaps struct {
	MaximumUnits                uint32
	MaximumMicroLamportsPerUnit uint64
	MaximumPriorityFeeLamports  uint64
}

type ComputeBudget struct {
	Units                uint32
	MicroLamportsPerUnit uint64
	PriorityFeeLamports  uint64
}

// EvaluateComputeBudget checks the compute prefix of a Jupiter v0 message.
// Other instructions and their accounts still require independent verification.
// The priority fee uses the requested unit limit, irrespective of units consumed.
func EvaluateComputeBudget(message solana.Message, caps ComputeBudgetCaps) (ComputeBudget, error) {
	instructions := message.Instructions
	if message.GetVersion() != solana.MessageVersionV0 || len(instructions) < 3 {
		return ComputeBudget{}, errors.New("expected a v0 Jupiter message with an explicit compute budget")
	}
	staticCount := len(message.AccountKeys)
	if message.IsResolved() {
		staticCount -= message.NumLookups()
	}
	firstReadonly := staticCount - int(message.Header.NumReadonlyUnsignedAccounts)
	if staticCount == 0 || firstReadonly < int(message.Header.NumRequiredSignatures) {
		return ComputeBudget{}, errors.New("invalid static account permissions in Jupiter message")
	}
	for i, instruction := range instructions {
		index := int(instruction.ProgramIDIndex)
		if index < firstReadonly || index >= staticCount {
			return ComputeBudget{}, errors.New("expected a read-only static program account")
		}
		program := message.AccountKeys[index]
		isCompute := program == solana.ComputeBudget
		isJupiter := program == jupiterProgram
		if isCompute != (i < 2) || isJupiter != (i == len(instructions)-1) {
			return ComputeBudget{}, errors.New("unexpected order of compute and Jupiter instructions")
		}
	}
	limit, price := instructions[0], instructions[1]
	if len(limit.Accounts) != 0 || len(limit.Data) != 5 || limit.Data[0] != setComputeUnitLimit ||
		len(price.Accounts) != 0 || len(price.Data) != 9 || price.Data[0] != setComputeUnitPrice {
		return ComputeBudget{}, errors.New("expected only SetComputeUnitLimit followed by SetComputeUnitPrice")
	}
	if limit.ProgramIDIndex != price.ProgramIDIndex {
		return ComputeBudget{}, errors.New("compute instructions must share one program account")
	}
	units := binary.LittleEndian.Uint32(limit.Data[1:])
	microPrice := binary.LittleEndian.Uint64(price.Data[1:])
	if units == 0 || units > protocolMaximumComputeUnits || units > caps.MaximumUnits {
		return ComputeBudget{}, errors.New("compute unit limit outside trusted cap")
	}
	if microPrice > caps.MaximumMicroLamportsPerUnit {
		return ComputeBudget{}, ErrExecutionFeeLimit
	}
	fee, valid := exactPriorityFee(units, microPrice)
	if !valid || fee > caps.MaximumPriorityFeeLamports {
		return ComputeBudget{}, ErrExecutionFeeLimit
	}
	return ComputeBudget{Units: units, MicroLamportsPerUnit: microPrice, PriorityFeeLamports: fee}, nil
}

func exactPriorityFee(units uint32, microPrice uint64) (uint64, bool) {
	high, low := bits.Mul64(uint64(units), microPrice)
	if high >= microLamportsPerLamport {
		return 0, false
	}
	fee, remainder := bits.Div64(high, low, microLamportsPerLamport)
	if remainder != 0 {
		if fee == math.MaxUint64 {
			return 0, false
		}
		fee++
	}
	return fee, true
}
