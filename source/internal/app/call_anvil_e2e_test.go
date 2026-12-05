package app

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/attempt"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/execution"
	"accesslayer/internal/grants"
	"accesslayer/internal/walletbridge"
)

// evmAsm assembles the small stub contracts of these tests, with labels for jumps.
type evmAsm struct {
	code   []byte
	labels map[string]int
	fixups map[int]string
}

func newEVMAsm() *evmAsm { return &evmAsm{labels: map[string]int{}, fixups: map[int]string{}} }

func (a *evmAsm) op(b ...byte) { a.code = append(a.code, b...) }

// push appends the shortest PUSHn of v (1 to 32 bytes).
func (a *evmAsm) push(v ...byte) { a.op(append([]byte{0x5f + byte(len(v))}, v...)...) }

// onSelector jumps to label when the selector on top of the stack is sel.
func (a *evmAsm) onSelector(sel uint32, label string) {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], sel)
	a.op(0x80) // DUP1
	a.push(b[:]...)
	a.op(0x14, 0x61) // EQ, PUSH2 <label>
	a.fixups[len(a.code)] = label
	a.op(0, 0, 0x57) // placeholder, JUMPI
}

func (a *evmAsm) label(name string) {
	a.labels[name] = len(a.code)
	a.op(0x5b) // JUMPDEST
}

// selector puts the 4-byte selector of the calldata on the stack.
func (a *evmAsm) selector() {
	a.push(0)
	a.op(0x35) // CALLDATALOAD
	a.push(0xe0)
	a.op(0x1c) // SHR
}

// returnTop returns the word on top of the stack.
func (a *evmAsm) returnTop() {
	a.push(0)
	a.op(0x52) // MSTORE
	a.push(32)
	a.push(0)
	a.op(0xf3) // RETURN
}

func (a *evmAsm) revert() {
	a.push(0)
	a.op(0x80, 0xfd) // DUP1, REVERT
}

func (a *evmAsm) hex() string {
	for at, name := range a.fixups {
		binary.BigEndian.PutUint16(a.code[at:], uint16(a.labels[name]))
	}
	return "0x" + hex.EncodeToString(a.code)
}

// tokenRuntime is an ERC-20 stand-in with the calls a revoke review and an allowance
// read make: decimals(), balanceOf() (always zero), allowance(owner, spender) and
// approve(spender, amount), which emits Approval.
func tokenRuntime(decimals byte) string {
	approvalTopic, _ := hex.DecodeString("8c5be1e5ebec7d5bd14f71427d1e84f3dd0314c0f7b2291e5b200ac8c7c3b925")
	a := newEVMAsm()
	a.selector()
	a.onSelector(0x313ce567, "decimals")
	a.onSelector(0x095ea7b3, "approve")
	a.onSelector(0xdd62ed3e, "allowance")
	a.onSelector(0x70a08231, "balanceOf")
	a.revert()
	a.label("decimals")
	a.push(decimals)
	a.returnTop()
	a.label("balanceOf")
	a.push(0)
	a.returnTop()
	// The allowance of (owner, spender) lives at keccak256(owner word || spender word).
	a.label("allowance")
	a.push(4)
	a.op(0x35) // CALLDATALOAD owner
	a.push(0)
	a.op(0x52) // MSTORE
	a.push(0x24)
	a.op(0x35) // CALLDATALOAD spender
	a.push(32)
	a.op(0x52)
	a.push(64)
	a.push(0)
	a.op(0x20, 0x54) // SHA3, SLOAD
	a.returnTop()
	a.label("approve")
	a.op(0x33) // CALLER
	a.push(0)
	a.op(0x52)
	a.push(4)
	a.op(0x35) // spender
	a.push(32)
	a.op(0x52)
	a.push(0x24)
	a.op(0x35, 0x80) // amount, DUP1
	a.push(64)
	a.push(0)
	a.op(0x20, 0x55) // SHA3, SSTORE
	a.push(64)
	a.op(0x52) // the amount is the log data
	a.push(4)
	a.op(0x35, 0x33) // topic 2 spender, topic 1 CALLER
	a.push(approvalTopic...)
	a.push(32)
	a.push(64)
	a.op(0xa3) // LOG3
	a.push(1)
	a.returnTop()
	return a.hex()
}

// delegationManagerStub stands in for the framework DelegationManager:
// disableDelegation(...) sets one flag that disabledDelegations(bytes32) returns. It does
// not check the delegation; the framework contract is outside these tests.
func delegationManagerStub() string {
	a := newEVMAsm()
	a.selector()
	a.onSelector(0x49934047, "disable")
	a.onSelector(0x2d40d052, "disabled")
	a.revert()
	a.label("disable")
	a.push(1)
	a.push(0)
	a.op(0x55, 0x00) // SSTORE, STOP
	a.label("disabled")
	a.push(0)
	a.op(0x54) // SLOAD
	a.returnTop()
	return a.hex()
}

