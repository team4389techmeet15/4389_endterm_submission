package egress

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// A User-Agent that names the app marks its users to every destination and Tor exit (DA-30),
// so both request paths must leave Go's default in place.
func TestRequestsCarryGoDefaultUserAgent(t *testing.T) {
	var mu sync.Mutex
	var agents []string
	record := func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		agents = append(agents, r.Header.Get("User-Agent"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}
	_, journal := openTestStore(t)

	modelSrv := httptest.NewServer(http.HandlerFunc(record))
	defer modelSrv.Close()
	modelEP, err := NewModelEndpoint(ModelEndpointConfig{
		BaseURL:       modelSrv.URL,
		AllowedRoutes: []Route{{Method: http.MethodPost, Path: "/chat/completions"}},
		Journal:       journal,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer modelEP.Close()
	if _, err := modelEP.Do(context.Background(), http.MethodPost, "/chat/completions", []byte(`{}`), "application/json"); err != nil {
		t.Fatalf("model request: %v", err)
	}

	fetchSrv := httptest.NewTLSServer(http.HandlerFunc(record))
	defer fetchSrv.Close()
	opts := defaultTransportOptions()
	opts.allowLoopbackForTLSTests = true
	opts.tlsConfig = fetchSrv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	fetchEP, err := newFetchEndpointWithOpts(FetchEndpointConfig{Journal: journal}, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer fetchEP.Close()
	if _, err := fetchEP.Get(context.Background(), fetchSrv.URL+"/"); err != nil {
		t.Fatalf("fetch request: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(agents) != 2 {
		t.Fatalf("server saw %d requests, want 2", len(agents))
	}
	for i, path := range []string{"egress", "fetch"} {
		if !strings.HasPrefix(agents[i], "Go-http-client/") {
			t.Errorf("%s request User-Agent = %q, want Go's default Go-http-client/...", path, agents[i])
		}
	}
}
