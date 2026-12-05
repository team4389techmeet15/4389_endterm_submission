package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
)

const checkTestKey = "sk-check-canary-31313131"

type seenRequest struct {
	method string
	path   string
	auth   string
}

// recordingServer is a loopback server that remembers every request it receives.
type recordingServer struct {
	*httptest.Server
	mu   sync.Mutex
	seen []seenRequest
}

func newRecordingServer(t *testing.T, answer http.HandlerFunc) *recordingServer {
	t.Helper()
	s := &recordingServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.seen = append(s.seen, seenRequest{method: r.Method, path: r.URL.Path, auth: r.Header.Get("Authorization")})
		s.mu.Unlock()
		answer(w, r)
	}))
	t.Cleanup(s.Close)
	return s
}

// take returns the requests seen so far and forgets them.
func (s *recordingServer) take() []seenRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.seen
	s.seen = nil
	return out
}

func answerModelServer(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/v1/models":
		_, _ = w.Write([]byte(`{"data":[{"id":"check-model"}]}`))
	case "/v1/chat/completions":
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"OK"}}]}`))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// saveCheckModel saves a model connection through the same API calls the editor makes.
func saveCheckModel(t *testing.T, h *testHarness, preset, baseURL, apiKey string) string {
	t.Helper()
	ctx := context.Background()
	streamOff := false
	req := ModelDraftRequest{
		Label:         "Check test",
		Preset:        preset,
		BaseURL:       baseURL,
		ModelID:       "check-model",
		AuthKind:      "none",
		StreamEnabled: &streamOff,
	}
	if apiKey != "" {
		h.prompter.secretBytes = []byte(apiKey)
		capRes, err := h.api.CaptureSecret(ctx, CaptureSecretRequest{Kind: "model_api_key"})
		if err != nil || !capRes.Confirmed {
			t.Fatalf("CaptureSecret = %+v, %v", capRes, err)
		}
		req.AuthKind = "api_key"
		req.APIKeySecretDraftID = capRes.SecretDraftID
	}
	tRes, err := h.api.TestModelDraft(ctx, req)
	if err != nil {
		t.Fatalf("TestModelDraft: %v", err)
	}
	req.DraftID, req.Revision = tRes.DraftID, tRes.Revision
	aRes, err := h.api.ActivateModel(ctx, req)
	if err != nil || !aRes.Activated {
		t.Fatalf("ActivateModel = %+v, %v", aRes, err)
	}
	return aRes.Connection.ID
}

// saveStoredModel writes a keyed connection straight to the store and the Keychain double,
// for destinations that the editor cannot reach from a test (https) or rows it would never write.
func saveStoredModel(t *testing.T, h *testHarness, id, safeOrigin, keychainURL, apiKey string) {
	t.Helper()
	ctx := context.Background()
	ref := testSecretRef(id)
	blob, err := json.Marshal(modelSecretBlob{BaseURL: keychainURL, APIKey: apiKey})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.secrets.Put(ctx, ref, secrets.New(blob)); err != nil {
		t.Fatal(err)
	}
	if err := h.store.UpsertModelConnection(ctx, store.ModelConnection{
		ID:            id,
		Label:         "Stored " + id,
		Adapter:       "openai",
		Preset:        "custom",
		SafeOrigin:    safeOrigin,
		URLInKeychain: true,
		ModelID:       "check-model",
		AuthKind:      store.AuthAPIKey,
		SecretRef:     ref,
		CreatedAtMs:   1,
		UpdatedAtMs:   1,
	}, false); err != nil {
		t.Fatal(err)
	}
}

// saveCheckRPC saves a network through the same API calls the network editor makes.
func saveCheckRPC(t *testing.T, h *testHarness, rawURL string, chainID core.ChainID) string {
	t.Helper()
	ctx := context.Background()
	h.prompter.secretBytes = []byte(rawURL)
	capRes, err := h.api.CaptureSecret(ctx, CaptureSecretRequest{Kind: "rpc_url"})
	if err != nil || !capRes.Confirmed {
		t.Fatalf("CaptureSecret = %+v, %v", capRes, err)
	}
	req := RPCDraftRequest{ChainID: uint64(chainID), RPCURLSecretDraftID: capRes.SecretDraftID}
	tRes, err := h.api.TestRPCDraft(ctx, req)
	if err != nil {
		t.Fatalf("TestRPCDraft: %v", err)
	}
	req.DraftID, req.Revision = tRes.DraftID, tRes.Revision
	aRes, err := h.api.ActivateRPC(ctx, req)
	if err != nil || !aRes.Activated {
		t.Fatalf("ActivateRPC = %+v, %v", aRes, err)
	}
	return aRes.Profile.ID
}

func saveStoredRPC(t *testing.T, h *testHarness, id, safeOrigin, keychainURL string) {
	t.Helper()
	ctx := context.Background()
	ref := testSecretRef(id)
	if err := h.secrets.Put(ctx, ref, secrets.New([]byte(keychainURL))); err != nil {
		t.Fatal(err)
	}
	if err := h.store.UpsertRPCProfile(ctx, store.RPCProfile{
		ID:          id,
		Label:       "Stored " + id,
		ChainID:     core.Sepolia,
		SafeOrigin:  safeOrigin,
		SecretRef:   ref,
		CreatedAtMs: 1,
		UpdatedAtMs: 1,
	}, false); err != nil {
		t.Fatal(err)
	}
}

// testSecretRef gives each saved row its own Keychain reference in the 32-hex form the store accepts.
func testSecretRef(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:16])
}

func apiErrorCode(err error) string {
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr != nil {
		return apiErr.Code
	}
	return ""
}

func egressRowCount(t *testing.T, h *testHarness) int {
	t.Helper()
	rows, err := h.store.ListEgressAttempts(context.Background(), 1000)
	if err != nil {
		t.Fatal(err)
	}
	return len(rows)
}

type rpcCall struct {
	Method string            `json:"method"`
	Params []json.RawMessage `json:"params"`
}

// fakeChain answers eth_chainId and eth_getBlockByNumber, single or batched, and records each call.
type fakeChain struct {
	chainID core.ChainID
	header  json.RawMessage
	mu      sync.Mutex
	calls   []rpcCall
}

func (f *fakeChain) set(chainID core.ChainID, header json.RawMessage) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.chainID, f.header = chainID, header
}

func (f *fakeChain) takeCalls() []rpcCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.calls
	f.calls = nil
	return out
}

func (f *fakeChain) serve(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read", http.StatusBadRequest)
		return
	}
	answer := func(raw json.RawMessage) map[string]any {
		var req struct {
			ID json.RawMessage `json:"id"`
			rpcCall
		}
		_ = json.Unmarshal(raw, &req)
		f.mu.Lock()
		f.calls = append(f.calls, req.rpcCall)
		chainID, header := f.chainID, f.header
		f.mu.Unlock()
		switch req.Method {
		case "eth_chainId":
			return map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": chainID.Hex()}
		case "eth_getBlockByNumber":
			return map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": header}
		default:
			return map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32601, "message": "method not found"}}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	trimmed := strings.TrimSpace(string(body))
	if strings.HasPrefix(trimmed, "[") {
		var batch []json.RawMessage
		if err := json.Unmarshal(body, &batch); err != nil {
			http.Error(w, "batch", http.StatusBadRequest)
			return
		}
		out := make([]map[string]any, 0, len(batch))
		for _, item := range batch {
			out = append(out, answer(item))
		}
		_ = json.NewEncoder(w).Encode(out)
		return
	}
	_ = json.NewEncoder(w).Encode(answer(body))
}

func TestCheckModelConnectionUsesGetModelsOnly(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	srv := newRecordingServer(t, answerModelServer)
	id := saveCheckModel(t, h, "llama-server", srv.URL+"/v1", "")
	srv.take()
	promptsBefore := len(h.prompter.confirmReqs)

	for _, automatic := range []bool{true, false} {
		res, err := h.api.CheckModelConnection(ctx, CheckConnectionRequest{ID: id, Automatic: automatic})
		if err != nil || !res.OK {
			t.Fatalf("automatic=%v: CheckModelConnection = %+v, %v", automatic, res, err)
		}
		if res.Message == "" || res.CheckedAtMs != h.clock().UnixMilli() {
			t.Fatalf("automatic=%v: response = %+v, want a message and the check time", automatic, res)
		}
		seen := srv.take()
		if len(seen) != 1 || seen[0].method != http.MethodGet || seen[0].path != "/v1/models" {
			t.Fatalf("automatic=%v: server saw %+v, want exactly one GET /v1/models", automatic, seen)
		}
	}
	if got := len(h.prompter.confirmReqs); got != promptsBefore {
		t.Fatalf("a check of a saved connection showed %d native dialogs", got-promptsBefore)
	}

	// The handle the check uses cannot send a completion at all.
	mc, err := h.store.GetModelConnection(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	ep, err := h.api.newCheckModelEndpoint(ctx, mc, mc.BaseURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ep.Close()
	if _, err := ep.Do(ctx, http.MethodPost, "/chat/completions", []byte(`{}`), "application/json"); !errors.Is(err, egress.ErrUndeclaredRoute) {
		t.Fatalf("POST /chat/completions on the check handle = %v, want ErrUndeclaredRoute", err)
	}
	if seen := srv.take(); len(seen) != 0 {
		t.Fatalf("server saw %+v after a refused completion", seen)
	}
}

// OpenRouter answers its model list without checking the key, so its probe also reads GET /key.
// Both are reads; the completion route is still absent from the check handle.
func TestCheckOpenRouterSendsOnlyItsGetRoutes(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	srv := newRecordingServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/key":
			_, _ = w.Write([]byte(`{"data":{"label":"synthetic"}}`))
		case "/api/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"check-model"}]}`))
		case "/api/v1/chat/completions":
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"OK"}}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	id := saveCheckModel(t, h, "openrouter", srv.URL+"/api/v1", checkTestKey)
	srv.take()

	res, err := h.api.CheckModelConnection(ctx, CheckConnectionRequest{ID: id})
	if err != nil || !res.OK {
		t.Fatalf("CheckModelConnection = %+v, %v", res, err)
	}
	seen := srv.take()
	want := []seenRequest{
		{method: http.MethodGet, path: "/api/v1/key", auth: "Bearer " + checkTestKey},
		{method: http.MethodGet, path: "/api/v1/models", auth: "Bearer " + checkTestKey},
	}
	if len(seen) != len(want) || seen[0] != want[0] || seen[1] != want[1] {
		t.Fatalf("server saw %+v, want %+v", seen, want)
	}
}

