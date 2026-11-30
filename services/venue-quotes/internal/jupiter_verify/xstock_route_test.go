package jupiter_verify

import (
	"encoding/base64"
	"encoding/binary"
	"math"
	"slices"
	"testing"

	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/venue-quotes/internal/solana_balance"
)

// Solana getTransaction (finalized/base64), slot 475899839. The fixture
// contains only the historical v0 message bytes. The public signature below
// verifies those exact bytes and is never added to a transaction in this test.
// https://explorer.solana.com/tx/3k83Z7fVzp4Hoz69YRcM1QzeBJxu7Nnqtcr823dQ4wfxDAzfZSSWn3XwmBRk1QqMFFRdDNAouTmdKgDGBfcyJakU
const nvdaCLMMHistoricalMessage = "gAEAAwnx5dQn2M6D4dD4xgrV8U3NtgRwRJLUjtE4pPM9ki2J/SDJNGlItYdH7kK8kbph8oR8xbhQex4aaEDx1Uwn" +
	"yVieVqFb2pZJXEORFYIfWJNyeAvE+fhyPFbBdKyUh/hbxNa987mp7ynQW2y5U8FIjBObnhJV/u0esPOndpJmr2wL" +
	"28HZzDJYnGRsJBc3XXiPhQciqJVVS29z5ph+cla1hrYHzoYilbVq/XvUXFe6KZnN/0zTjseG7Dhnc7f4JWqqxbQD" +
	"BkZv5SEXMv/srbpyw5vnvIzlu8X3EmssQ5s6QAAAAAR51VvyMcBu7nTFbs5oFQf9sbLeo/SOUQKxzaJWvBOPtD/6" +
	"J/XX9kp0wJsfKVh53ksJqzbfyd1RSzIap7OM5ejkXOWwwX9EraS7loAqsuKWwif8MioZMd1/uDr6j7CSeAMGAAUC" +
	"xRIBAAYACQPLRQEAAAAAAAccEAAEAwcRBwgHEgATCQQDCg0MDxAOFBELBQECByPlF8uXeuOtKgEAAAAoZAABsJGO" +
	"DAAAAADMpE0IAAAAADIAAAHk+jtYuocUnTCqk2QU5XGBy9cF7LKbHhPa64IwJEFbZAWzuba4vAcPAJzAu74T"
const nvdaCLMMHistoricalSignature = "3k83Z7fVzp4Hoz69YRcM1QzeBJxu7Nnqtcr823dQ4wfxDAzfZSSWn3XwmBRk1QqMFFRdDNAouTmdKgDGBfcyJakU"

func TestNVDAxMessageLayoutPinsLookupAndInstructionRoles(t *testing.T) {
	message, _, _ := nvdaCLMMHistory(t)
	want, err := NVDAxMessageLayoutSHA256(message)
	if err != nil || len(want) != 64 {
		t.Fatalf("hash historical layout: %v", err)
	}
	message.RecentBlockhash = solana.Hash{7}
	message.Instructions[2].Data[16] ^= 1
	if got, err := NVDAxMessageLayoutSHA256(message); err != nil || got != want {
		t.Fatal("fresh blockhash or quote quantity changed the structural profile")
	}
	message.AddressTableLookups[0].WritableIndexes[0]++
	if got, err := NVDAxMessageLayoutSHA256(message); err != nil || got == want {
		t.Fatal("lookup edit did not change the structural profile")
	}
}

func TestNVDAxSigningRequiresStaticOwnerATAs(t *testing.T) {
	message, resolved, _ := nvdaCLMMHistory(t)
	indices := slices.Clone(message.Instructions[2].Accounts)
	policy := RoutePolicy{InstructionAccounts: indices}
	if _, _, err := checkNVDAxCLMMAccounts(message, resolved, policy, "BUY"); err != nil {
		t.Fatalf("historical static wallet ATAs: %v", err)
	}
	inputIndex := indices[2]
	const bitmapIndex = 2
	lookupIndex := uint16(len(message.AccountKeys) + bitmapIndex)
	message.AccountKeys[inputIndex], resolved.Writable[bitmapIndex] = resolved.Writable[bitmapIndex], message.AccountKeys[inputIndex]
	for i, index := range indices {
		switch index {
		case inputIndex:
			indices[i] = lookupIndex
		case lookupIndex:
			indices[i] = inputIndex
		}
	}
	if _, _, err := checkNVDAxCLMMAccounts(message, resolved, policy, "BUY"); err == nil {
		t.Fatal("accepted a wallet ATA in the lookup table")
	}
}

