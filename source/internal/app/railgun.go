package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"strconv"
	"strings"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/railgun"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
)

// Railgun wallet custody (DA-52). The mnemonic is generated here, kept in the Keychain,
// shown only in native dialogs marked Sensitive, and never reaches the WebView, the model,
// SQLite or logs. Go strings cannot be wiped, so copies of the phrase may stay in process
// memory until collected; key bytes the code owns are cleared after use. The Railgun engine in the wallet bridge page receives only derived key material
// for one operation (railgunKeys).

// RailgunWalletRequest takes no parameters.
type RailgunWalletRequest struct{}

// RailgunWalletView is the active wallet's Railgun wallet as the UI shows it.
type RailgunWalletView struct {
	Supported bool `json:"supported"` // the active network has a Railgun deployment
	// Enabled is the user's opt-in to Railgun private payments. When off, the view
	// carries nothing else and no engine runs.
	Enabled   bool   `json:"enabled"`
	Exists    bool   `json:"exists"`
	ZkAddress string `json:"zkAddress,omitempty"`
	BackedUp  bool   `json:"backedUp"`
	ChainID   uint64 `json:"chainId,omitempty"`
	// Synced reports that the engine has run once, so shield and transfer are possible.
	Synced     bool  `json:"synced"`
	SyncedAtMs int64 `json:"syncedAtMs,omitempty"`
	// ScanComplete reports that a full scan finished once, so Balances are known.
	// ScanPercent is how far the last unfinished scan got in this app session, or -1.
	ScanComplete bool `json:"scanComplete"`
	ScanPercent  int  `json:"scanPercent"`
	// LastAttemptMs is when the last sync in this app session ended, complete or not.
	LastAttemptMs int64 `json:"lastAttemptMs,omitempty"`
	// ShieldAssets are the assets the wallet can shield; TransferAssets the ones it
	// can send privately (shielded ETH is WETH).
	ShieldAssets   []string `json:"shieldAssets,omitempty"`
	TransferAssets []string `json:"transferAssets,omitempty"`
	// Operation is the newest private shield or transfer, running or ended. Others are
	// the older ones the app still follows or that ended recently, newest first (DA-81).
	Operation *RailgunOperationView  `json:"operation,omitempty"`
	Others    []RailgunOperationView `json:"others,omitempty"`
	// Engine reports the background engine (DA-54) when this host runs one.
	Engine   *RailgunEngineView     `json:"engine,omitempty"`
	Balances []RailgunBalanceUIView `json:"balances,omitempty"`
	Settings *RailgunSettingsView   `json:"settings,omitempty"`
}

// RailgunBalanceUIView is one private balance in token units.
type RailgunBalanceUIView struct {
	Asset     string `json:"asset"`
	Spendable string `json:"spendable"`
	Total     string `json:"total"`
}

// railgunSecretRef is the Keychain item of the account's Railgun phrase. It is a kept ID,
// so the phrase outlives its row: turning private payments back on, or creating the wallet
// again after the database is lost, finds and reuses it.
func railgunSecretRef(chainID core.ChainID, owner core.Address) string {
	return secrets.KeptID("railgun-wallet:" + strconv.FormatUint(uint64(chainID), 10) + ":" + owner.LowerHex())
}

// railgunLegacyRef is the item name wallets used before the kept name. The orphan sweep
// deletes it once no row references it.
func railgunLegacyRef(chainID core.ChainID, owner core.Address) string {
	sum := sha256.Sum256([]byte("railgun-wallet:" + strconv.FormatUint(uint64(chainID), 10) + ":" + owner.LowerHex()))
	return hex.EncodeToString(sum[:16])
}

