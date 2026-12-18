package tests

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"
	computebudget "github.com/solana-foundation/solana-go/v2/programs/compute-budget"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/jupiter_signing"
	"tradingbot/venue-quotes/internal/jupiter_verify"
	"tradingbot/venue-quotes/internal/solana_balance"
)

const orcaFixtureMint = "XsAsZLF4MmsvS1sDxRMrUz7REjHfwbC9UAMXSRBqgEB"

func TestOrcaWhirlpoolEmptyTickMustBelongToSwapSequence(t *testing.T) {
	program := key(solana_balance.OrcaWhirlpoolProgram)
	config, mintA, mintB := solana.PublicKey{68}, key(orcaFixtureMint), key(usdcMint)
	feeSeed := []byte{8, 4}
	pool, bump, err := solana.FindProgramAddress([][]byte{[]byte("whirlpool"), config[:], mintA[:], mintB[:], feeSeed}, program)
	if err != nil {
		t.Fatal(err)
	}
	data := make([]byte, 653)
	discriminator := sha256.Sum256([]byte("account:Whirlpool"))
	copy(data[:8], discriminator[:8])
	copy(data[8:40], config[:])
	data[40], data[41] = bump, 8
	copy(data[43:45], feeSeed)
	copy(data[101:133], mintA[:])
	copy(data[181:213], mintB[:])
	data[133], data[213] = 63, 64
	for _, tc := range []struct {
		name, start string
		ok          bool
	}{{"next_tick", "704", true}, {"opposite_direction", "-704", false}} {
		t.Run(tc.name, func(t *testing.T) {
			tick, _, err := solana.FindProgramAddress([][]byte{[]byte("tick_array"), pool[:], []byte(tc.start)}, program)
			if err != nil {
				t.Fatal(err)
			}
			rpc := mockRPC(t, func(_ *http.Request, method string, params []json.RawMessage) string {
				if method != "getMultipleAccounts" || len(params) != 2 || string(params[0]) != fmt.Sprintf(`[%q,%q]`, pool.String(), tick.String()) {
					t.Errorf("unexpected Whirlpool read: %s %s", method, params)
					return ""
				}
				return fmt.Sprintf(`{"context":{"slot":40},"value":[{"data":[%q,"base64"],"owner":%q,"lamports":1,"executable":false},null]}`,
					base64.StdEncoding.EncodeToString(data), program.String())
			})
			chain, err := solana_balance.New(rpc.URL, fixtureOwner, 0)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(chain.CloseIdleConnections)
			_, err = chain.OrcaWhirlpool(t.Context(), pool.String(), orcaFixtureMint, [3]solana.PublicKey{tick, tick, tick}, false)
			if (err == nil) != tc.ok {
				t.Fatalf("empty tick acceptance: %v", err)
			}
		})
	}
}

type orcaSigningFixture struct {
	pool solana_balance.OrcaWhirlpool
	alt  solana.PublicKeySlice
	mint *solana_balance.Client
}

func (fixture orcaSigningFixture) ResolveLookupTables(_ context.Context, message solana.Message) (solana_balance.LookupTableResolution, error) {
	lookup := message.AddressTableLookups[0]
	resolved := solana_balance.LookupTableResolution{ContextSlot: 40}
	for _, i := range lookup.WritableIndexes {
		resolved.Writable = append(resolved.Writable, fixture.alt[i])
	}
	for _, i := range lookup.ReadonlyIndexes {
		resolved.Readonly = append(resolved.Readonly, fixture.alt[i])
	}
	return resolved, nil
}

func (fixture orcaSigningFixture) OrcaWhirlpool(_ context.Context, pool, mint string, ticks [3]solana.PublicKey, _ bool) (solana_balance.OrcaWhirlpool, error) {
	if pool != (solana.PublicKey{61}).String() || mint != orcaFixtureMint || ticks != [3]solana.PublicKey{{62}, {62}, {62}} {
		return solana_balance.OrcaWhirlpool{}, errors.New("unexpected test pool identity")
	}
	return fixture.pool, nil
}

func (fixture orcaSigningFixture) XStockTransferPolicy(ctx context.Context, mint string) (solana_balance.XStockTransferPolicy, error) {
	if fixture.mint != nil {
		return fixture.mint.XStockTransferPolicy(ctx, mint)
	}
	return solana_balance.XStockTransferPolicy{MintDataSHA256: strings.Repeat("1", 64),
		TransferConfigHash: strings.Repeat("2", 64),
		Permissions:        solana_balance.XStockMintPermissions{DefaultAccountState: "initialized"}}, nil
}

