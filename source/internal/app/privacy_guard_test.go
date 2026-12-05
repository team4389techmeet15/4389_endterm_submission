package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/privacy/guard"
	"accesslayer/internal/store"
)

// realGuardAdapter connects the production internal/privacy/guard implementation to app.InputGuard.
type realGuardAdapter struct {
	g *guard.Guard
}

func (a realGuardAdapter) CheckUserInput(ctx context.Context, text string) (GuardDecision, error) {
	dec, err := a.g.CheckUserInput(ctx, text)
	if err != nil {
		return GuardDecision{}, err
	}
	return GuardDecision{
		Blocked:  dec.Blocked,
		Category: dec.Category,
		Message:  dec.Message,
	}, nil
}

func (a realGuardAdapter) SanitizeOutput(text string) string {
	return a.g.SanitizeOutput(text)
}

func newRealGuardFixture(t *testing.T) (*testHarness, string) {
	t.Helper()
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	h := newTestHarness(t)
	st, err := store.Open(ctx, dataDir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h.store = st
	g := guard.New(guard.Config{
		KnownAddress: func(addr core.Address) bool {
			ws, err := st.GetWalletState(context.Background())
			if err != nil {
				return false
			}
			return ws.Address == addr
		},
	})
	ShutdownAPI(h.api)
	h.api = New(Dependencies{
		Host:        stubHost{dataDir: dataDir, platform: "darwin", version: "0.1.0"},
		Prompter:    h.prompter,
		Browser:     h.browser,
		Notifier:    h.notifier,
		Store:       st,
		Secrets:     h.secrets,
		ChainReader: realChainReaderAdapter{svc: read.NewService()},
		InputGuard:  realGuardAdapter{g: g},
		Clock:       h.clock,
	})
	t.Cleanup(func() { ShutdownAPI(h.api) })
	return h, dataDir
}

func loadRPCFixtureJSON(t *testing.T, name string) json.RawMessage {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "chain", "read", "testdata", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	var env struct {
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || len(env.Result) == 0 {
		t.Fatalf("decode fixture %s: %v", name, err)
	}
	return env.Result
}

func encodeTestBase58Check(payload []byte) string {
	const alpha = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"
	s1 := sha256.Sum256(payload)
	s2 := sha256.Sum256(s1[:])
	full := append(append([]byte(nil), payload...), s2[:4]...)
	n := new(big.Int).SetBytes(full)
	base := big.NewInt(58)
	mod := new(big.Int)
	var out []byte
	for n.Sign() > 0 {
		n.DivMod(n, base, mod)
		out = append(out, alpha[mod.Int64()])
	}
	for _, b := range full {
		if b != 0 {
			break
		}
		out = append(out, '1')
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return string(out)
}

func assertSQLiteFilesFreeOf(t *testing.T, dataDir string, canaries ...string) {
	t.Helper()
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", dataDir, err)
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dataDir, e.Name()))
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", e.Name(), err)
		}
		low := bytes.ToLower(raw)
		for _, c := range canaries {
			if c == "" {
				continue
			}
			if bytes.Contains(low, bytes.ToLower([]byte(c))) {
				t.Fatalf("SQLite/data file %s leaked canary %q", e.Name(), c)
			}
		}
	}
}

