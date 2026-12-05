package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/model"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

// runDefiTool calls one DeFi tool as the turn engine would: it checks the arguments
// against the tool's schema, runs the tool, and returns the reply text or the text of a
// recoverable error.
func runDefiTool(t *testing.T, h *testHarness, name, args string) string {
	t.Helper()
	return runDefiToolCtx(t, context.Background(), h, name, args)
}

func runDefiToolCtx(t *testing.T, ctx context.Context, h *testHarness, name, args string) string {
	t.Helper()
	s := &toolScope{api: h.api, turnID: "turn_defi_test", out: newResultBuilder(thread.ModeLocalStandard, nil, 1)}
	for _, tool := range s.defiTools(true, true) {
		tt, ok := tool.(turnTool)
		if !ok || tt.name != name {
			continue
		}
		if err := model.ValidateArgs(tt.schema, json.RawMessage(args)); err != nil {
			t.Fatalf("%s %s: invalid arguments: %v", name, args, err)
		}
		data, err := tt.execute(ctx, json.RawMessage(args))
		if err != nil {
			var re turn.RecoverableError
			if errors.As(err, &re) {
				return fmt.Sprint(re.Code, " ", re.Data)
			}
			t.Fatalf("%s %s: %v", name, args, err)
		}
		var out struct {
			Result string `json:"result"`
		}
		if err := json.Unmarshal(data, &out); err != nil || out.Result == "" {
			// Read tools such as lido_staking_balances return their own JSON.
			return string(data)
		}
		return out.Result
	}
	t.Fatalf("no DeFi tool named %s", name)
	return ""
}

func TestDefiToolSchemasAreAccepted(t *testing.T) {
	h := newTestHarness(t)
	for _, mode := range []thread.PrivacyMode{thread.ModeLocalStandard, thread.ModeHostedStrict} {
		s := &toolScope{api: h.api, out: newResultBuilder(mode, nil, 1)}
		tools := s.defiTools(true, true)
		if len(tools) != 8 {
			t.Fatalf("%v: %d DeFi tools, want 8", mode, len(tools))
		}
		seen := map[string]bool{}
		for _, tool := range tools {
			if seen[tool.Name()] {
				t.Errorf("tool %s listed twice", tool.Name())
			}
			seen[tool.Name()] = true
			if err := model.CheckSchema(tool.Params()); err != nil {
				t.Errorf("%v: %s schema: %v", mode, tool.Name(), err)
			}
		}
	}
	// Without a network or a wallet only the local card tools are offered.
	if got := len((&toolScope{api: h.api}).defiTools(false, true)); got != 4 {
		t.Errorf("tools without a network = %d, want 4", got)
	}
	if got := len((&toolScope{api: h.api}).defiTools(true, false)); got != 4 {
		t.Errorf("tools without a wallet = %d, want 4", got)
	}
}

func TestDefiActionsAreEffects(t *testing.T) {
	h := newTestHarness(t)
	for _, tool := range (&toolScope{api: h.api}).defiTools(true, true) {
		spec := tool.Spec()
		// Funds move only through draft_action (call_drafts.go); the DeFi effects left are
		// local writes: the card simulator and the contract watcher.
		isAction := tool.Name() == "cards_simulate" || tool.Name() == "cards_import" || tool.Name() == "watch_alert_ack" || tool.Name() == "watch_expect"
		// morpho_action reaches the wallet without a call draft and takes the draft rules.
		if tool.Name() == "morpho_action" {
			if spec != draftSpec {
				t.Errorf("morpho_action spec %+v, want draftSpec", spec)
			}
			continue
		}
		if spec.Effect == turn.EffectPermission {
			t.Errorf("%s opens a wallet or dialog from inside the tool call", tool.Name())
		}
		if isAction && spec.Effect == turn.EffectNone {
			t.Errorf("%s changes state but declares no effect", tool.Name())
		}
		if !isAction && spec.Effect != turn.EffectNone {
			t.Errorf("%s is a read but declares an effect", tool.Name())
		}
		if spec.Egress == turn.EgressFreeText || spec.Egress == turn.EgressURL {
			t.Errorf("%s sends model text off the machine", tool.Name())
		}
	}
}

func TestDefiReadETHPriceReadsChainlinkAndHandlesUnavailable(t *testing.T) {
	// 1. Sepolia with pinned Chainlink feed returns verified ETH/USD quote.
	h := newTestHarness(t)
	setupHarnessCleanupRuntime(t, h, core.Sepolia, false, "")
	h.payments.setFeed(newTestFeed(t, core.Sepolia, fakeHeadTime-600))
	sSep := &toolScope{
		api:        h.api,
		out:        newResultBuilder(thread.ModeHostedStrict, nil, 1),
		rpcProfile: store.RPCProfile{ChainID: core.Sepolia},
	}
	tt := sSep.defiReadToolDef()
	args := json.RawMessage(`{"what":"eth_price"}`)
	if err := model.ValidateArgs(tt.schema, args); err != nil {
		t.Fatalf("eth_price schema rejected valid args: %v", err)
	}
	data, err := tt.execute(t.Context(), args)
	if err != nil {
		t.Fatalf("defi_read(eth_price) on Sepolia: %v", err)
	}
	if !strings.Contains(string(data), `"price_usd":"2345.67891234"`) || !strings.Contains(string(data), `"source":"chainlink_feed"`) {
		t.Fatalf("unexpected eth_price output: %s", data)
	}

	// 2. Plain Anvil (no configured ETH/USD feed) fails cleanly with price_unavailable.
	sAnvil := &toolScope{
		api:        h.api,
		out:        newResultBuilder(thread.ModeLocalStandard, nil, 1),
		rpcProfile: store.RPCProfile{ChainID: core.Anvil},
	}
	if _, err := sAnvil.defiReadToolDef().execute(t.Context(), args); err == nil {
		t.Fatal("expected price_unavailable on plain Anvil")
	} else {
		var tf toolFailure
		if !errors.As(err, &tf) || tf.code != "price_unavailable" {
			t.Fatalf("Anvil eth_price err = %v, want toolFailure(price_unavailable)", err)
		}
	}
}
