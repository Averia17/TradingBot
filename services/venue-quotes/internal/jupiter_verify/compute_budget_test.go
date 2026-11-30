package jupiter_verify

import (
	"encoding/binary"
	"encoding/hex"
	"math"
	"testing"

	solana "github.com/solana-foundation/solana-go/v2"
)

func TestEvaluateComputeBudgetHistoricalSwaps(t *testing.T) {
	tests := []struct {
		name               string
		limitHex, priceHex string
		addsDestinationATA bool
		want               ComputeBudget
	}{
		// Finalized v0 transaction, slot 475899839. meta.fee=10867 (one signature).
		// https://explorer.solana.com/tx/3k83Z7fVzp4Hoz69YRcM1QzeBJxu7Nnqtcr823dQ4wfxDAzfZSSWn3XwmBRk1QqMFFRdDNAouTmdKgDGBfcyJakU
		{"NVDAx Raydium CLMM", "02c5120100", "03cb45010000000000", false, ComputeBudget{70_341, 83_403, 5_867}},
		// Finalized v0 transaction, slot 425365990. meta.fee=6418 (one signature).
		// https://explorer.solana.com/tx/4cBbdV35geri7nj5DhzEsr2BxNmpDjDjkXosMHdpF4KFMAUDuMnSgMu63XzVHXmE2khQi8ZU512nJbJZDVU3oavk
		{"TSLAx Orca Whirlpool", "02f5690100", "03c73b000000000000", true, ComputeBudget{92_661, 15_303, 1_418}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			limit, err := hex.DecodeString(test.limitHex)
			if err != nil {
				t.Fatal(err)
			}
			price, err := hex.DecodeString(test.priceHex)
			if err != nil {
				t.Fatal(err)
			}
			message := budgetMessage(0, 0)
			message.Instructions[0].Data, message.Instructions[1].Data = limit, price
			if test.addsDestinationATA {
				route := message.Instructions[2]
				message.Instructions[2] = solana.CompiledInstruction{
					ProgramIDIndex: 3, Accounts: []uint16{0, 0}, Data: []byte{1},
				}
				message.Instructions = append(message.Instructions, route)
			}
			got, err := EvaluateComputeBudget(message, ComputeBudgetCaps{
				MaximumUnits: 100_000, MaximumMicroLamportsPerUnit: 100_000, MaximumPriorityFeeLamports: 6_000,
			})
			if err != nil || got != test.want {
				t.Fatalf("got %+v (%v), want %+v", got, err, test.want)
			}
		})
	}
}

func TestEvaluateComputeBudgetRejectsOtherInstructionsCapsAndInvalidAccounts(t *testing.T) {
	tests := []struct {
		name   string
		change func(*solana.Message, *ComputeBudgetCaps)
	}{
		{"limit below requested", func(_ *solana.Message, caps *ComputeBudgetCaps) { caps.MaximumUnits-- }},
		{"price below requested", func(_ *solana.Message, caps *ComputeBudgetCaps) { caps.MaximumMicroLamportsPerUnit-- }},
		{"fee cap below rounded amount", func(_ *solana.Message, caps *ComputeBudgetCaps) { caps.MaximumPriorityFeeLamports-- }},
		{"zero compute unit limit", func(m *solana.Message, _ *ComputeBudgetCaps) { clear(m.Instructions[0].Data[1:]) }},
		{"over Solana protocol maximum", func(m *solana.Message, caps *ComputeBudgetCaps) {
			caps.MaximumUnits = protocolMaximumComputeUnits + 1
			binary.LittleEndian.PutUint32(m.Instructions[0].Data[1:], caps.MaximumUnits)
		}},
		{"wrong instruction order", func(m *solana.Message, _ *ComputeBudgetCaps) {
			m.Instructions[0], m.Instructions[1] = m.Instructions[1], m.Instructions[0]
		}},
		{"extra compute instruction", func(m *solana.Message, _ *ComputeBudgetCaps) {
			route := m.Instructions[2]
			m.Instructions[2] = m.Instructions[1]
			m.Instructions = append(m.Instructions, route)
		}},
		{"unknown compute instruction", func(m *solana.Message, _ *ComputeBudgetCaps) { m.Instructions[0].Data[0] = 4 }},
		{"compute instruction with account", func(m *solana.Message, _ *ComputeBudgetCaps) {
			m.Instructions[1].Accounts = []uint16{0}
		}},
		{"trailing compute bytes", func(m *solana.Message, _ *ComputeBudgetCaps) {
			m.Instructions[1].Data = append(m.Instructions[1].Data, 0)
		}},
		{"missing compute price", func(m *solana.Message, _ *ComputeBudgetCaps) { m.Instructions = m.Instructions[1:] }},
		{"wrong compute program", func(m *solana.Message, _ *ComputeBudgetCaps) { m.Instructions[0].ProgramIDIndex = 3 }},
		{"nonexistent compute program", func(m *solana.Message, _ *ComputeBudgetCaps) { m.Instructions[1].ProgramIDIndex = 4 }},
		{"writable compute program", func(m *solana.Message, _ *ComputeBudgetCaps) { m.Header.NumReadonlyUnsignedAccounts-- }},
		{"different compute program index", func(m *solana.Message, _ *ComputeBudgetCaps) {
			m.AccountKeys[3] = solana.ComputeBudget
			m.Instructions[1].ProgramIDIndex = 3
		}},
		{"no Jupiter route", func(m *solana.Message, _ *ComputeBudgetCaps) { m.Instructions[2].ProgramIDIndex = 3 }},
		{"unsupported version", func(m *solana.Message, _ *ComputeBudgetCaps) { m.SetVersion(solana.MessageVersionLegacy) }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			message := budgetMessage(500_000, 3)
			caps := ComputeBudgetCaps{MaximumUnits: 500_000, MaximumMicroLamportsPerUnit: 3, MaximumPriorityFeeLamports: 2}
			test.change(&message, &caps)
			if _, err := EvaluateComputeBudget(message, caps); err == nil {
				t.Fatal("invalid budget was accepted")
			}
		})
	}
}

