package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// GetWalletRPCToken returns the wallet RPC relay's path token, or ErrNotFound.
func (s *Store) GetWalletRPCToken(ctx context.Context) (string, error) {
	var token string
	err := s.db.QueryRowContext(ctx, `SELECT token FROM wallet_rpc WHERE id = 1`).Scan(&token)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("store: get wallet rpc token: %w", err)
	}
	return token, nil
}

// CreateWalletRPCToken saves token as the wallet RPC relay's path token unless one exists,
// and returns the saved token.
func (s *Store) CreateWalletRPCToken(ctx context.Context, token string) (string, error) {
	if _, err := s.db.ExecContext(ctx, `INSERT INTO wallet_rpc (id, token) VALUES (1, ?)
		ON CONFLICT(id) DO NOTHING`, token); err != nil {
		return "", fmt.Errorf("store: create wallet rpc token: %w", err)
	}
	return s.GetWalletRPCToken(ctx)
}

// WalletBrowserTor reports whether the wallet browser opens through Tor (DA-83).
func (s *Store) WalletBrowserTor(ctx context.Context) (bool, error) {
	var on int
	err := s.db.QueryRowContext(ctx, `SELECT enabled FROM wallet_browser_tor WHERE id = 1`).Scan(&on)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: get wallet browser tor: %w", err)
	}
	return on == 1, nil
}

// SetWalletBrowserTor saves whether the wallet browser opens through Tor.
func (s *Store) SetWalletBrowserTor(ctx context.Context, on bool) error {
	v := 0
	if on {
		v = 1
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO wallet_browser_tor (id, enabled) VALUES (1, ?)
		ON CONFLICT(id) DO UPDATE SET enabled = excluded.enabled`, v); err != nil {
		return fmt.Errorf("store: set wallet browser tor: %w", err)
	}
	return nil
}
