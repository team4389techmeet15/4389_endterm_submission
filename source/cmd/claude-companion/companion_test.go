//go:build unix

package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const testKey = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

type fakeCompleter struct {
	model, system, prompt string
	schema                json.RawMessage
	res                   completion
	err                   error
}

func (f *fakeCompleter) complete(_ context.Context, model, system, prompt string, schema json.RawMessage) (completion, error) {
	f.model, f.system, f.prompt, f.schema = model, system, prompt, schema
	return f.res, f.err
}

func request(t *testing.T, h http.Handler, method, path, body string, mutate func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "http://"+listenAddr+path, strings.NewReader(body))
	req.Host = listenAddr
	req.Header.Set("Authorization", "Bearer "+testKey)
	if mutate != nil {
		mutate(req)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestHandlerRefusesUntrustedCallers(t *testing.T) {
	h := newHandler(testKey, &fakeCompleter{})
	cases := map[string]func(*http.Request){
		"wrong host (DNS rebinding)": func(r *http.Request) { r.Host = "evil.example:42874" },
		"browser origin":             func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") },
		"browser fetch metadata":     func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") },
		"missing key":                func(r *http.Request) { r.Header.Del("Authorization") },
		"wrong key":                  func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+strings.Repeat("0", 64)) },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			rec := request(t, h, http.MethodGet, "/v1/models", "", mutate)
			if rec.Code != http.StatusForbidden && rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401 or 403", rec.Code)
			}
		})
	}
}

