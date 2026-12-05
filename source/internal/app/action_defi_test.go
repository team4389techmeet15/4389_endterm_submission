package app

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"strings"
	"sync"
	"testing"

	"accesslayer/internal/chain/quote"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/flash"
	"accesslayer/internal/privacy/screen"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/turn"
	"accesslayer/internal/walletbridge"
)

// defiChain answers eth_call by the selector of the call: tokensPerStEth, getUserAccountData,
// Aave reserve/collateral/oracle reads, and decimals() from the token list; anything else
// falls back to revokeChain.
type defiChain struct {
	reg        registry.Registry
	rate       *big.Int           // tokensPerStEth, 18 decimals
	account    [6]*big.Int        // getUserAccountData words
	getAccount func() [6]*big.Int // optional dynamic account override for approval rechecks
	// aaveReserveLT overrides the reserve liquidation threshold in bps (default 8250).
	aaveReserveLT uint64
	// aaveNonCollateral clears the user's usingAsCollateral bit for the reserve.
	aaveNonCollateral bool
	// aavePrices maps lowercase token address -> 8-decimal Aave oracle USD price.
	aavePrices map[string]*big.Int
	// code answers eth_getCode by lower-case address; other addresses have code 0x6080.
	code map[string][]byte
	// chainHex answers eth_chainId when set, for a chain other than the Anvil default.
	chainHex string
	// feed answers the pinned ETH/USD feed's reads; when nil, a current feed answers them
	// unless noFeed is set, as on a chain whose pinned feed works.
	feed   *testFeed
	noFeed bool
}

// defiHeadTime is the time of the fake chain's head block (grantChain).
const defiHeadTime = 1_700_000_000

// currentDefiFeed is the Anvil ETH/USD feed answering ten minutes before the fake head.
func currentDefiFeed() *testFeed {
	p, err := registry.LoadProtocols(core.Anvil)
	if err != nil || p.ETHUSD == nil {
		return nil
	}
	return &testFeed{addr: p.ETHUSD.Address, decimals: 8, description: "ETH / USD",
		round: [5]*big.Int{big.NewInt(77), feedAnswer, big.NewInt(defiHeadTime - 600), big.NewInt(defiHeadTime - 600), big.NewInt(77)}}
}

// The fake pool's PoolAddressesProvider and oracle, and the oracle's prices in whole US
// dollars (base currency with 8 decimals, as on the mainnet copy).
var (
	fakeAaveProvider = core.Address{0xaa, 0x01}
	fakeAaveOracle   = core.Address{0xaa, 0x02}
	fakeAaveLT       = map[string]int64{"WETH": 8300} // reserve liquidation thresholds in bps; others 8250
	fakeAaveUSD      = map[string]int64{"USDC": 1, "USDT": 1, "DAI": 1, "WETH": 3000, "WBTC": 60000, "wstETH": 3500, "rETH": 3300}
)

func hexWord(n *big.Int) string {
	if n == nil {
		n = new(big.Int)
	}
	return hex.EncodeToString(n.FillBytes(make([]byte, 32)))
}

func (c defiChain) Call(ctx context.Context, method string, args ...any) (json.RawMessage, error) {
	if method == "eth_chainId" && c.chainHex != "" {
		return json.Marshal(c.chainHex)
	}
	if method == "eth_getCode" && len(args) > 0 && c.code != nil {
		if addr, ok := args[0].(string); ok {
			if code, ok := c.code[strings.ToLower(addr)]; ok {
				return json.Marshal("0x" + hex.EncodeToString(code))
			}
		}
	}
	if method == "eth_call" && len(args) > 0 {
		raw, _ := json.Marshal(args[0])
		var call struct{ To, Data string }
		_ = json.Unmarshal(raw, &call)
		feed := c.feed
		if feed == nil && !c.noFeed {
			feed = currentDefiFeed()
		}
		if feed != nil && strings.EqualFold(call.To, feed.addr.Checksum()) {
			if out, ok := feed.answer(call.Data); ok {
				return json.Marshal(out)
			}
		}
		switch {
		case strings.HasPrefix(call.Data, "0x9576a0c8"):
			return json.Marshal("0x" + hexWord(c.rate))
		case strings.HasPrefix(call.Data, "0xbf92857c"):
			acc := c.account
			if c.getAccount != nil {
				acc = c.getAccount()
			}
			out := "0x"
			for _, w := range acc {
				out += hexWord(w)
			}
			return json.Marshal(out)
		case strings.HasPrefix(call.Data, "0x35ea6a75"): // getReserveData(address)
			lt := c.aaveReserveLT
			if lt == 0 && len(call.Data) == 2+8+64 {
				if addr, err := core.ParseAddress("0x" + call.Data[2+8+24:]); err == nil {
					if tok, ok := c.reg.ByAddress(addr); ok && fakeAaveLT[tok.Symbol] != 0 {
						lt = uint64(fakeAaveLT[tok.Symbol])
					}
				}
			}
			if lt == 0 {
				lt = 8250
			}
			cfg := new(big.Int).Or(new(big.Int).Lsh(big.NewInt(int64(lt)), 16), big.NewInt(7000)) // LTV 70% in bits 0-15
			words := make([]*big.Int, 15)
			words[0] = cfg
			words[7] = big.NewInt(1) // reserveID = 1
			words[8] = big.NewInt(0xaa01)
			out := "0x"
			for _, w := range words {
				out += hexWord(w)
			}
			return json.Marshal(out)
		case strings.HasPrefix(call.Data, "0x4417a583"): // getUserConfiguration(address)
			if c.aaveNonCollateral {
				return json.Marshal("0x" + hexWord(big.NewInt(0)))
			}
			// bit (2*1 + 1) = bit 3: usingAsCollateral for reserveID 1
			return json.Marshal("0x" + hexWord(new(big.Int).Lsh(big.NewInt(1), 3)))
		case strings.HasPrefix(call.Data, "0xeddf1b79"): // getUserEMode(address)
			return json.Marshal("0x" + hexWord(big.NewInt(0)))
		case strings.HasPrefix(call.Data, "0x0542975c"): // pool.ADDRESSES_PROVIDER()
			return json.Marshal("0x" + hexWord(new(big.Int).SetBytes(fakeAaveProvider[:])))
		case strings.HasPrefix(call.Data, "0xfca513a8"): // provider.getPriceOracle()
			return json.Marshal("0x" + hexWord(new(big.Int).SetBytes(fakeAaveOracle[:])))
		case strings.HasPrefix(call.Data, "0xb3596f07") && len(call.Data) == 2+8+64: // oracle.getAssetPrice(asset)
			price := big.NewInt(1e8) // default $1.00
			assetHex := "0x" + strings.ToLower(call.Data[2+8+24:])
			if p, ok := c.aavePrices[assetHex]; ok {
				price = p
			} else if addr, err := core.ParseAddress(assetHex); err == nil {
				if tok, ok := c.reg.ByAddress(addr); ok && fakeAaveUSD[tok.Symbol] != 0 {
					price = new(big.Int).Mul(big.NewInt(fakeAaveUSD[tok.Symbol]), big.NewInt(1e8))
				}
			}
			return json.Marshal("0x" + hexWord(price))
		case strings.HasPrefix(call.Data, "0x313ce567"):
			if addr, err := core.ParseAddress(call.To); err == nil {
				if tok, ok := c.reg.ByAddress(addr); ok {
					return json.Marshal("0x" + hexWord(big.NewInt(int64(tok.Decimals))))
				}
			}
		}
	}
	return revokeChain{decimals: 18}.Call(ctx, method, args...)
}

