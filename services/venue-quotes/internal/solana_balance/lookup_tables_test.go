package solana_balance

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	solana "github.com/solana-foundation/solana-go/v2"
)

func TestResolveLookupTablesPreservesV0Order(t *testing.T) {
	message := lookupTableMessage()
	first := lookupTableAccount(75, 0, solana.PublicKey{10}, solana.PublicKey{11}, solana.PublicKey{12})
	second := lookupTableAccount(76, 1, solana.PublicKey{20}, solana.PublicKey{21}, solana.PublicKey{22})
	editLookupTable(second, func(data []byte) []byte {
		data[21] = 1
		copy(data[22:54], solana.MustPublicKeyFromBase58(testOwner).Bytes())
		return data
	})
	client, calls := lookupTableRPC(t, testAccount, 77, first, second)
	resolved, err := client.ResolveLookupTables(t.Context(), message)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.ContextSlot != 77 || !slices.Equal(resolved.Writable, solana.PublicKeySlice{{11}, {10}, {22}}) ||
		!slices.Equal(resolved.Readonly, solana.PublicKeySlice{{12}, {21}, {20}}) || calls.Load() != 2 {
		t.Fatalf("unexpected resolution %+v (RPC calls %d)", resolved, calls.Load())
	}
	if message.IsResolved() || len(message.AccountKeys) != 2 {
		t.Fatal("lookups mutated the supplied message")
	}
}

func TestResolveLookupTablesWarmsUpOnlyNewEntries(t *testing.T) {
	message := lookupTableMessage()
	message.AddressTableLookups = message.AddressTableLookups[:1]
	message.AddressTableLookups[0].ReadonlyIndexes = nil
	account := lookupTableAccount(77, 2, solana.PublicKey{10}, solana.PublicKey{11}, solana.PublicKey{12})
	client, _ := lookupTableRPC(t, testAccount, 77, account)
	if _, err := client.ResolveLookupTables(t.Context(), message); err != nil {
		t.Fatalf("previously active entries unavailable in extension slot: %v", err)
	}
	message.AddressTableLookups[0].ReadonlyIndexes = []uint8{2}
	if _, err := client.ResolveLookupTables(t.Context(), message); err == nil {
		t.Fatal("resolved an entry from the current slot's extension")
	}
}

func TestResolveLookupTablesAllowsLastTableIndex(t *testing.T) {
	message := lookupTableMessage()
	message.AddressTableLookups = message.AddressTableLookups[:1]
	message.AddressTableLookups[0].WritableIndexes = []uint8{255}
	message.AddressTableLookups[0].ReadonlyIndexes = nil
	keys := make(solana.PublicKeySlice, 256)
	for idx := range keys {
		keys[idx] = solana.PublicKey{byte(idx), 10}
	}
	client, _ := lookupTableRPC(t, testAccount, 77, lookupTableAccount(76, 255, keys...))
	resolved, err := client.ResolveLookupTables(t.Context(), message)
	if err != nil || !slices.Equal(resolved.Writable, keys[255:]) {
		t.Fatalf("unexpected 256-entry table resolution %+v %v", resolved, err)
	}
}