func TestModelsListsAliases(t *testing.T) {
	rec := request(t, newHandler(testKey, &fakeCompleter{}), http.MethodGet, "/v1/models", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	var out struct{ Data []struct{ ID string } }
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || len(out.Data) != len(modelAliases) {
		t.Fatalf("unexpected models body %s (%v)", rec.Body, err)
	}
}

func TestChatCompletionPassesSchemaAndEncodesHistory(t *testing.T) {
	fc := &fakeCompleter{res: completion{text: `{"tool":"reply","args":{"text":"hi"}}`, inputTokens: 5, outputTokens: 7}}
	body := `{"model":"sonnet","messages":[
		{"role":"system","content":"SYS"},
		{"role":"user","content":"first"},
		{"role":"assistant","content":"ok"},
		{"role":"user","content":[{"type":"text","text":"second \"quoted\""}]}],
		"response_format":{"type":"json_schema","json_schema":{"name":"step","schema":{"type":"object","properties":{"tool":{"enum":["reply"]}}}}}}`
	rec := request(t, newHandler(testKey, fc), http.MethodPost, "/v1/chat/completions", body, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	if fc.model != "sonnet" || fc.system != "SYS" {
		t.Fatalf("model/system = %q/%q", fc.model, fc.system)
	}
	if !strings.Contains(string(fc.schema), `"enum":["reply"]`) {
		t.Fatalf("schema not passed: %s", fc.schema)
	}
	// History is JSON-encoded, so quotes inside a message cannot break out of it.
	if !strings.Contains(fc.prompt, `"content":"second \"quoted\""`) || strings.Contains(fc.prompt, "SYS") {
		t.Fatalf("unexpected prompt: %s", fc.prompt)
	}
	var out struct {
		Choices []struct {
			Message struct{ Content string } `json:"message"`
		} `json:"choices"`
		Usage struct {
			TotalTokens int `json:"total_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Choices) != 1 || out.Choices[0].Message.Content != fc.res.text || out.Usage.TotalTokens != 12 {
		t.Fatalf("unexpected completion: %s", rec.Body)
	}
}

func TestChatRejectsUnsafeInput(t *testing.T) {
	h := newHandler(testKey, &fakeCompleter{})
	for name, body := range map[string]string{
		"flag-like model":    `{"model":"--dangerously-skip-permissions","messages":[{"role":"user","content":"x"}]}`,
		"native tools":       `{"model":"sonnet","tools":[{"type":"function"}],"messages":[{"role":"user","content":"x"}]}`,
		"last turn not user": `{"model":"sonnet","messages":[{"role":"user","content":"x"},{"role":"assistant","content":"y"}]}`,
		"image part":         `{"model":"sonnet","messages":[{"role":"user","content":[{"type":"image_url"}]}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			if rec := request(t, h, http.MethodPost, "/v1/chat/completions", body, nil); rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body)
			}
		})
	}
}

func TestChatStreamFormat(t *testing.T) {
	fc := &fakeCompleter{res: completion{text: "hello"}}
	rec := request(t, newHandler(testKey, fc), http.MethodPost, "/v1/chat/completions",
		`{"model":"haiku","stream":true,"messages":[{"role":"user","content":"x"}]}`, nil)
	b := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(b, `"content":"hello"`) || !strings.HasSuffix(b, "data: [DONE]\n\n") {
		t.Fatalf("unexpected stream: %d %s", rec.Code, b)
	}
}

func TestRunnerArgsLockDownClaudeCode(t *testing.T) {
	r := &runner{}
	args := r.args("sonnet", "", json.RawMessage(`{"type":"object"}`))
	for _, want := range []string{"-p", "--safe-mode", "--strict-mcp-config", "--disable-slash-commands", "--no-session-persistence", "--json-schema"} {
		if !slices.Contains(args, want) {
			t.Fatalf("args missing %s: %q", want, args)
		}
	}
	i := slices.Index(args, "--tools")
	if i < 0 || args[i+1] != "" {
		t.Fatalf(`want --tools "": %q`, args)
	}
	j := slices.Index(args, "--system-prompt")
	if j < 0 || args[j+1] == "" {
		t.Fatalf("want a replacement system prompt: %q", args)
	}
}

// fakeClaude writes a script that records its arguments, working directory, stdin and
// environment, then prints the given JSON result.
func fakeClaude(t *testing.T, result string, exitCode int) (bin, record string) {
	t.Helper()
	dir := t.TempDir()
	record = filepath.Join(dir, "record")
	bin = filepath.Join(dir, "claude")
	script := "#!/bin/sh\n" +
		"{ printf 'ARGS:'; for a in \"$@\"; do printf '[%s]' \"$a\"; done; echo; " +
		"echo \"PWD:$(pwd)\"; echo \"PROXY:$HTTPS_PROXY\"; echo \"NOTRAFFIC:$CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC\"; " +
		"echo \"STDIN:$(cat)\"; } > '" + record + "'\n" +
		"cat <<'EOF'\n" + result + "\nEOF\n" +
		"exit " + string(rune('0'+exitCode)) + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return bin, record
}

func TestRunnerRunsCLIWithStdinPromptAndStructuredOutput(t *testing.T) {
	bin, record := fakeClaude(t, `{"type":"result","subtype":"success","is_error":false,"result":"ignored","structured_output":{"tool":"reply"},"usage":{"input_tokens":3,"output_tokens":4}}`, 0)
	r := &runner{bin: bin, httpsProxy: "http://127.0.0.1:9080", timeout: 10 * time.Second}
	res, err := r.complete(context.Background(), "sonnet", "SYS", "SECRET-PROMPT", json.RawMessage(`{"type":"object"}`))
	if err != nil {
		t.Fatalf("complete: %v", err)
	}
	if res.text != `{"tool":"reply"}` || res.inputTokens != 3 || res.outputTokens != 4 {
		t.Fatalf("unexpected result %+v", res)
	}
	raw, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	rec := string(raw)
	if strings.Contains(rec[:strings.Index(rec, "PWD:")], "SECRET-PROMPT") {
		t.Fatalf("prompt leaked into argv: %s", rec)
	}
	if !strings.Contains(rec, "STDIN:SECRET-PROMPT") || !strings.Contains(rec, "PROXY:http://127.0.0.1:9080") || !strings.Contains(rec, "NOTRAFFIC:1") {
		t.Fatalf("unexpected child setup: %s", rec)
	}
	if !strings.Contains(rec, "claude-companion-") {
		t.Fatalf("child did not run in a temporary directory: %s", rec)
	}
}

func TestRunnerReportsCLIErrors(t *testing.T) {
	bin, _ := fakeClaude(t, `{"type":"result","subtype":"error","is_error":true,"result":"Not logged in. Run claude and /login."}`, 1)
	r := &runner{bin: bin, timeout: 10 * time.Second}
	_, err := r.complete(context.Background(), "sonnet", "", "x", nil)
	if err == nil || !strings.Contains(err.Error(), "Not logged in") {
		t.Fatalf("want sign-in error, got %v", err)
	}
}

func TestValidateProxy(t *testing.T) {
	for in, ok := range map[string]bool{
		"":                          true,
		"http://127.0.0.1:9080":     true,
		"http://[::1]:9080":         true,
		"socks5://127.0.0.1:9050":   false,
		"http://proxy.example:8080": false,
		"http://127.0.0.1":          false,
		"http://u:p@127.0.0.1:9080": false,
	} {
		if _, err := validateProxy(in); (err == nil) != ok {
			t.Errorf("validateProxy(%q) err=%v, want ok=%v", in, err, ok)
		}
	}
}

func TestLoadOrCreateKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "key")
	k1, created, err := loadOrCreateKey(path)
	if err != nil || !created || !validKey(k1) {
		t.Fatalf("create: %q %v %v", k1, created, err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("key file mode = %v (%v), want 0600", info.Mode().Perm(), err)
	}
	k2, created, err := loadOrCreateKey(path)
	if err != nil || created || k2 != k1 {
		t.Fatalf("reload: %q %v %v", k2, created, err)
	}
}

