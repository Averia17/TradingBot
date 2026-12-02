package jupiter_execution

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"slices"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/solana_balance"
)

type Receipt struct {
	SchemaVersion        string                            `json:"schema_version"`
	Network              string                            `json:"network"`
	Owner                string                            `json:"owner"`
	IntentID             string                            `json:"intent_id"`
	ReservationID        string                            `json:"reservation_id"`
	ProviderRequestID    string                            `json:"provider_request_id,omitempty"`
	ExecutionTransport   string                            `json:"execution_transport,omitempty"`
	Signature            string                            `json:"signature"`
	LastValidBlockHeight string                            `json:"last_valid_block_height"`
	ProviderStatus       string                            `json:"provider_status"`
	ProviderCode         *int                              `json:"provider_code"`
	ProviderSlot         *uint64                           `json:"provider_slot"`
	ClaimedAt            time.Time                         `json:"claimed_at"`
	ProviderObservedAt   *time.Time                        `json:"provider_observed_at"`
	ChainStatus          *solana_balance.TransactionStatus `json:"chain_status"`
}

type record struct {
	Receipt
	approvalHash string
	expectation  *solana_balance.SettlementExpectation
	settlement   *solana_balance.Settlement
	failure      *solana_balance.FailedSettlement
}

type journal interface {
	lookup(context.Context, string, string) (record, error)
	claim(context.Context, record) (record, bool, error)
	observe(context.Context, record, jupiter.ExecuteObservation, time.Time) (record, error)
	saveSettlement(context.Context, record, solana_balance.Settlement) (solana_balance.Settlement, error)
	saveFailure(context.Context, record, solana_balance.FailedSettlement) (solana_balance.FailedSettlement, error)
}

type executor interface {
	Execute(context.Context, jupiter.SignedTransaction, string, string) jupiter.ExecuteObservation
}

type rpcSender interface {
	SendTransaction(context.Context, string, string) error
}

type chain interface {
	CheckSubmission(context.Context, string, uint64) error
	TransactionStatus(context.Context, string) (solana_balance.TransactionStatus, error)
	ObserveSettlement(context.Context, string, solana_balance.SettlementExpectation) (solana_balance.Settlement, error)
	ObserveFailedSettlement(context.Context, string, solana_balance.SettlementExpectation, uint64) (solana_balance.FailedSettlement, error)
	Invalidate()
}

type Service struct {
	owner      string
	policyHash string
	genesis    string
	key        ed25519.PublicKey
	journal    journal
	provider   executor
	rpcSender  rpcSender
	chain      chain
}

func New(store *Postgres, provider *jupiter.Client, rpc *solana_balance.Client, owner, policyHash string, key ed25519.PublicKey) (*Service, error) {
	if provider == nil {
		return nil, ErrInvalid
	}
	service, err := newService(store, rpc, owner, policyHash, key)
	if err != nil {
		return nil, err
	}
	service.provider = provider
	return service, nil
}

// NewRPC selects direct Solana submission for approvals that explicitly bind it.
func NewRPC(store *Postgres, rpc *solana_balance.Client, owner, policyHash string, key ed25519.PublicKey) (*Service, error) {
	service, err := newService(store, rpc, owner, policyHash, key)
	if err != nil {
		return nil, err
	}
	service.rpcSender = rpc
	return service, nil
}

func newService(store *Postgres, rpc *solana_balance.Client, owner, policyHash string, key ed25519.PublicKey) (*Service, error) {
	ownerKey, err := solana.PublicKeyFromBase58(owner)
	if store == nil || rpc == nil || err != nil || !hashPattern.MatchString(policyHash) ||
		!validApprovalKey(key) || bytes.Equal(key, ownerKey[:]) {
		return nil, ErrInvalid
	}
	return &Service{owner: owner, policyHash: policyHash, genesis: rpc.GenesisHash(), key: slices.Clone(key), journal: store, chain: rpc}, nil
}

