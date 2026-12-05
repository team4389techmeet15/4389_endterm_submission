package egress

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"accesslayer/internal/store"
)

// The handle reaches only its two routes on loopback, journals each request as docread with
// no content in the summary, and takes a body larger than the default request limit.
func TestDocreaderEndpoint(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		seen = append(seen, r.URL.Path+" "+r.Host)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"len":`+strconv.Itoa(len(body))+`}`)
	}))
	defer srv.Close()
	_, portStr, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	p, _ := strconv.Atoi(portStr)
	port := uint16(p)
	st, journal := openTestStore(t)
	ep, err := NewDocreaderEndpoint(port, journal)
	if err != nil {
		t.Fatal(err)
	}
	defer ep.Close()
	ctx := context.Background()
	if _, _, err := ep.Post(ctx, "/v1/other", []byte(`{}`)); !errors.Is(err, ErrUndeclaredRoute) {
		t.Fatalf("other route: %v", err)
	}
	big := []byte(`{"data":"` + strings.Repeat("A", 10<<20) + `"}`)
	status, body, err := ep.Post(ctx, DocreaderReadPath, big)
	if err != nil || status != 200 || string(body) != `{"len":`+strconv.Itoa(len(big))+`}` {
		t.Fatalf("read: %d %s %v", status, body, err)
	}
	if len(seen) != 1 || !strings.HasPrefix(seen[0], "/v1/read 127.0.0.1:") {
		t.Fatalf("server saw %v", seen)
	}
	rows, err := st.ListEgressAttempts(ctx, 10)
	if err != nil || len(rows) != 1 || rows[0].Purpose != store.EgressPurposeDocread || strings.Contains(rows[0].Summary, "AAAA") {
		t.Fatalf("journal %+v %v", rows, err)
	}
	if _, err := NewDocreaderEndpoint(80, journal); !errors.Is(err, ErrInvalidURL) {
		t.Fatalf("low port: %v", err)
	}
}
