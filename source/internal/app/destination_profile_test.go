package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
	"accesslayer/internal/xchain"
)

// TestDestinationCallNeedsAUserRPC proves that a chain without a selected profile is never
// read through a built-in endpoint (DA-13), and that the model gets a recoverable error.
func TestDestinationCallNeedsAUserRPC(t *testing.T) {
	h := newTestHarness(t)
	_, err := h.api.destinationCall(context.Background(), xchain.BaseSepolia, "eth_blockNumber")
	var re turn.RecoverableError
	if !errors.As(err, &re) || re.Code != "chain_profile_missing" || re.Retry != turn.RetryNever || !strings.Contains(re.Data.(string), "no RPC for Base Sepolia") {
		t.Fatalf("no profile: %v %+v", err, re)
	}
}

// TestDestinationCallChecksChain proves the chain's selected profile is used and that a
// chain ID mismatch is refused before any destination read.
func TestDestinationCallChecksChain(t *testing.T) {
	h := newTestHarness(t)
	ctx := context.Background()
	var chain atomic.Value
	chain.Store("0x14a34") // 84532
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		result := "0x0"
		switch req.Method {
		case "eth_chainId":
			result = chain.Load().(string)
		case "eth_gasPrice":
			result = "0x3b9aca00"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	defer srv.Close()

	ref, err := secrets.NewID()
	if err != nil {
		t.Fatal(err)
	}
	if err := h.secrets.Put(ctx, ref, secrets.New([]byte(srv.URL))); err != nil {
		t.Fatal(err)
	}
	if err := h.store.UpsertRPCProfile(ctx, store.RPCProfile{
		ID: "base", Label: "Base Sepolia", ChainID: core.ChainID(xchain.BaseSepolia), SafeOrigin: srv.URL,
		SecretRef: ref, CreatedAtMs: 1, UpdatedAtMs: 1,
	}, false); err != nil {
		t.Fatal(err)
	}

	// A second profile on the chain is not read until the user selects it.
	if err := h.store.UpsertRPCProfile(ctx, store.RPCProfile{
		ID: "other", Label: "Base Sepolia", ChainID: core.ChainID(xchain.BaseSepolia), SafeOrigin: "https://rpc.example.invalid",
		SecretRef: "0123456789abcdef0123456789abcdef", CreatedAtMs: 2, UpdatedAtMs: 2,
	}, false); err != nil {
		t.Fatal(err)
	}
	raw, err := h.api.destinationCall(ctx, xchain.BaseSepolia, "eth_gasPrice")
	if err != nil {
		t.Fatalf("matching chain: %v", err)
	}
	if string(raw) != `"0x3b9aca00"` {
		t.Fatalf("read %s", raw)
	}
	chain.Store("0x1")
	if _, err := h.api.destinationCall(ctx, xchain.BaseSepolia, "eth_gasPrice"); err == nil {
		t.Fatal("accepted a destination RPC on the wrong chain")
	}
	chain.Store("0x14a34")
	if err := h.store.SetActiveRPC(ctx, "other", 3); err != nil {
		t.Fatal(err)
	}
	if _, err := h.api.destinationCall(ctx, xchain.BaseSepolia, "eth_gasPrice"); err == nil {
		t.Fatal("read the old profile after the user selected another")
	}
}

// TestDestinationProfileDraftAndActivate drives the real draft flow: the probe must confirm
// the chain, and the profile is saved, selected for its chain and can become active.
func TestDestinationProfileDraftAndActivate(t *testing.T) {
	h := newTestHarness(t)
	ctx := context.Background()
	h.prompter.secretBytes = []byte("http://127.0.0.1:8545")
	for _, dest := range []uint64{xchain.BaseSepolia, xchain.OPSepolia, xchain.ArbitrumSepolia} {
		d, _ := xchain.DestinationFor(dest)
		cap, err := h.api.CaptureSecret(ctx, CaptureSecretRequest{Kind: "rpc_url"})
		if err != nil || !cap.Confirmed {
			t.Fatalf("%s capture: %+v %v", d.Name, cap, err)
		}
		draft, err := h.api.TestRPCDraft(ctx, RPCDraftRequest{ChainID: dest, RPCURLSecretDraftID: cap.SecretDraftID})
		if err != nil || !draft.OK || draft.ChainID != dest {
			t.Fatalf("%s test: %+v %v", d.Name, draft, err)
		}
		act, err := h.api.ActivateRPC(ctx, RPCDraftRequest{
			DraftID: draft.DraftID, Revision: draft.Revision, ChainID: dest,
			RPCURLSecretDraftID: cap.SecretDraftID, SetActive: true, Label: d.Name,
		})
		if err != nil || !act.Activated || act.Profile == nil || uint64(act.Profile.ChainID) != dest {
			t.Fatalf("%s activate: %+v %v", d.Name, act, err)
		}
		settings, err := h.store.GetSettings(ctx)
		if err != nil {
			t.Fatal(err)
		}
		selected, err := h.store.ChainProfile(ctx, core.ChainID(dest))
		if err != nil || settings.ActiveRPCID != selected.ID {
			t.Fatalf("%s: active %q, selected %+v %v", d.Name, settings.ActiveRPCID, selected, err)
		}
	}
}