func (service *Service) Submit(ctx context.Context, request Request) (Receipt, error) {
	approval, approvalHash, err := validateApproval(request, service.key, service.owner, service.policyHash)
	if err != nil {
		return Receipt{}, err
	}
	direct := approval.ExecutionTransport == jupiter.SolanaRPCTransport
	if direct != (service.rpcSender != nil) {
		return Receipt{}, ErrUnauthorized
	}
	transaction, err := jupiter.ValidateSignedSwap(request.SignedTransaction, approval.Owner)
	if err != nil {
		return Receipt{}, ErrInvalid
	}
	if transaction.SHA256 != approval.SignedTransactionSHA256 {
		return Receipt{}, ErrUnauthorized
	}
	prior, err := service.journal.lookup(ctx, approval.Owner, approval.IntentID)
	if err == nil {
		return prior.match(approvalHash)
	}
	if !errors.Is(err, ErrNotFound) {
		return Receipt{}, err
	}
	if approval.Settlement == nil {
		// A legacy authorization can replay a durable claim but cannot create one.
		return Receipt{}, ErrUnauthorized
	}
	if !direct && service.provider == nil {
		return Receipt{}, ErrUnavailable
	}
	if !approval.Settlement.MatchesSignedTransaction(request.SignedTransaction, transaction.Signature, approval.Owner) {
		return Receipt{}, ErrInvalid
	}
	if !time.Now().Before(approval.ExpiresAt) {
		return Receipt{}, ErrExpired
	}
	height, _ := quotes.PositiveAmount(approval.LastValidBlockHeight)
	if err := service.chain.CheckSubmission(ctx, transaction.RecentBlockhash, height); err != nil {
		if errors.Is(err, solana_balance.ErrExpired) {
			return Receipt{}, ErrExpired
		}
		return Receipt{}, ErrUnavailable
	}
	now := time.Now().UTC()
	if !now.Before(approval.ExpiresAt) {
		return Receipt{}, ErrExpired
	}
	receiptVersion := "1"
	if direct {
		receiptVersion = "2"
	}
	attempt, claimed, err := service.journal.claim(ctx, record{
		Receipt: Receipt{
			SchemaVersion: receiptVersion, Network: quotes.SolanaMainnet, Owner: approval.Owner,
			IntentID: approval.IntentID, ReservationID: approval.ReservationID,
			ProviderRequestID: approval.ProviderRequestID, Signature: transaction.Signature,
			ExecutionTransport:   approval.ExecutionTransport,
			LastValidBlockHeight: approval.LastValidBlockHeight, ProviderStatus: "unknown", ClaimedAt: now,
		},
		approvalHash: approvalHash,
		expectation:  approval.Settlement,
	})
	if err != nil {
		return Receipt{}, err
	}
	if !claimed {
		return attempt.match(approvalHash)
	}
	// A crash, cancellation or failed ledger write after the claim leaves a
	// durable unknown attempt. A replay never submits it again.
	if ctx.Err() != nil || !time.Now().Before(approval.ExpiresAt) {
		return attempt.Receipt, nil
	}
	service.chain.Invalidate()
	defer service.chain.Invalidate()
	sendCtx, cancelSend := context.WithDeadline(ctx, approval.ExpiresAt)
	result := jupiter.ExecuteObservation{Status: "unknown"}
	if direct {
		if service.rpcSender.SendTransaction(sendCtx, request.SignedTransaction, transaction.Signature) == nil {
			result.Status = "accepted"
		}
	} else {
		result = service.provider.Execute(sendCtx, transaction, approval.ProviderRequestID, approval.LastValidBlockHeight)
	}
	cancelSend()
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	saved, err := service.journal.observe(writeCtx, attempt, result, time.Now().UTC())
	if err != nil {
		return attempt.Receipt, nil
	}
	return saved.Receipt, nil
}

func (service *Service) Receipt(ctx context.Context, intentID string) (Receipt, error) {
	if !ValidID(intentID) {
		return Receipt{}, ErrInvalid
	}
	attempt, err := service.journal.lookup(ctx, service.owner, intentID)
	if err != nil {
		return Receipt{}, err
	}
	status, err := service.chain.TransactionStatus(ctx, attempt.Signature)
	if err == nil {
		attempt.ChainStatus = &status
		if status.State == "finalized_success" || status.State == "finalized_failure" {
			service.chain.Invalidate()
		}
	}
	return attempt.Receipt, nil
}

// Settlement verifies the finalized ledger evidence against the authorization
// saved before submission, using the original signature even after a timeout.
func (service *Service) Settlement(ctx context.Context, intentID string) (solana_balance.Settlement, error) {
	if !ValidID(intentID) {
		return solana_balance.Settlement{}, ErrInvalid
	}
	attempt, err := service.journal.lookup(ctx, service.owner, intentID)
	if err != nil {
		return solana_balance.Settlement{}, err
	}
	if attempt.expectation == nil {
		return solana_balance.Settlement{}, ErrUnverifiable
	}
	if attempt.settlement != nil {
		return *attempt.settlement, nil
	}
	if attempt.failure != nil {
		if attempt.failure.GenesisHash != service.genesis {
			return solana_balance.Settlement{}, solana_balance.ErrSettlementMismatch
		}
		return solana_balance.Settlement{}, solana_balance.ErrSettlementFailed
	}
	observed, err := service.chain.ObserveSettlement(ctx, attempt.Signature, *attempt.expectation)
	if err != nil {
		return solana_balance.Settlement{}, err
	}
	service.chain.Invalidate()
	return service.journal.saveSettlement(ctx, attempt, observed)
}

// FailedSettlement retrieves proof of an on-chain failure that charged a fee
// and rolled back the swap. Missing signatures never satisfy this endpoint.
func (service *Service) FailedSettlement(ctx context.Context, intentID string) (solana_balance.FailedSettlement, error) {
	if !ValidID(intentID) {
		return solana_balance.FailedSettlement{}, ErrInvalid
	}
	attempt, err := service.journal.lookup(ctx, service.owner, intentID)
	if err != nil {
		return solana_balance.FailedSettlement{}, err
	}
	if attempt.expectation == nil {
		return solana_balance.FailedSettlement{}, ErrUnverifiable
	}
	if attempt.failure != nil {
		if attempt.failure.GenesisHash != service.genesis {
			return solana_balance.FailedSettlement{}, solana_balance.ErrSettlementMismatch
		}
		return *attempt.failure, nil
	}
	if attempt.settlement != nil {
		return solana_balance.FailedSettlement{}, solana_balance.ErrSettlementMismatch
	}
	observed, err := service.chain.ObserveFailedSettlement(ctx, attempt.Signature, *attempt.expectation, 1)
	if err != nil {
		return solana_balance.FailedSettlement{}, err
	}
	if observed.GenesisHash != service.genesis {
		return solana_balance.FailedSettlement{}, solana_balance.ErrSettlementMismatch
	}
	service.chain.Invalidate()
	return service.journal.saveFailure(ctx, attempt, observed)
}

func (attempt record) match(approvalHash string) (Receipt, error) {
	if attempt.approvalHash != approvalHash {
		return Receipt{}, ErrConflict
	}
	return attempt.Receipt, nil
}
