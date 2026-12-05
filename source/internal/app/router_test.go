package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/core"
)

type stubHost struct {
	dataDir  string
	platform string
	version  string
}

func (h stubHost) DataDir() (string, error) { return h.dataDir, nil }
func (h stubHost) Platform() string         { return h.platform }
func (h stubHost) AppVersion() string       { return h.version }

type stubNotifier struct {
	notices []Notice
}

func (n *stubNotifier) Notify(notice Notice) {
	n.notices = append(n.notices, notice)
}

func TestAPIAllowListMatchesGolden(t *testing.T) {
	goldenBytes, err := os.ReadFile(filepath.Join("testdata", "api_methods.golden"))
	if err != nil {
		t.Fatalf("read golden file: %v", err)
	}
	var golden []string
	for _, line := range strings.Split(strings.TrimSpace(string(goldenBytes)), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			golden = append(golden, trimmed)
		}
	}
	slices.Sort(golden)

	api := New(Dependencies{})
	router := NewRouter(api)
	routerMethods := router.Methods()
	if !slices.Equal(routerMethods, golden) {
		t.Fatalf("router methods = %v, golden = %v", routerMethods, golden)
	}

	// Verify exported methods on *API match the exact golden allow-list (DA-03).
	apiType := reflect.TypeOf(api)
	var exported []string
	for i := 0; i < apiType.NumMethod(); i++ {
		m := apiType.Method(i)
		if m.IsExported() {
			exported = append(exported, m.Name)
		}
	}
	slices.Sort(exported)
	if !slices.Equal(exported, golden) {
		t.Fatalf("exported *API methods = %v, golden = %v", exported, golden)
	}
}

func TestRouterPingAndNotice(t *testing.T) {
	fixedTime := time.UnixMilli(1760000000000)
	notifier := &stubNotifier{}
	api := New(Dependencies{
		Host: stubHost{
			dataDir:  t.TempDir(),
			platform: "darwin",
			version:  "0.1.0-dev",
		},
		Notifier: notifier,
		Clock:    func() time.Time { return fixedTime },
	})
	router := NewRouter(api)

	rawResp := router.Dispatch(context.Background(), []byte(`{"method":"Ping","params":{"echo":"hello","emitNotice":true}}`))
	var env struct {
		OK     bool         `json:"ok"`
		Result PingResponse `json:"result"`
		Error  *APIError    `json:"error"`
	}
	if err := json.Unmarshal(rawResp, &env); err != nil {
		t.Fatalf("decode response: %v (%s)", err, rawResp)
	}
	if !env.OK || env.Error != nil {
		t.Fatalf("unexpected error response: %s", rawResp)
	}
	if !env.Result.OK || env.Result.Platform != "darwin" || env.Result.AppVersion != "0.1.0-dev" ||
		env.Result.TimestampMs != 1760000000000 || env.Result.Echo != "hello" || !env.Result.NoticeSent {
		t.Fatalf("unexpected Ping result: %+v", env.Result)
	}
	if len(notifier.notices) != 1 || notifier.notices[0].Kind != "health.pong" {
		t.Fatalf("expected 1 health.pong notice, got %+v", notifier.notices)
	}

	// Zero-value API works safely without panicking on nil clock.
	var zeroAPI API
	resp, err := zeroAPI.Ping(context.Background(), PingRequest{Echo: "zero"})
	if err != nil || !resp.OK || resp.TimestampMs == 0 {
		t.Fatalf("zeroAPI.Ping = %+v, %v", resp, err)
	}
}

func TestRouterRejectsInvalidRequests(t *testing.T) {
	router := NewRouter(New(Dependencies{}))

	cases := []struct {
		name     string
		payload  []byte
		wantCode string
	}{
		{"empty", nil, "invalid_request"},
		{"oversized", make([]byte, MaxIPCRequestBytes+1), "payload_too_large"},
		{"null_envelope", []byte(`null`), "invalid_request"},
		{"array_envelope", []byte(`[]`), "invalid_request"},
		{"malformed_json", []byte(`{"method":"Ping"`), "invalid_request"},
		{"unknown_envelope_field", []byte(`{"method":"Ping","extra":1}`), "invalid_request"},
		{"trailing_garbage", []byte(`{"method":"Ping"}{"method":"Ping"}`), "invalid_request"},
		{"missing_method", []byte(`{"params":{}}`), "invalid_request"},
		{"unknown_method", []byte(`{"method":"ExecShell","params":{}}`), "unknown_method"},
		{"array_params", []byte(`{"method":"Ping","params":[]}`), "invalid_params"},
		{"string_params", []byte(`{"method":"Ping","params":"x"}`), "invalid_params"},
		{"unknown_param_field", []byte(`{"method":"Ping","params":{"bogus":true}}`), "invalid_params"},
		{"echo_too_long", []byte(`{"method":"Ping","params":{"echo":"` + strings.Repeat("a", 129) + `"}}`), "invalid_params"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rawResp := router.Dispatch(context.Background(), tc.payload)
			var env struct {
				OK    bool      `json:"ok"`
				Error *APIError `json:"error"`
			}
			if err := json.Unmarshal(rawResp, &env); err != nil {
				t.Fatalf("unmarshal response: %v (%s)", err, rawResp)
			}
			if env.OK || env.Error == nil || env.Error.Code != tc.wantCode {
				t.Fatalf("got ok=%v err=%+v, want code %q", env.OK, env.Error, tc.wantCode)
			}
		})
	}

	// Null and omitted params succeed for Ping, including with nil context.
	for _, payload := range [][]byte{
		[]byte(`{"method":"Ping"}`),
		[]byte(`{"method":"Ping","params":null}`),
		[]byte(`{"method":"Ping","params":{}}`),
	} {
		rawResp := router.Dispatch(nil, payload) //nolint:staticcheck // testing nil safety
		var env struct {
			OK bool `json:"ok"`
		}
		if err := json.Unmarshal(rawResp, &env); err != nil || !env.OK {
			t.Fatalf("expected ok for %s, got %s", payload, rawResp)
		}
	}
}

