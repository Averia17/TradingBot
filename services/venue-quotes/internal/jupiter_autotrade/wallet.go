package jupiter_autotrade

import (
	"strconv"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/solana_balance"
)

const USDCMint = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"
const NVDAxMint = solana_balance.XStockNVDAMint

// WalletFromSnapshot projects only the verified route's canonical accounts.
// Other funded accounts of these mints make this partial view ambiguous.
func WalletFromSnapshot(snapshot solana_balance.Snapshot) (Wallet, error) {
	wallet, owner, err := walletCash(snapshot)
	if err != nil {
		return Wallet{}, err
	}
	return walletForMint(snapshot, wallet, owner, NVDAxMint)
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
	base, owner, err := walletCash(snapshot)
	if err != nil {
		return Wallet{}, err
	}
	var held Wallet
	assets := make(map[string]Wallet, len(mints))
	for _, mint := range mints {
		if !solana_balance.IsXStockMint(mint) || assets[mint].AssetMint != "" {
			return Wallet{}, ErrWalletNotReady
		}
		wallet, err := walletForMint(snapshot, base, owner, mint)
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
	}
	if held.AssetMint != "" {
		return held, nil
	}
	selected := assets[anchor]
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

func walletCash(snapshot solana_balance.Snapshot) (Wallet, solana.PublicKey, error) {
	owner, err := solana.PublicKeyFromBase58(snapshot.Owner)
	if err != nil || snapshot.Network != quotes.SolanaMainnet || snapshot.Commitment != "finalized" {
		return Wallet{}, owner, ErrWalletNotReady
	}
	native, err := strconv.ParseUint(snapshot.Native.AmountLamports, 10, 64)
	if err != nil || snapshot.Native.Slot == 0 {
		return Wallet{}, owner, ErrWalletNotReady
	}
	usdc, usdcSlot, ok := canonicalAmount(snapshot, owner, USDCMint, solana.TokenProgramID, 6)
	if !ok {
		return Wallet{}, owner, ErrWalletNotReady
	}
	return Wallet{Owner: snapshot.Owner, ObservedAt: snapshot.ObservedAt, SOL: native, SOLSlot: snapshot.Native.Slot,
		USDC: usdc, USDCTokenSlot: usdcSlot}, owner, nil
}

func walletForMint(snapshot solana_balance.Snapshot, wallet Wallet, owner solana.PublicKey, mint string) (Wallet, error) {
	raw, slot, ok := canonicalAmount(snapshot, owner, mint, solana.Token2022ProgramID, 8)
	if !ok {
		return Wallet{}, ErrWalletNotReady
	}
	wallet.AssetMint, wallet.NVDAx, wallet.NVDAxTokenSlot = mint, raw, slot
	wallet.SnapshotSHA256 = walletFingerprint(wallet)
	return wallet, nil
}

func canonicalAmount(snapshot solana_balance.Snapshot, owner solana.PublicKey, mint string, program solana.PublicKey, decimals uint8) (uint64, uint64, bool) {
	ata, _, err := solana.FindAssociatedTokenAddressWithProgram(owner, solana.MustPublicKeyFromBase58(mint), program)
	if err != nil {
		return 0, 0, false
	}
	address, programID := ata.String(), program.String()
	var amount, slot uint64
	for _, group := range snapshot.TokenPrograms {
		if group.ProgramID != programID {
			continue
		}
		for _, account := range group.Accounts {
			if account.Mint != mint {
				continue
			}
			value, err := strconv.ParseUint(account.AmountRaw, 10, 64)
			if err != nil || (account.Address != address && value != 0) {
				return 0, 0, false
			}
			if account.Address == address {
				if slot != 0 || account.Decimals != decimals || account.State != "initialized" {
					return 0, 0, false
				}
				amount, slot = value, group.Slot
			}
		}
	}
	return amount, slot, slot != 0
}