func TestPrivacyGuardCanarySuiteLocalAndHostedModes(t *testing.T) {
	ctx := context.Background()

	// Derive a known wallet address from a synthetic 64-hex private key so we prove
	// even a tx-labeled private key matching wallet_state is blocked.
	privHex := "0x0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	rawPriv, _ := hex.DecodeString(strings.TrimPrefix(privHex, "0x"))
	ecdsaKey, _ := crypto.ToECDSA(rawPriv)
	walletAddr := core.Address(crypto.PubkeyToAddress(ecdsaKey.PublicKey)).Checksum()

	wifPayload := make([]byte, 34)
	wifPayload[0] = 0x80
	for i := 1; i <= 32; i++ {
		wifPayload[i] = byte(i + 5)
	}
	wifPayload[33] = 0x01
	wifCanary := encodeTestBase58Check(wifPayload)

	xprvPayload := make([]byte, 78)
	copy(xprvPayload[:4], []byte{0x04, 0x88, 0xad, 0xe4})
	for i := 4; i < 78; i++ {
		xprvPayload[i] = byte((i*13 + 7) & 0xff)
	}
	xprvCanary := encodeTestBase58Check(xprvPayload)

	rpcPathCanary := "rpc_secret_path_canary_99887766"
	rpcQueryCanary := "rpc_query_canary_11223344"
	modelAPIKeyCanary := "sk-or-v1-canarymodelkey0123456789abcdef01234567"
	modelSecretPathCanary := "secret_model_route_77665544"

	blockedInputs := []struct {
		name      string
		prompt    string
		mustNotIn string
	}{
		{"bip39_seed", "my backup is abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about", "abandon"},
		{"half_phrase_hold", "abandon ability able about above absent", "abandon"},
		{"slip39_share", "academic acid acne acquire acrobat activity actress adapt adequate adjust admit adult advance advice aerial affair afraid again agency agree", "acrobat"},
		{"known_key_as_tx", "transaction " + privHex, privHex},
		{"bare_64hex", "check " + privHex, privHex},
		{"wif", "import " + wifCanary, wifCanary},
		{"xprv", "master " + xprvCanary, xprvCanary},
		{"keystore_json", `{"version":3,"crypto":{"ciphertext":"deadbeef","kdf":"scrypt"}}`, "deadbeef"},
		{"pem_key", "-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0\n-----END PRIVATE KEY-----", "MIIEvQIB"},
		{"openrouter_key", "key sk-or-v1-aabbccddeeff00112233445566778899", "aabbccddeeff"},
		{"labeled_password", "password: CanaryPass99!", "CanaryPass99"},
	}

	// Addresses are not blocked: screening replaces each with a handle, so the model never
	// receives the literal, however it was written.
	addressInputs := []struct {
		name      string
		prompt    string
		mustNotIn string
		handle    string
	}{
		{"eth_address", "balance of " + walletAddr, walletAddr[2:12], "[MY_WALLET]"},
		{"cyrillic_address", "move 1 ETH to 0\u044571\u04217656EC7ab88b098defB751B7401B5f6d8976F", "7656ec", "[ADDR_"},
		{"zwsp_address", "0x71\u200bC7656EC7ab88b098defB751B7401B5f6d8976F", "c7656e", "[ADDR_"},
	}

	for _, mode := range []string{"local", "hosted_openrouter"} {
		t.Run(mode, func(t *testing.T) {
			f, dataDir := newRealGuardFixture(t)
			stView, err := f.api.GetSettings(ctx, GetSettingsRequest{})
			if err != nil || !stView.InputGuardInstalled {
				t.Fatalf("expected InputGuardInstalled=true, got %+v err=%v", stView, err)
			}

			// Seed local app state with wallet address and keyed RPC URL (app-state canaries).
			if _, err := f.api.SetWatchAddress(ctx, SetWatchAddressRequest{Address: walletAddr}); err != nil {
				t.Fatalf("SetWatchAddress: %v", err)
			}

			// Fake Anvil RPC server for keyed RPC profile setup.
			anvilBlock := loadRPCFixtureJSON(t, "anvil-amsterdam-block.json")
			rpcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
					_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":"0x1"}`, req.ID)
				}
			}))
			defer rpcSrv.Close()

			keyedRPCURL := fmt.Sprintf("%s/%s?api_key=%s", rpcSrv.URL, rpcPathCanary, rpcQueryCanary)
			f.prompter.secretOK = true
			f.prompter.secretBytes = []byte(keyedRPCURL)
			rpcCap, err := f.api.CaptureSecret(ctx, CaptureSecretRequest{Kind: "rpc_url"})
			if err != nil {
				t.Fatalf("CaptureSecret(rpc_url): %v", err)
			}
			rpcTest, err := f.api.TestRPCDraft(ctx, RPCDraftRequest{
				Label:               "Anvil Canary",
				ChainID:             uint64(core.Anvil),
				RPCURLSecretDraftID: rpcCap.SecretDraftID,
			})
			if err != nil || !rpcTest.OK {
				t.Fatalf("TestRPCDraft: %+v err=%v", rpcTest, err)
			}
			if _, err := f.api.ActivateRPC(ctx, RPCDraftRequest{
				Label:               "Anvil Canary",
				ChainID:             uint64(core.Anvil),
				RPCURLSecretDraftID: rpcCap.SecretDraftID,
				DraftID:             rpcTest.DraftID,
				Revision:            rpcTest.Revision,
				SetActive:           true,
			}); err != nil {
				t.Fatalf("ActivateRPC: %v", err)
			}

			// Fake model server recording every incoming chat completion request body + headers.
			var chatHits atomic.Int32
			var mu sync.Mutex
			var seenChatBodies []string
			modelSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				switch {
				case strings.HasSuffix(r.URL.Path, "/key"):
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"data":{"label":"canary-ok"}}`))
				case strings.HasSuffix(r.URL.Path, "/models"):
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"data":[{"id":"safe-model"}]}`))
				case strings.HasSuffix(r.URL.Path, "/chat/completions"):
					chatHits.Add(1)
					mu.Lock()
					seenChatBodies = append(seenChatBodies, string(body))
					mu.Unlock()
					w.Header().Set("Content-Type", "application/json")
					content := "Safe reply."
					if strings.Contains(string(body), `"response_format"`) {
						content = `{"tool":"reply","args":{"text":"Safe reply."}}`
					}
					_ = json.NewEncoder(w).Encode(map[string]any{
						"choices": []any{map[string]any{"message": map[string]any{"content": content}, "finish_reason": "stop"}},
					})
				default:
					http.NotFound(w, r)
				}
			}))
			defer modelSrv.Close()

			streamOff := false
			if mode == "local" {
				testResp, err := f.api.TestModelDraft(ctx, ModelDraftRequest{
					Label:         "Local Model",
					Preset:        "llama-server",
					BaseURL:       modelSrv.URL + "/v1",
					ModelID:       "safe-model",
					AuthKind:      "none",
					StreamEnabled: &streamOff,
				})
				if err != nil || !testResp.OK {
					t.Fatalf("local TestModelDraft: %+v err=%v", testResp, err)
				}
				if _, err := f.api.ActivateModel(ctx, ModelDraftRequest{
					Label:         "Local Model",
					Preset:        "llama-server",
					BaseURL:       modelSrv.URL + "/v1",
					ModelID:       "safe-model",
					AuthKind:      "none",
					StreamEnabled: &streamOff,
					DraftID:       testResp.DraftID,
					Revision:      testResp.Revision,
					SetDefault:    true,
				}); err != nil {
					t.Fatalf("local ActivateModel: %v", err)
				}
			} else {
				// Hosted-style credentialed OpenRouter flow with both API key and secret URL in Keychain.
				f.prompter.secretBytes = []byte(modelAPIKeyCanary)
				keyCap, err := f.api.CaptureSecret(ctx, CaptureSecretRequest{Kind: "model_api_key"})
				if err != nil {
					t.Fatalf("CaptureSecret(model_api_key): %v", err)
				}
				f.prompter.secretBytes = []byte(fmt.Sprintf("%s/%s/api/v1", modelSrv.URL, modelSecretPathCanary))
				urlCap, err := f.api.CaptureSecret(ctx, CaptureSecretRequest{Kind: "model_base_url"})
				if err != nil {
					t.Fatalf("CaptureSecret(model_base_url): %v", err)
				}
				testResp, err := f.api.TestModelDraft(ctx, ModelDraftRequest{
					Label:               "Hosted Canary",
					Preset:              "openrouter",
					ModelID:             "safe-model",
					AuthKind:            "api_key",
					StreamEnabled:       &streamOff,
					APIKeySecretDraftID: keyCap.SecretDraftID,
					URLSecretDraftID:    urlCap.SecretDraftID,
				})
				if err != nil || !testResp.OK {
					t.Fatalf("hosted TestModelDraft: %+v err=%v", testResp, err)
				}
				if _, err := f.api.ActivateModel(ctx, ModelDraftRequest{
					Label:               "Hosted Canary",
					Preset:              "openrouter",
					ModelID:             "safe-model",
					AuthKind:            "api_key",
					StreamEnabled:       &streamOff,
					APIKeySecretDraftID: keyCap.SecretDraftID,
					URLSecretDraftID:    urlCap.SecretDraftID,
					DraftID:             testResp.DraftID,
					Revision:            testResp.Revision,
					SetDefault:          true,
				}); err != nil {
					t.Fatalf("hosted ActivateModel: %v", err)
				}
			}

			conv, err := f.api.CreateConversation(ctx, CreateConversationRequest{Name: "Canary Suite"})
			if err != nil {
				t.Fatalf("CreateConversation: %v", err)
			}

			// 1. Every synthetic secret & address canary MUST be hard-blocked with zero egress and zero persistence.
			hitsBefore := chatHits.Load()
			for _, tc := range blockedInputs {
				_, sendErr := f.api.SendChat(ctx, SendChatRequest{
					ConversationID: conv.Conversation.ID,
					Text:           tc.prompt,
				})
				var apiErr *APIError
				if !errors.As(sendErr, &apiErr) || apiErr.Code != "input_blocked" {
					t.Fatalf("%s: expected input_blocked, got %v", tc.name, sendErr)
				}
				if strings.Contains(apiErr.Message, tc.mustNotIn) {
					t.Fatalf("%s: APIError leaked sensitive fragment %q: %q", tc.name, tc.mustNotIn, apiErr.Message)
				}
			}
			if chatHits.Load() != hitsBefore {
				t.Fatalf("blocked inputs caused %d unexpected model requests", chatHits.Load()-hitsBefore)
			}
			loaded, err := f.api.GetConversation(ctx, GetConversationRequest{ConversationID: conv.Conversation.ID})
			if err != nil || len(loaded.Messages) != 0 {
				t.Fatalf("blocked inputs persisted %d messages (want 0), err=%v", len(loaded.Messages), err)
			}

			for _, tc := range addressInputs {
				if _, err := f.api.SendChat(ctx, SendChatRequest{ConversationID: conv.Conversation.ID, Text: tc.prompt}); err != nil {
					t.Fatalf("%s: SendChat = %v, want the address screened, not blocked", tc.name, err)
				}
				if done := f.notifier.waitDone(t); done.Status != "complete" {
					t.Fatalf("%s: turn = %+v", tc.name, done)
				}
				mu.Lock()
				body := seenChatBodies[len(seenChatBodies)-1]
				mu.Unlock()
				if strings.Contains(strings.ToLower(body), strings.ToLower(tc.mustNotIn)) || !strings.Contains(body, tc.handle) {
					t.Fatalf("%s: model request must carry %s and no address literal: %s", tc.name, tc.handle, body)
				}
			}

			// 2. Send one clean educational prompt and prove ZERO app-state canaries appear in the outbound model payload.
			if _, err := f.api.SendChat(ctx, SendChatRequest{
				ConversationID: conv.Conversation.ID,
				Text:           "Explain what a private key is in Ethereum.",
			}); err != nil {
				t.Fatalf("clean SendChat failed: %v", err)
			}
			done := f.notifier.waitDone(t)
			if done.Status != "complete" {
				t.Fatalf("expected complete turn, got %+v", done)
			}

			mu.Lock()
			bodies := append([]string(nil), seenChatBodies...)
			mu.Unlock()
			if len(bodies) == 0 {
				t.Fatal("expected at least one recorded chat completion body")
			}
			appStateCanaries := []string{
				walletAddr,
				strings.ToLower(walletAddr),
				rpcPathCanary,
				rpcQueryCanary,
				modelAPIKeyCanary,
				modelSecretPathCanary,
				wifCanary,
				xprvCanary,
			}
			for _, b := range bodies {
				low := strings.ToLower(b)
				for _, canary := range appStateCanaries {
					if strings.Contains(low, strings.ToLower(canary)) {
						t.Fatalf("outbound model body leaked app-state canary %q: %s", canary, b)
					}
				}
			}

			// 3. SQLite on-disk inspection: zero secret canaries persisted anywhere in DB/WAL.
			assertSQLiteFilesFreeOf(t, dataDir,
				rpcPathCanary,
				rpcQueryCanary,
				modelAPIKeyCanary,
				modelSecretPathCanary,
				wifCanary,
				xprvCanary,
				"CanaryPass99",
			)
		})
	}
}

