package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"accesslayer/internal/chain/query"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/model"
	"accesslayer/internal/model/openai"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

type scriptedModel struct {
	openai.Adapter
	steps []func(req model.Request) (model.Outcome, error)
	reqs  []model.Request
}

func (m *scriptedModel) Step(_ context.Context, _ *egress.ModelEndpoint, _, _ string, _ model.Profile, req model.Request, _ func(string), _ *openai.Redactor) (model.Outcome, error) {
	idx := len(m.reqs)
	m.reqs = append(m.reqs, req)
	if idx >= len(m.steps) {
		return model.Outcome{}, fmt.Errorf("unexpected model step %d", idx+1)
	}
	return m.steps[idx](req)
}

type recordingDenyPrompter struct {
	Prompter
	mu     sync.Mutex
	titles []string
}

func (p *recordingDenyPrompter) Confirm(_ context.Context, req ConfirmRequest) (bool, error) {
	p.mu.Lock()
	p.titles = append(p.titles, req.Title)
	p.mu.Unlock()
	return false, nil
}

func newFakeBalanceRPC(t *testing.T, chainID core.ChainID) (*httptest.Server, *[]string) {
	t.Helper()
	header := loadRPCFixtureJSON(t, "anvil-amsterdam-block.json")
	var mu sync.Mutex
	var methods []string
	chainHex := fmt.Sprintf("0x%x", uint64(chainID))
	usdcLower := "0xa0b86991c6218b36c1d19d4a2e9eb0ce3606eb48"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage
			Method string
			Params []json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		methods = append(methods, req.Method)
		mu.Unlock()
		var result any
		switch req.Method {
		case "eth_chainId":
			result = chainHex
		case "eth_getBlockByNumber", "eth_getBlockByHash":
			result = header
		case "eth_getBalance":
			result = "0xde0b6b3a7640000" // 1 ETH
		case "eth_getCode":
			// Mark USDC deployed and other Anvil tokens not deployed.
			var target string
			if len(req.Params) > 0 {
				_ = json.Unmarshal(req.Params[0], &target)
			}
			if strings.EqualFold(target, usdcLower) {
				result = "0x6001"
			} else {
				result = "0x"
			}
		case "eth_call":
			var call struct {
				Data string `json:"data"`
			}
			if len(req.Params) > 0 {
				_ = json.Unmarshal(req.Params[0], &call)
			}
			if strings.HasPrefix(strings.ToLower(call.Data), "0x313ce567") {
				// decimals() -> 6 for USDC
				result = "0x0000000000000000000000000000000000000000000000000000000000000006"
			} else {
				// balanceOf() -> 2,500,000 (2.5 USDC)
				result = "0x00000000000000000000000000000000000000000000000000000000002625a0"
			}
		default:
			t.Logf("unexpected fake RPC method %q params=%v", req.Method, req.Params)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	t.Cleanup(srv.Close)
	return srv, &methods
}

func setupHarnessCleanupRuntime(t *testing.T, h *testHarness, chainID core.ChainID, hosted bool, rpcURL string) {
	t.Helper()
	ctx := t.Context()
	conn := store.ModelConnection{
		ID: "model", Label: "Local", Adapter: "openai", Preset: "llama-server",
		SafeOrigin: "http://127.0.0.1:8080", BaseURL: "http://127.0.0.1:8080/v1",
		ModelID: "qwen", AuthKind: store.AuthNone, CreatedAtMs: 100, UpdatedAtMs: 100,
	}
	if hosted {
		conn.Label = "Hosted"
		conn.ForwardsRemote = true
		h.api.detectorOverride = &lexiconDetector{surfaces: map[string]vault.Kind{"Alice": vault.KindPerson, "Bob": vault.KindPerson}}
	}
	if err := h.store.UpsertModelConnection(ctx, conn, true); err != nil {
		t.Fatal(err)
	}
	if rpcURL == "" {
		rpcURL = "http://127.0.0.1:8545"
	}
	rpcRef := "00000000000000000000000000000001"
	rawURL := secrets.New([]byte(rpcURL))
	if err := h.secrets.Put(ctx, rpcRef, rawURL); err != nil {
		t.Fatal(err)
	}
	rawURL.Zero()
	if err := h.store.UpsertRPCProfile(ctx, store.RPCProfile{
		ID: "rpc", Label: "RPC", ChainID: chainID,
		SafeOrigin: rpcURL, SecretRef: rpcRef,
		CreatedAtMs: 100, UpdatedAtMs: 100,
	}, true); err != nil {
		t.Fatal(err)
	}
	reported := uint64(chainID)
	if err := h.store.SetWalletState(ctx, store.WalletState{
		Source: store.WalletSourceBridge, Address: core.Address{0x12, 0x34}, ReportedChainID: &reported, UpdatedAtMs: 100,
	}); err != nil {
		t.Fatal(err)
	}
}

// Regression 1: "whats my current balance" offers chain_get_balance + [MY_WALLET]
// in turn context, defaults empty assets to all deployed/registered assets, and honors model-chosen assets.
func TestHarnessCleanupCasualBalanceOffersToolWalletAndHonorsAssets(t *testing.T) {
	h := newTestHarness(t)
	rpcSrv, _ := newFakeBalanceRPC(t, core.Anvil)
	setupHarnessCleanupRuntime(t, h, core.Anvil, false, rpcSrv.URL)

	var defaultResult, explicitResult string
	m := &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(req model.Request) (model.Outcome, error) {
			if !catalogHas(req, chainBalanceTool) {
				return model.Outcome{}, errors.New("chain_get_balance was not offered")
			}
			var historyText strings.Builder
			for _, msg := range req.History {
				historyText.WriteString(msg.Text)
				historyText.WriteByte('\n')
			}
			if !strings.Contains(historyText.String(), vault.MyWalletHandle) {
				return model.Outcome{}, fmt.Errorf("turn context missing %s: %q", vault.MyWalletHandle, historyText.String())
			}
			// Omit assets -> must default to all deployed/registered assets.
			return model.Outcome{Calls: []model.Call{{
				Name: chainBalanceTool,
				Args: []byte(`{"account":"[MY_WALLET]"}`),
			}}}, nil
		},
		func(req model.Request) (model.Outcome, error) {
			defaultResult = string(okData(t, req.History[len(req.History)-1].Result))
			// Second read explicitly picks a single asset -> must be honored.
			return model.Outcome{Calls: []model.Call{{
				Name: chainBalanceTool,
				Args: []byte(`{"account":"[MY_WALLET]","assets":["ETH"]}`),
			}}}, nil
		},
		func(req model.Request) (model.Outcome, error) {
			explicitResult = string(okData(t, req.History[len(req.History)-1].Result))
			return model.Outcome{Text: "Your balance is ready."}, nil
		},
	}}
	h.api.modelAdapter = m

	conv := newConversation(t, h)
	done := sendAndWait(t, h, conv, "whats my current balance", "req-bal-1")
	if done.State != "answered" {
		t.Fatalf("turn state = %+v, want answered", done)
	}
	var defOut, expOut struct {
		Applied struct {
			Assets []string `json:"assets"`
		} `json:"applied"`
		Balances []string `json:"balances"`
	}
	if err := json.Unmarshal([]byte(defaultResult), &defOut); err != nil {
		t.Fatalf("unmarshal default balance result %q: %v", defaultResult, err)
	}
	if len(defOut.Applied.Assets) < 2 || !slices.Contains(defOut.Applied.Assets, "ETH") || !slices.Contains(defOut.Applied.Assets, "USDC") {
		t.Fatalf("default balance read assets = %v, want all registered assets including ETH and USDC", defOut.Applied.Assets)
	}
	if !slices.Equal(defOut.Balances, []string{"1 ETH", "2.5 USDC"}) {
		t.Fatalf("default balances = %v, want [1 ETH 2.5 USDC]", defOut.Balances)
	}
	if err := json.Unmarshal([]byte(explicitResult), &expOut); err != nil {
		t.Fatalf("unmarshal explicit balance result %q: %v", explicitResult, err)
	}
	if !slices.Equal(expOut.Applied.Assets, []string{"ETH"}) || !slices.Equal(expOut.Balances, []string{"1 ETH"}) {
		t.Fatalf("explicit balance read = %+v, want only ETH", expOut)
	}
}