func TestEvaluateComputeBudgetExactCeilingAndOverflow(t *testing.T) {
	caps := ComputeBudgetCaps{MaximumUnits: protocolMaximumComputeUnits, MaximumMicroLamportsPerUnit: math.MaxUint64, MaximumPriorityFeeLamports: math.MaxUint64}
	for _, test := range []struct {
		units uint32
		price uint64
		fee   uint64
		valid bool
	}{
		{1, 0, 0, true},
		{1, 1, 1, true},
		{500_000, 3, 2, true},
		{1_000_000, math.MaxUint64, math.MaxUint64, true},
		{1_000_001, math.MaxUint64, 0, false},
		{1_000_001, 18_446_725_626_983_924_632, 0, false}, // floor fits; rounding up overflows
	} {
		got, err := EvaluateComputeBudget(budgetMessage(test.units, test.price), caps)
		if (err == nil) != test.valid || got.PriorityFeeLamports != test.fee {
			t.Fatalf("units=%d price=%d got=%+v err=%v, want fee=%d valid=%t", test.units, test.price, got, err, test.fee, test.valid)
		}
	}
}

func TestEvaluateComputeBudgetNeverUsesAnALTForAProgramID(t *testing.T) {
	message := budgetMessage(100_000, 10)
	message.AddressTableLookups = solana.MessageAddressTableLookupSlice{
		{AccountKey: solana.PublicKey{7}, ReadonlyIndexes: []uint8{0}},
	}
	caps := ComputeBudgetCaps{MaximumUnits: 100_000, MaximumMicroLamportsPerUnit: 10, MaximumPriorityFeeLamports: 1}
	message.Instructions[0].ProgramIDIndex = 4
	if _, err := EvaluateComputeBudget(message, caps); err == nil {
		t.Fatal("compute instruction used an unresolved ALT program index")
	}
	if err := message.ResolveLookupsWith(nil, solana.PublicKeySlice{solana.ComputeBudget}); err != nil {
		t.Fatal(err)
	}
	if _, err := EvaluateComputeBudget(message, caps); err == nil {
		t.Fatal("compute instruction used a resolved ALT program index")
	}
	message.Instructions[0].ProgramIDIndex = 1
	if _, err := EvaluateComputeBudget(message, caps); err != nil {
		t.Fatalf("static program was rejected in a message with an ALT: %v", err)
	}
}

func budgetMessage(units uint32, price uint64) solana.Message {
	message := solana.Message{
		Header: solana.MessageHeader{NumRequiredSignatures: 1, NumReadonlyUnsignedAccounts: 3},
		AccountKeys: solana.PublicKeySlice{
			{1}, solana.ComputeBudget, jupiterProgram, solana.SPLAssociatedTokenAccountProgramID,
		},
		Instructions: []solana.CompiledInstruction{
			{ProgramIDIndex: 1, Data: binary.LittleEndian.AppendUint32([]byte{setComputeUnitLimit}, units)},
			{ProgramIDIndex: 1, Data: binary.LittleEndian.AppendUint64([]byte{setComputeUnitPrice}, price)},
			{ProgramIDIndex: 2},
		},
	}
	message.SetVersion(solana.MessageVersionV0)
	return message
}
