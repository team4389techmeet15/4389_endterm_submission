//go:build darwin

package secrets

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"
)

func TestDarwinKeychainFileBasedSingleItemAndTwoDirIsolation(t *testing.T) {
	ctx := context.Background()
	suffix, err := NewID()
	if err != nil {
		t.Fatal(err)
	}
	testService := "org.accesslayer.desktop.test." + suffix[:12]

	base := t.TempDir()
	dirA := filepath.Join(base, "dirA")
	dirB := filepath.Join(base, "dirB")
	if err := os.MkdirAll(dirA, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dirB, 0o700); err != nil {
		t.Fatal(err)
	}

	storeA, err := NewDarwinKeychainStoreWithService(testService, dirA)
	if err != nil {
		t.Fatal(err)
	}
	storeB, err := NewDarwinKeychainStoreWithService(testService, dirB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = storeA.PurgePhysicalItem()
		_ = storeB.PurgePhysicalItem()
	})

	// Empty stores return nil list and ErrNotFound.
	if ids, err := storeA.List(ctx); err != nil || len(ids) != 0 {
		t.Fatalf("initial storeA.List = %v, %v", ids, err)
	}
	id1, _ := NewID()
	id2, _ := NewID()
	idB, _ := NewID()

	if _, err := storeA.Get(ctx, id1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing Get err = %v, want ErrNotFound", err)
	}

	// Put two logical secrets into dirA (packed into one physical item) and one into dirB.
	if err := storeA.Put(ctx, id1, New([]byte("synthetic-key-a1"))); err != nil {
		t.Fatalf("storeA.Put id1: %v", err)
	}
	if err := storeA.Put(ctx, id2, New([]byte("synthetic-key-a2"))); err != nil {
		t.Fatalf("storeA.Put id2: %v", err)
	}
	if err := storeB.Put(ctx, idB, New([]byte("synthetic-key-b1"))); err != nil {
		t.Fatalf("storeB.Put idB: %v", err)
	}

	// Verify strict isolation between dirA and dirB.
	if _, err := storeA.Get(ctx, idB); !errors.Is(err, ErrNotFound) {
		t.Fatalf("storeA saw storeB secret: err=%v", err)
	}
	if _, err := storeB.Get(ctx, id1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("storeB saw storeA secret: err=%v", err)
	}

	// Verify exact values round-trip cleanly.
	got1, err := storeA.Get(ctx, id1)
	if err != nil || !got1.Equal(New([]byte("synthetic-key-a1"))) {
		t.Fatalf("storeA.Get id1 mismatch: err=%v", err)
	}
	got2, err := storeA.Get(ctx, id2)
	if err != nil || !got2.Equal(New([]byte("synthetic-key-a2"))) {
		t.Fatalf("storeA.Get id2 mismatch: err=%v", err)
	}
	gotB, err := storeB.Get(ctx, idB)
	if err != nil || !gotB.Equal(New([]byte("synthetic-key-b1"))) {
		t.Fatalf("storeB.Get idB mismatch: err=%v", err)
	}

	// Update existing logical ID in-place.
	if err := storeA.Put(ctx, id1, New([]byte("synthetic-key-a1-rotated"))); err != nil {
		t.Fatalf("storeA.Put rotate: %v", err)
	}
	got1Rot, err := storeA.Get(ctx, id1)
	if err != nil || !got1Rot.Equal(New([]byte("synthetic-key-a1-rotated"))) {
		t.Fatalf("rotated secret mismatch: err=%v", err)
	}

	// List returns sorted logical IDs for dirA only.
	wantA := []string{id1, id2}
	slices.Sort(wantA)
	idsA, err := storeA.List(ctx)
	if err != nil || !slices.Equal(idsA, wantA) {
		t.Fatalf("storeA.List = %v, want %v (err=%v)", idsA, wantA, err)
	}

	// Deleting all entries in dirA leaves dirB intact.
	if err := storeA.Delete(ctx, id1); err != nil {
		t.Fatal(err)
	}
	if err := storeA.Delete(ctx, id2); err != nil {
		t.Fatal(err)
	}
	if ids, err := storeA.List(ctx); err != nil || len(ids) != 0 {
		t.Fatalf("storeA.List after delete all = %v, %v", ids, err)
	}
	gotBAfter, err := storeB.Get(ctx, idB)
	if err != nil || !gotBAfter.Equal(New([]byte("synthetic-key-b1"))) {
		t.Fatalf("storeB affected by storeA delete: err=%v", err)
	}
}