func TestBindSignedIsolatesVerifiedLookupAddresses(t *testing.T) {
	message, resolved, _ := nvdaCLMMHistory(t)
	wallet := solana.NewWallet()
	owner := wallet.PublicKey()
	input, _, err := solana.FindAssociatedTokenAddressWithProgram(owner, nvdaCLMMUSDC, solana.TokenProgramID)
	if err != nil {
		t.Fatal(err)
	}
	output, _, err := solana.FindAssociatedTokenAddressWithProgram(owner, nvdaCLMMMint, solana.Token2022ProgramID)
	if err != nil {
		t.Fatal(err)
	}
	message.AccountKeys[0], message.AccountKeys[4], message.AccountKeys[3] = owner, input, output
	tx := &solana.Transaction{Message: message, Signatures: []solana.Signature{{}}}
	unsigned, err := tx.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	verified := VerifiedSwap{unsigned: unsigned, owner: owner.String(), settlement: solana_balance.SettlementExpectation{
		InputAccount: input.String(), InputMint: nvdaCLMMUSDC.String(), InputDecimals: 6,
		OutputAccount: output.String(), OutputMint: nvdaCLMMMint.String(), OutputDecimals: 8,
		InputAmount: "210670000", MinimumOutputAmount: "138609657", MaximumFeeLamports: "10867",
		LoadedAddresses: &solana_balance.SettlementLoadedAddresses{
			Writable: resolved.Writable.ToBase58(), Readonly: resolved.Readonly.ToBase58(),
		},
	}}
	encoded := signFixture(t, tx, wallet)
	first, err := verified.BindSigned(encoded)
	if err != nil {
		t.Fatal(err)
	}
	first.LoadedAddresses.Writable[0] = solana.SystemProgramID.String()
	first.LoadedAddresses.Readonly[0] = solana.SystemProgramID.String()
	second, err := verified.BindSigned(encoded)
	if err != nil || second.LoadedAddresses == nil || !slices.Equal(second.LoadedAddresses.Writable, resolved.Writable.ToBase58()) ||
		!slices.Equal(second.LoadedAddresses.Readonly, resolved.Readonly.ToBase58()) {
		t.Fatalf("returned lookup slices changed retained verification: %+v (%v)", second.LoadedAddresses, err)
	}
}

func TestInspectNVDAxCLMMRouteHistoricalMessage(t *testing.T) {
	message, resolved, policy := nvdaCLMMHistory(t)
	want := NVDAxCLMMRoute{
		InputAccount: message.AccountKeys[4], OutputAccount: message.AccountKeys[3],
		InputAmount: 210_670_000, QuotedOutputAmount: 139_306_188,
		MinimumOutputAmount: 138_609_657, SlippageBPS: 50,
		ComputeBudget:    ComputeBudget{Units: 70_341, MicroLamportsPerUnit: 83_403, PriorityFeeLamports: 5_867},
		TotalFeeLamports: 10_867,
	}
	got, err := InspectNVDAxCLMMRoute(message, resolved, policy)
	if err != nil || got != want {
		t.Fatalf("historical route: got %+v (%v), want %+v", got, err, want)
	}
}

