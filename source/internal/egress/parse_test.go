package egress

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"accesslayer/internal/store"
)

// The upload carries the neutral name, the configuration and the key, and is journaled as
// parse; a wrong name, job ID or expand never reaches the server.
func TestParseEndpointUploadsAndReadsJobs(t *testing.T) {
	var hits atomic.Int32
	var seen []string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		line := r.Method + " " + r.URL.RequestURI() + " auth=" + r.Header.Get("Authorization")
		if r.Method == http.MethodPost {
			f, fh, err := r.FormFile("file")
			if err != nil {
				t.Error(err)
				return
			}
			data, _ := io.ReadAll(f)
			line += " file=" + fh.Filename + ":" + string(data) + " config=" + r.FormValue("configuration")
		}
		seen = append(seen, line)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"pjb-1","status":"PENDING"}`)
	}))
	defer srv.Close()
	st, journal := openTestStore(t)
	opts := defaultTransportOptions()
	opts.allowLoopbackForTLSTests = true
	opts.tlsConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	ep, err := newParseEndpointWithOpts(srv.URL, ParseEndpointConfig{Journal: journal}, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer ep.Close()
	ctx := context.Background()
	key := []byte("llx-testkey123")

	if _, err := ep.Upload(ctx, key, "my-bank-statement.pdf", "application/pdf", []byte("%PDF-1"), []byte(`{}`)); !errors.Is(err, ErrInvalidURL) {
		t.Fatalf("own file name: %v", err)
	}
	if _, err := ep.Job(ctx, key, "../files", ""); !errors.Is(err, ErrUndeclaredRoute) {
		t.Fatalf("bad job id: %v", err)
	}
	if _, err := ep.Job(ctx, key, "pjb-1", "markdown_full"); !errors.Is(err, ErrUndeclaredRoute) {
		t.Fatalf("other expand: %v", err)
	}
	if _, err := ep.Job(ctx, []byte("bad key with spaces"), "pjb-1", ""); !errors.Is(err, ErrUndeclaredRoute) {
		t.Fatalf("bad key: %v", err)
	}
	if hits.Load() != 0 {
		t.Fatal("a refused request reached the server")
	}

	if _, err := ep.Upload(ctx, key, "document_1.pdf", "application/pdf", []byte("%PDF-1"), []byte(`{"tier":"cost_effective"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := ep.Job(ctx, key, "pjb-1", ParseExpand); err != nil {
		t.Fatal(err)
	}
	want := []string{
		`POST /api/v2/parse/upload auth=Bearer llx-testkey123 file=document_1.pdf:%PDF-1 config={"tier":"cost_effective"}`,
		`GET /api/v2/parse/pjb-1?expand=text%2Citems auth=Bearer llx-testkey123`,
	}
	if strings.Join(seen, "\n") != strings.Join(want, "\n") {
		t.Fatalf("server saw\n%s", strings.Join(seen, "\n"))
	}
	rows, err := st.ListEgressAttempts(ctx, 10)
	if err != nil || len(rows) != 2 || rows[0].Purpose != store.EgressPurposeParse || rows[0].DestinationLabel != "LlamaParse" {
		t.Fatalf("journal rows = %+v err=%v", rows, err)
	}
	for _, r := range rows {
		if strings.Contains(r.Summary, "llx-") || strings.Contains(r.Summary, "PDF") {
			t.Fatalf("the journal holds request content: %s", r.Summary)
		}
	}
}