func TestCheckUsesStoredCredential(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	keyed := newRecordingServer(t, answerModelServer)
	open := newRecordingServer(t, answerModelServer)
	keyedID := saveCheckModel(t, h, "llama-server", keyed.URL+"/v1", checkTestKey)
	openID := saveCheckModel(t, h, "llama-server", open.URL+"/v1", "")
	keyed.take()
	open.take()

	if _, err := h.api.CheckModelConnection(ctx, CheckConnectionRequest{ID: keyedID, Automatic: true}); err != nil {
		t.Fatal(err)
	}
	seen := keyed.take()
	if len(seen) != 1 || seen[0].auth != "Bearer "+checkTestKey {
		t.Fatalf("keyed server saw %+v, want one request with the stored key", seen)
	}
	if other := open.take(); len(other) != 0 {
		t.Fatalf("the other server saw %+v during the keyed check", other)
	}

	if _, err := h.api.CheckModelConnection(ctx, CheckConnectionRequest{ID: openID, Automatic: true}); err != nil {
		t.Fatal(err)
	}
	seen = open.take()
	if len(seen) != 1 || seen[0].auth != "" {
		t.Fatalf("anonymous server saw %+v, want one request with no Authorization header", seen)
	}
	if other := keyed.take(); len(other) != 0 {
		t.Fatalf("the keyed server saw %+v during the anonymous check", other)
	}
}

