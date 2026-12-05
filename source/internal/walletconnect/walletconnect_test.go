package walletconnect

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"accesslayer/internal/core"
)

// fakeRelay routes irn_publish messages to the sockets subscribed to their topic, as the
// WalletConnect relay does, and keeps undelivered messages for later subscribers.
type fakeRelay struct {
	mu     sync.Mutex
	subs   map[string][]*fakeConn
	stored map[string][]string
	dials  int
}

func newFakeRelay() *fakeRelay {
	return &fakeRelay{subs: map[string][]*fakeConn{}, stored: map[string][]string{}}
}

type fakeConn struct {
	relay  *fakeRelay
	in     chan []byte
	closed chan struct{}
	once   sync.Once
}

func (r *fakeRelay) dial(context.Context, string) (Conn, error) {
	r.mu.Lock()
	r.dials++
	r.mu.Unlock()
	return &fakeConn{relay: r, in: make(chan []byte, 64), closed: make(chan struct{})}, nil
}

func (c *fakeConn) ReadMessage() ([]byte, error) {
	select {
	case m := <-c.in:
		return m, nil
	case <-c.closed:
		return nil, errors.New("closed")
	}
}

// Close drops the socket's subscriptions, so the relay keeps later messages for the next
// socket that subscribes.
func (c *fakeConn) Close() error {
	c.once.Do(func() {
		close(c.closed)
		r := c.relay
		r.mu.Lock()
		for t, list := range r.subs {
			var keep []*fakeConn
			for _, s := range list {
				if s != c {
					keep = append(keep, s)
				}
			}
			r.subs[t] = keep
		}
		r.mu.Unlock()
	})
	return nil
}