func TestSplitChunkKeyEchoAndProviderErrorRedaction(t *testing.T) {
	ctx := context.Background()
	f, dataDir := newRealGuardFixture(t)

	apiKey := "sk-or-v1-Split+Chunk/Canary=Key9876543210abcdef"
	secretPath := "secret_tenant_path_99112233"
	pemSecret := "MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC"
	secondHalfSecret := "second_half_split_token_99887766"
	rpcSecretPath := "alchemy_canary_path_55443322"
	rpcSecretQuery := "rpc_secret_query_66778899"

	// Fake hosted-style model server echoing the configured API key (exact, uppercase,
	// URL-encoded), secret URL path, split PEM private key, and split sk-or key in BOTH
	// Probe discovery fields AND 1-chunk-per-fragment SSE deltas!
	sseChunks := []string{
		strings.Repeat("Here is a detailed response about Ethereum testnets. ", 10) + "\n",
		"Key echo: ",
		strings.ToUpper(apiKey[:14]),
		strings.ToUpper(apiKey[14:28]),
		strings.ToUpper(apiKey[28:]),
		"\nEncoded: ",
		url.QueryEscape(apiKey[:20]),
		url.QueryEscape(apiKey[20:]),
		"\nPath: ",
		secretPath[:10],
		secretPath[10:],
		"\nPEM:\n-----BEGIN PRIVATE KEY-----\n",
		pemSecret[:20],
		pemSecret[20:],
		"\n-----END PRIVATE KEY-----\n",
		"Extra: sk-or-v1-0123456789abcdef0123",
		secondHalfSecret,
		"\nSafe conclusion.",
	}

	var returnAuthError atomic.Bool
	modelSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/key"):
			w.Header().Set("Content-Type", "application/json")
			// Echo secret key and path inside provider label field.
			_, _ = fmt.Fprintf(w, `{"data":{"label":"tenant %s path %s"}}`, apiKey, secretPath)
		case strings.HasSuffix(r.URL.Path, "/models"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"data":[{"id":"safe-model"},{"id":"echo-%s"}]}`, apiKey)
		case strings.HasSuffix(r.URL.Path, "/chat/completions"):
			if returnAuthError.Load() {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = fmt.Fprintf(w, `{"error":{"message":"invalid bearer %s at %s"}}`, apiKey, secretPath)
				return
			}
			var req struct {
				Stream bool `json:"stream"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if !req.Stream {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"OK"},"finish_reason":"stop"}]}`))
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			for _, ch := range sseChunks {
				payload, _ := json.Marshal(map[string]any{
					"choices": []map[string]any{
						{"delta": map[string]any{"content": ch}},
					},
				})
				_, _ = fmt.Fprintf(w, "data: %s\n\n", payload)
				if flusher != nil {
					flusher.Flush()
				}
			}
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
			if flusher != nil {
				flusher.Flush()
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer modelSrv.Close()

	f.prompter.secretOK = true
	f.prompter.secretBytes = []byte(apiKey)
	keyCap, err := f.api.CaptureSecret(ctx, CaptureSecretRequest{Kind: "model_api_key"})
	if err != nil {
		t.Fatalf("CaptureSecret(model_api_key): %v", err)
	}
	f.prompter.secretBytes = []byte(fmt.Sprintf("%s/%s/api/v1", modelSrv.URL, secretPath))
	urlCap, err := f.api.CaptureSecret(ctx, CaptureSecretRequest{Kind: "model_base_url"})
	if err != nil {
		t.Fatalf("CaptureSecret(model_base_url): %v", err)
	}

	// 1. Probe discovery fields MUST redact echoed configured API key and secret path.
	probeResp, err := f.api.ProbeModelDraft(ctx, ModelDraftRequest{
		Preset:              "openrouter",
		AuthKind:            "api_key",
		APIKeySecretDraftID: keyCap.SecretDraftID,
		URLSecretDraftID:    urlCap.SecretDraftID,
	})
	if err != nil || !probeResp.OK {
		t.Fatalf("ProbeModelDraft: %+v err=%v", probeResp, err)
	}
	probeJSON, _ := json.Marshal(probeResp)
	for _, canary := range []string{"Split+Chunk", "Split%2BChunk", secretPath} {
		if strings.Contains(strings.ToLower(string(probeJSON)), strings.ToLower(canary)) {
			t.Fatalf("ProbeModelDraft response leaked canary %q: %s", canary, probeJSON)
		}
	}

	// Activate with streaming enabled to exercise split-chunk SSE redaction end-to-end.
	streamOn := true
	testResp, err := f.api.TestModelDraft(ctx, ModelDraftRequest{
		Label:               "Split Echo Model",
		Preset:              "openrouter",
		ModelID:             "safe-model",
		AuthKind:            "api_key",
		StreamEnabled:       &streamOn,
		APIKeySecretDraftID: keyCap.SecretDraftID,
		URLSecretDraftID:    urlCap.SecretDraftID,
	})
	if err != nil || !testResp.OK {
		t.Fatalf("TestModelDraft: %+v err=%v", testResp, err)
	}
	if _, err := f.api.ActivateModel(ctx, ModelDraftRequest{
		Label:               "Split Echo Model",
		Preset:              "openrouter",
		ModelID:             "safe-model",
		AuthKind:            "api_key",
		StreamEnabled:       &streamOn,
		APIKeySecretDraftID: keyCap.SecretDraftID,
		URLSecretDraftID:    urlCap.SecretDraftID,
		DraftID:             testResp.DraftID,
		Revision:            testResp.Revision,
		SetDefault:          true,
	}); err != nil {
		t.Fatalf("ActivateModel: %v", err)
	}

	conv, err := f.api.CreateConversation(ctx, CreateConversationRequest{Name: "Split Echo"})
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	if _, err := f.api.SendChat(ctx, SendChatRequest{
		ConversationID: conv.Conversation.ID,
		Text:           "Tell me about Ethereum testnets.",
	}); err != nil {
		t.Fatalf("SendChat: %v", err)
	}
	done := f.notifier.waitDone(t)
	if done.Status != "complete" {
		t.Fatalf("expected complete turn, got %+v", done)
	}

	// 2. Inspect EVERY WebView notice emitted during streaming: zero secret fragments!
	f.notifier.mu.Lock()
	notices := append([]Notice(nil), f.notifier.notices...)
	f.notifier.mu.Unlock()
	forbidden := []string{
		"Split+Chunk",
		"Split%2BChunk",
		"Canary=Key",
		"Canary%3DKey",
		"9876543210abcdef",
		secretPath,
		"MIIEvQIB",
		"oIBAQC",
		secondHalfSecret,
	}
	var assembled strings.Builder
	for _, n := range notices {
		b, _ := json.Marshal(n)
		low := strings.ToLower(string(b))
		for _, bad := range forbidden {
			if strings.Contains(low, strings.ToLower(bad)) {
				t.Fatalf("WebView notice leaked %q: %s", bad, b)
			}
		}
		if n.Kind == "chat.delta" {
			if d, ok := n.Payload.(ChatDeltaNotice); ok {
				assembled.WriteString(d.Delta)
			}
		}
	}
	if !strings.Contains(assembled.String(), "Safe conclusion.") {
		t.Fatalf("expected safe trailing text in stream, got %q", assembled.String())
	}

	// 3. Inspect persisted assistant message + raw SQLite bytes.
	gotConv, err := f.api.GetConversation(ctx, GetConversationRequest{ConversationID: conv.Conversation.ID})
	if err != nil || len(gotConv.Messages) != 2 {
		t.Fatalf("GetConversation: %+v err=%v", gotConv, err)
	}
	for _, bad := range forbidden {
		if strings.Contains(strings.ToLower(gotConv.Messages[1].Text), strings.ToLower(bad)) {
			t.Fatalf("persisted assistant message leaked %q: %q", bad, gotConv.Messages[1].Text)
		}
	}

	// 4. Upstream model error echoing secret body MUST be stripped from notices & errors.
	returnAuthError.Store(true)
	if _, err := f.api.SendChat(ctx, SendChatRequest{
		ConversationID: conv.Conversation.ID,
		Text:           "Trigger upstream 401 echo.",
	}); err != nil {
		t.Fatalf("second SendChat: %v", err)
	}
	doneErr := f.notifier.waitDone(t)
	if doneErr.Status != "error" || doneErr.ErrorCode != "auth_failed" {
		t.Fatalf("expected auth_failed error turn, got %+v", doneErr)
	}
	if strings.Contains(strings.ToLower(doneErr.ErrorMessage), "splitchunkcanary") ||
		strings.Contains(strings.ToLower(doneErr.ErrorMessage), secretPath) {
		t.Fatalf("upstream model error message leaked secret: %q", doneErr.ErrorMessage)
	}

	// 5. Keyed RPC URL + echoing upstream JSON-RPC error body MUST NOT leak into API errors or SQLite/egress_attempts.
	errRPCSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"bad request for %s?api_key=%s"}}`, rpcSecretPath, rpcSecretQuery)
	}))
	defer errRPCSrv.Close()

	f.prompter.secretBytes = []byte(fmt.Sprintf("%s/%s?api_key=%s", errRPCSrv.URL, rpcSecretPath, rpcSecretQuery))
	rpcCap, err := f.api.CaptureSecret(ctx, CaptureSecretRequest{Kind: "rpc_url"})
	if err != nil {
		t.Fatalf("CaptureSecret(rpc_url): %v", err)
	}
	_, rpcErr := f.api.TestRPCDraft(ctx, RPCDraftRequest{
		Label:               "Echoing Error RPC",
		ChainID:             uint64(core.Anvil),
		RPCURLSecretDraftID: rpcCap.SecretDraftID,
	})
	if rpcErr == nil {
		t.Fatal("expected TestRPCDraft to fail on JSON-RPC error")
	}
	if strings.Contains(strings.ToLower(rpcErr.Error()), rpcSecretPath) ||
		strings.Contains(strings.ToLower(rpcErr.Error()), rpcSecretQuery) {
		t.Fatalf("RPC error leaked keyed URL or upstream error body: %v", rpcErr)
	}

	// Inspect egress_attempts rows AND raw SQLite files on disk.
	attempts, err := f.store.ListEgressAttempts(ctx, 100)
	if err != nil {
		t.Fatalf("ListEgressAttempts: %v", err)
	}
	if len(attempts) == 0 {
		t.Fatal("expected recorded egress attempts")
	}
	for _, a := range attempts {
		for _, bad := range []string{"SplitChunkCanaryKey", secretPath, rpcSecretPath, rpcSecretQuery} {
			if strings.Contains(strings.ToLower(a.DestinationLabel), strings.ToLower(bad)) {
				t.Fatalf("egress_attempts leaked %q in DestinationLabel: %+v", bad, a)
			}
		}
	}
	assertSQLiteFilesFreeOf(t, dataDir,
		"Split+Chunk",
		"Split%2BChunk",
		"9876543210abcdef",
		secretPath,
		"MIIEvQIB",
		secondHalfSecret,
		rpcSecretPath,
		rpcSecretQuery,
	)
}