// stalledRead stands in for a native Keychain read that waits on a macOS prompt: each call
// waits until the prompt is answered, whatever any context does, and then returns a fresh copy
// of the current item. It keeps every copy it returned, so a test can see that each was wiped.
type stalledRead struct {
	entered  chan struct{}
	answered chan struct{}
	answer   func()

	mu       sync.Mutex
	item     []byte
	returned [][]byte
}

func newStalledRead(t *testing.T, item []byte) *stalledRead {
	s := &stalledRead{entered: make(chan struct{}, 8), answered: make(chan struct{}), item: item}
	s.answer = sync.OnceFunc(func() { close(s.answered) })
	t.Cleanup(s.answer)
	return s
}

func (s *stalledRead) read() ([]byte, error) {
	select {
	case s.entered <- struct{}{}:
	default:
	}
	<-s.answered
	s.mu.Lock()
	defer s.mu.Unlock()
	out := bytes.Clone(s.item)
	s.returned = append(s.returned, out)
	return out, nil
}

func (s *stalledRead) setItem(item []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.item = item
}

// copies returns how many reads finished and whether every copy they returned is wiped. Call it
// only after the store has let go of those copies, for example after a List.
func (s *stalledRead) copies() (n int, wiped bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.returned {
		if len(c) == 0 || bytes.ContainsFunc(c, func(r rune) bool { return r != 0 }) {
			return len(s.returned), false
		}
	}
	return len(s.returned), true
}

func (s *stalledRead) waitEntered(t *testing.T) {
	t.Helper()
	select {
	case <-s.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("Get never reached the Keychain read")
	}
}

// packedItem returns the physical item bytes that hold secrets, keyed by logical ID.
func packedItem(t *testing.T, secrets map[string]string) []byte {
	t.Helper()
	env := packedEnvelope{Version: 1, Entries: make(map[string]string)}
	for id, v := range secrets {
		env.Entries[id] = base64.StdEncoding.EncodeToString([]byte(v))
	}
	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func newReadStore(t *testing.T, read func() ([]byte, error)) *DarwinKeychainStore {
	t.Helper()
	k, err := NewDarwinKeychainStoreWithRead("org.accesslayer.desktop.test.read", t.TempDir(), read)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

type getResult struct {
	secret *Secret
	err    error
}

func getAsync(ctx context.Context, k *DarwinKeychainStore, id string) <-chan getResult {
	ch := make(chan getResult, 1)
	go func() {
		s, err := k.Get(ctx, id)
		ch <- getResult{s, err}
	}()
	return ch
}

func waitGet(t *testing.T, ch <-chan getResult, waiting string) getResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal(waiting)
		return getResult{}
	}
}

