package jupiter_runtime_integration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"testing"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"
)

const (
	usdcMint       = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"
	usdtMint       = "Es9vMFrzaCERmJfrF4H2FYD4KCoNkY11McCe8BenwNYB"
	jupiterProgram = "JUP6LkbZbjS1jKKwapdHNy74zcZ3tLUZoi5QNyVTaV4"
	jupiterEvent   = "D8cy77BBepLMngZx6ZukaTff5hCt1HrWyKk3Hnd9oitf"
	raydiumProgram = "CPMMoo8L3F4NbTegBCKVNunggL7H1ZpdTHKxQB5qKP1C"
	raydiumPool    = "By3gjE18rtuqSXdjefh9oTDjyaswYrjL3mqG53tkWjYR"
	raydiumConfig  = "C7Cx2pMLtjybS3mDKSfsBj4zQ3PRZGkKt7RCYTTbCSx2"
	raydiumAuth    = "GpMZbSM2GgvTKHJirzeGfMFoaZ8UR2X7F4v8vHTvxFbL"
	usdcVault      = "79i6TxYg9GCC5ngcAL4i5jT5vtb8Dbg7Fimx6ixQNayM"
	usdtVault      = "5YfaG4st68wWCVnsP473zhYg9C8Ff26F3pVAZ22DFCPh"
	raydiumObs     = "8C28qRSsbyRWYjKuiSXAzRBaoGp75TeLULtaoovqoCGy"
	mainnetGenesis = "5eykt4UsFv8P8NJdTREpY1vzqKqZKvdpKuc147dw2N9d"
)

type localRuntime struct {
	endpoint string
	genesis  string
	http     *http.Client
}

type chainAccount struct {
	Owner      string `json:"owner"`
	Lamports   uint64 `json:"lamports"`
	Executable bool   `json:"executable"`
}

type chainAccounts struct {
	Value []*chainAccount `json:"value"`
}

