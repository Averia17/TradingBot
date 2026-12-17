package jupiter_signer_runtime

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"sync"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/jupiter_signing"
	"tradingbot/venue-quotes/internal/secret_file"
	"tradingbot/venue-quotes/internal/solana_balance"
	"tradingbot/venue-quotes/internal/solana_cdp"
)

const budgetDatabaseEnv = "TRADINGBOT_JUPITER_SIGNER_BUDGET_DATABASE_URL"

func HasCDPCredentials(getenv func(string) string) bool {
	return getenv("CDP_API_KEY_ID") != "" || getenv("CDP_API_KEY_SECRET") != "" || getenv("CDP_API_KEY_SECRET_FILE") != "" ||
		getenv("CDP_WALLET_SECRET") != "" || getenv("CDP_WALLET_SECRET_FILE") != ""
}

func RunCDPAutoSign(ctx context.Context, input io.Reader, output io.Writer, getenv func(string) string, openChain chainFactory) error {
	if getenv(jupiter_signing.WalletSeedEnv) != "" || getenv(jupiter_signing.ApprovalSeedEnv) != "" ||
		getenv(walletKMSEnv) != "" || getenv(approvalKMSEnv) != "" {
		return errors.New("CDP signer requires an exclusive remote key configuration")
	}
	if err := solana_balance.ConfigureXStockRegistry(getenv); err != nil {
		return err
	}
	reader := bufio.NewReader(input)
	if probe, _ := reader.Peek(len(jupiter_signing.ReadinessRequest)); string(probe) == jupiter_signing.ReadinessRequest {
		if _, err := reader.Peek(len(jupiter_signing.ReadinessRequest) + 1); err != io.EOF {
			return errors.New("invalid signer readiness request")
		}
		return json.NewEncoder(output).Encode(cdpReadiness(ctx, getenv, openChain))
	}
	dsn, err := budgetDatabaseURL(getenv)
	if err != nil {
		return err
	}
	budget, err := jupiter_signing.OpenPostgresBudget(ctx, dsn)
	if err != nil {
		return errors.New("CDP signer budget database unavailable or not migrated")
	}
	defer budget.Close()
	return runAutoSign(ctx, reader, output, getenv, openChain, budget)
}

func cdpReadiness(ctx context.Context, getenv func(string) string, openChain chainFactory) jupiter_signing.Readiness {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	owner := getenv("TRADINGBOT_JUPITER_WALLET")
	var status jupiter_signing.Readiness
	var probes sync.WaitGroup
	probes.Go(func() {
		dsn, err := budgetDatabaseURL(getenv)
		if err == nil {
			if budget, err := jupiter_signing.OpenPostgresBudget(ctx, dsn); err == nil {
				budget.Close()
				status.BudgetDB = true
			}
		}
	})
	probes.Go(func() {
		wallet, approval, err := configuredCDPKeys(getenv, owner)
		if err == nil {
			err = solana_cdp.CheckAccounts(ctx, wallet, approval)
		}
		status.CDP = err == nil
	})
	probes.Go(func() {
		rpcURL, err := secret_file.Value(getenv, rpcURLEnv)
		if err != nil {
			return
		}
		chain, err := openChain(rpcURL, owner)
		if err == nil {
			defer chain.CloseIdleConnections()
			_, _, err := chain.LatestBlockhash(ctx)
			status.Solana = err == nil
		}
	})
	probes.Wait()
	return status
}

func MigrateSignerBudget(ctx context.Context, getenv func(string) string) error {
	dsn, err := budgetDatabaseURL(getenv)
	if err != nil {
		return err
	}
	return jupiter_signing.MigratePostgresBudget(ctx, dsn)
}

func CheckCDPKeys(ctx context.Context, getenv func(string) string) error {
	wallet, approval, err := configuredCDPKeys(getenv, getenv("TRADINGBOT_JUPITER_WALLET"))
	if err != nil {
		return err
	}
	return solana_cdp.CheckSignatures(ctx, wallet, approval)
}

func budgetDatabaseURL(getenv func(string) string) (string, error) {
	dsn, err := secret_file.DatabaseURL(getenv, budgetDatabaseEnv)
	if err != nil {
		return "", err
	}
	if dsn == "" {
		return "", errors.New("missing signer budget database URL")
	}
	parsed, err := url.Parse(dsn)
	if err != nil || (parsed.Scheme != "postgresql" && parsed.Scheme != "postgres") ||
		parsed.Hostname() == "" || parsed.User == nil || parsed.User.Username() == "" || len(parsed.Path) < 2 {
		return "", errors.New("invalid signer budget database URL")
	}
	return dsn, nil
}

func configuredCDPKeys(getenv func(string) string, owner string) (*solana_cdp.WalletKey, *solana_cdp.ApprovalKey, error) {
	walletPublic, walletErr := solana.PublicKeyFromBase58(owner)
	approvalPublic, approvalErr := jupiter_execution.DecodeApprovalPublicKey(getenv(jupiter_signing.ApprovalPublicKeyEnv))
	if walletErr != nil || walletPublic.IsZero() || walletPublic.String() != owner || approvalErr != nil || approvalPublic.Equal(ed25519.PublicKey(walletPublic[:])) {
		return nil, nil, errors.New("CDP signer requires distinct pinned wallet and approval keys")
	}
	apiSecret, apiErr := secret_file.Value(getenv, "CDP_API_KEY_SECRET")
	walletSecret, walletSecretErr := secret_file.Value(getenv, "CDP_WALLET_SECRET")
	apiID := getenv("CDP_API_KEY_ID")
	if apiErr != nil || walletSecretErr != nil || apiID == "" || apiSecret == "" || walletSecret == "" {
		return nil, nil, errors.New("CDP signer credentials unavailable")
	}
	client, err := solana_cdp.NewClient(apiID, apiSecret, walletSecret)
	if err != nil {
		return nil, nil, err
	}
	return solana_cdp.NewKeys(client, walletPublic, solana.PublicKeyFromBytes(approvalPublic))
}
