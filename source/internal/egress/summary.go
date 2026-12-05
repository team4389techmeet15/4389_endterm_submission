package egress

import (
	"bytes"
	"context"
	"encoding/json"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"sync"
)

// RequestSummary is the content-free description of one outbound request that the egress
// journal stores next to the attempt row. Every map key is a constant of this file and
// every value is a count or a flag, so the summary cannot carry user text, an address, a
// hash, an amount, a credential or a URL, whatever the request body holds.
type RequestSummary struct {
	// Methods counts JSON-RPC methods by name. A name outside rpcMethodNames counts as "other".
	Methods map[string]int `json:"methods,omitempty"`
	// Unparsed counts JSON-RPC items, or model bodies, that were not the expected JSON.
	Unparsed int `json:"unparsed,omitempty"`
	// Messages and Tools count the entries of a model request's messages and tools arrays.
	Messages int `json:"messages,omitempty"`
	Tools    int `json:"tools,omitempty"`
	// Handles counts privacy handles such as [ADDR_1] by kind.
	Handles map[string]int `json:"handles,omitempty"`
	// RawAddresses and RawHex64 count 0x-prefixed 40-hex strings and 64-hex strings in a
	// model request. They are a tripwire: a hosted model should receive neither. They are
	// set only for model requests.
	RawAddresses *int `json:"rawAddresses,omitempty"`
	RawHex64     *int `json:"rawHex64,omitempty"`
	// QueryBytes is the length of a search query. The query text is never stored.
	QueryBytes int `json:"queryBytes,omitempty"`
	// NameLookups counts RPC requests whose call data carries an ENS name the user typed.
	// The caller marks them with WithNameLookup. The name is never stored.
	NameLookups int `json:"nameLookups,omitempty"`
}

type nameLookupKey struct{}

// WithNameLookup marks the requests sent with ctx as carrying an ENS name the user typed,
// so their journal rows count it.
func WithNameLookup(ctx context.Context) context.Context {
	return context.WithValue(ctx, nameLookupKey{}, true)
}

func isNameLookup(ctx context.Context) bool {
	marked, _ := ctx.Value(nameLookupKey{}).(bool)
	return marked
}

// otherMethod counts JSON-RPC methods outside rpcMethodNames.
const otherMethod = "other"

// rpcMethodNames are the JSON-RPC methods a summary names. Only these strings can appear
// as method keys, which keeps a method field that carries text out of the journal.
var rpcMethodNames = map[string]bool{
	"eth_chainId": true, "eth_blockNumber": true, "eth_getBlockByNumber": true, "eth_getBlockByHash": true,
	"eth_getBlockReceipts": true, "eth_getBalance": true, "eth_getCode": true, "eth_getStorageAt": true,
	"eth_getTransactionCount": true, "eth_call": true, "eth_estimateGas": true, "eth_feeHistory": true,
	"eth_gasPrice": true, "eth_maxPriorityFeePerGas": true, "eth_getLogs": true, "eth_getTransactionByHash": true,
	"eth_getTransactionReceipt": true, "eth_createAccessList": true, "eth_sendRawTransaction": true,
	"eth_sendTransaction": true, "eth_simulateV1": true, "eth_config": true, "eth_accounts": true,
	"net_version": true, "web3_clientVersion": true,
	// The contract watcher's WebSocket (DA-99).
	"eth_subscribe":          true,
	"debug_traceTransaction": true, "debug_traceCall": true,
	"anvil_reset": true, "anvil_setBalance": true, "anvil_setCode": true, "anvil_setStorageAt": true,
	"anvil_impersonateAccount": true, "anvil_stopImpersonatingAccount": true, "anvil_nodeInfo": true,
	"evm_snapshot": true, "evm_revert": true, "evm_mine": true,
}

// handleKinds are the handle kinds of internal/privacy/vault that take a sequence number.
// [MY_WALLET] is the one handle without a number.
var handleKinds = map[string]bool{
	"ADDR": true, "CONTACT": true, "NAME": true, "TX": true, "URL": true, "AMT": true,
	"EXT_ADDR": true, "EXT_TX": true, "EXT_URL": true,
	"PERSON": true, "EMAIL": true, "PHONE": true, "STREET": true, "ACCOUNT": true, "ORDER": true,
}

const myWalletHandle = "MY_WALLET"

var handleRe = regexp.MustCompile(`\[([A-Z][A-Z_]*[A-Z])(?:_([1-9][0-9]{0,8}))?\]`)

