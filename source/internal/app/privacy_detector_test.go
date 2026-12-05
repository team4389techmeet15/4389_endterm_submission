package app

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/privacy/detect"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
)

// protocolHelper is an in-process detector helper that speaks the real wire protocol and
// proposes every occurrence of "Alice" as a person.
type protocolHelper struct {
	key   []byte
	texts []string
}

func (f *protocolHelper) mac(parts ...string) string {
	h := hmac.New(sha256.New, f.key)
	for _, p := range parts {
		h.Write([]byte(p + "\n"))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (f *protocolHelper) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var req map[string]string
	_ = json.Unmarshal(body, &req)
	w.Header().Set("Content-Type", "application/json")
	model := detect.ModelID + "@" + detect.ModelRevision
	if r.URL.Path == egress.DetectorChallengePath {
		_ = json.NewEncoder(w).Encode(map[string]any{"server_nonce": strings.Repeat("ab", 16), "ready": true, "model": model, "policy": detect.PolicySHA256,
			"proof": f.mac("verity-detector/v1/helper", req["client_nonce"], strings.Repeat("ab", 16), model, detect.PolicySHA256, "true")})
		return
	}
	var texts []string
	_ = json.Unmarshal([]byte(req["payload"]), &texts)
	f.texts = append(f.texts, texts...)
	results := make([][]map[string]any, len(texts))
	for i, t := range texts {
		results[i] = []map[string]any{}
		runes := []rune(t)
		for j := 0; j+5 <= len(runes); j++ {
			if string(runes[j:j+5]) == "Alice" {
				results[i] = append(results[i], map[string]any{"start": j, "end": j + 5, "label": "person", "confidence": 0.9})
			}
		}
	}
	payload, _ := json.Marshal(map[string]any{"results": results})
	sum := sha256.Sum256(payload)
	_ = json.NewEncoder(w).Encode(map[string]string{"payload": string(payload), "mac": f.mac("verity-detector/v1/result", req["server_nonce"], hex.EncodeToString(sum[:]))})
}

func closedLoopbackPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return port
}

func TestPairedDetectorRunsThroughKeychainEgressAndClient(t *testing.T) {
	ctx := context.Background()
	f := newAliasFixture(t)
	f.h.api.detectorOverride = nil
	helper := &protocolHelper{key: bytes.Repeat([]byte{5}, 32)}
	srv := httptest.NewServer(helper)
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())

	// Disabled and unpaired: a loopback model gets the deterministic screen only.
	sendAndWait(t, f.h, f.conv, "Tell Alice hello", "off")
	if body := f.llama.requests()[0]; !strings.Contains(body, "Alice") {
		t.Fatalf("setup: detection ran while disabled: %s", body)
	}
	// Pairing applies only to the user's own detector.
	if err := f.h.store.SetDetectorConfig(ctx, store.DetectorConfig{Mode: store.ModeOwn, Port: port}); err != nil {
		t.Fatal(err)
	}
	f.h.prompter.secretBytes = []byte(hex.EncodeToString(helper.key))
	view, err := f.h.api.PairPrivacyDetector(ctx, PairPrivacyDetectorRequest{Port: port})
	if err != nil || view.State != "ready" || !view.Enabled {
		t.Fatalf("pairing = %+v %v", view, err)
	}
	conv := newConversation(t, f.h)
	sendAndWait(t, f.h, conv, "Tell Alice hello again", "on")
	reqs := f.llama.requests()
	if body := reqs[len(reqs)-1]; strings.Contains(body, "Alice") || !strings.Contains(body, "[PERSON_") {
		t.Fatalf("paired detector did not mask the planner input: %s", body)
	}
	for _, s := range helper.texts {
		if strings.Contains(s, "0x") {
			t.Errorf("raw address reached the helper: %q", s)
		}
	}
	// A wrong pairing token is refused before the token is stored.
	f.h.prompter.secretBytes = []byte(strings.Repeat("cd", 32))
	if _, err := f.h.api.PairPrivacyDetector(ctx, PairPrivacyDetectorRequest{Port: port}); err == nil {
		t.Fatal("a helper that cannot prove the token was paired")
	}
	if _, err := f.h.api.PairPrivacyDetector(ctx, PairPrivacyDetectorRequest{Port: closedLoopbackPort(t)}); err == nil {
		t.Fatal("pairing succeeded with no helper listening")
	}
}

