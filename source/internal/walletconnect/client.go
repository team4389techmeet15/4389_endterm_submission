// Package walletconnect is the dapp side of WalletConnect v2 for the mobile app (Proposal
// DA-120, docs/design/mobile.md, section 6). The app pairs with the user's wallet app,
// sends it transactions to sign, and reads the answers. It is written here, not taken from
// Reown's SDK, so the relay socket goes through internal/egress: one fixed host, Tor when it
// is on, and the egress journal.
//
// Every message is end-to-end encrypted between the app and the wallet. The relay sees the
// topics, the sizes and the timing.
package walletconnect

import (
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"accesslayer/internal/core"
)

var (
	// ErrNoSession means no wallet is paired, or the pairing ended.
	ErrNoSession = errors.New("walletconnect: no wallet is connected")
	// ErrRejected means the wallet turned the pairing down.
	ErrRejected = errors.New("walletconnect: the wallet declined the connection")
	// ErrMethodUnsupported means the wallet did not approve the method for this session.
	ErrMethodUnsupported = errors.New("walletconnect: the wallet does not support this request")
	// ErrChainUnsupported means the session has no account on the chain.
	ErrChainUnsupported = errors.New("walletconnect: the wallet did not connect this network")

	errRelayClosed = errors.New("walletconnect: the relay connection closed")
	errRelay       = errors.New("walletconnect: the relay refused a request")
)

// WalletError is an error the wallet answered a request with.
type WalletError struct {
	Code    int
	Message string
}

func (e *WalletError) Error() string { return "walletconnect: wallet error " + strconv.Itoa(e.Code) }

// Rejected reports whether the user declined the request in the wallet: EIP-1193 4001, or
// WalletConnect's 5000.
func (e *WalletError) Rejected() bool { return e.Code == 4001 || e.Code == 5000 }

// Conn is the relay socket. *egress.WSConn implements it.
type Conn interface {
	WriteText([]byte) error
	ReadMessage() ([]byte, error)
	Close() error
}

// Store keeps the session, which holds its symmetric key, in the Keychain. Load returns
// nil and no error when there is none.
type Store interface {
	Load(ctx context.Context) ([]byte, error)
	Save(ctx context.Context, data []byte) error
	Delete(ctx context.Context) error
}

// Metadata is what the wallet shows about the app.
type Metadata struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	URL         string   `json:"url"`
	Icons       []string `json:"icons"`
}

// Config configures a Client.
type Config struct {
	// Dial opens the relay socket with a signed client token (egress.DialWalletConnectRelay).
	Dial     func(ctx context.Context, auth string) (Conn, error)
	Store    Store
	Metadata Metadata
	Clock    func() time.Time
}

// Methods are the requests the app asks the wallet to allow. The pairing asks for them as
// optional, so any wallet can connect, and Session.Supports says what the wallet allowed.
var Methods = []string{
	"wallet_requestExecutionPermissions", "eth_sendTransaction", "wallet_sendCalls", "wallet_getCallsStatus", "wallet_getCapabilities",
	"wallet_requestExecutionPermissions", "wallet_getSupportedExecutionPermissions",
}

var events = []string{"accountsChanged", "chainChanged"}

// Tags and TTLs of the WalletConnect Sign API.
const (
	tagProposeReq, tagProposeRes = 1100, 1101
	tagSettleRes                 = 1103
	tagUpdateRes                 = 1105
	tagExtendRes                 = 1107
	tagRequestReq                = 1108
	tagEventRes                  = 1111
	tagDeleteReq, tagDeleteRes   = 1112, 1113
	tagPingRes                   = 1115
	tagPairingDeleteRes          = 1001
	tagPairingPingRes            = 1003

	ttlShort = 300
	ttlLong  = 86400

	relayCallTimeout = 15 * time.Second
	maxSessionData   = 64 << 10
)

// Session is a paired wallet as it is kept in the Keychain.
type Session struct {
	Topic    string   `json:"topic"`
	Key      string   `json:"key"`
	Accounts []string `json:"accounts"`
	Methods  []string `json:"methods"`
	Expiry   int64    `json:"expiry"`
	PeerName string   `json:"peerName"`
}