// constantRuntime returns word for every call.
func constantRuntime(word [32]byte) string {
	a := newEVMAsm()
	a.push(word[:]...)
	a.returnTop()
	return a.hex()
}

func mustAnvil(t *testing.T, url, method string, params ...any) json.RawMessage {
	t.Helper()
	raw, err := anvilCall(url, method, params...)
	if err != nil {
		t.Fatalf("%s: %v", method, err)
	}
	return raw
}

// sendAs sends a transaction from an unlocked Anvil account, as the browser wallet would,
// and returns its hash.
func sendAs(t *testing.T, url string, tx map[string]string) [32]byte {
	t.Helper()
	var hash string
	if err := json.Unmarshal(mustAnvil(t, url, "eth_sendTransaction", tx), &hash); err != nil || len(hash) != 66 {
		t.Fatalf("transaction hash %q, %v", hash, err)
	}
	b, err := hex.DecodeString(hash[2:])
	if err != nil {
		t.Fatal(err)
	}
	return [32]byte(b)
}

// waitLong waits up to d for cond, mining an Anvil block between checks so tracking sees
// confirmations.
func waitLong(t *testing.T, what, url string, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		mustAnvil(t, url, "evm_mine")
		time.Sleep(100 * time.Millisecond)
	}
}

// callOnAnvil is a harness on a real Anvil node whose browser wallet is Anvil's account
// 0. setup prepares the chain before a second Anvil forks it as the call simulator.
type callOnAnvil struct {
	h      *testHarness
	url    string
	owner  core.Address
	bridge *openingBridge
}

func newCallOnAnvil(t *testing.T, setup func(url string)) *callOnAnvil {
	t.Helper()
	url := startAnvil(t)
	setup(url)
	mustAnvil(t, url, "evm_mine")
	// The app's own call simulator runs on a separate Anvil that the fixed-port relay
	// resets to the source. Tests may not bind that port, so the simulator here is an Anvil
	// fork of the source at its head, in the simulator's snapshot mode. Everything else is
	// the app's production chain access on the source node.
	h := newTestHarness(t)
	h.nowMu.Lock()
	h.now = time.Now()
	h.nowMu.Unlock()
	activateRPCAt(t, h, url)
	owner, err := core.ParseAddress(anvilAccount0)
	if err != nil {
		t.Fatal(err)
	}
	setBridgeWallet(t, h, owner, core.Anvil)
	c := &callOnAnvil{h: h, url: url, owner: owner, bridge: &openingBridge{}}
	h.api.actionBridge = c.bridge
	c.forkSimulator(t)
	return c
}

func (c *callOnAnvil) forkSimulator(t *testing.T) {
	t.Helper()
	h := c.h
	simURL := startAnvil(t, "--fork-url", c.url)
	simEP, err := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{RawURL: simURL, DestinationLabel: "test simulator", Journal: quietTestJournal{}}, egress.PurposeSim)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(simEP.Close)
	h.api.callChain = func(ctx context.Context, chainID core.ChainID, from core.Address) (*execution.Coordinator, func(), error) {
		if err := h.api.checkSigner(ctx, from, chainID); err != nil {
			return nil, nil, err
		}
		rt, err := h.api.openChain(ctx, chainID)
		if err != nil {
			return nil, nil, err
		}
		if rt.protocols, err = registry.LoadProtocols(chainID); err != nil {
			rt.close()
			return nil, nil, err
		}
		forkSim, err := sim.NewAnvilSimulator(sim.AnvilConfig{ChainID: chainID, AnvilEndpoint: simEP, Amsterdam: rt.amsterdam})
		if err != nil {
			rt.close()
			return nil, nil, err
		}
		rt.calls = forkSim
		return h.api.executionFor(rt), rt.close, nil
	}
}

type quietTestJournal struct{}

func (quietTestJournal) BeginEgressAttempt(context.Context, egress.AttemptRecord) error { return nil }
func (quietTestJournal) FinishEgressAttempt(context.Context, string, egress.Outcome, int64) error {
	return nil
}

// answer sends what the wallet page received and gives the app the wallet's answer, then
// waits until tracking finds the call final on chain.
func (c *callOnAnvil) answer(t *testing.T, op walletbridge.Operation, actionID string, tx map[string]string) {
	t.Helper()
	c.answerHash(t, op, actionID, sendAs(t, c.url, tx))
}

