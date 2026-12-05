package egress

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"sync/atomic"
	"testing"

	"accesslayer/internal/store"
)

func TestLighterPathAllowed(t *testing.T) {
	owner := "0x52908400098527886E0F7030069857D2E4169EE7"
	for path, want := range map[string]bool{
		"/api/v1/layer1BasicInfo":                               true,
		"/api/v1/orderBookDetails":                              true,
		"/api/v1/account?by=l1_address&value=" + owner:          true,
		"/api/v1/account?by=l1_address&value=" + owner[2:]:      false,
		"/api/v1/account?by=index&value=1":                      false,
		"/api/v1/account?by=l1_address&value=" + owner + "&x=1": false,
		"/api/v1/account":                                       false,
		"/api/v1/orderBookDetails?market_id=1":                  false,
		"/api/v1/layer1BasicInfo/":                              false,
		"/api/v1/sendTx":                                        false,
		"/api/v1/apikeys":                                       false,
		"/api/v1/../v1/orderBookDetails":                        false,
		"":                                                      false,
	} {
		if got := LighterPathAllowed(path); got != want {
			t.Errorf("LighterPathAllowed(%q) = %v, want %v", path, got, want)
		}
	}
}

func TestLighterEndpointIsGetOnlyAndFixedToTestnet(t *testing.T) {
	typ := reflect.TypeOf(&LighterEndpoint{})
	var methods []string
	for i := range typ.NumMethod() {
		methods = append(methods, typ.Method(i).Name)
	}
	sort.Strings(methods)
	if strings.Join(methods, ",") != "Close,Get" {
		t.Fatalf("LighterEndpoint methods = %v, want only Close and Get", methods)
	}
	if LighterTestnetOrigin != "https://api.testnet.lighter.xyz" {
		t.Fatalf("origin = %q", LighterTestnetOrigin)
	}
}

func TestLighterEndpointJournalsAndRefusesUndeclared(t *testing.T) {
	var hits atomic.Int32
	var got string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		body, _ := io.ReadAll(r.Body)
		got = r.Method + " " + r.URL.RequestURI() + " body=" + string(body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":200}`)
	}))
	defer srv.Close()
	st, journal := openTestStore(t)
	opts := defaultTransportOptions()
	opts.allowLoopbackForTLSTests = true
	opts.tlsConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	ep, err := newLighterEndpointWithOpts(srv.URL, LighterEndpointConfig{Journal: journal}, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer ep.Close()

	if _, err := ep.Get(context.Background(), "/api/v1/sendTx"); !errors.Is(err, ErrUndeclaredRoute) {
		t.Fatalf("sendTx err = %v, want ErrUndeclaredRoute", err)
	}
	if hits.Load() != 0 {
		t.Fatal("a refused path reached the server")
	}
	resp, err := ep.Get(context.Background(), "/api/v1/orderBookDetails")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("Get: %v %+v", err, resp)
	}
	if got != "GET /api/v1/orderBookDetails body=" {
		t.Fatalf("server saw %q", got)
	}
	rows, err := st.ListEgressAttempts(context.Background(), 10)
	if err != nil || len(rows) != 1 || rows[0].Purpose != store.EgressPurposeLighter || rows[0].Outcome != store.EgressOutcomeOK {
		t.Fatalf("journal rows = %+v err=%v, want one ok lighter row", rows, err)
	}
}