// effectSim answers every simulation with the effects that fn sets, one fee per call, and
// every allowance read after the calls at zero.
type effectSim struct {
	fn func(req sim.CallsRequest, res *sim.CallsResult)
}

func (s effectSim) SimulateCalls(_ context.Context, req sim.CallsRequest) (sim.CallsResult, error) {
	res := sim.CallsResult{Mode: sim.ModeAnvilFork, BlockNumber: req.Head.Number, BlockHash: req.Head.Hash,
		TokenDelta: map[core.Address]map[core.Address]*big.Int{req.From: {}}, NativeDelta: map[core.Address]*big.Int{}}
	for range req.Calls {
		res.Fees = append(res.Fees, sim.FeeQuote{GasLimit: 60_000, MaxFee: big.NewInt(2_000_000_000), PriorityFee: big.NewInt(1_000_000_000)})
		res.GasLimits = append(res.GasLimits, 60_000)
	}
	for range req.Allowances {
		res.AllowancesAfter = append(res.AllowancesAfter, new(big.Int))
	}
	s.fn(req, &res)
	return res, nil
}

// batchBridge is signCallBridge that also records send_calls batches.
type batchBridge struct {
	signCallBridge
	bmu     sync.Mutex
	batches []walletbridge.SendCallsRequest
}

func (b *batchBridge) StartSendCalls(ctx context.Context, _ string, req walletbridge.SendCallsRequest) (walletbridge.Operation, error) {
	b.bmu.Lock()
	b.batches = append(b.batches, req)
	b.bmu.Unlock()
	op := walletbridge.Operation{OperationID: "op-batch", Kind: walletbridge.KindSendCalls}
	return op, req.BeforeOpen(ctx, op)
}

func defiHarness(t *testing.T, chain defiChain, fn func(registry.Protocols, sim.CallsRequest, *sim.CallsResult)) (*testHarness, string, *batchBridge) {
	t.Helper()
	h, conv := newPaymentHarness(t)
	protocols, _ := registry.LoadProtocols(core.Anvil)
	if protocols.Lido == nil || protocols.Aave == nil {
		t.Fatal("the Anvil protocol list pins no Lido or Aave")
	}
	return h, conv, defiChainOn(t, h, core.Anvil, chain, fn)
}

