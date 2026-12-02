package jupiter_signer_runtime

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io"
	"path/filepath"
	"regexp"
	"strings"

	solana "github.com/solana-foundation/solana-go/v2"
	"golang.org/x/crypto/ssh"

	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/jupiter_signing"
	"tradingbot/venue-quotes/internal/local_signer_keys"
	"tradingbot/venue-quotes/internal/local_signer_transport"
)

const (
	localSignerSIDEnv   = "TRADINGBOT_JUPITER_LOCAL_SIGNER_SID"
	localExecutorSIDEnv = "TRADINGBOT_JUPITER_LOCAL_EXECUTOR_SID"
	localVaultEnv       = "TRADINGBOT_JUPITER_LOCAL_VAULT_DIR"
	localWalletEnv      = "TRADINGBOT_JUPITER_LOCAL_WALLET_ADDRESS"
	localSSHHostKeyEnv  = "TRADINGBOT_JUPITER_LOCAL_SSH_HOST_KEY"
	localSSHCallerEnv   = "TRADINGBOT_JUPITER_LOCAL_SSH_EXECUTOR_PUBLIC_KEY"
	localListenEnv      = "TRADINGBOT_JUPITER_LOCAL_SIGNER_LISTEN"
	vaultWalletName     = "wallet.dpapi"
	vaultApprovalName   = "approval.dpapi"
	vaultSSHHostName    = "ssh_host.dpapi"
)

var localUserSID = regexp.MustCompile(`^S-1-5-21-(?:[0-9]+-){3}[0-9]+$`)
var executorUserSID = regexp.MustCompile(`^S-1-(?:[0-9]+-){1,14}[0-9]+$`)

func verifyLocalIdentity(signerSID, executorSID string, current func() (string, error)) error {
	if !localUserSID.MatchString(signerSID) || !executorUserSID.MatchString(executorSID) || signerSID == executorSID {
		return errors.New("local signer requires distinct signer and executor Windows accounts")
	}
	identity, err := current()
	if err != nil || identity != signerSID {
		return errors.New("local signer is not running under its dedicated Windows account")
	}
	return nil
}

func localVault(getenv func(string) string) (string, error) {
	if getenv(walletKMSEnv) != "" || getenv(approvalKMSEnv) != "" ||
		getenv(jupiter_signing.WalletSeedEnv) != "" || getenv(jupiter_signing.ApprovalSeedEnv) != "" {
		return "", errors.New("local signer requires an exclusive DPAPI key configuration")
	}
	if err := verifyLocalIdentity(getenv(localSignerSIDEnv), getenv(localExecutorSIDEnv), local_signer_keys.CurrentIdentity); err != nil {
		return "", err
	}
	vault := getenv(localVaultEnv)
	if !filepath.IsAbs(vault) {
		return "", errors.New("local signer requires an absolute vault directory")
	}
	return vault, nil
}

func openLocalKeys(_ context.Context, getenv func(string) string, owner string) (jupiter_signing.MessageKey, jupiter_signing.MessageKey, error) {
	vault, err := localVault(getenv)
	if err != nil {
		return nil, nil, err
	}
	wallet, walletErr := solana.PublicKeyFromBase58(owner)
	approval, approvalErr := jupiter_execution.DecodeApprovalPublicKey(getenv(jupiter_signing.ApprovalPublicKeyEnv))
	if walletErr != nil || approvalErr != nil || approval.Equal(ed25519.PublicKey(wallet[:])) {
		return nil, nil, errors.New("local signer requires distinct pinned wallet and approval keys")
	}
	walletKey, err := local_signer_keys.Open(filepath.Join(vault, vaultWalletName), ed25519.PublicKey(wallet[:]))
	if err != nil {
		return nil, nil, errors.New("could not open the pinned local wallet key")
	}
	approvalKey, err := local_signer_keys.Open(filepath.Join(vault, vaultApprovalName), approval)
	if err != nil {
		return nil, nil, errors.New("could not open the pinned local approval key")
	}
	return walletKey, approvalKey, nil
}

func RunLocalAutoSign(ctx context.Context, input io.Reader, output io.Writer, getenv func(string) string, openChain chainFactory) error {
	vault, err := localVault(getenv)
	if err != nil {
		return err
	}
	budget, err := jupiter_signing.OpenLocalBudget(ctx, vault)
	if err != nil {
		return err
	}
	return runAutoSign(ctx, input, output, getenv, openChain, budget)
}