// Only a paired detector in own mode runs. Hosted chats always need it, and local chats
// need it only while the local chats switch is on.
func TestDetectorFollowsModeAndLocalChats(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	ref := "0000000000000000000000000000000e"
	if err := h.secrets.Put(ctx, ref, secretOf(strings.Repeat("ab", 32))); err != nil {
		t.Fatal(err)
	}
	port := closedLoopbackPort(t)
	for _, tc := range []struct {
		cfg          store.DetectorConfig
		hosted       bool
		wantRequired bool
		wantDetector bool
	}{
		{store.DetectorConfig{Mode: store.ModeOwn, LocalChats: true, Port: port, SecretRef: ref}, false, true, true},
		{store.DetectorConfig{Mode: store.ModeOwn, LocalChats: true, Port: port, SecretRef: ref}, true, true, true},
		{store.DetectorConfig{Mode: store.ModeOwn, Port: port, SecretRef: ref}, false, false, false},
		{store.DetectorConfig{Mode: store.ModeOwn, Port: port, SecretRef: ref}, true, true, true},
		{store.DetectorConfig{Mode: store.ModeOwn, LocalChats: true, Port: port}, true, true, false},
		{store.DetectorConfig{Mode: store.ModeOff, LocalChats: true, Port: port, SecretRef: ref}, false, true, false},
		{store.DetectorConfig{Mode: store.ModeOff, Port: port, SecretRef: ref}, true, true, false},
		{store.DetectorConfig{Mode: store.ModeIncluded, Port: port, SecretRef: ref}, true, true, false},
	} {
		if err := h.store.SetDetectorConfig(ctx, tc.cfg); err != nil {
			t.Fatal(err)
		}
		det, required, closeFn, err := h.api.privacyDetector(ctx, tc.hosted)
		if err != nil || required != tc.wantRequired || (det != nil) != tc.wantDetector {
			t.Fatalf("%+v hosted=%t: detector %t, required %t, err %v; want detector %t, required %t",
				tc.cfg, tc.hosted, det != nil, required, err, tc.wantDetector, tc.wantRequired)
		}
		closeFn()
	}

	// The local chats switch keeps the mode and the pairing, and the view shows both settings.
	if err := h.store.SetDetectorConfig(ctx, store.DetectorConfig{Mode: store.ModeOwn, Port: port, SecretRef: ref}); err != nil {
		t.Fatal(err)
	}
	for _, on := range []bool{true, false} {
		if _, err := h.api.SetDetectorLocalChats(ctx, SetDetectorLocalChatsRequest{LocalChats: on}); err != nil {
			t.Fatalf("SetDetectorLocalChats(%t): %v", on, err)
		}
		cfg, err := h.store.GetDetectorConfig(ctx)
		if err != nil || cfg != (store.DetectorConfig{Mode: store.ModeOwn, LocalChats: on, Port: port, SecretRef: ref}) {
			t.Fatalf("detector after SetDetectorLocalChats(%t) = %+v %v", on, cfg, err)
		}
		view, err := h.api.GetPrivacyDetector(ctx, GetPrivacyDetectorRequest{})
		if err != nil || view.LocalChats != on || view.Mode != store.ModeOwn || view.State != "unreachable" {
			t.Fatalf("detector view after SetDetectorLocalChats(%t) = %+v %v", on, view, err)
		}
	}
	if err := h.store.SetDetectorConfig(ctx, store.DetectorConfig{Mode: store.ModeOff, Port: port, SecretRef: ref}); err != nil {
		t.Fatal(err)
	}
	if view, err := h.api.GetPrivacyDetector(ctx, GetPrivacyDetectorRequest{}); err != nil || view.State != "off" {
		t.Fatalf("detector view in mode off = %+v %v", view, err)
	}
}

