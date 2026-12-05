package app

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"accesslayer/internal/chain/quote"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"

	"github.com/ethereum/go-ethereum/common/hexutil"
)

// Ported from feat/plan-layer:internal/app/account_reads_test.go.

// accountWorld is a fake node for the account reads. account holds the words that
// getUserAccountData returns, balances the aToken and debt token balances, and allowances
// the allowance of each (token, spender) pair. Every other call reads zero. logs, when set,
// answers eth_getLogs.
type accountWorld struct {
	chainID    core.ChainID
	account    []*big.Int
	balances   map[core.Address]*big.Int
	allowances map[[2]core.Address]*big.Int
	logs       func(t *testing.T, filter map[string]json.RawMessage) any
	// head, when set, is the latest block header. deployedAt holds the first block at
	// which a contract has code, for a code read at a block number.
	head       json.RawMessage
	deployedAt map[core.Address]uint64
	// code, when it holds an address, is that account's code at the head.
	code map[core.Address]string
	// txBlocks, when set, are the blocks of the owner's transactions in nonce order: the
	// transaction count at a block is how many are at or below it (DA-148). receipts holds the
	// Approval logs of a block's receipts.
	txBlocks []uint64
	receipts map[uint64][]approvalAt
	// ens holds the names of the fake Universal Resolver.
	ens map[string]ensRecord

	mu      sync.Mutex
	methods []string
	filters []map[string]json.RawMessage
	// anyFilters are the eth_getLogs filters that name no token: the any-token scan (DA-146).
	anyFilters []map[string]json.RawMessage
}

var accountOwner = core.Address{0x32}

func unitsOf(s string) *big.Int {
	v, ok := new(big.Int).SetString(s, 10)
	if !ok {
		panic(s)
	}
	return v
}

func (w *accountWorld) calls() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.methods)
}