func TestResolveLookupTablesRejectsUnusableProviderData(t *testing.T) {
	tests := []struct {
		name   string
		change func(solana.Message, []map[string]any)
	}{
		{"wrong owner", func(_ solana.Message, tables []map[string]any) { tables[0]["owner"] = tokenProgram }},
		{"executable", func(_ solana.Message, tables []map[string]any) { tables[0]["executable"] = true }},
		{"unknown executable", func(_ solana.Message, tables []map[string]any) { delete(tables[0], "executable") }},
		{"zero lamports", func(_ solana.Message, tables []map[string]any) { tables[0]["lamports"] = 0 }},
		{"wrong declared space", func(_ solana.Message, tables []map[string]any) { tables[0]["space"] = 56 }},
		{"missing table", func(_ solana.Message, tables []map[string]any) { tables[0] = nil }},
		{"uninitialized", func(_ solana.Message, tables []map[string]any) {
			editLookupTable(tables[0], func(data []byte) []byte {
				binary.LittleEndian.PutUint32(data[:4], 0)
				return data
			})
		}},
		{"deactivating", func(_ solana.Message, tables []map[string]any) {
			editLookupTable(tables[0], func(data []byte) []byte {
				binary.LittleEndian.PutUint64(data[4:12], 77)
				return data
			})
		}},
		{"invalid padding", func(_ solana.Message, tables []map[string]any) {
			editLookupTable(tables[0], func(data []byte) []byte {
				data[55] = 1
				return data
			})
		}},
		{"future extension", func(_ solana.Message, tables []map[string]any) {
			editLookupTable(tables[0], func(data []byte) []byte {
				binary.LittleEndian.PutUint64(data[12:20], 78)
				return data
			})
		}},
		{"out of bounds last extension start", func(_ solana.Message, tables []map[string]any) {
			editLookupTable(tables[0], func(data []byte) []byte {
				data[20] = 4
				return data
			})
		}},
		{"noncanonical option", func(_ solana.Message, tables []map[string]any) {
			editLookupTable(tables[0], func(data []byte) []byte {
				data[21] = 2
				return data
			})
		}},
		{"trailing partial address", func(_ solana.Message, tables []map[string]any) {
			editLookupTable(tables[0], func(data []byte) []byte { return append(data, 0) })
		}},
		{"more than 256 table addresses", func(_ solana.Message, tables []map[string]any) {
			tables[0] = lookupTableAccount(75, 0, make(solana.PublicKeySlice, 257)...)
		}},
		{"out of bounds index", func(message solana.Message, _ []map[string]any) {
			message.AddressTableLookups[0].ReadonlyIndexes = []uint8{3}
		}},
		{"duplicates across tables", func(_ solana.Message, tables []map[string]any) {
			tables[1] = lookupTableAccount(76, 0, solana.PublicKey{11}, solana.PublicKey{21}, solana.PublicKey{22})
		}},
		{"duplicates with static keys", func(message solana.Message, _ []map[string]any) {
			message.AccountKeys[0] = solana.PublicKey{10}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			message := lookupTableMessage()
			tables := []map[string]any{
				lookupTableAccount(75, 0, solana.PublicKey{10}, solana.PublicKey{11}, solana.PublicKey{12}),
				lookupTableAccount(76, 1, solana.PublicKey{20}, solana.PublicKey{21}, solana.PublicKey{22}),
			}
			tt.change(message, tables)
			client, _ := lookupTableRPC(t, testAccount, 77, tables...)
			resolved, err := client.ResolveLookupTables(t.Context(), message)
			if err == nil || resolved.ContextSlot != 0 || len(resolved.Writable) != 0 || len(resolved.Readonly) != 0 {
				t.Fatalf("unusable evidence produced a resolution: %+v %v", resolved, err)
			}
		})
	}
}

func TestResolveLookupTablesRequiresPinnedGenesisAndValidInputs(t *testing.T) {
	t.Run("wrong genesis", func(t *testing.T) {
		client, calls := lookupTableRPC(t, mainnetGenesisHash, 77)
		if _, err := client.ResolveLookupTables(t.Context(), lookupTableMessage()); !errors.Is(err, ErrUnavailable) || calls.Load() != 1 {
			t.Fatalf("unexpected wrong-genesis result %v, RPC calls %d", err, calls.Load())
		}
	})
	t.Run("invalid or no work skips RPC", func(t *testing.T) {
		client, calls := lookupTableRPC(t, testAccount, 77)
		message := lookupTableMessage()
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := client.ResolveLookupTables(canceled, message); !errors.Is(err, context.Canceled) {
			t.Fatalf("unexpected cancellation result %v", err)
		}
		message.AddressTableLookups[1].AccountKey = message.AddressTableLookups[0].AccountKey
		if _, err := client.ResolveLookupTables(t.Context(), message); err == nil {
			t.Fatal("accepted duplicate table keys")
		}
		message = lookupTableMessage()
		message.AddressTableLookups[0].ReadonlyIndexes = []uint8{1}
		if _, err := client.ResolveLookupTables(t.Context(), message); err == nil {
			t.Fatal("accepted a repeated index across writable and readonly requests")
		}
		message = lookupTableMessage()
		message.AddressTableLookups[0].WritableIndexes = make([]uint8, 64)
		for i := range message.AddressTableLookups[0].WritableIndexes {
			message.AddressTableLookups[0].WritableIndexes[i] = uint8(i)
		}
		if _, err := client.ResolveLookupTables(t.Context(), message); err == nil {
			t.Fatal("accepted more than 64 combined accounts")
		}
		message = lookupTableMessage()
		message.AddressTableLookups = nil
		if resolved, err := client.ResolveLookupTables(t.Context(), message); err != nil || resolved.ContextSlot != 0 || calls.Load() != 0 {
			t.Fatalf("empty v0 lookup cost unexpected work: %+v %v", resolved, err)
		}
		message.SetVersion(solana.MessageVersionLegacy)
		if _, err := client.ResolveLookupTables(t.Context(), message); err == nil {
			t.Fatal("accepted a non-v0 message")
		}
	})
}

