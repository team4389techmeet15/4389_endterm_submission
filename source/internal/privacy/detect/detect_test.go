package detect

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"accesslayer/internal/egress"
)

type fakeSpan struct {
	Start, End int
	Label      string
	Confidence float64
}

// fakeHelper speaks the helper protocol in process. Offsets are code points, as in Python.
type fakeHelper struct {
	key           []byte
	model, policy string
	ready         bool
	spans         func(text string) []fakeSpan
	tamper        bool
	nonces        map[string]bool
	sawText       bool
}

func (f *fakeHelper) mac(parts ...string) string {
	h := hmac.New(sha256.New, f.key)
	for _, p := range parts {
		h.Write([]byte(p + "\n"))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (f *fakeHelper) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var req map[string]string
	_ = json.Unmarshal(body, &req)
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case egress.DetectorChallengePath:
		server := hex.EncodeToString([]byte(strings.Repeat("n", 16)))
		f.nonces[server] = true
		ready := "false"
		if f.ready {
			ready = "true"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"server_nonce": server, "ready": f.ready, "model": f.model, "policy": f.policy,
			"proof": f.mac("verity-detector/v1/helper", req["client_nonce"], server, f.model, f.policy, ready)})
	case egress.DetectorDetectPath:
		f.sawText = true
		sum := sha256.Sum256([]byte(req["payload"]))
		if !f.nonces[req["server_nonce"]] || req["mac"] != f.mac("verity-detector/v1/request", req["server_nonce"], hex.EncodeToString(sum[:])) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		delete(f.nonces, req["server_nonce"])
		var texts []string
		_ = json.Unmarshal([]byte(req["payload"]), &texts)
		results := make([][]map[string]any, len(texts))
		for i, t := range texts {
			results[i] = []map[string]any{}
			for _, s := range f.spans(t) {
				results[i] = append(results[i], map[string]any{"start": s.Start, "end": s.End, "label": s.Label, "confidence": s.Confidence})
			}
		}
		payload, _ := json.Marshal(map[string]any{"results": results})
		ps := sha256.Sum256(payload)
		mac := f.mac("verity-detector/v1/result", req["server_nonce"], hex.EncodeToString(ps[:]))
		if f.tamper {
			payload = bytes.Replace(payload, []byte(`"person"`), []byte(`"email"`), 1)
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"payload": string(payload), "mac": mac})
	}
}

type httpPoster struct{ url string }

func (p httpPoster) Post(ctx context.Context, rel string, body []byte) (*egress.Response, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, p.url+rel, bytes.NewReader(body))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	return &egress.Response{StatusCode: resp.StatusCode, Body: data}, err
}

var testKey = bytes.Repeat([]byte{7}, 32)

func newFake(t *testing.T) (*fakeHelper, *Client) {
	t.Helper()
	f := &fakeHelper{key: testKey, model: ModelID + "@" + ModelRevision, policy: PolicySHA256, ready: true, nonces: map[string]bool{},
		spans: func(text string) []fakeSpan {
			// "Zoë Lind" starts after "Pay " (4 code points) and is 8 code points long.
			if strings.HasPrefix(text, "Pay Zoë Lind") {
				return []fakeSpan{{4, 12, "person", 0.9}}
			}
			return nil
		}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c, err := New(httpPoster{srv.URL}, testKey)
	if err != nil {
		t.Fatal(err)
	}
	return f, c
}

func TestDetectMapsCodePointsToBytes(t *testing.T) {
	_, c := newFake(t)
	text := "Pay Zoë Lind 3 ETH"
	got, err := c.Detect(context.Background(), []string{text, "nothing here"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || len(got[0]) != 1 || text[got[0][0].Start:got[0][0].End] != "Zoë Lind" || len(got[1]) != 0 {
		t.Fatalf("spans = %+v", got)
	}
}

func TestDetectRefusesUnauthenticatedOrUnpinnedHelpers(t *testing.T) {
	ctx := context.Background()
	f, _ := newFake(t)
	srv := httptest.NewServer(f)
	defer srv.Close()
	wrong, _ := New(httpPoster{srv.URL}, bytes.Repeat([]byte{9}, 32))
	if _, err := wrong.Detect(ctx, []string{"Pay Zoë Lind"}); !errors.Is(err, ErrAuth) || f.sawText {
		t.Fatalf("wrong key: err %v, helper saw text %v", err, f.sawText)
	}
	for name, mutate := range map[string]func(*fakeHelper){
		"model":  func(f *fakeHelper) { f.model = ModelID + "@other" },
		"policy": func(f *fakeHelper) { f.policy = strings.Repeat("0", 64) },
	} {
		f, c := newFake(t)
		mutate(f)
		if _, err := c.Detect(ctx, []string{"Pay Zoë Lind"}); !errors.Is(err, ErrPolicyMismatch) || f.sawText {
			t.Errorf("%s: err %v, helper saw text %v", name, err, f.sawText)
		}
	}
	f, c := newFake(t)
	f.ready = false
	if _, err := c.Detect(ctx, []string{"x"}); !errors.Is(err, ErrNotReady) || f.sawText {
		t.Fatalf("not ready: %v", err)
	}
	f, c = newFake(t)
	f.tamper = true
	if _, err := c.Detect(ctx, []string{"Pay Zoë Lind"}); !errors.Is(err, ErrAuth) {
		t.Fatalf("tampered result: %v", err)
	}
	for _, bad := range []fakeSpan{{0, 99, "person", 0.9}, {2, 1, "person", 0.9}, {0, 3, "wallet", 0.9}, {0, 3, "person", 2}} {
		f, c = newFake(t)
		f.spans = func(string) []fakeSpan { return []fakeSpan{bad} }
		if _, err := c.Detect(ctx, []string{"Pay Zoë Lind"}); !errors.Is(err, ErrResponse) {
			t.Errorf("span %+v: %v", bad, err)
		}
	}
}