// restoreRailgunWallet links the account's saved phrase to a wallet row. It adds the row
// when the phrase is in the Keychain but the row is gone, and moves a row's phrase from the
// legacy item to the kept one. It reports whether the account has a wallet afterwards. A
// Keychain error is returned, never read as "no phrase", so no caller overwrites a phrase.
func (a *API) restoreRailgunWallet(ctx context.Context, chainID core.ChainID, owner core.Address) (bool, error) {
	if a.secrets == nil {
		return false, mapKeychainAPIError(secrets.ErrUnavailable)
	}
	keep, legacy := railgunSecretRef(chainID, owner), railgunLegacyRef(chainID, owner)
	cid, own := uint64(chainID), owner.Checksum()
	found := false
	err := a.store.Locker().WithLock(ctx, func() error {
		w, err := a.store.GetRailgunWallet(ctx, cid, own)
		if err == nil && w.SecretRef == keep {
			found = true
			return nil
		}
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		from := w.SecretRef
		if from == "" {
			from = keep
		}
		sec, gErr := a.secrets.Get(ctx, from)
		if errors.Is(gErr, secrets.ErrNotFound) && w.SecretRef == "" {
			from = legacy
			sec, gErr = a.secrets.Get(ctx, from)
		}
		if errors.Is(gErr, secrets.ErrNotFound) && w.SecretRef == "" {
			return nil // no saved phrase: the caller may create a wallet
		}
		a.updateKeychainStatus(gErr)
		if gErr != nil {
			return mapKeychainAPIError(gErr)
		}
		defer sec.Zero()
		if from != keep {
			if err := a.secrets.Put(ctx, keep, sec); err != nil {
				a.updateKeychainStatus(err)
				return mapKeychainAPIError(err)
			}
		}
		if w.SecretRef != "" {
			found = true
			return a.store.SetRailgunSecretRef(ctx, cid, own, keep)
		}
		raw := sec.Bytes()
		defer clear(raw)
		keys, err := railgun.DeriveKeys(strings.TrimSpace(string(raw)), 0)
		if err != nil {
			return NewError("railgun_phrase_invalid", "The Railgun recovery phrase saved in the Keychain is not valid. Nothing was changed.")
		}
		vpub := hex.EncodeToString(keys.ViewingPublicKey())
		keys.Zero()
		if err := a.store.AddRailgunWallet(ctx, store.RailgunWallet{
			ChainID: cid, Owner: own, SecretRef: keep, ViewingPublicKey: vpub, CreatedAtMs: a.clock().UnixMilli(),
		}); err != nil {
			return err
		}
		found = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return found, nil
}

// GetRailgunWallet reports whether the connected account has a Railgun wallet here.
func (a *API) GetRailgunWallet(ctx context.Context, _ RailgunWalletRequest) (RailgunWalletView, error) {
	scope, err := a.grantScope(ctx)
	if err != nil {
		return RailgunWalletView{}, err
	}
	view := RailgunWalletView{Supported: scope.profile.ChainID == core.Sepolia, ChainID: uint64(scope.profile.ChainID)}
	enabled, err := a.store.RailgunEnabled(ctx)
	if err != nil {
		return RailgunWalletView{}, err
	}
	if view.Enabled = enabled; !enabled {
		return view, nil
	}
	w, err := a.store.GetRailgunWallet(ctx, uint64(scope.profile.ChainID), scope.owner.Checksum())
	if errors.Is(err, store.ErrNotFound) {
		return view, nil
	}
	if err != nil {
		return RailgunWalletView{}, err
	}
	if w.SecretRef != railgunSecretRef(scope.profile.ChainID, scope.owner) {
		// A wallet from before the kept Keychain name: move its phrase once. A failure
		// (locked Keychain) leaves the wallet usable and is tried again on the next read.
		_, _ = a.restoreRailgunWallet(ctx, scope.profile.ChainID, scope.owner)
	}
	view.Exists, view.ZkAddress, view.BackedUp = true, w.ZkAddress, w.BackedUpAtMs > 0
	view.Synced, view.SyncedAtMs = w.SpendingPublicKey != "", w.SyncedAtMs
	view.ScanComplete, view.ScanPercent = w.SyncedAtMs > 0, -1
	if p, ok := a.railgunScan.Load(scope.owner.Checksum()); ok {
		st := p.(railgunScanState)
		view.ScanPercent, view.LastAttemptMs = st.Percent, st.AtMs
	}
	if reg, err := registry.Load(scope.profile.ChainID); err == nil {
		view.ShieldAssets = []string{"ETH"}
		for _, t := range railgunTokens(reg) {
			view.TransferAssets = append(view.TransferAssets, t.Symbol)
			if t.Address != railgun.SepoliaWETH {
				view.ShieldAssets = append(view.ShieldAssets, t.Symbol)
			}
		}
	}
	if w.BalancesJSON != "" {
		var raw []railgunBalanceView
		if json.Unmarshal([]byte(w.BalancesJSON), &raw) == nil {
			if reg, err := registry.Load(scope.profile.ChainID); err == nil {
				for _, b := range raw {
					view.Balances = append(view.Balances, railgunBalanceForUI(reg, b))
				}
			}
		}
	}
	if s, err := a.store.GetRailgunSettings(ctx); err == nil {
		view.Settings = &RailgunSettingsView{POIURL: s.POIURL, IndexerEnabled: s.IndexerEnabled}
	}
	if ops := a.railgunOperations(ctx, scope.owner.Checksum(), a.clock()); len(ops) > 0 {
		view.Operation, view.Others = &ops[0], ops[1:]
	}
	if eb, _, ok := a.railgunEnginePorts(); ok && scope.profile.ChainID == core.Sepolia {
		st := eb.EngineStatus()
		ev := &RailgunEngineView{Running: st.Running, Syncing: st.Syncing, Percent: st.Percent, Detail: st.Detail}
		if !st.LastSync.IsZero() {
			ev.LastSyncMs = st.LastSync.UnixMilli()
		}
		view.Engine = ev
	}
	return view, nil
}

// RailgunEngineView is the background engine's state for the UI.
type RailgunEngineView struct {
	Running    bool   `json:"running"`
	Syncing    bool   `json:"syncing"`
	Percent    int    `json:"percent"`
	Detail     string `json:"detail,omitempty"`
	LastSyncMs int64  `json:"lastSyncMs,omitempty"`
}

// railgunScanState is the outcome of the last sync attempt in this app session.
type railgunScanState struct {
	Percent int
	AtMs    int64
}

func railgunBalanceForUI(reg registry.Registry, b railgunBalanceView) RailgunBalanceUIView {
	sym, decimals := b.Token, uint8(0)
	for _, t := range railgunTokens(reg) {
		if t.Address.Checksum() == b.Token {
			sym, decimals = t.Symbol, t.Decimals
		}
	}
	format := func(s string) string {
		v, ok := new(big.Int).SetString(s, 10)
		if !ok {
			return "0"
		}
		u, err := core.UnitsFromBigInt(v)
		if err != nil {
			return "0"
		}
		return u.FormatDecimals(decimals)
	}
	return RailgunBalanceUIView{Asset: sym, Spendable: format(b.Spendable), Total: format(b.Total)}
}

// CreateRailgunWallet generates a Railgun mnemonic for the connected account on Sepolia,
// stores it in the Keychain, and shows it once in a native dialog for backup.
func (a *API) CreateRailgunWallet(ctx context.Context, _ RailgunWalletRequest) (RailgunWalletView, error) {
	scope, err := a.grantScope(ctx)
	if err != nil {
		return RailgunWalletView{}, err
	}
	if scope.profile.ChainID != core.Sepolia {
		return RailgunWalletView{}, NewError("railgun_unsupported_network", "Railgun private payments run on Sepolia only.")
	}
	if err := a.requireRailgunEnabled(ctx); err != nil {
		return RailgunWalletView{}, err
	}
	if err := a.requirePrompter(); err != nil {
		return RailgunWalletView{}, err
	}
	if a.secrets == nil {
		return RailgunWalletView{}, mapKeychainAPIError(secrets.ErrUnavailable)
	}
	chainID, owner := uint64(scope.profile.ChainID), scope.owner.Checksum()
	if _, err := a.store.GetRailgunWallet(ctx, chainID, owner); err == nil {
		return RailgunWalletView{}, NewError("railgun_wallet_exists", "This account already has a Railgun wallet on Sepolia.")
	} else if !errors.Is(err, store.ErrNotFound) {
		return RailgunWalletView{}, err
	}
	// The account's phrase may still be in the Keychain (its row was lost with the database):
	// use it again instead of writing a new phrase over it.
	if restored, err := a.restoreRailgunWallet(ctx, scope.profile.ChainID, scope.owner); err != nil {
		return RailgunWalletView{}, err
	} else if restored {
		return a.GetRailgunWallet(ctx, RailgunWalletRequest{})
	}
	ok, err := a.prompter.Confirm(ctx, ConfirmRequest{
		Title:        "Create a Railgun private wallet?",
		Message:      "A new recovery phrase is created on this Mac and kept in the Keychain. It controls your private balance.",
		Detail:       "The next dialog shows the phrase once. Write it down and keep it offline. Anyone with it can spend your private funds.",
		ConfirmLabel: "Create", CancelLabel: "Cancel",
	})
	if err != nil {
		return RailgunWalletView{}, NewError("prompt_failed", "The confirmation dialog failed.")
	}
	if !ok {
		return RailgunWalletView{}, NewError("approval_declined", "No Railgun wallet was created.")
	}
	mnemonic, err := railgun.NewMnemonic()
	if err != nil {
		return RailgunWalletView{}, err
	}
	keys, err := railgun.DeriveKeys(mnemonic, 0)
	if err != nil {
		return RailgunWalletView{}, err
	}
	vpub := hex.EncodeToString(keys.ViewingPublicKey())
	keys.Zero()
	ref := railgunSecretRef(scope.profile.ChainID, scope.owner)
	sec := secrets.New([]byte(mnemonic))
	defer sec.Zero()
	// The Keychain item and its row commit under the data-directory lock, so startup
	// orphan cleanup never sees one without the other (DA-08).
	err = a.store.Locker().WithLock(ctx, func() error {
		// Check again under the lock: a concurrent create must not overwrite the
		// Keychain item of a wallet that already has a row.
		if _, err := a.store.GetRailgunWallet(ctx, chainID, owner); err == nil {
			return NewError("railgun_wallet_exists", "This account already has a Railgun wallet on Sepolia.")
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if err := a.secrets.Put(ctx, ref, sec); err != nil {
			return err
		}
		if err := a.store.AddRailgunWallet(ctx, store.RailgunWallet{
			ChainID: chainID, Owner: owner, SecretRef: ref, ViewingPublicKey: vpub, CreatedAtMs: a.clock().UnixMilli(),
		}); err != nil {
			_ = a.secrets.Delete(context.WithoutCancel(ctx), ref)
			return err
		}
		return nil
	})
	if err != nil {
		a.updateKeychainStatus(err)
		return RailgunWalletView{}, err
	}
	if err := a.showRailgunPhrase(ctx, chainID, owner, mnemonic); err != nil {
		return RailgunWalletView{}, err
	}
	return a.GetRailgunWallet(ctx, RailgunWalletRequest{})
}

// showRailgunPhrase shows the phrase in a Sensitive native dialog and records the backup
// when the user confirms it.
func (a *API) showRailgunPhrase(ctx context.Context, chainID uint64, owner, mnemonic string) error {
	saved, err := a.prompter.Confirm(ctx, ConfirmRequest{
		Title:        "Your Railgun recovery phrase",
		Message:      "Write these 12 words down in order and keep them offline.",
		Detail:       mnemonic,
		ConfirmLabel: "I wrote it down", CancelLabel: "Later",
		Sensitive: true,
	})
	if err != nil || !saved {
		return nil // the wallet stays "not backed up"; ShowRailgunRecoveryPhrase shows it again
	}
	return a.store.MarkRailgunBackedUp(ctx, chainID, owner, a.clock().UnixMilli())
}

// ShowRailgunRecoveryPhrase shows the connected account's Railgun recovery phrase again,
// after a native confirmation, in a Sensitive native dialog.
func (a *API) ShowRailgunRecoveryPhrase(ctx context.Context, _ RailgunWalletRequest) (RailgunWalletView, error) {
	scope, err := a.grantScope(ctx)
	if err != nil {
		return RailgunWalletView{}, err
	}
	if err := a.requirePrompter(); err != nil {
		return RailgunWalletView{}, err
	}
	if a.secrets == nil {
		return RailgunWalletView{}, mapKeychainAPIError(secrets.ErrUnavailable)
	}
	chainID, owner := uint64(scope.profile.ChainID), scope.owner.Checksum()
	w, err := a.store.GetRailgunWallet(ctx, chainID, owner)
	if err != nil {
		return RailgunWalletView{}, err
	}
	ok, err := a.prompter.Confirm(ctx, ConfirmRequest{
		Title:        "Show your Railgun recovery phrase?",
		Message:      "Anyone who sees it can spend your private funds. Make sure no one is watching your screen.",
		ConfirmLabel: "Show", CancelLabel: "Cancel",
	})
	if err != nil || !ok {
		return RailgunWalletView{}, NewError("approval_declined", "The recovery phrase was not shown.")
	}
	sec, err := a.secrets.Get(ctx, w.SecretRef)
	a.updateKeychainStatus(err)
	if err != nil {
		return RailgunWalletView{}, mapKeychainAPIError(err)
	}
	raw := sec.Bytes()
	phrase := string(raw)
	clear(raw)
	sec.Zero()
	if err := a.showRailgunPhrase(ctx, chainID, owner, phrase); err != nil {
		return RailgunWalletView{}, err
	}
	return a.GetRailgunWallet(ctx, RailgunWalletRequest{})
}

// railgunKeys derives the Railgun keys of the connected account's wallet for one
// operation. Callers pass on only the part the operation needs and Zero the rest.
func (a *API) railgunKeys(ctx context.Context, chainID core.ChainID, owner core.Address) (railgun.Keys, error) {
	if a.secrets == nil {
		return railgun.Keys{}, mapKeychainAPIError(secrets.ErrUnavailable)
	}
	w, err := a.store.GetRailgunWallet(ctx, uint64(chainID), owner.Checksum())
	if err != nil {
		return railgun.Keys{}, err
	}
	sec, err := a.secrets.Get(ctx, w.SecretRef)
	a.updateKeychainStatus(err)
	if err != nil {
		return railgun.Keys{}, mapKeychainAPIError(err)
	}
	defer sec.Zero()
	raw := sec.Bytes()
	defer clear(raw)
	keys, err := railgun.DeriveKeys(strings.TrimSpace(string(raw)), 0)
	if err != nil {
		return railgun.Keys{}, err
	}
	if hex.EncodeToString(keys.ViewingPublicKey()) != w.ViewingPublicKey {
		keys.Zero()
		return railgun.Keys{}, NewError("railgun_key_mismatch", "The Railgun key in the Keychain does not match this wallet.")
	}
	return keys, nil
}
