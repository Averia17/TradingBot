package jupiter_signer_runtime

import (
	"context"
	"encoding/json"
	"errors"
	"io"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/jupiter_reservation_http"
	"tradingbot/venue-quotes/internal/jupiter_signing"
	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/secret_file"
	"tradingbot/venue-quotes/internal/solana_balance"
)

const (
	walletKMSEnv   = "TRADINGBOT_JUPITER_WALLET_KMS_KEY_ARN"
	approvalKMSEnv = "TRADINGBOT_JUPITER_APPROVAL_KMS_KEY_ARN"
	autoUSDC       = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"
)

func runAutoSign(ctx context.Context, input io.Reader, output io.Writer, getenv func(string) string, openChain chainFactory,
	budget jupiter_signing.BudgetStore,
) error {
	policy, err := ReadOwnerPolicy(getenv)
	if err != nil || !policy.AllowsAutomation() {
		return errors.New("automatic signing requires an active signed owner policy with automation enabled")
	}
	request, err := readRequest(input)
	if err != nil || !validAutoRequest(request, policy.Owner()) {
		return errors.New("automatic signer requires an exact direct xStock swap")
	}
	token, err := secret_file.Value(getenv, reservationAuthEnv)
	if err != nil {
		return err
	}
	reservations, err := jupiter_reservation_http.NewClient(getenv(reservationURLEnv), token)
	if err != nil {
		return errors.New("invalid automatic signer reservation bridge configuration")
	}
	defer reservations.CloseIdleConnections()
	rpcURL, err := secret_file.Value(getenv, rpcURLEnv)
	if err != nil {
		return err
	}
	chain, err := openChain(rpcURL, policy.Owner())
	if err != nil {
		return errors.New("invalid automatic signer Solana RPC configuration")
	}
	defer chain.CloseIdleConnections()
	wallet, approval, err := configuredCDPKeys(getenv, policy.Owner())
	if err != nil {
		return err
	}
	signer, err := jupiter_signing.NewAutomatic(chain, reservations, wallet, approval, policy, budget)
	if err != nil {
		return errors.New("automatic signer key or policy validation failed")
	}
	signed, err := signer.Sign(ctx, request)
	if errors.Is(err, jupiter_signing.ErrAutomationBudgetExhausted) {
		return err
	}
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
		prepared.ProviderRequestID != "" || !solana_balance.IsXStockMint(prepared.AssetMint) {
		return false
	}
	return (prepared.Side == "BUY" && prepared.InputMint == autoUSDC && prepared.OutputMint == prepared.AssetMint) ||
		(prepared.Side == "SELL" && prepared.InputMint == prepared.AssetMint && prepared.OutputMint == autoUSDC)
}
