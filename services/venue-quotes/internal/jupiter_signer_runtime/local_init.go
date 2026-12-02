package jupiter_signer_runtime

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	solana "github.com/solana-foundation/solana-go/v2"
	"golang.org/x/crypto/ssh"

	"tradingbot/venue-quotes/internal/jupiter_signing"
	"tradingbot/venue-quotes/internal/local_signer_keys"
)

// InitLocalVault is deliberately separate from starting a signer.
// The operator pre-creates an empty directory restricted to the dedicated
// Windows account. Public metadata appears only once all three keys exist.
func InitLocalVault(directory, signerSID, executorSID string) error {
	if err := verifyLocalIdentity(signerSID, executorSID, local_signer_keys.CurrentIdentity); err != nil {
		return err
	}
	info, err := os.Lstat(directory)
	if err != nil || !filepath.IsAbs(directory) || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("local signer initialization requires a protected physical vault directory")
	}
	entries, err := os.ReadDir(directory)
	if err != nil || len(entries) != 0 {
		return errors.New("local signer vault must be empty before initialization")
	}
	var public [3]ed25519.PublicKey
	for i, filename := range [...]string{vaultWalletName, vaultApprovalName, vaultSSHHostName} {
		public[i], err = local_signer_keys.Create(filepath.Join(directory, filename))
		if err != nil {
			return errors.New("local signer could not initialize its protected key files")
		}
	}
	if err := jupiter_signing.InitLocalBudget(directory); err != nil {
		return errors.New("local signer could not initialize its automation budget journal")
	}
	hostKey, err := ssh.NewPublicKey(public[2])
	if err != nil {
		return errors.New("local signer could not encode its public SSH host key")
	}
	metadata := struct {
		SchemaVersion string `json:"schema_version"`
		SignerSID     string `json:"operator_windows_sid"`
		Wallet        string `json:"wallet"`
		ApprovalKey   string `json:"approval_public_key"`
		SSHHostKey    string `json:"ssh_host_key"`
	}{"1", signerSID, solana.PublicKeyFromBytes(public[0]).String(), base64.StdEncoding.EncodeToString(public[1]),
		strings.TrimSpace(string(ssh.MarshalAuthorizedKey(hostKey)))}
	file, err := os.OpenFile(filepath.Join(directory, "signer_public.json"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return errors.New("local signer could not publish its public metadata")
	}
	defer file.Close()
	if json.NewEncoder(file).Encode(metadata) != nil || file.Sync() != nil {
		return errors.New("local signer could not publish its public metadata")
	}
	return nil
}

// InitLocalBudget provisions a journal for a vault created by an earlier release.
// The journal is created once and a subsequent initialization is rejected.
func InitLocalBudget(directory, signerSID, executorSID string) error {
	if err := verifyLocalIdentity(signerSID, executorSID, local_signer_keys.CurrentIdentity); err != nil {
		return err
	}
	info, err := os.Lstat(directory)
	if err != nil || !filepath.IsAbs(directory) || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("local signer initialization requires a protected physical vault directory")
	}
	if err := jupiter_signing.InitLocalBudget(directory); err != nil {
		return errors.New("local signer could not initialize its automation budget journal")
	}
	return nil
}
