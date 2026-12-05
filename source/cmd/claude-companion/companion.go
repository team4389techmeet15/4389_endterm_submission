//go:build unix

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	maxRequestBytes = 2 << 20 // a chat request: history, system prompt and one schema
	maxOutputBytes  = 4 << 20 // claude's JSON result on stdout
	maxStderrBytes  = 8 << 10 // kept only for a short diagnostic line
	keyHexLen       = 64
)

// modelAliases are the Claude Code model aliases offered to Verity. Claude Code maps
// each to a current model; the companion does not pin versions.
var modelAliases = []string{"sonnet", "opus", "haiku"}

// modelIDPattern keeps a model value from being read as a CLI flag.
var modelIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// telemetryOff turns off Claude Code's optional traffic: usage metrics, error reports,
// feedback surveys and other non-essential requests (code.claude.com/docs/en/data-usage).
var telemetryOff = []string{
	"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
	"DISABLE_TELEMETRY=1",
	"DISABLE_ERROR_REPORTING=1",
	"CLAUDE_CODE_DISABLE_FEEDBACK_SURVEY=1",
}

// ---- key ----

// loadOrCreateKey reads the companion key from path, or creates a random one there with
// mode 0600 inside a 0700 directory.
func loadOrCreateKey(path string) (string, bool, error) {
	if path == "" {
		return "", false, errors.New("no key file path; pass -key-file")
	}
	raw, err := os.ReadFile(path)
	if err == nil {
		k := strings.TrimSpace(string(raw))
		if !validKey(k) {
			return "", false, fmt.Errorf("%s does not hold a %d-character hex key; delete it to create a new one", path, keyHexLen)
		}
		return k, false, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", false, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", false, err
	}
	var b [keyHexLen / 2]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", false, err
	}
	k := hex.EncodeToString(b[:])
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", false, err
	}
	if _, err := f.WriteString(k + "\n"); err != nil {
		_ = f.Close()
		return "", false, err
	}
	return k, true, f.Close()
}

func validKey(k string) bool {
	if len(k) != keyHexLen {
		return false
	}
	_, err := hex.DecodeString(k)
	return err == nil
}

// ---- configuration checks ----

// checkSignedIn runs `claude auth status`, which reads the CLI's sign-in state without
// sending a model request, and reports whether the CLI is signed in. ok is false when
// the state could not be read.
func checkSignedIn(ctx context.Context, bin string) (signedIn, ok bool) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "auth", "status")
	cmd.Env = append(os.Environ(), telemetryOff...)
	var out limitedBuffer
	out.limit = 64 << 10
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil && out.Len() == 0 {
		return false, false
	}
	var st struct {
		LoggedIn *bool `json:"loggedIn"`
	}
	if json.Unmarshal(bytes.TrimSpace(out.Bytes()), &st) != nil || st.LoggedIn == nil {
		return false, false
	}
	return *st.LoggedIn, true
}

func lookPathClaude() (string, error) {
	return exec.LookPath("claude")
}

// validateProxy accepts an empty value or an http:// proxy on a literal loopback
// address, which is how Tor's HTTPTunnelPort is reached.
func validateProxy(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	if u.Scheme != "http" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" {
		return "", errors.New("use http://127.0.0.1:<port> or http://[::1]:<port>")
	}
	host := u.Hostname()
	if (host != "127.0.0.1" && host != "::1") || u.Port() == "" {
		return "", errors.New("the proxy must be a literal loopback address with a port")
	}
	return "http://" + u.Host, nil
}

// ---- HTTP API ----

type chatMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type chatRequest struct {
	Model          string          `json:"model"`
	Messages       []chatMessage   `json:"messages"`
	Stream         bool            `json:"stream"`
	Tools          json.RawMessage `json:"tools"`
	ResponseFormat *struct {
		Type       string `json:"type"`
		JSONSchema *struct {
			Schema json.RawMessage `json:"schema"`
		} `json:"json_schema"`
	} `json:"response_format"`
}

type completion struct {
	text         string
	inputTokens  int
	outputTokens int
}

// completer runs one completion. runner is the real implementation; tests replace it.
type completer interface {
	complete(ctx context.Context, model, system, prompt string, schema json.RawMessage) (completion, error)
}

type handler struct {
	key  []byte
	run  completer
	busy sync.Mutex // one claude process at a time
}

