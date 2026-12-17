package jupiter_autotrade

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/goware/pgqueue"

	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/solana_balance"
)

var settlementNoticeJob = pgqueue.JobSpec[Attempt]{
	Queue: "jupiter_settlement_notice", PollInterval: time.Second,
	MaxRetries: 240, RetryDelay: time.Minute, LeaseDuration: 30 * time.Second,
	HashFn: func(attempt Attempt) *string { return &attempt.IntentID },
}

func (store *Postgres) RunSettlementNotices(ctx context.Context, reader executionAuditReader,
	publish func(context.Context, string, string) error) error {
	worker := pgqueue.NewWorker(store.queue, pgqueue.WithReapInterval(5*time.Second))
	err := pgqueue.Register(worker, settlementNoticeJob, pgqueue.JobHandlerFunc[Attempt](func(ctx context.Context, job *pgqueue.Job[Attempt]) pgqueue.Result {
		attempt := job.Payload
		evidence, err := reader.AuditEvidence(ctx, attempt.Owner, attempt.IntentID)
		if err != nil {
			return pgqueue.Retry(err)
		}
		if evidence.Settlement == nil || !matchesExecutionEvidence(attempt.Trade, attempt.Signature, evidence) {
			return pgqueue.Fail(errors.New("settlement notice has no matching finalized proof"))
		}
		expectation, proof := evidence.Expectation, evidence.Settlement
		symbol, action := solana_balance.XStockSymbol(expectation.OutputMint), "Покупка исполнена"
		cash, units := proof.InputAmount, proof.OutputAmount
		if attempt.Side == "SELL" {
			symbol, action = solana_balance.XStockSymbol(expectation.InputMint), "Продажа исполнена"
			cash, units = units, cash
		}
		cashRaw, cashOK := quotes.PositiveAmount(cash)
		unitsRaw, unitsOK := quotes.PositiveAmount(units)
		fee, feeErr := strconv.ParseUint(proof.FeeLamports, 10, 64)
		if !cashOK || !unitsOK || feeErr != nil || proof.ObservedAt.IsZero() {
			return pgqueue.Fail(errors.New("invalid amounts or confirmation time in settlement proof"))
		}
		cashDisplay := settlementDecimal(cashRaw, 6)
		unitsDisplay := settlementDecimal(unitsRaw, 8)
		flow := cashDisplay + " USDC → " + unitsDisplay + " " + symbol
		if attempt.Side == "SELL" {
			flow = unitsDisplay + " " + symbol + " → " + cashDisplay + " USDC"
		}
		price := new(big.Rat).SetFrac(new(big.Int).Mul(new(big.Int).SetUint64(cashRaw), big.NewInt(100)),
			new(big.Int).SetUint64(unitsRaw))
		message := fmt.Sprintf("Jupiter · %s · %s\n%s\nФактическая цена ≈ %s USDC за %s\nСетевая комиссия %s SOL\nПодтверждено %s UTC",
			action, symbol, flow, price.FloatString(6), symbol, settlementDecimal(fee, 9),
			proof.ObservedAt.UTC().Format("02.01.2006 15:04:05"))
		if attempt.ReviewAfterHours > 0 {
			message += fmt.Sprintf("\nПо плану анализа пересмотр через %d ч.", attempt.ReviewAfterHours)
		}
		if err := publish(ctx, attempt.IntentID, message); err != nil {
			return pgqueue.Retry(err)
		}
		return pgqueue.Done()
	}))
	if err != nil {
		return err
	}
	return worker.Start(ctx)
}

func settlementDecimal(raw uint64, scale int) string {
	digits := strconv.FormatUint(raw, 10)
	if len(digits) <= scale {
		digits = strings.Repeat("0", scale+1-len(digits)) + digits
	}
	point := len(digits) - scale
	return strings.TrimRight(strings.TrimRight(digits[:point]+"."+digits[point:], "0"), ".")
}
