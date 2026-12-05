package remote

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"accesslayer/internal/docread"
)

// Reader is what the helper reads with: *docread.Reader.
type Reader interface {
	ReadTextLayer(ctx context.Context, data []byte) (*docread.Document, error)
	ReadOCR(ctx context.Context, data []byte, pages []int, total int) (*docread.Document, error)
	ReadPage(ctx context.Context, data []byte, page, dpi int) (*docread.Page, error)
	ReadEnhancedImage(ctx context.Context, data []byte, scale int) (*docread.Page, error)
}

// nonceTTL is how long a server nonce stays valid, as in the detector.
const nonceTTL = 30 * time.Second

// Server answers the protocol for one session key. It reads one document at a time.
type Server struct {
	key    []byte
	reader Reader
	port   int
	clock  func() time.Time

	mu     sync.Mutex
	nonces map[string]time.Time
	read   sync.Mutex
}

// NewServer returns the handler of the helper listening on 127.0.0.1:port.
func NewServer(key []byte, reader Reader, port int) *Server {
	return &Server{key: append([]byte(nil), key...), reader: reader, port: port, clock: time.Now, nonces: map[string]time.Time{}}
}

// ServeHTTP takes POST JSON requests to the two routes from Host 127.0.0.1:port only. Its
// error replies carry fixed text: nothing a document holds reaches a reply or a log.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.Host != "127.0.0.1:"+strconv.Itoa(s.port) ||
		!strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		reply(w, http.StatusBadRequest, map[string]string{"error": "bad request"})
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxRequestBytes))
	if err != nil {
		reply(w, http.StatusBadRequest, map[string]string{"error": "bad request"})
		return
	}
	switch r.URL.Path {
	case ChallengePath:
		s.challenge(w, body)
	case ReadPath:
		s.serveRead(r.Context(), w, body)
	default:
		reply(w, http.StatusNotFound, map[string]string{"error": "not found"})
	}
}

func (s *Server) challenge(w http.ResponseWriter, body []byte) {
	var req challengeRequest
	if strict(body, &req) != nil || len(req.ClientNonce) != 32 {
		reply(w, http.StatusBadRequest, map[string]string{"error": "bad request"})
		return
	}
	nonce := s.newNonce()
	reply(w, http.StatusOK, challengeResponse{ServerNonce: nonce, Proof: mac(s.key, labelHelper, req.ClientNonce, nonce)})
}

func (s *Server) serveRead(ctx context.Context, w http.ResponseWriter, body []byte) {
	var env signed
	if strict(body, &env) != nil {
		reply(w, http.StatusBadRequest, map[string]string{"error": "bad request"})
		return
	}
	want := mac(s.key, labelRequest, env.ServerNonce, digest(env.Payload))
	if !s.takeNonce(env.ServerNonce) || !hmac.Equal([]byte(want), []byte(env.MAC)) {
		reply(w, http.StatusForbidden, map[string]string{"error": "unauthenticated"})
		return
	}
	var req readRequest
	if strict([]byte(env.Payload), &req) != nil {
		reply(w, http.StatusBadRequest, map[string]string{"error": "bad request"})
		return
	}
	res := s.run(ctx, req)
	payload, err := json.Marshal(res)
	if err != nil {
		reply(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	reply(w, http.StatusOK, signed{Payload: string(payload), MAC: mac(s.key, labelResult, env.ServerNonce, digest(string(payload)))})
}

func (s *Server) run(ctx context.Context, req readRequest) readResult {
	s.read.Lock()
	defer s.read.Unlock()
	var (
		doc  *docread.Document
		page *docread.Page
		err  error
	)
	switch req.Op {
	case OpTextLayer:
		doc, err = s.reader.ReadTextLayer(ctx, req.Data)
	case OpOCR:
		doc, err = s.reader.ReadOCR(ctx, req.Data, req.Pages, req.Total)
	case OpPage:
		page, err = s.reader.ReadPage(ctx, req.Data, req.Page, req.DPI)
	case OpEnhanced:
		page, err = s.reader.ReadEnhancedImage(ctx, req.Data, req.Scale)
	default:
		return readResult{Error: codeFailed}
	}
	switch {
	case err != nil:
		return readResult{Error: errorCode(err)}
	case doc != nil:
		// The app drops page renders, so they never cross the socket.
		for i := range doc.Pages {
			doc.Pages[i].Render = nil
		}
		return readResult{Document: doc}
	case page != nil:
		page.Render = nil
		return readResult{Page: page}
	}
	return readResult{Error: codeFailed}
}

func (s *Server) newNonce() string {
	raw := make([]byte, 16)
	_, _ = rand.Read(raw)
	nonce := hex.EncodeToString(raw)
	now := s.clock()
	s.mu.Lock()
	defer s.mu.Unlock()
	for n, t := range s.nonces {
		if !t.After(now) {
			delete(s.nonces, n)
		}
	}
	s.nonces[nonce] = now.Add(nonceTTL)
	return nonce
}

func (s *Server) takeNonce(n string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.nonces[n]
	delete(s.nonces, n)
	return ok && t.After(s.clock())
}

func reply(w http.ResponseWriter, status int, v any) {
	body, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	_, _ = w.Write(body)
}