// Address is the session's account on chain, if the wallet connected one.
func (s Session) Address(chain core.ChainID) (core.Address, bool) {
	prefix := "eip155:" + strconv.FormatUint(uint64(chain), 10) + ":"
	for _, a := range s.Accounts {
		if rest, ok := strings.CutPrefix(a, prefix); ok {
			if addr, err := core.ParseAddress(rest); err == nil {
				return addr, true
			}
		}
	}
	return core.Address{}, false
}

// HasAccount reports whether addr is connected on chain.
func (s Session) HasAccount(chain core.ChainID, addr core.Address) bool {
	prefix := "eip155:" + strconv.FormatUint(uint64(chain), 10) + ":"
	for _, a := range s.Accounts {
		if rest, ok := strings.CutPrefix(a, prefix); ok {
			if got, err := core.ParseAddress(rest); err == nil && got == addr {
				return true
			}
		}
	}
	return false
}

// Supports reports whether the wallet allowed method.
func (s Session) Supports(method string) bool { return slices.Contains(s.Methods, method) }

// Client is one app's WalletConnect client.
type Client struct {
	cfg   Config
	clock func() time.Time

	// wmu serializes writes to the socket.
	wmu     sync.Mutex
	mu      sync.Mutex
	conn    Conn
	cancel  context.CancelFunc
	subs    map[string][]byte
	relay   map[uint64]chan relayReply
	pending map[uint64]chan wcReply
	session *Session
	// settling is the session topic the app waits for a wc_sessionSettle on.
	settling     string
	settlingKey  []byte
	settled      chan Session
	settlePeerPK string
	closed       bool
}

type relayReply struct {
	result json.RawMessage
	err    error
}

type wcReply struct {
	result json.RawMessage
	err    *WalletError
}

// New makes a client and loads the saved session, if any.
func New(ctx context.Context, cfg Config) (*Client, error) {
	if cfg.Dial == nil || cfg.Store == nil {
		return nil, errors.New("walletconnect: missing dial or store")
	}
	c := &Client{cfg: cfg, clock: cfg.Clock, subs: map[string][]byte{}, relay: map[uint64]chan relayReply{}, pending: map[uint64]chan wcReply{}}
	if c.clock == nil {
		c.clock = time.Now
	}
	data, err := cfg.Store.Load(ctx)
	if err != nil {
		return nil, err
	}
	if len(data) > 0 && len(data) <= maxSessionData {
		var s Session
		var key []byte
		kerr := json.Unmarshal(data, &s)
		if kerr == nil {
			key, kerr = hex.DecodeString(s.Key)
		}
		if kerr == nil && len(key) == keySize && s.Topic == topicOf(key) && s.Expiry > c.clock().Unix() {
			c.session = &s
			c.subs[s.Topic] = key
		} else {
			_ = cfg.Store.Delete(ctx)
		}
	}
	return c, nil
}

// Session returns the paired wallet, if one is paired and the pairing has not expired.
func (c *Client) Session() (Session, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.session == nil || c.session.Expiry <= c.clock().Unix() {
		return Session{}, false
	}
	return *c.session, true
}

// Close ends the relay socket.
func (c *Client) Close() {
	c.mu.Lock()
	c.closed = true
	c.dropLocked(nil)
	c.mu.Unlock()
}