func TestCheckRefusesRedirects(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	elsewhere := newRecordingServer(t, answerModelServer)

	var redirecting atomic.Bool
	model := newRecordingServer(t, func(w http.ResponseWriter, r *http.Request) {
		if redirecting.Load() {
			http.Redirect(w, r, elsewhere.URL+r.URL.Path, http.StatusTemporaryRedirect)
			return
		}
		answerModelServer(w, r)
	})
	modelID := saveCheckModel(t, h, "llama-server", model.URL+"/v1", checkTestKey)
	redirecting.Store(true)
	model.take()
	if _, err := h.api.CheckModelConnection(ctx, CheckConnectionRequest{ID: modelID}); apiErrorCode(err) != "redirect_refused" {
		t.Fatalf("model check on a redirect = %v, want redirect_refused", err)
	}

	rpcSrv := newRecordingServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL+"/rpc", http.StatusTemporaryRedirect)
	})
	rpcID := saveCheckRPC(t, h, rpcSrv.URL, core.Anvil)
	if _, err := h.api.CheckRPCProfile(ctx, CheckConnectionRequest{ID: rpcID}); apiErrorCode(err) != "redirect_refused" {
		t.Fatalf("network check on a redirect = %v, want redirect_refused", err)
	}

	if len(model.take()) != 1 || len(rpcSrv.take()) != 1 {
		t.Fatal("each saved server should see exactly one request")
	}
	if seen := elsewhere.take(); len(seen) != 0 {
		t.Fatalf("the redirect target saw %+v; a check must never follow a redirect", seen)
	}
}

