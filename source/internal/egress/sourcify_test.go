package egress

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"accesslayer/internal/store"
)

func newLoopbackSourcify(t *testing.T, srv *httptest.Server, journal Journal) *SourcifyEndpoint {
	t.Helper()
	opts := defaultTransportOptions()
	opts.allowLoopbackForTLSTests = true
	opts.tlsConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	ep, err := newSourcifyEndpointWithOpts(SourcifyEndpointConfig{Journal: journal}, srv.URL+"/server", opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ep.Close)
	return ep
}

func TestSourcifyEndpointSendsOnlyContractReads(t *testing.T) {
	var hits atomic.Int32
	var gotURI string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		gotURI = r.URL.RequestURI()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"match":"exact_match"}`)
	}))
	defer srv.Close()
	st, journal := openTestStore(t)
	ep := newLoopbackSourcify(t, srv, journal)
	ctx := context.Background()

	for _, bad := range []string{
		"/v2/contract/31337/0xae7ab96520DE3A18E5e111B5EaAb095312D7fE84",
		"/v2/contract/1/0xae7ab96520DE3A18E5e111B5EaAb095312D7fE8",
		"/v2/contract/1/0xae7ab96520DE3A18E5e111B5EaAb095312D7fE84?fields=all",
		"/v2/contract/1/0xae7ab96520DE3A18E5e111B5EaAb095312D7fE84/../../x",
		"/v2/contracts/1",
	} {
		if _, err := ep.Get(ctx, bad); !errors.Is(err, ErrUndeclaredRoute) {
			t.Errorf("Get(%q) err = %v, want ErrUndeclaredRoute", bad, err)
		}
	}
	if rows, _ := st.ListEgressAttempts(ctx, 10); len(rows) != 0 || hits.Load() != 0 {
		t.Fatalf("refused paths wrote %d journal rows and made %d requests", len(rows), hits.Load())
	}

	resp, err := ep.Get(ctx, "/v2/contract/1/0xae7ab96520DE3A18E5e111B5EaAb095312D7fE84")
	if err != nil || resp.StatusCode != http.StatusOK || string(resp.Body) != `{"match":"exact_match"}` {
		t.Fatalf("Get = %+v, %v", resp, err)
	}
	if gotURI != "/server/v2/contract/1/0xae7ab96520DE3A18E5e111B5EaAb095312D7fE84?fields=abi,compilation.name,proxyResolution,runtimeBytecode.onchainBytecode" {
		t.Fatalf("upstream got %q", gotURI)
	}
	rows, err := st.ListEgressAttempts(ctx, 10)
	if err != nil || len(rows) != 1 || rows[0].Purpose != store.EgressPurpose(PurposeABI) || rows[0].Outcome != store.EgressOutcomeOK {
		t.Fatalf("journal rows = %+v, %v", rows, err)
	}
}

func TestSourcifyEndpointRefusesRedirect(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "https://elsewhere.example/")
		w.WriteHeader(http.StatusFound)
	}))
	defer srv.Close()
	_, journal := openTestStore(t)
	ep := newLoopbackSourcify(t, srv, journal)
	if _, err := ep.Get(context.Background(), "/v2/contract/11155111/0x0000000000000000000000000000000000000001"); !errors.Is(err, ErrRedirectRefused) {
		t.Fatalf("redirect err = %v", err)
	}
}