// defiChainOn gives h a typed-call chain on chainID that answers from chain and fn, and a
// bridge that records wallet requests.
func defiChainOn(t *testing.T, h *testHarness, chainID core.ChainID, chain defiChain, fn func(registry.Protocols, sim.CallsRequest, *sim.CallsResult)) *batchBridge {
	t.Helper()
	reg, _ := registry.Load(chainID)
	protocols, _ := registry.LoadProtocols(chainID)
	chain.reg = reg
	reader, err := read.NewReader(chain, chainID, read.ProfileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	simulator := effectSim{fn: func(req sim.CallsRequest, res *sim.CallsResult) { fn(protocols, req, res) }}
	h.api.callChain = func(context.Context, core.ChainID, core.Address) (*execution.Coordinator, func(), error) {
		return &execution.Coordinator{Reader: reader, Registry: reg, Calls: h.api.executionStore,
			CallSimulator: simulator, Protocols: protocols}, func() {}, nil
	}
	bridge := &batchBridge{}
	h.api.actionBridge = bridge
	return bridge
}

func e18(n int64) *big.Int { return new(big.Int).Mul(big.NewInt(n), wei18) }

// Every Lido action reaches the wallet through a call draft: a stake as one call, a wrap as
// the exact approval and the wrap in one batch, and an unwrap as one call.
func TestLidoDraftsReachTheWallet(t *testing.T) {
	rate := new(big.Int).Div(new(big.Int).Mul(wei18, big.NewInt(85)), big.NewInt(100)) // 0.85 wstETH per stETH
	for _, tc := range []struct {
		args, sends, receives string
		batch                 bool
		fn                    func(p registry.Protocols, req sim.CallsRequest, res *sim.CallsResult)
	}{
		{`{"action":"lido_stake","amount":"1"}`, "1 ETH", "1 stETH", false, func(p registry.Protocols, req sim.CallsRequest, res *sim.CallsResult) {
			res.TokenDelta[req.From][p.Lido.StETH] = new(big.Int).Sub(e18(1), big.NewInt(1))
			res.NativeDelta[req.From] = new(big.Int).Neg(e18(1))
			res.ValueMoves = []sim.ValueMove{{From: req.From, To: p.Lido.StETH, Wei: e18(1)}}
		}},
		{`{"action":"lido_wrap","amount":"2"}`, "2 stETH", "1.699999999999999999 wstETH", true, func(p registry.Protocols, req sim.CallsRequest, res *sim.CallsResult) {
			res.TokenDelta[req.From][p.Lido.StETH] = new(big.Int).Neg(e18(2))
			res.TokenDelta[req.From][p.Lido.WstETH] = new(big.Int).Div(new(big.Int).Mul(e18(2), rate), wei18)
			res.Approvals = []sim.ApprovalEvent{{Token: p.Lido.StETH, Owner: req.From, Spender: p.Lido.WstETH, Amount: e18(2)}}
		}},
		{`{"action":"lido_unwrap","amount":"0.85"}`, "0.85 wstETH", "0.999999999999999999 stETH", false, func(p registry.Protocols, req sim.CallsRequest, res *sim.CallsResult) {
			res.TokenDelta[req.From][p.Lido.WstETH] = new(big.Int).Neg(new(big.Int).Div(e18(85), big.NewInt(100)))
			res.TokenDelta[req.From][p.Lido.StETH] = e18(1)
		}},
	} {
		h, conv, bridge := defiHarness(t, defiChain{rate: rate}, tc.fn)
		res, state := draftActionTurn(t, h, conv, tc.args)
		var out callSimulationView
		if err := json.Unmarshal(res.Data, &out); err != nil || res.Status != turn.StatusOK || state != "proposed" || !out.Saved ||
			len(out.Sends) != 1 || out.Sends[0] != tc.sends || out.Receives[0] != tc.receives {
			t.Fatalf("%s: result %+v (%s), turn %s", tc.args, res, res.Data, state)
		}
		list, err := h.api.ListPayments(t.Context(), ListPaymentsRequest{ConversationID: conv})
		if err != nil || len(list.Proposals) != 1 || list.Proposals[0].Call == nil {
			t.Fatalf("%s: drafts %+v, %v", tc.args, list.Proposals, err)
		}
		if _, err := h.api.ApproveDraft(t.Context(), ApproveDraftRequest{ID: list.Proposals[0].ID}); err != nil {
			t.Fatalf("%s: approve: %v", tc.args, err)
		}
		if tc.batch != (len(bridge.batches) == 1) || tc.batch == (len(bridge.signs) == 1) {
			t.Fatalf("%s: %d batches, %d single calls", tc.args, len(bridge.batches), len(bridge.signs))
		}
		if tc.batch && (len(bridge.batches[0].Calls) != 2 || bridge.batches[0].Calls[0].Call.Kind != "erc20_approve" || bridge.batches[0].Calls[1].Call.Kind != "wsteth_wrap") {
			t.Fatalf("%s: batch %+v", tc.args, bridge.batches[0].Calls)
		}
	}
}

// aaveAccount is getUserAccountData with collateral and debt in base units (USD, 8 decimals)
// and an 82.5% liquidation threshold, the fake's default for every reserve.
func aaveAccount(collateralUSD, debtUSD int64) [6]*big.Int {
	usd := func(n int64) *big.Int { return new(big.Int).Mul(big.NewInt(n), big.NewInt(1e8)) }
	return [6]*big.Int{usd(collateralUSD), usd(debtUSD), new(big.Int), big.NewInt(8250), big.NewInt(8000), new(big.Int)}
}

func accountOf(w [6]*big.Int) quote.Account {
	u := func(n *big.Int) core.Units { v, _ := core.UnitsFromBigInt(n); return v }
	return quote.Account{CollateralBase: u(w[0]), DebtBase: u(w[1]), AvailableBorrowsBase: u(w[2]), LiquidationThreshold: u(w[3]), LTV: u(w[4]), HealthFactor: u(w[5])}
}

// A borrow that would leave the health factor below 1.5 saves no draft; a smaller borrow does.
func TestAaveBorrowNeedsAHealthyAccount(t *testing.T) {
	reg, _ := registry.Load(core.Anvil)
	usdc, _ := reg.BySymbol("USDC")
	for _, tc := range []struct{ amount, code string }{{"900", "health_factor_low"}, {"100", ""}} {
		h, conv, _ := defiHarness(t, defiChain{account: aaveAccount(1000, 0)}, func(_ registry.Protocols, req sim.CallsRequest, res *sim.CallsResult) {
			res.TokenDelta[req.From][usdc.Address] = new(big.Int).Mul(big.NewInt(100), big.NewInt(1e6))
		})
		res, state := draftActionTurn(t, h, conv, `{"action":"aave_borrow","asset":"USDC","amount":"`+tc.amount+`"}`)
		if tc.code != "" {
			if res.Code != tc.code || state == "proposed" || tableRows(t, h.store, "drafts") != 0 {
				t.Fatalf("borrow %s: result %+v (%s), turn %s", tc.amount, res, res.Data, state)
			}
			continue
		}
		if res.Status != turn.StatusOK || state != "proposed" {
			t.Fatalf("borrow %s: result %+v (%s), turn %s", tc.amount, res, res.Data, state)
		}
	}
	got := formatRatio(borrowHealth(accountOf(aaveAccount(1000, 0)), new(big.Int).Mul(big.NewInt(900), big.NewInt(1e6)), 6, big.NewInt(1e8)))
	if got != "0.91" {
		t.Fatalf("health after a 900 USDC borrow on 1000 USD collateral = %s, want 0.91", got)
	}
}

// A repay is the exact approval and the repay, and the engine adds the revoke after it, so
// the wallet gets three calls in one batch.
func TestAaveRepayIsAnApprovalPairWithARevoke(t *testing.T) {
	reg, _ := registry.Load(core.Anvil)
	usdc, _ := reg.BySymbol("USDC")
	h, conv, bridge := defiHarness(t, defiChain{}, func(p registry.Protocols, req sim.CallsRequest, res *sim.CallsResult) {
		n := new(big.Int).Mul(big.NewInt(50), big.NewInt(1e6))
		res.TokenDelta[req.From][usdc.Address] = new(big.Int).Neg(n)
		res.TokenDelta[req.From][p.Aave.Reserves["USDC"].VariableDebtToken] = new(big.Int).Neg(n)
		res.Approvals = []sim.ApprovalEvent{{Token: usdc.Address, Owner: req.From, Spender: p.Aave.Pool, Amount: n}}
	})
	res, state := draftActionTurn(t, h, conv, `{"action":"aave_repay","asset":"USDC","amount":"50"}`)
	var out callSimulationView
	if err := json.Unmarshal(res.Data, &out); err != nil || state != "proposed" || out.Calls != 3 {
		t.Fatalf("repay: result %+v (%s), turn %s", res, res.Data, state)
	}
	list, _ := h.api.ListPayments(t.Context(), ListPaymentsRequest{ConversationID: conv})
	if _, err := h.api.ApproveDraft(t.Context(), ApproveDraftRequest{ID: list.Proposals[0].ID}); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if len(bridge.batches) != 1 || len(bridge.batches[0].Calls) != 3 || bridge.batches[0].Calls[1].Call.Kind != "aave_repay" {
		t.Fatalf("batches %+v", bridge.batches)
	}
}

// An asset outside the action's list is refused before any call is built.
func TestAaveRefusesAnUnlistedAsset(t *testing.T) {
	h, conv, _ := defiHarness(t, defiChain{}, func(registry.Protocols, sim.CallsRequest, *sim.CallsResult) {})
	res, _ := draftActionTurn(t, h, conv, `{"action":"aave_supply","asset":"LINK","amount":"1"}`)
	if res.Code != "unsupported_asset" && res.Code != "invalid_arguments" {
		t.Fatalf("result %+v (%s)", res, res.Data)
	}
}

// flash_deploy_receiver drafts the deployment of the user's receiver when none is deployed,
// and its draft passes only when the simulation shows the receiver answering owner() with the
// user. A receiver already deployed is refused before any simulation.
func TestFlashDeployReceiverDraftNeedsTheReceiverCode(t *testing.T) {
	newFlashTurn := func(t *testing.T, code []byte, views [][]byte) (turn.Result, string, *testHarness) {
		h := newTestHarness(t)
		rpcSrv, _ := newFakeBalanceRPC(t, core.Sepolia)
		setupHarnessCleanupRuntime(t, h, core.Sepolia, false, rpcSrv.URL)
		conv := newConversation(t, h)
		ws, err := h.store.GetWalletState(t.Context())
		if err != nil || ws == nil {
			t.Fatalf("wallet %v %v", ws, err)
		}
		receiver, err := flash.Create2Address(ws.Address, flash.CreationCode())
		if err != nil {
			t.Fatal(err)
		}
		chain := defiChain{chainHex: "0xaa36a7", code: map[string][]byte{strings.ToLower(receiver.LowerHex()): code}}
		defiChainOn(t, h, core.Sepolia, chain, func(_ registry.Protocols, req sim.CallsRequest, res *sim.CallsResult) {
			if len(req.Views) == 1 {
				res.ViewsAfter = views
			}
		})
		res, state := draftActionTurn(t, h, conv, `{"action":"flash_deploy_receiver"}`)
		return res, state, h
	}
	ownerWord := func(h *testHarness) []byte {
		ws, _ := h.store.GetWalletState(context.Background())
		w := make([]byte, 32)
		copy(w[12:], ws.Address[:])
		return w
	}
	// The simulation shows the receiver answering owner() with the user.
	res, state, h := newFlashTurn(t, []byte{}, nil)
	if res.Code != "unexpected_effects" || state == "proposed" {
		t.Fatalf("a deployment without the view: %+v (%s), turn %s", res, res.Data, state)
	}
	res, state, h = newFlashTurn(t, []byte{}, [][]byte{ownerWord(h)})
	if res.Status != turn.StatusOK || state != "proposed" || tableRows(t, h.store, "drafts") != 1 {
		t.Fatalf("deployment draft: %+v (%s), turn %s", res, res.Data, state)
	}
	ws, _ := h.store.GetWalletState(t.Context())
	res, _, _ = newFlashTurn(t, flash.ExpectedRuntime(ws.Address), nil)
	if res.Code != "already_deployed" {
		t.Fatalf("already deployed: %+v", res)
	}
}

// TOB-11: in hosted_strict, Aave health_factor_low and condition_not_met omit exact
// 2-decimal health ratios, and health_op/health_factor charges the shared probe_budget.
func TestAaveHealthErrorsMaskExactRatioAndChargeProbeBudgetInStrictMode(t *testing.T) {
	ctx := t.Context()
	acc := aaveAccount(1000, 500)
	acc[5], _ = decimalToBase("1.65", 18)

	h, conv, _ := defiHarness(t, defiChain{account: acc}, func(registry.Protocols, sim.CallsRequest, *sim.CallsResult) {})
	assets, err := allowedAssets()
	if err != nil {
		t.Fatal(err)
	}
	coord, err := thread.Open(ctx, h.store, conv, thread.Config{
		Mode:         thread.ModeHostedStrict,
		TypedAmounts: func(s string) []screen.TypedAmount { return screen.TypedAmounts(s, assets) },
	})
	if err != nil {
		t.Fatal(err)
	}
	ws, err := h.store.GetWalletState(ctx)
	if err != nil || ws == nil {
		t.Fatalf("wallet: %v %v", ws, err)
	}
	screened, err := coord.ScreenNewUserTurn(ctx, 1, "Borrow 900 USDC from Aave if health factor above 999999", thread.UserTurn{Wallet: ws.Address})
	if err != nil {
		t.Fatal(err)
	}
	s := &toolScope{
		api:      h.api,
		privacy:  coord,
		out:      newResultBuilder(thread.ModeHostedStrict, coord, 1),
		screened: screened.Text,
		seq:      1,
	}
	var amt900 string
	for _, e := range coord.Snapshot().Entries {
		if e.Kind == "amount" && strings.HasPrefix(e.CanonicalValue, "900") {
			amt900 = e.Handle
		}
	}
	if amt900 == "" {
		t.Fatalf("missing handle for 900 USDC in %q", screened.Text)
	}

	// 1. checkBorrowHealth omits health_factor_after in hosted_strict (literal 900 USDC does not consume probe_budget).
	_, err = s.action(ctx, json.RawMessage(`{"action":"aave_borrow","asset":"USDC","amount":"`+amt900+`"}`), false)
	var rec turn.RecoverableError
	if !errors.As(err, &rec) || rec.Code != "health_factor_low" {
		t.Fatalf("borrow health err = %v, want health_factor_low", err)
	}
	rawData, _ := json.Marshal(rec.Data)
	if strings.Contains(string(rawData), "health_factor_after") || strings.Contains(string(rawData), "0.58") {
		t.Fatalf("hosted_strict health_factor_low leaked exact ratio: %s", rawData)
	}

	// 2. checkAaveHealthCond omits health_factor (1.65) and consumes probe_budget on each try.
	condArgs := json.RawMessage(`{"action":"aave_borrow","asset":"USDC","amount":"` + amt900 + `","health_op":"gt","health_factor":"999999"}`)
	for i := 0; i < probeLimit; i++ {
		_, err := s.action(ctx, condArgs, false)
		var cre turn.RecoverableError
		if !errors.As(err, &cre) || cre.Code != "condition_not_met" {
			t.Fatalf("cond probe %d: err = %v, want condition_not_met", i+1, err)
		}
		d, _ := json.Marshal(cre.Data)
		if strings.Contains(string(d), "health_factor") || strings.Contains(string(d), "1.65") {
			t.Fatalf("hosted_strict condition_not_met leaked exact ratio: %s", d)
		}
	}
	_, err = s.action(ctx, condArgs, false)
	var tf toolFailure
	if !errors.As(err, &tf) || tf.code != failProbeLimit.code {
		t.Fatalf("after cap health cond err = %v, want probe_limit", err)
	}
}

// TOB-28: ApproveDraft enforces the 1.5 Aave borrow health floor even when no health_op
// condition was set on the draft, both before Confirm and right before wallet dispatch.
func TestAaveBorrowApproveRechecksMinHealthFloorWithoutCondition(t *testing.T) {
	reg, _ := registry.Load(core.Anvil)
	usdc, _ := reg.BySymbol("USDC")
	for _, dropDuringConfirm := range []bool{false, true} {
		name := "drop_before_approve"
		if dropDuringConfirm {
			name = "drop_during_confirm"
		}
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			current := aaveAccount(1000, 0) // 100 USDC borrow -> HF 8.25
			h, conv, bridge := defiHarness(t, defiChain{
				getAccount: func() [6]*big.Int {
					mu.Lock()
					defer mu.Unlock()
					return current
				},
			}, func(_ registry.Protocols, req sim.CallsRequest, res *sim.CallsResult) {
				res.TokenDelta[req.From][usdc.Address] = new(big.Int).Mul(big.NewInt(100), big.NewInt(1e6))
			})
			res, state := draftActionTurn(t, h, conv, `{"action":"aave_borrow","asset":"USDC","amount":"100"}`)
			if res.Status != turn.StatusOK || state != "proposed" {
				t.Fatalf("draft: %+v (%s), turn %s", res, res.Data, state)
			}
			list, err := h.api.ListPayments(t.Context(), ListPaymentsRequest{ConversationID: conv})
			if err != nil || len(list.Proposals) != 1 {
				t.Fatalf("list drafts: %+v %v", list.Proposals, err)
			}
			drop := func() {
				mu.Lock()
				// 140 USD collateral at 82.5% LT -> borrowing 100 USDC leaves HF 1.15 (< 1.5).
				current = aaveAccount(140, 0)
				mu.Unlock()
			}
			if dropDuringConfirm {
				h.prompter.onConfirm = func(ConfirmRequest) { drop() }
			} else {
				drop()
			}
			_, err = h.api.ApproveDraft(t.Context(), ApproveDraftRequest{ID: list.Proposals[0].ID})
			var apiErr *APIError
			if !errors.As(err, &apiErr) || apiErr.Code != "health_factor_low" {
				t.Fatalf("approve after collateral drop: err = %v, want health_factor_low", err)
			}
			if len(bridge.signs) != 0 || len(bridge.batches) != 0 {
				t.Fatalf("wallet opened despite low health factor: %d signs, %d batches", len(bridge.signs), len(bridge.batches))
			}
		})
	}
}