// hermeticTor points Tor at a local listener, so a request that a broken check lets through
// lands there instead of resolving a name or leaving the Mac.
func hermeticTor(t *testing.T, h *testHarness) *torListener {
	t.Helper()
	tor := newTorListener(t)
	if err := h.store.SetTorMode(context.Background(), store.ModeOwn, tor.ln.Addr().String(), 1); err != nil {
		t.Fatal(err)
	}
	return tor
}

func TestAutomaticCheckRefusesRemote(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	tor := hermeticTor(t, h)
	saveStoredModel(t, h, "mdl_hosted", "https://models.example.test", "https://models.example.test/v1", checkTestKey)
	saveStoredRPC(t, h, "rpc_hosted", "https://rpc.example.test", "https://rpc.example.test/v3/synthetic-key")

	// A loopback server that forwards to a hosted provider gets the hosted rules (design 9.2).
	local := newRecordingServer(t, answerModelServer)
	plainID := saveCheckModel(t, h, "llama-server", local.URL+"/v1", "")
	mc, err := h.store.GetModelConnection(ctx, plainID)
	if err != nil {
		t.Fatal(err)
	}
	// The store fixes the mark when a connection is added, so the marked copy is a new row.
	mc.ID, mc.ForwardsRemote = "mdl_forwarding", true
	if err := h.store.UpsertModelConnection(ctx, mc, false); err != nil {
		t.Fatal(err)
	}
	forwardingID := mc.ID
	local.take()

	rowsBefore := egressRowCount(t, h)
	keychainBefore := h.secrets.OpsCount()
	checks := []struct {
		name string
		run  func() (CheckConnectionResponse, error)
	}{
		{"hosted model", func() (CheckConnectionResponse, error) {
			return h.api.CheckModelConnection(ctx, CheckConnectionRequest{ID: "mdl_hosted", Automatic: true})
		}},
		{"hosted network", func() (CheckConnectionResponse, error) {
			return h.api.CheckRPCProfile(ctx, CheckConnectionRequest{ID: "rpc_hosted", Automatic: true})
		}},
		{"forwarding local model", func() (CheckConnectionResponse, error) {
			return h.api.CheckModelConnection(ctx, CheckConnectionRequest{ID: forwardingID, Automatic: true})
		}},
	}
	for _, c := range checks {
		if res, err := c.run(); apiErrorCode(err) != "check_needs_click" {
			t.Fatalf("%s: automatic check = %+v, %v; want check_needs_click", c.name, res, err)
		}
	}
	if got := egressRowCount(t, h); got != rowsBefore {
		t.Fatalf("automatic checks of remote endpoints wrote %d egress_attempts rows, want 0", got-rowsBefore)
	}
	if got := h.secrets.OpsCount(); got != keychainBefore {
		t.Fatalf("automatic checks of remote endpoints made %d Keychain calls, want 0", got-keychainBefore)
	}
	if seen := local.take(); len(seen) != 0 {
		t.Fatalf("the forwarding server saw %+v", seen)
	}
	if got := tor.greetings(); len(got) != 0 {
		t.Fatalf("automatic checks of remote endpoints reached the Tor proxy %d times", len(got))
	}
}

