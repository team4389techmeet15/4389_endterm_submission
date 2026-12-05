package app

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/decode"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/execution"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
	"accesslayer/internal/walletbridge"
)

// lighterSepoliaChain answers a call review on Sepolia from the grant fakes.
type lighterSepoliaChain struct{}

func (lighterSepoliaChain) Call(ctx context.Context, method string, args ...any) (json.RawMessage, error) {
	if method == "eth_chainId" {
		return json.RawMessage(`"0xaa36a7"`), nil
	}
	return grantChain{}.Call(ctx, method, args...)
}

// lighterAPI is a fake Lighter testnet API: an ETH and a BTC market, one account of
// accountOwner with a short ETH position, and the pinned contract unless messaging says otherwise.
type lighterAPI struct {
	messaging string
	noAccount bool
	paths     []string
}

func (f *lighterAPI) read(_ context.Context, path string) (*egress.Response, error) {
	if !egress.LighterPathAllowed(path) {
		return nil, errors.New("path outside the allow-list: " + path)
	}
	f.paths = append(f.paths, path)
	var body string
	switch {
	case path == "/api/v1/layer1BasicInfo":
		body = `{"code":200,"contract_addresses":[{"name":"ZkLighterContract","address":"0x8097184DC3855088d3FC70D1573aaB68b8B0bec5"},{"name":"L1CoreMessagingContract","address":"` + f.messaging + `"}]}`
	case path == "/api/v1/orderBookDetails":
		body = `{"code":200,"order_book_details":[{"symbol":"ETH","market_id":4095,"market_type":"perp","status":"active","size_decimals":4,"price_decimals":2,"min_base_amount":"0.0050","min_quote_amount":"10.000000","mark_price":"1646.21"},` +
			`{"symbol":"BTC","market_id":1,"market_type":"perp","status":"active","size_decimals":5,"price_decimals":1,"min_base_amount":"0.00020","min_quote_amount":"10.000000","mark_price":"60000.0"}]}`
	case f.noAccount:
		body = `{"code":21100,"message":"account not found"}`
	default:
		body = `{"code":200,"accounts":[{"index":7,"l1_address":"` + accountOwner.Checksum() + `","collateral":"250.000000","available_balance":"200.500000",` +
			`"positions":[{"symbol":"ETH","sign":-1,"position":"0.0200","avg_entry_price":"1600.00","position_value":"32.924200","unrealized_pnl":"-0.92","open_order_count":1}],` +
			`"assets":[{"symbol":"USDC","asset_id":3}]}]}`
	}
	return &egress.Response{StatusCode: 200, ContentType: "application/json", Body: []byte(body)}, nil
}