// Regression 2: chain_get_activity, chain_explain_tx, chain_get_lending_position,
// and chain_get_allowances honor model arguments and enforce thread.Resolver checks.
func TestHarnessCleanupReadAndAccountToolsHonorModelArgsAndResolver(t *testing.T) {
	ctx := t.Context()

	// Part A: chain_get_activity & chain_explain_tx
	txHash := sha256.Sum256([]byte("regression-tx-hash"))
	rawTx := fmt.Sprintf("0x%x", txHash)
	scope, catalog := walletReadTestScope(t, "Check Alice activity and "+rawTx, rawTx)
	for _, name := range []string{chainBalanceTool, chainActivityTool, chainExplainTxTool} {
		if !offered(catalog, name) {
			t.Fatalf("missing tool %s", name)
		}
	}
	aliceHandle := ""
	for handle, ent := range scope.ingress.Inventory.Addresses {
		if strings.HasPrefix(handle, "[CONTACT_") && ent.Address == aliceAddr {
			aliceHandle = handle
		}
	}
	if aliceHandle == "" {
		t.Fatal("missing Alice contact handle")
	}

	actReq, applied, err := scope.prepareRead(ctx, query.KindActivity, chainToolArgs{
		Account:      vault.MyWalletHandle,
		Asset:        "USDC",
		Since:        "2026-11-10",
		Until:        "2026-11-20",
		Counterparty: aliceHandle,
		OutgoingOnly: true,
	})
	if err != nil {
		t.Fatalf("prepareRead activity: %v", err)
	}
	if actReq.Asset != "USDC" || actReq.Counterparty != aliceAddr || !actReq.OutgoingOnly || applied.Counterparty != aliceHandle {
		t.Fatalf("activity args not honored: req=%+v applied=%+v", actReq, applied)
	}

	txReq, err := scope.chainRequest(ctx, query.KindExplainTx, chainToolArgs{Transaction: "[TX_1]"})
	if err != nil || txReq.Hash != txHash {
		t.Fatalf("explain tx = %x, %v", txReq.Hash, err)
	}
	var txErr turn.RecoverableError
	if _, err := scope.chainRequest(ctx, query.KindExplainTx, chainToolArgs{Transaction: "[TX_77]"}); !errors.As(err, &txErr) || txErr.Code != "unknown_tx" {
		t.Fatalf("unknown tx handle = %v, want RecoverableError(unknown_tx)", err)
	}

	// Part B: chain_get_lending_position & chain_get_allowances honor model assets arg
	_, posCatalog := accountReadScope(t, positionWorld(), "hello there")
	if !offered(posCatalog, chainLendingPositionTool) {
		t.Fatal("chain_get_lending_position not offered for non-keyword prompt")
	}
	posTool, _ := posCatalog.Lookup(chainLendingPositionTool)
	res, err := posTool.Exec(ctx, model.Call{Args: json.RawMessage(`{"assets":["WETH"]}`)})
	if err != nil || res.Status != turn.StatusOK {
		t.Fatalf("lending position with explicit assets: %+v, %v", res, err)
	}
	if !strings.Contains(string(res.Data), "WETH") || strings.Contains(string(res.Data), "WBTC") {
		t.Fatalf("lending position did not honor assets filter: %s", res.Data)
	}

	_, allowCatalog := accountReadScope(t, allowanceWorld(), "just chatting")
	if !offered(allowCatalog, chainAllowancesTool) {
		t.Fatal("chain_get_allowances not offered for non-keyword prompt")
	}
	allowTool, _ := allowCatalog.Lookup(chainAllowancesTool)
	allowRes, err := allowTool.Exec(ctx, model.Call{Args: json.RawMessage(`{"assets":["USDC"]}`)})
	if err != nil || allowRes.Status != turn.StatusOK {
		t.Fatalf("allowances with explicit assets: %+v, %v", allowRes, err)
	}
	if !strings.Contains(string(allowRes.Data), "USDC") || strings.Contains(string(allowRes.Data), "USDT") {
		t.Fatalf("allowances did not honor assets filter: %s", allowRes.Data)
	}
}

