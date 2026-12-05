//go:build darwin

package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/model/openai"
	"accesslayer/internal/privacy/guard"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
)

type arrivalEvent struct {
	ArrivalMs  int64
	RemoteAddr string
	Path       string
}

type fixtureRecorder struct {
	mu      sync.Mutex
	events  []arrivalEvent
	conns   map[string]struct{}
	counter atomic.Int32
}

func newFixtureRecorder() *fixtureRecorder {
	return &fixtureRecorder{conns: make(map[string]struct{})}
}

func (r *fixtureRecorder) record(req *http.Request) {
	ev := arrivalEvent{
		ArrivalMs:  time.Now().UnixMilli(),
		RemoteAddr: req.RemoteAddr,
		Path:       req.URL.Path,
	}
	r.mu.Lock()
	r.events = append(r.events, ev)
	r.conns[req.RemoteAddr] = struct{}{}
	r.mu.Unlock()
	r.counter.Add(1)
}

func (r *fixtureRecorder) snapshot() ([]arrivalEvent, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]arrivalEvent, len(r.events))
	copy(out, r.events)
	return out, len(r.conns)
}

func (r *fixtureRecorder) reset() {
	r.mu.Lock()
	r.events = nil
	r.conns = make(map[string]struct{})
	r.mu.Unlock()
	r.counter.Store(0)
}