// A withdrawal that would leave an account with debt below the 1.5 health floor saves no
// draft, and one that passes at draft time is refused at approval when the collateral drops.
// Without debt a withdrawal is not checked. The withdrawn asset is priced by Aave's own
// oracle, so a reserve with no outside price feed, such as WBTC, is checked the same way.
func TestAaveWithdrawKeepsTheHealthFloor(t *testing.T) {
	reg, _ := registry.Load(core.Anvil)
	protocols, _ := registry.LoadProtocols(core.Anvil)
	for _, tc := range []struct {
		name, asset, amount string
		collateral, debt    int64
		avgLT               int64 // account average liquidation threshold in bps, 0 for 8250
		draftCode           string
		dropTo              int64 // collateral at approval, 0 for unchanged
		approveCode         string
	}{
		// 700 USD left at 82.5% over 400 debt: 1.44.
		{name: "below floor at draft", asset: "USDC", amount: "300", collateral: 1000, debt: 400, draftCode: "health_factor_low"},
		// 900 left: 1.85 at draft; collateral falls to 600, so 500 left: 1.03 at approval.
		{name: "below floor at approval", asset: "USDC", amount: "100", collateral: 1000, debt: 400, dropTo: 600, approveCode: "health_factor_low"},
		{name: "no debt", asset: "USDC", amount: "900", collateral: 1000},
		// 2 WBTC at 60,000 USD over 50,000 debt. 0.3 WBTC leaves 102,000: 1.68.
		{name: "WBTC above floor", asset: "WBTC", amount: "0.3", collateral: 120_000, debt: 50_000},
		// 0.6 WBTC leaves 84,000: 1.38.
		{name: "WBTC below floor", asset: "WBTC", amount: "0.6", collateral: 120_000, debt: 50_000, draftCode: "health_factor_low"},
		// 1,000 USD of WETH (83%) and 1,000 USD of a 65% asset: average 74%, debt 600.
		// Withdrawing 0.261 WETH (783 USD) at the average would leave 1.50; at WETH's own
		// threshold it leaves (2000*0.74 - 783*0.83) / 600 = 1.38.
		{name: "mixed collateral at the asset's threshold", asset: "WETH", amount: "0.261", collateral: 2000, debt: 600, avgLT: 7400, draftCode: "health_factor_low"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tok, _ := reg.BySymbol(tc.asset)
			n, err := decimalToBase(tc.amount, tok.Decimals)
			if err != nil {
				t.Fatal(err)
			}
			aToken := protocols.Aave.Reserves[tc.asset].AToken
			var mu sync.Mutex
			withLT := func(w [6]*big.Int) [6]*big.Int {
				if tc.avgLT != 0 {
					w[3] = big.NewInt(tc.avgLT)
				}
				return w
			}
			current := withLT(aaveAccount(tc.collateral, tc.debt))
			h, conv, bridge := defiHarness(t, defiChain{getAccount: func() [6]*big.Int {
				mu.Lock()
				defer mu.Unlock()
				return current
			}, feed: newTestFeed(t, core.Anvil, defiHeadTime-600)}, func(_ registry.Protocols, req sim.CallsRequest, res *sim.CallsResult) {
				res.TokenDelta[req.From][tok.Address] = new(big.Int).Set(n)
				res.TokenDelta[req.From][aToken] = new(big.Int).Neg(n)
			})
			res, state := draftActionTurn(t, h, conv, `{"action":"aave_withdraw","asset":"`+tc.asset+`","amount":"`+tc.amount+`"}`)
			if tc.draftCode != "" {
				if res.Code != tc.draftCode || state == "proposed" || tableRows(t, h.store, "drafts") != 0 {
					t.Fatalf("draft: result %+v (%s), turn %s", res, res.Data, state)
				}
				return
			}
			if res.Status != turn.StatusOK || state != "proposed" {
				t.Fatalf("draft: result %+v (%s), turn %s", res, res.Data, state)
			}
			list, err := h.api.ListPayments(t.Context(), ListPaymentsRequest{ConversationID: conv})
			if err != nil || len(list.Proposals) != 1 {
				t.Fatalf("list drafts: %+v %v", list.Proposals, err)
			}
			if tc.dropTo != 0 {
				mu.Lock()
				current = withLT(aaveAccount(tc.dropTo, tc.debt))
				mu.Unlock()
			}
			_, err = h.api.ApproveDraft(t.Context(), ApproveDraftRequest{ID: list.Proposals[0].ID})
			if tc.approveCode != "" {
				var apiErr *APIError
				if !errors.As(err, &apiErr) || apiErr.Code != tc.approveCode || len(bridge.signs)+len(bridge.batches) != 0 {
					t.Fatalf("approve: err = %v, %d signs, %d batches", err, len(bridge.signs), len(bridge.batches))
				}
				return
			}
			if err != nil || len(bridge.signs) != 1 {
				t.Fatalf("approve: err = %v, %d signs", err, len(bridge.signs))
			}
		})
	}
}