// Regression 3: web_search is offered without any "search" keyword, and is still
// strictly blocked by Resolver.CheckOutboundEgress and the native confirmation dialog.
// A refused query is a result the model reads; the turn goes on.
func TestHarnessCleanupWebSearchOfferedWithoutKeywordAndStillGated(t *testing.T) {
	h := newTestHarness(t)
	setupHarnessCleanupRuntime(t, h, core.Anvil, false, "")

	searchHit := false
	searchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		searchHit = true
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":[{"title":"Gas","url":"https://docs.example/gas","content":"20 gwei"}]}`))
	}))
	t.Cleanup(searchSrv.Close)
	setSearchURL(t, h, searchSrv.URL)

	prompter := &recordingDenyPrompter{Prompter: h.prompter}
	h.api.prompter = prompter

	var sawWebSearchOffered bool
	var refused, declined turn.Result
	// Turn 1: prompt deliberately avoids "search" keyword; attempt to leak [MY_WALLET]
	// is denied via CheckOutboundEgress BEFORE any confirm dialog, and the model reads why.
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(req model.Request) (model.Outcome, error) {
			sawWebSearchOffered = catalogHas(req, webSearchTool)
			return model.Outcome{Calls: []model.Call{{
				Name: webSearchTool,
				Args: []byte(`{"query":"ethereum gas for [MY_WALLET]"}`),
			}}}, nil
		},
		func(req model.Request) (model.Outcome, error) {
			refused = lastToolResult(t, req)
			return model.Outcome{Text: "I cannot search with your wallet in the query."}, nil
		},
	}}

	conv := newConversation(t, h)
	done1 := sendAndWait(t, h, conv, "What is gas doing today?", "req-web-1")
	if !sawWebSearchOffered {
		t.Fatal("web_search was not offered for prompt without search keyword")
	}
	if done1.State != "answered" || refused.Status != turn.StatusDenied || refused.Code != "query_holds_private_value" ||
		strings.Contains(refused.Message, "MY_WALLET") {
		t.Fatalf("egress leak turn = %+v, result %+v", done1, refused)
	}
	if len(prompter.titles) != 0 || searchHit {
		t.Fatalf("egress leak bypassed gate: confirm=%v searchHit=%v", prompter.titles, searchHit)
	}

	// Turn 2: clean query without "search" keyword reaches native OS confirm dialog -> user denies.
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(req model.Request) (model.Outcome, error) {
			return model.Outcome{Calls: []model.Call{{
				Name: webSearchTool,
				Args: []byte(`{"query":"current ethereum gas price"}`),
			}}}, nil
		},
		func(req model.Request) (model.Outcome, error) {
			declined = lastToolResult(t, req)
			return model.Outcome{Text: "Understood, I did not search the web."}, nil
		},
	}}
	done2 := sendAndWait(t, h, conv, "Any idea what gas fees look like?", "req-web-2")
	if done2.State != "answered" || declined.Status != turn.StatusDeclined {
		t.Fatalf("declined confirm turn = %+v, result %+v", done2, declined)
	}
	if len(prompter.titles) != 1 {
		t.Fatalf("confirm dialog called %d times (%v), want 1", len(prompter.titles), prompter.titles)
	}
	if searchHit {
		t.Fatal("search server was contacted despite user denial")
	}
}