func TestCheckSignedIn(t *testing.T) {
	dir := t.TempDir()
	write := func(name, out string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n[ \"$1 $2\" = \"auth status\" ] || exit 9\ncat <<'EOF'\n"+out+"\nEOF\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	if in, ok := checkSignedIn(context.Background(), write("out", `{"loggedIn": false, "authMethod": "none"}`)); !ok || in {
		t.Fatalf("signed out: in=%v ok=%v", in, ok)
	}
	if in, ok := checkSignedIn(context.Background(), write("in", `{"loggedIn": true}`)); !ok || !in {
		t.Fatalf("signed in: in=%v ok=%v", in, ok)
	}
	if _, ok := checkSignedIn(context.Background(), write("junk", `not json`)); ok {
		t.Fatal("unreadable output must report ok=false")
	}
}

// A failed run reaches Verity as a specific code, so the person can see why.
func TestChatReportsSpecificCLIErrorCode(t *testing.T) {
	f := &fakeCompleter{err: &cliError{code: "claude_code_error_max_structured_output_retries", msg: "retries"}}
	rec := request(t, newHandler(testKey, f), http.MethodPost, "/v1/chat/completions",
		`{"model":"sonnet","messages":[{"role":"user","content":"hi"}]}`, nil)
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), `"code":"claude_code_error_max_structured_output_retries"`) {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
}

func TestCLIErrorCode(t *testing.T) {
	for _, tc := range []struct{ subtype, result, want string }{
		{"error", "Not logged in · Please run /login", "claude_code_not_signed_in"},
		{"error_max_structured_output_retries", "", "claude_code_error_max_structured_output_retries"},
		{"error_during_execution", "boom", "claude_code_error_during_execution"},
		{"Weird Subtype!", "", "claude_code_error"},
		{"", "", "claude_code_error"},
	} {
		if got := cliErrorCode(tc.subtype, tc.result); got != tc.want {
			t.Errorf("cliErrorCode(%q, %q) = %q, want %q", tc.subtype, tc.result, got, tc.want)
		}
	}
}

// Verity's grammar schema carries pattern and maxLength on tool arguments. Claude Code
// fails the run on them, so the companion removes them as keywords, never as argument names.
func TestChatStripsUnsupportedSchemaKeywords(t *testing.T) {
	f := &fakeCompleter{res: completion{text: `{"result":{"tool":"reply","args":{"text":"ok"}}}`}}
	body := `{"model":"sonnet","messages":[{"role":"user","content":"balance"}],
	"response_format":{"type":"json_schema","json_schema":{"name":"step","strict":true,"schema":
	{"anyOf":[{"type":"object","properties":{"tool":{"const":"get_balance"},"args":{"type":"object",
	"properties":{"account":{"type":"string","pattern":"^\\[MY_WALLET\\]$","maxLength":64},
	"pattern":{"type":"string","maxLength":5}},"required":["account"]}}}]}}}}`
	rec := request(t, newHandler(testKey, f), http.MethodPost, "/v1/chat/completions", body, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	got := string(f.schema)
	if strings.Contains(got, `"maxLength"`) || strings.Contains(got, `"^\\[MY_WALLET\\]$"`) {
		t.Fatalf("unsupported keywords reached Claude Code: %s", got)
	}
	if !strings.Contains(got, `"pattern":{"type":"string"}`) || !strings.Contains(got, `"required":["account"]`) {
		t.Fatalf("argument named pattern or other keywords were lost: %s", got)
	}
}

// A root anyOf is wrapped in an object for Claude Code (whose API needs a top-level
// "type":"object"), and the reply is unwrapped before it reaches Verity.
func TestChatWrapsRootAnyOfAndUnwrapsReply(t *testing.T) {
	f := &fakeCompleter{res: completion{text: `{"result":{"tool":"get_balance","args":{"account":"[MY_WALLET]"}}}`}}
	body := `{"model":"sonnet","messages":[{"role":"user","content":"balance"}],
	"response_format":{"type":"json_schema","json_schema":{"name":"step","schema":{"anyOf":[{"type":"object"},{"type":"object"}]}}}}`
	rec := request(t, newHandler(testKey, f), http.MethodPost, "/v1/chat/completions", body, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	var sent map[string]any
	if err := json.Unmarshal(f.schema, &sent); err != nil || sent["type"] != "object" {
		t.Fatalf("schema sent to Claude Code = %s", f.schema)
	}
	var resp struct {
		Choices []struct {
			Message struct{ Content string } `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || len(resp.Choices) != 1 {
		t.Fatalf("bad response %s", rec.Body.String())
	}
	if got := resp.Choices[0].Message.Content; got != `{"tool":"get_balance","args":{"account":"[MY_WALLET]"}}` {
		t.Fatalf("content = %s, want the unwrapped choice", got)
	}

	// A reply without the wrapper field is refused rather than passed on.
	f.res.text = `{"tool":"reply"}`
	if rec := request(t, newHandler(testKey, f), http.MethodPost, "/v1/chat/completions", body, nil); rec.Code != http.StatusBadGateway {
		t.Fatalf("unwrapped reply: status %d, want 502", rec.Code)
	}
}

// A plain object schema is passed through unwrapped.
func TestStructuredOutputSchemaKeepsPlainObject(t *testing.T) {
	out, wrapped, err := structuredOutputSchema(json.RawMessage(`{"type":"object","properties":{"tool":{"const":"reply"}}}`))
	if err != nil || wrapped || string(out) != `{"properties":{"tool":{"const":"reply"}},"type":"object"}` {
		t.Fatalf("out=%s wrapped=%v err=%v", out, wrapped, err)
	}
}