// Pair starts a pairing for chains. It returns the wc: link the wallet app opens and a
// wait function that returns the session once the wallet approves.
func (c *Client) Pair(ctx context.Context, chains []core.ChainID) (string, func(context.Context) (Session, error), error) {
	pairKey, err := newSymKey()
	if err != nil {
		return "", nil, err
	}
	pairTopic := topicOf(pairKey)
	self, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return "", nil, err
	}
	if err := c.subscribe(ctx, pairTopic, pairKey); err != nil {
		return "", nil, err
	}
	caip := make([]string, 0, len(chains))
	for _, ch := range chains {
		caip = append(caip, "eip155:"+strconv.FormatUint(uint64(ch), 10))
	}
	now := c.clock()
	expiry := now.Add(ttlShort * time.Second).Unix()
	id := payloadID(now)
	reply := c.expect(id)
	propose := map[string]any{
		"id": id, "jsonrpc": "2.0", "method": "wc_sessionPropose",
		"params": map[string]any{
			"requiredNamespaces": map[string]any{},
			"optionalNamespaces": map[string]any{
				"eip155": map[string]any{"chains": caip, "methods": Methods, "events": events},
			},
			"relays":          []map[string]string{{"protocol": "irn"}},
			"proposer":        map[string]any{"publicKey": hex.EncodeToString(self.PublicKey().Bytes()), "metadata": c.cfg.Metadata},
			"expiryTimestamp": expiry,
			"pairingTopic":    pairTopic,
		},
	}
	if err := c.publish(ctx, pairTopic, pairKey, propose, ttlShort, tagProposeReq, true); err != nil {
		c.forget(id)
		return "", nil, err
	}
	q := url.Values{}
	q.Set("relay-protocol", "irn")
	q.Set("symKey", hex.EncodeToString(pairKey))
	q.Set("expiryTimestamp", strconv.FormatInt(expiry, 10))
	uri := "wc:" + pairTopic + "@2?" + q.Encode()

	wait := func(ctx context.Context) (Session, error) {
		defer c.unsubscribe(pairTopic)
		var r wcReply
		select {
		case r = <-reply:
		case <-ctx.Done():
			c.forget(id)
			return Session{}, ctx.Err()
		}
		if r.err != nil {
			return Session{}, ErrRejected
		}
		var res struct {
			ResponderPublicKey string `json:"responderPublicKey"`
		}
		if json.Unmarshal(r.result, &res) != nil {
			return Session{}, ErrRejected
		}
		key, err := sessionKey(self, res.ResponderPublicKey)
		if err != nil {
			return Session{}, err
		}
		topic := topicOf(key)
		settled := make(chan Session, 1)
		c.mu.Lock()
		c.settling, c.settlingKey, c.settled, c.settlePeerPK = topic, key, settled, res.ResponderPublicKey
		c.mu.Unlock()
		if err := c.subscribe(ctx, topic, key); err != nil {
			return Session{}, err
		}
		select {
		case s := <-settled:
			return s, nil
		case <-ctx.Done():
			c.unsubscribe(topic)
			return Session{}, ctx.Err()
		}
	}
	return uri, wait, nil
}

// Request sends one JSON-RPC request to the wallet on chain and waits for its answer. A
// wallet error comes back as *WalletError.
func (c *Client) Request(ctx context.Context, chain core.ChainID, method string, params any) (json.RawMessage, error) {
	return c.RequestThen(ctx, chain, method, params, nil)
}

// RequestThen is Request that calls sent, if not nil, once the relay took the request.
func (c *Client) RequestThen(ctx context.Context, chain core.ChainID, method string, params any, sent func()) (json.RawMessage, error) {
	s, ok := c.Session()
	if !ok {
		return nil, ErrNoSession
	}
	if !s.Supports(method) {
		return nil, ErrMethodUnsupported
	}
	key, _ := hex.DecodeString(s.Key)
	now := c.clock()
	id := payloadID(now)
	reply := c.expect(id)
	req := map[string]any{
		"id": id, "jsonrpc": "2.0", "method": "wc_sessionRequest",
		"params": map[string]any{
			"request": map[string]any{"method": method, "params": params, "expiryTimestamp": now.Add(ttlShort * time.Second).Unix()},
			"chainId": "eip155:" + strconv.FormatUint(uint64(chain), 10),
		},
	}
	if err := c.publish(ctx, s.Topic, key, req, ttlShort, tagRequestReq, true); err != nil {
		c.forget(id)
		return nil, err
	}
	if sent != nil {
		sent()
	}
	select {
	case r := <-reply:
		if r.err != nil {
			return nil, r.err
		}
		return r.result, nil
	case <-ctx.Done():
		c.forget(id)
		return nil, ctx.Err()
	}
}

// Disconnect ends the session in the wallet and forgets it.
func (c *Client) Disconnect(ctx context.Context) error {
	s, ok := c.Session()
	c.mu.Lock()
	c.session = nil
	c.mu.Unlock()
	if ok {
		key, _ := hex.DecodeString(s.Key)
		msg := map[string]any{"id": payloadID(c.clock()), "jsonrpc": "2.0", "method": "wc_sessionDelete",
			"params": map[string]any{"code": 6000, "message": "User disconnected."}}
		_ = c.publish(ctx, s.Topic, key, msg, ttlLong, tagDeleteReq, false)
		c.unsubscribe(s.Topic)
	}
	return c.cfg.Store.Delete(ctx)
}

func (c *Client) expect(id uint64) chan wcReply {
	ch := make(chan wcReply, 1)
	c.mu.Lock()
	c.pending[id] = ch
	c.mu.Unlock()
	return ch
}