// Regression 4: wallet_propose_transfer works from arbitrary phrasing and multi-turn
// context while thread.Resolver strictly blocks [EXT_ADDR_N], [PERSON_N], self-transfers,
// lookalikes, excluded registry contracts, and external chain [AMT_N] amounts.
func TestHarnessCleanupProposeWorksAcrossTurnsAndEnforcesResolverBlocks(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	setupHarnessCleanupRuntime(t, h, core.Anvil, true, "")

	// Add Alice as a saved contact.
	alice := core.Address{0xaa, 0xbb, 0xcc, 0x01}
	addedAlice, err := h.api.AddContact(ctx, AddContactRequest{Label: "Alice", Address: alice.Checksum()})
	if err != nil {
		t.Fatal(err)
	}

	// Build a multi-turn conversation: Turn 1 mentions Alice and 0.25 ETH; Turn 2 uses arbitrary phrasing ("go ahead").
	conv := newConversation(t, h)
	m := &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(req model.Request) (model.Outcome, error) {
			return model.Outcome{Text: "Got it, ready when you are."}, nil
		},
		func(req model.Request) (model.Outcome, error) {
			if !catalogHas(req, draftTransferTool) {
				return model.Outcome{}, errors.New("wallet_propose_transfer not offered on arbitrary phrasing")
			}
			// Extract the contact handle and amount handle from turn 1 history.
			all := req.System
			for _, msg := range req.History {
				all += "\n" + msg.Text
			}
			contact := findHandlePrefix(all, "[CONTACT_")
			amt := findHandlePrefix(all, "[AMT_")
			if contact == "" || amt == "" {
				return model.Outcome{}, fmt.Errorf("missing multi-turn handles contact=%q amt=%q in %q", contact, amt, all)
			}
			args := oneTransfer(contact, amt, "ETH", "")
			return model.Outcome{Calls: []model.Call{{Name: draftTransferTool, Args: args}}}, nil
		},
		func(req model.Request) (model.Outcome, error) {
			return model.Outcome{Text: "Queued for your review."}, nil
		},
	}}
	h.api.modelAdapter = m

	if done := sendAndWait(t, h, conv, "I owe Alice 0.25 ETH for dinner", "req-t1"); done.State != "answered" {
		t.Fatalf("turn 1 = %+v, want answered", done)
	}
	if done := sendAndWait(t, h, conv, "go ahead and queue that", "req-t2"); done.State != "proposed" {
		t.Fatalf("turn 2 = %+v, want proposed", done)
	}
	listed, err := h.api.ListPayments(ctx, ListPaymentsRequest{ConversationID: conv})
	if err != nil || len(listed.Proposals) != 1 {
		t.Fatalf("proposals = %+v, %v", listed, err)
	}
	if listed.Proposals[0].Recipient != alice.Checksum() || listed.Proposals[0].Amount != "0.25" {
		t.Fatalf("proposal = %+v, want Alice / 0.25 ETH", listed.Proposals[0])
	}

	// Now test strict Resolver rejections directly in a hosted scope on the same runtime.
	ownAddr := core.Address{0x12, 0x34}
	lookalike := alice
	lookalike[10] ^= 0x01 // Same prefix/suffix as Alice -> lookalike
	usdcMainnet, err := core.ParseAddress("0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48")
	if err != nil {
		t.Fatal(err)
	}

	conv2 := newConversation(t, h)
	coord, screened, err := h.api.screenUserTurn(ctx, conv2, 1,
		"Pay 1 ETH to "+ownAddr.Checksum()+" or "+lookalike.Checksum()+" or "+usdcMainnet.Checksum(),
		nil, h.api.detectorOverride, true)
	if err != nil {
		t.Fatal(err)
	}
	// Inject an external address [EXT_ADDR_1] and an external chain amount [AMT_N] into the vault.
	extAddr := core.Address{0xde, 0xad, 0xbe, 0xef}
	extHandle, err := coord.ScreenChainAddress(ctx, 1, extAddr)
	if err != nil {
		t.Fatal(err)
	}
	extAmtRef, err := coord.RegisterChainAmount(ctx, 1, "5 ETH", vault.AmountMeta{Asset: "ETH"})
	if err != nil {
		t.Fatal(err)
	}
	extAmtHandle := extAmtRef.Handle()
	trustedAmtHandle, err := coord.RegisterTypedAmount(ctx, 1, "1")
	if err != nil {
		t.Fatal(err)
	}
	aliceRef, err := coord.RegisterTrustedContact(ctx, alice, addedAlice.Contacts[0].ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	aliceTrustedHandle := aliceRef.Handle()

	var lookalikeHandle string
	for _, ent := range coord.Snapshot().Entries {
		if ent.Kind != vault.KindAddress {
			continue
		}
		addr, parseErr := ent.Address()
		if parseErr != nil {
			continue
		}
		if addr == lookalike {
			lookalikeHandle = ent.Handle
		}
	}
	if lookalikeHandle == "" || trustedAmtHandle == "" {
		t.Fatalf("missing test handles lookalike=%q amt=%q", lookalikeHandle, trustedAmtHandle)
	}

	hostedScope := &toolScope{
		api: h.api, turnID: "turn-reject-hosted", seq: 1,
		privacy: coord, screened: screened,
		wallet: ownAddr, hasWallet: true, out: newResultBuilder(thread.ModeHostedStrict, coord, 1),
	}
	if _, err := hostedScope.catalog(ctx); err != nil {
		t.Fatal(err)
	}
	localScope := &toolScope{
		api: h.api, turnID: "turn-reject-local", seq: 1,
		privacy: coord, screened: screened,
		wallet: ownAddr, hasWallet: true, out: newResultBuilder(thread.ModeLocalStandard, coord, 1),
	}
	if _, err := localScope.catalog(ctx); err != nil {
		t.Fatal(err)
	}

	rejectCases := []struct {
		name  string
		scope *toolScope
		to    string
		amt   string
	}{
		{"external_addr", hostedScope, extHandle, trustedAmtHandle},
		{"person_handle", hostedScope, "[PERSON_1]", trustedAmtHandle},
		{"self_my_wallet", hostedScope, vault.MyWalletHandle, trustedAmtHandle},
		{"self_own_addr_raw", localScope, ownAddr.Checksum(), "1"},
		{"lookalike_addr", hostedScope, lookalikeHandle, trustedAmtHandle},
		{"registry_contract_hosted", hostedScope, usdcMainnet.Checksum(), trustedAmtHandle},
		{"registry_contract_local", localScope, usdcMainnet.Checksum(), "1"},
		{"external_chain_amount", hostedScope, aliceTrustedHandle, extAmtHandle},
	}
	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			raw := oneTransfer(tc.to, tc.amt, "ETH", "")
			if _, err := tc.scope.draftTransfer(ctx, raw); err == nil {
				t.Fatalf("propose(%s) unexpectedly succeeded", tc.name)
			}
		})
	}
}