func newHandler(key string, run completer) http.Handler {
	return &handler{key: []byte(key), run: run}
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	// Only Verity's Go egress talks to this server. A browser request carries Origin or
	// Sec-Fetch-Site, and a DNS-rebinding page carries a different Host.
	if r.Host != listenAddr {
		writeError(w, http.StatusForbidden, "forbidden_host", "requests must target "+listenAddr)
		return
	}
	if r.Header.Get("Origin") != "" || r.Header.Get("Sec-Fetch-Site") != "" {
		writeError(w, http.StatusForbidden, "browser_request", "browser requests are refused")
		return
	}
	if !h.authorized(r) {
		writeError(w, http.StatusUnauthorized, "invalid_api_key", "missing or wrong companion key")
		return
	}

	switch r.URL.Path {
	case "/v1/models":
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "use GET")
			return
		}
		h.models(w)
	case "/v1/chat/completions":
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "use POST")
			return
		}
		h.chat(w, r)
	default:
		writeError(w, http.StatusNotFound, "not_found", "unknown path")
	}
}

func (h *handler) authorized(r *http.Request) bool {
	got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(strings.TrimSpace(got)), h.key) == 1
}

func (h *handler) models(w http.ResponseWriter) {
	type model struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		OwnedBy string `json:"owned_by"`
	}
	out := struct {
		Object string  `json:"object"`
		Data   []model `json:"data"`
	}{Object: "list"}
	for _, id := range modelAliases {
		out.Data = append(out.Data, model{ID: id, Object: "model", OwnedBy: "claude-code"})
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *handler) chat(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBytes+1))
	if err != nil || len(body) > maxRequestBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body is too large")
		return
	}
	var req chatRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", "request body is not valid JSON")
		return
	}
	if !modelIDPattern.MatchString(req.Model) {
		writeError(w, http.StatusBadRequest, "invalid_model", "model must be a Claude Code alias such as sonnet")
		return
	}
	if len(bytes.TrimSpace(req.Tools)) > 0 && string(bytes.TrimSpace(req.Tools)) != "null" {
		// Claude Code's tools stay off. Verity's Claude Code preset uses the grammar wire,
		// which asks for one JSON choice through response_format instead.
		writeError(w, http.StatusBadRequest, "tools_unsupported", "native tools are not supported; use response_format")
		return
	}
	system, prompt, err := buildPrompt(req.Messages)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_messages", err.Error())
		return
	}
	var schema json.RawMessage
	wrapped := false
	if rf := req.ResponseFormat; rf != nil && rf.Type == "json_schema" && rf.JSONSchema != nil {
		schema, wrapped, err = structuredOutputSchema(rf.JSONSchema.Schema)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_schema", "response_format schema is not valid JSON")
			return
		}
	}

	h.busy.Lock()
	start := time.Now()
	res, err := h.run.complete(r.Context(), req.Model, system, prompt, schema)
	h.busy.Unlock()
	if err != nil {
		log.Printf("run failed after %s: %v", time.Since(start).Round(time.Millisecond), err)
		var ce *cliError
		if errors.As(err, &ce) {
			code := ce.code
			if code == "" {
				code = "claude_code_error"
			}
			writeError(w, http.StatusBadGateway, code, ce.Error())
			return
		}
		writeError(w, http.StatusBadGateway, "claude_code_error", "Claude Code did not return a result")
		return
	}
	if wrapped {
		inner, uErr := unwrapResult(res.text)
		if uErr != nil {
			log.Printf("run returned no %q field: %v", wrapKey, uErr)
			writeError(w, http.StatusBadGateway, "claude_code_bad_output", "Claude Code's structured output did not match the request")
			return
		}
		res.text = inner
	}
	log.Printf("run ok in %s (in=%d out=%d tokens)", time.Since(start).Round(time.Millisecond), res.inputTokens, res.outputTokens)

	id := "chatcmpl-" + randomHex(12)
	created := time.Now().Unix()
	if req.Stream {
		writeStream(w, id, created, req.Model, res)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":      id,
		"object":  "chat.completion",
		"created": created,
		"model":   req.Model,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       map[string]any{"role": "assistant", "content": res.text},
			"finish_reason": "stop",
		}},
		"usage": map[string]int{
			"prompt_tokens":     res.inputTokens,
			"completion_tokens": res.outputTokens,
			"total_tokens":      res.inputTokens + res.outputTokens,
		},
	})
}

// buildPrompt joins system messages into the system prompt and encodes the rest of the
// conversation as a JSON array, so text inside a message cannot pose as another turn.
func buildPrompt(msgs []chatMessage) (string, string, error) {
	type turn struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	}
	var system []string
	var turns []turn
	for _, m := range msgs {
		text, err := contentText(m.Content)
		if err != nil {
			return "", "", err
		}
		switch m.Role {
		case "system", "developer":
			if strings.TrimSpace(text) != "" {
				system = append(system, text)
			}
		case "user", "assistant", "tool":
			turns = append(turns, turn{Role: m.Role, Content: text})
		default:
			return "", "", fmt.Errorf("unsupported message role %q", m.Role)
		}
	}
	if len(turns) == 0 || turns[len(turns)-1].Role == "assistant" {
		return "", "", errors.New("the last message must come from the user")
	}
	enc, err := json.Marshal(turns)
	if err != nil {
		return "", "", err
	}
	prompt := "The conversation so far is this JSON array of messages, oldest first:\n" +
		string(enc) +
		"\n\nWrite the next assistant message. Follow the system prompt."
	return strings.Join(system, "\n\n"), prompt, nil
}