func TestAutomaticCheckFollowsTheSavedURL(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	tor := hermeticTor(t, h)
	// The row says loopback, but the URL kept in the Keychain, which is where the request
	// would go, is remote. The automatic rule follows the request, not the row.
	local := newRecordingServer(t, answerModelServer)
	origin := strings.TrimSuffix(local.URL, "/")
	saveStoredModel(t, h, "mdl_mismatch", origin, "https://models.example.test/v1", checkTestKey)
	saveStoredRPC(t, h, "rpc_mismatch", origin, "https://rpc.example.test/v3/synthetic-key")

	if _, err := h.api.CheckModelConnection(ctx, CheckConnectionRequest{ID: "mdl_mismatch", Automatic: true}); apiErrorCode(err) != "check_needs_click" {
		t.Fatalf("model: %v, want check_needs_click", err)
	}
	if _, err := h.api.CheckRPCProfile(ctx, CheckConnectionRequest{ID: "rpc_mismatch", Automatic: true}); apiErrorCode(err) != "check_needs_click" {
		t.Fatalf("network: %v, want check_needs_click", err)
	}
	if got := egressRowCount(t, h); got != 0 {
		t.Fatalf("egress_attempts rows = %d, want 0", got)
	}
	if seen := local.take(); len(seen) != 0 {
		t.Fatalf("server saw %+v", seen)
	}
	if got := tor.greetings(); len(got) != 0 {
		t.Fatalf("the remote URL was dialed through the Tor proxy %d times", len(got))
	}
}

// torListener accepts connections like a SOCKS5 proxy would, records the first byte of each,
// and then hangs up, so the request fails without leaving the Mac.
type torListener struct {
	ln    net.Listener
	mu    sync.Mutex
	first []byte
	done  chan struct{}
}

func newTorListener(t *testing.T) *torListener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l := &torListener{ln: ln, done: make(chan struct{})}
	go func() {
		defer close(l.done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
			b := make([]byte, 1)
			if _, err := io.ReadFull(conn, b); err == nil {
				l.mu.Lock()
				l.first = append(l.first, b[0])
				l.mu.Unlock()
			}
			_ = conn.Close()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		<-l.done
	})
	return l
}

func (l *torListener) greetings() []byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := l.first
	l.first = nil
	return out
}

func TestManualCheckOfRemoteGoesThroughTor(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	tor := hermeticTor(t, h)
	saveStoredModel(t, h, "mdl_hosted", "https://models.example.test", "https://models.example.test/v1", checkTestKey)
	saveStoredRPC(t, h, "rpc_hosted", "https://rpc.example.test", "https://rpc.example.test/v3/synthetic-key")

	if _, err := h.api.CheckModelConnection(ctx, CheckConnectionRequest{ID: "mdl_hosted", Automatic: true}); apiErrorCode(err) != "check_needs_click" {
		t.Fatalf("automatic model check = %v, want check_needs_click", err)
	}
	if got := tor.greetings(); len(got) != 0 {
		t.Fatalf("an automatic check reached the Tor proxy: %v", got)
	}

	if _, err := h.api.CheckModelConnection(ctx, CheckConnectionRequest{ID: "mdl_hosted"}); apiErrorCode(err) != "tor_down" {
		t.Fatalf("manual model check = %v, want tor_down from the closed proxy", err)
	}
	if _, err := h.api.CheckRPCProfile(ctx, CheckConnectionRequest{ID: "rpc_hosted"}); apiErrorCode(err) != "tor_down" {
		t.Fatalf("manual network check = %v, want tor_down from the closed proxy", err)
	}
	got := tor.greetings()
	if len(got) < 2 {
		t.Fatalf("Tor proxy saw %d connections, want one per manual check", len(got))
	}
	for _, b := range got {
		if b != 0x05 {
			t.Fatalf("Tor proxy saw first byte %#x, want a SOCKS5 greeting", b)
		}
	}
	if rows := egressRowCount(t, h); rows < 2 {
		t.Fatalf("egress_attempts rows = %d, want each manual check journaled", rows)
	}
}