func (orcaSigningFixture) FeeForMessage(context.Context, string) (uint64, error) { return 5000, nil }
func (orcaSigningFixture) CheckSubmission(context.Context, string, uint64) error { return nil }

func TestOrcaWhirlpoolSigningExactRoute(t *testing.T) {
	for _, tc := range []struct {
		name, side string
		direction  byte
		wrongVault bool
		valid      bool
	}{
		{"buy", "BUY", 0, false, true},
		{"sell", "SELL", 1, false, true},
		{"substituted_vault", "BUY", 0, true, false},
		{"wrong_direction", "SELL", 0, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prepared, fixture := orcaPreparedFixture(t, tc.side, tc.direction, tc.wrongVault)
			draft, err := jupiter_verify.InspectXStockBuildRoute(t.Context(), fixture, prepared,
				jupiter.BuildRoute{Pool: (solana.PublicKey{61}).String(), Venue: jupiter.OrcaWhirlpoolVenue})
			if tc.valid != (err == nil) {
				t.Fatalf("unsigned Whirlpool acceptance = %v", err)
			}
			if tc.valid {
				draft.ExpiresAt = time.Now().Add(time.Minute)
				if _, err := jupiter_verify.VerifyForSigning(t.Context(), fixture, prepared, draft); err != nil {
					t.Fatalf("signing preflight rejected the pinned route: %v", err)
				}
				draft.NVDAxCLMM.Venue = ""
				if _, err := jupiter_verify.VerifyForSigning(t.Context(), fixture, prepared, draft); err == nil {
					t.Fatal("accepted an Orca instruction under a Raydium profile")
				}
			}
		})
	}
}

