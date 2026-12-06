package solana_balance

import (
	"context"

	solana "github.com/solana-foundation/solana-go/v2"
)

// MinimumBalanceForRentExemption reads the current rent-exempt balance in lamports.
func (client *Client) MinimumBalanceForRentExemption(ctx context.Context, dataBytes uint64) (uint64, error) {
	if err := client.checkGenesis(ctx); err != nil {
		return 0, err
	}
	lamports, err := rpcCall[uint64](ctx, client, "getMinimumBalanceForRentExemption", dataBytes, rpcOptions{Commitment: commitment})
	if err != nil || lamports == 0 || lamports > 1_000_000_000 {
		return 0, ErrUnavailable
	}
	return lamports, nil
}

// LatestBlockhash pins an unsigned message to the validity window of this RPC.
func (client *Client) LatestBlockhash(ctx context.Context) (solana.Hash, uint64, error) {
	ctx, cancel := context.WithTimeout(ctx, rpcTimeout)
	defer cancel()
	if err := client.checkGenesis(ctx); err != nil {
		return solana.Hash{}, 0, err
	}
	type blockhashValue struct {
		Blockhash            string `json:"blockhash"`
		LastValidBlockHeight uint64 `json:"lastValidBlockHeight"`
	}
	_, value, err := rpcValue[blockhashValue](ctx, client, "getLatestBlockhash", rpcOptions{Commitment: "confirmed"})
	if err != nil {
		return solana.Hash{}, 0, err
	}
	blockhash, err := solana.HashFromBase58(value.Blockhash)
	if err != nil || blockhash == (solana.Hash{}) || value.LastValidBlockHeight == 0 {
		return solana.Hash{}, 0, ErrUnavailable
	}
	return blockhash, value.LastValidBlockHeight, nil
}

// LookupTableAddresses obtains the ordered active addresses of a finalized ALT.
// The message verifier independently checks the exact resolved accounts.
func (client *Client) LookupTableAddresses(ctx context.Context, table solana.PublicKey) (solana.PublicKeySlice, error) {
	if table.IsZero() {
		return nil, ErrInvalidLookupTables
	}
	ctx, cancel := context.WithTimeout(ctx, rpcTimeout)
	defer cancel()
	if err := client.checkGenesis(ctx); err != nil {
		return nil, err
	}
	slot, account, err := rpcValue[lookupTableAccountData](ctx, client, "getAccountInfo",
		table.String(), rpcOptions{Commitment: commitment, Encoding: "base64"})
	if err != nil {
		return nil, err
	}
	return activeLookupAddresses(&account, slot)
}