func (w *accountWorld) serve(t *testing.T) *httptest.Server {
	t.Helper()
	chainID := w.chainID
	if chainID == 0 {
		chainID = core.Anvil
	}
	fixture := loadRPCFixtureJSON(t, "anvil-amsterdam-block.json")
	reg, err := registry.Load(chainID)
	if err != nil {
		t.Fatal(err)
	}
	protocols, err := registry.LoadProtocols(chainID)
	if err != nil {
		t.Fatal(err)
	}
	word := func(v *big.Int) string { return "0x" + strings.Repeat("0", 64-len(v.Text(16))) + v.Text(16) }
	return httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     uint64
			Method string
			Params []json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			rw.WriteHeader(http.StatusBadRequest)
			return
		}
		w.mu.Lock()
		w.methods = append(w.methods, req.Method)
		w.mu.Unlock()
		var out any
		var rpcErr map[string]any
		switch req.Method {
		case "eth_chainId":
			out = chainID.Hex()
		case "eth_blockNumber":
			// The number of the head block the fake serves.
			var head struct {
				Number string `json:"number"`
			}
			w.mu.Lock()
			_ = json.Unmarshal(w.head, &head)
			w.mu.Unlock()
			out = head.Number
		case "eth_getBlockByNumber":
			w.mu.Lock()
			out = w.head
			w.mu.Unlock()
			if out == nil || out.(json.RawMessage) == nil {
				out = fixture
			}
		case "eth_getTransactionCount":
			// A call tracker started by a revoke reads the sender's nonce.
			out = "0x4"
			var block string
			if w.txBlocks != nil && len(req.Params) > 1 && json.Unmarshal(req.Params[1], &block) == nil {
				if n, err := hexutil.DecodeUint64(block); err == nil {
					count := 0
					for _, b := range w.txBlocks {
						if b <= n {
							count++
						}
					}
					out = hexutil.EncodeUint64(uint64(count))
				}
			}
		case "eth_getBlockReceipts":
			var block string
			_ = json.Unmarshal(req.Params[0], &block)
			n, _ := hexutil.DecodeUint64(block)
			var logs []any
			for _, ap := range w.receipts[n] {
				logs = append(logs, map[string]any{"address": ap.token.LowerHex(), "data": "0x" + strings.Repeat("0", 63) + "1", "blockNumber": block,
					"topics": []string{"0x" + hex.EncodeToString(registry.TopicApproval[:]), topicWord(accountOwner), topicWord(ap.spender)}})
			}
			out = []any{map[string]any{"logs": logs}}
		case "eth_getCode":
			out = "0x6080"
			var addr, block string
			_ = json.Unmarshal(req.Params[0], &addr)
			a, _ := core.ParseAddress(addr)
			if code, ok := w.code[a]; ok {
				out = code
			}
			if len(req.Params) > 1 && json.Unmarshal(req.Params[1], &block) == nil {
				n, err := hexutil.DecodeUint64(block)
				if deployed, ok := w.deployedAt[a]; ok && err == nil && n < deployed {
					out = "0x"
				}
			}
		case "eth_getLogs":
			var filter map[string]json.RawMessage
			_ = json.Unmarshal(req.Params[0], &filter)
			w.mu.Lock()
			if _, named := filter["address"]; named {
				w.filters = append(w.filters, filter)
			} else {
				w.anyFilters = append(w.anyFilters, filter)
			}
			w.mu.Unlock()
			if w.logs == nil {
				out = []any{}
			} else {
				out = w.logs(t, filter)
			}
			if e, ok := out.(logsFailure); ok {
				out, rpcErr = nil, e
			}
		case "eth_call":
			var call struct{ To, Data string }
			_ = json.Unmarshal(req.Params[0], &call)
			to, err := core.ParseAddress(call.To)
			if err != nil || len(call.Data) < 10 {
				t.Errorf("bad eth_call %+v", call)
				return
			}
			arg := func(i int) core.Address {
				a, _ := core.ParseAddress("0x" + call.Data[10+64*i+24:10+64*(i+1)])
				return a
			}
			switch call.Data[:10] {
			case "0x9061b923", "0x5d78a217":
				if to != protocols.ENSUniversalResolver {
					t.Errorf("ENS call to %s", to)
				}
				out, rpcErr = w.ensAnswer(call.Data)
			case "0xbf92857c":
				if protocols.Aave == nil || to != protocols.Aave.Pool || arg(0) != accountOwner {
					t.Errorf("account data of %s at %s", arg(0), to)
				}
				s := "0x"
				for _, v := range w.account {
					s += word(v)[2:]
				}
				out = s
			case "0x70a08231":
				v := w.balances[to]
				if v == nil {
					v = new(big.Int)
				}
				out = word(v)
			case "0x313ce567":
				for _, tok := range reg.Tokens() {
					if tok.Address == to {
						out = word(big.NewInt(int64(tok.Decimals)))
					}
				}
			case "0xdd62ed3e":
				v := w.allowances[[2]core.Address{to, arg(1)}]
				if v == nil || arg(0) != accountOwner {
					v = new(big.Int)
				}
				out = word(v)
			default:
				t.Errorf("unexpected eth_call %s", call.Data[:10])
			}
		default:
			t.Errorf("unexpected RPC method %q", req.Method)
		}
		if rpcErr != nil {
			_ = json.NewEncoder(rw).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": rpcErr})
			return
		}
		_ = json.NewEncoder(rw).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": out})
	}))
}

// accountReadScope builds the tool scope of one turn with the given words on the world's
// chain, against a fake node that serves the world.
func accountReadScope(t *testing.T, w *accountWorld, prompt string) (*toolScope, turn.Catalog) {
	t.Helper()
	h := newTestHarness(t)
	return accountReadScopeIn(t, h, w, prompt)
}

