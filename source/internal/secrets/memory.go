package secrets

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
)

// MemoryStore is an in-memory SecretStore test double with optional fault injection.
type MemoryStore struct {
	mu        sync.RWMutex
	entries   map[string][]byte
	forcedErr error
	ops       atomic.Int64
}

// NewMemoryStore constructs an empty in-memory SecretStore.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		entries: make(map[string][]byte),
	}
}

// SetForcedError causes subsequent operations to fail with err (pass nil to clear).
func (m *MemoryStore) SetForcedError(err error) {
	m.mu.Lock()
	m.forcedErr = err
	m.mu.Unlock()
}

// OpsCount returns the total number of Put/Get/Delete/List calls observed.
func (m *MemoryStore) OpsCount() int64 {
	return m.ops.Load()
}

func (m *MemoryStore) Put(ctx context.Context, id string, value *Secret) error {
	m.ops.Add(1)
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ValidateID(id); err != nil {
		return err
	}
	if value == nil {
		return errors.New("secrets: nil secret")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.forcedErr != nil {
		return m.forcedErr
	}
	if prev, ok := m.entries[id]; ok {
		Wipe(prev)
	}
	m.entries[id] = value.Bytes()
	return nil
}

func (m *MemoryStore) Get(ctx context.Context, id string) (*Secret, error) {
	m.ops.Add(1)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := ValidateID(id); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.forcedErr != nil {
		return nil, m.forcedErr
	}
	raw, ok := m.entries[id]
	if !ok {
		return nil, ErrNotFound
	}
	return New(raw), nil
}

func (m *MemoryStore) Delete(ctx context.Context, id string) error {
	m.ops.Add(1)
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ValidateID(id); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.forcedErr != nil {
		return m.forcedErr
	}
	if prev, ok := m.entries[id]; ok {
		Wipe(prev)
		delete(m.entries, id)
	}
	return nil
}

func (m *MemoryStore) List(ctx context.Context) ([]string, error) {
	m.ops.Add(1)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.forcedErr != nil {
		return nil, m.forcedErr
	}
	ids := make([]string, 0, len(m.entries))
	for id := range m.entries {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids, nil
}