func (c *callOnAnvil) answerHash(t *testing.T, op walletbridge.Operation, actionID string, hash [32]byte) {
	t.Helper()
	result := walletbridge.Result{OperationID: op.OperationID, Kind: op.Kind, Status: walletbridge.StatusOK, TargetChainID: core.Anvil}
	answer := &walletbridge.SignTxResult{TxHash: hash, From: c.owner, ChainID: core.Anvil}
	if op.Kind == walletbridge.KindDisableGrant {
		result.DisableGrant = answer
	} else {
		result.SignCall = answer
	}
	if handled, err := RecordWalletAction(t.Context(), c.h.api, result); !handled || err != nil {
		t.Fatalf("RecordWalletAction = %v, %v", handled, err)
	}
	waitLong(t, "the call to be final on chain", c.url, 30*time.Second, func() bool {
		action, err := c.h.api.executionStore.GetCallAction(t.Context(), actionID)
		return err == nil && action.State == string(attempt.Final) && action.TxHash == hash
	})
}

func (c *callOnAnvil) operation(t *testing.T, id string) walletbridge.Operation {
	t.Helper()
	c.bridge.mu.Lock()
	defer c.bridge.mu.Unlock()
	for _, op := range c.bridge.ops {
		if op.OperationID == id {
			return op
		}
	}
	t.Fatalf("no wallet operation %s", id)
	return walletbridge.Operation{}
}

