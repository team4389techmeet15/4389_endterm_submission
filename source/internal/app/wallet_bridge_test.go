package app

import (
	"context"
	"strings"
	"sync"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/store"
)

type unavailableBridge struct{}

func (unavailableBridge) Available() bool           { return false }
func (unavailableBridge) UnavailableReason() string { return "port in use" }
func (unavailableBridge) StartConnect(context.Context, string) (WalletOperationInfo, error) {
	return WalletOperationInfo{}, NewError("bridge_unavailable", "port in use")
}
func (unavailableBridge) StartSwitch(context.Context, string, core.ChainID, string) (WalletOperationInfo, error) {
	return WalletOperationInfo{}, NewError("bridge_unavailable", "port in use")
}
func (unavailableBridge) Cancel(context.Context) error          { return nil }
func (unavailableBridge) ActiveOperation() *WalletOperationInfo { return nil }

func TestBridgeUnavailableLeavesChatAndWatchOnlyUsable(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	h.api.walletBridge = unavailableBridge{}

	if _, err := h.api.ConnectWallet(ctx, ConnectWalletRequest{}); apiCode(err) != "bridge_unavailable" {
		t.Fatalf("ConnectWallet err = %v, want bridge_unavailable", err)
	}
	view, err := h.api.GetWalletState(ctx, GetWalletStateRequest{})
	if err != nil || view.BridgeAvailable || view.BridgeUnavailableNote == "" {
		t.Fatalf("GetWalletState = %+v, %v", view, err)
	}
	if _, err := h.api.SetWatchAddress(ctx, SetWatchAddressRequest{Address: "0x52908400098527886e0f7030069857d2e4169ee7"}); err != nil {
		t.Fatalf("SetWatchAddress with bridge down: %v", err)
	}

	activateLoopbackModel(t, h, newLoopbackModelServer(t))
	conv, err := h.api.CreateConversation(ctx, CreateConversationRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.api.SendChat(ctx, SendChatRequest{ConversationID: conv.Conversation.ID, Text: "hello", RequestID: "r1"}); err != nil {
		t.Fatalf("SendChat with bridge down: %v", err)
	}
	if done := h.notifier.waitDone(t); done.Status != "complete" {
		t.Fatalf("chat.done = %+v", done)
	}
}

func TestBridgeRecorderNotifiesEveryOutcomeAndPersistsOnlyOK(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	record := NewBridgeRecorder(h.api)

	if err := record(ctx, WalletBridgeResult{OperationID: "op1", Kind: "switch", Status: "unrecognized_chain", TargetChainID: 31337, ErrorCode: "4902"}); err != nil {
		t.Fatal(err)
	}
	if ws, _ := h.store.GetWalletState(ctx); ws != nil {
		t.Fatalf("non-ok result persisted wallet state: %+v", ws)
	}
	addr, _ := core.ParseAddress("0x52908400098527886E0F7030069857D2E4169EE7")
	if err := record(ctx, WalletBridgeResult{OperationID: "op2", Kind: "connect", Status: "ok", Address: &addr, ChainID: 1}); err != nil {
		t.Fatal(err)
	}
	ws, _ := h.store.GetWalletState(ctx)
	if ws == nil || ws.ReportedChainID == nil || *ws.ReportedChainID != 1 {
		t.Fatalf("ok result on chain 1 must be stored as an observation: %+v", ws)
	}

	h.notifier.mu.Lock()
	defer h.notifier.mu.Unlock()
	var statuses []string
	for _, n := range h.notifier.notices {
		if r, ok := n.Payload.(WalletResultNotice); ok && n.Kind == "wallet.result" {
			statuses = append(statuses, r.Status+":"+r.ErrorCode)
		}
	}
	if strings.Join(statuses, ",") != "unrecognized_chain:4902,ok:" {
		t.Fatalf("wallet.result notices = %v", statuses)
	}
}

// Dialog text is built in Go from constants and validated values. Free text the WebView
// supplies (labels, names) must never reach a native dialog.
func TestNativeDialogsNeverEchoWebViewFreeText(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	srv := newLoopbackModelServer(t)
	const marker = "WEBVIEW-LABEL-MARKER"
	draft := ModelDraftRequest{Preset: "llama-server", BaseURL: srv.URL + "/v1", ModelID: "qwen-test", Label: marker, SetDefault: true}
	res, err := h.api.TestModelDraft(ctx, draft)
	if err != nil {
		t.Fatal(err)
	}
	draft.DraftID, draft.Revision = res.DraftID, res.Revision
	act, err := h.api.ActivateModel(ctx, draft)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.api.SetDefaultModel(ctx, SetDefaultModelRequest{ConnectionID: act.Connection.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.api.RemoveModel(ctx, RemoveModelRequest{ConnectionID: act.Connection.ID}); err != nil {
		t.Fatal(err)
	}
	h.prompter.mu.Lock()
	defer h.prompter.mu.Unlock()
	if len(h.prompter.confirmReqs) < 3 {
		t.Fatalf("expected activation, default and removal confirmations, got %d", len(h.prompter.confirmReqs))
	}
	for _, req := range h.prompter.confirmReqs {
		all := req.Title + req.Message + req.Detail + req.ConfirmLabel + req.CancelLabel
		if strings.Contains(all, marker) {
			t.Fatalf("native dialog echoed WebView label: %+v", req)
		}
	}
}

// switchRecorder is a bridge that records each switch it is asked to start.
type switchRecorder struct {
	mu       sync.Mutex
	switches []switchCall
}

type switchCall struct {
	chain    core.ChainID
	localRPC string
}

func (*switchRecorder) Available() bool           { return true }
func (*switchRecorder) UnavailableReason() string { return "" }
func (*switchRecorder) StartConnect(context.Context, string) (WalletOperationInfo, error) {
	return WalletOperationInfo{}, nil
}
func (r *switchRecorder) StartSwitch(_ context.Context, _ string, chain core.ChainID, localRPC string) (WalletOperationInfo, error) {
	r.mu.Lock()
	r.switches = append(r.switches, switchCall{chain, localRPC})
	r.mu.Unlock()
	return WalletOperationInfo{Kind: "switch", TargetChainID: uint64(chain)}, nil
}
func (*switchRecorder) Cancel(context.Context) error          { return nil }
func (*switchRecorder) ActiveOperation() *WalletOperationInfo { return nil }

func (r *switchRecorder) last() switchCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.switches[len(r.switches)-1]
}

// A switch to chain 31337 carries the local test network's address only
// while it is the active network, so the 4902 guidance can name it.
func TestSwitchToLocalnetPassesItsAddress(t *testing.T) {
	ctx := t.Context()
	h, host := newLocalnetHarness(t)
	rec := &switchRecorder{}
	h.api.walletBridge = rec
	node := newLocalnetNode(t)
	bundledLocalnet(t, h, host, node)

	if _, err := h.api.SwitchWalletNetwork(ctx, SwitchWalletNetworkRequest{ChainID: 31337}); err != nil {
		t.Fatal(err)
	}
	if got := rec.last(); got != (switchCall{core.Anvil, node.URL}) {
		t.Fatalf("switch = %+v, want chain 31337 with %s", got, node.URL)
	}
	if _, err := h.api.SwitchWalletNetwork(ctx, SwitchWalletNetworkRequest{ChainID: 11155111}); err != nil {
		t.Fatal(err)
	}
	if got := rec.last(); got != (switchCall{core.Sepolia, ""}) {
		t.Fatalf("Sepolia switch = %+v, want no local address", got)
	}

	// The user's own Anvil is active: its address is not the app's to show.
	own := newLocalnetNode(t)
	saveProfile(t, h, store.RPCProfile{
		ID: "own-anvil", Label: "Anvil", ChainID: core.Anvil, SafeOrigin: own.URL,
		SecretRef: "00000000000000000000000000000009", CreatedAtMs: 100, UpdatedAtMs: 100,
	}, own.URL, true)
	if _, err := h.api.SwitchWalletNetwork(ctx, SwitchWalletNetworkRequest{ChainID: 31337}); err != nil {
		t.Fatal(err)
	}
	if got := rec.last(); got != (switchCall{core.Anvil, ""}) {
		t.Fatalf("switch with the user's own Anvil = %+v, want no local address", got)
	}
}
