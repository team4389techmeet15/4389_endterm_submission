package session

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"accesslayer/internal/core"
)

var (
	ErrNonceStoreUnavailable = errors.New("session: nonce store unavailable")
	ErrNonceChanged          = errors.New("session: nonce changed before signing was recorded")
	ErrUnresolvedBroadcast   = errors.New("session: resolve the previous broadcast before signing another transaction")
	ErrAlreadyDispatched     = errors.New("session: payment was already dispatched")
	ErrPendingAllowance      = errors.New("session: pending payments exceed the grant allowance")
	ErrGrantRevoking         = errors.New("session: grant revoke is already in flight")
)

// AllowanceSpend reserves part of a grant allowance while a signed redemption
// is in flight. The on-chain enforcer remains authoritative for mined spends.
type AllowanceSpend struct {
	GrantHash [32]byte
	Amount    core.Units
	Limit     core.Units
}

// PendingTx holds signed bytes before broadcast so the same transaction can be
// recovered after a crash or an ambiguous RPC response.
type PendingTx struct {
	ChainID        core.ChainID
	Signer         core.Address
	Nonce          uint64
	TxHash         [32]byte
	PayloadHash    [32]byte
	RecordID       string
	GrantIDs       []string
	DispatchKeys   []string
	IntentEvidence [32]byte
	Allowance      *AllowanceSpend
	RawTx          []byte
	GasLimit       uint64
	GasFeeCap      core.Units
	GasTipCap      core.Units
	StagedAt       time.Time
	Acknowledged   bool
}

// NonceState holds the next local nonce and the unmined signed transactions.
type NonceState struct {
	ChainID   core.ChainID
	Signer    core.Address
	NextNonce uint64
	Pending   []PendingTx
}

// NonceStore must stage signed bytes and advance the nonce atomically. An
// unacknowledged transaction blocks later staging until recovered or mined.
type NonceStore interface {
	LoadNonceState(ctx context.Context, chainID core.ChainID, signer core.Address) (NonceState, error)
	StageTransaction(ctx context.Context, tx PendingTx, latestOnchain uint64) error
	AcknowledgeTransaction(ctx context.Context, chainID core.ChainID, signer core.Address, nonce uint64, hash [32]byte) error
	MarkConfirmed(ctx context.Context, chainID core.ChainID, signer core.Address, latestOnchain uint64) error
	HasDispatchKey(ctx context.Context, chainID core.ChainID, signer core.Address, key string) (bool, error)
}

// CheckStage checks the nonce and unresolved broadcasts against a store snapshot.
// Implementations call it inside the transaction that stages the signed bytes.
func (s NonceState) CheckStage(tx PendingTx, latestOnchain uint64) error {
	if err := tx.ChainID.Validate(); err != nil {
		return err
	}
	if tx.ChainID != s.ChainID || tx.Signer != s.Signer || tx.Signer.IsZero() ||
		tx.TxHash == ([32]byte{}) || tx.PayloadHash == ([32]byte{}) || len(tx.RawTx) == 0 ||
		tx.StagedAt.IsZero() || tx.Acknowledged || tx.Nonce == ^uint64(0) {
		return ErrInvalidRequest
	}
	for _, pending := range s.Pending {
		if pending.Nonce >= latestOnchain && !pending.Acknowledged {
			return ErrUnresolvedBroadcast
		}
	}
	for i, key := range tx.DispatchKeys {
		if key == "" || slices.Contains(tx.DispatchKeys[:i], key) {
			return ErrInvalidRequest
		}
	}
	if spend := tx.Allowance; spend != nil {
		if spend.GrantHash == ([32]byte{}) || spend.Amount.IsZero() || spend.Limit.IsZero() {
			return ErrInvalidRequest
		}
		total := spend.Amount.BigInt()
		for _, pending := range s.Pending {
			if previous := pending.Allowance; pending.Nonce >= latestOnchain && previous != nil && previous.GrantHash == spend.GrantHash {
				total.Add(total, previous.Amount.BigInt())
			}
		}
		if total.Cmp(spend.Limit.BigInt()) > 0 {
			return ErrPendingAllowance
		}
	}
	if tx.Nonce != max(s.NextNonce, latestOnchain) {
		return ErrNonceChanged
	}
	return nil
}

