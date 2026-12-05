package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/model"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

func TestBalanceToolUsesRegisteredAssetsAndDefaultsToETH(t *testing.T) {
	ctx := core.WithRef(t.Context(), "balance-tool-test")
	h := newTestHarness(t)
	header := loadRPCFixtureJSON(t, "anvil-amsterdam-block.json")
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     uint64
			Method string
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			// Exercise the reader's single-call fallback for an RPC without batch support.
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var result any
		switch req.Method {
		case "eth_chainId":
			result = "0x7a69"
		case "eth_getBlockByNumber":
			result = header
		case "eth_getBalance":
			result = "0x1bc16d674ec80000"
		case "eth_getCode":
			result = "0x"
		default:
			t.Errorf("unexpected balance RPC method %q", req.Method)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	defer node.Close()
	p := store.RPCProfile{
		ID: "balance-anvil", Label: "Anvil", ChainID: core.Anvil, SafeOrigin: node.URL,
		SecretRef: "00000000000000000000000000000001",
	}
	url := secrets.New([]byte(node.URL))
	defer url.Zero()
	if err := h.secrets.Put(ctx, p.SecretRef, url); err != nil {
		t.Fatal(err)
	}
	if err := h.store.UpsertRPCProfile(ctx, p, true); err != nil {
		t.Fatal(err)
	}
	if _, err := h.api.SetWatchAddress(ctx, SetWatchAddressRequest{Address: "0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}); err != nil {
		t.Fatal(err)
	}
	coord, screened, err := h.api.screenUserTurn(ctx, newConversation(t, h), 1, "What is my balance?", nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	scope := toolScope{api: h.api, privacy: coord, out: newResultBuilder(thread.ModeLocalStandard, coord, 0), screened: screened}
	catalog, err := scope.catalog(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tool, ok := catalog.Lookup(chainBalanceTool)
	if !ok {
		t.Fatal("balance tool missing")
	}
	args := tool.Params()
	unsupported := json.RawMessage(`{"account":"[MY_WALLET]","assets":["LINK"]}`)
	if err := model.ValidateArgs(args, unsupported); err != nil {
		t.Fatalf("tool rejected syntactically valid asset before semantic validation: %v", err)
	}
	// An unregistered asset returns an error result so the model can correct itself.
	if res, err := tool.Exec(ctx, model.Call{Args: unsupported}); err != nil || res.Status != turn.StatusError ||
		res.Code != "unsupported_asset" || res.Retry != turn.RetryFixArguments {
		t.Fatalf("unregistered balance asset returned %+v, %v; want an unsupported_asset error result", res, err)
	}
	for _, asset := range []string{"ETH", "USDC", "DAI"} {
		input, _ := json.Marshal(map[string]any{"account": "[MY_WALLET]", "assets": []string{asset}})
		if err := model.ValidateArgs(args, input); err != nil {
			t.Errorf("balance tool schema refused registered %s: %v", asset, err)
		}
	}
	res, err := tool.Exec(ctx, model.Call{Args: json.RawMessage(`{"account":"[MY_WALLET]"}`)})
	if err != nil || res.Status != turn.StatusOK {
		t.Fatalf("balance tool without an asset: %+v, %v", res, err)
	}
	var got struct{ Balances []string }
	if err := json.Unmarshal(res.Data, &got); err != nil || !slices.Equal(got.Balances, []string{"2 ETH"}) {
		t.Fatalf("balance without an asset = %s, want 2 ETH", res.Data)
	}
}

// The catalog is the same bytes in every privacy mode (spec 6.4): names, descriptions and
// argument schemas. An account argument takes a [NAME_N] handle, and an amount a decimal or an
// [AMT_N] handle with an optional unit, whatever the mode.
func TestToolCatalogIsTheSameInEveryMode(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	setupHarnessCleanupRuntime(t, h, core.Sepolia, false, "")
	coord, err := thread.Open(ctx, h.store, newConversation(t, h), thread.Config{})
	if err != nil {
		t.Fatal(err)
	}
	var first turn.Catalog
	var want []string
	for _, mode := range allModes {
		scope := toolScope{api: h.api, privacy: coord, out: newResultBuilder(mode, coord, 1), seq: 1}
		cat, err := scope.catalog(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, tool := range cat {
			got = append(got, tool.Name()+"\n"+tool.Description()+"\n"+string(tool.Params()))
		}
		if want == nil {
			first, want = cat, got
			continue
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s catalog differs:\n%q\nwant\n%q", mode, got, want)
		}
	}
	for name, args := range map[string][]string{
		chainBalanceTool:  {`{"account":"[NAME_1]"}`, `{"account":"[MY_WALLET]"}`},
		chainActivityTool: {`{"account":"[NAME_1]","counterparty":"[NAME_2]"}`},
		draftTransferTool: {`{"transfers":[{"recipient":"[NAME_1]","amount":"0.5","asset":"ETH"}]}`,
			`{"transfers":[{"recipient":"[ADDR_1]","amount":"[AMT_1]","asset":"USDC","unit":"USD"},{"recipient":"[CONTACT_2]","amount":"1","asset":"ETH"}]}`},
		simulateTransferTool: {`{"transfers":[{"recipient":"[NAME_1]","amount":"0.5","asset":"ETH"}]}`},
		draftSwapTool:        {`{"sell_asset":"ETH","buy_asset":"USDC","amount":"[AMT_2]","unit":"USD"}`, `{"sell_asset":"ETH","buy_asset":"USDC","amount":"0.01"}`},
		simulateSwapTool:     {`{"sell_asset":"USDC","buy_asset":"ETH","amount":"5"}`},
		discardDraftTool:     {`{"draft":"D12"}`},
		saveContactTool:      {`{"label":"Bob","address":"[ADDR_3]"}`, `{"label":"[PERSON_1]","address":"[EXT_ADDR_1]"}`},
	} {
		tool, ok := first.Lookup(name)
		if !ok {
			t.Fatalf("%s missing from the catalog", name)
		}
		for _, a := range args {
			if err := model.ValidateArgs(tool.Params(), json.RawMessage(a)); err != nil {
				t.Errorf("%s refused %s: %v", name, a, err)
			}
		}
	}
	transfer, _ := first.Lookup(draftTransferTool)
	for _, bad := range []string{
		`{"transfers":[{"recipient":"[ADDR_1]","amount":"[EXT_AMT_1]","asset":"ETH"}]}`,
		`{"transfers":[]}`,
		`{"transfers":[{"recipient":"[EXT_ADDR_1]","amount":"1","asset":"ETH"}]}`,
		`{"transfers":[{"recipient":"[ADDR_1]","amount":"1","asset":"ETH"}],"mode":"send"}`,
		`{"transfers":[{"recipient":"[ADDR_1]","amount":"1","asset":"ETH","fee_cap_eth":"1"}]}`,
		`{"transfers":[{"recipient":"[ADDR_1]","amount":"1","asset":"ETH","label_alias":"[PERSON_1]"}]}`,
		`{"transfers":[` + strings.Repeat(`{"recipient":"[ADDR_1]","amount":"1","asset":"ETH"},`, 10) + `{"recipient":"[ADDR_1]","amount":"1","asset":"ETH"}]}`,
	} {
		if err := model.ValidateArgs(transfer.Params(), json.RawMessage(bad)); err == nil {
			t.Errorf("the transfer schema took %s", bad)
		}
	}
	discard, _ := first.Lookup(discardDraftTool)
	contact, _ := first.Lookup(saveContactTool)
	for _, c := range []struct {
		tool turn.Tool
		bad  string
	}{
		{discard, `{"draft":"[DRAFT_1]"}`}, {contact, `{"label":"Bob [ADDR_2]","address":"[ADDR_3]"}`},
	} {
		if err := model.ValidateArgs(c.tool.Params(), json.RawMessage(c.bad)); err == nil {
			t.Errorf("%s took %s", c.tool.Name(), c.bad)
		}
	}
}

// offered reports whether the catalog lists the tool called name.
func offered(cat turn.Catalog, name string) bool {
	_, ok := cat.Lookup(name)
	return ok
}

func catalogNames(cat turn.Catalog) []string {
	names := make([]string, 0, len(cat))
	for _, tool := range cat {
		names = append(names, tool.Name())
	}
	return names
}

// allowedAfterPageText reports whether the policy lets the tool called name run after page
// text entered the turn.
func allowedAfterPageText(cat turn.Catalog, name string) bool {
	tool, ok := cat.Lookup(name)
	return ok && turn.Decide(tool.Spec(), nil, turn.Flags{PageText: true, WebCall: true}, turn.TurnUser, false).Answer == turn.Allow
}