func TestInspectNVDAxCLMMRouteRejectsChangedAccountsAndLayout(t *testing.T) {
	for _, test := range []struct {
		name string
		edit func(*solana.Message, *solana_balance.LookupTableResolution, *NVDAxCLMMPolicy)
	}{
		{"wrong owner", func(_ *solana.Message, _ *solana_balance.LookupTableResolution, p *NVDAxCLMMPolicy) {
			p.Owner = solana.NewWallet().PublicKey()
		}},
		{"wrong output ATA", func(m *solana.Message, _ *solana_balance.LookupTableResolution, _ *NVDAxCLMMPolicy) {
			m.AccountKeys[3] = solana.PublicKey{77}
		}},
		{"wrong wallet account role", func(m *solana.Message, _ *solana_balance.LookupTableResolution, _ *NVDAxCLMMPolicy) {
			m.Instructions[2].Accounts[3] = 4
		}},
		{"wrong read-only program permission", func(m *solana.Message, _ *solana_balance.LookupTableResolution, _ *NVDAxCLMMPolicy) {
			m.Header.NumReadonlyUnsignedAccounts--
		}},
		{"wrong lookup table", func(m *solana.Message, _ *solana_balance.LookupTableResolution, _ *NVDAxCLMMPolicy) {
			m.AddressTableLookups[0].AccountKey = solana.PublicKey{43}
		}},
		{"changed lookup index", func(m *solana.Message, _ *solana_balance.LookupTableResolution, _ *NVDAxCLMMPolicy) {
			m.AddressTableLookups[0].WritableIndexes[0]++
		}},
		{"changed lookup slot", func(_ *solana.Message, l *solana_balance.LookupTableResolution, _ *NVDAxCLMMPolicy) { l.ContextSlot++ }},
		{"changed pool account", func(_ *solana.Message, l *solana_balance.LookupTableResolution, _ *NVDAxCLMMPolicy) {
			l.Writable[0] = solana.PublicKey{47}
		}},
		{"changed token program", func(_ *solana.Message, l *solana_balance.LookupTableResolution, _ *NVDAxCLMMPolicy) {
			l.Readonly[2] = solana.TokenProgramID
		}},
		{"changed attested writability", func(_ *solana.Message, l *solana_balance.LookupTableResolution, _ *NVDAxCLMMPolicy) {
			l.Writable[2], l.Readonly[5] = l.Readonly[5], l.Writable[2]
		}},
		{"different Jupiter profile", func(m *solana.Message, _ *solana_balance.LookupTableResolution, _ *NVDAxCLMMPolicy) {
			copy(m.Instructions[2].Data, []byte{187, 100, 250, 204, 49, 196, 175, 20}) // RouteV2 discriminator
		}},
		{"different CLMM leg variant", func(m *solana.Message, _ *solana_balance.LookupTableResolution, _ *NVDAxCLMMPolicy) {
			m.Instructions[2].Data[12] = 46
		}},
		{"unexpected platform fee", func(m *solana.Message, _ *solana_balance.LookupTableResolution, _ *NVDAxCLMMPolicy) {
			m.Instructions[2].Data[34] = 1
		}},
		{"unexpected fee destination", func(m *solana.Message, _ *solana_balance.LookupTableResolution, _ *NVDAxCLMMPolicy) {
			m.Instructions[2].Accounts[6] = 10
		}},
		{"missing trailing Jupiter account", func(m *solana.Message, _ *solana_balance.LookupTableResolution, _ *NVDAxCLMMPolicy) {
			accounts := m.Instructions[2].Accounts
			m.Instructions[2].Accounts = accounts[:len(accounts)-1]
		}},
		{"extra instruction", func(m *solana.Message, _ *solana_balance.LookupTableResolution, _ *NVDAxCLMMPolicy) {
			m.Instructions = append(m.Instructions, m.Instructions[2])
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			message, resolved, policy := nvdaCLMMHistory(t)
			test.edit(&message, &resolved, &policy)
			if route, err := InspectNVDAxCLMMRoute(message, resolved, policy); err == nil || route != (NVDAxCLMMRoute{}) {
				t.Fatal("changed route returned an observation")
			}
		})
	}
}

func TestInspectNVDAxCLMMRouteRejectsUnsafeTradeTerms(t *testing.T) {
	for _, test := range []struct {
		name string
		edit func(*solana.Message, *NVDAxCLMMPolicy)
	}{
		{"wrong exact input", func(m *solana.Message, _ *NVDAxCLMMPolicy) {
			m.Instructions[2].Data[16]++
		}},
		{"output floor below policy", func(_ *solana.Message, p *NVDAxCLMMPolicy) { p.MinimumOutputAmount++ }},
		{"slippage above cap", func(m *solana.Message, _ *NVDAxCLMMPolicy) {
			binary.LittleEndian.PutUint16(m.Instructions[2].Data[32:34], 51)
		}},
		{"priority fee above cap", func(_ *solana.Message, p *NVDAxCLMMPolicy) { p.ComputeBudgetCaps.MaximumPriorityFeeLamports-- }},
		{"total above cap including base", func(_ *solana.Message, p *NVDAxCLMMPolicy) { p.MaximumTotalFeeLamports-- }},
		{"compute price changed on wire", func(m *solana.Message, _ *NVDAxCLMMPolicy) {
			m.Instructions[1].Data[1]++
		}},
		{"total fee overflow", func(m *solana.Message, p *NVDAxCLMMPolicy) {
			binary.LittleEndian.PutUint32(m.Instructions[0].Data[1:], 1_000_000)
			binary.LittleEndian.PutUint64(m.Instructions[1].Data[1:], math.MaxUint64)
			p.ComputeBudgetCaps = ComputeBudgetCaps{
				MaximumUnits: 1_000_000, MaximumMicroLamportsPerUnit: math.MaxUint64, MaximumPriorityFeeLamports: math.MaxUint64,
			}
			p.MaximumTotalFeeLamports = math.MaxUint64
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			message, resolved, policy := nvdaCLMMHistory(t)
			test.edit(&message, &policy)
			if route, err := InspectNVDAxCLMMRoute(message, resolved, policy); err == nil || route != (NVDAxCLMMRoute{}) {
				t.Fatal("unsafe trade terms returned an observation")
			}
		})
	}
}