func TestXStockBuySigningAfterMintSupplyChange(t *testing.T) {
	prepared, fixture := orcaPreparedFixture(t, "BUY", 0, false)
	readMint := func(data []byte) *solana_balance.Client {
		t.Helper()
		rpc := mockRPC(t, func(_ *http.Request, method string, params []json.RawMessage) string {
			if method != "getAccountInfo" || len(params) != 2 || string(params[0]) != fmt.Sprintf("%q", orcaFixtureMint) {
				t.Errorf("unexpected mint read: %s %s", method, params)
				return ""
			}
			return fmt.Sprintf(`{"context":{"slot":40},"value":{"data":[%q,"base64"],"owner":%q,"lamports":1,"executable":false}}`,
				base64.StdEncoding.EncodeToString(data), token2022)
		})
		client, err := solana_balance.New(rpc.URL, fixtureOwner, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(client.CloseIdleConnections)
		return client
	}
	initial := orcaXStockMintData(1_000_000, 1, false)
	fixture.mint = readMint(initial)
	draft, err := jupiter_verify.InspectXStockBuildRoute(t.Context(), fixture, prepared,
		jupiter.BuildRoute{Pool: (solana.PublicKey{61}).String(), Venue: jupiter.OrcaWhirlpoolVenue})
	if err != nil {
		t.Fatal(err)
	}
	draft.ExpiresAt = time.Now().Add(time.Minute)
	fixture.mint = readMint(orcaXStockMintData(2_000_000, 1, false))
	if _, err := jupiter_verify.VerifyForSigning(t.Context(), fixture, prepared, draft); err != nil {
		t.Fatalf("supply change blocked BUY: %v", err)
	}
	for _, changed := range [][]byte{
		orcaXStockMintData(2_000_000, 2, false),
		orcaXStockMintData(2_000_000, 1, true),
	} {
		fixture.mint = readMint(changed)
		if _, err := jupiter_verify.VerifyForSigning(t.Context(), fixture, prepared, draft); !errors.Is(err, jupiter_verify.ErrXStockMintStateChanged) {
			t.Fatalf("changed mint configuration should stop BUY: %v", err)
		}
	}
	originalHash := sha256.Sum256(initial)
	draft.NVDAxCLMM.MintDataHashMode = ""
	draft.NVDAxCLMM.MintDataSHA256 = fmt.Sprintf("%x", originalHash)
	fixture.mint = readMint(initial)
	if _, err := jupiter_verify.VerifyForSigning(t.Context(), fixture, prepared, draft); err != nil {
		t.Fatalf("legacy profile should still verify matching mint bytes: %v", err)
	}
	fixture.mint = readMint(orcaXStockMintData(2_000_000, 1, false))
	if _, err := jupiter_verify.VerifyForSigning(t.Context(), fixture, prepared, draft); !errors.Is(err, jupiter_verify.ErrXStockMintStateChanged) {
		t.Fatalf("legacy profile must reject changed bytes: %v", err)
	}
}

func orcaXStockMintData(supply uint64, scale float64, paused bool) []byte {
	raw := make([]byte, 166)
	binary.LittleEndian.PutUint64(raw[36:44], supply)
	raw[44], raw[45], raw[165] = 8, 1, 1
	extension := func(id uint16, value []byte) {
		raw = binary.LittleEndian.AppendUint16(raw, id)
		raw = binary.LittleEndian.AppendUint16(raw, uint16(len(value)))
		raw = append(raw, value...)
	}
	mint := key(orcaFixtureMint)
	pointer := make([]byte, 64)
	copy(pointer[32:], mint[:])
	metadata := append([]byte{}, pointer...)
	for _, value := range []string{"Fixture", solana_balance.XStockSymbol(orcaFixtureMint), ""} {
		metadata = binary.LittleEndian.AppendUint32(metadata, uint32(len(value)))
		metadata = append(metadata, value...)
	}
	metadata = binary.LittleEndian.AppendUint32(metadata, 0)
	scaled := make([]byte, 56)
	binary.LittleEndian.PutUint64(scaled[32:], math.Float64bits(scale))
	binary.LittleEndian.PutUint64(scaled[48:], math.Float64bits(scale))
	pause := make([]byte, 33)
	if paused {
		pause[32] = 1
	}
	extension(4, make([]byte, 65))
	extension(6, []byte{1})
	extension(12, make([]byte, 32))
	extension(14, make([]byte, 64))
	extension(18, pointer)
	extension(19, metadata)
	extension(25, scaled)
	extension(26, pause)
	return raw
}

func orcaPreparedFixture(t *testing.T, side string, direction byte, wrongVault bool) (jupiter.PreparedSwap, orcaSigningFixture) {
	t.Helper()
	fixture := orcaSigningFixture{pool: solana_balance.OrcaWhirlpool{
		MintA: key(orcaFixtureMint), MintB: key(usdcMint), VaultA: solana.PublicKey{63}, VaultB: solana.PublicKey{64}, Oracle: solana.PublicKey{65},
	}}
	owner := key(fixtureOwner)
	ata := func(mint, program solana.PublicKey) solana.PublicKey {
		address, _, err := solana.FindAssociatedTokenAddressWithProgram(owner, mint, program)
		if err != nil {
			t.Fatal(err)
		}
		return address
	}
	pool := fixture.pool
	poolKey, tick, table := solana.PublicKey{61}, solana.PublicKey{62}, solana.PublicKey{66}
	ataA, ataB := ata(pool.MintA, solana.Token2022ProgramID), ata(pool.MintB, solana.TokenProgramID)
	input, output := ataB, ataA
	inMint, outMint, inProgram, outProgram := pool.MintB, pool.MintA, solana.TokenProgramID, solana.Token2022ProgramID
	if side == "SELL" {
		input, output, inMint, outMint, inProgram, outProgram = output, input, outMint, inMint, outProgram, inProgram
	}
	aggregator := key("JUP6LkbZbjS1jKKwapdHNy74zcZ3tLUZoi5QNyVTaV4")
	vaultA := pool.VaultA
	if wrongVault {
		vaultA = solana.PublicKey{67}
	}
	fixture.alt = solana.PublicKeySlice{inMint, outMint, poolKey, tick, pool.Oracle, vaultA, pool.VaultB}
	read := func(value solana.PublicKey) *solana.AccountMeta { return solana.Meta(value) }
	write := func(value solana.PublicKey) *solana.AccountMeta { return solana.Meta(value).WRITE() }
	metas := solana.AccountMetaSlice{
		solana.Meta(owner).SIGNER(), write(input), write(output), read(inMint), read(outMint), read(inProgram), read(outProgram),
		read(aggregator), read(key("D8cy77BBepLMngZx6ZukaTff5hCt1HrWyKk3Hnd9oitf")), read(aggregator),
		read(key(solana_balance.OrcaWhirlpoolProgram)), read(solana.Token2022ProgramID), read(solana.TokenProgramID), read(solana.MemoProgramID),
		read(owner), write(poolKey), read(pool.MintA), read(pool.MintB), write(ataA), write(vaultA), write(ataB), write(pool.VaultB),
		write(tick), write(tick), write(tick), write(pool.Oracle),
	}
	data := binary.LittleEndian.AppendUint64([]byte{187, 100, 250, 204, 49, 196, 175, 20}, 20_000_000)
	data = binary.LittleEndian.AppendUint64(data, 10_000_000)
	data = append(data, 10, 0, 0, 0, 0, 0, 1, 0, 0, 0, 47, direction, 0, 0x10, 0x27, 0, 1)
	tx, err := solana.NewTransaction([]solana.Instruction{
		computebudget.NewSetComputeUnitLimitInstruction(jupiter.BuildComputeUnitLimit).Build(),
		computebudget.NewSetComputeUnitPriceInstruction(0).Build(), solana.NewInstruction(aggregator, metas, data),
	}, solana.Hash{1}, solana.TransactionPayer(owner), solana.TransactionAddressTables(map[solana.PublicKey]solana.PublicKeySlice{table: fixture.alt}))
	if err != nil {
		t.Fatal(err)
	}
	tx.Signatures = []solana.Signature{{}}
	wire, err := tx.ToBase64()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	return jupiter.PreparedSwap{SchemaVersion: "2", State: "prepared", Network: "solana-mainnet", Owner: owner.String(),
		Side: side, AssetMint: orcaFixtureMint, InputMint: inMint.String(), OutputMint: outMint.String(),
		InAmount: "20000000", OutAmount: "10000000", MinOutAmount: "9990000", RequestedMinOutAmount: "1", SlippageBPS: 10,
		SignatureFeeLamports: "5000", PriorityFeeLamports: "0", RentFeeLamports: "0", Router: "metis", ExecutionTransport: jupiter.SolanaRPCTransport,
		TransactionBase64: wire, LastValidBlockHeight: "50", RequestedAt: now, ObservedAt: now}, fixture
}

func TestNonNVDAXStockUsesFreeWalletReserve(t *testing.T) {
	dsn := fixtureJournalURL(t)
	ctx := t.Context()
	prepared, fixture := orcaPreparedFixture(t, "BUY", 0, false)
	route, err := jupiter_verify.InspectXStockBuildRoute(ctx, fixture, prepared,
		jupiter.BuildRoute{Pool: (solana.PublicKey{61}).String(), Venue: jupiter.OrcaWhirlpoolVenue})
	if err != nil {
		t.Fatal(err)
	}
	owner := key(prepared.Owner)
	store, err := jupiter_signing.OpenPostgresReservations(ctx, dsn, prepared.Owner)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	now := time.Now().UTC().Truncate(time.Microsecond)
	const slot = 40
	programs := []solana_balance.TokenProgramSnapshot{
		{ProgramID: solana.TokenProgramID.String(), Slot: slot}, {ProgramID: solana.Token2022ProgramID.String(), Slot: slot},
	}
	for i, program := range []solana.PublicKey{solana.TokenProgramID, solana.Token2022ProgramID} {
		mint, amount, decimals := prepared.InputMint, prepared.InAmount, uint8(6)
		if i == 1 {
			mint, amount, decimals = prepared.OutputMint, "0", 8
		}
		address, _, err := solana.FindAssociatedTokenAddressWithProgram(owner, key(mint), program)
		if err != nil {
			t.Fatal(err)
		}
		programs[i].Accounts = []solana_balance.TokenAccount{{Address: address.String(), Mint: mint, Decimals: decimals, AmountRaw: amount, State: "initialized"}}
	}
	snapshot := solana_balance.Snapshot{SchemaVersion: "1", Network: "solana-mainnet", Owner: prepared.Owner,
		Commitment: "finalized", RequestedAt: now, ObservedAt: now, ExpiresAt: now.Add(time.Minute),
		Native: solana_balance.NativeSnapshot{Slot: slot, AmountLamports: "1000000"}, TokenPrograms: programs}
	if err := store.ImportWalletSnapshot(ctx, snapshot); err != nil {
		t.Fatal(err)
	}
	route.ExpiresAt = now.Add(time.Minute)
	reserve := jupiter_signing.Reservation{IntentID: buyIntent, ReservationID: buyReservation,
		PolicySHA256: strings.Repeat("1", 64), CandidateSHA256: strings.Repeat("2", 64), Route: route}
	if err := store.ReserveSwap(ctx, reserve, slot); err != nil {
		t.Fatalf("did not reserve the exact free balance: %v", err)
	}
	if reserved, err := store.ReservedSPLInput(ctx, usdcMint); err != nil || reserved != 20_000_000 {
		t.Fatalf("unexpected USDC holds %d, %v", reserved, err)
	}
	reserve.IntentID, reserve.ReservationID = sellIntent, sellReservation
	reserve.Route.InputAmount = "1"
	if err := store.ReserveSwap(ctx, reserve, slot); !errors.Is(err, jupiter_signing.ErrInsufficientReservationFunds) {
		t.Fatalf("accepted input above wallet free balance: %v", err)
	}
}
