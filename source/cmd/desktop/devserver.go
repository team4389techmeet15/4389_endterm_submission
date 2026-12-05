//go:build devserver

// The devserver build runs the real app core behind a loopback HTTP bridge, so the Vite dev
// UI in an ordinary browser talks to Go instead of the mock backend. It is a development
// tool only: it has no native shell, no Keychain prompt and no OS sandbox.
//
//	go run -tags devserver ./cmd/desktop -data /tmp/al-dev
//	cd frontend && npm run dev   # then open http://127.0.0.1:5173/?backend=http
//
// The browser cannot open a native file panel here. POST a file to /__dev/upload?name=...
// and the next AttachDocument call takes it.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"accesslayer/internal/app"
	"accesslayer/internal/docread"
)

const devServerAddr = "127.0.0.1:42880"

type devShell struct {
	dataDir string
	confirm bool

	mu      sync.Mutex
	clients map[chan []byte]struct{}
	uploads chan app.PickedDocument
}

func (d *devShell) DataDir() (string, error) { return d.dataDir, os.MkdirAll(d.dataDir, 0o700) }
func (d *devShell) Platform() string         { return "devserver" }
func (d *devShell) AppVersion() string       { return "dev" }

// Confirm answers every native confirmation with -confirm, and logs it.
func (d *devShell) Confirm(_ context.Context, req app.ConfirmRequest) (bool, error) {
	log.Printf("confirm %q: %s (answered %v)", req.Title, req.Message, d.confirm)
	return d.confirm, nil
}

func (d *devShell) ReadSecret(context.Context, app.SecretPromptRequest) ([]byte, bool, error) {
	return nil, false, nil
}

func (d *devShell) ListBrowsers(context.Context) ([]app.BrowserInfo, error) { return nil, nil }
func (d *devShell) OpenExternalURL(_ context.Context, raw string) error {
	log.Printf("open external %s", raw)
	return nil
}
func (d *devShell) OpenBridgeURL(_ context.Context, _ string, raw string) error {
	log.Printf("open wallet bridge %s", raw)
	return nil
}

func (d *devShell) Notify(n app.Notice) {
	raw, err := json.Marshal(n)
	if err != nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for c := range d.clients {
		select {
		case c <- raw:
		default:
		}
	}
}

// PickDocument waits for the next upload, as a file panel would wait for the user.
func (d *devShell) PickDocument(ctx context.Context) (app.PickedDocument, bool, error) {
	select {
	case doc := <-d.uploads:
		return doc, true, nil
	case <-time.After(2 * time.Minute):
		return app.PickedDocument{}, false, nil
	case <-ctx.Done():
		return app.PickedDocument{}, false, ctx.Err()
	}
}

func main() {
	dataDir := flag.String("data", "", "data directory (required)")
	confirm := flag.Bool("confirm", false, "answer native confirmations with yes")
	flag.Parse()
	if *dataDir == "" {
		log.Fatal("-data is required")
	}
	shell := &devShell{dataDir: *dataDir, confirm: *confirm, clients: map[chan []byte]struct{}{}, uploads: make(chan app.PickedDocument, 4)}
	lifetime, end := context.WithCancel(context.Background())
	defer end()
	svc := openServices(lifetime, shell)
	defer svc.close()
	router := app.NewRouter(svc.api)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /__dev/api", func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(io.LimitReader(r.Body, app.MaxIPCRequestBytes+1))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(router.Dispatch(r.Context(), raw))
	})
	mux.HandleFunc("GET /__dev/notices", func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "no streaming", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-store")
		ch := make(chan []byte, 64)
		shell.mu.Lock()
		shell.clients[ch] = struct{}{}
		shell.mu.Unlock()
		defer func() {
			shell.mu.Lock()
			delete(shell.clients, ch)
			shell.mu.Unlock()
		}()
		flusher.Flush()
		for {
			select {
			case raw := <-ch:
				fmt.Fprintf(w, "data: %s\n\n", raw)
				flusher.Flush()
			case <-r.Context().Done():
				return
			}
		}
	})
	mux.HandleFunc("POST /__dev/upload", func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(io.LimitReader(r.Body, docread.MaxBytes+1))
		if err != nil || len(data) > docread.MaxBytes {
			http.Error(w, "too large", http.StatusRequestEntityTooLarge)
			return
		}
		name := strings.TrimSpace(r.URL.Query().Get("name"))
		select {
		case shell.uploads <- app.PickedDocument{Name: name, Data: data}:
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, "upload queue full", http.StatusTooManyRequests)
		}
	})
	srv := &http.Server{Addr: devServerAddr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	log.Printf("devserver on http://%s (data %s)", devServerAddr, *dataDir)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}