// VHA-015: aave_withdraw enforces the 1.5 post-withdrawal health factor floor whenever debt
// exists (both at draft time and on ApproveDraft recheck), while allowing zero-debt and
// healthy withdrawals.
func TestAaveWithdrawEnforcesHealthFloorWhenDebtExists(t *testing.T) {
	reg, _ := registry.Load(core.Anvil)
	usdc, _ := reg.BySymbol("USDC")

	// 1. With 1000 USD collateral (82.5% LT) and 500 USD debt:
	//    - Withdrawing 200 USDC leaves 800 * 0.825 / 500 = 1.32 (< 1.5) -> refused.
	//    - Withdrawing 50 USDC leaves 950 * 0.825 / 500 = 1.5675 (>= 1.5) -> allowed.
	for _, tc := range []struct {
		name      string
		account   [6]*big.Int
		amount    string
		wantError string
	}{
		{"debt_unsafe_withdraw", aaveAccount(1000, 500), "200", "health_factor_low"},
		{"debt_safe_withdraw", aaveAccount(1000, 500), "50", ""},
		{"zero_debt_full_withdraw", aaveAccount(1000, 0), "1000", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			amtBase, _ := decimalToBase(tc.amount, 6)
			h, conv, _ := defiHarness(t, defiChain{account: tc.account}, func(_ registry.Protocols, req sim.CallsRequest, res *sim.CallsResult) {
				res.TokenDelta[req.From][usdc.Address] = amtBase
			})
			res, state := draftActionTurn(t, h, conv, `{"action":"aave_withdraw","asset":"USDC","amount":"`+tc.amount+`"}`)
			if tc.wantError != "" {
				if res.Code != tc.wantError || state == "proposed" || tableRows(t, h.store, "drafts") != 0 {
					t.Fatalf("withdraw %s: result %+v (%s), turn %s", tc.amount, res, res.Data, state)
				}
				return
			}
			if res.Status != turn.StatusOK || state != "proposed" {
				t.Fatalf("withdraw %s: result %+v (%s), turn %s", tc.amount, res, res.Data, state)
			}
		})
	}

	// 2. ApproveDraft rechecks post-withdrawal health both before and during Confirm.
	for _, dropDuringConfirm := range []bool{false, true} {
		name := "approve_drop_before"
		if dropDuringConfirm {
			name = "approve_drop_during_confirm"
		}
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			current := aaveAccount(1000, 500) // withdrawing 50 USDC -> HF 1.5675 (>= 1.5)
			h, conv, bridge := defiHarness(t, defiChain{
				getAccount: func() [6]*big.Int {
					mu.Lock()
					defer mu.Unlock()
					return current
				},
			}, func(_ registry.Protocols, req sim.CallsRequest, res *sim.CallsResult) {
				res.TokenDelta[req.From][usdc.Address] = new(big.Int).Mul(big.NewInt(50), big.NewInt(1e6))
			})
			res, state := draftActionTurn(t, h, conv, `{"action":"aave_withdraw","asset":"USDC","amount":"50"}`)
			if res.Status != turn.StatusOK || state != "proposed" {
				t.Fatalf("draft: %+v (%s), turn %s", res, res.Data, state)
			}
			list, err := h.api.ListPayments(t.Context(), ListPaymentsRequest{ConversationID: conv})
			if err != nil || len(list.Proposals) != 1 {
				t.Fatalf("list drafts: %+v %v", list.Proposals, err)
			}
			drop := func() {
				mu.Lock()
				// Collateral drops to 900 USD -> withdrawing 50 leaves 850 * 0.825 / 500 = 1.40 (< 1.5).
				current = aaveAccount(900, 500)
				mu.Unlock()
			}
			if dropDuringConfirm {
				h.prompter.onConfirm = func(ConfirmRequest) { drop() }
			} else {
				drop()
			}
			_, err = h.api.ApproveDraft(t.Context(), ApproveDraftRequest{ID: list.Proposals[0].ID})
			var apiErr *APIError
			if !errors.As(err, &apiErr) || apiErr.Code != "health_factor_low" {
				t.Fatalf("approve after collateral drop: err = %v, want health_factor_low", err)
			}
			if len(bridge.signs) != 0 || len(bridge.batches) != 0 {
				t.Fatalf("wallet opened despite low post-withdraw health factor")
			}
		})
	}

	// 3. Any listed reserve (e.g., WBTC) is priced through Aave's own oracle, not blocked
	// with condition_unavailable, while unsafe WBTC withdrawals are still refused.
	wbtc, ok := reg.BySymbol("WBTC")
	if !ok {
		t.Fatal("missing WBTC in Anvil registry")
	}
	wbtcPrices := map[string]*big.Int{
		strings.ToLower(wbtc.Address.LowerHex()): new(big.Int).Mul(big.NewInt(100_000), big.NewInt(1e8)), // $100,000
	}
	t.Run("wbtc_safe_withdraw_with_debt", func(t *testing.T) {
		// $10,000 collateral at 82.5% LT, $500 debt; withdrawing 0.01 WBTC ($1,000) at 78% LT
		// leaves (10000*8250 - 1000*7800)/10000/500 = 14.94 (>= 1.5) -> allowed.
		amtBase, _ := decimalToBase("0.01", wbtc.Decimals)
		h, conv, _ := defiHarness(t, defiChain{
			account:       aaveAccount(10_000, 500),
			aaveReserveLT: 7800,
			aavePrices:    wbtcPrices,
		}, func(_ registry.Protocols, req sim.CallsRequest, res *sim.CallsResult) {
			res.TokenDelta[req.From][wbtc.Address] = amtBase
		})
		res, state := draftActionTurn(t, h, conv, `{"action":"aave_withdraw","asset":"WBTC","amount":"0.01"}`)
		if res.Status != turn.StatusOK || state != "proposed" {
			t.Fatalf("safe WBTC withdraw refused: result %+v (%s), turn %s", res, res.Data, state)
		}
	})
	t.Run("wbtc_unsafe_withdraw_with_debt", func(t *testing.T) {
		// $2,000 collateral at 82.5% LT, $600 debt; withdrawing 0.01 WBTC ($1,000) at 78% LT
		// leaves (2000*8250 - 1000*7800)/10000/600 = 1.45 (< 1.5) -> refused.
		amtBase, _ := decimalToBase("0.01", wbtc.Decimals)
		h, conv, _ := defiHarness(t, defiChain{
			account:       aaveAccount(2_000, 600),
			aaveReserveLT: 7800,
			aavePrices:    wbtcPrices,
		}, func(_ registry.Protocols, req sim.CallsRequest, res *sim.CallsResult) {
			res.TokenDelta[req.From][wbtc.Address] = amtBase
		})
		res, state := draftActionTurn(t, h, conv, `{"action":"aave_withdraw","asset":"WBTC","amount":"0.01"}`)
		if res.Code != "health_factor_low" || state == "proposed" {
			t.Fatalf("unsafe WBTC withdraw: result %+v (%s), turn %s, want health_factor_low", res, res.Data, state)
		}
	})

	// 4. Withdrawing a supplied asset that is NOT enabled as collateral leaves HF unchanged
	// and must not be refused even when current HF is close to 1.5.
	t.Run("non_collateral_reserve_allowed", func(t *testing.T) {
		amtBase, _ := decimalToBase("500", usdc.Decimals)
		h, conv, _ := defiHarness(t, defiChain{
			account:           aaveAccount(1000, 500),
			aaveNonCollateral: true,
		}, func(_ registry.Protocols, req sim.CallsRequest, res *sim.CallsResult) {
			res.TokenDelta[req.From][usdc.Address] = amtBase
		})
		res, state := draftActionTurn(t, h, conv, `{"action":"aave_withdraw","asset":"USDC","amount":"500"}`)
		if res.Status != turn.StatusOK || state != "proposed" {
			t.Fatalf("non-collateral withdraw refused: result %+v (%s), turn %s", res, res.Data, state)
		}
	})

	// 5. Reserve-specific liquidation threshold: account has $1,000 collateral at 82% average LT
	// and $500 debt (HF = 1.64).
	//   - High-LT (90%) withdrawal of $80: real HF = (1000*8200 - 80*9000)/10000/500 = 1.496 (< 1.5) -> refused
	//     (an average-LT estimate would give 920*8200/10000/500 = 1.5088 and falsely allow it).
	//   - Low-LT (70%) withdrawal of $100: real HF = (1000*8200 - 100*7000)/10000/500 = 1.500 (>= 1.5) -> allowed
	//     (an average-LT estimate would give 900*8200/10000/500 = 1.476 and falsely refuse it).
	mixedAcc := aaveAccount(1000, 500)
	mixedAcc[3] = big.NewInt(8200) // 82.0% account-wide weighted average LT
	t.Run("high_lt_reserve_rejected_despite_safe_avg_lt", func(t *testing.T) {
		amtBase, _ := decimalToBase("80", usdc.Decimals)
		h, conv, _ := defiHarness(t, defiChain{
			account:       mixedAcc,
			aaveReserveLT: 9000,
		}, func(_ registry.Protocols, req sim.CallsRequest, res *sim.CallsResult) {
			res.TokenDelta[req.From][usdc.Address] = amtBase
		})
		res, state := draftActionTurn(t, h, conv, `{"action":"aave_withdraw","asset":"USDC","amount":"80"}`)
		if res.Code != "health_factor_low" || state == "proposed" {
			t.Fatalf("high-LT withdraw: result %+v (%s), turn %s, want health_factor_low", res, res.Data, state)
		}
	})
	t.Run("low_lt_reserve_allowed_despite_low_avg_lt_projection", func(t *testing.T) {
		amtBase, _ := decimalToBase("100", usdc.Decimals)
		h, conv, _ := defiHarness(t, defiChain{
			account:       mixedAcc,
			aaveReserveLT: 7000,
		}, func(_ registry.Protocols, req sim.CallsRequest, res *sim.CallsResult) {
			res.TokenDelta[req.From][usdc.Address] = amtBase
		})
		res, state := draftActionTurn(t, h, conv, `{"action":"aave_withdraw","asset":"USDC","amount":"100"}`)
		if res.Status != turn.StatusOK || state != "proposed" {
			t.Fatalf("low-LT withdraw refused: result %+v (%s), turn %s", res, res.Data, state)
		}
	})
}