func lookupTableMessage() solana.Message {
	message := solana.Message{
		Header: solana.MessageHeader{NumRequiredSignatures: 1, NumReadonlyUnsignedAccounts: 1},
		AccountKeys: solana.PublicKeySlice{
			solana.MustPublicKeyFromBase58(testOwner), solana.SystemProgramID,
		},
		RecentBlockhash: solana.Hash{7},
		AddressTableLookups: solana.MessageAddressTableLookupSlice{
			{AccountKey: solana.PublicKey{1}, WritableIndexes: []uint8{1, 0}, ReadonlyIndexes: []uint8{2}},
			{AccountKey: solana.PublicKey{2}, WritableIndexes: []uint8{2}, ReadonlyIndexes: []uint8{1, 0}},
		},
	}
	message.SetVersion(solana.MessageVersionV0)
	return message
}

func lookupTableAccount(lastSlot uint64, start uint8, addresses ...solana.PublicKey) map[string]any {
	data := make([]byte, 56, 56+32*len(addresses))
	binary.LittleEndian.PutUint32(data[:4], 1)
	binary.LittleEndian.PutUint64(data[4:12], math.MaxUint64)
	binary.LittleEndian.PutUint64(data[12:20], lastSlot)
	data[20] = start
	for _, address := range addresses {
		data = append(data, address[:]...)
	}
	return map[string]any{
		"owner": solana.AddressLookupTableProgramID.String(), "lamports": 1,
		"executable": false, "data": []string{base64.StdEncoding.EncodeToString(data), "base64"},
	}
}

func editLookupTable(account map[string]any, edit func([]byte) []byte) {
	payload := account["data"].([]string)
	data, _ := base64.StdEncoding.DecodeString(payload[0])
	payload[0] = base64.StdEncoding.EncodeToString(edit(data))
}

func lookupTableRPC(t *testing.T, genesis string, slot uint64, tables ...map[string]any) (*Client, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var request struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}
		var result any
		switch request.Method {
		case "getGenesisHash":
			result = genesis
		case "getMultipleAccounts":
			var keys []solana.PublicKey
			if len(request.Params) != 2 || json.Unmarshal(request.Params[0], &keys) != nil ||
				len(keys) < 1 || len(keys) > 2 || keys[0] != (solana.PublicKey{1}) ||
				(len(keys) == 2 && keys[1] != (solana.PublicKey{2})) ||
				string(request.Params[1]) != `{"commitment":"finalized","encoding":"base64"}` {
				t.Errorf("unexpected getMultipleAccounts params %s", request.Params)
				return
			}
			result = map[string]any{"context": map[string]uint64{"slot": slot}, "value": tables}
		default:
			t.Errorf("unexpected RPC method %q", request.Method)
			return
		}
		if err := json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": result}); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	client, err := NewPinnedLoopback(server.URL, testOwner, testAccount)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.CloseIdleConnections)
	return client, &calls
}
