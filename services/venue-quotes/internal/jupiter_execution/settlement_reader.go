package jupiter_execution

import (
	"context"

	"tradingbot/venue-quotes/internal/solana_balance"
)

// SettlementReader observes existing claims. It has no provider, signing
// policy, or method to send a new transaction.
type SettlementReader struct{ service Service }

func NewSettlementReader(store *Postgres, rpc *solana_balance.Client, owner string) (*SettlementReader, error) {
	if store == nil || rpc == nil || !solana_balance.ValidAddress(owner) || rpc.GenesisHash() != solana_balance.MainnetGenesisHash {
		return nil, ErrInvalid
	}
	return &SettlementReader{service: Service{owner: owner, genesis: rpc.GenesisHash(), journal: store, chain: rpc}}, nil
}

func (reader *SettlementReader) Settlement(ctx context.Context, intent string) (solana_balance.Settlement, error) {
	return reader.service.Settlement(ctx, intent)
}

func (reader *SettlementReader) FailedSettlement(ctx context.Context, intent string) (solana_balance.FailedSettlement, error) {
	return reader.service.FailedSettlement(ctx, intent)
}