// While bundled Tor starts, a check of a server on this Mac goes direct (DA-12), and a check of a
// public server fails with tor_down before any egress handle exists (design 3.3).
func TestChecksFollowBundledTorWhileItStarts(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	local := newRecordingServer(t, answerModelServer)
	modelID := saveCheckModel(t, h, "llama-server", local.URL+"/v1", "")
	chain := &fakeChain{chainID: core.Anvil, header: makeFreshTestHeaderJSON(t, 42, uint64(h.clock().Unix())-5)}
	node := newRecordingServer(t, chain.serve)
	rpcID := saveCheckRPC(t, h, node.URL, core.Anvil)
	saveStoredModel(t, h, "mdl_hosted", "https://models.example.test", "https://models.example.test/v1", checkTestKey)
	saveStoredRPC(t, h, "rpc_hosted", "https://rpc.example.test", "https://rpc.example.test/v3/synthetic-key")
	local.take()
	chain.takeCalls()

	host, _ := withFakeHelperHost(t, h)
	if err := h.store.SetTorMode(ctx, store.ModeIncluded, "", 1); err != nil {
		t.Fatal(err)
	}
	host.setServices(HostServiceStatus{Service: ServiceTor, State: "starting", Progress: 40})

	if res, err := h.api.CheckModelConnection(ctx, CheckConnectionRequest{ID: modelID, Automatic: true}); err != nil || !res.OK {
		t.Fatalf("local model check while Tor starts = %+v, %v", res, err)
	}
	if seen := local.take(); len(seen) == 0 {
		t.Fatal("the local model server saw no request")
	}
	if res, err := h.api.CheckRPCProfile(ctx, CheckConnectionRequest{ID: rpcID, Automatic: true}); err != nil || !res.OK {
		t.Fatalf("local network check while Tor starts = %+v, %v", res, err)
	}
	if calls := chain.takeCalls(); len(calls) == 0 {
		t.Fatal("the local node saw no request")
	}

	rowsBefore := egressRowCount(t, h)
	if _, err := h.api.CheckModelConnection(ctx, CheckConnectionRequest{ID: "mdl_hosted"}); apiErrorCode(err) != "tor_down" {
		t.Fatalf("hosted model check while Tor starts = %v, want tor_down", err)
	}
	if _, err := h.api.CheckRPCProfile(ctx, CheckConnectionRequest{ID: "rpc_hosted"}); apiErrorCode(err) != "tor_down" {
		t.Fatalf("hosted network check while Tor starts = %v, want tor_down", err)
	}
	if got := egressRowCount(t, h); got != rowsBefore {
		t.Fatalf("checks of public servers wrote %d egress_attempts rows while Tor starts, want 0", got-rowsBefore)
	}
}

func TestCheckRPCProfileChainIDAndHead(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	header := makeFreshTestHeaderJSON(t, 777, uint64(h.clock().Unix())-5)
	chain := &fakeChain{chainID: core.Anvil, header: header}
	srv := newRecordingServer(t, chain.serve)
	id := saveCheckRPC(t, h, srv.URL, core.Anvil)
	srv.take()
	promptsBefore := len(h.prompter.confirmReqs)

	res, err := h.api.CheckRPCProfile(ctx, CheckConnectionRequest{ID: id, Automatic: true})
	if err != nil || !res.OK {
		t.Fatalf("CheckRPCProfile = %+v, %v", res, err)
	}
	if !strings.Contains(res.Message, "777") || res.CheckedAtMs != h.clock().UnixMilli() {
		t.Fatalf("response = %+v, want the head block number and the check time", res)
	}
	calls := chain.takeCalls()
	if len(calls) != 2 || calls[0].Method != "eth_chainId" || calls[1].Method != "eth_getBlockByNumber" {
		t.Fatalf("calls = %+v, want eth_chainId then eth_getBlockByNumber", calls)
	}
	if len(calls[1].Params) == 0 || string(calls[1].Params[0]) != `"latest"` {
		t.Fatalf("eth_getBlockByNumber params = %s, want latest", calls[1].Params)
	}
	for _, s := range srv.take() {
		if s.method != http.MethodPost {
			t.Fatalf("network check sent %s, want POST JSON-RPC only", s.method)
		}
	}
	if got := len(h.prompter.confirmReqs); got != promptsBefore {
		t.Fatalf("a check of a saved network showed %d native dialogs", got-promptsBefore)
	}

	chain.set(core.Sepolia, header)
	if _, err := h.api.CheckRPCProfile(ctx, CheckConnectionRequest{ID: id}); apiErrorCode(err) != "wrong_chain" {
		t.Fatalf("check against another chain = %v, want wrong_chain", err)
	}

	var tampered map[string]any
	if err := json.Unmarshal(header, &tampered); err != nil {
		t.Fatal(err)
	}
	tampered["gasUsed"] = "0x1"
	tamperedJSON, err := json.Marshal(tampered)
	if err != nil {
		t.Fatal(err)
	}
	chain.set(core.Anvil, tamperedJSON)
	if _, err := h.api.CheckRPCProfile(ctx, CheckConnectionRequest{ID: id}); apiErrorCode(err) != "header_invalid" {
		t.Fatalf("check with a header that does not hash to its hash = %v, want header_invalid", err)
	}
}

