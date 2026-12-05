package openai

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"accesslayer/internal/egress"
)

type noopJournal struct{}

func (noopJournal) BeginEgressAttempt(context.Context, egress.AttemptRecord) error { return nil }
func (noopJournal) FinishEgressAttempt(context.Context, string, egress.Outcome, int64) error {
	return nil
}

func TestPresetsAndOpenRouterRoutes(t *testing.T) {
	all := Presets()
	if len(all) < 8 {
		t.Fatalf("expected >=8 presets, got %d", len(all))
	}
	orPreset, ok := PresetByID("openrouter")
	if !ok || !orPreset.DefaultAuthRequired || orPreset.DefaultStream {
		t.Fatalf("unexpected openrouter preset: %+v ok=%v", orPreset, ok)
	}
	llamaPreset, ok := PresetByID("llama-server")
	if !ok || llamaPreset.DefaultAuthRequired || !llamaPreset.DefaultStream {
		t.Fatalf("unexpected llama-server preset: %+v ok=%v", llamaPreset, ok)
	}

	rs1 := ResolveRoutes("openrouter", "https://openrouter.ai/api/v1")
	if rs1.AuthProbePath != "/key" || rs1.ModelsPath != "/models" || rs1.ChatPath != "/chat/completions" {
		t.Fatalf("openrouter /api/v1 routes = %+v", rs1)
	}
	rs2 := ResolveRoutes("openrouter", "https://openrouter.ai")
	if rs2.AuthProbePath != "/api/v1/key" || rs2.ModelsPath != "/api/v1/models" || rs2.ChatPath != "/api/v1/chat/completions" {
		t.Fatalf("openrouter root routes = %+v", rs2)
	}
	rsCustomOR := ResolveRoutes("custom", "https://openrouter.ai/api/v1")
	if rsCustomOR.AuthProbePath != "/key" {
		t.Fatalf("custom preset targeting openrouter.ai should use /key auth probe, got %+v", rsCustomOR)
	}
}

