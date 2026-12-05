package sim

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/preflight"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
)

// The router's error says why Anvil was not used, so the app can tell a
// simulator that is off from one that is starting or one whose relay is down.
func TestRouterNamesWhyAnvilWasNotUsed(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name    string
		cfg     RouterConfig
		want    []error
		notWant []error
	}{
		{
			name:    "not_configured",
			cfg:     RouterConfig{},
			want:    []error{ErrUnavailable, ErrRPCFallbackDisabled, ErrAnvilNotConfigured},
			notWant: []error{ErrAnvilUnreachable, ErrRelayUnavailable},
		},
		{
			name:    "relay_down",
			cfg:     RouterConfig{AnvilMissing: ErrRelayUnavailable},
			want:    []error{ErrUnavailable, ErrRPCFallbackDisabled, ErrRelayUnavailable},
			notWant: []error{ErrAnvilNotConfigured, ErrAnvilUnreachable},
		},
		{
			name:    "probe_fails",
			cfg:     RouterConfig{Anvil: &stubSimulator{probeErr: errors.New("refused")}},
			want:    []error{ErrUnavailable, ErrRPCFallbackDisabled, ErrAnvilUnreachable},
			notWant: []error{ErrAnvilNotConfigured},
		},
		{
			name: "lost_during_run",
			cfg:  RouterConfig{Anvil: &stubSimulator{err: fmt.Errorf("%w: %w", ErrUnavailable, ErrAnvilUnreachable)}},
			want: []error{ErrUnavailable, ErrRPCFallbackDisabled, ErrAnvilUnreachable},
		},
		{
			name:    "fallback_without_backend",
			cfg:     RouterConfig{AllowRPCFallback: true},
			want:    []error{ErrUnavailable, ErrAnvilNotConfigured},
			notWant: []error{ErrRPCFallbackDisabled},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewRouter(tc.cfg).Simulate(ctx, Request{})
			for _, w := range tc.want {
				if !errors.Is(err, w) {
					t.Errorf("err = %v, want it to wrap %v", err, w)
				}
			}
			for _, w := range tc.notWant {
				if errors.Is(err, w) {
					t.Errorf("err = %v, must not wrap %v", err, w)
				}
			}
		})
	}
	// With the fallback on, a missing Anvil still runs the provider check.
	rpc := &stubSimulator{mode: ModeRPCSimulateV1}
	if _, err := NewRouter(RouterConfig{AllowRPCFallback: true, RPCV1: rpc, AnvilMissing: ErrRelayUnavailable}).Simulate(ctx, Request{}); err != nil || rpc.calls != 1 {
		t.Fatalf("fallback with the relay down: err %v, provider calls %d", err, rpc.calls)
	}
}

// A failed Anvil step reports its number and Anvil's JSON-RPC code, keeps
// ErrUnavailable in the chain, and never keeps Anvil's message text.
func TestWrapAnvilErrorNumbersTheStep(t *testing.T) {
	err := wrapAnvilError("eth_chainId", &anvilRPCError{Code: -32603})
	var step *StepError
	if !errors.As(err, &step) || step.Step != 2 || step.Code != -32603 {
		t.Fatalf("err = %v, want step 2 with code -32603", err)
	}
	if !errors.Is(err, ErrUnavailable) {
		t.Fatal("StepError must still wrap ErrUnavailable")
	}
	if errors.As(wrapAnvilError("receipt", ErrReverted), &step) {
		t.Fatal("a revert must stay ErrReverted, not a StepError")
	}
	if errors.As(wrapAnvilError("receipt", ErrAnvilUnreachable), &step) {
		t.Fatal("an unreachable Anvil must stay ErrAnvilUnreachable, not a StepError")
	}
	if StepCount() != len(simulationSteps) || StepCount() < 2 {
		t.Fatalf("StepCount() = %d", StepCount())
	}
}

// Every label that anvil.go passes to wrapAnvilError has a step number, and
// every numbered step is used, so a new step cannot report step 0.
func TestEveryAnvilStepIsNumbered(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "anvil.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	used := map[string]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if id, ok := call.Fun.(*ast.Ident); !ok || id.Name != "wrapAnvilError" || len(call.Args) != 2 {
			return true
		}
		lit, ok := call.Args[0].(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			t.Errorf("%s: wrapAnvilError takes a literal step label", fset.Position(call.Pos()))
			return true
		}
		label, _ := strconv.Unquote(lit.Value)
		used[label] = true
		if !slices.Contains(simulationSteps, label) {
			t.Errorf("%s: step %q has no number in simulationSteps", fset.Position(call.Pos()), label)
		}
		return true
	})
	for _, s := range simulationSteps {
		if !used[s] {
			t.Errorf("simulationSteps lists %q, which anvil.go never reports", s)
		}
	}
}

// failMethod answers one JSON-RPC method with an error and passes the rest on.
type failMethod struct {
	next   http.Handler
	method string
}

func (f failMethod) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var req struct {
		ID     json.RawMessage
		Method string
	}
	if json.Unmarshal(body, &req) == nil && req.Method == f.method {
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID,
			"error": map[string]any{"code": -32603, "message": "anvil internal detail at a private path"}})
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	f.next.ServeHTTP(w, r)
}

// A run whose second step fails names step 2 and Anvil's code, not Anvil's text.
func TestAnvilRunThatFailsAtStepTwoNamesIt(t *testing.T) {
	reg, err := registry.Load(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	sender, recipient, _, _, _, _, _ := testAddresses(t)
	_, head, hdrJSON := makeVerifiedHeader(42, 1_770_000_000, big.NewInt(1))
	pay := chain.Payment{ChainID: core.Anvil, From: sender, To: recipient, Asset: "ETH", Amount: mustUnits(t, "1000"), Decimals: 18}
	fa := newFakeAnvil(core.Anvil, head, hdrJSON, true)
	fa.setETH(sender, big.NewInt(1_000_000))
	fa.paymentsForTx = []chain.Payment{pay}
	srv := httptest.NewServer(failMethod{next: http.HandlerFunc(fa.serveHTTP), method: "eth_chainId"})
	defer srv.Close()
	s, err := NewAnvilSimulator(AnvilConfig{
		ChainID:       core.Anvil,
		AnvilEndpoint: newLoopbackSimEndpoint(t, srv),
		Source:        &fakeSourceCaller{chainID: core.Anvil, blockNum: head.Number, headerJSON: hdrJSON},
		Amsterdam:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	payload, err := build.Transfer(pay)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.Simulate(context.Background(), Request{
		Payment:   pay,
		Prepared:  preflight.Result{Head: head, Payload: payload},
		Registry:  reg,
		FeeCapWei: big.NewInt(100_000),
	})
	var step *StepError
	if !errors.As(err, &step) || step.Step != 2 || step.Code != -32603 {
		t.Fatalf("Simulate = %v, want a failure at step 2 with code -32603", err)
	}
	if strings.Contains(err.Error(), "private path") {
		t.Fatalf("the error keeps Anvil's message text: %v", err)
	}
}
