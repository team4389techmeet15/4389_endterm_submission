package app

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/model"
	"accesslayer/internal/record"
	"accesslayer/internal/store"
	"accesslayer/internal/trade/order"
	"accesslayer/internal/turn"
)

func seedVenueHoldAlert(t *testing.T, h *testHarness, owner core.Address, venue string) {
	t.Helper()
	if _, err := h.store.SaveWatchPass(context.Background(), store.WatchPass{
		Alerts: []store.WatchAlert{{
			DedupeKey: "hold-" + venue,
			ChainID:   uint64(core.Sepolia),
			Owner:     owner.Checksum(),
			RuleID:    "integrity",
			Kind:      "contract_changed",
			Severity:  "critical",
			HoldVenue: venue,
			CreatedMs: 100,
			Message:   "Pinned contract changed on " + venue,
		}},
	}); err != nil {
		t.Fatal(err)
	}
}

// VHA-003: Contract watcher venue holds block non-Morpho chat drafts (draft_action,
// draft_swap), ApproveDraft, ApprovePayment (for swaps), draftSavedOrder, and
// RequestGMXCancel.
func TestVenueHoldBlocksChatDraftsApprovalsSavedOrdersAndGMXCancel(t *testing.T) {
	ctx := context.Background()

	t.Run("draft_action_and_approve_draft", func(t *testing.T) {
		rate := new(big.Int).Div(new(big.Int).Mul(wei18, big.NewInt(85)), big.NewInt(100))
		h, conv, bridge := defiHarness(t, defiChain{rate: rate}, func(p registry.Protocols, req sim.CallsRequest, res *sim.CallsResult) {
			res.TokenDelta[req.From][p.Lido.StETH] = new(big.Int).Sub(e18(1), big.NewInt(1))
			res.NativeDelta[req.From] = new(big.Int).Neg(e18(1))
			res.ValueMoves = []sim.ValueMove{{From: req.From, To: p.Lido.StETH, Wei: e18(1)}}
		})
		ws, err := h.store.GetWalletState(ctx)
		if err != nil || ws == nil {
			t.Fatalf("wallet: %v %v", ws, err)
		}

		// 1. Draft succeeds while venueLido is clear.
		res, state := draftActionTurn(t, h, conv, `{"action":"lido_stake","amount":"1"}`)
		if res.Status != turn.StatusOK || state != "proposed" {
			t.Fatalf("lido draft = %+v, state=%s", res, state)
		}
		list, err := h.api.ListPayments(ctx, ListPaymentsRequest{ConversationID: conv})
		if err != nil || len(list.Proposals) != 1 {
			t.Fatalf("list drafts = %+v, %v", list, err)
		}
		draftID := list.Proposals[0].ID

		// 2. Raising venueLido hold during Confirm refuses ApproveDraft with venue_changed.
		h.prompter.mu.Lock()
		h.prompter.onConfirm = func(ConfirmRequest) {
			seedVenueHoldAlert(t, h, ws.Address, venueLido)
		}
		h.prompter.mu.Unlock()
		if _, err := h.api.ApproveDraft(ctx, ApproveDraftRequest{ID: draftID}); !isAPIError(err, "venue_changed") {
			t.Fatalf("ApproveDraft after mid-confirm venue hold = %v, want venue_changed", err)
		}
		if len(bridge.signs) != 0 || len(bridge.batches) != 0 {
			t.Fatalf("wallet opened despite venueLido hold")
		}

		// 3. New draft_action on a held venue refuses before saving a draft.
		var res2 turn.Result
		h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
			callStep(draftActionTool, func([]string) json.RawMessage { return json.RawMessage(`{"action":"lido_stake","amount":"1"}`) }),
			keepResult(t, &res2, replyStep("Blocked by venue hold.")),
		}}
		done2 := sendAndWait(t, h, conv, "stake 1 ETH on Lido again", "req-call-draft-held")
		if res2.Code != "venue_changed" || done2.State == "proposed" {
			t.Fatalf("draft_action with held venue = %+v, state=%s, want venue_changed", res2, done2.State)
		}
	})

	t.Run("draft_swap_and_saved_order_and_gmx_cancel", func(t *testing.T) {
		e := newWatchTestEnv(t)
		conv := newConversation(t, e.h)

		// Hold venueUniswap -> draftSavedOrder returns "venue_changed".
		seedVenueHoldAlert(t, e.h, e.owner, venueUniswap)
		_, code := e.h.api.draftSavedOrder(ctx, store.SavedOrder{
			ID:             "ord-held-1",
			ConversationID: conv,
			Owner:          e.owner,
			ActionJSON:     `{"action":"swap","asset":"ETH","asset_out":"USDC","amount":"0.1"}`,
		}, "turn-saved-1")
		if code != "venue_changed" {
			t.Fatalf("draftSavedOrder on held Uniswap = %q, want venue_changed", code)
		}

		// Hold venueUniswap -> toolScope.swap refuses with venue_changed.
		local, _ := defiScopes(t, e.h)
		_, err := local.swap(ctx, json.RawMessage(`{"sell_asset":"ETH","buy_asset":"USDC","amount":"0.1"}`), true)
		var rec turn.RecoverableError
		if !errors.As(err, &rec) || rec.Code != "venue_changed" {
			t.Fatalf("draft_swap on held Uniswap = %v, want venue_changed", err)
		}

		// Hold venueUniswap -> ApprovePayment on a swap review refuses before Confirm.
		e.h.api.actionBridge = &stubActionBridge{}
		if err := e.h.store.UpsertModelConnection(ctx, store.ModelConnection{
			ID: "m_swap", Label: "Local", Adapter: "openai", Preset: "llama-server", SafeOrigin: "http://127.0.0.1:8080",
			BaseURL: "http://127.0.0.1:8080/v1", ModelID: "qwen", AuthKind: store.AuthNone, CreatedAtMs: 100, UpdatedAtMs: 100,
		}, true); err != nil {
			t.Fatal(err)
		}
		if _, _, err := e.h.store.StartTurn(ctx, store.TurnStart{
			ConversationID: conv,
			User:           store.Message{Role: store.RoleUser, TurnID: "intent_swap_held", Text: "swap", Status: store.StatusComplete, CreatedAtMs: 100, UpdatedAtMs: 100},
			Assistant:      store.Message{Role: store.RoleAssistant, TurnID: "intent_swap_held", Status: store.StatusStreaming, CreatedAtMs: 100, UpdatedAtMs: 100},
			Turn:           &store.NewTurn{ConfigHash: "cfg", ScreenedUserText: "swap"},
			Bind:           &store.ConversationBinding{ConnectionID: "m_swap", Fingerprint: "fp", Label: "local"},
		}); err != nil {
			t.Fatal(err)
		}
		blob, _ := json.Marshal(admittedPayment{Proposal: paymentProposal{ID: "intent_swap_held", Kind: "admit", Mode: "swap"}})
		if _, err := e.h.store.SaveDraft(ctx, "intent_swap_held", "intent_swap_held", blob, 100); err != nil {
			t.Fatal(err)
		}
		if err := e.h.store.FinishTurn(ctx, store.TurnFinish{
			TurnID: "intent_swap_held", Status: store.StatusComplete, State: store.TurnProposed, NowMs: 101,
		}); err != nil {
			t.Fatal(err)
		}
		swapAmt, _ := core.ParseUnits("100000000000000000")
		swapRev := execution.Review{
			ID:        "rev_swap_held",
			CreatedAt: e.h.clock(),
			Members: []execution.Member{{
				IntentID: "intent_swap_held",
				Record: record.Snapshot{
					Identity: record.Identity{ID: "rec_swap_held", PlanID: "intent_swap_held", ThreadID: conv, TurnID: "intent_swap_held"},
					Payment: chain.Payment{
						ChainID:  core.Sepolia,
						From:     e.owner,
						To:       core.Address{19: 0x11},
						Asset:    "ETH",
						Amount:   swapAmt,
						Decimals: 18,
					},
				},
				Swap: &execution.Swap{
					Token: core.Address{19: 0x22},
				},
			}},
			Payload: chain.Payload{ChainID: core.Sepolia, From: e.owner, To: core.Address{19: 0x11}},
		}
		if err := e.h.api.executionStore.SaveExecutionReview(ctx, swapRev); err != nil {
			t.Fatal(err)
		}
		risk := swapRev.RiskHash()
		e.h.prompter.confirmReqs = nil
		if _, err := e.h.api.ApprovePayment(ctx, ApprovePaymentRequest{
			ID:       swapRev.ID,
			RiskHash: hex.EncodeToString(risk[:]),
		}); !isAPIError(err, "venue_changed") {
			t.Fatalf("ApprovePayment on held swap = %v, want venue_changed", err)
		}
		if len(e.h.prompter.confirms()) != 0 {
			t.Fatalf("ApprovePayment opened Confirm despite held Uniswap venue")
		}

		// Hold venueGMX -> RequestGMXCancel refuses with venue_changed before opening wallet.
		seedVenueHoldAlert(t, e.h, e.owner, venueGMX)
		if _, err := e.h.api.RequestGMXCancel(ctx, struct{}{}); !isAPIError(err, "venue_changed") {
			t.Fatalf("RequestGMXCancel on held GMX = %v, want venue_changed", err)
		}
	})
}