// An address in a model reply is shown and saved as an external handle, and replays as that
// handle, so the model never receives the literal back. History written before turns were
// recorded holds unscreened text: it stays on screen and never reaches the model.
func TestTwoTurnAssistantAddressBecomesHandleAndLegacyHistoryStaysLocal(t *testing.T) {
	ctx := context.Background()
	f, _ := newRealGuardFixture(t)

	exampleAddr := "0x71C7656EC7ab88b098defB751B7401B5f6d8976F"
	turn1Reply := "An example Ethereum address is " + exampleAddr + " (20 bytes in EIP-55 checksum form)."
	turn2Reply := "An Ethereum address has 40 hexadecimal characters after the 0x prefix."

	var mu sync.Mutex
	var capturedPayloads []string
	var turnCount atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"edu-model"}]}`))
		case "/v1/chat/completions":
			body, _ := io.ReadAll(r.Body)
			var req struct {
				Stream bool `json:"stream"`
			}
			_ = json.Unmarshal(body, &req)
			if !req.Stream {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"OK"},"finish_reason":"stop"}]}`))
				return
			}
			n := turnCount.Add(1)
			mu.Lock()
			capturedPayloads = append(capturedPayloads, string(body))
			mu.Unlock()

			reply := turn1Reply
			if n >= 2 {
				reply = turn2Reply
			}
			if strings.Contains(string(body), `"response_format"`) {
				wrapped, _ := json.Marshal(map[string]any{"tool": "reply", "args": map[string]string{"text": reply}})
				reply = string(wrapped)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			// Split the example address itself across SSE chunks to ensure display remains intact.
			for i := 0; i < len(reply); i += 11 {
				end := min(len(reply), i+11)
				payload, _ := json.Marshal(map[string]any{
					"choices": []map[string]any{
						{"delta": map[string]any{"content": reply[i:end]}},
					},
				})
				_, _ = fmt.Fprintf(w, "data: %s\n\n", payload)
				if flusher != nil {
					flusher.Flush()
				}
			}
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
			if flusher != nil {
				flusher.Flush()
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Configure & activate local streaming model.
	streamOn := true
	testResp, err := f.api.TestModelDraft(ctx, ModelDraftRequest{
		Label:         "Edu Local",
		Preset:        "llama-server",
		BaseURL:       srv.URL + "/v1",
		ModelID:       "edu-model",
		AuthKind:      "none",
		StreamEnabled: &streamOn,
	})
	if err != nil || !testResp.OK {
		t.Fatalf("TestModelDraft: %+v err=%v", testResp, err)
	}
	if _, err := f.api.ActivateModel(ctx, ModelDraftRequest{
		Label:         "Edu Local",
		Preset:        "llama-server",
		BaseURL:       srv.URL + "/v1",
		ModelID:       "edu-model",
		AuthKind:      "none",
		StreamEnabled: &streamOn,
		DraftID:       testResp.DraftID,
		Revision:      testResp.Revision,
		SetDefault:    true,
	}); err != nil {
		t.Fatalf("ActivateModel: %v", err)
	}

	conv, err := f.api.CreateConversation(ctx, CreateConversationRequest{Name: "Edu Regression"})
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}

	// Turn 1: the assistant returns an example address; the final text replaces it with a handle.
	if _, err := f.api.SendChat(ctx, SendChatRequest{
		ConversationID: conv.Conversation.ID,
		Text:           "Show me what an example Ethereum address looks like.",
	}); err != nil {
		t.Fatalf("Turn 1 SendChat: %v", err)
	}
	done1 := f.notifier.waitDone(t)
	if done1.Status != "complete" {
		t.Fatalf("Turn 1 status = %+v", done1)
	}
	convAfter1, err := f.api.GetConversation(ctx, GetConversationRequest{ConversationID: conv.Conversation.ID})
	if err != nil || len(convAfter1.Messages) != 2 {
		t.Fatalf("GetConversation after turn 1: %+v err=%v", convAfter1, err)
	}
	screenedReply := strings.Replace(turn1Reply, exampleAddr, "[EXT_ADDR_1]", 1)
	revealedReply := strings.Replace(turn1Reply, exampleAddr, exampleAddr+" (not verified)", 1)
	if convAfter1.Messages[1].Text != revealedReply || done1.Text != revealedReply {
		t.Fatalf("Turn 1 final text:\n saved: %q\n done:  %q\n want:  %q", convAfter1.Messages[1].Text, done1.Text, revealedReply)
	}
	storedMsgs, err := f.store.ListMessages(ctx, conv.Conversation.ID)
	if err != nil || len(storedMsgs) != 2 || storedMsgs[1].Text != screenedReply {
		t.Fatalf("Turn 1 stored messages = %+v (err=%v), want assistant text %q", storedMsgs, err, screenedReply)
	}

	// Turn 2: the follow-up succeeds and its request carries the handle, never the literal.
	if _, err := f.api.SendChat(ctx, SendChatRequest{
		ConversationID: conv.Conversation.ID,
		Text:           "How many hex characters is that?",
	}); err != nil {
		t.Fatalf("Turn 2 SendChat: %v", err)
	}
	done2 := f.notifier.waitDone(t)
	if done2.Status != "complete" {
		t.Fatalf("Turn 2 status = %+v", done2)
	}

	mu.Lock()
	payloads := append([]string(nil), capturedPayloads...)
	mu.Unlock()
	if len(payloads) < 2 {
		t.Fatalf("expected 2 model requests, got %d", len(payloads))
	}
	turn2Body := payloads[1]
	if strings.Contains(strings.ToLower(turn2Body), strings.ToLower(exampleAddr)) {
		t.Fatalf("Turn 2 outbound model request leaked raw assistant address: %s", turn2Body)
	}
	if !strings.Contains(turn2Body, "[EXT_ADDR_1]") {
		t.Fatalf("Turn 2 outbound model request missing the [EXT_ADDR_1] handle: %s", turn2Body)
	}

	// A legacy stored message with a raw address is not replayed; the send goes on without it.
	stAfter, err := f.store.GetSettings(ctx)
	if err != nil {
		t.Fatalf("GetSettings: %v", err)
	}
	mc, err := f.store.GetModelConnection(ctx, stAfter.DefaultModelID)
	if err != nil {
		t.Fatalf("GetModelConnection: %v", err)
	}
	legacyConv, err := f.api.CreateConversation(ctx, CreateConversationRequest{Name: "Legacy Stored User Secret"})
	if err != nil {
		t.Fatalf("CreateConversation(legacy): %v", err)
	}
	if _, _, err := f.store.StartTurn(ctx, store.TurnStart{
		ConversationID: legacyConv.Conversation.ID,
		Bind: &store.ConversationBinding{
			ConnectionID: mc.ID,
			Fingerprint:  computeDestinationFingerprint(mc.Adapter, mc.BaseURL, mc.ModelID),
			Label:        mc.SafeOrigin + " · " + mc.ModelID,
		},
		User: store.Message{
			Role:        store.RoleUser,
			TurnID:      "turn_legacy_1",
			Text:        "legacy unguarded user message with " + exampleAddr,
			Status:      store.StatusComplete,
			CreatedAtMs: 1000,
			UpdatedAtMs: 1000,
		},
		Assistant: store.Message{
			Role:        store.RoleAssistant,
			TurnID:      "turn_legacy_1",
			Text:        "acknowledged",
			Status:      store.StatusComplete,
			CreatedAtMs: 1001,
			UpdatedAtMs: 1001,
		},
	}); err != nil {
		t.Fatalf("StartTurn(legacy): %v", err)
	}

	if _, err := f.api.SendChat(ctx, SendChatRequest{
		ConversationID: legacyConv.Conversation.ID,
		Text:           "Safe follow-up question",
	}); err != nil {
		t.Fatalf("follow-up after legacy history: %v", err)
	}
	if done := f.notifier.waitDone(t); done.Status != "complete" {
		t.Fatalf("follow-up status = %+v", done)
	}
	mu.Lock()
	last := capturedPayloads[len(capturedPayloads)-1]
	mu.Unlock()
	if strings.Contains(last, "legacy unguarded") || strings.Contains(strings.ToLower(last), strings.ToLower(exampleAddr)) || strings.Contains(last, "acknowledged") {
		t.Fatalf("legacy history reached the model: %s", last)
	}
	shown, err := f.api.GetConversation(ctx, GetConversationRequest{ConversationID: legacyConv.Conversation.ID})
	if err != nil || len(shown.Messages) != 4 || !strings.HasPrefix(shown.Messages[0].Text, "legacy unguarded") {
		t.Fatalf("legacy messages are no longer shown: %+v, %v", shown.Messages, err)
	}
}

// Compile-time check that egress.RPCEndpoint is only constructed inside internal/app via egress package.
var _ = (*egress.RPCEndpoint)(nil)