func mustID(t *testing.T) string {
	t.Helper()
	id, err := NewID()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// Stop and DeleteConversation cancel a Get that waits on a Keychain prompt. Get returns at once,
// the abandoned read wipes its copy of the item when the user answers, and the next Get reads
// the item again instead of reusing the abandoned result.
func TestDarwinKeychainGetStopsWaitingWhenItsContextEnds(t *testing.T) {
	id := mustID(t)
	sr := newStalledRead(t, packedItem(t, map[string]string{id: "synthetic-key-before"}))
	k := newReadStore(t, sr.read)

	ctx, cancel := context.WithCancel(t.Context())
	pending := getAsync(ctx, k, id)
	sr.waitEntered(t)
	cancel()
	if r := waitGet(t, pending, "Get kept waiting on the Keychain read after its context ended"); !errors.Is(r.err, context.Canceled) || r.secret != nil {
		t.Fatalf("cancelled Get = %v, %v, want context.Canceled", r.secret, r.err)
	}

	// The user answers the prompt. The abandoned read wipes its copy before it lets go of the
	// store's lock, and List waits on that lock, so the check below sees the wiped copy.
	sr.answer()
	if _, err := k.List(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n, wiped := sr.copies(); n != 2 || !wiped {
		t.Fatalf("after the abandoned read and a List: %d copies, wiped %v", n, wiped)
	}

	sr.setItem(packedItem(t, map[string]string{id: "synthetic-key-after"}))
	got, err := k.Get(t.Context(), id)
	if err != nil || !got.Equal(New([]byte("synthetic-key-after"))) {
		t.Fatalf("Get after the abandoned read = %v, want the current item", err)
	}
	if _, err := k.List(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n, wiped := sr.copies(); n != 4 || !wiped {
		t.Fatalf("after the next Get: %d copies, wiped %v", n, wiped)
	}
}

// A new send that asks for the secret while the abandoned read still waits on its prompt joins
// that read rather than queueing a second read, and a second prompt, behind it.
func TestDarwinKeychainGetJoinsAReadStillWaitingOnItsPrompt(t *testing.T) {
	id := mustID(t)
	sr := newStalledRead(t, packedItem(t, map[string]string{id: "synthetic-key-joined"}))
	k := newReadStore(t, sr.read)

	ctx, cancel := context.WithCancel(t.Context())
	first := getAsync(ctx, k, id)
	sr.waitEntered(t)
	k.flightMu.Lock()
	abandoned := k.flight
	k.flightMu.Unlock()
	cancel()
	if r := waitGet(t, first, "Get kept waiting on the Keychain read after its context ended"); !errors.Is(r.err, context.Canceled) {
		t.Fatalf("cancelled Get = %v, want context.Canceled", r.err)
	}

	second := getAsync(t.Context(), k, id)
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		k.flightMu.Lock()
		joined := abandoned != nil && k.flight == abandoned && abandoned.refs == 2 // the read and the second Get
		k.flightMu.Unlock()
		if joined {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the second Get did not join the read in flight")
		}
	}
	sr.answer()
	r := waitGet(t, second, "the second Get never returned after the prompt was answered")
	if r.err != nil || !r.secret.Equal(New([]byte("synthetic-key-joined"))) {
		t.Fatalf("joined Get = %v, want the item", r.err)
	}
	if _, err := k.List(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n, wiped := sr.copies(); n != 2 || !wiped {
		t.Fatalf("after the joined read and a List: %d copies, wiped %v", n, wiped)
	}
}

// Get keeps the store's error mapping for each kind of read result.
func TestDarwinKeychainGetMapsReadResults(t *testing.T) {
	id := mustID(t)
	for _, tc := range []struct {
		name string
		item []byte
		err  error
		want error
	}{
		{"user denied the prompt", nil, fmt.Errorf("%w (status=-128)", ErrUserDenied), ErrUserDenied},
		{"keychain locked", nil, fmt.Errorf("%w (status=-25308)", ErrLocked), ErrLocked},
		{"no item", nil, ErrNotFound, ErrNotFound},
		{"empty item", nil, nil, ErrNotFound},
		{"other entry only", packedItem(t, map[string]string{mustID(t): "synthetic-other"}), nil, ErrNotFound},
		{"corrupt payload", []byte("not json"), nil, ErrUnavailable},
		{"unknown version", []byte(`{"v":2,"entries":{}}`), nil, ErrUnavailable},
		{"corrupt entry", []byte(`{"v":1,"entries":{"` + id + `":"%%%"}}`), nil, ErrUnavailable},
	} {
		k := newReadStore(t, func() ([]byte, error) { return bytes.Clone(tc.item), tc.err })
		if got, err := k.Get(t.Context(), id); !errors.Is(err, tc.want) || got != nil {
			t.Errorf("%s: Get = %v, %v, want %v", tc.name, got, err, tc.want)
		}
	}
}