type nonceKey struct {
	chainID core.ChainID
	signer  core.Address
}

// MemNonceStore implements NonceStore for tests and in-memory fixtures.
type MemNonceStore struct {
	mu         sync.Mutex
	entries    map[nonceKey]NonceState
	dispatched map[nonceKey]map[string]struct{}
}

func NewMemNonceStore() *MemNonceStore {
	return &MemNonceStore{entries: make(map[nonceKey]NonceState), dispatched: make(map[nonceKey]map[string]struct{})}
}

func (m *MemNonceStore) state(chainID core.ChainID, signer core.Address) NonceState {
	if state, ok := m.entries[nonceKey{chainID, signer}]; ok {
		return state
	}
	return NonceState{ChainID: chainID, Signer: signer}
}

func (m *MemNonceStore) LoadNonceState(ctx context.Context, chainID core.ChainID, signer core.Address) (NonceState, error) {
	if err := ctx.Err(); err != nil {
		return NonceState{}, err
	}
	if err := chainID.Validate(); err != nil {
		return NonceState{}, err
	}
	if signer.IsZero() {
		return NonceState{}, ErrInvalidRequest
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	state := m.state(chainID, signer)
	state.Pending = slices.Clone(state.Pending)
	for i := range state.Pending {
		state.Pending[i] = clonePending(state.Pending[i])
	}
	return state, nil
}

func (m *MemNonceStore) StageTransaction(ctx context.Context, tx PendingTx, latestOnchain uint64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	state := m.state(tx.ChainID, tx.Signer)
	if err := state.CheckStage(tx, latestOnchain); err != nil {
		return err
	}
	k := nonceKey{tx.ChainID, tx.Signer}
	keys := m.dispatched[k]
	for _, key := range tx.DispatchKeys {
		if _, exists := keys[key]; exists {
			return ErrAlreadyDispatched
		}
	}
	if keys == nil {
		keys = make(map[string]struct{})
		m.dispatched[k] = keys
	}
	for _, key := range tx.DispatchKeys {
		keys[key] = struct{}{}
	}
	state.NextNonce = tx.Nonce + 1
	state.Pending = append(state.Pending, clonePending(tx))
	m.entries[nonceKey{tx.ChainID, tx.Signer}] = state
	return nil
}

func clonePending(tx PendingTx) PendingTx {
	tx.RawTx = bytes.Clone(tx.RawTx)
	tx.GrantIDs = slices.Clone(tx.GrantIDs)
	tx.DispatchKeys = slices.Clone(tx.DispatchKeys)
	if tx.Allowance != nil {
		spend := *tx.Allowance
		tx.Allowance = &spend
	}
	return tx
}

func (m *MemNonceStore) HasDispatchKey(ctx context.Context, chainID core.ChainID, signer core.Address, key string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	_, exists := m.dispatched[nonceKey{chainID, signer}][key]
	return exists, nil
}

func (m *MemNonceStore) AcknowledgeTransaction(ctx context.Context, chainID core.ChainID, signer core.Address, nonce uint64, hash [32]byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	state := m.state(chainID, signer)
	for i := range state.Pending {
		if state.Pending[i].Nonce == nonce {
			if state.Pending[i].TxHash != hash {
				return ErrInvalidRequest
			}
			state.Pending[i].Acknowledged = true
			return nil
		}
	}
	if nonce < state.NextNonce {
		return nil
	}
	return ErrInvalidRequest
}

func (m *MemNonceStore) MarkConfirmed(ctx context.Context, chainID core.ChainID, signer core.Address, latestOnchain uint64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	state := m.state(chainID, signer)
	state.NextNonce = max(state.NextNonce, latestOnchain)
	state.Pending = slices.DeleteFunc(state.Pending, func(tx PendingTx) bool {
		return tx.Nonce < latestOnchain
	})
	m.entries[nonceKey{chainID, signer}] = state
	return nil
}
