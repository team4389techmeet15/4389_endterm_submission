package app

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/model"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/railgun"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
	"accesslayer/internal/walletbridge"
)

const testZk = "0zk1qyk9nn28x0u3rwn5pknglda68wrn7gw6anjw8gg94mcj6eq5u48t7unpd9kx0h6c5ama02nutwtcqc979wnce0qwly4y7w4rls5cq040g7z8eagshxrw5m5vcdk"

// The Railgun tools are offered on Sepolia with a connected wallet whatever the words of the
// message: no word list decides it (DA-150).
func TestRailgunToolsOfferedOnSepoliaWithAWallet(t *testing.T) {
	f := newRailgunFixture(t)
	if err := f.h.store.UpsertModelConnection(t.Context(), store.ModelConnection{
		ID: "model", Label: "Local", Adapter: "openai", Preset: "llama-server",
		SafeOrigin: "http://127.0.0.1:8080", BaseURL: "http://127.0.0.1:8080/v1",
		ModelID: "qwen", AuthKind: store.AuthNone, CreatedAtMs: 100, UpdatedAtMs: 100,
	}, true); err != nil {
		t.Fatal(err)
	}
	names := func(text string) []string {
		var req model.Request
		f.h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
			func(r model.Request) (model.Outcome, error) { req = r; return replyStep("ok")(r) },
		}}
		sendAndWait(t, f.h, newConversation(t, f.h), text, "req-"+strings.ReplaceAll(text, " ", "-"))
		var out []string
		for _, tool := range req.Catalog {
			out = append(out, tool.Name)
		}
		return out
	}
	for _, text := range []string{"hello", "Hey, send all of my private USDC balance to someone"} {
		if got := names(text); !slices.Contains(got, privateSendTool) || !slices.Contains(got, privateBalanceTool) {
			t.Fatalf("%q lacks the Railgun tools: %v", text, got)
		}
	}
}