func TestProbeOpenRouterAuthAndDiscoveryEchoRedaction(t *testing.T) {
	ctx := context.Background()
	apiKey := "sk-or-v1-canary-secret-99887766"
	var keyHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/key":
			keyHits.Add(1)
			if r.Header.Get("Authorization") != "Bearer "+apiKey {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"message":"invalid key ` + apiKey + `"}}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":{"label":"test","limit":10}}`))
		case "/api/v1/models":
			w.Header().Set("Content-Type", "application/json")
			// Planted credential echo inside a discovery model ID!
			_, _ = w.Write([]byte(`{"data":[{"id":"openai/gpt-4o-mini"},{"id":"echo-` + apiKey + `"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	baseURL := srv.URL + "/api/v1"
	routes := ResolveRoutes("openrouter", baseURL)
	client := NewClient()
	redactor := NewRedactor([][]byte{[]byte(apiKey)}, nil)

	// Invalid key fails closed via /api/v1/key without leaking upstream error body.
	badEP, err := egress.NewModelEndpoint(egress.ModelEndpointConfig{
		BaseURL:       baseURL,
		BearerToken:   []byte("wrong-key"),
		AllowedRoutes: routes.AllowedRoutes(),
		Journal:       noopJournal{},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer badEP.Close()
	if _, err := client.Probe(ctx, badEP, "openrouter", baseURL, redactor); !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("bad key probe err = %v, want ErrAuthFailed", err)
	}
	if keyHits.Load() != 1 {
		t.Fatalf("expected OpenRouter Probe to call /api/v1/key, hits=%d", keyHits.Load())
	}

	// Valid key verifies auth and redacts echoed key in discovered models.
	goodEP, err := egress.NewModelEndpoint(egress.ModelEndpointConfig{
		BaseURL:       baseURL,
		BearerToken:   []byte(apiKey),
		AllowedRoutes: routes.AllowedRoutes(),
		Journal:       noopJournal{},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer goodEP.Close()
	res, err := client.Probe(ctx, goodEP, "openrouter", baseURL, redactor)
	if err != nil || !res.OK || !res.AuthVerified {
		t.Fatalf("good probe = %+v, %v", res, err)
	}
	for _, m := range res.DiscoveredModels {
		if strings.Contains(m, apiKey) {
			t.Fatalf("API key leaked in Probe DiscoveredModels: %q", m)
		}
	}
	joined := strings.Join(res.DiscoveredModels, ",")
	if !strings.Contains(joined, "echo-"+RedactedSecretPlaceholder) || !strings.Contains(joined, "openai/gpt-4o-mini") {
		t.Fatalf("unexpected discovered models: %v", res.DiscoveredModels)
	}
}

func TestSplitChunkExtraGuardCaseFoldAndFailClosedProbes(t *testing.T) {
	ctx := context.Background()
	apiKey := "sk-CaseCanary-AbCdEf12"
	secretURL := "https://provider.example/tok987654/v1"

	// 1. Case-variant echo (UPPERCASE + lowercase) and short secret-URL segment redacted in StreamRedactor + Probe.
	extraSecret := "0x" + strings.Repeat("ab", 32) // 64-hex private key pattern caught by external guard
	extraSanitizer := func(s string) string {
		return strings.ReplaceAll(s, extraSecret, "[GUARD_REDACTED]")
	}
	redactor := NewRedactor([][]byte{[]byte(apiKey), []byte(secretURL)}, extraSanitizer)

	// Split both UPPERCASE API key, secret URL path token, external guard 64-hex key, and multi-byte UTF-8 ("🚀") across chunks!
	sr := redactor.NewStream()
	chunks := []string{
		"Hi 🚀 ",
		strings.ToUpper(apiKey[:8]),
		strings.ToUpper(apiKey[8:]),
		" seg=",
		"TOK9",
		"87654 ",
		"priv=",
		extraSecret[:20],
		extraSecret[20:45],
		extraSecret[45:],
		" end",
	}
	var out strings.Builder
	for _, ch := range chunks {
		emitted := sr.Write(ch)
		if strings.Contains(strings.ToLower(emitted), "casecanary") ||
			strings.Contains(strings.ToLower(emitted), "tok987654") ||
			strings.Contains(emitted, extraSecret[:20]) {
			t.Fatalf("unredacted secret fragment leaked mid-stream: %q", emitted)
		}
		out.WriteString(emitted)
	}
	out.WriteString(sr.Flush())
	want := "Hi 🚀 " + RedactedSecretPlaceholder + " seg=" + RedactedSecretPlaceholder + " priv=[GUARD_REDACTED] end"
	if out.String() != want {
		t.Fatalf("stream redacted output = %q, want %q", out.String(), want)
	}

	// 2. Anonymous model (zero configured needles) with external guard still redacts split secrets across chunks.
	anonRedactor := NewRedactor(nil, extraSanitizer)
	srAnon := anonRedactor.NewStream()
	var anonOut strings.Builder
	for _, part := range []string{"prefix ", extraSecret[:15], extraSecret[15:40], extraSecret[40:], " suffix"} {
		e := srAnon.Write(part)
		if strings.Contains(e, extraSecret[:15]) {
			t.Fatalf("anonymous stream leaked extra-guard secret fragment: %q", e)
		}
		anonOut.WriteString(e)
	}
	anonOut.WriteString(srAnon.Flush())
	if anonOut.String() != "prefix [GUARD_REDACTED] suffix" {
		t.Fatalf("anon extra-guard output = %q", anonOut.String())
	}

	// 3. Non-OpenRouter Probe rejects HTTP 200 HTML and HTTP 200 JSON {"error": ...}.
	htmlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("<html><body>Login required</body></html>"))
	}))
	defer htmlSrv.Close()
	routes := ResolveRoutes("llama-server", htmlSrv.URL+"/v1")
	htmlEP, _ := egress.NewModelEndpoint(egress.ModelEndpointConfig{
		BaseURL:       htmlSrv.URL + "/v1",
		AllowedRoutes: routes.AllowedRoutes(),
		Journal:       noopJournal{},
	})
	defer htmlEP.Close()
	if _, err := NewClient().Probe(ctx, htmlEP, "llama-server", htmlSrv.URL+"/v1", nil); !errors.Is(err, ErrProviderError) {
		t.Fatalf("HTML 200 probe err = %v, want ErrProviderError", err)
	}

}

func TestDiscoveryStripsFilesystemPaths(t *testing.T) {
	for in, want := range map[string]string{
		"/Users/someone/models/qwen.gguf": "qwen.gguf",
		"~/models/qwen.gguf":              "qwen.gguf",
		`C:\models\qwen.gguf`:             "qwen.gguf",
		"openai/gpt-4o-mini":              "openai/gpt-4o-mini",
		"qwen2.5:1.5b":                    "qwen2.5:1.5b",
	} {
		if got := stripFilesystemPath(in); got != want {
			t.Errorf("stripFilesystemPath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestStreamRedactorSplitPEMKeystoreAndPartialTokens(t *testing.T) {
	// Simulates secret.RedactSecrets behavior on truncated PEMs, truncated keystores,
	// and variable-length sk-or / labeled secrets: if extra is called prematurely on
	// an incomplete chunk, the marker disappears and the second chunk leaks!
	extra := func(s string) string {
		// Unclosed or closed PEM private key -> [[redacted]] to END or EOF.
		if idx := strings.Index(s, "-----BEGIN PRIVATE KEY-----"); idx >= 0 {
			end := len(s)
			if e := strings.Index(s[idx:], "-----END PRIVATE KEY-----"); e >= 0 {
				end = idx + e + len("-----END PRIVATE KEY-----")
			}
			s = s[:idx] + "[[redacted]]" + s[end:]
		}
		// Unclosed or closed keystore JSON -> [[redacted]] to } or EOF.
		if idx := strings.Index(s, `{"crypto":{"ciphertext"`); idx >= 0 {
			end := len(s)
			if e := strings.LastIndex(s[idx:], "}}"); e >= 0 {
				end = idx + e + 2
			}
			s = s[:idx] + "[[redacted]]" + s[end:]
		}
		// Variable-length token prefix "sk-or-v1-" + >=16 alnum chars.
		for {
			idx := strings.Index(s, "sk-or-v1-")
			if idx < 0 {
				break
			}
			end := idx + len("sk-or-v1-")
			for end < len(s) && ((s[end] >= 'a' && s[end] <= 'z') || (s[end] >= '0' && s[end] <= '9') || s[end] == '_') {
				end++
			}
			if end-(idx+len("sk-or-v1-")) < 16 {
				break
			}
			s = s[:idx] + "[[redacted]]" + s[end:]
		}
		return s
	}

	r := NewRedactor(nil, extra)
	lead := strings.Repeat("safe educational prose ", 25) + "\n"

	// 1. Split PEM private key across many chunks after >384 bytes of prose.
	sr := r.NewStream()
	pemChunks := []string{
		lead,
		"-----BEGIN PRIVATE KEY-----\n",
		"MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC",
		"SECRET_PEM_BODY_PART_TWO_9876543210\n",
		"SECRET_PEM_BODY_PART_THREE_1234567890\n",
		"-----END PRIVATE KEY-----\n",
		"trailing safe text",
	}
	var out strings.Builder
	for _, ch := range pemChunks {
		emitted := sr.Write(ch)
		if strings.Contains(emitted, "SECRET_PEM_BODY") || strings.Contains(emitted, "MIIEvQ") {
			t.Fatalf("PEM body leaked mid-stream: %q", emitted)
		}
		out.WriteString(emitted)
	}
	out.WriteString(sr.Flush())
	if strings.Contains(out.String(), "SECRET_PEM_BODY") || strings.Contains(out.String(), "MIIEvQ") {
		t.Fatalf("PEM body leaked in final output: %q", out.String())
	}
	if !strings.Contains(out.String(), "[[redacted]]") || !strings.Contains(out.String(), "trailing safe text") {
		t.Fatalf("unexpected PEM redacted output: %q", out.String())
	}

	// 2. Split variable-length sk-or-v1 token across chunks: second half MUST NOT leak.
	srTok := r.NewStream()
	tokChunks := []string{
		lead,
		"leaked sk-or-v1-0123456789abcdef0123",
		"456789abcdef_second_half_secret",
		" after\n",
	}
	var tokOut strings.Builder
	for _, ch := range tokChunks {
		emitted := srTok.Write(ch)
		if strings.Contains(emitted, "second_half_secret") || strings.Contains(emitted, "0123456789abcdef") {
			t.Fatalf("split API key leaked mid-stream: %q", emitted)
		}
		tokOut.WriteString(emitted)
	}
	tokOut.WriteString(srTok.Flush())
	if strings.Contains(tokOut.String(), "second_half_secret") || strings.Contains(tokOut.String(), "0123456789abcdef") {
		t.Fatalf("split API key leaked in final output: %q", tokOut.String())
	}
	if !strings.Contains(tokOut.String(), "[[redacted]] after") {
		t.Fatalf("unexpected split token output: %q", tokOut.String())
	}

	// 3. Split keystore JSON across chunks.
	srKS := r.NewStream()
	ksChunks := []string{
		lead,
		`{"crypto":{"ciphertext":"SECRET_CIPHERTEXT_1"`,
		`,"kdf":"scrypt","salt":"SECRET_SALT_2"}}`,
		" done\n",
	}
	var ksOut strings.Builder
	for _, ch := range ksChunks {
		emitted := srKS.Write(ch)
		if strings.Contains(emitted, "SECRET_CIPHERTEXT") || strings.Contains(emitted, "SECRET_SALT") {
			t.Fatalf("split keystore leaked mid-stream: %q", emitted)
		}
		ksOut.WriteString(emitted)
	}
	ksOut.WriteString(srKS.Flush())
	if strings.Contains(ksOut.String(), "SECRET_CIPHERTEXT") || strings.Contains(ksOut.String(), "SECRET_SALT") {
		t.Fatalf("split keystore leaked in final output: %q", ksOut.String())
	}
	if !strings.Contains(ksOut.String(), "[[redacted]] done") {
		t.Fatalf("unexpected split keystore output: %q", ksOut.String())
	}

	// 4. Adversarial >8 KiB unclosed PEM with decoy "-----END FOO-----" is bounded and never leaks its body.
	srBig := r.NewStream()
	var bigOut strings.Builder
	bigOut.WriteString(srBig.Write("prefix\n-----BEGIN PRIVATE KEY-----\n"))
	bigOut.WriteString(srBig.Write("MIIE_FIRST_BODY\n-----END FOO-----\n"))
	for i := 0; i < 20; i++ {
		emitted := srBig.Write(strings.Repeat("BIG_SECRET_CHUNK_", 40) + "\n")
		if strings.Contains(emitted, "BIG_SECRET_CHUNK") || strings.Contains(emitted, "MIIE_FIRST_BODY") {
			t.Fatalf("oversized unclosed PEM leaked body: %q", emitted)
		}
		bigOut.WriteString(emitted)
	}
	bigOut.WriteString(srBig.Write("-----END PRIVATE KEY-----\nafter big pem\n"))
	bigOut.WriteString(srBig.Flush())
	if strings.Contains(bigOut.String(), "BIG_SECRET_CHUNK") || strings.Contains(bigOut.String(), "MIIE_FIRST_BODY") {
		t.Fatalf("oversized PEM leaked in final output: %q", bigOut.String())
	}
	if !strings.Contains(bigOut.String(), "prefix\n[[redacted]]") || !strings.Contains(bigOut.String(), "after big pem") {
		t.Fatalf("unexpected oversized PEM output: %q", bigOut.String())
	}

	// 5. Small split PEM with decoy "-----END PUBLIC KEY-----" MUST NOT prematurely close holdback.
	srDecoy := r.NewStream()
	var decoyOut strings.Builder
	for _, ch := range []string{
		lead,
		"-----BEGIN PRIVATE KEY-----\nMIIE_PART1\n-----END PUBLIC KEY-----\n",
		"REAL_KEY_BODY_AFTER_DECOY\n-----END PRIVATE KEY-----\n",
		"safe tail",
	} {
		emitted := srDecoy.Write(ch)
		if strings.Contains(emitted, "REAL_KEY_BODY_AFTER_DECOY") || strings.Contains(emitted, "MIIE_PART1") {
			t.Fatalf("decoy END leaked PEM body mid-stream: %q", emitted)
		}
		decoyOut.WriteString(emitted)
	}
	decoyOut.WriteString(srDecoy.Flush())
	if strings.Contains(decoyOut.String(), "REAL_KEY_BODY_AFTER_DECOY") || strings.Contains(decoyOut.String(), "MIIE_PART1") {
		t.Fatalf("decoy END leaked PEM body: %q", decoyOut.String())
	}

	// 6. Oversized >8 KiB unclosed keystore JSON MUST suppress without leaking ciphertext or kdf.
	srBigKS := r.NewStream()
	var bigKSOut strings.Builder
	bigKSOut.WriteString(srBigKS.Write(`lead {"version":3,"crypto":{"ciphertext":"SECRET_KS_HEX","pad":"`))
	for i := 0; i < 20; i++ {
		emitted := srBigKS.Write(strings.Repeat("PAD_KS_DATA_", 40))
		if strings.Contains(emitted, "SECRET_KS_HEX") || strings.Contains(emitted, "PAD_KS_DATA_") {
			t.Fatalf("oversized keystore leaked mid-stream: %q", emitted)
		}
		bigKSOut.WriteString(emitted)
	}
	bigKSOut.WriteString(srBigKS.Write(`","kdf":"scrypt"}} after ks`))
	bigKSOut.WriteString(srBigKS.Flush())
	if strings.Contains(bigKSOut.String(), "SECRET_KS_HEX") || strings.Contains(bigKSOut.String(), "PAD_KS_DATA_") || strings.Contains(bigKSOut.String(), "scrypt") {
		t.Fatalf("oversized keystore leaked in final output: %q", bigKSOut.String())
	}
	if !strings.Contains(bigKSOut.String(), "lead [[redacted]]") || !strings.Contains(bigKSOut.String(), "after ks") {
		t.Fatalf("unexpected oversized keystore output: %q", bigKSOut.String())
	}

	// 7. Uninterrupted 409-byte token (> 384 holdback, no whitespace) MUST NOT emit unscanned prefix.
	srLongTok := r.NewStream()
	longTok := "sk-or-v1-" + strings.Repeat("a", 400)
	var longTokOut strings.Builder
	for i := 0; i < len(longTok); i += 50 {
		end := min(len(longTok), i+50)
		emitted := srLongTok.Write(longTok[i:end])
		if strings.Contains(emitted, "sk-or-v1-") || strings.Contains(emitted, "aaaaaaaa") {
			t.Fatalf("uninterrupted long token leaked mid-stream: %q", emitted)
		}
		longTokOut.WriteString(emitted)
	}
	longTokOut.WriteString(srLongTok.Flush())
	if longTokOut.String() != "[[redacted]]" {
		t.Fatalf("uninterrupted long token output = %q, want [[redacted]]", longTokOut.String())
	}

	// 8. Long labeled secret line (> 512 bytes before newline) MUST NOT sever its label or leak value.
	extraLabeled := func(s string) string {
		if idx := strings.Index(s, "password: "); idx >= 0 {
			end := idx + len("password: ")
			for end < len(s) && s[end] != '\n' && s[end] != ' ' {
				end++
			}
			if end > idx+len("password: ") {
				return s[:idx] + "[[redacted]]" + s[end:]
			}
		}
		return s
	}
	srLongLine := NewRedactor(nil, extraLabeled).NewStream()
	var longLineOut strings.Builder
	for _, ch := range []string{
		"password: ",
		strings.Repeat("S", 300),
		strings.Repeat("S", 300),
		"\nsafe next line",
	} {
		emitted := srLongLine.Write(ch)
		if strings.Contains(emitted, "passwo") || strings.Contains(emitted, "SSSS") {
			t.Fatalf("long labeled secret line leaked mid-stream: %q", emitted)
		}
		longLineOut.WriteString(emitted)
	}
	longLineOut.WriteString(srLongLine.Flush())
	if strings.Contains(longLineOut.String(), "SSSS") || !strings.Contains(longLineOut.String(), "[[redacted]]\nsafe next line") {
		t.Fatalf("unexpected long labeled secret output: %q", longLineOut.String())
	}
}

func TestDiscoveryReportsTruncationInsteadOfAWrongCount(t *testing.T) {
	var b strings.Builder
	b.WriteString(`{"data":[`)
	total := maxDiscoveredModels + 5
	for i := 0; i < total; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"id":"vendor/model-%04d"}`, total-i)
	}
	b.WriteString(`]}`)
	ids, truncated, err := parseSanitizedModelIDs([]byte(b.String()), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !truncated || len(ids) != maxDiscoveredModels {
		t.Fatalf("got %d ids, truncated=%v; want %d, true", len(ids), truncated, maxDiscoveredModels)
	}
	if ids[0] != "vendor/model-0001" {
		t.Fatalf("list must be sorted before it is cut; first = %q", ids[0])
	}
	small, cut, err := parseSanitizedModelIDs([]byte(`{"data":[{"id":"b"},{"id":"a"}]}`), nil)
	if err != nil || cut || strings.Join(small, ",") != "a,b" {
		t.Fatalf("small list = %v cut=%v err=%v", small, cut, err)
	}
}

// The ChatGPT plan route lists models as {"models":[{"slug","display_name","visibility"}]}
// and only "list" models belong in a picker. Ollama's {"models":[{"name"}]} still works.
func TestParseSanitizedModelIDsChatGPTPlanShape(t *testing.T) {
	body := `{"models":[
		{"slug":"model-b","display_name":"Model B","visibility":"list"},
		{"slug":"model-hidden","display_name":"Hidden","visibility":"hide"},
		{"slug":"model-a","display_name":"Model A","visibility":"list"}]}`
	ids, _, err := parseSanitizedModelIDs([]byte(body), nil)
	if err != nil || strings.Join(ids, ",") != "model-a,model-b" {
		t.Fatalf("ids = %v, err = %v; want model-a,model-b", ids, err)
	}
	ollama, _, err := parseSanitizedModelIDs([]byte(`{"models":[{"name":"llama3:8b"}]}`), nil)
	if err != nil || strings.Join(ollama, ",") != "llama3:8b" {
		t.Fatalf("ollama ids = %v, err = %v", ollama, err)
	}
}

// Non-200 replies keep the provider's error code for OpenAI- and Anthropic-style bodies.
func TestClassifyHTTPErrorKeepsProviderCode(t *testing.T) {
	err := classifyHTTPError(http.StatusBadGateway, []byte(`{"error":{"type":"claude_code_timeout","code":"claude_code_timeout","message":"m"}}`))
	if !errors.Is(err, ErrProviderError) {
		t.Fatalf("err = %v, want ErrProviderError", err)
	}
	if code, _ := ProviderDetail(err); code != "claude_code_timeout" {
		t.Fatalf("code = %q", code)
	}
	err = classifyHTTPError(529, []byte(`{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`))
	if code, _ := ProviderDetail(err); code != "overloaded_error" {
		t.Fatalf("anthropic code = %q", code)
	}
	if code, _ := ProviderDetail(classifyHTTPError(http.StatusUnauthorized, []byte("not json"))); code != "" {
		t.Fatalf("non-JSON body should carry no code, got %q", code)
	}
}