func (c *fakeConn) WriteText(b []byte) error {
	var f struct {
		ID     uint64          `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return err
	}
	r := c.relay
	switch f.Method {
	case "irn_subscribe":
		var p struct{ Topic string }
		_ = json.Unmarshal(f.Params, &p)
		r.mu.Lock()
		r.subs[p.Topic] = append(r.subs[p.Topic], c)
		stored := r.stored[p.Topic]
		delete(r.stored, p.Topic)
		r.mu.Unlock()
		c.reply(f.ID, "sub-"+p.Topic[:8])
		for _, m := range stored {
			c.deliver(p.Topic, m)
		}
	case "irn_publish":
		var p struct {
			Topic, Message string
			Tag            int
		}
		_ = json.Unmarshal(f.Params, &p)
		r.mu.Lock()
		var to []*fakeConn
		for _, s := range r.subs[p.Topic] {
			if s != c {
				to = append(to, s)
			}
		}
		if len(to) == 0 {
			r.stored[p.Topic] = append(r.stored[p.Topic], p.Message)
		}
		r.mu.Unlock()
		c.reply(f.ID, true)
		for _, s := range to {
			s.deliver(p.Topic, p.Message)
		}
	}
	return nil
}

func (c *fakeConn) reply(id uint64, result any) {
	b, _ := json.Marshal(map[string]any{"id": id, "jsonrpc": "2.0", "result": result})
	c.in <- b
}

func (c *fakeConn) deliver(topic, message string) {
	b, _ := json.Marshal(map[string]any{"id": 1, "jsonrpc": "2.0", "method": "irn_subscription",
		"params": map[string]any{"id": "s", "data": map[string]any{"topic": topic, "message": message}}})
	c.in <- b
}

// fakeWallet is a wallet app on the same relay. It approves the pairing with account and
// answers eth_sendTransaction with txHash, or with reject.
type fakeWallet struct {
	t          *testing.T
	relay      *fakeRelay
	conn       *fakeConn
	account    core.Address
	methods    []string
	reject     bool
	txHash     string
	grantReply json.RawMessage
	// hold, when set, delays each answer until it is closed.
	hold chan struct{}

	mu       sync.Mutex
	key      []byte
	requests []map[string]any
}

func (w *fakeWallet) send(topic string, key []byte, v any) {
	b, _ := json.Marshal(v)
	msg, err := seal(key, b)
	if err != nil {
		w.t.Error(err)
		return
	}
	pub, _ := json.Marshal(map[string]any{"id": 9, "method": "irn_publish", "params": map[string]any{"topic": topic, "message": msg}})
	_ = w.conn.WriteText(pub)
}

func (w *fakeWallet) subscribe(topic string) {
	b, _ := json.Marshal(map[string]any{"id": 8, "method": "irn_subscribe", "params": map[string]any{"topic": topic}})
	_ = w.conn.WriteText(b)
}

// pair takes a wc: link, as the wallet app does when the link opens it.
func (w *fakeWallet) pair(link string) bool {
	u, err := url.Parse(link)
	if err != nil {
		return false
	}
	if u.Scheme != "wc" {
		inner := u.Query().Get("uri")
		if u, err = url.Parse(inner); err != nil {
			return false
		}
	}
	pairTopic, _, _ := strings.Cut(u.Opaque, "@")
	pairKey, _ := hex.DecodeString(u.Query().Get("symKey"))
	conn, _ := w.relay.dial(context.Background(), "")
	w.conn = conn.(*fakeConn)
	go w.loop(pairTopic, pairKey)
	w.subscribe(pairTopic)
	return true
}

func (w *fakeWallet) loop(pairTopic string, pairKey []byte) {
	self, _ := ecdh.X25519().GenerateKey(rand.Reader)
	for {
		raw, err := w.conn.ReadMessage()
		if err != nil {
			return
		}
		var f struct {
			Method string
			Params struct {
				Data struct{ Topic, Message string }
			}
		}
		if json.Unmarshal(raw, &f) != nil || f.Method != "irn_subscription" {
			continue
		}
		topic := f.Params.Data.Topic
		key := pairKey
		w.mu.Lock()
		if topic != pairTopic {
			key = w.key
		}
		w.mu.Unlock()
		pt, err := open(key, f.Params.Data.Message)
		if err != nil {
			w.t.Errorf("wallet could not open a message: %v", err)
			continue
		}
		var m struct {
			ID     uint64
			Method string
			Params json.RawMessage
			Result json.RawMessage
		}
		_ = json.Unmarshal(pt, &m)
		switch m.Method {
		case "wc_sessionPropose":
			var p struct {
				Proposer struct{ PublicKey string }
			}
			_ = json.Unmarshal(m.Params, &p)
			sk, err := sessionKey(self, p.Proposer.PublicKey)
			if err != nil {
				w.t.Error(err)
				return
			}
			w.mu.Lock()
			w.key = sk
			w.mu.Unlock()
			pubHex := hex.EncodeToString(self.PublicKey().Bytes())
			if w.reject {
				w.send(pairTopic, pairKey, map[string]any{"id": m.ID, "jsonrpc": "2.0", "error": map[string]any{"code": 5100, "message": "rejected"}})
				continue
			}
			w.send(pairTopic, pairKey, map[string]any{"id": m.ID, "jsonrpc": "2.0", "result": map[string]any{"relay": map[string]string{"protocol": "irn"}, "responderPublicKey": pubHex}})
			sessionTopic := topicOf(sk)
			w.subscribe(sessionTopic)
			w.send(sessionTopic, sk, map[string]any{"id": m.ID + 1, "jsonrpc": "2.0", "method": "wc_sessionSettle", "params": map[string]any{
				"relay":      map[string]string{"protocol": "irn"},
				"namespaces": map[string]any{"eip155": map[string]any{"accounts": []string{"eip155:11155111:" + w.account.Hex()}, "methods": w.methods, "events": []string{}}},
				"controller": map[string]any{"publicKey": pubHex, "metadata": map[string]any{"name": "Fake Wallet"}},
				"expiry":     time.Now().Add(7 * 24 * time.Hour).Unix(),
			}})
		case "wc_sessionRequest":
			var p struct {
				Request struct {
					Method string
					Params []map[string]any
				}
				ChainID string
			}
			_ = json.Unmarshal(m.Params, &p)
			w.mu.Lock()
			if len(p.Request.Params) > 0 {
				p.Request.Params[0]["_chain"] = p.ChainID
				w.requests = append(w.requests, p.Request.Params[0])
			}
			sk := w.key
			w.mu.Unlock()
			if w.reject {
				w.send(topic, sk, map[string]any{"id": m.ID, "jsonrpc": "2.0", "error": map[string]any{"code": 4001, "message": "User rejected"}})
				continue
			}
			if w.hold != nil {
				go func(id uint64) {
					<-w.hold
					w.send(topic, sk, map[string]any{"id": id, "jsonrpc": "2.0", "result": w.txHash})
				}(m.ID)
				continue
			}
			if p.Request.Method == "wallet_requestExecutionPermissions" && w.grantReply != nil {
				w.send(topic, sk, map[string]any{"id": m.ID, "jsonrpc": "2.0", "result": w.grantReply})
				continue
			}
			w.send(topic, sk, map[string]any{"id": m.ID, "jsonrpc": "2.0", "result": w.txHash})
		}
	}
}

type memStore struct {
	mu   sync.Mutex
	data []byte
}

func (s *memStore) Load(context.Context) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data, nil
}

func (s *memStore) Save(_ context.Context, d []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data = append([]byte(nil), d...)
	return nil
}

func (s *memStore) Delete(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data = nil
	return nil
}

func TestEnvelopeRoundTripAndTopic(t *testing.T) {
	key, _ := newSymKey()
	msg, err := seal(key, []byte(`{"a":1}`))
	if err != nil {
		t.Fatal(err)
	}
	if pt, err := open(key, msg); err != nil || string(pt) != `{"a":1}` {
		t.Fatalf("open: %q %v", pt, err)
	}
	other, _ := newSymKey()
	if _, err := open(other, msg); err == nil {
		t.Fatal("a wrong key opened the message")
	}
	if len(topicOf(key)) != 64 {
		t.Fatal("topic is not 32 bytes of hex")
	}
}

// base58 matches the Bitcoin alphabet's known value, and every Ed25519 did:key starts
// with z6Mk, from its 0xed 0x01 multicodec prefix.
func TestDidKey(t *testing.T) {
	if got := base58([]byte("Hello World!")); got != "2NEpo7TZRRrLZSi2U" {
		t.Fatalf("base58 %s", got)
	}
	if got := base58([]byte{0, 0, 1}); got != "112" {
		t.Fatalf("base58 with leading zeros %s", got)
	}
	pub, _ := hex.DecodeString("d75a980182b10ab7d54bfed3c964073a0ee172f3daa62325af021a68f707511a")
	// The RFC 8032 test 1 public key, whose did:key the did:key test vectors list.
	if got := didKey(pub); got != "did:key:z6MktwupdmLXVVqTzCw4i46r4uGyosGXRnR3XjN4Zq7oMMsw" {
		t.Fatalf("did:key %s", got)
	}
}

func TestPairAndRequest(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	relay := newFakeRelay()
	store := &memStore{}
	c, err := New(ctx, Config{Dial: relay.dial, Store: store, Metadata: Metadata{Name: "Access Layer"}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	account := core.Address{0x11, 0x22}
	w := &fakeWallet{t: t, relay: relay, account: account, methods: []string{"eth_sendTransaction", "eth_sign"}, txHash: "0x" + strings.Repeat("ab", 32)}
	uri, wait, err := c.Pair(ctx, []core.ChainID{core.Sepolia})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(uri, "wc:") || !strings.Contains(uri, "@2?") {
		t.Fatalf("uri %s", uri)
	}
	w.pair(uri)
	s, err := wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !s.HasAccount(core.Sepolia, account) || s.PeerName != "Fake Wallet" || !s.Supports("eth_sendTransaction") || s.Supports("eth_sign") {
		t.Fatalf("session %+v", s)
	}
	if len(store.data) == 0 {
		t.Fatal("the session was not saved")
	}
	raw, err := c.Request(ctx, core.Sepolia, "eth_sendTransaction", []any{map[string]string{"to": "0x01"}})
	if err != nil || string(raw) != `"`+w.txHash+`"` {
		t.Fatalf("request: %s %v", raw, err)
	}
	if _, err := c.Request(ctx, core.Sepolia, "wallet_sendCalls", []any{}); !errors.Is(err, ErrMethodUnsupported) {
		t.Fatalf("unsupported method: %v", err)
	}

	// A new client loads the saved session from the store and uses it.
	c2, err := New(ctx, Config{Dial: relay.dial, Store: store})
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	if got, ok := c2.Session(); !ok || got.Topic != s.Topic {
		t.Fatal("the saved session did not load")
	}
	if raw, err := c2.Request(ctx, core.Sepolia, "eth_sendTransaction", []any{map[string]string{"to": "0x01"}}); err != nil || len(raw) == 0 {
		t.Fatalf("request after reload: %v", err)
	}
}

func TestRejectedPairingAndRequest(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	relay := newFakeRelay()
	c, _ := New(ctx, Config{Dial: relay.dial, Store: &memStore{}})
	defer c.Close()
	w := &fakeWallet{t: t, relay: relay, account: core.Address{1}, reject: true}
	uri, wait, err := c.Pair(ctx, []core.ChainID{core.Sepolia})
	if err != nil {
		t.Fatal(err)
	}
	w.pair(uri)
	if _, err := wait(ctx); !errors.Is(err, ErrRejected) {
		t.Fatalf("rejected pairing: %v", err)
	}
	if _, err := c.Request(ctx, core.Sepolia, "eth_sendTransaction", nil); !errors.Is(err, ErrNoSession) {
		t.Fatalf("request with no session: %v", err)
	}
}

// A settle from a key other than the one that answered the proposal is ignored.
func TestSettleNeedsTheProposalKey(t *testing.T) {
	c, _ := New(context.Background(), Config{Dial: newFakeRelay().dial, Store: &memStore{}})
	defer c.Close()
	key, _ := newSymKey()
	topic := topicOf(key)
	c.settling, c.settled, c.settlePeerPK = topic, make(chan Session, 1), strings.Repeat("aa", 32)
	params, _ := json.Marshal(map[string]any{
		"namespaces": map[string]any{"eip155": map[string]any{"accounts": []string{"eip155:11155111:0x0000000000000000000000000000000000000001"}}},
		"controller": map[string]any{"publicKey": strings.Repeat("bb", 32)},
		"expiry":     time.Now().Add(time.Hour).Unix(),
	})
	if c.settle(context.Background(), topic, key, params) {
		t.Fatal("a settle from another key was taken")
	}
}

// iOS suspends the app while the user approves in the wallet, and the socket dies. The
// wallet's answer waits at the relay, and Wake opens a new socket that collects it.
func TestAnswerArrivesAfterTheAppWakes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	relay := newFakeRelay()
	c, _ := New(ctx, Config{Dial: relay.dial, Store: &memStore{}})
	defer c.Close()
	w := &fakeWallet{t: t, relay: relay, account: core.Address{1}, methods: []string{"eth_sendTransaction"}, txHash: "0x" + strings.Repeat("ef", 32)}
	uri, wait, _ := c.Pair(ctx, []core.ChainID{core.Sepolia})
	w.pair(uri)
	if _, err := wait(ctx); err != nil {
		t.Fatal(err)
	}
	w.hold = make(chan struct{})
	type answer struct {
		raw json.RawMessage
		err error
	}
	got := make(chan answer, 1)
	sent := make(chan struct{})
	go func() {
		raw, err := c.RequestThen(ctx, core.Sepolia, "eth_sendTransaction", []any{map[string]string{"to": "0x01"}}, func() { close(sent) })
		got <- answer{raw, err}
	}()
	<-sent
	// The app is suspended: its socket is gone while the wallet answers.
	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	_ = conn.Close()
	time.Sleep(50 * time.Millisecond)
	close(w.hold)
	time.Sleep(50 * time.Millisecond)
	c.Wake()
	select {
	case a := <-got:
		if a.err != nil || string(a.raw) != `"`+w.txHash+`"` {
			t.Fatalf("answer %s %v", a.raw, a.err)
		}
	case <-ctx.Done():
		t.Fatal("the answer never arrived after waking")
	}
	relay.mu.Lock()
	dials := relay.dials
	relay.mu.Unlock()
	if dials < 3 {
		t.Fatalf("%d sockets, want a new one after waking", dials)
	}
}