// summarizeRequest describes the request about to be sent, for the journal row that is
// begun before it. It reads the bytes and never keeps any of them.
func summarizeRequest(purpose Purpose, target *url.URL, body []byte) string {
	return marshalSummary(buildSummary(purpose, target, body))
}

// summarizeRequestIn is summarizeRequest for a request sent with ctx: an RPC request that
// WithNameLookup marked counts as one name lookup.
func summarizeRequestIn(ctx context.Context, purpose Purpose, target *url.URL, body []byte) string {
	s := buildSummary(purpose, target, body)
	if purpose == PurposeRPC && isNameLookup(ctx) {
		s.NameLookups = 1
	}
	return marshalSummary(s)
}

func buildSummary(purpose Purpose, target *url.URL, body []byte) RequestSummary {
	var s RequestSummary
	switch purpose {
	case PurposeRPC, PurposeSim, PurposeBroadcast, PurposeWalletRelay, PurposeWalletRelayBroadcast:
		s.Methods, s.Unparsed = rpcMethodCounts(body)
	case PurposeModel:
		s.countModel(body)
	case PurposeSearch:
		if target != nil {
			s.QueryBytes = len(target.Query().Get("q"))
		}
	}
	return s
}

func marshalSummary(s RequestSummary) string {
	out, err := json.Marshal(s)
	if err != nil {
		return "{}"
	}
	return string(out)
}

// Party classes the destination of a request for the disclosure record. The journal
// stores it with each row when the row is begun, so a later change to the settings never
// rewrites what an earlier request was.
type Party string

const (
	// PartyLocal is a literal loopback destination: a process on this computer.
	PartyLocal Party = "local"
	// PartyRemote is every other destination.
	PartyRemote Party = "remote"
	// PartyForwarding is a literal loopback model endpoint that the user marked as
	// forwarding to a remote provider (ModelEndpointConfig.ForwardsRemote).
	PartyForwarding Party = "forwarding"
)

// partyOf classes the destination of target. Any host that is not a literal loopback
// address, including the name "localhost", is remote.
func partyOf(target *url.URL) Party {
	return partyOfMarked(target, false)
}

// partyOfMarked is partyOf for an endpoint that carries the forwarding mark: a loopback
// destination with the mark is forwarding, and a remote one stays remote.
func partyOfMarked(target *url.URL, forwards bool) Party {
	if target == nil {
		return PartyRemote
	}
	ip, err := netip.ParseAddr(target.Hostname())
	if err == nil && ip.Zone() == "" && ip.IsLoopback() {
		if forwards {
			return PartyForwarding
		}
		return PartyLocal
	}
	return PartyRemote
}

// rpcMethodCounts counts the methods of a single JSON-RPC request or a batch.
func rpcMethodCounts(body []byte) (map[string]int, int) {
	type item struct {
		Method any `json:"method"`
	}
	var items []item
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) > 0 && trimmed[0] == '[' {
		if json.Unmarshal(trimmed, &items) != nil {
			return nil, 1
		}
	} else {
		var one item
		if json.Unmarshal(trimmed, &one) != nil {
			return nil, 1
		}
		items = []item{one}
	}
	methods := map[string]int{}
	unparsed := 0
	for _, it := range items {
		name, ok := it.Method.(string)
		switch {
		case !ok || name == "":
			unparsed++
		case rpcMethodNames[name]:
			methods[name]++
		default:
			methods[otherMethod]++
		}
	}
	if len(methods) == 0 {
		methods = nil
	}
	return methods, unparsed
}

// countModel counts the messages, tools, handles and raw hex strings of a model request.
// It reads every string of the JSON body after unescaping, so an escaped address is found.
func (s *RequestSummary) countModel(body []byte) {
	addrs, hex64 := 0, 0
	s.RawAddresses, s.RawHex64 = &addrs, &hex64
	handles := map[string]int{}
	scan := func(text string) {
		countHandles(text, handles)
		a, h := countRawHex(text)
		addrs += a
		hex64 += h
	}
	var doc any
	switch {
	case len(bytes.TrimSpace(body)) == 0:
		// A GET such as the models list of a connection test has no body.
	case json.Unmarshal(body, &doc) != nil:
		s.Unparsed = 1
		scan(string(body))
	default:
		if obj, ok := doc.(map[string]any); ok {
			if msgs, ok := obj["messages"].([]any); ok {
				s.Messages = len(msgs)
			}
			if tools, ok := obj["tools"].([]any); ok {
				s.Tools = len(tools)
			}
		}
		walkStrings(doc, scan)
	}
	if len(handles) > 0 {
		s.Handles = handles
	}
}