// pairTestDetector pairs a detector through PairPrivacyDetector against an in-process helper on
// 127.0.0.1 and returns the saved configuration and the pairing token.
func pairTestDetector(t *testing.T, h *testHarness) (store.DetectorConfig, string) {
	t.Helper()
	ctx := context.Background()
	helper := &protocolHelper{key: bytes.Repeat([]byte{5}, 32)}
	srv := httptest.NewServer(helper)
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())
	token := hex.EncodeToString(helper.key)
	h.prompter.secretBytes = []byte(token)
	// Pairing runs only in own mode. A second pairing keeps the first reference until it commits.
	if cur, err := h.store.GetDetectorConfig(ctx); err != nil {
		t.Fatal(err)
	} else if cur.Mode != store.ModeOwn {
		if err := h.store.SetDetectorConfig(ctx, store.DetectorConfig{Mode: store.ModeOwn, Port: port}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.api.PairPrivacyDetector(ctx, PairPrivacyDetectorRequest{Port: port}); err != nil {
		t.Fatalf("pairing: %v", err)
	}
	cfg, err := h.store.GetDetectorConfig(ctx)
	if err != nil || cfg.SecretRef == "" {
		t.Fatalf("detector config = %+v, %v", cfg, err)
	}
	return cfg, token
}

// The store references the pairing key of the user's own detector, so orphan pruning keeps it next
// to the other live items and still removes a real orphan. The three paths are the ones that prune:
// start, Retry Keychain Unlock and the commit of another secret.
func TestKeychainOrphanPruningKeepsTheDetectorPairing(t *testing.T) {
	paths := []struct {
		name string
		// run returns the Keychain IDs that the path itself adds as live items.
		run func(t *testing.T, h *testHarness) []string
	}{
		{"startup", func(_ *testing.T, h *testHarness) []string {
			PruneStartupOrphans(context.Background(), h.api)
			return nil
		}},
		{"retry keychain unlock", func(t *testing.T, h *testHarness) []string {
			res, err := h.api.RetryKeychainUnlock(context.Background(), RetryKeychainUnlockRequest{})
			if err != nil || res.KeychainStatus != KeychainOK {
				t.Fatalf("RetryKeychainUnlock = %+v, %v", res, err)
			}
			return nil
		}},
		{"activate rpc", func(t *testing.T, h *testHarness) []string {
			ctx := context.Background()
			h.prompter.secretBytes = []byte("http://127.0.0.1:8545")
			rpcCap, err := h.api.CaptureSecret(ctx, CaptureSecretRequest{Kind: "rpc_url"})
			if err != nil {
				t.Fatal(err)
			}
			tRPC, err := h.api.TestRPCDraft(ctx, RPCDraftRequest{ChainID: uint64(core.Anvil), RPCURLSecretDraftID: rpcCap.SecretDraftID})
			if err != nil || !tRPC.OK {
				t.Fatalf("TestRPCDraft = %+v, %v", tRPC, err)
			}
			aRPC, err := h.api.ActivateRPC(ctx, RPCDraftRequest{
				DraftID: tRPC.DraftID, Revision: tRPC.Revision, Label: "Local Anvil",
				ChainID: uint64(core.Anvil), RPCURLSecretDraftID: rpcCap.SecretDraftID, SetActive: true,
			})
			if err != nil || !aRPC.Activated || aRPC.Profile == nil {
				t.Fatalf("ActivateRPC = %+v, %v", aRPC, err)
			}
			profile, err := h.store.GetRPCProfile(ctx, aRPC.Profile.ID)
			if err != nil {
				t.Fatal(err)
			}
			return []string{profile.SecretRef}
		}},
	}
	for _, p := range paths {
		t.Run(p.name, func(t *testing.T) {
			ctx := context.Background()
			h := newTestHarness(t)
			cfg, token := pairTestDetector(t, h)

			rpcRef, err := secrets.NewID()
			if err != nil {
				t.Fatal(err)
			}
			if err := h.secrets.Put(ctx, rpcRef, secrets.New([]byte("synthetic-rpc-url"))); err != nil {
				t.Fatal(err)
			}
			if err := h.store.UpsertRPCProfile(ctx, store.RPCProfile{
				ID: "sepolia", Label: "Sepolia", ChainID: core.Sepolia, SafeOrigin: "http://127.0.0.1:8545",
				SecretRef: rpcRef, CreatedAtMs: 100, UpdatedAtMs: 100,
			}, true); err != nil {
				t.Fatal(err)
			}
			orphan, err := secrets.NewID()
			if err != nil {
				t.Fatal(err)
			}
			if err := h.secrets.Put(ctx, orphan, secrets.New([]byte("synthetic-orphan"))); err != nil {
				t.Fatal(err)
			}

			added := p.run(t, h)

			ids, err := h.secrets.List(ctx)
			if err != nil {
				t.Fatal(err)
			}
			want := append([]string{cfg.SecretRef, rpcRef}, added...)
			slices.Sort(ids)
			slices.Sort(want)
			if !slices.Equal(ids, want) {
				t.Fatalf("Keychain items after pruning = %v, want %v (pairing key %s and RPC item %s kept, orphan %s removed)", ids, want, cfg.SecretRef, rpcRef, orphan)
			}
			got, err := h.secrets.Get(ctx, cfg.SecretRef)
			if err != nil || !got.Equal(secrets.New([]byte(token))) {
				t.Fatalf("pairing key after pruning: %v", err)
			}
		})
	}
}

// putHookStore runs hook once, right after the next Put has stored its item.
type putHookStore struct {
	*secrets.MemoryStore
	hook func()
}

func (s *putHookStore) Put(ctx context.Context, id string, v *secrets.Secret) error {
	if err := s.MemoryStore.Put(ctx, id, v); err != nil {
		return err
	}
	if hook := s.hook; hook != nil {
		s.hook = nil
		hook()
	}
	return nil
}

// A prune that lands after the pairing key is saved and before the store references it deletes the
// new key, which is still unreferenced. PairPrivacyDetector holds the data-directory lock across
// both steps, so such a prune has to wait. The test starts a prune in the gap and gives it 100 ms
// to take the lock.
func TestPairingKeyCannotBePrunedBeforeItIsReferenced(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	hooked := &putHookStore{MemoryStore: h.secrets}
	h.api.secrets = hooked
	h.api.coordinator = secrets.NewCoordinator(h.store.Locker(), hooked)

	first, _ := pairTestDetector(t, h)

	var pruneErr error
	hooked.hook = func() {
		pruneCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()
		_, pruneErr = h.api.coordinator.PruneOrphans(pruneCtx, func() (map[string]struct{}, error) {
			return h.store.ReferencedSecretRefs(ctx)
		})
	}
	second, token := pairTestDetector(t, h)

	if !errors.Is(pruneErr, context.DeadlineExceeded) {
		t.Fatalf("a prune between saving the pairing key and referencing it got the lock: err = %v, want a lock timeout", pruneErr)
	}
	if second.SecretRef == first.SecretRef {
		t.Fatalf("re-pairing kept the old key %s", first.SecretRef)
	}
	ids, err := h.secrets.List(ctx)
	if err != nil || !slices.Equal(ids, []string{second.SecretRef}) {
		t.Fatalf("Keychain items after re-pairing = %v (%v), want only the new pairing key %s", ids, err, second.SecretRef)
	}
	got, err := h.secrets.Get(ctx, second.SecretRef)
	if err != nil || !got.Equal(secrets.New([]byte(token))) {
		t.Fatalf("new pairing key: %v", err)
	}
}
