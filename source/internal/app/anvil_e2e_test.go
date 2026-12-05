package app

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/model"
	"accesslayer/internal/store"
	"accesslayer/internal/store/executionstore"
	"accesslayer/internal/turn"
	"accesslayer/internal/walletbridge"
)

// anvilAccount0 is the first prefunded account of a default Anvil node, derived from
// Anvil's public default test mnemonic.
const anvilAccount0 = "0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266"

// forbiddenTestPort reports ports that other local services of this project use.
func forbiddenTestPort(port int) bool {
	return port == 8080 || (port >= 28500 && port <= 28800) || port == 42871 || port == 42872
}

// startAnvil runs a local Anvil node on a free loopback port for one test, or skips the
// test when anvil is not installed. The node stops when the test ends. args are extra
// Anvil flags, such as a fork of another local node.
func startAnvil(t *testing.T, args ...string) string {
	t.Helper()
	path, err := exec.LookPath("anvil")
	if err != nil {
		t.Skip("anvil is not installed")
	}
	port := closedLoopbackPort(t)
	for forbiddenTestPort(port) {
		port = closedLoopbackPort(t)
	}
	cmd := exec.Command(path, append([]string{"--host", "127.0.0.1", "--port", strconv.Itoa(port), "--silent"}, args...)...)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	url := "http://127.0.0.1:" + strconv.Itoa(port)
	for deadline := time.Now().Add(15 * time.Second); ; {
		if _, err := anvilCall(url, "eth_chainId"); err == nil {
			return url
		}
		if time.Now().After(deadline) {
			t.Fatal("anvil did not answer")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func anvilCall(url, method string, params ...any) (json.RawMessage, error) {
	if params == nil {
		params = []any{}
	}
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	resp, err := http.Post(url, "application/json", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out struct {
		Result json.RawMessage
		Error  *struct{ Message string }
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	if out.Error != nil {
		return nil, errors.New(out.Error.Message)
	}
	return out.Result, nil
}

// anvilPayment is a payment approved in the app against a real Anvil node, with its
// wallet operation open.
type anvilPayment struct {
	f      *mandateFixture
	url    string
	turn   string
	review string
	op     string
	sign   walletbridge.SignTxRequest
}

// approveOnAnvil proposes, prepares and approves one ETH payment through the app's own
// PreparePayment and ApprovePayment, which simulate on the node and open the wallet.
func approveOnAnvil(t *testing.T) *anvilPayment {
	t.Helper()
	url := startAnvil(t)
	h := newTestHarness(t)
	h.nowMu.Lock()
	h.now = time.Now()
	h.nowMu.Unlock()
	rp := activateRPCAt(t, h, url)
	if _, err := h.api.SetExecutionConfig(t.Context(), executionConfigView{ExecutionConfig: executionstore.ExecutionConfig{AllowRPCSimulationFallback: true}}); err != nil {
		t.Fatal(err)
	}
	sender, err := core.ParseAddress(anvilAccount0)
	if err != nil {
		t.Fatal(err)
	}
	f := newMandateFixtureAt(t, h, rp, sender)
	p := &anvilPayment{f: f, url: url, turn: "turn_send"}
	f.propose(t, p.turn, core.Address{0x22, 0x33}, 1_000_000_000_000_000)
	prepared, err := h.api.PreparePayment(t.Context(), PreparePaymentRequest{IDs: []string{p.turn}})
	if err != nil {
		t.Fatalf("PreparePayment: %v", err)
	}
	approved, err := h.api.ApprovePayment(t.Context(), ApprovePaymentRequest{ID: prepared.Review.ID, RiskHash: prepared.Review.RiskHash})
	if err != nil {
		t.Fatalf("ApprovePayment: %v", err)
	}
	f.bridge.mu.Lock()
	p.sign = f.bridge.signs[len(f.bridge.signs)-1]
	f.bridge.mu.Unlock()
	p.review, p.op = prepared.Review.ID, approved.Operation.OperationID
	return p
}

// sendFromWallet sends the transaction the wallet page received, as the wallet would.
func (p *anvilPayment) sendFromWallet(t *testing.T) [32]byte {
	t.Helper()
	tx := map[string]string{"from": p.sign.From, "to": p.sign.To, "value": "0x" + p.sign.ValueWei.BigInt().Text(16)}
	if len(p.sign.Data) > 0 {
		tx["data"] = "0x" + hex.EncodeToString(p.sign.Data)
	}
	raw, err := anvilCall(p.url, "eth_sendTransaction", tx)
	if err != nil {
		t.Fatal(err)
	}
	var hash string
	if err := json.Unmarshal(raw, &hash); err != nil || len(hash) != 66 {
		t.Fatalf("transaction hash %s, %v", raw, err)
	}
	b, err := hex.DecodeString(hash[2:])
	if err != nil {
		t.Fatal(err)
	}
	return [32]byte(b)
}

// track runs payment tracking until it returns a receipt, as the background tracker does
// on each pass. Anvil can return a transaction's hash before it serves the receipt, so the
// passes pause between them, as the background tracker's do, up to a bound.
func (p *anvilPayment) track(t *testing.T) receiptView {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); ; {
		out, err := p.f.h.api.TrackPayment(t.Context(), PaymentIDRequest{ID: p.review})
		if err != nil {
			t.Fatalf("TrackPayment: %v", err)
		}
		if out.Receipt != nil {
			return *out.Receipt
		}
		if time.Now().After(deadline) {
			t.Fatal("tracking found no receipt")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (p *anvilPayment) answer(t *testing.T, tx [32]byte) {
	t.Helper()
	if handled, err := RecordWalletAction(t.Context(), p.f.h.api, signResult(p.op, tx, p.f.sender)); !handled || err != nil {
		t.Fatalf("RecordWalletAction = %v, %v", handled, err)
	}
	if n := lastWalletNotice(t, p.f.h.notifier); n.Status != "ok" || n.ErrorCode != "" {
		t.Fatalf("wallet notice = %+v", n)
	}
}

// TestPaymentOnAnvilFromApprovalToWalletAnswer runs a payment through the app against a
// real Anvil node: the review, the native approval, the wallet operation, the wallet's
// transaction and its answer. The record links all three entries and the signed call pays
// what the user asked for.
func TestPaymentOnAnvilFromApprovalToWalletAnswer(t *testing.T) {
	p := approveOnAnvil(t)
	p.answer(t, p.sendFromWallet(t))
	rec, err := p.f.h.api.GetActionRecord(t.Context(), GetActionRecordRequest{Scope: p.turn})
	if err != nil {
		t.Fatal(err)
	}
	m := onlyMandate(t, rec)
	if !m.Linked || len(m.Problems) != 0 || m.Approved == nil || m.Approved.Entry.Decision != decisionApproved || len(m.Signed) != 1 ||
		!m.Compared || len(m.Differences) != 0 || m.Action != p.review {
		t.Fatalf("mandate = %+v", m)
	}
	requireNoRawValues(t, p.f.h.store)
	if r := p.track(t); r.Status != "succeeded" {
		t.Fatalf("receipt = %+v", r)
	}
}

// TestPaymentOnAnvilKeepsTheWalletAnswerWhenTheChatIsDeleted deletes the chat while the
// wallet page is open. The wallet's answer still reaches the page as sent, and tracking
// still settles the payment.
func TestPaymentOnAnvilKeepsTheWalletAnswerWhenTheChatIsDeleted(t *testing.T) {
	p := approveOnAnvil(t)
	if _, err := p.f.h.api.DeleteConversation(t.Context(), DeleteConversationRequest{ConversationID: p.f.conv}); err != nil {
		t.Fatal(err)
	}
	tx := p.sendFromWallet(t)
	p.answer(t, tx)
	if r := p.track(t); r.Status != "succeeded" || r.TxHash != "0x"+hex.EncodeToString(tx[:]) {
		t.Fatalf("receipt = %+v", r)
	}
	if rows := mandateRows(t, p.f.h.store); len(rows) != 0 {
		t.Fatalf("entries of a deleted chat remain: %+v", rows)
	}
}

// TestPaymentOnAnvilWithoutWalletAnswerShowsTheMissingEntry sends the transaction but loses
// the wallet's answer, as when the page closes. Tracking recovers the transaction at the
// approved nonce, and the record says the signed entry is missing.
func TestPaymentOnAnvilWithoutWalletAnswerShowsTheMissingEntry(t *testing.T) {
	p := approveOnAnvil(t)
	before, err := p.f.h.api.GetActionRecord(t.Context(), GetActionRecordRequest{Scope: p.turn})
	if err != nil {
		t.Fatal(err)
	}
	if m := onlyMandate(t, before); !m.Linked || len(m.Signed) != 0 {
		t.Fatalf("mandate before any answer = %+v", m)
	}
	tx := p.sendFromWallet(t)
	if r := p.track(t); r.TxHash != "0x"+hex.EncodeToString(tx[:]) {
		t.Fatalf("receipt = %+v", r)
	}
	rec, err := p.f.h.api.GetActionRecord(t.Context(), GetActionRecordRequest{Scope: p.turn})
	if err != nil {
		t.Fatal(err)
	}
	if m := onlyMandate(t, rec); m.Linked || len(m.Signed) != 0 || !slices.Equal(m.Problems, []string{problemSignedMissing}) {
		t.Fatalf("mandate after tracking = %+v", m)
	}
}

// activateRPCAt saves an active Anvil profile whose Keychain URL is url.
func activateRPCAt(t *testing.T, h *testHarness, url string) store.RPCProfile {
	t.Helper()
	return activateRPCURL(t, h, url, url)
}

// revertingTokenRuntime is an ERC-20 stand-in that answers decimals() and balanceOf() (10^12
// for every holder) and reverts every other call, a transfer included, with revert.
func revertingTokenRuntime(decimals byte, revert []byte) string {
	a := newEVMAsm()
	a.selector()
	a.onSelector(0x313ce567, "decimals")
	a.onSelector(0x70a08231, "balanceOf")
	a.push(byte(len(revert)))
	a.op(0x61) // PUSH2 <data>, the offset of revert in the code
	a.fixups[len(a.code)] = "data"
	a.op(0, 0)
	a.push(0)
	a.op(0x39) // CODECOPY
	a.push(byte(len(revert)))
	a.push(0)
	a.op(0xfd) // REVERT
	a.label("decimals")
	a.push(decimals)
	a.returnTop()
	a.label("balanceOf")
	a.push(0xe8, 0xd4, 0xa5, 0x10, 0x00)
	a.returnTop()
	a.labels["data"] = len(a.code)
	a.op(revert...)
	return a.hex()
}

// TestDraftOnAnvilNamesTheTokenRevert drafts a USDC transfer through the production chain
// path against real Anvil nodes, with the token reverting with OpenZeppelin's balance error.
// Anvil's revert data reaches the Go decoder, the model reads reverted with
// erc20_insufficient_balance at call 1, no request holds the revert text, and nothing is
// saved. A token that reverts with the text "insufficient funds" is a revert too, never the
// sender's shortage of ETH, and the decoder names no known cause for it. A batch needs the
// EIP-7702 delegator's code, which a plain Anvil node lacks, so the batch prefix search is
// covered by the sim package's fake node.
func TestDraftOnAnvilNamesTheTokenRevert(t *testing.T) {
	for _, tc := range []struct{ msg, reason string }{
		{"ERC20: transfer amount exceeds balance", "erc20_insufficient_balance"},
		{"insufficient funds", "reverted_other"},
	} {
		t.Run(tc.reason, func(t *testing.T) { draftOnAnvilWithTokenRevert(t, tc.msg, tc.reason) })
	}
}

func draftOnAnvilWithTokenRevert(t *testing.T, msg, reason string) {
	reg, err := registry.Load(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	usdc, _ := reg.BySymbol("USDC")
	data := revertData(msg)
	url := startAnvil(t)
	mustAnvil(t, url, "anvil_setCode", usdc.Address.Checksum(), revertingTokenRuntime(usdc.Decimals, data))
	mustAnvil(t, url, "evm_mine")
	simURL := startAnvil(t, "--fork-url", url)

	h := newTestHarness(t)
	h.nowMu.Lock()
	h.now = time.Now()
	h.nowMu.Unlock()
	setupHarnessCleanupRuntime(t, h, core.Anvil, false, url)
	sender, err := core.ParseAddress(anvilAccount0)
	if err != nil {
		t.Fatal(err)
	}
	setBridgeWallet(t, h, sender, core.Anvil)
	simEP, err := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{RawURL: simURL, DestinationLabel: "test simulator", Journal: quietTestJournal{}}, egress.PurposeSim)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(simEP.Close)
	forkSim, err := sim.NewAnvilSimulator(sim.AnvilConfig{ChainID: core.Anvil, AnvilEndpoint: simEP})
	if err != nil {
		t.Fatal(err)
	}
	h.api.paymentChain = h.api.openPaymentChain
	h.api.simOverride = forkSim

	var res turn.Result
	m := &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		callStep(draftTransferTool, func(hs []string) json.RawMessage { return oneTransfer(hs[0], "5", "USDC", "") }),
		keepResult(t, &res, replyStep("The token refused the transfer.")),
	}}
	h.api.modelAdapter = m
	done := sendAndWait(t, h, newConversation(t, h), "Send 5 USDC to "+payee(1), "req-anvil-revert")
	if done.State != "answered" || res.Code != "reverted" || string(res.Data) != `{"reason":"`+reason+`","failed_call":1}` {
		t.Fatalf("turn %+v, result %+v (%s)", done, res, res.Data)
	}
	for _, req := range m.reqs {
		raw, _ := json.Marshal(req)
		for _, leak := range revertLeaks(msg, data) {
			if strings.Contains(strings.ToLower(string(raw)), strings.ToLower(leak)) {
				t.Fatalf("%q leaked into a model request", leak)
			}
		}
	}
	if tableRows(t, h.store, "drafts") != 0 || tableRows(t, h.store, "reviews") != 0 {
		t.Fatal("a reverted draft saved a row")
	}
}