// Regression 5: the tool list stays byte-identical across the steps of a turn. A search after
// a chain read stays listed and the policy denies it, so the model reads why.
func TestHarnessCleanupToolSchemasStayByteIdenticalAcrossSteps(t *testing.T) {
	h := newTestHarness(t)
	rpcSrv, _ := newFakeBalanceRPC(t, core.Anvil)
	setupHarnessCleanupRuntime(t, h, core.Anvil, true, rpcSrv.URL)
	setSearchURL(t, h, "http://127.0.0.1:18080")
	prompter := &recordingDenyPrompter{Prompter: h.prompter}
	h.api.prompter = prompter

	var catalogs [][]model.Tool
	var searched turn.Result
	m := &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(req model.Request) (model.Outcome, error) {
			catalogs = append(catalogs, req.Catalog)
			return model.Outcome{Calls: []model.Call{{
				Name: chainBalanceTool,
				Args: []byte(`{"account":"[MY_WALLET]","assets":["ETH"]}`),
			}}}, nil
		},
		func(req model.Request) (model.Outcome, error) {
			catalogs = append(catalogs, req.Catalog)
			return model.Outcome{Calls: []model.Call{{Name: webSearchTool, Args: []byte(`{"query":"eth gas"}`)}}}, nil
		},
		func(req model.Request) (model.Outcome, error) {
			catalogs = append(catalogs, req.Catalog)
			searched = lastToolResult(t, req)
			return model.Outcome{Text: "Balance checked."}, nil
		},
	}}
	h.api.modelAdapter = m

	conv := newConversation(t, h)
	if done := sendAndWait(t, h, conv, "whats my balance?", "req-schema-1"); done.State != "answered" {
		t.Fatalf("turn state = %+v, want answered", done)
	}
	if len(catalogs) != 3 {
		t.Fatalf("recorded %d steps, want 3", len(catalogs))
	}
	first, err := json.Marshal(catalogs[0])
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(catalogs[0], func(tool model.Tool) bool { return tool.Name == webSearchTool }) {
		t.Fatal("web_search missing on step 1")
	}
	for i, cat := range catalogs[1:] {
		if got, _ := json.Marshal(cat); !bytes.Equal(got, first) {
			t.Fatalf("tool list of step %d changed:\nstep1=%s\nstep%d=%s", i+2, first, i+2, got)
		}
	}
	if searched.Status != turn.StatusDenied || searched.Code != turn.CodeSearchNotFirst || len(prompter.titles) != 0 {
		t.Fatalf("search after a chain read = %+v, dialogs %v", searched, prompter.titles)
	}
}