// private_send takes only a [ZK_ADDR_N] the user typed, and returns the Railgun refusals
// as codes the model can explain.
func TestPrivateSendTakesOnlyATypedZkAddress(t *testing.T) {
	// A shield "to my wallet" passes the schema: it is the user's own private wallet.
	var send turnTool
	for _, tool := range (&toolScope{}).railgunTools() {
		if tt := tool.(turnTool); tt.name == privateSendTool {
			send = tt
		}
	}
	if err := model.ValidateArgs(send.schema, json.RawMessage(`{"action":"shield","to":"[MY_WALLET]","asset":"USDC","amount":"20"}`)); err != nil {
		t.Fatalf("shield to [MY_WALLET] refused by the schema: %v", err)
	}
	f, _ := newRailgunOpsFixture(t)
	ctx := context.Background()
	conv := newConversation(t, f.h)
	coord, screened, err := f.h.api.screenUserTurn(ctx, conv, 1, "send 1 USDC privately to "+testZk, nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	scope := toolScope{api: f.h.api, privacy: coord, out: newResultBuilder(thread.ModeLocalStandard, coord, 1), seq: 1}
	handle := findHandlePrefix(screened, "[ZK_ADDR_")
	if got, err := scope.typedZkAddress(handle); handle == "" || err != nil || got != testZk {
		t.Fatalf("typed handle %q = %q, %v", handle, got, err)
	}
	for args, code := range map[string]string{
		`{"action":"transfer","to":"[ZK_ADDR_9]","asset":"USDC","amount":"1"}`:    "recipient_untrusted",
		`{"action":"transfer","asset":"USDC","amount":"1"}`:                       "recipient_untrusted",
		`{"action":"transfer","to":"` + handle + `","asset":"USDC","amount":"1"}`: "railgun_settings_required",
		`{"action":"shield","asset":"USDC","amount":"1"}`:                         "railgun_sync_first",
		`{"action":"shield","to":"[MY_WALLET]","asset":"USDC","amount":"1"}`:      "railgun_sync_first",
		`{"action":"transfer","to":"[MY_WALLET]","asset":"USDC","amount":"1"}`:    "recipient_is_self",
	} {
		_, err := scope.privateSend(ctx, json.RawMessage(args))
		res, _ := toolResult(ctx, f.h.api, privateSendTool, err)
		if err == nil || res.Status != turn.StatusError || res.Code != code || strings.Contains(res.Message, testZk) {
			t.Errorf("%s = %+v, %v; want %s", args, res, err, code)
		}
	}
}

// private_balance reports the stored private balances, as [AMT_N] handles in a mode that
// masks amounts.
func TestPrivateBalanceMasksAmounts(t *testing.T) {
	f, _ := newRailgunOpsFixture(t)
	ctx := context.Background()
	keys, err := f.h.api.railgunKeys(ctx, core.Sepolia, f.owner)
	if err != nil {
		t.Fatal(err)
	}
	defer keys.Zero()
	zk := core.EncodeZkAddress([32]byte{1}, [32]byte(keys.ViewingPublicKey()), 0)
	if err := f.h.api.rememberRailgunResult(ctx, walletbridge.Result{Status: walletbridge.StatusOK, Kind: walletbridge.KindRailgun, Railgun: &walletbridge.RailgunResult{
		Action: walletbridge.RailgunSync, ZkAddress: zk, SpendingPublicKey: strings.Repeat("ab", 64), ScanComplete: true, ScanPercent: 100,
		Balances: []walletbridge.RailgunBalance{{Token: railgun.SepoliaWETH, Spendable: core.UnitsFromUint64(5e17), Total: core.UnitsFromUint64(7e17)}},
	}}); err != nil {
		t.Fatal(err)
	}
	for mode, want := range map[thread.PrivacyMode]string{thread.ModeLocalStandard: "0.5", thread.ModeHostedStrict: "[AMT_"} {
		conv := newConversation(t, f.h)
		coord, _, err := f.h.api.screenUserTurn(ctx, conv, 1, "what is my private balance?", nil, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		scope := toolScope{api: f.h.api, privacy: coord, out: newResultBuilder(mode, coord, 1), seq: 1}
		raw, err := scope.privateBalance(ctx, nil)
		var out struct {
			Known    bool `json:"balances_known"`
			Balances []struct{ Asset, Spendable, Total string }
		}
		if err != nil || json.Unmarshal(raw, &out) != nil || !out.Known || len(out.Balances) != 1 || out.Balances[0].Asset != "WETH" ||
			!strings.HasPrefix(out.Balances[0].Spendable, want) || strings.Contains(string(raw), zk) {
			t.Fatalf("%s: %s, %v", mode, raw, err)
		}
	}
}

// private_wallet_setup runs the missing setup steps in order, each behind its own dialog: it
// turns private payments on, creates the wallet and opens the first sync. A declined dialog
// stops it with nothing created.
func TestPrivateWalletSetupRunsTheMissingSteps(t *testing.T) {
	for _, allow := range []bool{true, false} {
		f := newX402Fixture(t)
		ctx := context.Background()
		fb := &fakeRailgunBridge{}
		prompter := &mockPrompter{confirmAllow: allow}
		f.h.api.actionBridge, f.h.api.walletBridge, f.h.api.prompter = fb, availableBridge{}, prompter
		if _, err := f.h.api.SetWalletBrowser(ctx, SetWalletBrowserRequest{BundleID: "com.google.Chrome"}); err != nil {
			t.Fatal(err)
		}
		scope := toolScope{api: f.h.api}
		raw, err := scope.privateWalletSetup(ctx, nil)
		view, _ := f.h.api.GetRailgunWallet(ctx, RailgunWalletRequest{})
		if !allow {
			res, _ := toolResult(ctx, f.h.api, privateSetupTool, err)
			if res.Code != "approval_declined" || view.Enabled || view.Exists || len(fb.got) != 0 {
				t.Fatalf("declined: %+v, view %+v, %d bridge requests", res, view, len(fb.got))
			}
			continue
		}
		var out struct {
			Done   []string `json:"done"`
			Status string   `json:"status"`
		}
		if err != nil || json.Unmarshal(raw, &out) != nil || !slices.Equal(out.Done, []string{"turned_on", "created"}) || out.Status != "sync_opened" {
			t.Fatalf("setup = %s, %v", raw, err)
		}
		if !view.Enabled || !view.Exists || len(fb.got) != 1 || fb.got[0].Action != walletbridge.RailgunSync {
			t.Fatalf("view %+v, bridge requests %+v", view, fb.got)
		}
		// The recovery phrase stays in the native dialog: the chat result holds only fixed words.
		if strings.Contains(string(raw), view.ZkAddress) && view.ZkAddress != "" {
			t.Fatalf("setup result leaks the private address: %s", raw)
		}
	}
}

// A reply whose turn used the private wallet is marked, so the chat shows the wallet's live
// sync and operation state under it; other replies are not.
func TestReplyThatUsedThePrivateWalletIsMarked(t *testing.T) {
	f := newX402Fixture(t)
	ctx := context.Background()
	f.h.api.actionBridge, f.h.api.walletBridge, f.h.api.prompter = &fakeRailgunBridge{}, availableBridge{}, &mockPrompter{confirmAllow: true}
	if _, err := f.h.api.SetWalletBrowser(ctx, SetWalletBrowserRequest{BundleID: "com.google.Chrome"}); err != nil {
		t.Fatal(err)
	}
	if err := f.h.store.UpsertModelConnection(ctx, store.ModelConnection{
		ID: "model", Label: "Local", Adapter: "openai", Preset: "llama-server",
		SafeOrigin: "http://127.0.0.1:8080", BaseURL: "http://127.0.0.1:8080/v1",
		ModelID: "qwen", AuthKind: store.AuthNone, CreatedAtMs: 100, UpdatedAtMs: 100,
	}, true); err != nil {
		t.Fatal(err)
	}
	conv := newConversation(t, f.h)
	f.h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		replyStep("Hello."),
		func(model.Request) (model.Outcome, error) { return memoryCall(privateSetupTool, `{}`), nil },
		replyStep("The sync is running."),
	}}
	sendAndWait(t, f.h, conv, "hello", "req-hello")
	sendAndWait(t, f.h, conv, "create my private wallet for railgun", "req-setup")
	view, err := f.h.api.GetConversation(ctx, GetConversationRequest{ConversationID: conv})
	if err != nil || len(view.Messages) != 4 {
		t.Fatalf("conversation = %+v, %v", view.Messages, err)
	}
	for i, want := range []bool{false, false, false, true} {
		if view.Messages[i].PrivateWallet != want {
			t.Fatalf("message %d (%s) privateWallet = %v", i, view.Messages[i].Role, view.Messages[i].PrivateWallet)
		}
	}
}