func (c *Client) forget(id uint64) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

// connect opens the relay socket if it is not open, and subscribes again to every topic.
func (c *Client) connect(ctx context.Context) (Conn, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, errRelayClosed
	}
	if c.conn != nil {
		conn := c.conn
		c.mu.Unlock()
		return conn, nil
	}
	c.mu.Unlock()

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	token, err := relayToken(priv, c.clock())
	if err != nil {
		return nil, err
	}
	life, cancel := context.WithCancel(context.Background())
	conn, err := c.cfg.Dial(life, token)
	if err != nil {
		cancel()
		return nil, err
	}
	c.mu.Lock()
	if c.closed || c.conn != nil {
		other := c.conn
		c.mu.Unlock()
		cancel()
		_ = conn.Close()
		if other == nil {
			return nil, errRelayClosed
		}
		return other, nil
	}
	c.conn, c.cancel = conn, cancel
	topics := make([]string, 0, len(c.subs))
	for t := range c.subs {
		topics = append(topics, t)
	}
	c.mu.Unlock()
	go c.readLoop(conn)
	for _, t := range topics {
		if _, err := c.relayCall(ctx, conn, "irn_subscribe", map[string]any{"topic": t}); err != nil {
			return nil, err
		}
	}
	return conn, nil
}

// dropLocked closes conn, or the current socket when conn is nil, and fails every relay
// call waiting on it.
func (c *Client) dropLocked(conn Conn) {
	if c.conn == nil || (conn != nil && c.conn != conn) {
		return
	}
	_ = c.conn.Close()
	c.cancel()
	c.conn, c.cancel = nil, nil
	for id, ch := range c.relay {
		ch <- relayReply{err: errRelayClosed}
		delete(c.relay, id)
	}
}

func (c *Client) relayCall(ctx context.Context, conn Conn, method string, params any) (json.RawMessage, error) {
	id := payloadID(c.clock())
	ch := make(chan relayReply, 1)
	c.mu.Lock()
	c.relay[id] = ch
	c.mu.Unlock()
	body, err := json.Marshal(map[string]any{"id": id, "jsonrpc": "2.0", "method": method, "params": params})
	if err != nil {
		return nil, err
	}
	if err := c.write(conn, body); err != nil {
		c.mu.Lock()
		delete(c.relay, id)
		c.dropLocked(conn)
		c.mu.Unlock()
		return nil, errRelayClosed
	}
	t := time.NewTimer(relayCallTimeout)
	defer t.Stop()
	select {
	case r := <-ch:
		return r.result, r.err
	case <-t.C:
	case <-ctx.Done():
	}
	c.mu.Lock()
	delete(c.relay, id)
	c.mu.Unlock()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return nil, errRelayClosed
}

func (c *Client) subscribe(ctx context.Context, topic string, key []byte) error {
	c.mu.Lock()
	c.subs[topic] = key
	c.mu.Unlock()
	conn, err := c.connect(ctx)
	if err != nil {
		return err
	}
	_, err = c.relayCall(ctx, conn, "irn_subscribe", map[string]any{"topic": topic})
	return err
}

// unsubscribe stops handling a topic. The relay keeps the subscription until the socket
// closes, and its messages are dropped.
func (c *Client) unsubscribe(topic string) {
	c.mu.Lock()
	delete(c.subs, topic)
	c.mu.Unlock()
}

func (c *Client) publish(ctx context.Context, topic string, key []byte, payload any, ttl, tag int, prompt bool) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	msg, err := seal(key, body)
	if err != nil {
		return err
	}
	conn, err := c.connect(ctx)
	if err != nil {
		return err
	}
	_, err = c.relayCall(ctx, conn, "irn_publish", map[string]any{"topic": topic, "message": msg, "ttl": ttl, "tag": tag, "prompt": prompt})
	return err
}

// Wake is called when the app comes back to the foreground. iOS suspends the app while the
// user approves in the wallet app, and the socket does not survive that, so a request that
// still waits gets a new socket at once. The relay keeps the wallet's answer until then.
func (c *Client) Wake() {
	c.mu.Lock()
	waiting := c.waitingLocked()
	if waiting {
		c.dropLocked(nil)
	}
	c.mu.Unlock()
	if waiting {
		go c.reconnectWhileWaiting()
	}
}