// TestPR19ReviewFixesRegressions covers all four PR #19 review fixes end-to-end:
//  1. Hosted propose rejects a fiat amount ($50) as ETH with currency_unit_mismatch (spec 7.2).
//  2. Propose resolves a ContactChoice-bound [PERSON_N] alias via s.aliasBindings.
//  3. Bad/untrusted handles in read tools return RecoverableError so the model recovers in-turn.
//  4. web_search is blocked after a taint or chain read (both in Allowed and searchWeb).
func TestPR19ReviewFixesRegressions(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	setupHarnessCleanupRuntime(t, h, core.Anvil, true, "")
	h.api.detectorOverride = &lexiconDetector{surfaces: map[string]vault.Kind{"Sam": vault.KindPerson}}

	// Two contacts named Sam/Sam Lee force a ContactChoice dialog binding [PERSON_1] -> [CONTACT_N].
	if _, err := h.api.AddContact(ctx, AddContactRequest{Label: "Sam", Address: aliceAddr.Checksum()}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.api.AddContact(ctx, AddContactRequest{Label: "Sam Lee", Address: bobSmithAddr.Checksum()}); err != nil {
		t.Fatal(err)
	}
	samID := contactID(t, h, "Sam")

	// #2: the model proposes 5 USDC to the bound [PERSON_1] contact -> proposed.
	conv := newConversation(t, h)
	reqText := func(req model.Request) string {
		var b strings.Builder
		for _, msg := range req.History {
			b.WriteString(msg.Text)
			b.WriteByte('\n')
		}
		return b.String()
	}
	m := &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(req model.Request) (model.Outcome, error) {
			txt := reqText(req)
			toH := findHandlePrefix(txt, "[CONTACT_")
			if toH == "" {
				toH = findHandlePrefix(txt, "[PERSON_")
			}
			amtH := findHandlePrefix(txt, "[AMT_")
			return model.Outcome{Calls: []model.Call{{
				Name: draftTransferTool,
				Args: oneTransfer(toH, amtH, "USDC", ""),
			}}}, nil
		},
		func(req model.Request) (model.Outcome, error) {
			return model.Outcome{Text: "The payment to Sam waits for your review."}, nil
		},
	}}
	h.api.modelAdapter = m

	// User selects Sam via ContactChoice (Choices).
	res, err := h.api.SendChat(ctx, SendChatRequest{
		ConversationID: conv,
		RequestID:      "req-pr19-12",
		Text:           "Pay Sam 5 USDC",
		Choices:        []LabelChoice{{Mention: "Sam", ContactID: samID}},
	})
	if err != nil || res.TurnID == "" {
		t.Fatalf("SendChat with LabelChoice = (%+v, %v)", res, err)
	}
	done := h.notifier.waitDone(t)
	if done.State != "proposed" {
		t.Fatalf("ContactChoice payment turn = %+v, want proposed", done)
	}
	out, err := h.api.ListPayments(ctx, ListPaymentsRequest{ConversationID: conv})
	if err != nil || len(out.Proposals) != 1 || out.Proposals[0].Recipient != aliceAddr.Checksum() || out.Proposals[0].Asset != "USDC" {
		t.Fatalf("proposals = %+v, %v", out, err)
	}

	// #2b: Also directly verify propose() resolves a bound [PERSON_N] alias in s.aliasBindings.
	convBound := newConversation(t, h)
	coordBound, err := thread.Open(ctx, h.store, convBound, thread.Config{Mode: thread.ModeLocalStandard})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := coordBound.BindWallet(ctx, core.Address{0x12, 0x34}, 1); err != nil {
		t.Fatal(err)
	}
	samRef, err := coordBound.RegisterTrustedContact(ctx, aliceAddr, samID, 1)
	if err != nil {
		t.Fatal(err)
	}
	startTestTurn(t, h, convBound, "turn-bound-person", "Pay [PERSON_1] 5 USDC")
	boundScope := &toolScope{
		api:           h.api,
		privacy:       coordBound,
		out:           newResultBuilder(thread.ModeLocalStandard, coordBound, 1),
		turnID:        "turn-bound-person",
		seq:           1,
		aliasBindings: map[string]aliasBinding{"[PERSON_1]": {Contact: samRef}},
	}
	if _, err := boundScope.draftTransfer(ctx, oneTransfer("[PERSON_1]", "5", "USDC", "")); err != nil {
		t.Fatalf("propose(bound [PERSON_1]) = %v, want nil", err)
	}

	// #1: a fiat amount ($50) passed as ETH is refused with currency_unit_mismatch.
	var sawFiatErr bool
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(req model.Request) (model.Outcome, error) {
			txt := reqText(req)
			addrH := findHandlePrefix(txt, "[ADDR_")
			amtH := findHandlePrefix(txt, "[AMT_")
			return model.Outcome{Calls: []model.Call{{
				Name: draftTransferTool,
				Args: oneTransfer(addrH, amtH, "ETH", ""),
			}}}, nil
		},
		func(req model.Request) (model.Outcome, error) {
			for _, msg := range req.History {
				if strings.Contains(string(msg.Result), "currency_unit_mismatch") {
					sawFiatErr = true
				}
			}
			return model.Outcome{Text: "Please specify an exact ETH amount."}, nil
		},
	}}
	convFiat := newConversation(t, h)
	recipient := core.Address{0x44, 0x55}
	if done := sendAndWait(t, h, convFiat, "Send $50 of ETH to "+recipient.Checksum(), "req-pr19-fiat"); done.State != "answered" || !sawFiatErr {
		t.Fatalf("fiat turn = %+v, sawFiatErr=%v", done, sawFiatErr)
	}

	// #3: Bad handle in chain_get_balance returns RecoverableError so model recovers in the same turn.
	var sawUntrustedErr bool
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(req model.Request) (model.Outcome, error) {
			return model.Outcome{Calls: []model.Call{{
				Name: chainBalanceTool,
				Args: []byte(`{"account":"[ADDR_999]"}`),
			}}}, nil
		},
		func(req model.Request) (model.Outcome, error) {
			for _, msg := range req.History {
				if strings.Contains(string(msg.Result), "untrusted_handle") {
					sawUntrustedErr = true
				}
			}
			return model.Outcome{Text: "That address is not in the conversation."}, nil
		},
	}}
	convRead := newConversation(t, h)
	if done := sendAndWait(t, h, convRead, "Check balance of unknown account", "req-pr19-3"); done.State != "answered" || !sawUntrustedErr {
		t.Fatalf("bad handle recovery turn = %+v, sawUntrustedErr=%v", done, sawUntrustedErr)
	}

	// #4: the policy denies a search after a chain read.
	if d := turn.Decide(searchSpec, nil, turn.Flags{PrivateRead: true}, turn.TurnUser, false); d.Answer != turn.Deny || d.Code != turn.CodeSearchNotFirst {
		t.Fatalf("search after chain read = %+v, want the search_not_first denial", d)
	}
}

