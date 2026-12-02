package tests

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"tradingbot/venue-quotes/internal/jupiter_signing"
	"tradingbot/venue-quotes/internal/local_signer_keys"
)

func TestLocalVaultCommand_Success(t *testing.T) {
	signerID, err := local_signer_keys.CurrentIdentity()
	if err != nil || !regexp.MustCompile(`^S-1-5-21-(?:[0-9]+-){3}[0-9]+$`).MatchString(signerID) {
		t.Skip("requires a Windows user profile")
	}
	const callerID = "S-1-5-21-1-2-3-1101"
	if signerID == callerID {
		t.Skip("requires a Windows user distinct from the test caller")
	}
	binary := buildCommand(t, "jupiter-signer")
	path := t.TempDir()
	if output, err := runCommand(t, binary, nil, "--init-local-vault", path, signerID, callerID); err != nil {
		t.Fatalf("vault initialization: %v: %s", err, output)
	}
	raw, err := os.ReadFile(filepath.Join(path, "signer_public.json"))
	var public map[string]string
	if err != nil || json.Unmarshal(raw, &public) != nil || len(public) != 5 || public["operator_windows_sid"] != signerID {
		t.Fatal("public signer metadata was not saved")
	}
	configuration := []string{
		"TRADINGBOT_JUPITER_LOCAL_VAULT_DIR=" + path,
		"TRADINGBOT_JUPITER_LOCAL_SIGNER_SID=" + signerID,
		"TRADINGBOT_JUPITER_LOCAL_EXECUTOR_SID=" + callerID,
		"TRADINGBOT_JUPITER_LOCAL_WALLET_ADDRESS=" + public["wallet"],
		"TRADINGBOT_JUPITER_APPROVAL_PUBLIC_KEY=" + public["approval_public_key"],
		"TRADINGBOT_JUPITER_LOCAL_SSH_HOST_KEY=" + public["ssh_host_key"],
	}
	const executorKey = "TRADINGBOT_JUPITER_LOCAL_SSH_EXECUTOR_PUBLIC_KEY="
	caller := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(testSSHKey(t).PublicKey())))
	t.Run("success", func(t *testing.T) {
		output, err := runCommand(t, binary, append(configuration, executorKey+caller), "--check-local-keys")
		if err != nil || !strings.Contains(string(output), "local signer key check passed") {
			t.Fatalf("key check: %v: %s", err, output)
		}
	})
	t.Run("duplicate_vault", func(t *testing.T) {
		if _, err := runCommand(t, binary, nil, "--init-local-vault", path, signerID, callerID); err == nil {
			t.Fatal("repeated initialization replaced the existing vault")
		}
	})
	t.Run("budget_migration", func(t *testing.T) {
		if _, err := jupiter_signing.OpenLocalBudget(t.Context(), path); err != nil {
			t.Fatalf("new vault missing budget journal: %v", err)
		}
		if _, err := runCommand(t, binary, nil, "--init-local-budget", path, signerID, callerID); err == nil {
			t.Fatal("existing journal was initialized again")
		}
		legacy := t.TempDir()
		if _, err := jupiter_signing.OpenLocalBudget(t.Context(), legacy); !errors.Is(err, jupiter_signing.ErrAutomationBudget) {
			t.Fatalf("missing journal opened: %v", err)
		}
		if output, err := runCommand(t, binary, nil, "--init-local-budget", legacy, signerID, callerID); err != nil {
			t.Fatalf("budget migration: %v: %s", err, output)
		}
		if _, err := jupiter_signing.OpenLocalBudget(t.Context(), legacy); err != nil {
			t.Fatalf("migrated journal could not be opened: %v", err)
		}
	})
	t.Run("invalid_executor_key", func(t *testing.T) {
		if _, err := runCommand(t, binary, append(configuration, executorKey+public["ssh_host_key"]), "--check-local-keys"); err == nil {
			t.Fatal("SSH host key also used as an executor credential")
		}
	})
	t.Run("invalid_signer_identity", func(t *testing.T) {
		invalid := []string{"TRADINGBOT_JUPITER_LOCAL_SIGNER_SID=" + callerID, "TRADINGBOT_JUPITER_LOCAL_EXECUTOR_SID=" + signerID}
		output, err := runCommand(t, binary, invalid, "--check-local-keys")
		if err == nil || !strings.Contains(string(output), "local signer is not running under its dedicated Windows account") {
			t.Fatalf("invalid signer identity: %v: %s", err, output)
		}
	})
}
