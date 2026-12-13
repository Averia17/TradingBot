package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

	"tradingbot/venue-quotes/internal/jupiter_autotrade"
	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/secret_file"
)

func writeExecutionAudit(ctx context.Context, getenv func(string) string, output io.Writer, before *time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	config, err := readConfig(getenv(configEnv), "")
	if err != nil {
		return err
	}
	accountDSN, err := secret_file.DatabaseURL(getenv, accountDBEnv)
	if err != nil {
		return err
	}
	executionDSN, err := secret_file.DatabaseURL(getenv, executionDBEnv)
	if err != nil {
		return err
	}
	if !separateDatabases(accountDSN, executionDSN) {
		return errors.New("separate live reservation and submission databases are required")
	}
	accounts, err := jupiter_autotrade.OpenPostgres(ctx, accountDSN)
	if err != nil {
		return err
	}
	defer accounts.Close()
	execution, err := jupiter_execution.OpenPostgres(ctx, executionDSN)
	if err != nil {
		return err
	}
	defer execution.Close()
	rows, err := accounts.ExecutionAudit(ctx, config.Owner, before, execution)
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(output)
	for _, row := range rows {
		if err := encoder.Encode(row); err != nil {
			return err
		}
	}
	return nil
}