// waitingLocked reports whether a request or a pairing waits for the wallet.
func (c *Client) waitingLocked() bool {
	return !c.closed && (len(c.pending) > 0 || c.settled != nil)
}

// reconnectWhileWaiting opens a new socket, backing off, while something waits for the
// wallet. Subscribing again makes the relay deliver what the wallet sent meanwhile.
func (c *Client) reconnectWhileWaiting() {
	for delay := time.Second; ; delay = min(2*delay, 30*time.Second) {
		c.mu.Lock()
		waiting := c.waitingLocked() && c.conn == nil
		c.mu.Unlock()
		if !waiting {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), relayCallTimeout)
		_, err := c.connect(ctx)
		cancel()
		if err == nil {
			return
		}
		time.Sleep(delay)
	}
}

func (c *Client) write(conn Conn, body []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return conn.WriteText(body)
}

type relayFrame struct {
	ID     uint64          `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  json.RawMessage `json:"error"`
}

func (c *Client) readLoop(conn Conn) {
	for {
		raw, err := conn.ReadMessage()
		if err != nil {
			c.mu.Lock()
			c.dropLocked(conn)
			c.mu.Unlock()
			go c.reconnectWhileWaiting()
			return
		}
		var f relayFrame
		if json.Unmarshal(raw, &f) != nil {
			continue
		}
		if f.Method == "irn_subscription" {
			ack, _ := json.Marshal(map[string]any{"id": f.ID, "jsonrpc": "2.0", "result": true})
			_ = c.write(conn, ack)
			var p struct {
				Data struct {
					Topic   string `json:"topic"`
					Message string `json:"message"`
				} `json:"data"`
			}
			if json.Unmarshal(f.Params, &p) == nil {
				// handle may publish a reply, which waits on this loop.
				go c.handle(p.Data.Topic, p.Data.Message)
			}
			continue
		}
		if f.Method != "" {
			continue
		}
		c.mu.Lock()
		ch := c.relay[f.ID]
		delete(c.relay, f.ID)
		c.mu.Unlock()
		if ch != nil {
			if len(f.Error) > 0 && string(f.Error) != "null" {
				ch <- relayReply{err: errRelay}
			} else {
				ch <- relayReply{result: f.Result}
			}
		}
	}
}

type wcFrame struct {
	ID     uint64          `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// handle opens one message from the wallet and acts on it. Nothing in it is trusted:
// a request result is checked by the caller, and a settle by settle.
func (c *Client) handle(topic, message string) {
	c.mu.Lock()
	key := c.subs[topic]
	c.mu.Unlock()
	if key == nil {
		return
	}
	pt, err := open(key, message)
	if err != nil {
		return
	}
	var f wcFrame
	if json.Unmarshal(pt, &f) != nil {
		return
	}
	if f.Method == "" {
		c.mu.Lock()
		ch := c.pending[f.ID]
		delete(c.pending, f.ID)
		c.mu.Unlock()
		if ch == nil {
			return
		}
		if f.Error != nil {
			msg := f.Error.Message
			if len(msg) > 300 {
				msg = msg[:300]
			}
			ch <- wcReply{err: &WalletError{Code: f.Error.Code, Message: msg}}
		} else {
			ch <- wcReply{result: f.Result}
		}
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), relayCallTimeout)
	defer cancel()
	respond := func(tag int, ttl int) {
		_ = c.publish(ctx, topic, key, map[string]any{"id": f.ID, "jsonrpc": "2.0", "result": true}, ttl, tag, false)
	}
	switch f.Method {
	case "wc_sessionSettle":
		if c.settle(ctx, topic, key, f.Params) {
			respond(tagSettleRes, ttlShort)
		}
	case "wc_sessionPing":
		respond(tagPingRes, 30)
	case "wc_pairingPing":
		respond(tagPairingPingRes, 30)
	case "wc_pairingDelete":
		respond(tagPairingDeleteRes, ttlLong)
	case "wc_sessionEvent":
		respond(tagEventRes, ttlShort)
	case "wc_sessionUpdate":
		if c.update(ctx, topic, f.Params) {
			respond(tagUpdateRes, ttlLong)
		}
	case "wc_sessionExtend":
		if c.extend(ctx, topic, f.Params) {
			respond(tagExtendRes, ttlLong)
		}
	case "wc_sessionDelete":
		respond(tagDeleteRes, ttlLong)
		c.mu.Lock()
		if c.session != nil && c.session.Topic == topic {
			c.session = nil
			delete(c.subs, topic)
			c.mu.Unlock()
			_ = c.cfg.Store.Delete(ctx)
			return
		}
		c.mu.Unlock()
	}
}

