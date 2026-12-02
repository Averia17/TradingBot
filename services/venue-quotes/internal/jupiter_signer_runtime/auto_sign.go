package jupiter_signer_runtime

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/jupiter_reservation_http"
	"tradingbot/venue-quotes/internal/jupiter_signing"
	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/solana_balance"
	"tradingbot/venue-quotes/internal/solana_kms"
)

const (
	walletKMSEnv   = "TRADINGBOT_JUPITER_WALLET_KMS_KEY_ARN"
	approvalKMSEnv = "TRADINGBOT_JUPITER_APPROVAL_KMS_KEY_ARN"
	autoUSDC       = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"
)

// RunKMSAutoSign serves one bounded request on the isolated signing host.
// The host owns the KMS permissions and has no execution or submission path.
func RunKMSAutoSign(ctx context.Context, input io.Reader, output io.Writer, getenv func(string) string, openChain chainFactory) error {
	return runAutoSign(ctx, input, output, getenv, openChain, func(ctx context.Context, getenv func(string) string, owner string) (jupiter_signing.MessageKey, jupiter_signing.MessageKey, error) {
		return openAutoKeys(ctx, getenv, owner)
	})
}

type autoKeyLoader func(context.Context, func(string) string, string) (jupiter_signing.MessageKey, jupiter_signing.MessageKey, error)

func runAutoSign(ctx context.Context, input io.Reader, output io.Writer, getenv func(string) string, openChain chainFactory, loadKeys autoKeyLoader) error {
	if getenv(jupiter_signing.WalletSeedEnv) != "" || getenv(jupiter_signing.ApprovalSeedEnv) != "" {
		return errors.New("automatic signer refuses exportable key configuration")
	}
	policy, err := ReadOwnerPolicy(getenv)
	if err != nil || !policy.AllowsAutomation() {
		return errors.New("automatic signing requires an active signed owner policy with automation enabled")
	}
	request, err := readRequest(input)
	if err != nil || !validAutoRequest(request, policy.Owner()) {
		return errors.New("automatic signer requires an exact direct NVDAx swap")
	}
	reservations, err := jupiter_reservation_http.NewClient(getenv(reservationURLEnv), getenv(reservationAuthEnv))
	if err != nil {
		return errors.New("invalid automatic signer reservation bridge configuration")
	}
	defer reservations.CloseIdleConnections()
	chain, err := openChain(getenv(rpcURLEnv), policy.Owner())
	if err != nil {
		return errors.New("invalid automatic signer Solana RPC configuration")
	}
	defer chain.CloseIdleConnections()
	wallet, approval, err := loadKeys(ctx, getenv, policy.Owner())
	if err != nil {
		return err
	}
	signer, err := jupiter_signing.New(chain, reservations, wallet, approval, policy)
	if err != nil {
		return errors.New("automatic signer key or policy validation failed")
	}
	signed, err := signer.Sign(ctx, request)
	if err != nil {
		return errors.New("automatic signer rejected the reserved transaction")
	}
	return json.NewEncoder(output).Encode(signed)
}

func validAutoRequest(request jupiter_signing.Request, owner string) bool {
	prepared := request.Prepared
	if !jupiter_execution.ValidID(request.IntentID) || !jupiter_execution.ValidID(request.ReservationID) ||
		prepared.SchemaVersion != "2" || prepared.Owner != owner || prepared.State != "prepared" ||
		prepared.Network != quotes.SolanaMainnet || prepared.ExecutionTransport != jupiter.SolanaRPCTransport ||
		prepared.ProviderRequestID != "" || prepared.AssetMint != solana_balance.XStockNVDAMint {
		return false
	}
	nvda := solana_balance.XStockNVDAMint
	return (prepared.Side == "BUY" && prepared.InputMint == autoUSDC && prepared.OutputMint == nvda) ||
		(prepared.Side == "SELL" && prepared.InputMint == nvda && prepared.OutputMint == autoUSDC)
}

func openAutoKeys(ctx context.Context, getenv func(string) string, owner string) (*solana_kms.Key, *solana_kms.Key, error) {
	walletARN, approvalARN := getenv(walletKMSEnv), getenv(approvalKMSEnv)
	wallet, walletErr := solana.PublicKeyFromBase58(owner)
	approval, approvalErr := jupiter_execution.DecodeApprovalPublicKey(getenv(jupiter_signing.ApprovalPublicKeyEnv))
	if walletErr != nil || approvalErr != nil || walletARN == approvalARN || approval.Equal(ed25519.PublicKey(wallet[:])) {
		return nil, nil, errors.New("automatic signer requires two distinct pinned KMS keys")
	}
	walletRegion, walletErr := solana_kms.ValidateIdentity(walletARN, ed25519.PublicKey(wallet[:]))
	approvalRegion, approvalErr := solana_kms.ValidateIdentity(approvalARN, approval)
	if walletErr != nil || approvalErr != nil {
		return nil, nil, errors.New("invalid automatic signer KMS key identities")
	}
	config, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(walletRegion), awsconfig.WithRetryMaxAttempts(1))
	if err != nil {
		return nil, nil, errors.New("automatic signer AWS configuration is unavailable")
	}
	client := func(region string) *kms.Client {
		return kms.NewFromConfig(config, func(options *kms.Options) {
			options.Region = region
			options.BaseEndpoint = nil
		})
	}
	walletKey, err := solana_kms.Open(ctx, client(walletRegion), walletARN, ed25519.PublicKey(wallet[:]))
	if err != nil {
		return nil, nil, errors.New("automatic signer wallet KMS key check failed")
	}
	approvalKey, err := solana_kms.Open(ctx, client(approvalRegion), approvalARN, approval)
	if err != nil {
		return nil, nil, errors.New("automatic signer approval KMS key check failed")
	}
	return walletKey, approvalKey, nil
}
