// short-sign is run on the separate signer host with a named API wallet key.
package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"log/slog"
	"os"
	"strings"

	"tradingbot/short-execution/internal/execution"
	"tradingbot/short-execution/internal/hyperliquid_adapter"
)

func main() {
	configPath := flag.String("config", "", "signer owner policy JSON")
	messageSHA := flag.String("approve-message-sha256", "", "digest of the independently approved order")
	flag.Parse()
	if err := sign(*configPath, *messageSHA, os.Stdin, os.Stdout); err != nil {
		slog.Error("short signature refused", "error", err)
		os.Exit(1)
	}
}

func sign(configPath, approval string, input io.Reader, output io.Writer) error {
	if !strings.EqualFold(strings.TrimSpace(os.Getenv("TRADINGBOT_SHORTS_ENABLED")), "true") {
		return errors.New("shorts are disabled")
	}
	raw, err := readFile(configPath, 64<<10)
	var config hyperliquid_adapter.LiveConfig
	if err != nil || execution.Decode(raw, &config) != nil || config.Adapter != hyperliquid_adapter.Venue ||
		!config.AutomationApproved {
		return errors.New("invalid signer policy")
	}
	var plan execution.Prepared
	raw, err = readBounded(input, 16<<10)
	if err != nil || execution.Decode(raw, &plan) != nil || len(approval) != 64 || approval != plan.MessageSHA256 {
		return errors.New("prepared message is missing the approved digest")
	}
	keyText, err := readFile(os.Getenv("TRADINGBOT_HYPERLIQUID_AGENT_KEY_FILE"), 256)
	if err != nil {
		return errors.New("cannot read Hyperliquid API wallet key file")
	}
	defer clear(keyText)
	keyText = bytes.TrimPrefix(bytes.TrimSpace(keyText), []byte("0x"))
	var key [32]byte
	defer clear(key[:])
	if len(keyText) != hex.EncodedLen(len(key)) {
		return errors.New("invalid Hyperliquid API wallet key length")
	}
	if _, err := hex.Decode(key[:], keyText); err != nil {
		return errors.New("invalid Hyperliquid API wallet key")
	}
	signature, err := hyperliquid_adapter.SignPrepared(config.Hyperliquid, plan, key)
	if err != nil {
		return err
	}
	return json.NewEncoder(output).Encode(map[string]string{"signed_transaction_base64": signature})
}

func readFile(path string, limit int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return readBounded(file, limit)
}

func readBounded(input io.Reader, limit int64) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(input, limit+1))
	if err != nil || len(raw) == 0 || int64(len(raw)) > limit {
		return nil, errors.New("invalid input size")
	}
	return raw, nil
}