func nvdaCLMMHistory(t *testing.T) (solana.Message, solana_balance.LookupTableResolution, NVDAxCLMMPolicy) {
	t.Helper()
	var message solana.Message
	if err := message.UnmarshalBase64(nvdaCLMMHistoricalMessage); err != nil {
		t.Fatal(err)
	}
	wire, err := base64.StdEncoding.Strict().DecodeString(nvdaCLMMHistoricalMessage)
	if err != nil {
		t.Fatal(err)
	}
	signature, err := solana.SignatureFromBase58(nvdaCLMMHistoricalSignature)
	if err != nil || !signature.Verify(message.AccountKeys[0], wire) {
		t.Fatal("unsigned replay bytes do not match the finalized transaction signature")
	}
	// Historical getTransaction meta.loadedAddresses in runtime order. These
	// expected evidence values are independent of the inspector's pins.
	lookup := solana_balance.LookupTableResolution{
		ContextSlot: 475899839,
		Writable: solana.PublicKeySlice{
			solana.MustPublicKeyFromBase58("49iMatQtoyabsYAQc8GafVq6aeBFVDxSRH44oiatyyw6"),
			solana.MustPublicKeyFromBase58("4JEtq7NraU9U5URcCKSv6sWRRgDSuSnUjYDqpSJSWohY"),
			solana.MustPublicKeyFromBase58("4iGbEJNTpdZAUAF8N23w4zXBe1wsq3V3sjRXzMv5EkF6"),
			solana.MustPublicKeyFromBase58("BhVGr6ZSa3kDc2d1XHXHTfoGQos8RbeDTjJfBaXMoLQH"),
			solana.MustPublicKeyFromBase58("DyKsypuzQvhi37K8UvjCMBC43h4HtW4r6jhWoqHyrSSe"),
		},
		Readonly: solana.PublicKeySlice{
			solana.MustPublicKeyFromBase58("MemoSq4gqABAXKb96qnH8TysNcWxMyWCqXgDLGmfcHr"),
			solana.MustPublicKeyFromBase58("TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA"),
			solana.MustPublicKeyFromBase58("TokenzQdBNbLqP5VEhdkAS6EPFLC1PHnBqCXEpPxuEb"),
			solana.MustPublicKeyFromBase58("Xsc9qvGR1efVDFGLrVsmkzv3qi45LTBjeUKSPmx9qEh"),
			solana.MustPublicKeyFromBase58("CAMMCzo5YL8w4VFF8KVHrK22GGUsp5VTaW7grrKgrWqK"),
			solana.MustPublicKeyFromBase58("DrdecJVzkaRsf1TQu1g7iFncaokikVTHqpzPjenjRySY"),
			solana.MustPublicKeyFromBase58("EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"),
		},
	}
	policy := NVDAxCLMMPolicy{
		Owner: message.AccountKeys[0], LookupContextSlot: 475899839, InputAmount: 210_670_000,
		MinimumOutputAmount: 138_609_657, MaximumSlippageBPS: 50, MaximumTotalFeeLamports: 10_867,
		ComputeBudgetCaps: ComputeBudgetCaps{
			MaximumUnits: 70_341, MaximumMicroLamportsPerUnit: 83_403, MaximumPriorityFeeLamports: 5_867,
		},
	}
	return message, lookup, policy
}