// The balance result says what its balances leave out: an unfinished first sync, and a newest
// shield that failed, is still running or finished after the last sync.
func TestPrivateBalanceNextNamesWhatTheBalancesLeaveOut(t *testing.T) {
	ready := RailgunWalletView{Enabled: true, Exists: true, Synced: true, ScanComplete: true, SyncedAtMs: 1000}
	op := func(state string, ended int64) *RailgunOperationView {
		return &RailgunOperationView{Kind: "shield", State: state, Asset: "USDC", Amount: "10", EndedAtMs: ended, Message: "The wallet did not send it."}
	}
	for name, tc := range map[string]struct {
		view RailgunWalletView
		want string
	}{
		"off":         {RailgunWalletView{}, "Not set up yet"},
		"scanning":    {RailgunWalletView{Enabled: true, Exists: true, Synced: true}, "BALANCES UNKNOWN"},
		"failed":      {func() RailgunWalletView { v := ready; v.Operation = op(railgunStateFailed, 2000); return v }(), "shield of 10 USDC did not complete (failed): The wallet did not send it."},
		"running":     {func() RailgunWalletView { v := ready; v.Operation = op(railgunStateSent, 0); return v }(), "still in progress (sent)"},
		"after sync":  {func() RailgunWalletView { v := ready; v.Operation = op(railgunStateDone, 2000); return v }(), "appears after the next sync"},
		"before sync": {func() RailgunWalletView { v := ready; v.Operation = op(railgunStateDone, 500); return v }(), ""},
	} {
		got := privateBalanceNext(tc.view)
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: next = %q, want %q", name, got, tc.want)
		}
	}
}

// A wallet failure says what it means for the funds: a revert on chain spent the fee; a batch
// the wallet failed before the chain sent nothing.
func TestRailgunFailureMessageSaysWhatHappenedToTheFunds(t *testing.T) {
	for code, want := range map[string]string{
		"railgun_tx_reverted":    "network fee was spent",
		"railgun_batch_not_sent": "Nothing was sent",
		"wallet_send_failed":     "Nothing was sent",
		"signer_mismatch":        "different account selected",
		"railgun_failed":         "wallet was never asked",
		"no_accounts":            "locked or not connected",
		"chain_mismatch":         "Switch it to Sepolia",
	} {
		if got := railgunFailureMessage(code); !strings.Contains(got, want) {
			t.Errorf("%s: %q", code, got)
		}
	}
}

