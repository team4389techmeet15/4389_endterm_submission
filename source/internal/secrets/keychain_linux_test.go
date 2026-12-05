//go:build linux

package secrets

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// Skips when no Secret Service (GNOME Keyring, KWallet, KeePassXC) is reachable, for example in CI.
func TestLinuxSecretServiceSingleItemAndTwoDirIsolation(t *testing.T) {
	ctx := context.Background()
	suffix, err := NewID()
	if err != nil {
		t.Fatal(err)
	}
	service := "org.accesslayer.desktop.test." + suffix[:12]

	base := t.TempDir()
	dirA := filepath.Join(base, "dirA")
	dirB := filepath.Join(base, "dirB")
	for _, d := range []string{dirA, dirB} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	storeA, err := NewLinuxSecretStoreWithService(service, dirA)
	if err != nil {
		t.Fatal(err)
	}
	storeB, err := NewLinuxSecretStoreWithService(service, dirB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = storeA.PurgePhysicalItem()
		_ = storeB.PurgePhysicalItem()
	})

	ids, err := storeA.List(ctx)
	if errors.Is(err, ErrUnavailable) || errors.Is(err, ErrLocked) || errors.Is(err, ErrUserDenied) {
		t.Skipf("no usable Secret Service: %v", err)
	}
	if err != nil || len(ids) != 0 {
		t.Fatalf("initial List = %v, %v", ids, err)
	}

	id1, _ := NewID()
	id2, _ := NewID()
	idB, _ := NewID()
	if _, err := storeA.Get(ctx, id1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing Get err = %v, want ErrNotFound", err)
	}
	if err := storeA.Put(ctx, id1, New([]byte("synthetic-key-a1"))); err != nil {
		t.Fatalf("Put id1: %v", err)
	}
	if err := storeA.Put(ctx, id2, New([]byte("synthetic-key-a2"))); err != nil {
		t.Fatalf("Put id2: %v", err)
	}
	if err := storeB.Put(ctx, idB, New([]byte("synthetic-key-b"))); err != nil {
		t.Fatalf("Put idB: %v", err)
	}

	got, err := storeA.Get(ctx, id1)
	if err != nil {
		t.Fatal(err)
	}
	if string(got.Bytes()) != "synthetic-key-a1" {
		t.Fatal("round trip returned the wrong value")
	}
	if _, err := storeA.Get(ctx, idB); !errors.Is(err, ErrNotFound) {
		t.Fatalf("dirA must not see dirB secrets, err = %v", err)
	}
	listed, err := storeA.List(ctx)
	if err != nil || !slices.Equal(listed, sortedPair(id1, id2)) {
		t.Fatalf("List = %v, %v", listed, err)
	}

	if err := storeA.Delete(ctx, id1); err != nil {
		t.Fatal(err)
	}
	if _, err := storeA.Get(ctx, id1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted Get err = %v, want ErrNotFound", err)
	}
	if err := storeA.Delete(ctx, id2); err != nil {
		t.Fatal(err)
	}
	if ids, err := storeA.List(ctx); err != nil || len(ids) != 0 {
		t.Fatalf("List after deleting all = %v, %v", ids, err)
	}
}

func sortedPair(a, b string) []string {
	out := []string{a, b}
	slices.Sort(out)
	return out
}
