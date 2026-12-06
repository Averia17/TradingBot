package jobs

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"tradingbot/trading-api/internal/contract"
)

var ErrWatchlistFull = errors.New("portfolio watchlist target limit reached")

type WatchSecurity struct {
	Symbol     string `json:"symbol"`
	SecurityID string `json:"security_id"`
}

type Watchlist struct {
	Revision   int64           `json:"revision"`
	Securities []WatchSecurity `json:"securities"`
}

type WatchlistChange struct {
	RequestID  string
	Action     string
	Symbol     string
	SecurityID string
	Capacity   int
}

func (s *Store) SeedPortfolioWatchlist(ctx context.Context, account string, securities []WatchSecurity) error {
	list := append([]WatchSecurity{}, securities...)
	sortWatchlist(list)
	_, err := s.pool.Exec(ctx, `INSERT INTO research_portfolio_watchlists (account_id, securities)
		VALUES ($1, $2) ON CONFLICT (account_id) DO NOTHING`, account, list)
	return err
}

func (s *Store) PortfolioWatchlist(ctx context.Context, account string) (Watchlist, error) {
	var list Watchlist
	err := s.pool.QueryRow(ctx, `SELECT revision, securities FROM research_portfolio_watchlists WHERE account_id=$1`,
		account).Scan(&list.Revision, &list.Securities)
	return list, err
}

// ChangePortfolioWatchlist serializes mutations per account and records accepted
// requests so a Telegram redelivery cannot undo a later change. A new addition
// without a resolved identity returns ErrNotFound for the caller to validate.
func (s *Store) ChangePortfolioWatchlist(ctx context.Context, account string, change WatchlistChange) (Watchlist, string, error) {
	if !paperDispatchUUID.MatchString(change.RequestID) || contract.CheckSymbols([]string{change.Symbol}) != nil ||
		(change.Action != "add" && change.Action != "remove") ||
		(change.SecurityID != "" && (change.Action != "add" || !reportSecurityID.MatchString(change.SecurityID))) {
		return Watchlist{}, "", ErrConflict
	}
	tx, err := s.beginWrite(ctx)
	if err != nil {
		return Watchlist{}, "", err
	}
	defer rollback(tx)
	var list Watchlist
	err = tx.QueryRow(ctx, `SELECT revision, securities FROM research_portfolio_watchlists
		WHERE account_id=$1 FOR UPDATE`, account).Scan(&list.Revision, &list.Securities)
	if err != nil {
		return Watchlist{}, "", err
	}
	var action, symbol string
	err = tx.QueryRow(ctx, `SELECT action, symbol FROM research_portfolio_watchlist_changes WHERE account_id=$1 AND request_id=$2`,
		account, change.RequestID).Scan(&action, &symbol)
	if err == nil {
		if action != change.Action || symbol != change.Symbol {
			return Watchlist{}, "", ErrConflict
		}
		return list, "replayed", nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Watchlist{}, "", err
	}
	index := slices.IndexFunc(list.Securities, func(entry WatchSecurity) bool { return entry.Symbol == change.Symbol })
	status := "unchanged"
	var identity *string
	switch {
	case change.Action == "add" && index < 0:
		if change.SecurityID == "" {
			return Watchlist{}, "", ErrNotFound
		}
		if len(list.Securities) >= min(change.Capacity, MaxPortfolioResearchTargets) {
			return Watchlist{}, "", ErrWatchlistFull
		}
		for _, entry := range list.Securities {
			if entry.SecurityID == change.SecurityID {
				return Watchlist{}, "", ErrConflict
			}
		}
		list.Securities = append(list.Securities, WatchSecurity{change.Symbol, change.SecurityID})
		sortWatchlist(list.Securities)
		status, identity = "added", &change.SecurityID
	case change.Action == "remove" && index >= 0:
		removed := list.Securities[index].SecurityID
		list.Securities = slices.Delete(list.Securities, index, index+1)
		status, identity = "removed", &removed
	}
	if status != "unchanged" {
		list.Revision++
		if _, err := tx.Exec(ctx, `UPDATE research_portfolio_watchlists SET revision=$2, securities=$3 WHERE account_id=$1`,
			account, list.Revision, list.Securities); err != nil {
			return Watchlist{}, "", err
		}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO research_portfolio_watchlist_changes (account_id, request_id, action, symbol, security_id, revision)
		VALUES ($1, $2, $3, $4, $5, $6)`, account, change.RequestID, change.Action, change.Symbol, identity, list.Revision); err != nil {
		return Watchlist{}, "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return Watchlist{}, "", err
	}
	return list, status, nil
}

func sortWatchlist(list []WatchSecurity) {
	slices.SortFunc(list, func(a, b WatchSecurity) int { return strings.Compare(a.Symbol, b.Symbol) })
}
