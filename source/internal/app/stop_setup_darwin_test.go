//go:build darwin

package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"sync"
	"testing"

	"accesslayer/internal/secrets"
)

func init() {
	setupStalls["native Keychain prompt"] = newNativeKeychainStall
}

// nativeKeychainStall is the Darwin Keychain store with its native read replaced by one that
// waits like a macOS prompt: it ignores every context and returns only after release, with the
// Keychain item that holds the harness's secrets.
type nativeKeychainStall struct {
	*secrets.DarwinKeychainStore
	waiting chan struct{}
	answer  func()
}

func newNativeKeychainStall(t *testing.T, mem *secrets.MemoryStore) setupStall {
	t.Helper()
	answered := make(chan struct{})
	s := &nativeKeychainStall{waiting: make(chan struct{}, 1), answer: sync.OnceFunc(func() { close(answered) })}
	store, err := secrets.NewDarwinKeychainStoreWithRead("org.accesslayer.desktop.test.stall", t.TempDir(), func() ([]byte, error) {
		select {
		case s.waiting <- struct{}{}:
		default:
		}
		<-answered
		return keychainItem(mem)
	})
	if err != nil {
		t.Fatal(err)
	}
	s.DarwinKeychainStore = store
	return s
}

func (s *nativeKeychainStall) held() <-chan struct{} { return s.waiting }
func (s *nativeKeychainStall) release()              { s.answer() }

// keychainItem packs mem's secrets the way the Darwin store keeps them in its one Keychain item.
func keychainItem(mem *secrets.MemoryStore) ([]byte, error) {
	ctx := context.Background()
	ids, err := mem.List(ctx)
	if err != nil {
		return nil, err
	}
	entries := make(map[string]string, len(ids))
	for _, id := range ids {
		sec, err := mem.Get(ctx, id)
		if err != nil {
			return nil, err
		}
		raw := sec.Bytes()
		entries[id] = base64.StdEncoding.EncodeToString(raw)
		secrets.Wipe(raw)
	}
	return json.Marshal(map[string]any{"v": 1, "entries": entries})
}