// contentText accepts a string or an array of text parts.
func contentText(raw json.RawMessage) (string, error) {
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return "", nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s, nil
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parts); err != nil {
		return "", errors.New("message content must be a string or text parts")
	}
	var b strings.Builder
	for _, p := range parts {
		if p.Type != "text" {
			return "", fmt.Errorf("unsupported content part %q", p.Type)
		}
		b.WriteString(p.Text)
	}
	return b.String(), nil
}

func writeStream(w http.ResponseWriter, id string, created int64, model string, res completion) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	chunk := func(delta map[string]any, finish any) {
		b, _ := json.Marshal(map[string]any{
			"id": id, "object": "chat.completion.chunk", "created": created, "model": model,
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
		})
		fmt.Fprintf(w, "data: %s\n\n", b)
	}
	chunk(map[string]any{"role": "assistant", "content": res.text}, nil)
	chunk(map[string]any{}, "stop")
	fmt.Fprint(w, "data: [DONE]\n\n")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"type": code, "code": code, "message": msg}})
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// ---- running claude ----

type runner struct {
	bin        string
	httpsProxy string
	timeout    time.Duration
}

// cliError is a failure Claude Code reported itself, such as not being signed in. Its
// text comes from Claude Code's result, trimmed to one short line.
type cliError struct {
	// code is a short identifier Verity shows as the provider code, such as
	// claude_code_timeout or claude_code_error_max_structured_output_retries.
	code string
	msg  string
}

func (e *cliError) Error() string { return e.msg }

// cliResult is the part of `claude -p --output-format json` the companion reads.
type cliResult struct {
	IsError          bool            `json:"is_error"`
	Subtype          string          `json:"subtype"`
	Result           string          `json:"result"`
	StructuredOutput json.RawMessage `json:"structured_output"`
	Usage            struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	} `json:"usage"`
}

// args returns the locked-down command line for one run.
func (r *runner) args(model, system string, schema json.RawMessage) []string {
	if strings.TrimSpace(system) == "" {
		// Replace Claude Code's default coding-agent prompt even when Verity sends none.
		system = "You are a helpful assistant."
	}
	a := []string{
		"-p",
		"--safe-mode",
		"--tools", "",
		"--strict-mcp-config",
		"--disable-slash-commands",
		"--no-session-persistence",
		"--output-format", "json",
		"--model", model,
		"--system-prompt", system,
	}
	if len(bytes.TrimSpace(schema)) > 0 {
		a = append(a, "--json-schema", string(schema))
	}
	return a
}

// env returns the child environment: the person's own environment (where Claude Code
// finds its sign-in), telemetry off, and the optional proxy.
func (r *runner) env() []string {
	env := append(os.Environ(), telemetryOff...)
	if r.httpsProxy != "" {
		// Claude Code reads https_proxy before HTTPS_PROXY, so set both.
		env = append(env, "HTTPS_PROXY="+r.httpsProxy, "https_proxy="+r.httpsProxy, "NO_PROXY=", "no_proxy=")
	}
	return env
}

func (r *runner) complete(ctx context.Context, model, system, prompt string, schema json.RawMessage) (completion, error) {
	dir, err := os.MkdirTemp("", "claude-companion-*")
	if err != nil {
		return completion{}, err
	}
	defer os.RemoveAll(dir)

	runCtx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, r.bin, r.args(model, system, schema)...)
	cmd.Dir = dir
	cmd.Env = r.env()
	// The prompt goes through stdin so it never appears in the process list.
	cmd.Stdin = strings.NewReader(prompt)
	var stdout, stderr limitedBuffer
	stdout.limit, stderr.limit = maxOutputBytes, maxStderrBytes
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	// Run in its own process group so a timeout stops anything the CLI started too.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second

	runErr := cmd.Run()
	if stdout.overflow {
		return completion{}, &cliError{code: "claude_code_output_too_large", msg: "claude output exceeded the size limit"}
	}
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		return completion{}, &cliError{code: "claude_code_timeout", msg: "Claude Code did not finish within " + r.timeout.String()}
	}
	var res cliResult
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &res); err != nil {
		if runErr != nil {
			return completion{}, fmt.Errorf("claude exited: %v; stderr: %s", runErr, firstLine(stderr.String()))
		}
		return completion{}, errors.New("claude did not print a JSON result")
	}
	if res.IsError {
		// On an error result, Result holds Claude Code's message, such as a sign-in hint.
		msg := firstLine(res.Result)
		if msg == "" {
			msg = "Claude Code reported an error (" + res.Subtype + ")"
		}
		return completion{}, &cliError{code: cliErrorCode(res.Subtype, res.Result), msg: msg}
	}
	if runErr != nil {
		return completion{}, &cliError{code: "claude_code_exit_error", msg: "Claude Code exited with an error"}
	}
	text := res.Result
	if so := bytes.TrimSpace(res.StructuredOutput); len(so) > 0 && string(so) != "null" {
		text = string(so)
	}
	return completion{text: text, inputTokens: res.Usage.InputTokens, outputTokens: res.Usage.OutputTokens}, nil
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