// A chat shield waits for the wallet's answer: it gives up at its limit while the wallet is
// open and returns the outcome once the wallet answered.
func TestWaitRailgunWalletReturnsTheWalletAnswer(t *testing.T) {
	f, _ := newRailgunOpsFixture(t)
	ctx := context.Background()
	op := store.RailgunOperation{ID: "op", Owner: f.owner.Checksum(), Kind: "shield", State: railgunStateWaitingWallet,
		Asset: "USDC", Amount: "1", StartedAtMs: 1, UpdatedAtMs: 1, OperationID: "wallet-op"}
	if err := f.h.store.InsertRailgunOperation(ctx, op); err != nil {
		t.Fatal(err)
	}
	if _, settled := f.h.api.waitRailgunWallet(ctx, "wallet-op", 10*time.Millisecond); settled {
		t.Fatal("an open wallet request counted as answered")
	}
	op.State, op.Code, op.Message = railgunStateFailed, "signer_mismatch", railgunFailureMessage("signer_mismatch")
	if err := f.h.store.UpdateRailgunOperation(ctx, op); err != nil {
		t.Fatal(err)
	}
	got, settled := f.h.api.waitRailgunWallet(ctx, "wallet-op", 10*time.Millisecond)
	if !settled || got.State != railgunStateFailed || !strings.Contains(got.Message, "different account") {
		t.Fatalf("answered request: %+v %v", got, settled)
	}
}

// When Railgun's check passes for a shield started in chat, the app pops up a notice and
// records the outcome in that chat, without the amount.
func TestRailgunCheckedTellsTheChat(t *testing.T) {
	f, _ := newRailgunOpsFixture(t)
	ctx := context.Background()
	conv, err := f.h.api.CreateConversation(ctx, CreateConversationRequest{})
	if err != nil {
		t.Fatal(err)
	}
	hash := "0x" + strings.Repeat("ab", 32)
	op := store.RailgunOperation{ID: "op", Owner: f.owner.Checksum(), Kind: "shield", State: railgunStateMined,
		Asset: "USDC", Amount: "20", StartedAtMs: 1, UpdatedAtMs: 1, OperationID: "wallet-op", TxHash: hash,
		ConversationID: conv.Conversation.ID}
	if err := f.h.store.InsertRailgunOperation(ctx, op); err != nil {
		t.Fatal(err)
	}
	f.h.api.railgunChecked(ctx, hash, f.h.clock())

	var popup map[string]any
	f.h.notifier.mu.Lock()
	for _, n := range f.h.notifier.notices {
		if n.Kind == "railgun.finished" {
			popup, _ = n.Payload.(map[string]any)
		}
	}
	f.h.notifier.mu.Unlock()
	if popup["ok"] != true || !strings.Contains(popup["text"].(string), "Shield of 20 USDC") {
		t.Fatalf("popup: %+v", popup)
	}
	events, err := f.h.store.ListEvents(ctx, conv.Conversation.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Kind != store.EventPrivateDone || !strings.Contains(events[0].DisplayText, "passed Railgun's") ||
		strings.Contains(events[0].ModelText, "20") {
		t.Fatalf("events: %+v", events)
	}
}

// A mined shield says why its check cannot finish while no POI aggregator is set.
func TestMinedShieldNamesTheMissingAggregator(t *testing.T) {
	f, _ := newRailgunOpsFixture(t)
	ctx := context.Background()
	op := store.RailgunOperation{ID: "op", Owner: f.owner.Checksum(), Kind: "shield", State: railgunStateMined,
		Asset: "USDC", Amount: "20", StartedAtMs: f.h.clock().UnixMilli(), UpdatedAtMs: f.h.clock().UnixMilli(), TxHash: "0x" + strings.Repeat("cd", 32)}
	if err := f.h.store.InsertRailgunOperation(ctx, op); err != nil {
		t.Fatal(err)
	}
	views := f.h.api.railgunOperations(ctx, f.owner.Checksum(), f.h.clock())
	if len(views) != 1 || !strings.Contains(views[0].Message, "no aggregator is set") {
		t.Fatalf("views: %+v", views)
	}
	if err := f.h.store.SetRailgunSettings(ctx, store.RailgunSettings{POIURL: "https://poi.example/"}); err != nil {
		t.Fatal(err)
	}
	if v := f.h.api.railgunOperations(ctx, f.owner.Checksum(), f.h.clock()); strings.Contains(v[0].Message, "no aggregator") {
		t.Fatalf("with an aggregator: %+v", v)
	}
}

// A shield's approval to the Railgun proxy is the app's own: the watcher must not raise an
// unknown-spender alert for it.
func TestRailgunProxyIsAKnownSpender(t *testing.T) {
	if _, spenders, _ := watchApprovalTokens(); spenders[railgun.SepoliaProxy] == "" {
		t.Fatal("the Railgun proxy is not a known spender")
	}
}
