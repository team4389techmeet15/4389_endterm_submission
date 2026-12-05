package secrets

import (
	"context"
	"errors"
)

// orphan reports whether the sweep may delete id: no row references it and it is not kept.
func orphan(id string, refs map[string]struct{}) bool {
	_, referenced := refs[id]
	return !referenced && !IsKeptID(id)
}

// Locker serializes Keychain and SQLite state mutations under one exclusive lock (DA-08).
type Locker interface {
	WithLock(ctx context.Context, fn func() error) error
}

// Coordinator runs atomic flock-serialized Keychain + SQLite mutations and orphan GC.
type Coordinator struct {
	locker Locker
	store  SecretStore
}

// NewCoordinator wires a data-directory Locker and SecretStore.
func NewCoordinator(locker Locker, store SecretStore) *Coordinator {
	return &Coordinator{
		locker: locker,
		store:  store,
	}
}

// CommitWithSecret performs the DA-08 mutation protocol:
//  1. Acquire exclusive flock.
//  2. If newSecret != nil, allocate a fresh 128-bit ID and write it to SecretStore.
//     If newSecret == nil (anonymous loopback), SecretStore is never read or written.
//  3. Run commitDB(secretRef). If it fails, best-effort delete the newly inserted secret.
//  4. If newSecret != nil and referencedRefs != nil, best-effort prune unreferenced IDs.
//  5. Release flock.
func (c *Coordinator) CommitWithSecret(
	ctx context.Context,
	newSecret *Secret,
	commitDB func(secretRef string) error,
	referencedRefs func() (map[string]struct{}, error),
) (string, error) {
	if c == nil || c.locker == nil {
		return "", errors.New("secrets: coordinator missing locker")
	}
	if commitDB == nil {
		return "", errors.New("secrets: coordinator missing commitDB callback")
	}

	var assignedRef string
	err := c.locker.WithLock(ctx, func() error {
		if newSecret == nil {
			// Anonymous loopback models never touch Keychain (DA-08).
			return commitDB("")
		}
		if c.store == nil {
			return ErrUnavailable
		}

		ref, err := NewID()
		if err != nil {
			return err
		}
		if err := c.store.Put(ctx, ref, newSecret); err != nil {
			return err
		}

		if err := commitDB(ref); err != nil {
			_ = c.store.Delete(context.Background(), ref)
			return err
		}
		assignedRef = ref

		if referencedRefs != nil {
			c.pruneLockedBestEffort(ctx, referencedRefs)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return assignedRef, nil
}

// MutateAndPrune runs a DB mutation under flock and optionally prunes unreferenced secrets.
// When touchKeychain is false (e.g., removing an anonymous loopback model), Keychain is untouched.
func (c *Coordinator) MutateAndPrune(
	ctx context.Context,
	mutateDB func() error,
	referencedRefs func() (map[string]struct{}, error),
	touchKeychain bool,
) error {
	if c == nil || c.locker == nil {
		return errors.New("secrets: coordinator missing locker")
	}
	if mutateDB == nil {
		return errors.New("secrets: coordinator missing mutateDB callback")
	}
	return c.locker.WithLock(ctx, func() error {
		if err := mutateDB(); err != nil {
			return err
		}
		if touchKeychain && c.store != nil && referencedRefs != nil {
			c.pruneLockedBestEffort(ctx, referencedRefs)
		}
		return nil
	})
}

// PruneOrphans removes any Keychain logical IDs not referenced by SQLite under flock.
func (c *Coordinator) PruneOrphans(ctx context.Context, referencedRefs func() (map[string]struct{}, error)) (int, error) {
	if c == nil || c.locker == nil {
		return 0, errors.New("secrets: coordinator missing locker")
	}
	if c.store == nil || referencedRefs == nil {
		return 0, nil
	}
	var pruned int
	err := c.locker.WithLock(ctx, func() error {
		refs, err := referencedRefs()
		if err != nil {
			return err
		}
		ids, err := c.store.List(ctx)
		if err != nil {
			return err
		}
		for _, id := range ids {
			if orphan(id, refs) {
				if dErr := c.store.Delete(ctx, id); dErr != nil {
					return dErr
				}
				pruned++
			}
		}
		return nil
	})
	return pruned, err
}

func (c *Coordinator) pruneLockedBestEffort(ctx context.Context, referencedRefs func() (map[string]struct{}, error)) {
	refs, err := referencedRefs()
	if err != nil {
		return
	}
	ids, err := c.store.List(ctx)
	if err != nil {
		return
	}
	for _, id := range ids {
		if orphan(id, refs) {
			_ = c.store.Delete(ctx, id)
		}
	}
}