func accountReadScopeIn(t *testing.T, h *testHarness, w *accountWorld, prompt string) (*toolScope, turn.Catalog) {
	t.Helper()
	ctx := core.WithRef(t.Context(), "account-read")
	serveAccountWorld(t, h, w)
	coord, res, err := h.api.screenUserTurnResult(ctx, newConversation(t, h), 1, prompt, nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	inv, err := h.api.buildInventory(ctx, coord, res.Text)
	if err != nil {
		t.Fatal(err)
	}
	scope := &toolScope{api: h.api, privacy: coord, out: newResultBuilder(thread.ModeLocalStandard, coord, 1), screened: res.Text, seq: 1, ingress: IngressTurn{ScreenedText: res.Text, Spans: res.Spans, Inventory: inv}}
	catalog, err := scope.catalog(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return scope, catalog
}

// serveAccountWorld serves w as the active RPC profile of h, with accountOwner as the
// watched wallet.
func serveAccountWorld(t *testing.T, h *testHarness, w *accountWorld) {
	t.Helper()
	ctx := core.WithRef(t.Context(), "account-read")
	chainID := w.chainID
	if chainID == 0 {
		chainID = core.Anvil
	}
	node := w.serve(t)
	t.Cleanup(node.Close)
	rp := store.RPCProfile{ID: "account-" + chainID.Hex(), Label: chainID.Name(), ChainID: chainID, SafeOrigin: node.URL, SecretRef: "00000000000000000000000000000001"}
	url := secrets.New([]byte(node.URL))
	defer url.Zero()
	if err := h.secrets.Put(ctx, rp.SecretRef, url); err != nil {
		t.Fatal(err)
	}
	if err := h.store.UpsertRPCProfile(ctx, rp, true); err != nil {
		t.Fatal(err)
	}
	if _, err := h.api.SetWatchAddress(ctx, SetWatchAddressRequest{Address: accountOwner.Checksum()}); err != nil {
		t.Fatal(err)
	}
}

// execAccountTool runs the body of a catalog tool, so a test sees its Go error before the
// tool contract turns it into a result.
func execAccountTool(t *testing.T, catalog turn.Catalog, name, args string) (json.RawMessage, error) {
	t.Helper()
	tool, ok := catalog.Lookup(name)
	if !ok {
		t.Fatalf("%s is not in the catalog", name)
	}
	return tool.(turnTool).execute(core.WithRef(t.Context(), "account-read"), json.RawMessage(args))
}

func positionWorld() *accountWorld {
	p, _ := registry.LoadProtocols(core.Anvil)
	return &accountWorld{
		// 3000 USD collateral, 1000 USD debt, health factor 2.4375.
		account: []*big.Int{unitsOf("300000000000"), unitsOf("100000000000"), unitsOf("50000000000"), big.NewInt(8250), big.NewInt(8000), unitsOf("2437500000000000000")},
		balances: map[core.Address]*big.Int{
			p.Aave.Reserves["WETH"].AToken:            unitsOf("1500000000000000000"),
			p.Aave.Reserves["USDC"].VariableDebtToken: unitsOf("1000000000"),
		},
	}
}

const positionPrompt = "hows my aave position looking, am i anywhere near liquidation?"

type accountPositionView struct {
	Collateral, Debt string
	HealthFactor     string `json:"health_factor"`
	Supplied         []string
	Borrowed         []string
	Block            *uint64
	Applied          accountApplied
}

func TestAccountToolsOnlyWhereListed(t *testing.T) {
	const both = "what is my aave position and which approvals have i given?"
	_, catalog := accountReadScope(t, &accountWorld{}, both)
	if !offered(catalog, chainLendingPositionTool) {
		t.Errorf("31337 has no lending tool: %v", catalogNames(catalog))
	}
	if !offered(catalog, chainAllowancesTool) {
		t.Errorf("31337 has no allowances tool: %v", catalogNames(catalog))
	}
	_, catalog = accountReadScope(t, &accountWorld{chainID: core.Sepolia}, both)
	if offered(catalog, chainLendingPositionTool) {
		t.Error("Sepolia has a lending tool, but its protocol list has no lending pool")
	}
	if !offered(catalog, chainAllowancesTool) {
		t.Errorf("Sepolia tools missing allowances = %v", catalogNames(catalog))
	}
}

func TestPositionToolReadsTheUsersOwnPosition(t *testing.T) {
	scope, catalog := accountReadScope(t, positionWorld(), positionPrompt)
	if !offered(catalog, chainLendingPositionTool) {
		t.Fatalf("%q offered %v", scope.screened, catalogNames(catalog))
	}
	if !allowedAfterPageText(catalog, chainLendingPositionTool) {
		t.Fatal("a web-tainted turn should retain read-only position tool")
	}
	// Empty assets defaults to all supported Aave reserve assets.
	raw, err := execAccountTool(t, catalog, chainLendingPositionTool, `{}`)
	var got accountPositionView
	if err != nil || json.Unmarshal(raw, &got) != nil {
		t.Fatalf("empty args: %s, %v", raw, err)
	}
	if got.Collateral != "3000 USD" || got.Debt != "1000 USD" || got.HealthFactor != "2.4375" ||
		!slices.Equal(got.Supplied, []string{"1.5 WETH"}) || !slices.Equal(got.Borrowed, []string{"1000 USDC"}) ||
		got.Block == nil || !slices.Equal(got.Applied.Assets, []string{"WETH", "USDC", "DAI", "USDT", "WBTC", "wstETH", "rETH"}) {
		t.Errorf("default position = %s", raw)
	}
	// Model-chosen assets filter the reserve reads.
	raw, err = execAccountTool(t, catalog, chainLendingPositionTool, `{"assets":["WETH"]}`)
	var filtered accountPositionView
	if err != nil || json.Unmarshal(raw, &filtered) != nil ||
		!slices.Equal(filtered.Supplied, []string{"1.5 WETH"}) || len(filtered.Borrowed) != 0 ||
		!slices.Equal(filtered.Applied.Assets, []string{"WETH"}) {
		t.Errorf("filtered position = %s, %v", raw, err)
	}
	// Unregistered asset returns recoverable error.
	var rec turn.RecoverableError
	if _, err := execAccountTool(t, catalog, chainLendingPositionTool, `{"assets":["BOGUS"]}`); !errors.As(err, &rec) || rec.Code != "unsupported_asset" {
		t.Errorf("unsupported asset err = %v, want unsupported_asset", err)
	}
}

func TestPositionToolEmptyPositionAndMalformedAnswer(t *testing.T) {
	empty := &accountWorld{account: []*big.Int{new(big.Int), new(big.Int), new(big.Int), new(big.Int), new(big.Int), maxUint256}}
	_, catalog := accountReadScope(t, empty, positionPrompt)
	raw, err := execAccountTool(t, catalog, chainLendingPositionTool, `{}`)
	var got accountPositionView
	if err != nil || json.Unmarshal(raw, &got) != nil || got.Collateral != "0 USD" || got.Debt != "0 USD" ||
		got.HealthFactor != "no debt" || len(got.Supplied)+len(got.Borrowed) != 0 {
		t.Fatalf("empty position = %s, %v", raw, err)
	}

	short := positionWorld()
	short.account = short.account[:5]
	_, catalog = accountReadScope(t, short, positionPrompt)
	if raw, err := execAccountTool(t, catalog, chainLendingPositionTool, `{}`); !errors.Is(err, quote.ErrBadResponse) {
		t.Fatalf("a five-word account answer gave %s, %v", raw, err)
	}
}

func allowanceWorld() *accountWorld {
	p, _ := registry.LoadProtocols(core.Anvil)
	reg, _ := registry.Load(core.Anvil)
	usdc, _ := reg.BySymbol("USDC")
	weth, _ := reg.BySymbol("WETH")
	return &accountWorld{allowances: map[[2]core.Address]*big.Int{
		{usdc.Address, p.UniswapV3.Router02}: unitsOf("500000000"),
		{weth.Address, p.Aave.Pool}:          maxUint256,
	}}
}

type allowancesView struct {
	Allowances []string
	Block      *uint64
	Applied    accountApplied
}

func TestAllowancesToolNamesSpendersNotAddresses(t *testing.T) {
	scope, catalog := accountReadScope(t, allowanceWorld(), "do i still have any approvals open for uniswap?")
	if !offered(catalog, chainAllowancesTool) {
		t.Fatalf("%q offered %v", scope.screened, catalogNames(catalog))
	}
	if !allowedAfterPageText(catalog, chainAllowancesTool) {
		t.Fatal("a web-tainted turn should retain read-only allowances tool")
	}
	// Empty assets checks all supported tokens.
	raw, err := execAccountTool(t, catalog, chainAllowancesTool, `{}`)
	var got allowancesView
	if err != nil || json.Unmarshal(raw, &got) != nil ||
		!slices.Equal(got.Allowances, []string{"Aave v3: unlimited WETH", "Uniswap v3: 500 USDC"}) ||
		len(got.Applied.Assets) != 8 || got.Block == nil {
		t.Fatalf("allowances = %s, %v", raw, err)
	}

	// Model-chosen assets narrow the allowance read.
	raw, err = execAccountTool(t, catalog, chainAllowancesTool, `{"assets":["USDC"]}`)
	var filtered allowancesView
	if err != nil || json.Unmarshal(raw, &filtered) != nil || !slices.Equal(filtered.Allowances, []string{"Uniswap v3: 500 USDC"}) ||
		!slices.Equal(filtered.Applied.Assets, []string{"USDC"}) {
		t.Fatalf("usdc allowances = %s, %v", raw, err)
	}
}

// fortyHex is any run of 40 hex digits, the body of an address.
var fortyHex = regexp.MustCompile(`(?i)[0-9a-f]{40}`)

func TestAllowanceResultNamesSpenderOnly(t *testing.T) {
	for _, hosted := range []bool{false, true} {
		scope, catalog := accountReadScope(t, allowanceWorld(), "which approvals have i given?")
		scope.out = newResultBuilder(testMode(hosted), scope.privacy, scope.seq)
		raw, err := execAccountTool(t, catalog, chainAllowancesTool, `{}`)
		if err != nil || len(raw) == 0 {
			t.Fatalf("hosted %v: %s, %v", hosted, raw, err)
		}
		if m := fortyHex.FindString(string(raw)); m != "" {
			t.Errorf("hosted %v: the result holds %s: %s", hosted, m, raw)
		}
	}
}

// hostedAmount splits a masked amount ("[AMT_N] <SYMBOL>") into the asset symbol the model
// sees and the exact value behind its [AMT_N] reference, which only the local screen shows.
func hostedAmount(t *testing.T, scope *toolScope, v string) (symbol, exact string) {
	t.Helper()
	handle, sym, ok := strings.Cut(v, " ")
	if !ok || !amtRe.MatchString(handle) || handle != amtRe.FindString(handle) {
		t.Fatalf("%q has no amount reference", v)
	}
	e, ok := scope.privacy.Entry(handle)
	if !ok || e.Kind != vault.KindAmount || e.TrustClass != vault.TrustExternal {
		t.Fatalf("%q: reference %+v, %v; want an external amount", v, e, ok)
	}
	return sym, e.CanonicalValue
}

// A masked model reads amounts of the user's own account as fresh [AMT_N] references with
// no balance digits and no block number.
func TestAccountReadsForAHostedModelAreRounded(t *testing.T) {
	scope, catalog := accountReadScope(t, positionWorld(), positionPrompt)
	scope.out = newResultBuilder(thread.ModeHostedStrict, scope.privacy, scope.seq)
	raw, err := execAccountTool(t, catalog, chainLendingPositionTool, `{}`)
	var got struct {
		accountPositionView
		Note string
	}
	if err != nil || json.Unmarshal(raw, &got) != nil || len(got.Supplied) != 1 || len(got.Borrowed) != 1 {
		t.Fatalf("hosted position = %s, %v", raw, err)
	}
	if got.HealthFactor != "2.4" || got.Block != nil || got.Note != amountNote {
		t.Errorf("hosted position = %s", raw)
	}
	refs := map[string]bool{}
	for v, want := range map[string][2]string{
		got.Collateral:  {"USD", "3000 USD"},
		got.Debt:        {"USD", "1000 USD"},
		got.Supplied[0]: {"WETH", "1.5 WETH"},
		got.Borrowed[0]: {"USDC", "1000 USDC"},
	} {
		if sym, exact := hostedAmount(t, scope, v); sym != want[0] || exact != want[1] {
			t.Errorf("hosted amount %q = %q behind %q, want %q behind %q", v, sym, exact, want[0], want[1])
		}
		handle, _, _ := strings.Cut(v, " ")
		refs[handle] = true
	}
	if len(refs) != 4 {
		t.Errorf("hosted position shares a reference: %s", raw)
	}

	scope, catalog = accountReadScope(t, allowanceWorld(), "do i still have any approvals open for uniswap?")
	scope.out = newResultBuilder(thread.ModeHostedStrict, scope.privacy, scope.seq)
	raw, err = execAccountTool(t, catalog, chainAllowancesTool, `{}`)
	var allowances struct {
		allowancesView
		Note string
	}
	if err != nil || json.Unmarshal(raw, &allowances) != nil || allowances.Block != nil || allowances.Note != amountNote ||
		len(allowances.Allowances) != 2 || allowances.Allowances[0] != "Aave v3: unlimited WETH" {
		t.Fatalf("hosted allowances = %s, %v", raw, err)
	}
	spender, amount, _ := strings.Cut(allowances.Allowances[1], ": ")
	if sym, exact := hostedAmount(t, scope, amount); spender != "Uniswap v3" || sym != "USDC" || exact != "500 USDC" {
		t.Fatalf("hosted allowance %q = %q behind %q", allowances.Allowances[1], sym, exact)
	}
}

func TestAccountReadRefusesAChangedWallet(t *testing.T) {
	h := newTestHarness(t)
	_, catalog := accountReadScopeIn(t, h, positionWorld(), positionPrompt)
	if _, err := h.api.SetWatchAddress(t.Context(), SetWatchAddressRequest{Address: (core.Address{0x99}).Checksum()}); err != nil {
		t.Fatal(err)
	}
	var denied deniedError
	if raw, err := execAccountTool(t, catalog, chainLendingPositionTool, `{}`); !errors.As(err, &denied) || denied.code != "account_changed" {
		t.Fatalf("read after a wallet change = %s, %v", raw, err)
	}
}