func TestCheckUnknownIDs(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	if _, err := h.api.CheckModelConnection(ctx, CheckConnectionRequest{ID: "mdl_missing"}); apiErrorCode(err) != "not_found" {
		t.Fatalf("model: %v, want not_found", err)
	}
	if _, err := h.api.CheckRPCProfile(ctx, CheckConnectionRequest{ID: "rpc_missing"}); apiErrorCode(err) != "not_found" {
		t.Fatalf("network: %v, want not_found", err)
	}
}

// CheckModelConnection on a ChatGPT sign-in connection must extract only the OAuth access
// token for the Bearer header, never transmitting the full stored credential JSON blob
// (refresh token, ID token, email).
func TestCheckModelConnectionExtractsChatGPTAccessToken(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	srv := newRecordingServer(t, answerModelServer)
	cred := chatGPTCredential{
		ClientID:     "oaiapp_check",
		AccessToken:  "access-canary-only",
		RefreshToken: "refresh-secret-must-not-leave",
		IDToken:      "id-token-must-not-leave",
		Email:        "user@example.test",
		ExpiresAtMs:  h.clock().Add(time.Hour).UnixMilli(),
		Scopes:       chatGPTScopes,
	}
	credJSON, err := json.Marshal(cred)
	if err != nil {
		t.Fatal(err)
	}
	blob, err := json.Marshal(modelSecretBlob{BaseURL: srv.URL + "/v1", APIKey: string(credJSON)})
	if err != nil {
		t.Fatal(err)
	}
	mc := store.ModelConnection{
		ID: "conn_chatgpt_check", Label: "ChatGPT", Adapter: "openai", Preset: "chatgpt",
		SafeOrigin: srv.URL, URLInKeychain: true, ModelID: "gpt-test",
		AuthKind: store.AuthAPIKey, CreatedAtMs: 1, UpdatedAtMs: 1,
	}
	_, err = h.api.coordinator.CommitWithSecret(ctx, secrets.Take(blob),
		func(ref string) error { mc.SecretRef = ref; return h.store.UpsertModelConnection(ctx, mc, true) },
		func() (map[string]struct{}, error) { return h.store.ReferencedSecretRefs(ctx) })
	if err != nil {
		t.Fatal(err)
	}
	srv.take()

	res, err := h.api.CheckModelConnection(ctx, CheckConnectionRequest{ID: mc.ID})
	if err != nil || !res.OK {
		t.Fatalf("CheckModelConnection = %+v, %v", res, err)
	}
	seen := srv.take()
	if len(seen) != 1 {
		t.Fatalf("seen requests = %d, want 1", len(seen))
	}
	if seen[0].auth != "Bearer access-canary-only" {
		t.Fatalf("Authorization header = %q, want %q", seen[0].auth, "Bearer access-canary-only")
	}
	for _, leak := range []string{"refresh-secret-must-not-leave", "id-token-must-not-leave", "user@example.test", "oaiapp_check"} {
		if strings.Contains(seen[0].auth, leak) {
			t.Fatalf("Authorization header leaked %q: %q", leak, seen[0].auth)
		}
	}
}