func openLocalRuntime(t *testing.T, ctx context.Context) localRuntime {
	t.Helper()
	rawRPC := os.Getenv("TRADINGBOT_TEST_SOLANA_RPC_URL")
	expected := os.Getenv("TRADINGBOT_TEST_SOLANA_GENESIS_HASH")
	if rawRPC == "" && expected == "" {
		t.Skip("set TRADINGBOT_TEST_SOLANA_RPC_URL and TRADINGBOT_TEST_SOLANA_GENESIS_HASH for real local Solana integration")
	}
	endpoint, err := url.Parse(rawRPC)
	genesis, hashErr := solana.HashFromBase58(expected)
	if err != nil || endpoint.Scheme != "http" || !numericLoopback(endpoint) || endpoint.User != nil ||
		endpoint.RawQuery != "" || endpoint.Fragment != "" || endpoint.Opaque != "" ||
		(endpoint.Path != "" && endpoint.Path != "/") ||
		hashErr != nil || genesis == (solana.Hash{}) || genesis.String() != expected || expected == mainnetGenesis {
		t.Fatal("local runtime requires one explicit numeric loopback URL and a non-mainnet genesis pin")
	}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			if address != endpoint.Host {
				return nil, errors.New("Solana test transport refuses non-runtime traffic")
			}
			return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, network, address)
		},
	}
	t.Cleanup(transport.CloseIdleConnections)
	runtime := localRuntime{
		endpoint: endpoint.String(), genesis: expected,
		http: &http.Client{
			Transport: transport, Timeout: 20 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	actual, err := solanaCall[string](ctx, runtime, "getGenesisHash")
	if err != nil || actual != expected {
		t.Fatalf("local runtime genesis does not match test configuration: %v", err)
	}
	if surfnet, err := solanaCall[json.RawMessage](ctx, runtime, "surfnet_getSurfnetInfo"); err != nil || len(surfnet) == 0 || string(surfnet) == "null" {
		t.Fatalf("cannot verify the isolated Surfpool runtime: %v", err)
	}
	return runtime
}

func loadLocalRuntime(t *testing.T, ctx context.Context) localRuntime {
	t.Helper()
	runtime := openLocalRuntime(t, ctx)
	programIDs := []string{jupiterProgram, raydiumProgram, solana.TokenProgramID.String()}
	options := map[string]string{"encoding": "base64", "commitment": "confirmed"}
	programs, err := solanaCall[chainAccounts](ctx, runtime, "getMultipleAccounts", programIDs, options)
	if err != nil || len(programs.Value) != len(programIDs) {
		t.Fatalf("read Jupiter, Raydium and SPL Token program accounts: %v", err)
	}
	for i, program := range programs.Value {
		if program == nil || !program.Executable {
			t.Fatalf("required executable program is unavailable: %s", programIDs[i])
		}
	}
	accountIDs := []string{raydiumPool, raydiumConfig, raydiumObs, usdcMint, usdtMint, usdcVault, usdtVault}
	accounts, err := solanaCall[chainAccounts](ctx, runtime, "getMultipleAccounts", accountIDs, options)
	if err != nil || len(accounts.Value) != len(accountIDs) {
		t.Fatalf("read fixture Raydium CPMM accounts: %v", err)
	}
	for i, account := range accounts.Value {
		owner := solana.TokenProgramID.String()
		if i < 3 {
			owner = raydiumProgram
		}
		if account == nil || account.Owner != owner || account.Lamports == 0 {
			t.Fatalf("required swap account is unavailable or has an invalid owner: %s", accountIDs[i])
		}
	}
	return runtime
}

func (runtime localRuntime) fundWallet(t *testing.T, ctx context.Context, owner solana.PublicKey) {
	t.Helper()
	_, err := solanaCall[json.RawMessage](ctx, runtime, "surfnet_setAccount", owner.String(), map[string]any{
		"lamports": uint64(1_000_000_000), "owner": solana.SystemProgramID.String(), "executable": false,
	})
	if err != nil {
		t.Fatalf("fund ephemeral owner on the local fork: %v", err)
	}
	for _, token := range []struct {
		mint   string
		amount uint64
	}{{usdcMint, 10_000_000}, {usdtMint, 0}} {
		_, err := solanaCall[json.RawMessage](ctx, runtime, "surfnet_setTokenAccount",
			owner.String(), token.mint, map[string]any{"amount": token.amount, "state": "initialized"}, solana.TokenProgramID.String(),
		)
		if err != nil {
			t.Fatalf("provision the local associated token account: %v", err)
		}
	}
}

func solanaCall[Result any](ctx context.Context, runtime localRuntime, method string, params ...any) (Result, error) {
	var zero Result
	if params == nil {
		params = []any{}
	}
	request, err := json.Marshal(struct {
		JSONRPC string `json:"jsonrpc"`
		ID      uint64 `json:"id"`
		Method  string `json:"method"`
		Params  []any  `json:"params"`
	}{"2.0", 1, method, params})
	if err != nil {
		return zero, err
	}
	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, runtime.endpoint, bytes.NewReader(request))
	if err != nil {
		return zero, err
	}
	httpRequest.Header.Set("Content-Type", "application/json")
	response, err := runtime.http.Do(httpRequest)
	if err != nil {
		return zero, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return zero, fmt.Errorf("local Solana RPC %s returned HTTP %d", method, response.StatusCode)
	}
	var envelope struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      uint64          `json:"id"`
		Error   json.RawMessage `json:"error"`
		Result  json.RawMessage `json:"result"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 4<<20)).Decode(&envelope); err != nil {
		return zero, err
	}
	if envelope.JSONRPC != "2.0" || envelope.ID != 1 || (len(envelope.Error) == 0 && len(envelope.Result) == 0) {
		return zero, errors.New("invalid local Solana RPC response")
	}
	if len(envelope.Error) > 0 && string(envelope.Error) != "null" {
		return zero, fmt.Errorf("local Solana RPC %s rejected the request: %s", method, envelope.Error)
	}
	var result Result
	if err := json.Unmarshal(envelope.Result, &result); err != nil {
		return zero, err
	}
	return result, nil
}

func key(encoded string) solana.PublicKey {
	return solana.MustPublicKeyFromBase58(encoded)
}
