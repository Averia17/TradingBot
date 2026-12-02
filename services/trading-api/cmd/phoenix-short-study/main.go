// Phoenix-short-study builds an equity-route research input from Phoenix market data.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"tradingbot/trading-api/internal/phoenix_market"
	"tradingbot/trading-api/internal/phoenix_study"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout); err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("phoenix-short-study", flag.ContinueOnError)
	planPath := flags.String("plan", "", "owner's research plan and account snapshot JSON")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *planPath == "" || flags.NArg() != 0 {
		return errors.New("phoenix-short-study requires --plan")
	}
	raw, err := readPlan(*planPath)
	if err != nil {
		return err
	}
	symbol, err := phoenix_study.MarketSymbol(raw)
	if err != nil {
		return err
	}
	market, err := phoenix_market.New().Fetch(ctx, symbol)
	if err != nil {
		return err
	}
	study, err := phoenix_study.Normalize(raw, market, time.Now().UTC())
	if err != nil {
		return err
	}
	written, err := out.Write(study)
	if err == nil && written != len(study) {
		return io.ErrShortWrite
	}
	return err
}

func readPlan(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, phoenix_study.MaxPlanBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > phoenix_study.MaxPlanBytes {
		return nil, errors.New("Phoenix study plan exceeds byte limit")
	}
	return raw, nil
}
