package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"accesslayer/internal/core"
)

// RailgunWallet is the local record of one Railgun wallet (DA-52). The mnemonic is in
// the Keychain under SecretRef, never in SQLite.
type RailgunWallet struct {
	ChainID          uint64
	Owner            string
	SecretRef        string
	ZkAddress        string
	ViewingPublicKey string // hex, 32 bytes
	CreatedAtMs      int64
	BackedUpAtMs     int64
	// SpendingPublicKey is the engine-derived spending public key (128 hex), once known.
	SpendingPublicKey string
	BalancesJSON      string
	SyncedAtMs        int64
}

// RailgunSettings holds the Railgun network settings (DA-52).
type RailgunSettings struct {
	POIURL         string
	IndexerEnabled bool
}

// GetRailgunWallet returns the wallet for (chainID, owner), or ErrNotFound.
func (s *Store) GetRailgunWallet(ctx context.Context, chainID uint64, owner string) (RailgunWallet, error) {
	var w RailgunWallet
	err := s.db.QueryRowContext(ctx, `SELECT chain_id, owner, secret_ref, zk_address, viewing_public_key, created_at_ms, backed_up_at_ms,
		spending_public_key, balances_json, synced_at_ms
		FROM railgun_wallets WHERE chain_id = ? AND owner = ?`, chainID, owner).
		Scan(&w.ChainID, &w.Owner, &w.SecretRef, &w.ZkAddress, &w.ViewingPublicKey, &w.CreatedAtMs, &w.BackedUpAtMs,
			&w.SpendingPublicKey, &w.BalancesJSON, &w.SyncedAtMs)
	if errors.Is(err, sql.ErrNoRows) {
		return RailgunWallet{}, ErrNotFound
	}
	if err != nil {
		return RailgunWallet{}, fmt.Errorf("store: get railgun wallet: %w", err)
	}
	return w, nil
}

// AddRailgunWallet records a new wallet. Callers hold the data-directory lock so the
// Keychain write and this row commit together (DA-08).
func (s *Store) AddRailgunWallet(ctx context.Context, w RailgunWallet) error {
	if _, err := s.db.ExecContext(ctx, `INSERT INTO railgun_wallets (chain_id, owner, secret_ref, zk_address, viewing_public_key, created_at_ms, backed_up_at_ms)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, w.ChainID, w.Owner, w.SecretRef, w.ZkAddress, w.ViewingPublicKey, w.CreatedAtMs, w.BackedUpAtMs); err != nil {
		return fmt.Errorf("store: add railgun wallet: %w", err)
	}
	return nil
}

// SetRailgunAddress records the 0zk address the engine derived for a wallet.
func (s *Store) SetRailgunAddress(ctx context.Context, chainID uint64, owner, zkAddress string) error {
	if a, err := core.ParseZkAddress(zkAddress); err != nil || (a.ChainID != 0 && uint64(a.ChainID) != chainID) {
		return fmt.Errorf("store: invalid 0zk address")
	}
	return s.updateRailgun(ctx, `UPDATE railgun_wallets SET zk_address = ? WHERE chain_id = ? AND owner = ?`, zkAddress, chainID, owner)
}

// SetRailgunEngineState records what the engine reported: the 0zk address, the spending
// public key, and (when balances is non-empty) the balances JSON and sync time.
func (s *Store) SetRailgunEngineState(ctx context.Context, chainID uint64, owner, zkAddress, spendingPublicKey, balances string, syncedAtMs int64) error {
	if a, err := core.ParseZkAddress(zkAddress); err != nil || (a.ChainID != 0 && uint64(a.ChainID) != chainID) {
		return fmt.Errorf("store: invalid 0zk address")
	}
	if len(spendingPublicKey) != 128 || len(balances) > 8192 {
		return fmt.Errorf("store: invalid railgun engine state")
	}
	if balances == "" {
		return s.updateRailgun(ctx, `UPDATE railgun_wallets SET zk_address = ?, spending_public_key = ? WHERE chain_id = ? AND owner = ?`,
			zkAddress, spendingPublicKey, chainID, owner)
	}
	return s.updateRailgun(ctx, `UPDATE railgun_wallets SET zk_address = ?, spending_public_key = ?, balances_json = ?, synced_at_ms = ?
		WHERE chain_id = ? AND owner = ?`, zkAddress, spendingPublicKey, balances, syncedAtMs, chainID, owner)
}

// GetRailgunSettings returns the Railgun network settings.
func (s *Store) GetRailgunSettings(ctx context.Context) (RailgunSettings, error) {
	var r RailgunSettings
	err := s.db.QueryRowContext(ctx, `SELECT poi_url, indexer_enabled FROM railgun_settings WHERE id = 1`).Scan(&r.POIURL, &r.IndexerEnabled)
	if err != nil {
		return RailgunSettings{}, fmt.Errorf("store: get railgun settings: %w", err)
	}
	return r, nil
}

// SetRailgunSettings saves the Railgun network settings.
func (s *Store) SetRailgunSettings(ctx context.Context, r RailgunSettings) error {
	if len(r.POIURL) > 512 {
		return fmt.Errorf("store: invalid railgun settings")
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE railgun_settings SET poi_url = ?, indexer_enabled = ? WHERE id = 1`, r.POIURL, r.IndexerEnabled); err != nil {
		return fmt.Errorf("store: set railgun settings: %w", err)
	}
	return nil
}

// RailgunEnabled reports whether the user turned on Railgun private payments.
func (s *Store) RailgunEnabled(ctx context.Context) (bool, error) {
	var on bool
	if err := s.db.QueryRowContext(ctx, `SELECT enabled FROM railgun_settings WHERE id = 1`).Scan(&on); err != nil {
		return false, fmt.Errorf("store: get railgun enabled: %w", err)
	}
	return on, nil
}

// SetRailgunEnabled turns Railgun private payments on or off.
func (s *Store) SetRailgunEnabled(ctx context.Context, on bool) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE railgun_settings SET enabled = ? WHERE id = 1`, on); err != nil {
		return fmt.Errorf("store: set railgun enabled: %w", err)
	}
	return nil
}

// MarkRailgunBackedUp records when the user saw the mnemonic backup.
// SetRailgunSecretRef points a wallet at another Keychain item holding the same phrase.
// Callers hold the data-directory lock (DA-08).
func (s *Store) SetRailgunSecretRef(ctx context.Context, chainID uint64, owner, ref string) error {
	return s.updateRailgun(ctx, `UPDATE railgun_wallets SET secret_ref = ? WHERE chain_id = ? AND owner = ?`, ref, chainID, owner)
}

func (s *Store) MarkRailgunBackedUp(ctx context.Context, chainID uint64, owner string, atMs int64) error {
	return s.updateRailgun(ctx, `UPDATE railgun_wallets SET backed_up_at_ms = ? WHERE chain_id = ? AND owner = ?`, atMs, chainID, owner)
}

func (s *Store) updateRailgun(ctx context.Context, q string, args ...any) error {
	res, err := s.db.ExecContext(ctx, q, args...)
	if err != nil {
		return fmt.Errorf("store: update railgun wallet: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}