func walkStrings(v any, fn func(string)) {
	switch t := v.(type) {
	case string:
		fn(t)
	case []any:
		for _, e := range t {
			walkStrings(e, fn)
		}
	case map[string]any:
		for k, e := range t {
			fn(k)
			walkStrings(e, fn)
		}
	}
}

func countHandles(text string, into map[string]int) {
	if !strings.Contains(text, "[") {
		return
	}
	for _, m := range handleRe.FindAllStringSubmatch(text, -1) {
		kind, numbered := m[1], m[2] != ""
		if (kind == myWalletHandle && !numbered) || (numbered && handleKinds[kind]) {
			into[kind]++
		}
	}
}

// publicRegistryMu guards publicRegistryAddrs, the lowercase 0x-prefixed pinned protocol
// and token contract addresses that intentionally stay unmasked for the model and therefore
// must not inflate the RawAddresses leak counter (F8).
var (
	publicRegistryMu    sync.RWMutex
	publicRegistryAddrs map[string]bool
)

// SetPublicAddresses registers pinned public contract addresses excluded from RawAddresses
// leak counts in model request summaries (F8).
func SetPublicAddresses(addrs []string) {
	m := make(map[string]bool, len(addrs))
	for _, a := range addrs {
		a = strings.ToLower(strings.TrimSpace(a))
		if len(a) == 42 && strings.HasPrefix(a, "0x") && allHex(a[2:]) {
			m[a] = true
		}
	}
	publicRegistryMu.Lock()
	publicRegistryAddrs = m
	publicRegistryMu.Unlock()
}

func isPublicRegistryAddress(word string) bool {
	publicRegistryMu.RLock()
	m := publicRegistryAddrs
	publicRegistryMu.RUnlock()
	if len(m) == 0 {
		return false
	}
	return m[strings.ToLower(word)]
}

// countRawHex counts the words of text that are a 0x-prefixed 40-hex string (an address,
// excluding pinned public registry contracts) or a 64-hex string with or without 0x (a hash
// or a key). A word is a maximal run of ASCII letters and digits.
func countRawHex(text string) (addrs, hex64 int) {
	for i := 0; i < len(text); {
		if !isASCIIAlnum(text[i]) {
			i++
			continue
		}
		j := i
		for j < len(text) && isASCIIAlnum(text[j]) {
			j++
		}
		word := text[i:j]
		i = j
		digits := word
		if len(word) > 2 && word[0] == '0' && (word[1] == 'x' || word[1] == 'X') {
			digits = word[2:]
			if len(digits) == 40 && allHex(digits) {
				if !isPublicRegistryAddress(word) {
					addrs++
				}
				continue
			}
		}
		if len(digits) == 64 && allHex(digits) {
			hex64++
		}
	}
	return addrs, hex64
}

func isASCIIAlnum(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func allHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// ParseSummary reads a stored summary. An empty string is an empty summary: rows written
// before summaries existed have none.
func ParseSummary(text string) (RequestSummary, error) {
	var s RequestSummary
	if text == "" {
		return s, nil
	}
	err := json.Unmarshal([]byte(text), &s)
	return s, err
}

// Merge adds the counts of o to s. The merged counts are totals over all requests.
func (s *RequestSummary) Merge(o RequestSummary) {
	s.Methods = addCounts(s.Methods, o.Methods)
	s.Handles = addCounts(s.Handles, o.Handles)
	s.Unparsed += o.Unparsed
	s.Messages += o.Messages
	s.Tools += o.Tools
	s.QueryBytes += o.QueryBytes
	s.NameLookups += o.NameLookups
	s.RawAddresses = addOptional(s.RawAddresses, o.RawAddresses)
	s.RawHex64 = addOptional(s.RawHex64, o.RawHex64)
}

func addCounts(a, b map[string]int) map[string]int {
	if len(b) == 0 {
		return a
	}
	if a == nil {
		a = make(map[string]int, len(b))
	}
	for k, v := range b {
		a[k] += v
	}
	return a
}

func addOptional(a, b *int) *int {
	if b == nil {
		return a
	}
	sum := *b
	if a != nil {
		sum += *a
	}
	return &sum
}
