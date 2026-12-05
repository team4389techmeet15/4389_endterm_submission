package app

import (
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"accesslayer/internal/chain/query"
	"accesslayer/internal/core"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

func TestReadOfUnknownAccountIsRefusedByResolver(t *testing.T) {
	scope, _ := walletReadTestScope(t, "Show my recent activity and my ETH balance")
	for _, kind := range []string{query.KindActivity, query.KindBalance} {
		for _, account := range []string{"[ADDR_1]", "[CONTACT_2]", "[EXT_ADDR_3]"} {
			var recErr turn.RecoverableError
			if _, _, err := scope.prepareRead(t.Context(), kind, chainToolArgs{Account: account, Asset: "ETH"}); !errors.As(err, &recErr) || recErr.Code != "untrusted_handle" {
				t.Errorf("%s of %s returned %v, want RecoverableError(untrusted_handle)", kind, account, err)
			}
		}
		if _, _, err := scope.prepareRead(t.Context(), kind, chainToolArgs{Account: vault.MyWalletHandle}); err != nil {
			t.Errorf("%s of the user's wallet returned %v", kind, err)
		}
	}
}

// A model-chosen read filter runs cleanly through the chain query service and returns the
// applied filters in the tool result.
func TestReadFilterExecutesAndReturnsAppliedScope(t *testing.T) {
	ctx := core.WithRef(t.Context(), "read-filter-test")
	h := newTestHarness(t)
	header := loadRPCFixtureJSON(t, "anvil-amsterdam-block.json")
	// The range read finds the first block after "since" by binary search, so the fake chain
	// also serves a genesis block: the fixture's header at number 0, one second after the epoch,
	// with its hash recomputed.
	var g types.Header
	raw, err := json.Marshal(header)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatal(err)
	}
	g.Number, g.Time, g.ParentHash = big.NewInt(0), 1, common.Hash{}
	genesis := &g
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage
			Method string
			Params []json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		first := ""
		if len(req.Params) > 0 {
			first = string(req.Params[0])
		}
		t.Logf("RPC %s %s", req.Method, first)
		var result any
		switch req.Method {
		case "eth_chainId":
			result = "0x7a69"
		case "eth_blockNumber":
			// anvil-amsterdam-block.json is block 0x1.
			result = "0x1"
		case "eth_getBlockByNumber":
			result = header
			if len(req.Params) > 0 && string(req.Params[0]) == `"0x0"` {
				result = genesis
			}
		case "eth_getLogs":
			result = []any{}
		default:
			t.Logf("unhandled RPC method %s", req.Method)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	t.Cleanup(node.Close)
	p := store.RPCProfile{ID: "anvil", Label: "Anvil", ChainID: core.Anvil, SafeOrigin: node.URL, SecretRef: "00000000000000000000000000000001"}
	url := secrets.New([]byte(node.URL))
	if err := h.secrets.Put(ctx, p.SecretRef, url); err != nil {
		t.Fatal(err)
	}
	url.Zero()
	if err := h.store.UpsertRPCProfile(ctx, p, true); err != nil {
		t.Fatal(err)
	}
	if _, err := h.api.SetWatchAddress(ctx, SetWatchAddressRequest{Address: "0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	llama := newFakeLlama(t, func(w http.ResponseWriter, _ *http.Request, _ string) {
		if calls.Add(1) == 1 {
			writeSSE(w, `{"tool":"`+chainActivityTool+`","args":{"account":"[MY_WALLET]","asset":"USDC","since":"2023-10-01"}}`)
			return
		}
		writeSSE(w, `{"tool":"reply","args":{"text":"No recent USDC activity."}}`)
	})
	activateLoopbackModel(t, h, llama.srv)
	conv := newConversation(t, h)

	done := sendAndWait(t, h, conv, "Show my recent USDC activity", "r1")
	if done.State != "answered" {
		t.Fatalf("chat.done = %+v, want answered", done)
	}
	turns := turnsOf(t, h.store, conv)
	if len(turns) != 1 {
		t.Fatalf("%d turns, want 1", len(turns))
	}
	steps, err := h.store.ListTurnSteps(ctx, turns[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	var readStep *store.TurnStep
	for i, step := range steps {
		if step.Outcome == string(turn.StatusDenied) {
			t.Fatalf("step %d was denied by policy: %+v", step.N, step)
		}
		if step.Tool == chainActivityTool && step.Kind == store.StepTool {
			readStep = &steps[i]
		}
	}
	if readStep == nil || !strings.Contains(readStep.ResultJSON, `"assets":["USDC"]`) || !strings.Contains(readStep.ResultJSON, `"since":"2023-10-01"`) {
		t.Fatalf("activity step = %+v, want model's USDC and since filters applied", readStep)
	}
}
