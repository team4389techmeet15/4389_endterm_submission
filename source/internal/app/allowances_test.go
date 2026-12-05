package app

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/decode"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/walletbridge"

	"github.com/ethereum/go-ethereum/common/hexutil"
)

// approvalAt is one Approval log of the fake node: owner accountOwner, at block.
type approvalAt struct {
	block   uint64
	token   core.Address
	spender core.Address
}

var extAddrHandle = regexp.MustCompile(`^\[EXT_ADDR_[1-9][0-9]*\]$`)

func topicWord(a core.Address) string {
	return "0x" + strings.Repeat("0", 24) + hex.EncodeToString(a[:])
}

// approvalLogs answers eth_getLogs from the given logs, within the asked window and token.
func approvalLogs(logs []approvalAt) func(*testing.T, map[string]json.RawMessage) any {
	return func(t *testing.T, filter map[string]json.RawMessage) any {
		var fromText, toText, address string
		var topics []string
		_ = json.Unmarshal(filter["fromBlock"], &fromText)
		_ = json.Unmarshal(filter["toBlock"], &toText)
		_ = json.Unmarshal(filter["address"], &address)
		_ = json.Unmarshal(filter["topics"], &topics)
		from, _ := hexutil.DecodeUint64(fromText)
		to, _ := hexutil.DecodeUint64(toText)
		if len(topics) != 2 || topics[0] != "0x"+hex.EncodeToString(registry.TopicApproval[:]) || topics[1] != topicWord(accountOwner) {
			t.Errorf("approval filter topics = %v", topics)
		}
		out := []any{}
		for _, lg := range logs {
			if lg.block < from || lg.block > to || !strings.EqualFold(lg.token.LowerHex(), address) {
				continue
			}
			out = append(out, map[string]any{
				"address": lg.token.LowerHex(), "topics": []string{topics[0], topics[1], topicWord(lg.spender)},
				"data": "0x" + strings.Repeat("0", 63) + "1", "blockNumber": hexutil.EncodeUint64(lg.block),
				"transactionHash": "0x" + strings.Repeat("ab", 32), "transactionIndex": "0x0",
				"blockHash": "0x" + strings.Repeat("cd", 32), "logIndex": "0x0", "removed": false,
			})
		}
		return out
	}
}

func anvilToken(t *testing.T, symbol string) registry.Token {
	t.Helper()
	reg, err := registry.Load(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	tok, ok := reg.BySymbol(symbol)
	if !ok {
		t.Fatalf("no %s on 31337", symbol)
	}
	return tok
}

// filterRanges returns the block range of each eth_getLogs filter since mark.
func filterRanges(t *testing.T, w *accountWorld, mark int) [][2]uint64 {
	t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	var out [][2]uint64
	for _, f := range w.filters[mark:] {
		var fromText, toText string
		_ = json.Unmarshal(f["fromBlock"], &fromText)
		_ = json.Unmarshal(f["toBlock"], &toText)
		from, _ := hexutil.DecodeUint64(fromText)
		to, _ := hexutil.DecodeUint64(toText)
		out = append(out, [2]uint64{from, to})
	}
	return out
}

func (w *accountWorld) filterCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.filters)
}