func TestRouterErrorSanitizationAndCorrelation(t *testing.T) {
	// Verify nil router and NewRouter(nil) fail closed without panicking.
	var nilRouter *Router
	if methods := nilRouter.Methods(); methods != nil {
		t.Fatalf("nil router Methods = %v, want nil", methods)
	}
	rawNil := nilRouter.Dispatch(context.Background(), []byte(`{"method":"Ping"}`))
	if !strings.Contains(string(rawNil), `"code":"internal_error"`) {
		t.Fatalf("nil router dispatch = %s", rawNil)
	}
	emptyRouter := NewRouter(nil)
	if len(emptyRouter.Methods()) != 0 {
		t.Fatalf("NewRouter(nil) methods = %v", emptyRouter.Methods())
	}

	// Verify raw errors with sensitive details are stripped and typed-nil *APIError is safe.
	var capturedRef core.CorrelationID
	r := &Router{handlers: map[string]methodHandler{}}
	registerMethod(r, "RawFail", func(ctx context.Context, _ struct{}) (struct{}, error) {
		capturedRef = core.RefOf(ctx)
		return struct{}{}, errors.New("dial https://user:sk-secret-key-123@rpc.example.com/v2/secret-path failed")
	})
	registerMethod(r, "TypedNilFail", func(ctx context.Context, _ struct{}) (struct{}, error) {
		var typedNil *APIError
		return struct{}{}, typedNil
	})

	// Invalid incoming correlation ID must be replaced with a valid generated one.
	badCtx := core.WithRef(context.Background(), core.CorrelationID("bad https://secret"))
	rawResp := r.Dispatch(badCtx, []byte(`{"method":"RawFail"}`))
	if capturedRef == "" || capturedRef.Validate() != nil {
		t.Fatalf("expected valid injected correlation ID, got %q", capturedRef)
	}
	if strings.Contains(string(rawResp), "sk-secret") || strings.Contains(string(rawResp), "rpc.example.com") {
		t.Fatalf("sensitive details leaked in IPC response: %s", rawResp)
	}
	var env struct {
		OK    bool      `json:"ok"`
		Error *APIError `json:"error"`
	}
	if err := json.Unmarshal(rawResp, &env); err != nil || env.OK || env.Error == nil || env.Error.Code != "internal_error" {
		t.Fatalf("unexpected sanitized error envelope: %s", rawResp)
	}

	rawTypedNil := r.Dispatch(context.Background(), []byte(`{"method":"TypedNilFail"}`))
	var env2 struct {
		OK    bool      `json:"ok"`
		Error *APIError `json:"error"`
	}
	if err := json.Unmarshal(rawTypedNil, &env2); err != nil || env2.OK || env2.Error == nil || env2.Error.Code != "internal_error" {
		t.Fatalf("typed-nil *APIError must produce internal_error envelope, got: %s", rawTypedNil)
	}

	var nilAPIError *APIError
	if nilAPIError.Error() != "" {
		t.Fatalf("nil (*APIError).Error() = %q", nilAPIError.Error())
	}
}

func TestDispatchTurnsHandlerPanicIntoError(t *testing.T) {
	r := &Router{handlers: map[string]methodHandler{}}
	registerMethod(r, "Boom", func(context.Context, struct{}) (struct{}, error) {
		var s []string
		_ = s[3] // index out of range, as a short RPC topic once did
		return struct{}{}, nil
	})
	raw := r.Dispatch(context.Background(), []byte(`{"method":"Boom"}`))
	var env struct {
		OK    bool      `json:"ok"`
		Error *APIError `json:"error"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || env.OK || env.Error == nil || env.Error.Code != "internal_error" {
		t.Fatalf("panic envelope: %s", raw)
	}
}