// limitedBuffer keeps at most limit bytes and records whether more arrived.
type limitedBuffer struct {
	bytes.Buffer
	limit    int
	overflow bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if room := b.limit - b.Len(); room < len(p) {
		if room > 0 {
			b.Buffer.Write(p[:room])
		}
		b.overflow = true
		return len(p), nil
	}
	return b.Buffer.Write(p)
}

// cliErrorCode turns an error result from `claude -p` into a short code. The subtype,
// such as error_max_structured_output_retries, is kept when it is a plain identifier.
func cliErrorCode(subtype, result string) string {
	if strings.Contains(strings.ToLower(result), "not logged in") {
		return "claude_code_not_signed_in"
	}
	if subtype != "" && len(subtype) <= 48 {
		ok := true
		for _, r := range subtype {
			if !(r == '_' || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')) {
				ok = false
				break
			}
		}
		if ok {
			return "claude_code_" + subtype
		}
	}
	return "claude_code_error"
}

// unsupportedSchemaKeywords are JSON Schema keywords that Claude's structured outputs do
// not accept. Verity's tool argument schemas use them, for example a handle pattern
// with a maxLength, and Claude Code fails the whole run when they are present.
var unsupportedSchemaKeywords = []string{"maxLength", "pattern"}

// wrapKey names the property that holds Verity's choice when its schema has to be
// wrapped in an object.
const wrapKey = "result"

// structuredOutputSchema returns the schema Claude Code gets for --json-schema:
//   - without unsupportedSchemaKeywords. Removing them only loosens what Claude is asked
//     for: Verity still checks every reply against its full schema before it uses it.
//   - wrapped as {"type":"object","properties":{"result":<schema>}} when the root is not a
//     plain object schema. Claude Code sends the schema as a tool input_schema, and the
//     Claude API requires a top-level "type":"object" there; Verity's grammar schema is a
//     root anyOf once it offers a tool besides reply. wrapped reports this, so the caller
//     unwraps the reply.
func structuredOutputSchema(schema json.RawMessage) (out json.RawMessage, wrapped bool, err error) {
	if len(bytes.TrimSpace(schema)) == 0 {
		return nil, false, nil
	}
	var v any
	dec := json.NewDecoder(bytes.NewReader(schema))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil, false, err
	}
	// keywords is false for a "properties" map, whose keys are argument names.
	var strip func(n any, keywords bool)
	strip = func(n any, keywords bool) {
		switch t := n.(type) {
		case map[string]any:
			if keywords {
				for _, k := range unsupportedSchemaKeywords {
					delete(t, k)
				}
			}
			for k, child := range t {
				strip(child, !keywords || k != "properties")
			}
		case []any:
			for _, child := range t {
				strip(child, true)
			}
		}
	}
	strip(v, true)
	if root, ok := v.(map[string]any); !ok || !plainObjectSchema(root) {
		v = map[string]any{
			"type":                 "object",
			"properties":           map[string]any{wrapKey: v},
			"required":             []any{wrapKey},
			"additionalProperties": false,
		}
		wrapped = true
	}
	out, err = json.Marshal(v)
	return out, wrapped, err
}

// plainObjectSchema reports whether root is "type":"object" without a top-level
// anyOf, oneOf or allOf, which tool input schemas do not accept.
func plainObjectSchema(root map[string]any) bool {
	if t, _ := root["type"].(string); t != "object" {
		return false
	}
	for _, k := range []string{"anyOf", "oneOf", "allOf"} {
		if _, ok := root[k]; ok {
			return false
		}
	}
	return true
}

// unwrapResult returns the "result" value of a wrapped structured output.
func unwrapResult(text string) (string, error) {
	var outer map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &outer); err != nil {
		return "", err
	}
	inner, ok := outer[wrapKey]
	if !ok || len(bytes.TrimSpace(inner)) == 0 {
		return "", errors.New("missing field")
	}
	return string(inner), nil
}