// catalogHas reports whether a model request lists the tool called name.
func catalogHas(req model.Request, name string) bool {
	return slices.ContainsFunc(req.Catalog, func(tool model.Tool) bool { return tool.Name == name })
}

// okData is the data of an ok tool result as the model read it.
func okData(t *testing.T, raw json.RawMessage) json.RawMessage {
	t.Helper()
	var res turn.Result
	if err := json.Unmarshal(raw, &res); err != nil || res.Status != turn.StatusOK {
		t.Fatalf("tool result %s is not ok: %v", raw, err)
	}
	return res.Data
}

// lastToolResult is the last tool result in a model request.
func lastToolResult(t *testing.T, req model.Request) turn.Result {
	t.Helper()
	for i := len(req.History) - 1; i >= 0; i-- {
		if msg := req.History[i]; msg.Role == model.RoleTool {
			var res turn.Result
			if err := json.Unmarshal(msg.Result, &res); err != nil {
				t.Fatal(err)
			}
			return res
		}
	}
	t.Fatalf("no tool result in %+v", req.History)
	return turn.Result{}
}

func findHandlePrefix(text, prefix string) string {
	idx := strings.Index(text, prefix)
	if idx < 0 {
		return ""
	}
	end := strings.IndexByte(text[idx:], ']')
	if end < 0 {
		return ""
	}
	return text[idx : idx+end+1]
}
