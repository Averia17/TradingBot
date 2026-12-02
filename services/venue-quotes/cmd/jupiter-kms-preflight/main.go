// jupiter-kms-preflight checks provisioned public identities and optionally
// signs fresh diagnostic challenges. It has no transaction or submission path.
package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	solana "github.com/solana-foundation/solana-go/v2"
	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/solana_kms"
)

const (
	walletAddressVariable = "TRADINGBOT_JUPITER_WALLET"
	approvalKeyVariable   = "TRADINGBOT_JUPITER_APPROVAL_PUBLIC_KEY"
	ownerKeyVariable      = "TRADINGBOT_JUPITER_OWNER_POLICY_PUBLIC_KEY"
	walletARNVariable     = "TRADINGBOT_JUPITER_WALLET_KMS_KEY_ARN"
	approvalARNVariable   = "TRADINGBOT_JUPITER_APPROVAL_KMS_KEY_ARN"

	preflightTimeout = 30 * time.Second
	// The leading T would require 84 signers as a legacy Solana message header.
	// Their signatures alone exceed Solana's transaction size limit.
	challengeDomain = "TradingBot Jupiter KMS Preflight v1\n"
)

const usage = "jupiter-kms-preflight [--read-keys | --sign-challenge]\n" +
	"Without flags, validate public configuration offline.\n" +
	"--read-keys checks both public keys in KMS. AWS charges may apply.\n" +
	"--sign-challenge also signs two random diagnostic messages. AWS charges may apply.\n" +
	"Set these public environment variables.\n" + walletAddressVariable + "\n" + approvalKeyVariable + "\n" +
	ownerKeyVariable + "\n" + walletARNVariable + "\n" + approvalARNVariable + "\n"

type keyIdentity struct {
	role   string
	arn    string
	region string
	public ed25519.PublicKey
}

type preflightResult struct {
	ConfigurationValidated bool   `json:"configuration_validated"`
	PublicKeysVerified     bool   `json:"public_keys_verified"`
	ChallengesVerified     bool   `json:"challenges_verified"`
	Wallet                 string `json:"wallet"`
	ApprovalPublicKey      string `json:"approval_public_key"`
	OwnerPolicyPublicKey   string `json:"owner_policy_public_key"`
}

type clientLoader func(context.Context, string) (func(string) solana_kms.API, error)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), preflightTimeout)
	err := run(ctx, os.Args[1:], os.Getenv, os.Stdout, loadAWSClients)
	cancel()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, getenv func(string) string, output io.Writer, load clientLoader) error {
	if len(args) > 1 {
		return errors.New("expected at most one option. See --help")
	}
	mode := ""
	if len(args) == 1 {
		mode = args[0]
		switch mode {
		case "--read-keys", "--sign-challenge":
		case "--help", "-h":
			_, err := io.WriteString(output, usage)
			return err
		default:
			return errors.New("invalid option. See --help")
		}
	}
	keys, result, err := readIdentities(getenv)
	if err != nil {
		return err
	}
	if mode != "" {
		client, err := load(ctx, keys[0].region)
		if err != nil {
			return errors.New("AWS default configuration could not be loaded")
		}
		opened := make([]*solana_kms.Key, len(keys))
		for i, identity := range keys {
			key, err := solana_kms.Open(ctx, client(identity.region), identity.arn, identity.public)
			if err != nil {
				return fmt.Errorf("KMS %s public key check failed", identity.role)
			}
			opened[i] = key
		}
		result.PublicKeysVerified = true
		if mode == "--sign-challenge" {
			for i, key := range opened {
				role := keys[i].role
				var nonce [32]byte
				rand.Read(nonce[:])
				message := append([]byte(challengeDomain+role+"\n"), nonce[:]...)
				if _, err := key.Sign(ctx, message); err != nil {
					return fmt.Errorf("KMS %s diagnostic signature check failed", role)
				}
			}
			result.ChallengesVerified = true
		}
	}
	return json.NewEncoder(output).Encode(result)
}

func readIdentities(getenv func(string) string) ([2]keyIdentity, preflightResult, error) {
	var keys [2]keyIdentity
	var result preflightResult
	walletAddress, approvalEncoded, ownerEncoded := getenv(walletAddressVariable), getenv(approvalKeyVariable), getenv(ownerKeyVariable)
	wallet, err := solana.PublicKeyFromBase58(walletAddress)
	if err != nil || wallet.String() != walletAddress {
		return keys, result, fmt.Errorf("%s must be a canonical Solana public address", walletAddressVariable)
	}
	approval, err := jupiter_execution.DecodeApprovalPublicKey(approvalEncoded)
	if err != nil {
		return keys, result, fmt.Errorf("%s must be a canonical base64 Ed25519 public key", approvalKeyVariable)
	}
	owner, err := jupiter_execution.DecodeApprovalPublicKey(ownerEncoded)
	if err != nil {
		return keys, result, fmt.Errorf("%s must be a canonical base64 Ed25519 public key", ownerKeyVariable)
	}
	keys = [2]keyIdentity{
		{role: "wallet", arn: getenv(walletARNVariable), public: ed25519.PublicKey(wallet[:])},
		{role: "approval", arn: getenv(approvalARNVariable), public: approval},
	}
	for i, variable := range [2]string{walletARNVariable, approvalARNVariable} {
		region, err := solana_kms.ValidateIdentity(keys[i].arn, keys[i].public)
		if err != nil {
			return keys, result, fmt.Errorf("%s and its expected public key must identify a pinned Ed25519 KMS key", variable)
		}
		keys[i].region = region
	}
	if keys[0].arn == keys[1].arn || keys[0].public.Equal(approval) || keys[0].public.Equal(owner) || approval.Equal(owner) {
		return keys, result, errors.New("wallet, approval and owner policy must use distinct keys")
	}
	return keys, preflightResult{
		ConfigurationValidated: true, Wallet: walletAddress, ApprovalPublicKey: approvalEncoded, OwnerPolicyPublicKey: ownerEncoded,
	}, nil
}

func loadAWSClients(ctx context.Context, primaryRegion string) (func(string) solana_kms.API, error) {
	cfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(primaryRegion), awsconfig.WithRetryMaxAttempts(1))
	if err != nil {
		return nil, err
	}
	return func(region string) solana_kms.API {
		return kms.NewFromConfig(cfg, func(options *kms.Options) {
			options.Region = region
			options.BaseEndpoint = nil
		})
	}, nil
}