func listAllowances(t *testing.T, h *testHarness) ListAllowancesResponse {
	t.Helper()
	out, err := h.api.ListAllowances(core.WithRef(t.Context(), "allowances"), ListAllowancesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func tokenView(t *testing.T, out ListAllowancesResponse, symbol string) allowanceTokenView {
	t.Helper()
	for _, tv := range out.Tokens {
		if tv.Token == symbol {
			return tv
		}
	}
	t.Fatalf("no %s in %+v", symbol, out.Tokens)
	return allowanceTokenView{}
}

func TestScanResumesFromCursor(t *testing.T) {
	h := newTestHarness(t)
	w := &accountWorld{head: makeFreshTestHeaderJSON(t, 100_000, uint64(h.clock().Unix())-5)}
	serveAccountWorld(t, h, w)

	listAllowances(t, h)
	first := filterRanges(t, w, 0)
	// Eight listed tokens, five windows each, newest first.
	if len(first) != 8*int(approvalScanWindows) {
		t.Fatalf("first read made %d log calls", len(first))
	}
	for _, r := range first {
		if r[0] < 50_001 || r[1] > 100_000 || r[1]-r[0]+1 > approvalScanWindow {
			t.Fatalf("first read window %v", r)
		}
	}
	mark := w.filterCount()
	out := listAllowances(t, h)
	second := filterRanges(t, w, mark)
	if len(second) == 0 {
		t.Fatal("the second read scanned nothing")
	}
	for _, r := range second {
		if r[1] >= 50_001 || r[0] < 1 {
			t.Fatalf("second read window %v is not below the saved from_block 50001", r)
		}
	}
	if tv := tokenView(t, out, "USDC"); !tv.Incomplete || tv.ScannedFromBlock != 1 {
		t.Fatalf("USDC after two reads = %+v", tv)
	}

	// New blocks come first, then the last older block.
	w.mu.Lock()
	w.head = makeFreshTestHeaderJSON(t, 105_000, uint64(h.clock().Unix())-5)
	w.mu.Unlock()
	mark = w.filterCount()
	out = listAllowances(t, h)
	third := filterRanges(t, w, mark)
	if len(third) != 2*8 || third[0] != [2]uint64{100_001, 105_000} || third[1] != [2]uint64{0, 0} {
		t.Fatalf("third read windows = %v", third)
	}
	if tv := tokenView(t, out, "USDC"); tv.Incomplete || tv.ScannedFromBlock != 0 || tv.CheckedToBlock != 105_000 {
		t.Fatalf("USDC after reaching block 0 = %+v", tv)
	}

	// After a gap longer than one read, a complete scan keeps its range and fills the gap
	// from below, one read's worth at a time, instead of starting again at the head.
	w.mu.Lock()
	w.head = makeFreshTestHeaderJSON(t, 165_000, uint64(h.clock().Unix())-5)
	w.mu.Unlock()
	mark = w.filterCount()
	out = listAllowances(t, h)
	fourth := filterRanges(t, w, mark)
	for _, r := range fourth {
		if r[0] < 105_001 || r[1] > 155_000 {
			t.Fatalf("gap read window %v is not just above the complete range", r)
		}
	}
	if tv := tokenView(t, out, "USDC"); !tv.Incomplete || tv.ScannedFromBlock != 0 || tv.CheckedToBlock != 155_000 {
		t.Fatalf("USDC after part of the gap = %+v", tv)
	}
	mark = w.filterCount()
	out = listAllowances(t, h)
	if fifth := filterRanges(t, w, mark); len(fifth) != 8 || fifth[0] != [2]uint64{155_001, 165_000} {
		t.Fatalf("last gap read windows = %v", fifth)
	}
	if tv := tokenView(t, out, "USDC"); tv.Incomplete || tv.ScannedFromBlock != 0 || tv.CheckedToBlock != 165_000 {
		t.Fatalf("USDC after the gap = %+v", tv)
	}
}

func TestListAllowancesHidesZero(t *testing.T) {
	h := newTestHarness(t)
	usdc, dai := anvilToken(t, "USDC"), anvilToken(t, "DAI")
	revoked, live, unlimited := core.Address{0xd1}, core.Address{0xd2}, core.Address{0xd3}
	p, _ := registry.LoadProtocols(core.Anvil)
	w := &accountWorld{
		head: makeFreshTestHeaderJSON(t, 9_000, uint64(h.clock().Unix())-5),
		logs: approvalLogs([]approvalAt{
			{block: 8_000, token: usdc.Address, spender: revoked},
			{block: 7_000, token: usdc.Address, spender: live},
			{block: 6_000, token: dai.Address, spender: unlimited},
		}),
		allowances: map[[2]core.Address]*big.Int{
			{usdc.Address, live}:                  unitsOf("7000000"),
			{dai.Address, unlimited}:              maxUint256,
			{usdc.Address, p.UniswapV3.Router02}:  unitsOf("1"),
			{usdc.Address, core.Address{0xee}}:    unitsOf("5"), // never approved in a log, so never read
			{dai.Address, core.Address{0xd1, 1}}:  unitsOf("5"),
			{usdc.Address, core.Address{0xd1, 2}}: unitsOf("5"),
		},
	}
	serveAccountWorld(t, h, w)
	out := listAllowances(t, h)
	type row struct {
		token, spender, name, amount string
		unlimited, incomplete        bool
	}
	var got []row
	for _, a := range out.Allowances {
		got = append(got, row{a.Token, a.Spender, a.SpenderName, a.Amount, a.Unlimited, a.Incomplete})
	}
	want := []row{
		{"USDC", p.UniswapV3.Router02.Checksum(), "Uniswap v3", "0.000001", false, false},
		{"USDC", live.Checksum(), "", "7", false, false},
		{"DAI", unlimited.Checksum(), "", "115792089237316195423570985008687907853269984665640564039457.584007913129639935", true, false},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("rows = %+v\nwant %+v", got, want)
	}
	if out.CheckedAtBlock != 9_000 || out.Account != accountOwner.Checksum() || out.ChainID != core.Anvil {
		t.Fatalf("response = %+v", out)
	}
}

func TestIncompleteUntilFirstActivity(t *testing.T) {
	h := newTestHarness(t)
	usdc := anvilToken(t, "USDC")
	deployed := map[core.Address]uint64{}
	reg, _ := registry.Load(core.Anvil)
	for _, tok := range reg.Tokens() {
		if !tok.IsNative() {
			deployed[tok.Address] = 120_000
		}
	}
	w := &accountWorld{head: makeFreshTestHeaderJSON(t, 200_000, uint64(h.clock().Unix())-5), deployedAt: deployed,
		logs:       approvalLogs([]approvalAt{{block: 130_000, token: usdc.Address, spender: core.Address{0xd2}}}),
		allowances: map[[2]core.Address]*big.Int{{usdc.Address, core.Address{0xd2}}: unitsOf("1")},
	}
	serveAccountWorld(t, h, w)
	out := listAllowances(t, h)
	if tv := tokenView(t, out, "USDC"); !tv.Incomplete || tv.ScannedFromBlock != 150_001 || len(out.Allowances) != 0 {
		t.Fatalf("first read: USDC = %+v, rows = %+v", tv, out.Allowances)
	}
	// The second read reaches block 100001. The token has no code at block 100000, so no
	// earlier log can exist, and the scan is complete.
	out = listAllowances(t, h)
	if tv := tokenView(t, out, "USDC"); tv.Incomplete || tv.ScannedFromBlock != 0 ||
		len(out.Allowances) != 1 || out.Allowances[0].Incomplete || out.Allowances[0].Amount != "0.000001" {
		t.Fatalf("second read: USDC = %+v, rows = %+v", tv, out.Allowances)
	}
	mark := w.filterCount()
	listAllowances(t, h)
	if n := w.filterCount() - mark; n != 0 {
		t.Fatalf("a complete scan at the same head made %d log calls", n)
	}
}

func TestUnknownSpenderIsExternalHandleForModel(t *testing.T) {
	h := newTestHarness(t)
	usdc := anvilToken(t, "USDC")
	stranger := core.Address{0x5a, 0x77, 19: 0x01}
	w := &accountWorld{
		head:       makeFreshTestHeaderJSON(t, 9_000, uint64(h.clock().Unix())-5),
		logs:       approvalLogs([]approvalAt{{block: 8_000, token: usdc.Address, spender: stranger}}),
		allowances: map[[2]core.Address]*big.Int{{usdc.Address, stranger}: unitsOf("7000000")},
	}
	for _, hosted := range []bool{false, true} {
		scope, catalog := accountReadScopeIn(t, h, w, "which usdc approvals have i given?")
		scope.out = newResultBuilder(testMode(hosted), scope.privacy, scope.seq)
		raw, err := execAccountTool(t, catalog, chainAllowancesTool, `{}`)
		if err != nil {
			t.Fatal(err)
		}
		var got allowancesView
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		if len(got.Allowances) != 1 || fortyHex.MatchString(string(raw)) {
			t.Fatalf("hosted %v: allowances = %s", hosted, raw)
		}
		handle, rest, _ := strings.Cut(got.Allowances[0], ": ")
		if hosted {
			// A masked model sees only the amount reference and asset symbol (no balance digits).
			sym, exact := hostedAmount(t, scope, rest)
			if sym != "USDC" || exact != "7 USDC" {
				t.Fatalf("hosted allowance row = %q, behind it %q", got.Allowances[0], exact)
			}
			rest = "7 USDC"
		}
		ref, ok := scope.privacy.LookupExternalHandle(handle)
		if !extAddrHandle.MatchString(handle) || rest != "7 USDC" || !ok {
			t.Fatalf("hosted %v: allowance row = %q", hosted, got.Allowances[0])
		}
		if entry, err := scope.privacy.ResolveExternal(ref); err != nil || !strings.EqualFold(entry.CanonicalValue, stranger.Hex()) {
			t.Fatalf("hosted %v: %s stands for %+v, %v", hosted, handle, entry, err)
		}
	}
}

func TestPinnedSpendersAreNamed(t *testing.T) {
	p, _ := registry.LoadProtocols(core.Anvil)
	reg, _ := registry.Load(core.Anvil)
	weth := anvilToken(t, "WETH")
	manager := registry.FrameworkAddress("DelegationManager")
	for spender, want := range map[core.Address]string{
		p.Aave.Pool:        "Aave v3",
		p.Lido.WstETH:      "Lido wstETH",
		manager:            "DelegationManager",
		weth.Address:       "WETH token contract",
		core.Address{0x77}: "",
	} {
		if got := spenderName(p, reg, spender); got != want {
			t.Errorf("spenderName(%s) = %q, want %q", spender, got, want)
		}
	}
}

// revokeChain answers the reads of one revoke review at block 7 with nonce 4: the token's
// code and decimals.
type revokeChain struct{ decimals uint8 }

func (c revokeChain) Call(ctx context.Context, method string, args ...any) (json.RawMessage, error) {
	switch method {
	case "eth_getCode":
		return json.RawMessage(`"0x6080"`), nil
	case "eth_call":
		return json.Marshal("0x" + strings.Repeat("0", 62) + hex.EncodeToString([]byte{c.decimals}))
	}
	return grantChain{}.Call(ctx, method, args...)
}

// revokeSim simulates a revoke as one approval of zero by the sender.
type revokeSim struct{ token, spender core.Address }

func (s revokeSim) SimulateCalls(_ context.Context, req sim.CallsRequest) (sim.CallsResult, error) {
	fee := sim.FeeQuote{GasLimit: 50_000, MaxFee: big.NewInt(2_000_000_000), PriorityFee: big.NewInt(1_000_000_000)}
	return sim.CallsResult{Mode: sim.ModeAnvilFork, BlockNumber: req.Head.Number, BlockHash: req.Head.Hash,
		Fees: []sim.FeeQuote{fee}, GasLimits: []uint64{50_000},
		Approvals: []sim.ApprovalEvent{{Token: s.token, Owner: req.From, Spender: s.spender, Amount: new(big.Int)}}}, nil
}

// signCallBridge records sign_call requests and binds each operation.
type signCallBridge struct {
	stubActionBridge
	mu    sync.Mutex
	signs []walletbridge.SignCallRequest
}

func (b *signCallBridge) StartSignCall(ctx context.Context, _ string, req walletbridge.SignCallRequest) (walletbridge.Operation, error) {
	b.mu.Lock()
	b.signs = append(b.signs, req)
	b.mu.Unlock()
	op := walletbridge.Operation{OperationID: "op-revoke-allowance", Kind: walletbridge.KindSignCall}
	return op, req.BeforeOpen(ctx, op)
}

var allowanceStranger = core.Address{0x5a, 0x77, 19: 0x01}

// revokeFixture lists one USDC allowance of allowanceStranger for a bridge wallet, and
// gives the revoke a chain for typed calls that answers from fakes.
func revokeFixture(t *testing.T) (*testHarness, *signCallBridge, registry.Token) {
	t.Helper()
	h := newTestHarness(t)
	usdc := anvilToken(t, "USDC")
	serveAccountWorld(t, h, &accountWorld{
		head:       makeFreshTestHeaderJSON(t, 9_000, uint64(h.clock().Unix())-5),
		logs:       approvalLogs([]approvalAt{{block: 8_000, token: usdc.Address, spender: allowanceStranger}}),
		allowances: map[[2]core.Address]*big.Int{{usdc.Address, allowanceStranger}: unitsOf("7000000")},
	})
	setBridgeWallet(t, h, accountOwner, core.Anvil)
	reg, _ := registry.Load(core.Anvil)
	protocols, _ := registry.LoadProtocols(core.Anvil)
	reader, err := read.NewReader(revokeChain{decimals: usdc.Decimals}, core.Anvil, read.ProfileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	h.api.callChain = func(context.Context, core.ChainID, core.Address) (*execution.Coordinator, func(), error) {
		return &execution.Coordinator{Reader: reader, Registry: reg, Calls: h.api.executionStore,
			CallSimulator: revokeSim{token: usdc.Address, spender: allowanceStranger}, Protocols: protocols}, func() {}, nil
	}
	bridge := &signCallBridge{}
	h.api.actionBridge = bridge
	return h, bridge, usdc
}

func TestRevokeAllowanceBuildsZeroApproval(t *testing.T) {
	h, bridge, usdc := revokeFixture(t)
	req := RevokeAllowanceRequest{Token: usdc.Address.Checksum(), Spender: allowanceStranger.Checksum()}
	if _, err := h.api.RevokeAllowance(t.Context(), req); apiCode(err) != "allowance_not_listed" {
		t.Fatalf("revoke before any list: %v", err)
	}
	if out := listAllowances(t, h); len(out.Allowances) != 1 || out.Allowances[0].RevokePending {
		t.Fatalf("allowances = %+v", out.Allowances)
	}

	h.prompter.confirmAllow = false
	if _, err := h.api.RevokeAllowance(t.Context(), req); apiCode(err) != "approval_declined" {
		t.Fatalf("revoke with a declined dialog: %v", err)
	}
	if len(bridge.signs) != 0 {
		t.Fatal("a declined dialog opened the wallet")
	}
	if actions, err := h.api.executionStore.ListCallActions(t.Context()); err != nil || len(actions) != 0 {
		t.Fatalf("a declined dialog stored call actions: %d, %v", len(actions), err)
	}
	if msg := h.prompter.lastConfirm().Message; !strings.Contains(msg, "USDC") || !strings.Contains(msg, usdc.Address.Checksum()) ||
		!strings.Contains(msg, allowanceStranger.Checksum()) {
		t.Fatalf("the dialog does not name the token and the spender: %q", msg)
	}

	h.prompter.confirmAllow = true
	out, err := h.api.RevokeAllowance(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if len(bridge.signs) != 1 {
		t.Fatalf("opened %d sign_call operations", len(bridge.signs))
	}
	sign := bridge.signs[0]
	protocols, _ := registry.LoadProtocols(core.Anvil)
	reg, _ := registry.Load(core.Anvil)
	call, err := decode.DecodeCall(chain.Payload{ChainID: core.Anvil, From: accountOwner, To: usdc.Address, Value: core.ZeroUnits(), Data: sign.Data},
		decode.NewTargets(protocols, reg))
	if err != nil || call.Kind != decode.KindERC20Approve || !call.Amount.IsZero() || call.Spender != allowanceStranger || call.Target != usdc.Address ||
		sign.From != accountOwner.Checksum() || sign.To != usdc.Address.Checksum() || !sign.ValueWei.IsZero() || sign.GasLimit != 50_000 {
		t.Fatalf("sign_call request = %+v, decoded %+v, %v", sign, call, err)
	}
	action, err := h.api.executionStore.GetCallAction(t.Context(), out.ActionID)
	if err != nil || action.Kind != execution.CallRevokeAllowance || action.OperationID != "op-revoke-allowance" ||
		out.Operation.OperationID != "op-revoke-allowance" || out.Operation.Kind != string(walletbridge.KindSignCall) {
		t.Fatalf("revoke = %+v, action %+v, %v", out, action, err)
	}
	if _, err := h.api.RevokeAllowance(t.Context(), req); apiCode(err) != "allowance_revoking" {
		t.Fatalf("a second revoke while one is pending: %v", err)
	}
	if out := listAllowances(t, h); len(out.Allowances) != 1 || !out.Allowances[0].RevokePending || out.Allowances[0].RevokeActionID != action.ID {
		t.Fatalf("allowances after the revoke = %+v", out.Allowances)
	}
}

func TestRevokeAllowanceRefusesUnlistedToken(t *testing.T) {
	h, bridge, _ := revokeFixture(t)
	listAllowances(t, h)
	for token, code := range map[string]string{
		"0x89205A3A3b2A69De6Dbf7f01ED13B2108B2c43e7": "token_not_listed",
		"0x0000000000000000000000000000000000000000": "token_not_listed",
		"0x89205a3a3b2a69de6dbf7f01ED13B2108B2c43e7": "invalid_params",
		"USDC": "invalid_params",
	} {
		if _, err := h.api.RevokeAllowance(t.Context(), RevokeAllowanceRequest{Token: token, Spender: allowanceStranger.Checksum()}); apiCode(err) != code {
			t.Errorf("token %s: %v, want %s", token, err, code)
		}
	}
	if len(bridge.signs) != 0 || len(h.prompter.confirmReqs) != 0 {
		t.Fatalf("a refused token reached the dialog or the wallet: %d, %d", len(h.prompter.confirmReqs), len(bridge.signs))
	}
}

func TestRevokeAllowanceRefusesUnknownSpender(t *testing.T) {
	h, bridge, usdc := revokeFixture(t)
	listAllowances(t, h)
	dai := anvilToken(t, "DAI")
	for name, req := range map[string]RevokeAllowanceRequest{
		"never listed":       {Token: usdc.Address.Checksum(), Spender: (core.Address{0x66}).Checksum()},
		"listed for another": {Token: dai.Address.Checksum(), Spender: allowanceStranger.Checksum()},
		"malformed spender":  {Token: usdc.Address.Checksum(), Spender: "0x1234"},
	} {
		want := "allowance_not_listed"
		if name == "malformed spender" {
			want = "invalid_params"
		}
		if _, err := h.api.RevokeAllowance(t.Context(), req); apiCode(err) != want {
			t.Errorf("%s: %v, want %s", name, err, want)
		}
	}
	// A listed spender of another account is unknown for this one.
	setBridgeWallet(t, h, core.Address{0x99}, core.Anvil)
	if _, err := h.api.RevokeAllowance(t.Context(), RevokeAllowanceRequest{Token: usdc.Address.Checksum(), Spender: allowanceStranger.Checksum()}); apiCode(err) != "allowance_not_listed" {
		t.Fatalf("another account: %v", err)
	}
	if len(bridge.signs) != 0 || len(h.prompter.confirmReqs) != 0 {
		t.Fatalf("an unknown spender reached the dialog or the wallet: %d, %d", len(h.prompter.confirmReqs), len(bridge.signs))
	}
}
