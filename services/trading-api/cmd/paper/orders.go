package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"time"

	"tradingbot/trading-api/internal/jobs"
	"tradingbot/trading-api/internal/paper_quotes"
	"tradingbot/trading-api/internal/paper_risk"
	"tradingbot/trading-api/internal/paper_workflow"
)

func runOrders(ctx context.Context, dsn string, args []string, output io.Writer) error {
	flags := flag.NewFlagSet("paper orders", flag.ContinueOnError)
	account := flags.String("account", "", "virtual account UUID")
	policyPath := flags.String("policy", "", "path to owner paper risk policy JSON")
	quoteRoot := flags.String("quote-root", "", "root of job-ID quote pins and synthetic quotes")
	selectFromTape := flags.Bool("select-quote-from-tape", false, "select from each scheduled identity application's pinned tape")
	archiveRoot := flags.String("archive-root", "", "read-only owner archive containing identity quote tape")
	registrySHA := flags.String("identity-registry-sha256", os.Getenv("TRADINGBOT_RESEARCH_IDENTITY_REGISTRY_SHA256"), "active owner identity registry digest")
	tapeSHA := flags.String("identity-quote-tape-sha256", os.Getenv("TRADINGBOT_PAPER_QUOTE_TAPE_SHA256"), "active identity quote tape digest")
	poll := flags.Duration("poll-interval", 0, "process at this interval (1s to 1h); default is one page")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *account == "" || *policyPath == "" {
		return errors.New("--account and --policy are required")
	}
	if !validPollInterval(*poll) {
		return errors.New("dispatch poll interval must be zero or between 1s and 1h")
	}
	if *selectFromTape && (*quoteRoot != "" || *archiveRoot == "" || *registrySHA == "" || *tapeSHA == "") {
		return errors.New("--select-quote-from-tape requires --archive-root and the active identity registry and tape SHA-256 pins, with no --quote-root")
	}
	research, paper, closeServices, err := openPaperServices(ctx, dsn)
	if err != nil {
		return err
	}
	defer closeServices()
	encoder := json.NewEncoder(output)
	quotes := localQuoteSource(*quoteRoot)
	bound := boundDispatchOptions{archiveRoot: *archiveRoot, registrySHA: *registrySHA, tapeSHA: *tapeSHA, selectFromTape: *selectFromTape}
	after := ""
	policyLoaded := false
	for ctx.Err() == nil {
		policy, err := readOwnerPolicy(*policyPath)
		if err == nil {
			policyLoaded = true
			after, err = dispatchPage(ctx, research, paper, *account, after, policy, quotes, bound, encoder)
		}
		if *poll == 0 || !policyLoaded {
			return err
		}
		if err != nil && ctx.Err() == nil {
			slog.Warn("paper orders pass failed", "account_id", *account, "error", err)
		}
		if !waitForPoll(ctx, *poll) {
			return nil
		}
	}
	return ctx.Err()
}

func dispatchPage(ctx context.Context, research researchService, paper paper_workflow.FollowStore, accountID, after string,
	policy paper_risk.Policy, quotes paper_workflow.QuoteSource, bound boundDispatchOptions, encoder *json.Encoder) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, paperOperationTimeout)
	defer cancel()
	tasks, err := research.ReadyPaperDispatch(ctx, accountID, after)
	if err != nil {
		return after, err
	}
	var refused error
	for _, task := range tasks {
		after = task.JobID
		if err := ctx.Err(); err != nil {
			return after, err
		}
		result, err := dispatchTask(ctx, research, paper, task, policy, quotes, bound)
		if err != nil {
			refused = errors.Join(refused, fmt.Errorf("paper orders job %s: %w", task.JobID, err))
			continue
		}
		if err := encoder.Encode(result); err != nil {
			return after, err
		}
	}
	if len(tasks) < jobs.MaxPaperDispatchPage {
		after = ""
	}
	return after, refused
}

type boundDispatchOptions struct {
	archiveRoot    string
	registrySHA    string
	tapeSHA        string
	selectFromTape bool
}

func (opts boundDispatchOptions) openTape(req paper_workflow.Request) (*paper_quotes.Tape, error) {
	identity := req.Identity
	if identity == nil || opts.archiveRoot == "" || opts.registrySHA != identity.Registry.SHA256 || opts.tapeSHA != identity.QuoteTape.SHA256 {
		return nil, errors.New("paper request differs from the active owner registry or tape")
	}
	root, err := os.OpenRoot(opts.archiveRoot)
	if err != nil {
		return nil, errors.New("owner paper archive is unavailable")
	}
	defer root.Close()
	return paper_quotes.OpenIdentityTape(root, identity.QuoteTape.Ref, opts.tapeSHA, req.SnapshotContext.AccountID, opts.registrySHA)
}

func (opts boundDispatchOptions) verifier(req paper_workflow.Request) paper_workflow.BoundQuoteVerifier {
	return func(ctx context.Context, raw []byte, completedAt, now, deadline time.Time) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		tape, err := opts.openTape(req)
		if err != nil {
			return err
		}
		_, err = tape.Verify(raw, completedAt, now, deadline)
		return err
	}
}

func dispatchTask(ctx context.Context, research researchService, paper paper_workflow.FollowStore, task jobs.PaperDispatchTask,
	policy paper_risk.Policy, quotes paper_workflow.QuoteSource, bound boundDispatchOptions) (paper_workflow.FollowResult, error) {
	if bound.selectFromTape {
		return paper_workflow.DispatchFromTape(ctx, research, paper, task, policy, bound.openTape)
	}
	return paper_workflow.Dispatch(ctx, research, paper, task, policy, quotes, bound.verifier)
}