// aave_borrow prices any BorrowingEnabled reserve (including WBTC) via Aave's own oracle,
// enforces the 1.5 health floor at draft and approval, and still refuses reserves with
// BorrowingEnabled=false (such as wstETH).
func TestAaveBorrowUsesPoolOracle(t *testing.T) {
	reg, _ := registry.Load(core.Anvil)
	wbtc, ok := reg.BySymbol("WBTC")
	if !ok {
		t.Fatal("missing WBTC in Anvil registry")
	}

	t.Run("wbtc_safe_and_approve_recheck", func(t *testing.T) {
		// At $60,000/WBTC: 0.1 WBTC = $6,000 debt.
		// $20,000 collateral at 82.5% LT -> HF = 20000*0.825/6000 = 2.75 (>= 1.5).
		// Drop to $10,000 collateral -> HF = 10000*0.825/6000 = 1.375 (< 1.5) at approval.
		amtBase, _ := decimalToBase("0.1", wbtc.Decimals)
		var mu sync.Mutex
		current := aaveAccount(20_000, 0)
		h, conv, bridge := defiHarness(t, defiChain{
			getAccount: func() [6]*big.Int {
				mu.Lock()
				defer mu.Unlock()
				return current
			},
		}, func(_ registry.Protocols, req sim.CallsRequest, res *sim.CallsResult) {
			res.TokenDelta[req.From][wbtc.Address] = amtBase
		})
		res, state := draftActionTurn(t, h, conv, `{"action":"aave_borrow","asset":"WBTC","amount":"0.1"}`)
		if res.Status != turn.StatusOK || state != "proposed" {
			t.Fatalf("safe WBTC borrow: result %+v (%s), turn %s", res, res.Data, state)
		}
		list, err := h.api.ListPayments(t.Context(), ListPaymentsRequest{ConversationID: conv})
		if err != nil || len(list.Proposals) != 1 {
			t.Fatalf("list drafts: %+v %v", list.Proposals, err)
		}
		mu.Lock()
		current = aaveAccount(10_000, 0)
		mu.Unlock()
		_, err = h.api.ApproveDraft(t.Context(), ApproveDraftRequest{ID: list.Proposals[0].ID})
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Code != "health_factor_low" || len(bridge.signs)+len(bridge.batches) != 0 {
			t.Fatalf("approve WBTC borrow after collateral drop: err = %v, %d signs", err, len(bridge.signs))
		}
	})

	t.Run("wbtc_unsafe_refused", func(t *testing.T) {
		// 0.2 WBTC = $12,000 debt on $20,000 collateral -> HF = 1.375 (< 1.5).
		h, conv, _ := defiHarness(t, defiChain{account: aaveAccount(20_000, 0)}, func(registry.Protocols, sim.CallsRequest, *sim.CallsResult) {})
		res, state := draftActionTurn(t, h, conv, `{"action":"aave_borrow","asset":"WBTC","amount":"0.2"}`)
		if res.Code != "health_factor_low" || state == "proposed" || tableRows(t, h.store, "drafts") != 0 {
			t.Fatalf("unsafe WBTC borrow: result %+v (%s), turn %s", res, res.Data, state)
		}
	})

	// The pool's oracle forwards the ETH/USD answer with no age check, so a borrow is checked
	// only while the pinned ETH/USD feed is current (ORACLE-02): a stale or missing feed fails
	// closed with price_unavailable and nothing is drafted.
	for name, feed := range map[string]*testFeed{
		"weth_no_feed":    nil,
		"weth_stale_feed": newTestFeed(t, core.Anvil, defiHeadTime-3601),
		"weth_fresh_feed": newTestFeed(t, core.Anvil, defiHeadTime-600),
	} {
		t.Run(name, func(t *testing.T) {
			h, conv, _ := defiHarness(t, defiChain{account: aaveAccount(20_000, 0), feed: feed, noFeed: feed == nil}, func(registry.Protocols, sim.CallsRequest, *sim.CallsResult) {})
			res, state := draftActionTurn(t, h, conv, `{"action":"aave_borrow","asset":"WETH","amount":"0.1"}`)
			if feed == nil || name == "weth_stale_feed" {
				if res.Code != "price_unavailable" || state == "proposed" || tableRows(t, h.store, "drafts") != 0 {
					t.Fatalf("%s: result %+v (%s), turn %s", name, res, res.Data, state)
				}
				return
			}
			if res.Code == "price_unavailable" {
				t.Fatalf("%s: a current feed was refused: %+v", name, res)
			}
		})
	}

	// A collateral withdrawal while debt is open is checked the same way.
	t.Run("withdraw_with_debt_stale_feed", func(t *testing.T) {
		h, conv, _ := defiHarness(t, defiChain{account: aaveAccount(20_000, 5_000), feed: newTestFeed(t, core.Anvil, defiHeadTime-3601)},
			func(registry.Protocols, sim.CallsRequest, *sim.CallsResult) {})
		res, state := draftActionTurn(t, h, conv, `{"action":"aave_withdraw","asset":"WETH","amount":"0.1"}`)
		if res.Code != "price_unavailable" || state == "proposed" || tableRows(t, h.store, "drafts") != 0 {
			t.Fatalf("withdraw with a stale feed: result %+v (%s), turn %s", res, res.Data, state)
		}
	})

	// A user-stated health-factor condition on any Aave action with debt also fails closed on a stale feed.
	t.Run("health_cond_stale_feed", func(t *testing.T) {
		h, conv, _ := defiHarness(t, defiChain{account: aaveAccount(20_000, 5_000), feed: newTestFeed(t, core.Anvil, defiHeadTime-3601)},
			func(registry.Protocols, sim.CallsRequest, *sim.CallsResult) {})
		res, state := draftActionTurn(t, h, conv, `{"action":"aave_supply","asset":"USDC","amount":"100","health_op":"lt","health_factor":"2.0"}`)
		if res.Code != "price_unavailable" || state == "proposed" || tableRows(t, h.store, "drafts") != 0 {
			t.Fatalf("supply with health condition and stale feed: result %+v (%s), turn %s", res, res.Data, state)
		}
	})

	t.Run("non_borrowable_reserve_refused", func(t *testing.T) {
		h, conv, _ := defiHarness(t, defiChain{account: aaveAccount(20_000, 0)}, func(registry.Protocols, sim.CallsRequest, *sim.CallsResult) {})
		res, state := draftActionTurn(t, h, conv, `{"action":"aave_borrow","asset":"wstETH","amount":"0.1"}`)
		if res.Code != "unsupported_asset" || state == "proposed" {
			t.Fatalf("wstETH borrow: result %+v (%s), turn %s", res, res.Data, state)
		}
	})
}