// TestSeatbeltRuntimeEgressGate verifies destination confinement and per-request
// pre-transport egress journaling independently at the macOS kernel boundary using
// Seatbelt (sandbox-exec) across both model and RPC fixtures (DA-12, DA-17).
func TestSeatbeltRuntimeEgressGate(t *testing.T) {
	if _, err := exec.LookPath("sandbox-exec"); err != nil {
		t.Fatalf("sandbox-exec is required for the macOS Seatbelt runtime egress gate: %v", err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	modelRec := newFixtureRecorder()
	modelSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		modelRec.record(r)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/models"):
			_, _ = w.Write([]byte(`{"data":[{"id":"seatbelt-model"}]}`))
		case strings.HasSuffix(r.URL.Path, "/chat/completions"):
			raw, _ := io.ReadAll(r.Body)
			if strings.Contains(string(raw), `"response_format"`) {
				_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"tool\":\"reply\",\"args\":{\"text\":\"Seatbelt verified reply.\"}}"},"finish_reason":"stop"}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"Seatbelt verified reply."},"finish_reason":"stop"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer modelSrv.Close()

	anvilBlock := loadRPCFixtureJSON(t, "anvil-amsterdam-block.json")
	rpcRec := newFixtureRecorder()
	rpcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rpcRec.record(r)
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "eth_chainId":
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":"0x7a69"}`, req.ID)
		case "eth_getBlockByNumber":
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, req.ID, anvilBlock)
		case "eth_getBalance":
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":"0xde0b6b3a7640000"}`, req.ID)
		default:
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32601,"message":"denied"}}`, req.ID)
		}
	}))
	defer rpcSrv.Close()

	// Third loopback listener NOT permitted in the Seatbelt profile (must observe 0 connections).
	blockedLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen blocked port: %v", err)
	}
	defer blockedLn.Close()
	var blockedHits atomic.Int32
	go func() {
		for {
			c, err := blockedLn.Accept()
			if err != nil {
				return
			}
			blockedHits.Add(1)
			_ = c.Close()
		}
	}()

	_, modelPort, err := net.SplitHostPort(modelSrv.Listener.Addr().String())
	if err != nil {
		t.Fatalf("split model addr: %v", err)
	}
	_, rpcPort, err := net.SplitHostPort(rpcSrv.Listener.Addr().String())
	if err != nil {
		t.Fatalf("split rpc addr: %v", err)
	}

	profile := fmt.Sprintf(
		`(version 1) (allow default) (deny network-outbound (remote ip "*:*")) (allow network-outbound (remote ip "localhost:%s")) (allow network-outbound (remote ip "localhost:%s"))`,
		modelPort, rpcPort,
	)

	runChild := func(mode, dataDir string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "sandbox-exec", "-p", profile, exe, "-test.run=^TestSeatbeltChildWorkload$", "-test.v")
		cmd.Env = append(os.Environ(),
			"AL_SEATBELT_MODE="+mode,
			"AL_SEATBELT_DATA_DIR="+dataDir,
			"AL_SEATBELT_MODEL_URL="+modelSrv.URL+"/v1",
			"AL_SEATBELT_RPC_URL="+rpcSrv.URL+"/v2/seatbelt_rpc_secret_9988",
			"AL_SEATBELT_BLOCKED_ADDR="+blockedLn.Addr().String(),
		)
		return cmd.CombinedOutput()
	}

	// 1. Normal confined run: both model and RPC traffic + keep-alive reuse + expected failed attempts.
	t.Run("confined_model_and_rpc_traffic", func(t *testing.T) {
		modelRec.reset()
		rpcRec.reset()
		blockedHits.Store(0)

		dataDir := filepath.Join(t.TempDir(), "seatbelt-normal")
		out, err := runChild("normal", dataDir)
		if err != nil {
			t.Fatalf("confined child failed: %v\noutput:\n%s", err, string(out))
		}
		modelArrivals, modelConns := modelRec.snapshot()
		rpcArrivals, rpcConns := rpcRec.snapshot()
		if err := verifySeatbeltJournalVsArrivals(dataDir, modelArrivals, modelConns, rpcArrivals, rpcConns, int(blockedHits.Load())); err != nil {
			t.Fatalf("seatbelt journal verification failed: %v\nchild output:\n%s", err, string(out))
		}
	})

	// 2. Planted negative control: stray dial to an unpermitted port MUST be blocked by Seatbelt.
	t.Run("planted_stray_dial_blocked_by_seatbelt", func(t *testing.T) {
		blockedHits.Store(0)
		dataDir := filepath.Join(t.TempDir(), "seatbelt-stray")
		out, err := runChild("stray-dial", dataDir)
		if err == nil {
			t.Fatalf("expected planted stray-dial child to fail under Seatbelt, but it succeeded:\n%s", string(out))
		}
		lowOut := strings.ToLower(string(out))
		if !strings.Contains(lowOut, "seatbelt blocked stray dial as expected") || !strings.Contains(lowOut, "operation not permitted") {
			t.Fatalf("stray-dial child failed for unexpected reason (must be Seatbelt EPERM):\n%s", string(out))
		}
		if blockedHits.Load() != 0 {
			t.Fatalf("planted stray-dial reached blocked listener (%d hits); Seatbelt failed to confine", blockedHits.Load())
		}
	})

	// 3. Planted negative control: unjournaled request to a permitted fixture MUST fail journal verification.
	t.Run("planted_unjournaled_request_caught_by_gate", func(t *testing.T) {
		modelRec.reset()
		rpcRec.reset()
		blockedHits.Store(0)

		dataDir := filepath.Join(t.TempDir(), "seatbelt-unjournaled")
		out, err := runChild("unjournaled", dataDir)
		if err != nil {
			t.Fatalf("unjournaled child unexpectedly exited non-zero: %v\noutput:\n%s", err, string(out))
		}
		modelArrivals, modelConns := modelRec.snapshot()
		rpcArrivals, rpcConns := rpcRec.snapshot()
		vErr := verifySeatbeltJournalVsArrivals(dataDir, modelArrivals, modelConns, rpcArrivals, rpcConns, int(blockedHits.Load()))
		if vErr == nil {
			t.Fatal("expected journal verification to FAIL on planted unjournaled request, but it passed")
		}
		if !strings.Contains(vErr.Error(), "model arrivals") {
			t.Fatalf("unexpected verification error for planted unjournaled request: %v", vErr)
		}
	})
}

func verifySeatbeltJournalVsArrivals(
	dataDir string,
	modelArrivals []arrivalEvent,
	modelUniqueConns int,
	rpcArrivals []arrivalEvent,
	rpcUniqueConns int,
	blockedHits int,
) error {
	if blockedHits != 0 {
		return fmt.Errorf("blocked listener observed %d unexpected connections", blockedHits)
	}
	ctx := context.Background()
	st, err := store.Open(ctx, dataDir)
	if err != nil {
		return fmt.Errorf("store.Open: %w", err)
	}
	defer st.Close()

	attempts, err := st.ListEgressAttempts(ctx, 200)
	if err != nil {
		return fmt.Errorf("ListEgressAttempts: %w", err)
	}

	var modelOK, rpcOK, failedRows []store.EgressAttempt
	for _, a := range attempts {
		if strings.Contains(strings.ToLower(a.DestinationLabel), "seatbelt_rpc_secret") {
			return fmt.Errorf("egress_attempts leaked secret RPC path in DestinationLabel: %q", a.DestinationLabel)
		}
		switch a.Outcome {
		case "ok":
			switch a.Purpose {
			case "model":
				modelOK = append(modelOK, a)
			case "rpc":
				rpcOK = append(rpcOK, a)
			default:
				return fmt.Errorf("unexpected egress purpose %q", a.Purpose)
			}
		case "failed":
			failedRows = append(failedRows, a)
		case "started":
			return fmt.Errorf("dangling non-terminal started row in egress_attempts: %+v", a)
		}
	}

	if len(modelArrivals) < 5 {
		return fmt.Errorf("expected >= 5 model arrivals, got %d", len(modelArrivals))
	}
	if len(rpcArrivals) < 6 {
		return fmt.Errorf("expected >= 6 rpc arrivals, got %d", len(rpcArrivals))
	}
	if len(modelArrivals) != len(modelOK) {
		return fmt.Errorf("model arrivals (%d) != ok model egress_attempts (%d)", len(modelArrivals), len(modelOK))
	}
	if len(rpcArrivals) != len(rpcOK) {
		return fmt.Errorf("rpc arrivals (%d) != ok rpc egress_attempts (%d)", len(rpcArrivals), len(rpcOK))
	}

	// Verify pooled HTTP/1.1 keep-alive connection reuse actually happened on BOTH model and RPC
	// fixtures while still recording a distinct pre-transport egress_attempts row per request.
	if modelUniqueConns >= len(modelArrivals) {
		return fmt.Errorf("expected HTTP keep-alive reuse on model fixture (conns=%d, requests=%d)", modelUniqueConns, len(modelArrivals))
	}
	if rpcUniqueConns >= len(rpcArrivals) {
		return fmt.Errorf("expected HTTP keep-alive reuse on rpc fixture (conns=%d, requests=%d)", rpcUniqueConns, len(rpcArrivals))
	}

	// Verify every arrival has a strictly prior started_at_ms <= arrival_ms (allowing 0ms same-millisecond clock ticks).
	sort.Slice(modelOK, func(i, j int) bool { return modelOK[i].StartedAtMs < modelOK[j].StartedAtMs })
	sort.Slice(modelArrivals, func(i, j int) bool { return modelArrivals[i].ArrivalMs < modelArrivals[j].ArrivalMs })
	for i := range modelOK {
		if modelOK[i].StartedAtMs > modelArrivals[i].ArrivalMs {
			return fmt.Errorf("model request %d journaled AFTER server arrival (started=%d > arrival=%d)", i, modelOK[i].StartedAtMs, modelArrivals[i].ArrivalMs)
		}
		if modelOK[i].CompletedAtMs == nil || *modelOK[i].CompletedAtMs < modelOK[i].StartedAtMs {
			return fmt.Errorf("model request %d invalid completion timestamp (%v < %d)", i, modelOK[i].CompletedAtMs, modelOK[i].StartedAtMs)
		}
	}

	sort.Slice(rpcOK, func(i, j int) bool { return rpcOK[i].StartedAtMs < rpcOK[j].StartedAtMs })
	sort.Slice(rpcArrivals, func(i, j int) bool { return rpcArrivals[i].ArrivalMs < rpcArrivals[j].ArrivalMs })
	for i := range rpcOK {
		if rpcOK[i].StartedAtMs > rpcArrivals[i].ArrivalMs {
			return fmt.Errorf("rpc request %d journaled AFTER server arrival (started=%d > arrival=%d)", i, rpcOK[i].StartedAtMs, rpcArrivals[i].ArrivalMs)
		}
		if rpcOK[i].CompletedAtMs == nil || *rpcOK[i].CompletedAtMs < rpcOK[i].StartedAtMs {
			return fmt.Errorf("rpc request %d invalid completion timestamp (%v < %d)", i, rpcOK[i].CompletedAtMs, rpcOK[i].StartedAtMs)
		}
	}

	// Verify expected failed attempts (blocked loopback dial + denied remote DNS/TLS) left valid failed rows.
	if len(failedRows) < 2 {
		return fmt.Errorf("expected >= 2 failed egress_attempts rows (dial + DNS/TLS), got %d", len(failedRows))
	}
	for _, f := range failedRows {
		if f.CompletedAtMs == nil || *f.CompletedAtMs < f.StartedAtMs {
			return fmt.Errorf("failed row has invalid completed_at_ms (%+v)", f)
		}
	}

	return nil
}

// TestSeatbeltChildWorkload executes only when invoked by TestSeatbeltRuntimeEgressGate
// inside macOS sandbox-exec.
func TestSeatbeltChildWorkload(t *testing.T) {
	mode := os.Getenv("AL_SEATBELT_MODE")
	if mode == "" {
		t.Skip("helper test invoked only by TestSeatbeltRuntimeEgressGate")
	}

	ctx := context.Background()
	dataDir := os.Getenv("AL_SEATBELT_DATA_DIR")
	modelURL := os.Getenv("AL_SEATBELT_MODEL_URL")
	rpcURL := os.Getenv("AL_SEATBELT_RPC_URL")
	blockedAddr := os.Getenv("AL_SEATBELT_BLOCKED_ADDR")

	if mode == "stray-dial" {
		// Planted violation: raw dial to an unpermitted local port MUST be blocked by Seatbelt.
		conn, err := net.DialTimeout("tcp", blockedAddr, 2*time.Second)
		if err != nil {
			t.Fatalf("seatbelt blocked stray dial as expected: %v", err)
		}
		_ = conn.Close()
		return
	}

	st, err := store.Open(ctx, dataDir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	mem := secrets.NewMemoryStore()
	prompter := &mockPrompter{confirmAllow: true, secretOK: true}
	notifier := newRecordingNotifier()
	api := New(Dependencies{
		Host:        stubHost{dataDir: dataDir, platform: "darwin", version: "0.1.0"},
		Prompter:    prompter,
		Browser:     &mockBrowser{},
		Notifier:    notifier,
		Store:       st,
		Secrets:     mem,
		ChainReader: realChainReaderAdapter{svc: read.NewService()},
		InputGuard:  realGuardAdapter{g: guard.New(guard.Config{})},
	})
	defer ShutdownAPI(api)

	// 1. Model fixture calls through app.API (Probe + Test + Activate + 2 chat turns).
	streamOff := false
	if _, err := api.ProbeModelDraft(ctx, ModelDraftRequest{
		Preset:   "llama-server",
		BaseURL:  modelURL,
		AuthKind: "none",
	}); err != nil {
		t.Fatalf("ProbeModelDraft: %v", err)
	}
	testResp, err := api.TestModelDraft(ctx, ModelDraftRequest{
		Label:         "Seatbelt Local",
		Preset:        "llama-server",
		BaseURL:       modelURL,
		ModelID:       "seatbelt-model",
		AuthKind:      "none",
		StreamEnabled: &streamOff,
	})
	if err != nil || !testResp.OK {
		t.Fatalf("TestModelDraft: %+v err=%v", testResp, err)
	}
	if _, err := api.ActivateModel(ctx, ModelDraftRequest{
		Label:         "Seatbelt Local",
		Preset:        "llama-server",
		BaseURL:       modelURL,
		ModelID:       "seatbelt-model",
		AuthKind:      "none",
		StreamEnabled: &streamOff,
		DraftID:       testResp.DraftID,
		Revision:      testResp.Revision,
		SetDefault:    true,
	}); err != nil {
		t.Fatalf("ActivateModel: %v", err)
	}
	conv, err := api.CreateConversation(ctx, CreateConversationRequest{Name: "Seatbelt Chat"})
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	if _, err := api.SendChat(ctx, SendChatRequest{ConversationID: conv.Conversation.ID, Text: "Hello inside Seatbelt."}); err != nil {
		t.Fatalf("SendChat: %v", err)
	}
	if done := notifier.waitDone(t); done.Status != "complete" {
		t.Fatalf("SendChat done = %+v", done)
	}

	// Also exercise 3 sequential requests over ONE pooled egress.ModelEndpoint to prove
	// HTTP/1.1 keep-alive connection reuse still records a distinct prior journal row per request.
	routes := openai.ResolveRoutes("llama-server", modelURL)
	pooledModelEP, err := egress.NewModelEndpoint(egress.ModelEndpointConfig{
		BaseURL:          modelURL,
		DestinationLabel: "http://127.0.0.1",
		AllowedRoutes:    routes.AllowedRoutes(),
		Journal:          api.journal,
	})
	if err != nil {
		t.Fatalf("NewModelEndpoint(pooled): %v", err)
	}
	client := openai.NewClient()
	for i := 0; i < 3; i++ {
		if _, err := client.Probe(ctx, pooledModelEP, "llama-server", modelURL, nil); err != nil {
			t.Fatalf("pooled model Probe %d: %v", i, err)
		}
	}
	pooledModelEP.Close()

	// 2. RPC fixture calls through app.API (TestRPCDraft = 3 pooled JSON-RPC calls + ReadBalance = 3 pooled JSON-RPC calls).
	prompter.secretBytes = []byte(rpcURL)
	rpcCap, err := api.CaptureSecret(ctx, CaptureSecretRequest{Kind: "rpc_url"})
	if err != nil {
		t.Fatalf("CaptureSecret(rpc_url): %v", err)
	}
	rpcTest, err := api.TestRPCDraft(ctx, RPCDraftRequest{
		Label:               "Seatbelt Anvil",
		ChainID:             uint64(core.Anvil),
		RPCURLSecretDraftID: rpcCap.SecretDraftID,
	})
	if err != nil || !rpcTest.OK {
		t.Fatalf("TestRPCDraft: %+v err=%v", rpcTest, err)
	}
	if _, err := api.ActivateRPC(ctx, RPCDraftRequest{
		Label:               "Seatbelt Anvil",
		ChainID:             uint64(core.Anvil),
		RPCURLSecretDraftID: rpcCap.SecretDraftID,
		DraftID:             rpcTest.DraftID,
		Revision:            rpcTest.Revision,
		SetActive:           true,
	}); err != nil {
		t.Fatalf("ActivateRPC: %v", err)
	}
	if _, err := api.SetWatchAddress(ctx, SetWatchAddressRequest{Address: "0x71C7656EC7ab88b098defB751B7401B5f6d8976F"}); err != nil {
		t.Fatalf("SetWatchAddress: %v", err)
	}
	bal, err := api.ReadBalance(ctx, ReadBalanceRequest{})
	if err != nil || bal.Balance.FormattedETH != "1" {
		t.Fatalf("ReadBalance = %+v err=%v", bal, err)
	}

	// 3. Expected failed attempts (dial EPERM to blocked loopback port + remote DNS/TLS failure)
	// must fail cleanly and leave valid terminal 'failed' rows in egress_attempts.
	if _, err := api.ProbeModelDraft(ctx, ModelDraftRequest{
		Preset:   "llama-server",
		BaseURL:  "http://" + blockedAddr + "/v1",
		AuthKind: "none",
	}); err == nil {
		t.Fatal("expected blocked loopback port probe to fail under Seatbelt")
	}
	if _, err := api.ProbeModelDraft(ctx, ModelDraftRequest{
		Preset:   "llama-server",
		BaseURL:  "https://seatbelt-denied.invalid/v1",
		AuthKind: "none",
	}); err == nil {
		t.Fatal("expected remote PublicHTTPS probe to fail under Seatbelt")
	}

	// 4. Planted negative control: sneak one extra direct unjournaled HTTP GET to the permitted model port.
	if mode == "unjournaled" {
		resp, err := http.Get(modelURL + "/models")
		if err != nil {
			t.Fatalf("planted unjournaled GET failed: %v", err)
		}
		_ = resp.Body.Close()
	}
}