// CheckLocalKeys proves custody without reading policy, making an RPC request
// or signing a Solana transaction. The challenge cannot be a message header.
func CheckLocalKeys(ctx context.Context, getenv func(string) string) error {
	wallet, approval, err := openLocalKeys(ctx, getenv, getenv(localWalletEnv))
	if err != nil {
		return err
	}
	if _, _, err := localSSHKeys(getenv); err != nil {
		return err
	}
	challenge := append([]byte{0xff}, []byte("TradingBot local signer key check v1\n")...)
	challenge = append(challenge, make([]byte, 32)...)
	if _, err := rand.Read(challenge[len(challenge)-32:]); err != nil {
		return errors.New("could not generate a local signer challenge")
	}
	for _, key := range []jupiter_signing.MessageKey{wallet, approval} {
		signature, err := key.Sign(ctx, challenge)
		if err != nil || !ed25519.Verify(key.PublicKey(), challenge, signature) {
			return errors.New("local key challenge did not verify")
		}
	}
	return nil
}

func ServeLocalAutoSign(ctx context.Context, getenv func(string) string, openChain chainFactory) error {
	policy, err := ReadOwnerPolicy(getenv)
	if err != nil || !policy.AllowsAutomation() || policy.Owner() != getenv(localWalletEnv) {
		return errors.New("local signer requires the active owner-signed automation policy for its wallet")
	}
	vault, err := localVault(getenv)
	if err != nil {
		return err
	}
	budget, err := jupiter_signing.OpenLocalBudget(ctx, vault)
	if err != nil {
		return err
	}
	if err := CheckLocalKeys(ctx, getenv); err != nil {
		return err
	}
	host, executor, err := localSSHKeys(getenv)
	if err != nil {
		return err
	}
	return local_signer_transport.Serve(ctx, getenv(localListenEnv), host, executor,
		func(ctx context.Context, input io.Reader, output io.Writer) error {
			return runAutoSign(ctx, input, output, getenv, openChain, budget)
		})
}

func localSSHKeys(getenv func(string) string) (ssh.Signer, ssh.PublicKey, error) {
	vault, err := localVault(getenv)
	if err != nil {
		return nil, nil, err
	}
	host, expected, err := parseLocalSSHKey(getenv(localSSHHostKeyEnv))
	if err != nil {
		return nil, nil, err
	}
	executor, executorKey, err := parseLocalSSHKey(getenv(localSSHCallerEnv))
	if err != nil || expected.Equal(executorKey) {
		return nil, nil, errors.New("local signer requires distinct SSH host and executor Ed25519 keys")
	}
	approval, err := base64.StdEncoding.Strict().DecodeString(getenv(jupiter_signing.ApprovalPublicKeyEnv))
	wallet, walletErr := solana.PublicKeyFromBase58(getenv(localWalletEnv))
	if err != nil || walletErr != nil || expected.Equal(ed25519.PublicKey(approval)) || expected.Equal(ed25519.PublicKey(wallet[:])) ||
		executorKey.Equal(ed25519.PublicKey(approval)) || executorKey.Equal(ed25519.PublicKey(wallet[:])) {
		return nil, nil, errors.New("SSH and signing key roles must use distinct keys")
	}
	key, err := local_signer_keys.Open(filepath.Join(vault, vaultSSHHostName), expected)
	if err != nil {
		return nil, nil, errors.New("could not open the pinned local SSH host key")
	}
	sshSigner, err := ssh.NewSignerFromSigner(dpapiHostKey{key: key})
	if err != nil || !bytes.Equal(sshSigner.PublicKey().Marshal(), host.Marshal()) {
		return nil, nil, errors.New("invalid local SSH host signer")
	}
	return sshSigner, executor, nil
}

func parseLocalSSHKey(value string) (ssh.PublicKey, ed25519.PublicKey, error) {
	key, _, options, rest, err := ssh.ParseAuthorizedKey([]byte(value))
	if err != nil || len(options) != 0 || strings.TrimSpace(string(rest)) != "" || key.Type() != ssh.KeyAlgoED25519 {
		return nil, nil, errors.New("expected a single plain Ed25519 SSH public key")
	}
	cryptoKey, supported := key.(ssh.CryptoPublicKey)
	if !supported {
		return nil, nil, errors.New("expected an Ed25519 SSH public key")
	}
	public, supported := cryptoKey.CryptoPublicKey().(ed25519.PublicKey)
	if !supported {
		return nil, nil, errors.New("expected an Ed25519 SSH public key")
	}
	return key, public, nil
}

type dpapiHostKey struct{ key *local_signer_keys.Key }

func (key dpapiHostKey) Public() crypto.PublicKey { return key.key.PublicKey() }

func (key dpapiHostKey) Sign(_ io.Reader, message []byte, opts crypto.SignerOpts) ([]byte, error) {
	if opts == nil || opts.HashFunc() != crypto.Hash(0) {
		return nil, errors.New("local SSH host key requires an unmodified message")
	}
	return key.key.Sign(context.Background(), message)
}