func lighterFixture(t *testing.T) (*testHarness, string, *lighterAPI, *signCallBridge) {
	t.Helper()
	h := newTestHarness(t)
	rpcSrv, _ := newFakeBalanceRPC(t, core.Sepolia)
	setupHarnessCleanupRuntime(t, h, core.Sepolia, false, rpcSrv.URL)
	setBridgeWallet(t, h, accountOwner, core.Sepolia)
	reg, _ := registry.Load(core.Sepolia)
	protocols, _ := registry.LoadProtocols(core.Sepolia)
	reader, err := read.NewReader(lighterSepoliaChain{}, core.Sepolia, read.ProfileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	h.api.callChain = func(context.Context, core.ChainID, core.Address) (*execution.Coordinator, func(), error) {
		return &execution.Coordinator{Reader: reader, Registry: reg, Calls: h.api.executionStore,
			CallSimulator: grantCallSim{}, Protocols: protocols}, func() {}, nil
	}
	api := &lighterAPI{messaging: protocols.Lighter.Messaging.Checksum()}
	h.api.lighterRead = api.read
	bridge := &signCallBridge{}
	h.api.actionBridge = bridge
	return h, newConversation(t, h), api, bridge
}

// lighterScope is a tool scope of one user turn of conv on Sepolia with accountOwner's wallet.
func lighterScope(t *testing.T, h *testHarness, conv string) *toolScope {
	t.Helper()
	coord, screened, err := h.api.screenUserTurn(t.Context(), conv, 1, "trade on Lighter", nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	return &toolScope{api: h.api, privacy: coord, out: newResultBuilder(thread.ModeLocalStandard, coord, 1), screened: screened, seq: 1,
		hasWallet: true, wallet: accountOwner, walletPinned: true, rpcProfile: store.RPCProfile{ChainID: core.Sepolia}}
}

func recoverableCode(err error) string {
	if rec, ok := asRecoverable(err); ok {
		return rec.Code
	}
	return ""
}

// lighterDraft saves a Lighter call draft through draft_action and approves it on the card.
// The tool call opens no dialog and no wallet; only ApproveDraft does.
func lighterDraft(t *testing.T, h *testHarness, conv string, bridge *signCallBridge, args string) (callSimulationView, walletbridge.SignCallRequest) {
	t.Helper()
	res, state := draftActionTurn(t, h, conv, args)
	var out callSimulationView
	if err := json.Unmarshal(res.Data, &out); err != nil || res.Status != turn.StatusOK || state != "proposed" || !out.Saved {
		t.Fatalf("%s: result %+v (%s), turn %s", args, res, res.Data, state)
	}
	if len(h.prompter.confirmReqs) != 0 || len(bridge.signs) != 0 {
		t.Fatalf("%s: the tool call reached the dialog or the wallet", args)
	}
	list, err := h.api.ListPayments(t.Context(), ListPaymentsRequest{ConversationID: conv})
	if err != nil || len(list.Proposals) != 1 || list.Proposals[0].Call == nil {
		t.Fatalf("%s: drafts %+v, %v", args, list.Proposals, err)
	}
	if _, err := h.api.ApproveDraft(t.Context(), ApproveDraftRequest{ID: list.Proposals[0].ID}); err != nil {
		t.Fatalf("%s: approve: %v", args, err)
	}
	if len(bridge.signs) != 1 {
		t.Fatalf("%s: %d wallet requests", args, len(bridge.signs))
	}
	return out, bridge.signs[0]
}

// lighter_reduce closes part of the short ETH position: a buy, as a market order whose
// price is the worst price, for the wallet's own account, sending no ETH and no token.
func TestLighterReduceIsACallDraft(t *testing.T) {
	h, conv, _, bridge := lighterFixture(t)
	out, sign := lighterDraft(t, h, conv, bridge, `{"action":"lighter_reduce","position":"eth","amount":"0.01","worst_price":"1700"}`)
	if len(out.Sends) != 0 || len(out.Receives) != 0 {
		t.Fatalf("simulation %+v", out)
	}
	protocols, _ := registry.LoadProtocols(core.Sepolia)
	reg, _ := registry.Load(core.Sepolia)
	call, err := decode.VerifyCall(chain.Payload{ChainID: core.Sepolia, From: accountOwner, To: protocols.Lighter.Messaging, Value: core.ZeroUnits(), Data: sign.Data},
		accountOwner, protocols, reg)
	want := decode.LighterCall{AccountIndex: 7, MarketIndex: 4095, BaseAmount: 100, Price: 170000, OrderType: 1}
	if err != nil || call.Kind != decode.KindLighterCreateOrder || call.Lighter != want || sign.To != protocols.Lighter.Messaging.Checksum() || !sign.ValueWei.IsZero() {
		t.Fatalf("wallet request %+v decoded %+v, %v", sign, call, err)
	}
	if sign.Call.Lighter.Side != "buy" || sign.Call.Lighter.OrderType != "market" {
		t.Fatalf("view = %+v", sign.Call)
	}
}

func TestLighterWithdrawPaysTheOwnAccount(t *testing.T) {
	h, conv, _, bridge := lighterFixture(t)
	out, sign := lighterDraft(t, h, conv, bridge, `{"action":"lighter_withdraw","amount":"12.5"}`)
	if len(out.Sends) != 0 || len(out.Receives) != 1 || out.Receives[0] != "12.5 USDC" {
		t.Fatalf("simulation %+v", out)
	}
	call := sign.Call
	if call.Kind != string(decode.KindLighterWithdraw) || call.Lighter.Account != "7" || call.Lighter.Asset != "3" || call.Lighter.Route != "0" || call.Lighter.Base != "12500000" {
		t.Fatalf("withdraw view = %+v", call)
	}
}

func TestLighterCancelAllIsACallDraft(t *testing.T) {
	h, conv, _, bridge := lighterFixture(t)
	if _, sign := lighterDraft(t, h, conv, bridge, `{"action":"lighter_cancel_all"}`); sign.Call.Kind != string(decode.KindLighterCancelAll) || sign.Call.Lighter.Account != "7" {
		t.Fatalf("cancel view = %+v", sign.Call)
	}
}

// Each check runs while Go builds the draft: a refused action saves no draft and reaches
// neither the dialog nor the wallet.
func TestLighterRefusesBeforeTheDraft(t *testing.T) {
	reduce := func(args string) string { return `{"action":"lighter_reduce",` + args + `}` }
	for _, tc := range []struct {
		name  string
		setup func(*lighterAPI)
		args  string
		code  string
	}{
		{"contract reset", func(f *lighterAPI) { f.messaging = "0x0000000000000000000000000000000000000001" }, `{"action":"lighter_cancel_all"}`, "lighter_contract_changed"},
		{"no account", func(f *lighterAPI) { f.noAccount = true }, `{"action":"lighter_cancel_all"}`, "lighter_no_account"},
		{"unknown market", nil, reduce(`"position":"DOGE","amount":"1","worst_price":"1"`), "lighter_unknown_market"},
		{"no position", nil, reduce(`"position":"BTC","amount":"0.001","worst_price":"60000"`), "lighter_no_position"},
		{"more than the position", nil, reduce(`"position":"ETH","amount":"0.03","worst_price":"1700"`), "lighter_reduce_exceeds_position"},
		{"below minimum size", nil, reduce(`"position":"ETH","amount":"0.001","worst_price":"1700"`), "lighter_size_too_small"},
		{"below minimum value", nil, reduce(`"position":"ETH","amount":"0.005","worst_price":"100"`), "lighter_notional_too_small"},
		{"missing worst price", nil, reduce(`"position":"ETH","amount":"0.01"`), "missing_field"},
		{"withdraw over available", nil, `{"action":"lighter_withdraw","amount":"200.6"}`, "lighter_insufficient"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, conv, api, bridge := lighterFixture(t)
			if tc.setup != nil {
				tc.setup(api)
			}
			if _, err := lighterScope(t, h, conv).action(t.Context(), json.RawMessage(tc.args), true); recoverableCode(err) != tc.code {
				t.Fatalf("err = %v, want %s", err, tc.code)
			}
			if len(h.prompter.confirmReqs) != 0 || len(bridge.signs) != 0 || tableRows(t, h.store, "drafts") != 0 {
				t.Fatal("a refused call saved a draft or reached the dialog or the wallet")
			}
		})
	}
}

// The account read names no account index and reads only the wallet's own account.
func TestLighterAccountReadsOnlyTheWalletsAccount(t *testing.T) {
	h, conv, api, _ := lighterFixture(t)
	out, err := lighterScope(t, h, conv).lighterAccount(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Available string `json:"available"`
		Positions []struct {
			Side string `json:"side"`
			Size string `json:"size"`
		} `json:"positions"`
	}
	if err := json.Unmarshal(out, &got); err != nil || !strings.Contains(got.Available, "200.5") || strings.Contains(string(out), "index") ||
		len(got.Positions) != 1 || got.Positions[0].Side != "short" || !strings.Contains(got.Positions[0].Size, "0.02") {
		t.Fatalf("account = %s, %v", out, err)
	}
	want := "/api/v1/account?by=l1_address&value=" + accountOwner.Checksum()
	if len(api.paths) == 0 || api.paths[0] != want {
		t.Fatalf("Lighter reads = %v", api.paths)
	}
}

// The Lighter actions are offered only where the protocol list pins Lighter.
func TestLighterActionsOnlyOnSepolia(t *testing.T) {
	sepolia, _ := registry.LoadProtocols(core.Sepolia)
	anvil, _ := registry.LoadProtocols(core.Anvil)
	for _, a := range []string{"lighter_reduce", "lighter_cancel_all", "lighter_withdraw"} {
		if !slices.Contains(supportedActions(sepolia), a) || slices.Contains(supportedActions(anvil), a) {
			t.Errorf("%s: Sepolia %v, Anvil %v", a, supportedActions(sepolia), supportedActions(anvil))
		}
	}
	s := &toolScope{}
	if tools := s.lighterTools(false); len(tools) != 1 || tools[0].Name() != lighterMarketsTool {
		t.Fatalf("without a wallet: %v", catalogNames(tools))
	}
	if tools := s.lighterTools(true); len(tools) != 2 || tools[1].Name() != lighterAccountTool {
		t.Fatalf("with a wallet: %v", catalogNames(tools))
	}
}
