package paper_workflow

import (
	"context"
	"crypto/sha256"
	"errors"
	"reflect"
	"time"

	"tradingbot/trading-api/internal/accounts"
	"tradingbot/trading-api/internal/contract"
	"tradingbot/trading-api/internal/jobs"
	"tradingbot/trading-api/internal/paper_quotes"
	"tradingbot/trading-api/internal/paper_risk"
)

var errOwnerPolicy = errors.New("paper snapshot policy differs from the owner policy")

type DispatchResearch interface {
	boundResearchStore
	Now(context.Context) (time.Time, error)
	FinishPaperDispatch(context.Context, jobs.PaperDispatchTask, string) error
}

// Dispatch runs a scheduled application and acknowledges it only after a
// terminal result. A rotated policy can recover a durable application.
func Dispatch(ctx context.Context, research DispatchResearch, paper FollowStore, task jobs.PaperDispatchTask,
	policy paper_risk.Policy, quotes QuoteSource, verifier func(Request) BoundQuoteVerifier) (FollowResult, error) {
	return dispatch(ctx, research, paper, task, policy, quotes, verifier, nil)
}

// DispatchFromTape selects directly from the owner-pinned identity tape. The
// ledger saves the selected bytes with the reservation for subsequent recovery.
func DispatchFromTape(ctx context.Context, research DispatchResearch, paper FollowStore, task jobs.PaperDispatchTask,
	policy paper_risk.Policy, openTape func(Request) (*paper_quotes.Tape, error)) (FollowResult, error) {
	if openTape == nil {
		return FollowResult{}, errors.New("direct quote selection requires a tape loader")
	}
	return dispatch(ctx, research, paper, task, policy, nil, nil, openTape)
}

func dispatch(ctx context.Context, research DispatchResearch, paper FollowStore, task jobs.PaperDispatchTask,
	policy paper_risk.Policy, quotes QuoteSource, verifier func(Request) BoundQuoteVerifier,
	openTape func(Request) (*paper_quotes.Tape, error)) (FollowResult, error) {
	var req Request
	if sha256.Sum256(task.Request) != task.RequestSHA256 || contract.Decode(task.Request, contract.PaperApplication, &req) != nil ||
		req.JobID != task.JobID || req.SnapshotContext.AccountID != task.AccountID || !req.validFollow() {
		return FollowResult{}, errors.New("invalid persisted paper dispatch binding")
	}
	now, err := research.Now(ctx)
	if err != nil {
		return FollowResult{}, err
	}
	follower, body, err := newApplicationFollower(paper, req, now)
	if err != nil {
		return FollowResult{}, err
	}
	follower.openTape = openTape
	follower.recoveryOnly = !reflect.DeepEqual(policy, req.SnapshotContext.Policy)
	if follower.recoveryOnly && follower.input.RequestSHA256 != task.RequestSHA256 {
		return FollowResult{}, accounts.ErrConflict
	}
	var verify BoundQuoteVerifier
	if req.Identity != nil {
		durable, err := research.GetPaperDispatch(ctx, task.JobID)
		if err != nil {
			return FollowResult{}, err
		}
		if !follower.matchesDispatch(durable, body) || task.RequestSHA256 != durable.RequestSHA256 {
			return FollowResult{}, accounts.ErrConflict
		}
		if verifier != nil {
			verify = verifier(req)
		}
	}
	result, err := follower.run(ctx, research, quotes, verify, now)
	if err != nil || result.Pending() {
		return result, err
	}
	if err := research.FinishPaperDispatch(ctx, task, result.Status); err != nil {
		return FollowResult{}, err
	}
	return result, nil
}

func (f applicationFollower) selectTapeQuote(ctx context.Context, application applicationPlan, now time.Time) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	req := application.request
	if req.Identity == nil {
		return nil, errors.New("direct quote selection requires an owner-bound identity tape")
	}
	tape, err := f.openTape(req)
	if err != nil {
		return nil, err
	}
	if tape == nil || tape.AccountID() != req.SnapshotContext.AccountID || tape.SHA256() != req.Identity.QuoteTape.SHA256 ||
		tape.IdentityRegistrySHA256() != req.Identity.Registry.SHA256 {
		return nil, errors.New("quote tape differs from the durable application binding")
	}
	review := QuoteReview{application}
	selected := tape.Select(application.completedAt, now, review.ExpiresAt(), review.Authorize)
	if selected == nil {
		return nil, ErrQuoteMissing
	}
	return selected.Raw, nil
}