// VHA-004: recheckWalletAction rejects stale reviews, venue holds, wallet changes,
// chain switches, and RPC profile changes after a blocking confirmation dialog.
func TestRecheckWalletActionEnforcesPostDialogInvariants(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	owner := core.Address{19: 0x42}
	setBridgeWallet(t, h, owner, core.Sepolia)
	prof := store.RPCProfile{
		ID: "rpc_recheck", Label: "Sepolia", ChainID: core.Sepolia, SafeOrigin: "http://127.0.0.1:8545",
		SecretRef: "0123456789abcdef0123456789abcdef", CreatedAtMs: 1, UpdatedAtMs: 1,
	}
	if err := h.store.UpsertRPCProfile(ctx, prof, true); err != nil {
		t.Fatal(err)
	}
	reviewed := h.clock()

	// Unchanged state passes.
	if err := h.api.recheckWalletAction(ctx, reviewed, tradeReviewTTL, owner, core.Sepolia, &prof, venueUniswap); err != nil {
		t.Fatalf("unchanged recheck failed: %v", err)
	}

	// Expired review TTL fails.
	h.advance(tradeReviewTTL + time.Second)
	if err := h.api.recheckWalletAction(ctx, reviewed, tradeReviewTTL, owner, core.Sepolia, &prof, venueUniswap); !isAPIError(err, "review_expired") {
		t.Fatalf("expired review = %v, want review_expired", err)
	}
	reviewed = h.clock()

	// Wallet address switch fails.
	setBridgeWallet(t, h, core.Address{19: 0x99}, core.Sepolia)
	if err := h.api.recheckWalletAction(ctx, reviewed, tradeReviewTTL, owner, core.Sepolia, &prof); !isAPIError(err, "signer_mismatch") {
		t.Fatalf("wallet switch = %v, want signer_mismatch", err)
	}
	setBridgeWallet(t, h, owner, core.Sepolia)

	// Wallet chain switch fails.
	setBridgeWallet(t, h, owner, core.Anvil)
	if err := h.api.recheckWalletAction(ctx, reviewed, tradeReviewTTL, owner, core.Sepolia, &prof); !isAPIError(err, "wallet_wrong_chain") {
		t.Fatalf("chain switch = %v, want wallet_wrong_chain", err)
	}
	setBridgeWallet(t, h, owner, core.Sepolia)

	// Active RPC profile change fails.
	prof2 := prof
	prof2.ID = "rpc_recheck_2"
	prof2.UpdatedAtMs = 2
	if err := h.store.UpsertRPCProfile(ctx, prof2, true); err != nil {
		t.Fatal(err)
	}
	if err := h.api.recheckWalletAction(ctx, reviewed, tradeReviewTTL, owner, core.Sepolia, &prof); !isAPIError(err, "wallet_changed") {
		t.Fatalf("rpc change = %v, want wallet_changed", err)
	}
	if err := h.store.UpsertRPCProfile(ctx, prof, true); err != nil {
		t.Fatal(err)
	}

	// Venue hold raised during dialog fails.
	seedVenueHoldAlert(t, h, owner, venueUniswap)
	if err := h.api.recheckWalletAction(ctx, reviewed, tradeReviewTTL, owner, core.Sepolia, &prof, venueUniswap); !isAPIError(err, "venue_changed") {
		t.Fatalf("venue hold = %v, want venue_changed", err)
	}
}