// TestRevokeAllowanceOnAnvilThroughTheCallActionLifecycle lists a real allowance, revokes
// it through the review, the native dialog and the wallet operation, sends the wallet's
// transaction, tracks the call action to final, and lists the allowance as gone.
func TestRevokeAllowanceOnAnvilThroughTheCallActionLifecycle(t *testing.T) {
	reg, err := registry.Load(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	protocols, err := registry.LoadProtocols(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	usdc, _ := reg.BySymbol("USDC")
	router := protocols.UniswapV3.Router02
	approveData := "0x095ea7b3" + strings.Repeat("0", 24) + hex.EncodeToString(router[:]) + strings.Repeat("0", 56) + "05f5e100" // 100 USDC
	c := newCallOnAnvil(t, func(url string) {
		mustAnvil(t, url, "anvil_setCode", usdc.Address.Checksum(), tokenRuntime(usdc.Decimals))
		sendAs(t, url, map[string]string{"from": anvilAccount0, "to": usdc.Address.Checksum(), "data": approveData})
	})
	h := c.h

	listed, err := h.api.ListAllowances(t.Context(), ListAllowancesRequest{})
	if err != nil {
		t.Fatalf("ListAllowances: %v", err)
	}
	if len(listed.Allowances) != 1 || listed.Allowances[0].Spender != router.Checksum() || listed.Allowances[0].SpenderName != "Uniswap v3" ||
		listed.Allowances[0].Amount != "100" || listed.Allowances[0].TokenAddress != usdc.Address.Checksum() {
		t.Fatalf("allowances before the revoke = %+v", listed.Allowances)
	}

	out, err := h.api.RevokeAllowance(t.Context(), RevokeAllowanceRequest{Token: usdc.Address.Checksum(), Spender: router.Checksum()})
	if err != nil {
		t.Fatalf("RevokeAllowance: %v", err)
	}
	if msg := h.prompter.lastConfirm().Message; !strings.Contains(msg, "USDC") || !strings.Contains(msg, "Uniswap v3") {
		t.Fatalf("revoke dialog = %q", msg)
	}
	c.bridge.mu.Lock()
	if len(c.bridge.calls) != 1 {
		c.bridge.mu.Unlock()
		t.Fatalf("opened %d sign_call operations", len(c.bridge.calls))
	}
	req := c.bridge.calls[0]
	c.bridge.mu.Unlock()
	if req.Call.Kind != "erc20_approve" || req.Call.Amount != "0" || req.Call.Spender != router.Checksum() || req.To != usdc.Address.Checksum() ||
		req.From != c.owner.Checksum() || req.GasLimit < walletbridge.MinCallGasLimit {
		t.Fatalf("sign_call request = %+v", req)
	}
	c.answer(t, c.operation(t, out.Operation.OperationID), out.ActionID, map[string]string{
		"from": req.From, "to": req.To, "data": "0x" + hex.EncodeToString(req.Data), "gas": "0x" + new(big.Int).SetUint64(req.GasLimit).Text(16),
	})

	after, err := h.api.ListAllowances(t.Context(), ListAllowancesRequest{})
	if err != nil {
		t.Fatalf("ListAllowances after the revoke: %v", err)
	}
	if len(after.Allowances) != 0 {
		t.Fatalf("allowances after the revoke = %+v", after.Allowances)
	}
	var left string
	if err := json.Unmarshal(mustAnvil(t, c.url, "eth_call", map[string]string{"to": usdc.Address.Checksum(),
		"data": "0xdd62ed3e" + strings.Repeat("0", 24) + strings.ToLower(anvilAccount0[2:]) + strings.Repeat("0", 24) + hex.EncodeToString(router[:])}, "latest"), &left); err != nil ||
		left != "0x"+strings.Repeat("0", 64) {
		t.Fatalf("allowance on chain after the revoke = %s, %v", left, err)
	}
}

// TestRevokeGrantOnAnvilThroughTheCallActionLifecycle revokes a stored grant through the
// review, the native dialog and the disable_grant operation, sends the wallet's
// transaction to the DelegationManager, tracks the call action to final, and lists the
// grant as revoked because the chain says so.
func TestRevokeGrantOnAnvilThroughTheCallActionLifecycle(t *testing.T) {
	var nonceWord [32]byte
	c := newCallOnAnvil(t, func(url string) {
		mustAnvil(t, url, "anvil_setCode", registry.FrameworkAddress(registry.DelegationManager).Checksum(), delegationManagerStub())
		// seedGrantOf gives the grant the nonce len(id), which the enforcer reports.
		nonceWord[31] = byte(len("grant-anvil"))
		mustAnvil(t, url, "anvil_setCode", registry.FrameworkAddress(registry.NonceEnforcer).Checksum(), constantRuntime(nonceWord))
		// An allowance grant spends through the period enforcer, which reports 5 USDC left.
		var available [32]byte
		binary.BigEndian.PutUint64(available[24:], 5_000_000)
		mustAnvil(t, url, "anvil_setCode", registry.FrameworkAddress(registry.ERC20PeriodTransferEnforcer).Checksum(), constantRuntime(available))
	})
	h := c.h
	payee := core.Address{0x34}
	vg := seedGrantOf(t, h, c.owner, "grant-anvil", false, false, payee)

	before, err := h.api.ListGrants(t.Context(), ListGrantsRequest{})
	if err != nil {
		t.Fatalf("ListGrants: %v", err)
	}
	// The owner is a plain account here, so the chain reads the grant as not active.
	if len(before.Grants) != 1 || before.Grants[0].Status != string(grants.StatusOwnerNotDelegated) {
		t.Fatalf("grants before the revoke = %+v", before.Grants)
	}

	out, err := h.api.RevokeGrant(t.Context(), RevokeGrantRequest{GrantID: vg.ID})
	if err != nil {
		t.Fatalf("RevokeGrant: %v", err)
	}
	c.bridge.mu.Lock()
	if len(c.bridge.disables) != 1 {
		c.bridge.mu.Unlock()
		t.Fatalf("opened %d disable_grant operations", len(c.bridge.disables))
	}
	req := c.bridge.disables[0]
	c.bridge.mu.Unlock()
	want, err := grants.BuildDisablePayload(vg)
	if err != nil {
		t.Fatal(err)
	}
	if req.To != registry.FrameworkAddress(registry.DelegationManager).Checksum() || req.From != c.owner.Checksum() ||
		!bytes.Equal(req.Data, want.Data) || req.GasLimit < walletbridge.MinCallGasLimit {
		t.Fatalf("disable_grant request = %+v", req)
	}
	if req.Terms.Recipient != payee.Checksum() {
		t.Fatalf("revoke recipient = %q, want %q", req.Terms.Recipient, payee.Checksum())
	}
	pending, err := h.api.ListGrants(t.Context(), ListGrantsRequest{})
	if err != nil || len(pending.Grants) != 1 || pending.Grants[0].Status != string(grants.StatusRevokePending) {
		t.Fatalf("grants while the revoke is pending = %+v, %v", pending.Grants, err)
	}
	c.answer(t, c.operation(t, out.Operation.OperationID), out.ActionID, map[string]string{
		"from": req.From, "to": req.To, "data": "0x" + hex.EncodeToString(req.Data), "gas": "0x" + new(big.Int).SetUint64(req.GasLimit).Text(16),
	})

	after, err := h.api.ListGrants(t.Context(), ListGrantsRequest{})
	if err != nil {
		t.Fatalf("ListGrants after the revoke: %v", err)
	}
	if len(after.Grants) != 1 || after.Grants[0].Status != string(grants.StatusRevoked) {
		t.Fatalf("grants after the revoke = %+v", after.Grants)
	}
}
