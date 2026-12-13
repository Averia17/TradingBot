package jupiter_autotrade

import (
	"context"
	"slices"
	"strconv"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/solana_balance"
)

const USDCMint = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"
const NVDAxMint = solana_balance.XStockNVDAMint

func ReadWallet(ctx context.Context, client *solana_balance.Client) (Wallet, error) {
	snapshot, err := client.Balances(ctx, true)
	if err != nil {
		return Wallet{}, err
	}
	return WalletFromSnapshot(snapshot)
}

// WalletFromSnapshot projects only the verified route's canonical accounts.
// Other funded accounts of these mints make this partial view ambiguous.
func WalletFromSnapshot(snapshot solana_balance.Snapshot) (Wallet, error) {
	return walletForMint(snapshot, NVDAxMint)
}

// SelectWallet reconstructs the projection for a legacy approval created
// before the decision and its mint were persisted together.
func SelectWallet(snapshot solana_balance.Snapshot, mints []string, slot time.Time) (Wallet, error) {
	if len(mints) == 0 || slot.IsZero() || slot.Unix() < 0 {
		return Wallet{}, ErrWalletNotReady
	}
	next := int((slot.Unix() / int64(time.Hour/time.Second)) % int64(len(mints)))
	return projectPortfolio(snapshot, mints, mints[next])
}

// PortfolioWallet uses a stable projection for a flat account. The selected
// trade later resolves its own wallet projection using the model's mint.
func PortfolioWallet(snapshot solana_balance.Snapshot, mints []string) (Wallet, error) {
	if len(mints) == 0 {
		return WalletFromSnapshot(snapshot)
	}
	return projectPortfolio(snapshot, mints, mints[0])
}

func projectPortfolio(snapshot solana_balance.Snapshot, mints []string, anchor string) (Wallet, error) {
	var selected, held Wallet
	assets := make(map[string]Wallet, len(mints))
	for index, mint := range mints {
		if !solana_balance.IsXStockMint(mint) || slices.Contains(mints[:index], mint) {
			return Wallet{}, ErrWalletNotReady
		}
		wallet, err := walletForMint(snapshot, mint)
		if err != nil {
			return Wallet{}, err
		}
		if wallet.NVDAx != 0 {
			if held.AssetMint != "" {
				return Wallet{}, ErrWalletNotReady
			}
			held = wallet
		}
		assets[mint] = wallet
		if mint == anchor {
			selected = wallet
		}
	}
	if held.AssetMint != "" {
		return held, nil
	}
	selected.assets = assets
	return selected, nil
}

func (wallet Wallet) forAsset(mint string) (Wallet, bool) {
	if mint == "" || mint == wallet.AssetMint {
		return wallet, true
	}
	selected, ok := wallet.assets[mint]
	return selected, ok
}

// AssetSnapshotSHA256 returns the frozen wallet projection for an eligible mint.
func (wallet Wallet) AssetSnapshotSHA256(mint string) string {
	selected, _ := wallet.forAsset(mint)
	return selected.SnapshotSHA256
}

func walletForMint(snapshot solana_balance.Snapshot, mint string) (Wallet, error) {
	owner, err := solana.PublicKeyFromBase58(snapshot.Owner)
	if err != nil || snapshot.Network != quotes.SolanaMainnet || snapshot.Commitment != "finalized" {
		return Wallet{}, ErrWalletNotReady
	}
	native, err := strconv.ParseUint(snapshot.Native.AmountLamports, 10, 64)
	if err != nil || snapshot.Native.Slot == 0 {
		return Wallet{}, ErrWalletNotReady
	}
	usdc, usdcSlot, ok := canonicalAmount(snapshot, owner, USDCMint, solana.TokenProgramID, 6)
	if !ok {
		return Wallet{}, ErrWalletNotReady
	}
	nvda, nvdaSlot, ok := canonicalAmount(snapshot, owner, mint, solana.Token2022ProgramID, 8)
	if !ok {
		return Wallet{}, ErrWalletNotReady
	}
	wallet := Wallet{Owner: snapshot.Owner, AssetMint: mint, ObservedAt: snapshot.ObservedAt, SOL: native, SOLSlot: snapshot.Native.Slot,
		USDC: usdc, USDCTokenSlot: usdcSlot, NVDAx: nvda, NVDAxTokenSlot: nvdaSlot}
	wallet.SnapshotSHA256 = walletFingerprint(wallet)
	return wallet, nil
}

func canonicalAmount(snapshot solana_balance.Snapshot, owner solana.PublicKey, mint string, program solana.PublicKey, decimals uint8) (uint64, uint64, bool) {
	ata, _, err := solana.FindAssociatedTokenAddressWithProgram(owner, solana.MustPublicKeyFromBase58(mint), program)
	if err != nil {
		return 0, 0, false
	}
	var amount, slot uint64
	for _, group := range snapshot.TokenPrograms {
		if group.ProgramID != program.String() {
			continue
		}
		for _, account := range group.Accounts {
			if account.Mint != mint {
				continue
			}
			value, err := strconv.ParseUint(account.AmountRaw, 10, 64)
			if err != nil || (account.Address != ata.String() && value != 0) {
				return 0, 0, false
			}
			if account.Address == ata.String() {
				if slot != 0 || account.Decimals != decimals || account.State != "initialized" {
					return 0, 0, false
				}
				amount, slot = value, group.Slot
			}
		}
	}
	return amount, slot, slot != 0
}