type namespaces struct {
	EIP155 struct {
		Accounts []string `json:"accounts"`
		Methods  []string `json:"methods"`
	} `json:"eip155"`
}

// settle takes the wallet's approval of the pairing this client waits for.
func (c *Client) settle(ctx context.Context, topic string, key []byte, params json.RawMessage) bool {
	var p struct {
		Namespaces namespaces `json:"namespaces"`
		Controller struct {
			PublicKey string   `json:"publicKey"`
			Metadata  Metadata `json:"metadata"`
		} `json:"controller"`
		Expiry int64 `json:"expiry"`
	}
	if json.Unmarshal(params, &p) != nil {
		return false
	}
	c.mu.Lock()
	if c.settling != topic || c.settled == nil || !strings.EqualFold(p.Controller.PublicKey, c.settlePeerPK) {
		c.mu.Unlock()
		return false
	}
	s := Session{
		Topic: topic, Key: hex.EncodeToString(key),
		Accounts: validAccounts(p.Namespaces.EIP155.Accounts),
		Methods:  validMethods(p.Namespaces.EIP155.Methods),
		Expiry:   p.Expiry, PeerName: cleanName(p.Controller.Metadata.Name),
	}
	if len(s.Accounts) == 0 || s.Expiry <= c.clock().Unix() {
		c.mu.Unlock()
		return false
	}
	old := c.session
	c.session = &s
	settled := c.settled
	c.settling, c.settlingKey, c.settled, c.settlePeerPK = "", nil, nil, ""
	if old != nil && old.Topic != topic {
		delete(c.subs, old.Topic)
	}
	c.mu.Unlock()
	if err := c.save(ctx, s); err != nil {
		return false
	}
	settled <- s
	return true
}

func (c *Client) update(ctx context.Context, topic string, params json.RawMessage) bool {
	var p struct {
		Namespaces namespaces `json:"namespaces"`
	}
	if json.Unmarshal(params, &p) != nil {
		return false
	}
	c.mu.Lock()
	if c.session == nil || c.session.Topic != topic {
		c.mu.Unlock()
		return false
	}
	s := *c.session
	s.Accounts = validAccounts(p.Namespaces.EIP155.Accounts)
	s.Methods = validMethods(p.Namespaces.EIP155.Methods)
	c.session = &s
	c.mu.Unlock()
	return c.save(ctx, s) == nil
}

func (c *Client) extend(ctx context.Context, topic string, params json.RawMessage) bool {
	var p struct {
		Expiry int64 `json:"expiry"`
	}
	if json.Unmarshal(params, &p) != nil {
		return false
	}
	c.mu.Lock()
	if c.session == nil || c.session.Topic != topic || p.Expiry <= c.session.Expiry || p.Expiry > c.clock().Add(7*24*time.Hour).Unix() {
		c.mu.Unlock()
		return false
	}
	s := *c.session
	s.Expiry = p.Expiry
	c.session = &s
	c.mu.Unlock()
	return c.save(ctx, s) == nil
}

func (c *Client) save(ctx context.Context, s Session) error {
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return c.cfg.Store.Save(ctx, data)
}

// validAccounts keeps CAIP-10 eip155 accounts with a valid chain and address, at most 64.
func validAccounts(in []string) []string {
	var out []string
	for _, a := range in {
		parts := strings.Split(a, ":")
		if len(parts) != 3 || parts[0] != "eip155" {
			continue
		}
		if _, err := strconv.ParseUint(parts[1], 10, 64); err != nil {
			continue
		}
		addr, err := core.ParseAddress(parts[2])
		if err != nil {
			continue
		}
		out = append(out, fmt.Sprintf("eip155:%s:%s", parts[1], addr.Hex()))
		if len(out) == 64 {
			break
		}
	}
	return out
}

// validMethods keeps the methods this app asks for.
func validMethods(in []string) []string {
	var out []string
	for _, m := range Methods {
		if slices.Contains(in, m) {
			out = append(out, m)
		}
	}
	return out
}

func cleanName(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
	if len(s) > 64 {
		s = s[:64]
	}
	return strings.TrimSpace(s)
}