// VHA-004: ApproveOrderBudget enforces pre-signing simulation (A-10), releases
// a.chainGate before prompter.Confirm, and rechecks invariants after Confirm.
func TestApproveOrderBudgetSimulatesReleasesChainGateAndRechecksAfterConfirm(t *testing.T) {
	ctx := context.Background()
	owner, _ := core.ParseAddress("0x90F79bf6EB2c4f870365E785982E1f101E93b906")
	budget := big.NewInt(1_000_000) // 1 USDC

	newBudgetRPC := func(t *testing.T, hdrJSON json.RawMessage) *httptest.Server {
		t.Helper()
		type rpcReq struct {
			ID     json.RawMessage   `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		answer := func(req rpcReq) map[string]any {
			var res any
			switch req.Method {
			case "eth_chainId":
				res = core.Sepolia.Hex()
			case "eth_getBlockByNumber", "eth_getBlockByHash":
				res = hdrJSON
			case "eth_getBalance":
				res = "0x56bc75e2d63100000"
			case "eth_call":
				// Current router allowance is 0.
				res = "0x" + strings.Repeat("00", 32)
			case "eth_maxPriorityFeePerGas":
				res = "0x3b9aca00"
			case "eth_simulateV1":
				okWord := "0x" + hexWord(big.NewInt(1))
				allowWord := "0x" + hexWord(budget)
				res = []map[string]any{{
					"calls": []map[string]any{
						{"status": "0x1", "gasUsed": "0xc350", "returnData": okWord, "logs": []any{}},
						{"status": "0x1", "gasUsed": "0x5208", "returnData": allowWord, "logs": []any{}},
					},
				}}
			default:
				res = "0x0"
			}
			return map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": res}
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if trimmed := bytes.TrimSpace(body); len(trimmed) > 0 && trimmed[0] == '[' {
				var reqs []rpcReq
				if err := json.Unmarshal(trimmed, &reqs); err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				out := make([]map[string]any, len(reqs))
				for i, req := range reqs {
					out[i] = answer(req)
				}
				_ = json.NewEncoder(w).Encode(out)
				return
			}
			var req rpcReq
			if err := json.Unmarshal(body, &req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(answer(req))
		}))
		t.Cleanup(srv.Close)
		return srv
	}

	setup := func(t *testing.T, allowFallback bool) (*testHarness, string, *openingBridge) {
		t.Helper()
		h := newTestHarness(t)
		hdrJSON := makeFreshTestHeaderJSON(t, 42, uint64(h.clock().Unix())-5)
		srv := newBudgetRPC(t, hdrJSON)
		h.useRPC(t, core.Sepolia, srv.URL)
		setBridgeWallet(t, h, owner, core.Sepolia)
		cfg, err := h.api.executionStore.GetExecutionConfig(ctx)
		if err != nil {
			t.Fatal(err)
		}
		cfg.AllowRPCSimulationFallback = allowFallback
		cfg.SimMode = store.ModeOwn
		cfg.SimAnvilURL = ""
		if err := h.api.executionStore.SetExecutionConfig(ctx, cfg); err != nil {
			t.Fatal(err)
		}
		bridge := &openingBridge{}
		h.api.actionBridge = bridge
		o := store.TradeOrder{
			ID: "ord_budget_1", ChainID: core.Sepolia, Owner: owner, Kind: "limit",
			AssetIn: "USDC", AssetOut: "ETH", AmountIn: budget.String(),
			PriceBase: "ETH", PriceQuote: "USDC", PriceOp: "lte", Price: "2000",
			FillsTotal: 1, ExpiresAtMs: h.clock().UnixMilli() + 3_600_000,
			Mode: "wallet", State: string(order.Armed), Revision: 1,
			CreatedAtMs: 1, UpdatedAtMs: 1,
		}
		if err := h.store.CreateTradeOrder(ctx, o); err != nil {
			t.Fatal(err)
		}
		return h, o.ID, bridge
	}

	// 1. A-10: with no local Anvil and AllowRPCSimulationFallback=false, ApproveOrderBudget
	//    refuses before displaying a dialog or opening the wallet.
	t.Run("refuses_without_simulation_A10", func(t *testing.T) {
		h, ordID, bridge := setup(t, false)
		if _, err := h.api.ApproveOrderBudget(ctx, OrderBudgetRequest{ID: ordID}); !isAPIError(err, "simulation_unavailable") {
			t.Fatalf("ApproveOrderBudget without simulator = %v, want simulation_unavailable", err)
		}
		if len(h.prompter.confirms()) != 0 || len(bridge.signs) != 0 {
			t.Fatalf("dialog/wallet opened without simulation: confirms=%d signs=%d", len(h.prompter.confirms()), len(bridge.signs))
		}
	})

	// 2. With simulation enabled, ApproveOrderBudget shows simulated fee, releases
	//    a.chainGate before Confirm, and blocks wallet open if state changes during Confirm.
	t.Run("releases_chain_gate_and_rejects_post_dialog_wallet_switch", func(t *testing.T) {
		h, ordID, bridge := setup(t, true)
		gateWasFree := false
		var shownDetail string
		h.prompter.mu.Lock()
		h.prompter.onConfirm = func(req ConfirmRequest) {
			shownDetail = req.Detail
			select {
			case h.api.chainGate <- struct{}{}:
				gateWasFree = true
				<-h.api.chainGate
			default:
				gateWasFree = false
			}
			// Mutate wallet while dialog is open.
			setBridgeWallet(t, h, core.Address{19: 0xaa}, core.Sepolia)
		}
		h.prompter.mu.Unlock()
		if _, err := h.api.ApproveOrderBudget(ctx, OrderBudgetRequest{ID: ordID}); !isAPIError(err, "signer_mismatch") {
			t.Fatalf("ApproveOrderBudget after mid-dialog wallet switch = %v, want signer_mismatch", err)
		}
		if !gateWasFree {
			t.Fatalf("a.chainGate was still held during prompter.Confirm")
		}
		if !strings.Contains(shownDetail, "Maximum network fee") || !strings.Contains(shownDetail, "block 42") {
			t.Fatalf("dialog detail missing simulation fee/block: %q", shownDetail)
		}
		if len(bridge.signs) != 0 {
			t.Fatalf("wallet opened despite mid-dialog wallet switch")
		}
	})

	// 3. ApproveOrderFill rejects TTL expiry / wallet switch that occurs during Confirm.
	t.Run("approve_order_fill_rechecks_after_confirm", func(t *testing.T) {
		h, ordID, bridge := setup(t, true)
		o, _ := h.store.GetTradeOrder(ctx, ordID)
		o, _ = h.api.moveOrder(ctx, o, order.Triggered, "price_reached")
		riskHash := [32]byte{0xde, 0xad}
		h.api.tradeMu.Lock()
		if h.api.tradeReviews == nil {
			h.api.tradeReviews = map[string]*tradeReview{}
		}
		h.api.tradeReviews[ordID] = &tradeReview{
			orderID:  ordID,
			owner:    owner,
			revision: o.Revision,
			riskHash: riskHash,
			created:  h.clock(),
			view: fillReviewView{
				OrderID: ordID, AssetIn: "USDC", AssetOut: "ETH",
				AmountIn: "1000000", MinOut: "1000", SimulatedOut: "1005",
				DecimalsIn: 6, DecimalsOut: 18, MaxNetworkFeeWei: "100000000000000",
			},
		}
		h.api.tradeMu.Unlock()
		h.prompter.mu.Lock()
		h.prompter.onConfirm = func(ConfirmRequest) {
			h.advance(tradeReviewTTL + time.Second)
		}
		h.prompter.mu.Unlock()
		if _, err := h.api.ApproveOrderFill(ctx, ApproveOrderFillRequest{
			ID:       ordID,
			RiskHash: hex.EncodeToString(riskHash[:]),
		}); !isAPIError(err, "review_expired") {
			t.Fatalf("ApproveOrderFill after mid-dialog TTL expiry = %v, want review_expired", err)
		}
		if len(bridge.ops) != 0 {
			t.Fatalf("wallet opened despite expired fill review")
		}
	})
}
