package secrets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"accesslayer/internal/store"
)

func TestSecretRedactionAndWipe(t *testing.T) {
	raw := []byte("synthetic-secret-canary-987654321")
	s := Take(raw)
	for _, b := range raw {
		if b != 0 {
			t.Fatal("Take did not zero caller input slice")
		}
	}

	checks := []string{
		s.String(),
		s.GoString(),
		(*s).String(),
		(*s).GoString(),
		fmt.Sprintf("%s", s),
		fmt.Sprintf("%v", s),
		fmt.Sprintf("%+v", s),
		fmt.Sprintf("%#v", s),
		fmt.Sprintf("%q", s),
		fmt.Sprintf("%x", s),
		fmt.Sprintf("%s", *s),
		fmt.Sprintf("%v", *s),
		fmt.Sprintf("%+v", *s),
		fmt.Sprintf("%#v", *s),
		fmt.Sprintf("%q", *s),
		fmt.Sprintf("%x", *s),
	}
	for _, out := range checks {
		if strings.Contains(out, "canary") || strings.Contains(out, "987654") {
			t.Fatalf("secret leaked in formatted output: %q", out)
		}
		if !strings.Contains(out, "[REDACTED]") {
			t.Fatalf("expected [REDACTED], got %q", out)
		}
	}

	// Nil *Secret formatting and marshaling must not panic.
	var nilSecret *Secret
	if got := fmt.Sprintf("%v", nilSecret); got != "<nil>" {
		t.Fatalf("nil *Secret fmt = %q", got)
	}
	if got, err := json.Marshal(nilSecret); err != nil || string(got) != "null" {
		t.Fatalf("nil *Secret json = %s, %v", got, err)
	}

	jBytes, err := json.Marshal(struct {
		Ptr *Secret
		Val Secret
	}{Ptr: s, Val: *s})
	if err != nil {
		t.Fatal(err)
	}
	if string(jBytes) != `{"Ptr":"[REDACTED]","Val":"[REDACTED]"}` {
		t.Fatalf("json.Marshal = %s", jBytes)
	}
	tBytes, err := s.MarshalText()
	if err != nil || string(tBytes) != "[REDACTED]" {
		t.Fatalf("MarshalText = %q, %v", tBytes, err)
	}
	tvBytes, err := (*s).MarshalText()
	if err != nil || string(tvBytes) != "[REDACTED]" {
		t.Fatalf("value MarshalText = %q, %v", tvBytes, err)
	}

	if err := s.Expose(func(b []byte) error {
		if string(b) != "synthetic-secret-canary-987654321" {
			t.Fatalf("Expose returned wrong bytes")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	s.Zero()
	if s.Len() != 0 {
		t.Fatalf("expected Len 0 after Zero, got %d", s.Len())
	}
}

func TestAccountKeyForDataDirIsolationAndSymlinkCanonicalization(t *testing.T) {
	base := t.TempDir()
	dir1 := filepath.Join(base, "dir1")
	dir2 := filepath.Join(base, "dir2")
	if err := os.MkdirAll(dir1, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir2, 0o700); err != nil {
		t.Fatal(err)
	}
	sym1 := filepath.Join(base, "dir1-link")
	if err := os.Symlink(dir1, sym1); err != nil {
		t.Fatal(err)
	}

	k1, err := AccountKeyForDataDir(dir1)
	if err != nil {
		t.Fatal(err)
	}
	k1Sym, err := AccountKeyForDataDir(sym1)
	if err != nil {
		t.Fatal(err)
	}
	k2, err := AccountKeyForDataDir(dir2)
	if err != nil {
		t.Fatal(err)
	}

	if !strings.HasPrefix(k1, "dir:") || len(k1) != 4+64 {
		t.Fatalf("unexpected account key format: %q", k1)
	}
	if k1 != k1Sym {
		t.Fatalf("symlink path did not resolve to same key: %q vs %q", k1, k1Sym)
	}
	if k1 == k2 {
		t.Fatalf("two distinct directories collided on key %q", k1)
	}
}

func TestCoordinatorCrashRecoveryOrphanGCAndAnonymousBypass(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	st, err := store.Open(ctx, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	mem := NewMemoryStore()
	coord := NewCoordinator(st.Locker(), mem)

	// 1. Anonymous loopback model bypasses Keychain completely, even when Keychain is locked.
	mem.SetForcedError(ErrLocked)
	ref, err := coord.CommitWithSecret(ctx, nil, func(secretRef string) error {
		if secretRef != "" {
			t.Fatalf("expected empty secretRef for anonymous model, got %q", secretRef)
		}
		return st.UpsertModelConnection(ctx, store.ModelConnection{
			ID:            "m-anon",
			Label:         "Local",
			Adapter:       "openai",
			SafeOrigin:    "http://127.0.0.1:8080",
			BaseURL:       "http://127.0.0.1:8080/v1",
			URLInKeychain: false,
			ModelID:       "qwen",
			AuthKind:      store.AuthNone,
			StreamEnabled: true,
			CreatedAtMs:   100,
			UpdatedAtMs:   100,
		}, true)
	}, func() (map[string]struct{}, error) {
		return st.ReferencedSecretRefs(ctx)
	})
	if err != nil || ref != "" {
		t.Fatalf("anonymous commit failed: ref=%q err=%v", ref, err)
	}
	if mem.OpsCount() != 0 {
		t.Fatalf("anonymous commit touched Keychain (%d ops)", mem.OpsCount())
	}

	// 2. Keychain ErrLocked / ErrUserDenied surfaces cleanly when saving a secret.
	if _, err := coord.CommitWithSecret(ctx, New([]byte("sk-synth")), func(string) error {
		t.Fatal("commitDB must not run if Keychain Put fails")
		return nil
	}, nil); !errors.Is(err, ErrLocked) {
		t.Fatalf("locked keychain err = %v, want ErrLocked", err)
	}
	mem.SetForcedError(ErrUserDenied)
	if _, err := coord.CommitWithSecret(ctx, New([]byte("sk-synth")), func(string) error {
		return nil
	}, nil); !errors.Is(err, ErrUserDenied) {
		t.Fatalf("denied keychain err = %v, want ErrUserDenied", err)
	}
	mem.SetForcedError(nil)

	// 3. Crash-between-steps: DB commit fails -> newly written secret rolled back.
	_, err = coord.CommitWithSecret(ctx, New([]byte("sk-rollback")), func(secretRef string) error {
		return errors.New("simulated sqlite failure")
	}, func() (map[string]struct{}, error) {
		return st.ReferencedSecretRefs(ctx)
	})
	if err == nil {
		t.Fatal("expected simulated db failure")
	}
	if ids, _ := mem.List(ctx); len(ids) != 0 {
		t.Fatalf("expected rolled-back secret deleted, remaining: %v", ids)
	}

	// 4. Plant an orphaned secret (simulating crash after Keychain Put before DB commit) + commit valid secret -> orphan pruned.
	orphanID, err := NewID()
	if err != nil {
		t.Fatal(err)
	}
	if err := mem.Put(ctx, orphanID, New([]byte("sk-orphan"))); err != nil {
		t.Fatal(err)
	}

	activeRef, err := coord.CommitWithSecret(ctx, New([]byte("sk-active")), func(secretRef string) error {
		return st.UpsertModelConnection(ctx, store.ModelConnection{
			ID:            "m-hosted",
			Label:         "Hosted",
			Adapter:       "openai",
			SafeOrigin:    "https://openrouter.ai",
			URLInKeychain: true,
			ModelID:       "openai/gpt-4o-mini",
			AuthKind:      store.AuthAPIKey,
			SecretRef:     secretRef,
			StreamEnabled: false,
			CreatedAtMs:   200,
			UpdatedAtMs:   200,
		}, false)
	}, func() (map[string]struct{}, error) {
		return st.ReferencedSecretRefs(ctx)
	})
	if err != nil {
		t.Fatal(err)
	}
	ids, err := mem.List(ctx)
	if err != nil || len(ids) != 1 || ids[0] != activeRef {
		t.Fatalf("expected only activeRef after orphan GC, got %v err=%v", ids, err)
	}

	// 5. Startup orphan GC removes another planted orphan while preserving activeRef.
	orphan2, _ := NewID()
	_ = mem.Put(ctx, orphan2, New([]byte("sk-orphan-2")))
	pruned, err := coord.PruneOrphans(ctx, func() (map[string]struct{}, error) {
		return st.ReferencedSecretRefs(ctx)
	})
	if err != nil || pruned != 1 {
		t.Fatalf("PruneOrphans = %d, %v; want 1, nil", pruned, err)
	}
	if got, err := mem.Get(ctx, activeRef); err != nil || !got.Equal(New([]byte("sk-active"))) {
		t.Fatalf("active secret corrupted after PruneOrphans: %v", err)
	}
}
