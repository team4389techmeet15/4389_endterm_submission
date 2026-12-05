package app

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"accesslayer/internal/attempt"
	"accesslayer/internal/chain"
	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/observe"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/grants"
	"accesslayer/internal/model"
	"accesslayer/internal/session"
	"accesslayer/internal/store"
	"accesslayer/internal/store/executionstore"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

// allowanceTotal is the allowance of these tests, 0.987654321 ETH, a value no other part of a
// request holds.
var allowanceTotal = core.UnitsFromUint64(987_654_321_000_000_000)

// grantNode is a loopback RPC node for allowance payments on Anvil. The owner is an EIP-7702
// smart account of the framework delegator, the DelegationManager has code, the nonce enforcer
// reports grantNonce, no delegation is disabled unless disabled is set, the period enforcer
// reports available wei, and every account holds 100 ETH. It keeps each transaction sent to it,
// and mine marks one mined with a receipt status. While failSend is set it answers each
// eth_sendRawTransaction with HTTP 502 and keeps nothing. raws holds the bytes of every
// eth_sendRawTransaction it was asked, failed or not. It never reaches a public host.
type grantNode struct {
	srv        *httptest.Server
	owner      core.Address
	head       json.RawMessage
	headHash   common.Hash
	headNumber uint64
	headTime   uint64
	blockRecs  json.RawMessage

	mu           sync.Mutex
	ownerNonce   uint64
	sessionNonce uint64
	available    *big.Int
	disabled     bool
	failSend     bool
	raws         []string
	sent         []*types.Transaction
	mined        map[common.Hash]uint64
}

func newGrantNode(t *testing.T, h *testHarness, owner core.Address) *grantNode {
	t.Helper()
	n := &grantNode{
		owner:      owner,
		headNumber: 9_000,
		headTime:   uint64(h.clock().Unix()) - 5,
		available:  new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil),
		mined:      map[common.Hash]uint64{},
	}
	n.rebuildHeadLocked()
	n.srv = httptest.NewServer(http.HandlerFunc(n.serve))
	t.Cleanup(n.srv.Close)
	return n
}

func (n *grantNode) rebuildHeadLocked() {
	var txs types.Transactions
	var recs types.Receipts
	for _, tx := range n.sent {
		status, ok := n.mined[tx.Hash()]
		if !ok {
			continue
		}
		idx := uint(len(txs))
		cumGas := uint64(idx+1) * 60_000
		txs = append(txs, tx)
		recs = append(recs, &types.Receipt{
			Type:              tx.Type(),
			Status:            status,
			CumulativeGasUsed: cumGas,
			GasUsed:           60_000,
			Logs:              []*types.Log{},
			TxHash:            tx.Hash(),
			TransactionIndex:  idx,
			EffectiveGasPrice: big.NewInt(1_500_000_000),
			BlockNumber:       new(big.Int).SetUint64(n.headNumber),
		})
	}
	h := &types.Header{
		ParentHash:  common.HexToHash("0x1111111111111111111111111111111111111111111111111111111111111111"),
		UncleHash:   types.EmptyUncleHash,
		Root:        types.EmptyRootHash,
		TxHash:      read.TransactionsRoot(txs),
		ReceiptHash: read.ReceiptsRoot(recs),
		Difficulty:  big.NewInt(0),
		Number:      new(big.Int).SetUint64(n.headNumber),
		GasLimit:    30_000_000,
		GasUsed:     uint64(len(txs)) * 60_000,
		Time:        n.headTime,
		BaseFee:     big.NewInt(1_000_000_000),
	}
	hash := h.Hash()
	n.headHash = hash
	rawHdr, _ := json.Marshal(h)
	var obj map[string]any
	_ = json.Unmarshal(rawHdr, &obj)
	obj["hash"] = hash.Hex()
	rawTxs := make([]json.RawMessage, len(txs))
	rawRecs := make([]json.RawMessage, len(recs))
	for i, tx := range txs {
		b, _ := tx.MarshalJSON()
		var txObj map[string]any
		_ = json.Unmarshal(b, &txObj)
		txObj["blockHash"] = hash.Hex()
		txObj["blockNumber"] = hexutil.EncodeUint64(n.headNumber)
		txObj["transactionIndex"] = hexutil.EncodeUint64(uint64(i))
		rawTxs[i], _ = json.Marshal(txObj)
		recs[i].BlockHash = hash
		rawRecs[i], _ = recs[i].MarshalJSON()
	}
	obj["transactions"] = rawTxs
	n.head, _ = json.Marshal(obj)
	n.blockRecs, _ = json.Marshal(rawRecs)
}

type nodeRequest struct {
	ID     json.RawMessage   `json:"id"`
	Method string            `json:"method"`
	Params []json.RawMessage `json:"params"`
}

type nodeResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   any             `json:"error,omitempty"`
}

func (n *grantNode) serve(rw http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		rw.WriteHeader(http.StatusBadRequest)
		return
	}
	answer := func(q nodeRequest) nodeResponse {
		res, err := n.call(q.Method, q.Params)
		if err != nil {
			return nodeResponse{JSONRPC: "2.0", ID: q.ID, Error: map[string]any{"code": -32601, "message": err.Error()}}
		}
		return nodeResponse{JSONRPC: "2.0", ID: q.ID, Result: res}
	}
	if trimmed := bytes.TrimSpace(body); len(trimmed) > 0 && trimmed[0] == '[' {
		var qs []nodeRequest
		if err := json.Unmarshal(trimmed, &qs); err != nil {
			rw.WriteHeader(http.StatusBadRequest)
			return
		}
		out := make([]nodeResponse, len(qs))
		for i, q := range qs {
			out[i] = answer(q)
		}
		_ = json.NewEncoder(rw).Encode(out)
		return
	}
	var q nodeRequest
	if err := json.Unmarshal(body, &q); err != nil {
		rw.WriteHeader(http.StatusBadRequest)
		return
	}
	if q.Method == "eth_sendRawTransaction" && len(q.Params) == 1 {
		var raw string
		_ = json.Unmarshal(q.Params[0], &raw)
		n.mu.Lock()
		n.raws = append(n.raws, raw)
		fail := n.failSend
		n.mu.Unlock()
		if fail {
			rw.WriteHeader(http.StatusBadGateway)
			return
		}
	}
	_ = json.NewEncoder(rw).Encode(answer(q))
}

// sendAttempts is the bytes of every eth_sendRawTransaction the node was asked.
func (n *grantNode) sendAttempts() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.raws...)
}

func word(v *big.Int) string { return fmt.Sprintf("%064x", v) }

func (n *grantNode) call(method string, params []json.RawMessage) (json.RawMessage, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	str := func(i int) string {
		var s string
		if i < len(params) {
			_ = json.Unmarshal(params[i], &s)
		}
		return s
	}
	switch method {
	case "eth_chainId":
		return json.Marshal(core.Anvil.Hex())
	case "eth_getBlockByNumber", "eth_getBlockByHash":
		return n.head, nil
	case "eth_getBlockReceipts":
		return n.blockRecs, nil
	case "eth_getCode":
		switch addr, _ := core.ParseAddress(str(0)); addr {
		case n.owner:
			delegator := registry.FrameworkAddress(registry.EIP7702StatelessDeleGator)
			return json.Marshal("0xef0100" + hex.EncodeToString(delegator[:]))
		case registry.FrameworkAddress(registry.DelegationManager):
			return json.Marshal("0x6000")
		}
		return json.Marshal("0x")
	case "eth_getTransactionCount":
		if addr, _ := core.ParseAddress(str(0)); addr == n.owner {
			return json.Marshal(hexutil.EncodeUint64(n.ownerNonce))
		}
		return json.Marshal(hexutil.EncodeUint64(n.sessionNonce))
	case "eth_getBalance":
		return json.Marshal("0x56bc75e2d63100000")
	case "eth_maxPriorityFeePerGas":
		return json.Marshal("0x3b9aca00")
	case "eth_call":
		var c struct{ To, Data string }
		if len(params) == 0 || json.Unmarshal(params[0], &c) != nil || len(c.Data) < 10 {
			return nil, errors.New("bad eth_call")
		}
		to, _ := core.ParseAddress(c.To)
		switch {
		case to == registry.FrameworkAddress(registry.NonceEnforcer) && c.Data[:10] == "0x2bd4ed21":
			return json.Marshal("0x" + word(big.NewInt(0)))
		case to == registry.FrameworkAddress(registry.DelegationManager) && c.Data[:10] == "0x2d40d052":
			disabled := big.NewInt(0)
			if n.disabled {
				disabled = big.NewInt(1)
			}
			return json.Marshal("0x" + word(disabled))
		case to == registry.FrameworkAddress(registry.NativeTokenPeriodTransferEnforcer) && c.Data[:10] == "0x6a9843f6":
			return json.Marshal("0x" + word(n.available) + word(big.NewInt(0)) + word(big.NewInt(0)))
		}
		return nil, errors.New("unexpected eth_call")
	case "eth_sendRawTransaction":
		raw, err := hexutil.Decode(str(0))
		if err != nil {
			return nil, err
		}
		tx := new(types.Transaction)
		if err := tx.UnmarshalBinary(raw); err != nil {
			return nil, err
		}
		n.sent = append(n.sent, tx)
		return json.Marshal(tx.Hash().Hex())
	case "eth_getTransactionByHash", "eth_getTransactionReceipt":
		tx := n.sentTx(common.HexToHash(str(0)))
		if tx == nil {
			return json.RawMessage("null"), nil
		}
		status, mined := n.mined[tx.Hash()]
		txIdx := uint(0)
		if mined {
			for _, candidate := range n.sent {
				if _, ok := n.mined[candidate.Hash()]; !ok {
					continue
				}
				if candidate.Hash() == tx.Hash() {
					break
				}
				txIdx++
			}
		}
		if method == "eth_getTransactionReceipt" {
			if !mined {
				return json.RawMessage("null"), nil
			}
			return (&types.Receipt{
				Type: tx.Type(), Status: status, CumulativeGasUsed: uint64(txIdx+1) * 60_000, Logs: []*types.Log{}, TxHash: tx.Hash(), GasUsed: 60_000,
				TransactionIndex: txIdx, EffectiveGasPrice: big.NewInt(1_500_000_000), BlockHash: n.headHash, BlockNumber: new(big.Int).SetUint64(n.headNumber),
			}).MarshalJSON()
		}
		raw, err := tx.MarshalJSON()
		if err != nil {
			return nil, err
		}
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			return nil, err
		}
		obj["blockHash"], obj["blockNumber"], obj["transactionIndex"] = nil, nil, nil
		if mined {
			obj["blockHash"], obj["blockNumber"], obj["transactionIndex"] = n.headHash.Hex(), hexutil.EncodeUint64(n.headNumber), hexutil.EncodeUint64(uint64(txIdx))
		}
		return json.Marshal(obj)
	}
	return nil, errors.New("method not found")
}

func (n *grantNode) sentTx(hash common.Hash) *types.Transaction {
	for _, tx := range n.sent {
		if tx.Hash() == hash {
			return tx
		}
	}
	return nil
}

// sentCount is how many transactions the node received.
func (n *grantNode) sentCount() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.sent)
}

// mine includes every transaction sent so far, with receipt status.
func (n *grantNode) mine(status uint64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, tx := range n.sent {
		n.mined[tx.Hash()] = status
		n.sessionNonce = max(n.sessionNonce, tx.Nonce()+1)
	}
	n.rebuildHeadLocked()
}

func (n *grantNode) set(change func(*grantNode)) {
	n.mu.Lock()
	defer n.mu.Unlock()
	change(n)
}

// redeemSim passes every simulation as fakeSimulator does, and a grant redemption too, with a
// fixed fee quote of at most 0.00024 ETH, or maxFee per gas when set. during, when set, runs
// inside each redemption, before the executor stages the transaction.
type redeemSim struct {
	*fakeSimulator
	mu       sync.Mutex
	redeemed []sim.RedemptionRequest
	during   func()
	maxFee   *big.Int
}

func (s *redeemSim) SimulateRedemption(_ context.Context, req sim.RedemptionRequest) (sim.Result, error) {
	s.mu.Lock()
	s.redeemed = append(s.redeemed, req)
	during, maxFee := s.during, s.maxFee
	s.mu.Unlock()
	if during != nil {
		during()
	}
	if maxFee == nil {
		maxFee = big.NewInt(2_000_000_000)
	}
	return sim.Result{Mode: sim.ModeAnvilFork, BlockNumber: req.Prepared.Head.Number, BlockHash: req.Prepared.Head.Hash, Fees: sim.FeeQuote{
		GasLimit: 120_000, MaxFee: maxFee, PriorityFee: big.NewInt(1_000_000_000), MaxTotalFeeWei: new(big.Int).Mul(maxFee, big.NewInt(120_000)),
	}}, nil
}

func (s *redeemSim) redemptions() []sim.RedemptionRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]sim.RedemptionRequest(nil), s.redeemed...)
}

// allowanceFixture is one conversation of a model on this Mac, on Anvil, whose bridge wallet
// is an owner with a key, so it can sign its allowances, and which drafts payments to payee.
type allowanceFixture struct {
	h      *testHarness
	node   *grantNode
	sim    *redeemSim
	m      *stepModel
	bridge *openingBridge
	conv   string
	key    *ecdsa.PrivateKey
	owner  core.Address
	payee  core.Address
}

func newAllowanceFixture(t *testing.T) *allowanceFixture {
	t.Helper()
	h := newTestHarness(t)
	seed := sha256.Sum256([]byte("allowance click test owner"))
	key, err := crypto.ToECDSA(seed[:])
	if err != nil {
		t.Fatal(err)
	}
	owner := core.Address(crypto.PubkeyToAddress(key.PublicKey))
	payeeAddr, err := core.ParseAddress(payee(1))
	if err != nil {
		t.Fatal(err)
	}
	f := &allowanceFixture{h: h, node: newGrantNode(t, h, owner), sim: &redeemSim{fakeSimulator: &fakeSimulator{}}, m: &stepModel{},
		bridge: &openingBridge{}, key: key, owner: owner, payee: payeeAddr}
	setupHarnessCleanupRuntime(t, h, core.Anvil, false, f.node.srv.URL)
	setBridgeWallet(t, h, owner, core.Anvil)
	h.api.paymentChain = h.api.openPaymentChain
	h.api.simOverride = f.sim
	h.api.actionBridge = f.bridge
	h.api.modelAdapter = f.m
	// A wallet payment's tracker would poll the node; these tests follow allowance payments.
	h.api.paymentWork.pass = func(context.Context, string) (TrackPaymentResponse, error) {
		return TrackPaymentResponse{}, errors.New("no wallet tracking in this test")
	}
	f.conv = newConversation(t, h)
	return f
}

// draft runs one turn that drafts amount ETH to the payee and returns the draft's id.
func (f *allowanceFixture) draft(t *testing.T, amount string) string {
	t.Helper()
	f.m.add(func(_ context.Context, req model.Request) (model.Outcome, error) { return proposeStep(amount)(req) }, says("The draft waits for your review."))
	done := sendAndWait(t, f.h, f.conv, "Send "+amount+" ETH to "+f.payee.Checksum(), fmt.Sprintf("draft-%d", len(f.m.requests())))
	if done.State != "proposed" {
		t.Fatalf("draft turn = %+v", done)
	}
	return turnDraft(t, f.h, done.TurnID)
}

// allowance stores a verified one-time ETH allowance of the owner on Anvil, signed by its key,
// with total allowanceTotal; change, when set, edits its terms first.
func (f *allowanceFixture) allowance(t *testing.T, id string, change func(*build.Grant), recipients ...core.Address) grants.VerifiedGrant {
	t.Helper()
	return f.allowanceOn(t, core.Anvil, id, change, recipients...)
}

func (f *allowanceFixture) allowanceOn(t *testing.T, chainID core.ChainID, id string, change func(*build.Grant), recipients ...core.Address) grants.VerifiedGrant {
	t.Helper()
	keys, err := session.NewKeyManager(f.h.secrets)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := f.h.api.executionStore.EnsureSessionDelegate(t.Context(), keys, chainID, f.owner)
	if err != nil {
		t.Fatal(err)
	}
	now := uint64(f.h.api.clock().Unix())
	nonce, salt := core.UnitsFromUint64(0), core.UnitsFromUint64(uint64(len(id)))
	terms := build.Grant{Owner: f.owner, Session: signer, Recipients: recipients, Total: allowanceTotal,
		Start: now - 60, Expiry: now + 30*24*3600, Nonce: &nonce, Salt: &salt}
	if change != nil {
		change(&terms)
	}
	del, err := terms.Delegation()
	if err != nil {
		t.Fatal(err)
	}
	digest := del.SigningHash(chainID)
	sig, err := crypto.Sign(digest[:], f.key)
	if err != nil {
		t.Fatal(err)
	}
	sig[64] += 27
	del.Signature = sig
	vg := grants.VerifiedGrant{ID: id, ChainID: chainID, Asset: "ETH", Decimals: 18, Grant: terms, Delegation: del,
		DelegationHash: del.Hash(), OwnerSmartAccount: true}
	if err := f.h.api.executionStore.SaveVerifiedGrant(t.Context(), executionstore.StoredGrant{Grant: vg, RiskHash: [32]byte{4}}); err != nil {
		t.Fatal(err)
	}
	return vg
}

// open opens the draft's review as the page does.
func (f *allowanceFixture) open(t *testing.T, id string) paymentReviewView {
	t.Helper()
	out, err := f.h.api.PreparePayment(t.Context(), PreparePaymentRequest{IDs: []string{id}})
	if err != nil {
		t.Fatalf("PreparePayment: %v", err)
	}
	return out.Review
}

// click is a click on "Use allowance" of review for draft id.
func (f *allowanceFixture) click(id string, review paymentReviewView) (GrantPaymentView, error) {
	return f.h.api.PayDraftWithGrant(context.Background(), PayDraftWithGrantRequest{ID: id, ReviewID: review.ID, RiskHash: review.RiskHash})
}

func (f *allowanceFixture) scope(t *testing.T) grantScope {
	t.Helper()
	scope, err := f.h.api.grantScope(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return scope
}

// eligible runs the eligibility rule on draft id as stored, after change edits the loaded
// draft and its review in memory.
func (f *allowanceFixture) eligible(t *testing.T, id string, change func(*loadedDraft, *execution.Review)) (allowanceMatch, bool) {
	t.Helper()
	d, err := f.h.api.loadDraft(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	r := savedDraftReview(t, f.h, id)
	if change != nil {
		change(&d, &r)
	}
	match, ok, err := f.h.api.draftAllowance(t.Context(), f.scope(t), d, r)
	if err != nil {
		t.Fatalf("draftAllowance: %v", err)
	}
	return match, ok
}

func (f *allowanceFixture) events(t *testing.T) []store.Event {
	t.Helper()
	events, err := f.h.store.ListEvents(t.Context(), f.conv)
	if err != nil {
		t.Fatal(err)
	}
	return events
}

// waitEvent waits until the conversation records an event of kind and subject.
func (f *allowanceFixture) waitEvent(t *testing.T, kind store.EventKind, subject string) store.Event {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		for _, e := range f.events(t) {
			if e.Kind == kind && e.SubjectID == subject {
				return e
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no %s event of %s in %+v", kind, subject, f.events(t))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (f *allowanceFixture) draftOpen(t *testing.T, id string) bool {
	t.Helper()
	d, err := f.h.store.GetDraft(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return !d.Closed
}

func (f *allowanceFixture) dispatchKeys(t *testing.T) int {
	t.Helper()
	var n int
	if err := store.ExecutionDB(f.h.store).QueryRowContext(t.Context(), `SELECT count(*) FROM grant_dispatch_keys`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// paidNothing fails unless no transaction left the app and no draft was dispatched.
func (f *allowanceFixture) paidNothing(t *testing.T) {
	t.Helper()
	if n, keys := f.node.sentCount(), f.dispatchKeys(t); n != 0 || keys != 0 {
		t.Fatalf("%d transactions sent and %d grant dispatches stored, want none", n, keys)
	}
}

// The eligibility rule of DA-57, case by case. Each case changes one fact of an eligible
// draft, its review, the allowance or the chain, so a case fails only on its own rule.
func TestAllowanceEligibility(t *testing.T) {
	other := core.Address{0x0b, 0x0b, 19: 0x0b}
	retarget := func(d *loadedDraft, r *execution.Review) {
		p := *d.Calls[0].Payment
		p.To = other
		d.Calls[0].Payment = &p
		r.Members[0].Record.Payment = p
	}
	for _, tc := range []struct {
		name string
		// grant is the allowance the case stores: nil stores the eligible one, and a case that
		// stores its own sets own.
		grant  func(*build.Grant)
		own    bool
		setup  func(t *testing.T, f *allowanceFixture, id string)
		change func(*loadedDraft, *execution.Review)
		want   bool
	}{
		{name: "matching", want: true},
		{name: "dollar-converted draft", want: true, change: func(d *loadedDraft, _ *execution.Review) {
			d.Calls[0].Conversion = &usdConversion{USD: "20.00", Answer: "200000000000", Decimals: 8, Description: "ETH / USD", Block: 9_000}
		}},
		{name: "wrong recipient", change: retarget},
		{name: "wrong token", own: true, setup: func(t *testing.T, f *allowanceFixture, _ string) {
			seedGrantOf(t, f.h, f.owner, "grant-usdc", false, false, f.payee)
		}},
		{name: "allowance on another chain", own: true, setup: func(t *testing.T, f *allowanceFixture, _ string) {
			f.allowanceOn(t, core.Sepolia, "grant-sepolia", nil, f.payee)
		}},
		{name: "draft on another chain than the wallet", change: func(d *loadedDraft, r *execution.Review) {
			p := *d.Calls[0].Payment
			p.ChainID = core.Sepolia
			d.Calls[0].Payment = &p
			r.Members[0].Record.Payment = p
		}},
		{name: "amount above the remaining cap", setup: func(t *testing.T, f *allowanceFixture, _ string) {
			f.node.set(func(n *grantNode) { n.available = big.NewInt(5_000_000_000_000_000) })
		}},
		{name: "cap used in this period", setup: func(t *testing.T, f *allowanceFixture, _ string) {
			f.node.set(func(n *grantNode) { n.available = big.NewInt(0) })
		}},
		{name: "expired allowance", grant: func(g *build.Grant) { g.Start, g.Expiry = g.Start-7200, g.Start }},
		{name: "allowance inside its expiry margin", grant: func(g *build.Grant) { g.Expiry = g.Start + 60 + 200 }},
		{name: "revoked allowance", setup: func(t *testing.T, f *allowanceFixture, _ string) {
			f.node.set(func(n *grantNode) { n.disabled = true })
		}},
		{name: "allowance being revoked", setup: func(t *testing.T, f *allowanceFixture, _ string) {
			seedRevoke(t, f.h, "revoke-pending", "grant-main", attempt.Dispatching)
		}},
		{name: "batch draft", change: func(d *loadedDraft, r *execution.Review) {
			d.Calls = append(d.Calls, d.Calls[0])
			second := r.Members[0]
			second.Record.ID, second.Record.StepIndex = draftRecordID(d.ID, 1), 1
			r.Members = append(r.Members, second)
		}},
		{name: "swap draft", change: func(d *loadedDraft, _ *execution.Review) {
			d.Calls[0].Proposal.Mode, d.Calls[0].Proposal.SwapFor = "swap", "USDC"
		}},
		{name: "spoken amount", change: func(d *loadedDraft, r *execution.Review) {
			d.Calls[0].Proposal.Warnings = []string{warnSpokenAmount}
			r.Members[0].Warnings = []string{warnSpokenAmount}
		}},
		{name: "ENS recipient", change: func(d *loadedDraft, r *execution.Review) {
			d.Calls[0].ENSName, d.Calls[0].Proposal.Name, r.Members[0].ENSName = "alice.eth", "alice.eth", "alice.eth"
		}},
		{name: "contract recipient", change: func(_ *loadedDraft, r *execution.Review) {
			r.Recipients = map[core.Address]bool{r.Members[0].Record.Payment.To: true}
		}},
		{name: "discarded draft", setup: func(t *testing.T, f *allowanceFixture, id string) {
			if _, err := f.h.api.DiscardPayment(t.Context(), PaymentIDRequest{ID: id}); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "expired review", setup: func(t *testing.T, f *allowanceFixture, _ string) {
			f.h.advance(attempt.StaleAfter)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAllowanceFixture(t)
			id := f.draft(t, "0.01")
			if !tc.own {
				f.allowance(t, "grant-main", tc.grant, f.payee)
			}
			if tc.setup != nil {
				tc.setup(t, f, id)
			}
			match, ok := f.eligible(t, id, tc.change)
			if ok != tc.want {
				t.Fatalf("eligible = %v, want %v", ok, tc.want)
			}
			if !tc.want {
				return
			}
			if match.stored.Grant.ID != "grant-main" || match.remaining != allowanceTotal || match.payment.To != f.payee {
				t.Fatalf("match = %s, remaining %s, payment %+v", match.stored.Grant.ID, match.remaining, match.payment)
			}
		})
	}
}

// The review card offers the allowance exactly when Go finds the draft eligible, with what the
// chain says is left as local data.
func TestReviewOffersAnEligibleAllowance(t *testing.T) {
	f := newAllowanceFixture(t)
	id := f.draft(t, "0.01")
	if view := f.open(t, id); view.Allowance != nil {
		t.Fatalf("a review with no allowance offers %+v", view.Allowance)
	}
	vg := f.allowance(t, "grant-main", nil, f.payee)
	view := f.open(t, id)
	want := allowanceOffer{GrantID: vg.ID, Asset: "ETH", Remaining: "0.987654321", ExpiresAt: vg.Grant.Expiry, MaxFeeETH: allowanceFeeCapETH}
	if view.Allowance == nil || *view.Allowance != want {
		t.Fatalf("offer = %+v, want %+v", view.Allowance, want)
	}
	f.node.set(func(n *grantNode) { n.disabled = true })
	if view := f.open(t, id); view.Allowance != nil {
		t.Fatalf("a revoked allowance is offered: %+v", view.Allowance)
	}
}

// A click checks the review as ApprovePayment does, stores the request entries before the
// dialog, asks once, and pays through the grant executor and the session key: one
// redemption to the DelegationManager, the draft closed, submitted recorded once, then the
// live settlement and the local model's follow-up turn.
func TestAllowanceClickPaysThroughTheExecutor(t *testing.T) {
	f := newAllowanceFixture(t)
	id := f.draft(t, "0.01")
	vg := f.allowance(t, "grant-main", nil, f.payee)
	review := f.open(t, id)
	turnID := savedDraftReview(t, f.h, id).Members[0].Record.TurnID
	var askedAtDialog int
	f.h.prompter.mu.Lock()
	f.h.prompter.onConfirm = func(ConfirmRequest) {
		rows, err := f.h.store.ListMandateEntriesForTurn(context.Background(), turnID)
		if err == nil {
			for _, r := range rows {
				if r.Kind == store.MandateAsked && r.ActionID == id {
					askedAtDialog++
				}
			}
		}
	}
	f.h.prompter.mu.Unlock()

	out, err := f.click(id, review)
	if err != nil {
		t.Fatalf("PayDraftWithGrant: %v", err)
	}
	if askedAtDialog != 1 {
		t.Fatalf("%d request entries stored when the dialog opened, want 1", askedAtDialog)
	}
	dialog := f.h.prompter.lastConfirm()
	if confirmCount(f.h.prompter) != 1 || dialog.Title != "Pay with grant?" ||
		!strings.HasPrefix(dialog.Message, "0.01 ETH to "+f.payee.Checksum()+"\n") ||
		!strings.Contains(dialog.Message, "The allowance has 0.987654321 ETH left.") ||
		!strings.Contains(dialog.Detail, "Max network fee 0.005 ETH") {
		t.Fatalf("%d dialogs, last %+v", confirmCount(f.h.prompter), dialog)
	}
	f.node.mu.Lock()
	sent := append([]*types.Transaction(nil), f.node.sent...)
	f.node.mu.Unlock()
	if len(sent) != 1 || *sent[0].To() != common.Address(registry.FrameworkAddress(registry.DelegationManager)) || sent[0].Value().Sign() != 0 {
		t.Fatalf("sent %d transactions: %+v", len(sent), sent)
	}
	tx := sent[0].Hash().Hex()
	if out.Status != "submitted" || !strings.EqualFold(out.TxHash, tx) || out.GrantID != vg.ID {
		t.Fatalf("view = %+v, sent %s", out, tx)
	}
	from, err := types.Sender(types.LatestSignerForChainID(big.NewInt(int64(core.Anvil))), sent[0])
	if err != nil || core.Address(from) != vg.Grant.Session {
		t.Fatalf("sender %s, want the session key %s: %v", from, vg.Grant.Session.Checksum(), err)
	}
	if reds := f.sim.redemptions(); len(reds) != 1 || reds[0].Funder != f.owner || reds[0].Payments[0].To != f.payee {
		t.Fatalf("redemptions = %+v", reds)
	}
	if f.draftOpen(t, id) {
		t.Fatal("the paid draft is still open")
	}
	rec, err := f.h.api.GetActionRecord(t.Context(), GetActionRecordRequest{Scope: turnID})
	if err != nil {
		t.Fatal(err)
	}
	if m := onlyMandate(t, rec); m.Action != review.ID || len(m.Asked) != 1 || m.Approved == nil || m.Approved.Entry.Decision != decisionApproved ||
		m.Approved.Entry.Dialog.Title != "Pay with grant?" || !m.Linked {
		t.Fatalf("mandate = %+v", m)
	}

	subject := review.ID + "/" + strings.ToLower(tx)
	f.m.add(says("Your payment is confirmed."))
	f.node.mine(types.ReceiptStatusSuccessful)
	confirmed := f.waitEvent(t, store.EventConfirmed, subject)
	if done := f.h.notifier.waitDone(t); done.State != "answered" {
		t.Fatalf("follow-up turn = %+v", done)
	}
	confirmed = waitEventState(t, f.h, f.conv, confirmed.ID, store.FollowUpDone)
	events := f.events(t)
	if eventCount(events, store.EventSubmitted) != 1 || eventCount(events, store.EventConfirmed) != 1 {
		t.Fatalf("events = %+v", events)
	}
	if confirmed.FollowUpTurnID == "" {
		t.Fatalf("the live settlement started no follow-up turn: %+v", confirmed)
	}
}

// waitEventState waits until event id of conv reaches state.
func waitEventState(t *testing.T, h *testHarness, conv, id string, state store.FollowUpState) store.Event {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		e, err := h.store.GetEvent(t.Context(), conv, id)
		if err != nil {
			t.Fatal(err)
		}
		if e.FollowUpState == state {
			return e
		}
		if time.Now().After(deadline) {
			t.Fatalf("event %s stayed %s, want %s", id, e.FollowUpState, state)
		}
	}
}

// A reverted allowance payment records reverted once, and the local model's follow-up turn
// takes the reverted rules.
func TestAllowancePaymentThatRevertsRecordsReverted(t *testing.T) {
	f := newAllowanceFixture(t)
	id := f.draft(t, "0.01")
	f.allowance(t, "grant-main", nil, f.payee)
	review := f.open(t, id)
	out, err := f.click(id, review)
	if err != nil {
		t.Fatalf("PayDraftWithGrant: %v", err)
	}
	f.m.add(says("The payment reverted."))
	f.node.mine(types.ReceiptStatusFailed)
	reverted := f.waitEvent(t, store.EventReverted, review.ID+"/"+out.TxHash)
	f.h.notifier.waitDone(t)
	reverted = waitEventState(t, f.h, f.conv, reverted.ID, store.FollowUpDone)
	if events := f.events(t); eventCount(events, store.EventReverted) != 1 || eventCount(events, store.EventConfirmed) != 0 {
		t.Fatalf("events = %+v", events)
	}
	if turns := turnsOf(t, f.h.store, f.conv); turns[len(turns)-1].ID != reverted.FollowUpTurnID {
		t.Fatalf("the reverted payment's follow-up turn is not the last turn: %+v", reverted)
	}
}

// A settlement that the app finds after a restart records its event without a follow-up turn.
func TestAllowanceSettlementFoundAfterARestartStartsNoFollowUp(t *testing.T) {
	f := newAllowanceFixture(t)
	id := f.draft(t, "0.01")
	f.allowance(t, "grant-main", nil, f.payee)
	review := f.open(t, id)
	out, err := f.click(id, review)
	if err != nil {
		t.Fatalf("PayDraftWithGrant: %v", err)
	}
	f.h = reopen(t, f.h)
	m := &stepModel{}
	f.h.api.modelAdapter = m
	f.h.api.simOverride = f.sim
	f.node.mine(types.ReceiptStatusSuccessful)
	StartExecutionTracking(f.h.api)
	found := f.waitEvent(t, store.EventConfirmed, review.ID+"/"+out.TxHash)
	if found.FollowUpState != store.FollowUpSkipped || found.FollowUpTurnID != "" {
		t.Fatalf("settlement found after a restart = %+v", found)
	}
	time.Sleep(200 * time.Millisecond)
	if n := len(m.requests()); n != 0 {
		t.Fatalf("%d model requests after the restart, want none", n)
	}
	if eventCount(f.events(t), store.EventSubmitted) != 1 {
		t.Fatalf("events = %+v", f.events(t))
	}
}

// A decline pays nothing, leaves the draft open and records the declined dialog.
func TestDeclinedAllowanceClickPaysNothing(t *testing.T) {
	f := newAllowanceFixture(t)
	id := f.draft(t, "0.01")
	f.allowance(t, "grant-main", nil, f.payee)
	review := f.open(t, id)
	f.h.prompter.mu.Lock()
	f.h.prompter.confirmAllow = false
	f.h.prompter.mu.Unlock()
	if _, err := f.click(id, review); apiCode(err) != "allowance_declined" {
		t.Fatalf("declined click = %v", err)
	}
	f.paidNothing(t)
	if !f.draftOpen(t, id) || len(f.sim.redemptions()) != 0 {
		t.Fatalf("draft open %v, redemptions %d", f.draftOpen(t, id), len(f.sim.redemptions()))
	}
	rec, err := f.h.api.GetActionRecord(t.Context(), GetActionRecordRequest{Scope: savedDraftReview(t, f.h, id).Members[0].Record.TurnID})
	if err != nil {
		t.Fatal(err)
	}
	if m := onlyMandate(t, rec); m.Approved == nil || m.Approved.Entry.Decision != decisionDeclined {
		t.Fatalf("mandate = %+v", m)
	}
	if eventCount(f.events(t), store.EventSubmitted) != 0 {
		t.Fatalf("events = %+v", f.events(t))
	}
}

// The checks before the dialog stop a stale or changed review with the wallet path's codes,
// before any dialog, mandate entry or payment. A draft the click may no longer pay is refused
// with allowance_unavailable.
func TestAllowanceClickChecksBeforeTheDialog(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, f *allowanceFixture, id string, review *paymentReviewView)
		code   string
	}{
		{"stale review", func(_ *testing.T, f *allowanceFixture, _ string, _ *paymentReviewView) {
			f.h.advance(attempt.StaleAfter)
		}, "review_expired"},
		{"changed risk hash", func(_ *testing.T, _ *allowanceFixture, _ string, r *paymentReviewView) {
			r.RiskHash = strings.Repeat("0", 64)
		}, "review_expired"},
		{"nonce changed", func(_ *testing.T, f *allowanceFixture, _ string, _ *paymentReviewView) {
			f.node.set(func(n *grantNode) { n.ownerNonce++ })
		}, "nonce_changed"},
		{"evidence changed", func(t *testing.T, f *allowanceFixture, id string, _ *paymentReviewView) {
			d, err := f.h.store.GetDraft(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.h.store.ChangeDraft(t.Context(), d, bytes.Replace(d.Snapshot, []byte(`"Recipient"`), []byte(` "Recipient"`), 1), false); err != nil {
				t.Fatal(err)
			}
		}, "review_changed"},
		{"newer review of the draft", func(t *testing.T, f *allowanceFixture, id string, _ *paymentReviewView) {
			f.h.advance(time.Second)
			if _, err := f.h.api.preparePayment(t.Context(), []string{id}); err != nil {
				t.Fatal(err)
			}
		}, "review_changed"},
		{"another wallet account", func(t *testing.T, f *allowanceFixture, _ string, _ *paymentReviewView) {
			setBridgeWallet(t, f.h, core.Address{0x77}, core.Anvil)
		}, "signer_mismatch"},
		{"allowance revoked on chain", func(_ *testing.T, f *allowanceFixture, _ string, _ *paymentReviewView) {
			f.node.set(func(n *grantNode) { n.disabled = true })
		}, "allowance_unavailable"},
		{"discarded draft", func(t *testing.T, f *allowanceFixture, id string, _ *paymentReviewView) {
			if _, err := f.h.api.DiscardPayment(t.Context(), PaymentIDRequest{ID: id}); err != nil {
				t.Fatal(err)
			}
		}, "allowance_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAllowanceFixture(t)
			id := f.draft(t, "0.01")
			f.allowance(t, "grant-main", nil, f.payee)
			review := f.open(t, id)
			if review.Allowance == nil {
				t.Fatal("the eligible draft has no offer")
			}
			tc.change(t, f, id, &review)
			if _, err := f.click(id, review); apiCode(err) != tc.code {
				t.Fatalf("click = %v, want %s", err, tc.code)
			}
			if n := confirmCount(f.h.prompter); n != 0 {
				t.Fatalf("a refused click showed %d dialogs", n)
			}
			if rows := mandateRows(t, f.h.store); len(rows) != 0 {
				t.Fatalf("a refused click stored %d mandate entries", len(rows))
			}
			f.paidNothing(t)
		})
	}
}

// A draft to an ENS name is never paid from an allowance: the click is refused before any
// dialog, because only the wallet path resolves the name again.
func TestAllowanceClickRefusesAnENSDraft(t *testing.T) {
	f := newAllowanceFixture(t)
	id := f.draft(t, "0.01")
	f.allowance(t, "grant-main", nil, f.payee)
	review := f.open(t, id)
	d, err := f.h.store.GetDraft(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	calls, err := decodeDraft(d)
	if err != nil {
		t.Fatal(err)
	}
	calls.Calls[0].ENSName, calls.Calls[0].Proposal.Name = "alice.eth", "alice.eth"
	snapshot, err := encodeDraftCalls(calls.Calls)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.h.store.ChangeDraft(t.Context(), d, snapshot, false); err != nil {
		t.Fatal(err)
	}
	if _, err := f.click(id, review); apiCode(err) != "review_changed" {
		t.Fatalf("click on the review of the draft before its change = %v", err)
	}
	review = f.open(t, id)
	if r := savedDraftReview(t, f.h, id); r.Members[0].ENSName != "alice.eth" || review.Allowance != nil {
		t.Fatalf("the ENS draft's review names %q and offers %+v", r.Members[0].ENSName, review.Allowance)
	}
	if _, err := f.click(id, review); apiCode(err) != "allowance_unavailable" {
		t.Fatalf("click on an ENS draft = %v", err)
	}
	if n := confirmCount(f.h.prompter); n != 0 {
		t.Fatalf("%d dialogs", n)
	}
	f.paidNothing(t)
}

// A revoke that starts while the dialog is open stops the payment after the dialog, so the
// payment cannot land before the disable.
func TestAllowanceClickChecksForARevokeAfterItsDialog(t *testing.T) {
	f := newAllowanceFixture(t)
	id := f.draft(t, "0.01")
	vg := f.allowance(t, "grant-main", nil, f.payee)
	review := f.open(t, id)
	f.h.prompter.mu.Lock()
	f.h.prompter.onConfirm = func(ConfirmRequest) { seedRevoke(t, f.h, "revoke-during-dialog", vg.ID, attempt.Dispatching) }
	f.h.prompter.mu.Unlock()
	if _, err := f.click(id, review); apiCode(err) != "grant_revoking" {
		t.Fatalf("click after a revoke started during its dialog: %v", err)
	}
	if n := confirmCount(f.h.prompter); n != 1 {
		t.Fatalf("the dialog was asked %d times", n)
	}
	f.paidNothing(t)
}

// The dialog of a dollar draft states the exact ETH amount and how it came from dollars.
func TestAllowanceDialogStatesTheConversion(t *testing.T) {
	f := newAllowanceFixture(t)
	id := f.draft(t, "0.01")
	f.allowance(t, "grant-main", nil, f.payee)
	d, err := f.h.api.loadDraft(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	d.Calls[0].Conversion = &usdConversion{USD: "20.00", Answer: "200000000000", Decimals: 8, Description: "ETH / USD",
		Feed: "0x694AA1769357215DE4FAC081bf1f309aDC325306", Block: 9_000}
	r := savedDraftReview(t, f.h, id)
	match, ok, err := f.h.api.draftAllowance(t.Context(), f.scope(t), d, r)
	if err != nil || !ok {
		t.Fatalf("dollar draft eligible = %v, %v", ok, err)
	}
	cfg, err := f.h.api.executionStore.GetExecutionConfig(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	dialog := allowanceDialog(f.scope(t), r, d, match, core.UnitsFromUint64(5_000_000_000_000_000), cfg)
	lines := strings.Split(dialog.Message, "\n")
	want := "Converted from $20.00 when the draft was made, at $2,000.00 per ETH from the Chainlink ETH / USD feed, read at block 9000. The payment sends exactly 0.01 ETH."
	if lines[0] != "0.01 ETH to "+f.payee.Checksum() || len(lines) < 2 || lines[1] != want {
		t.Fatalf("dialog message = %q", dialog.Message)
	}
	mandate, err := f.h.api.preparePaymentMandate(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := recordDialog(dialog, mandate.resolve); err != nil {
		t.Fatalf("the dialog of a dollar draft cannot be recorded: %v", err)
	}
}

// Nothing but the click pays: a turn that saves an eligible draft, a turn that then fails or
// is stopped, a follow-up turn and the background tick all leave every draft unpaid.
func TestOnlyAClickPaysFromAnAllowance(t *testing.T) {
	f := newAllowanceFixture(t)
	f.allowance(t, "grant-main", nil, f.payee)
	first := f.draft(t, "0.01")

	// A turn drafts, then the provider fails.
	f.m.add(func(_ context.Context, req model.Request) (model.Outcome, error) { return proposeStep("0.02")(req) },
		func(context.Context, model.Request) (model.Outcome, error) {
			return model.Outcome{}, errors.New("provider failed")
		})
	failed := sendAndWait(t, f.h, f.conv, "Send 0.02 ETH to "+f.payee.Checksum(), "draft-then-fail")
	if failed.Status != "error" {
		t.Fatalf("failing turn = %+v", failed)
	}
	// A turn drafts, then the user stops it.
	release := make(chan struct{})
	f.m.add(func(_ context.Context, req model.Request) (model.Outcome, error) { return proposeStep("0.03")(req) },
		func(ctx context.Context, _ model.Request) (model.Outcome, error) {
			close(release)
			<-ctx.Done()
			return model.Outcome{Stopped: true}, nil
		})
	if _, err := f.h.api.SendChat(t.Context(), SendChatRequest{ConversationID: f.conv, Text: "Send 0.03 ETH to " + f.payee.Checksum(), RequestID: "draft-then-stop"}); err != nil {
		t.Fatal(err)
	}
	<-release
	if _, err := f.h.api.StopChat(t.Context(), StopChatRequest{ConversationID: f.conv}); err != nil {
		t.Fatal(err)
	}
	stopped := f.h.notifier.waitDone(t)
	if stopped.Status != "stopped" {
		t.Fatalf("stopped turn = %+v", stopped)
	}
	// A follow-up turn after a settlement in the conversation.
	f.m.add(says("Noted."))
	f.h.api.recordReviewEvent(t.Context(), store.EventConfirmed, savedDraftReview(t, f.h, first), "0x"+strings.Repeat("ab", 32), "", true)
	if done := f.h.notifier.waitDone(t); done.State != "answered" {
		t.Fatalf("follow-up turn = %+v", done)
	}
	// The background tick.
	f.h.api.autopayTick(t.Context())
	time.Sleep(300 * time.Millisecond)

	f.paidNothing(t)
	if n := confirmCount(f.h.prompter); n != 0 {
		t.Fatalf("%d dialogs without a click", n)
	}
	for _, id := range []string{first, turnDraft(t, f.h, failed.TurnID)} {
		if !f.draftOpen(t, id) || f.open(t, id).Allowance == nil {
			t.Fatalf("eligible draft %s is no longer open and offered", id)
		}
	}
}

// One payment per draft: a second click while the first runs is refused before any dialog,
// and a click after the payment finds the draft closed.
func TestDoubleAllowanceClickPaysOnce(t *testing.T) {
	f := newAllowanceFixture(t)
	id := f.draft(t, "0.01")
	f.allowance(t, "grant-main", nil, f.payee)
	review := f.open(t, id)
	opened, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	f.h.prompter.mu.Lock()
	f.h.prompter.onConfirm = func(ConfirmRequest) {
		once.Do(func() { close(opened) })
		<-release
	}
	f.h.prompter.mu.Unlock()
	first, second := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := f.click(id, review)
		first <- err
	}()
	<-opened
	go func() {
		_, err := f.click(id, review)
		second <- err
	}()
	var secondErr error
	refused := true
	select {
	case secondErr = <-second:
	case <-time.After(3 * time.Second):
		refused = false
	}
	close(release)
	firstErr := <-first
	if !refused {
		secondErr = <-second
	}
	n, keys, dialogs := f.node.sentCount(), f.dispatchKeys(t), confirmCount(f.h.prompter)
	if firstErr != nil || !refused || apiCode(secondErr) != "allowance_busy" || n != 1 || keys != 1 || dialogs != 1 {
		t.Fatalf("first click %v; second click %v, returned while the first dialog was open %v; %d transactions, %d dispatches, %d dialogs",
			firstErr, secondErr, refused, n, keys, dialogs)
	}
	if _, err := f.click(id, review); apiCode(err) != "allowance_unavailable" || confirmCount(f.h.prompter) != 1 {
		t.Fatalf("a click after the payment = %v", err)
	}
}

// A click and the wallet path race for one draft: whichever claims it first sends, the other
// sends nothing, and the draft ends closed.
func TestAllowanceClickRacingTheWalletPathPaysOnce(t *testing.T) {
	t.Run("wallet approved while the allowance dialog is open", func(t *testing.T) {
		f := newAllowanceFixture(t)
		id := f.draft(t, "0.01")
		f.allowance(t, "grant-main", nil, f.payee)
		review := f.open(t, id)
		var walletErr error
		f.h.prompter.mu.Lock()
		f.h.prompter.onConfirm = func(req ConfirmRequest) {
			if req.Title == "Pay with grant?" {
				_, walletErr = f.h.api.ApprovePayment(context.Background(), ApprovePaymentRequest{ID: review.ID, RiskHash: review.RiskHash})
			}
		}
		f.h.prompter.mu.Unlock()
		_, err := f.click(id, review)
		if walletErr != nil || apiCode(err) != "review_changed" {
			t.Fatalf("wallet approval %v, click %v", walletErr, err)
		}
		f.bridge.mu.Lock()
		signs := len(f.bridge.signs)
		f.bridge.mu.Unlock()
		if signs != 1 || f.draftOpen(t, id) {
			t.Fatalf("wallet operations %d, draft open %v", signs, f.draftOpen(t, id))
		}
		f.paidNothing(t)
	})
	t.Run("allowance paid while the wallet dialog is open", func(t *testing.T) {
		f := newAllowanceFixture(t)
		id := f.draft(t, "0.01")
		f.allowance(t, "grant-main", nil, f.payee)
		review := f.open(t, id)
		var clickErr error
		f.h.prompter.mu.Lock()
		f.h.prompter.onConfirm = func(req ConfirmRequest) {
			if req.Title == "Open wallet approval?" {
				_, clickErr = f.click(id, review)
			}
		}
		f.h.prompter.mu.Unlock()
		_, err := f.h.api.ApprovePayment(t.Context(), ApprovePaymentRequest{ID: review.ID, RiskHash: review.RiskHash})
		if clickErr != nil || apiCode(err) != "review_changed" {
			t.Fatalf("click %v, wallet approval %v", clickErr, err)
		}
		f.bridge.mu.Lock()
		signs := len(f.bridge.ops)
		f.bridge.mu.Unlock()
		if n := f.node.sentCount(); n != 1 || signs != 0 || f.draftOpen(t, id) {
			t.Fatalf("%d transactions, %d wallet operations, draft open %v", n, signs, f.draftOpen(t, id))
		}
	})
}

// A click and a discard race for one draft: a discard during the dialog stops the click, and a
// discard while the executor runs leaves the store to refuse the staging, so nothing is sent.
func TestAllowanceClickRacingADiscardPaysNothing(t *testing.T) {
	t.Run("discard while the dialog is open", func(t *testing.T) {
		f := newAllowanceFixture(t)
		id := f.draft(t, "0.01")
		f.allowance(t, "grant-main", nil, f.payee)
		review := f.open(t, id)
		f.h.prompter.mu.Lock()
		f.h.prompter.onConfirm = func(ConfirmRequest) {
			_, _ = f.h.api.DiscardPayment(context.Background(), PaymentIDRequest{ID: id})
		}
		f.h.prompter.mu.Unlock()
		if _, err := f.click(id, review); apiCode(err) != "review_changed" {
			t.Fatalf("click after a discard during its dialog = %v", err)
		}
		f.paidNothing(t)
		if eventCount(f.events(t), store.EventDraftDiscarded) != 1 {
			t.Fatalf("events = %+v", f.events(t))
		}
	})
	t.Run("discard while the executor runs", func(t *testing.T) {
		f := newAllowanceFixture(t)
		id := f.draft(t, "0.01")
		f.allowance(t, "grant-main", nil, f.payee)
		review := f.open(t, id)
		var discardErr error
		f.sim.mu.Lock()
		f.sim.during = func() { _, discardErr = f.h.api.DiscardPayment(context.Background(), PaymentIDRequest{ID: id}) }
		f.sim.mu.Unlock()
		if _, err := f.click(id, review); apiCode(err) != "allowance_unavailable" || discardErr != nil {
			t.Fatalf("click = %v, discard = %v", err, discardErr)
		}
		f.paidNothing(t)
		if d, err := f.h.store.GetDraft(t.Context(), id); err != nil || !d.Closed {
			t.Fatalf("draft = %+v, %v", d, err)
		}
	})
}

// Nothing about the allowance reaches a model: no request, stored step, environment block or
// event holds the grant, its session key, what it has left, or its dialog.
func TestNoAllowanceDataReachesTheModel(t *testing.T) {
	f := newAllowanceFixture(t)
	id := f.draft(t, "0.01")
	vg := f.allowance(t, "grant-main", nil, f.payee)
	review := f.open(t, id)
	if _, err := f.click(id, review); err != nil {
		t.Fatalf("PayDraftWithGrant: %v", err)
	}
	f.m.add(says("Confirmed."), says("Done."))
	f.node.mine(types.ReceiptStatusSuccessful)
	f.h.notifier.waitDone(t)
	if done := sendAndWait(t, f.h, f.conv, "What happened?", "after"); done.State != "answered" {
		t.Fatalf("later turn = %+v", done)
	}
	session := vg.Grant.Session
	secret := []string{vg.ID, session.Checksum(), session.LowerHex(), strings.TrimPrefix(session.LowerHex(), "0x"), "0.987654321",
		"Pay with grant", "Use allowance", "allowance has", "grantId", "maxFeeEth"}
	var texts []string
	for _, req := range f.m.requests() {
		raw, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		texts = append(texts, string(raw))
	}
	for _, turn := range turnsOf(t, f.h.store, f.conv) {
		texts = append(texts, turn.Environment, turn.ScreenedUserText, turn.AssistantText)
		steps, err := f.h.store.ListTurnSteps(t.Context(), turn.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, st := range steps {
			calls, err := json.Marshal(st.Calls)
			if err != nil {
				t.Fatal(err)
			}
			texts = append(texts, st.ArgsJSON, st.ResultJSON, st.Text, string(calls))
		}
	}
	for _, e := range f.events(t) {
		texts = append(texts, e.ModelText)
	}
	if len(f.m.requests()) < 4 {
		t.Fatalf("only %d model requests", len(f.m.requests()))
	}
	for _, text := range texts {
		for _, s := range secret {
			if strings.Contains(strings.ToLower(text), strings.ToLower(s)) {
				t.Fatalf("model-facing text holds %q: %s", s, text)
			}
		}
	}
}

// readGrantPayment follows the session key's transaction on the node: submitted while it is
// pending, confirmed once its successful receipt is final, and dropped when the key's nonce
// moved past a transaction no node knows.
func TestReadGrantPaymentFollowsTheTransaction(t *testing.T) {
	f := newAllowanceFixture(t)
	id := f.draft(t, "0.01")
	f.allowance(t, "grant-main", nil, f.payee)
	review := f.open(t, id)
	out, err := f.click(id, review)
	if err != nil {
		t.Fatalf("PayDraftWithGrant: %v", err)
	}
	staged, err := f.h.api.executionStore.DraftGrantPayments(t.Context())
	if err != nil || len(staged) != 1 || staged[0].RecordID != id || "0x"+hex.EncodeToString(staged[0].TxHash[:]) != out.TxHash {
		t.Fatalf("staged = %+v, %v", staged, err)
	}
	gp, ok := stagedGrantPayment(review.ID, staged[0])
	if !ok || gp.draftID != id || gp.payload.To != registry.FrameworkAddress(registry.DelegationManager) || gp.payload.From != staged[0].Signer {
		t.Fatalf("staged payment = %+v, %v", gp, ok)
	}
	var observed observe.Observation
	gp.observation = &observed
	tampered := staged[0]
	tampered.PayloadHash = [32]byte{0x01}
	if _, ok := stagedGrantPayment(review.ID, tampered); ok {
		t.Fatal("a staged payment whose bytes do not carry the approved payload is followed")
	}
	read := func() store.EventKind {
		t.Helper()
		kind, err := f.h.api.readGrantPayment(t.Context(), gp)
		if err != nil {
			t.Fatalf("readGrantPayment: %v", err)
		}
		return kind
	}
	if kind := read(); kind != store.EventSubmitted {
		t.Fatalf("pending transaction = %q", kind)
	}
	unknown := gp
	unknown.tx = [32]byte{0x01}
	if kind, err := f.h.api.readGrantPayment(t.Context(), unknown); err != nil || kind != "" {
		t.Fatalf("unknown transaction at a free nonce = %q, %v", kind, err)
	}
	f.node.mine(types.ReceiptStatusSuccessful)
	if kind := read(); kind != store.EventConfirmed {
		t.Fatalf("mined transaction = %q", kind)
	}
	if kind, err := f.h.api.readGrantPayment(t.Context(), unknown); err != nil || kind != store.EventDropped {
		t.Fatalf("unknown transaction at a used nonce = %q, %v", kind, err)
	}
	saved, err := f.h.api.executionStore.GetExecutionReview(t.Context(), review.ID)
	if err != nil {
		t.Fatal(err)
	}
	gp.grantID = "grant-main"
	f.h.api.recordGrantPaymentEvent(t.Context(), store.EventConfirmed, saved, gp, true)
	history, err := f.h.api.ListPayments(t.Context(), ListPaymentsRequest{ConversationID: f.conv})
	if err != nil || len(history.Receipts) != 1 {
		t.Fatalf("allowance receipt history: %+v, %v", history, err)
	}
	receipt := history.Receipts[0]
	if receipt.Details == nil || !receipt.Details.Allowance || receipt.Details.Legs[0].Amount != "0.01" || receipt.BlockNumber == 0 || receipt.ActualFeeWei != observed.ActualFeeWei.String() {
		t.Fatalf("incorrect allowance receipt: %+v", receipt)
	}
	other, err := f.h.api.ListPayments(t.Context(), ListPaymentsRequest{ConversationID: newConversation(t, f.h)})
	if err != nil || len(other.Receipts) != 0 || len(other.Pending) != 0 {
		t.Fatalf("allowance history crossed chats: %+v, %v", other, err)
	}

}

// allowanceDraft refuses a payment whose review is for other calls than the draft's.
func TestAllowanceDraftNeedsTheReviewOfItsCall(t *testing.T) {
	p := chain.Payment{ChainID: core.Anvil, From: core.Address{1}, To: core.Address{2}, Asset: "ETH", Amount: core.UnitsFromUint64(5), Decimals: 18}
	d := loadedDraft{Draft: store.Draft{ID: "draft_a", Evidence: [32]byte{9}}, Calls: []admittedPayment{{
		Proposal: paymentProposal{Kind: "admit", Mode: "send"}, Payment: &p,
	}}}
	now := time.UnixMilli(1760000000000)
	r := execution.Review{CreatedAt: now, Members: []execution.Member{{IntentID: "draft_a", Evidence: [32]byte{9}}}}
	r.Members[0].Record.ID, r.Members[0].Record.Payment = "draft_a", p
	if _, ok := allowanceDraft(d, r, now); !ok {
		t.Fatal("the matching review is refused")
	}
	for name, change := range map[string]func(*execution.Review){
		"other draft":    func(r *execution.Review) { r.Members[0].IntentID = "draft_b" },
		"other evidence": func(r *execution.Review) { r.Members[0].Evidence = [32]byte{8} },
		"other payment":  func(r *execution.Review) { r.Members[0].Record.Payment.Amount = core.UnitsFromUint64(6) },
	} {
		changed := r
		changed.Members = append([]execution.Member(nil), r.Members...)
		change(&changed)
		if _, ok := allowanceDraft(d, changed, now); ok {
			t.Fatalf("%s: eligible", name)
		}
	}
}

// retry is a click on "Retry sending" of the allowance payment of draft id.
func (f *allowanceFixture) retry(id string) (GrantPaymentView, error) {
	return f.h.api.RetryAllowancePayment(context.Background(), RetryAllowancePaymentRequest{ID: id})
}

// unsent is what the chat's payment panel lists as allowance payments that no node acknowledged.
func (f *allowanceFixture) unsent(t *testing.T) []allowanceUnsentView {
	t.Helper()
	out, err := f.h.api.ListPayments(t.Context(), ListPaymentsRequest{ConversationID: f.conv})
	if err != nil {
		t.Fatal(err)
	}
	return out.AllowanceUnsent
}

// tracking reports whether a tracker follows the allowance payment of draft id.
func (f *allowanceFixture) tracking(id string) bool {
	p := f.h.api.paymentWork
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.track["grant:"+id]
}

// stagedRaw is the hex of the signed bytes that the store staged for the payment of draft id.
func (f *allowanceFixture) stagedRaw(t *testing.T, id string) string {
	t.Helper()
	staged, err := f.h.api.executionStore.DraftGrantPayments(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range staged {
		if p.RecordID == id {
			return hexutil.Encode(p.RawTx)
		}
	}
	t.Fatalf("no staged payment of %s", id)
	return ""
}

// unacknowledgedClick drafts 0.01 ETH, stores the allowance, and clicks "Use allowance" while
// the node answers every send with HTTP 502.
func unacknowledgedClick(t *testing.T) (*allowanceFixture, string, paymentReviewView, GrantPaymentView) {
	t.Helper()
	f := newAllowanceFixture(t)
	id := f.draft(t, "0.01")
	f.allowance(t, "grant-main", nil, f.payee)
	review := f.open(t, id)
	f.node.set(func(n *grantNode) { n.failSend = true })
	out, err := f.click(id, review)
	if err != nil {
		t.Fatalf("PayDraftWithGrant: %v", err)
	}
	return f, id, review, out
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// sameBytes fails unless every send attempt carried raw, the signed bytes of the click.
func sameBytes(t *testing.T, attempts []string, raw string) {
	t.Helper()
	for i, a := range attempts {
		if a != raw {
			t.Fatalf("send %d carried other bytes than the signed transaction:\n%s\nwant\n%s", i+1, a, raw)
		}
	}
}

// A send that the node does not acknowledge is not reported as sent: the click answers
// unacknowledged with broadcast_unacknowledged, no submitted event is recorded, the signed
// payment holds the draft, and the page lists it for "Retry sending". While it is unresolved,
// no draft is offered the allowance, and a click is refused before its dialog.
func TestAllowanceSendTheNodeDoesNotAcknowledge(t *testing.T) {
	f, id, _, out := unacknowledgedClick(t)
	attempts := f.node.sendAttempts()
	if len(attempts) != 1 {
		t.Fatalf("%d sends at the click", len(attempts))
	}
	signed := new(types.Transaction)
	if err := signed.UnmarshalBinary(hexutil.MustDecode(attempts[0])); err != nil {
		t.Fatal(err)
	}
	if out.Status != "unacknowledged" || out.Code != "broadcast_unacknowledged" || !strings.EqualFold(out.TxHash, signed.Hash().Hex()) {
		t.Fatalf("click = %+v, signed %s", out, signed.Hash().Hex())
	}
	if n := eventCount(f.events(t), store.EventSubmitted); n != 0 {
		t.Fatalf("%d submitted events for a send no node acknowledged", n)
	}
	if f.draftOpen(t, id) {
		t.Fatal("the draft of a signed payment is open again")
	}
	if unsent := f.unsent(t); len(unsent) != 1 || unsent[0].DraftID != id || unsent[0].TxHash != out.TxHash || unsent[0].Ref != "D1" {
		t.Fatalf("unsent = %+v", unsent)
	}

	second := f.draft(t, "0.02")
	view := f.open(t, second)
	if view.Allowance != nil {
		t.Fatalf("offer while a broadcast is unresolved: %+v", view.Allowance)
	}
	dialogs := confirmCount(f.h.prompter)
	if _, err := f.click(second, view); apiCode(err) != "unresolved_broadcast" || confirmCount(f.h.prompter) != dialogs {
		t.Fatalf("click while unresolved = %v, %d dialogs", err, confirmCount(f.h.prompter)-dialogs)
	}
	if !f.draftOpen(t, second) || f.node.sentCount() != 0 {
		t.Fatalf("draft open %v, %d transactions", f.draftOpen(t, second), f.node.sentCount())
	}
}

// The tracker of the click sends the same signed bytes again until a node acknowledges them,
// with no new signature and no new nonce. Then submitted and the live settlement are each
// recorded once.
func TestAllowanceResendDeliversTheSignedBytes(t *testing.T) {
	f, id, review, out := unacknowledgedClick(t)
	if out.Status != "unacknowledged" {
		t.Fatalf("click = %+v", out)
	}
	raw := f.stagedRaw(t, id)
	f.node.set(func(n *grantNode) { n.failSend = false })
	subject := review.ID + "/" + out.TxHash
	f.waitEvent(t, store.EventSubmitted, subject)
	attempts := f.node.sendAttempts()
	if len(attempts) < 2 || len(attempts) > 1+allowanceResends {
		t.Fatalf("%d sends", len(attempts))
	}
	sameBytes(t, attempts, raw)
	if n := f.node.sentCount(); n != 1 {
		t.Fatalf("the node holds %d transactions", n)
	}
	if unsent := f.unsent(t); len(unsent) != 0 {
		t.Fatalf("an acknowledged payment is listed as unsent: %+v", unsent)
	}
	f.m.add(says("Your payment is confirmed."))
	f.node.mine(types.ReceiptStatusSuccessful)
	f.waitEvent(t, store.EventConfirmed, subject)
	if done := f.h.notifier.waitDone(t); done.State != "answered" {
		t.Fatalf("follow-up turn = %+v", done)
	}
	if events := f.events(t); eventCount(events, store.EventSubmitted) != 1 || eventCount(events, store.EventConfirmed) != 1 {
		t.Fatalf("events = %+v", events)
	}
}

// After its bound the tracker sends nothing more, and the payment stays signed and
// unacknowledged. "Retry sending" sends the same bytes again, and the payment then settles.
func TestRetrySendingAfterTheResendBound(t *testing.T) {
	f, id, review, out := unacknowledgedClick(t)
	raw := f.stagedRaw(t, id)
	waitUntil(t, "the tracker's resends", func() bool { return len(f.node.sendAttempts()) == 1+allowanceResends })
	// A pass on Anvil comes at most 5 s after the one before.
	time.Sleep(6 * time.Second)
	if n := len(f.node.sendAttempts()); n != 1+allowanceResends || !f.tracking(id) {
		t.Fatalf("%d sends after the bound, tracking %v", n, f.tracking(id))
	}
	if n := eventCount(f.events(t), store.EventSubmitted); n != 0 {
		t.Fatalf("%d submitted events", n)
	}
	f.node.set(func(n *grantNode) { n.failSend = false })
	res, err := f.retry(id)
	if err != nil || res.Status != "submitted" || res.TxHash != out.TxHash {
		t.Fatalf("retry = %+v, %v", res, err)
	}
	attempts := f.node.sendAttempts()
	if len(attempts) != 2+allowanceResends || f.node.sentCount() != 1 {
		t.Fatalf("%d sends, %d transactions", len(attempts), f.node.sentCount())
	}
	sameBytes(t, attempts, raw)
	if unsent := f.unsent(t); len(unsent) != 0 {
		t.Fatalf("unsent after the retry = %+v", unsent)
	}
	if _, err := f.retry(id); apiCode(err) != "allowance_resend_unavailable" {
		t.Fatalf("a second retry = %v", err)
	}
	subject := review.ID + "/" + out.TxHash
	f.m.add(says("Your payment is confirmed."))
	f.node.mine(types.ReceiptStatusSuccessful)
	f.waitEvent(t, store.EventConfirmed, subject)
	f.h.notifier.waitDone(t)
	if events := f.events(t); eventCount(events, store.EventSubmitted) != 1 || eventCount(events, store.EventConfirmed) != 1 {
		t.Fatalf("events = %+v", events)
	}
}

// A tracker resumed after a restart never sends on its own: a node that now accepts sends
// gets nothing until the user clicks "Retry sending", which sends the same bytes.
func TestResumedAllowanceTrackerNeverResends(t *testing.T) {
	f, id, _, out := unacknowledgedClick(t)
	raw := f.stagedRaw(t, id)
	f.h = reopen(t, f.h)
	f.h.api.simOverride = f.sim
	f.node.set(func(n *grantNode) { n.failSend = false })
	before := len(f.node.sendAttempts())
	StartExecutionTracking(f.h.api)
	waitUntil(t, "the resumed tracker", func() bool { return f.tracking(id) })
	// A live tracker would have sent twice by now, 1 s and 3 s after its first pass.
	time.Sleep(4 * time.Second)
	if n := len(f.node.sendAttempts()); n != before || eventCount(f.events(t), store.EventSubmitted) != 0 {
		t.Fatalf("the resumed tracker sent %d times; events %+v", n-before, f.events(t))
	}
	if unsent := f.unsent(t); len(unsent) != 1 || unsent[0].TxHash != out.TxHash {
		t.Fatalf("unsent after the restart = %+v", unsent)
	}
	res, err := f.retry(id)
	if err != nil || res.Status != "submitted" {
		t.Fatalf("retry = %+v, %v", res, err)
	}
	attempts := f.node.sendAttempts()
	if len(attempts) != before+1 {
		t.Fatalf("%d sends after the retry", len(attempts)-before)
	}
	sameBytes(t, attempts, raw)
}

// The tracker of a payment that no node acknowledged stops once the replay window after its
// signing ends, as the wallet path stops watching a payment that the wallet reported as not
// sent. It records nothing, and the payment stays listed for "Retry sending".
func TestUnacknowledgedAllowanceTrackerStops(t *testing.T) {
	f, id, _, out := unacknowledgedClick(t)
	time.Sleep(1500 * time.Millisecond)
	if !f.tracking(id) {
		t.Fatal("the tracker stopped before its deadline")
	}
	f.h.advance(observe.DefaultReplayWindow)
	waitUntil(t, "the tracker to stop", func() bool { return !f.tracking(id) })
	if events := f.events(t); eventCount(events, store.EventSubmitted) != 0 || eventCount(events, store.EventDropped) != 0 {
		t.Fatalf("events = %+v", events)
	}
	if unsent := f.unsent(t); len(unsent) != 1 || unsent[0].TxHash != out.TxHash {
		t.Fatalf("unsent after the tracker stopped = %+v", unsent)
	}
}

// What the session key has in flight counts against its allowance. With a first payment from
// A pending, a draft that A can no longer cover is offered B, and one that still fits A is
// offered A with what is left of it. Once the first payment is mined, the chain's available
// amount holds it and it is not counted twice.
func TestAllowanceOfferCountsPaymentsInFlight(t *testing.T) {
	f := newAllowanceFixture(t)
	first := f.draft(t, "0.9")
	f.allowance(t, "grant-a", nil, f.payee)
	f.allowance(t, "grant-bb", nil, f.payee)
	review := f.open(t, first)
	if review.Allowance == nil || review.Allowance.GrantID != "grant-a" {
		t.Fatalf("first offer = %+v", review.Allowance)
	}
	if out, err := f.click(first, review); err != nil || out.Status != "submitted" {
		t.Fatalf("first click = %+v, %v", out, err)
	}
	large, small := f.draft(t, "0.5"), f.draft(t, "0.05")
	if view := f.open(t, large); view.Allowance == nil || view.Allowance.GrantID != "grant-bb" || view.Allowance.Remaining != "0.987654321" {
		t.Fatalf("offer of 0.5 ETH = %+v", view.Allowance)
	}
	if view := f.open(t, small); view.Allowance == nil || view.Allowance.GrantID != "grant-a" || view.Allowance.Remaining != "0.087654321" {
		t.Fatalf("offer of 0.05 ETH = %+v", view.Allowance)
	}
	f.node.mine(types.ReceiptStatusSuccessful)
	f.node.set(func(n *grantNode) { n.available = big.NewInt(100_000_000_000_000_000) })
	if view := f.open(t, small); view.Allowance == nil || view.Allowance.GrantID != "grant-a" || view.Allowance.Remaining != "0.1" {
		t.Fatalf("offer of 0.05 ETH after the first payment was mined = %+v", view.Allowance)
	}
}

// The network fee of an allowance payment is capped when the session key signs: a quote above
// 0.005 ETH is refused with fee_cap_exceeded after the dialog, and nothing is sent.
func TestAllowanceFeeCapHoldsAtSigning(t *testing.T) {
	f := newAllowanceFixture(t)
	id := f.draft(t, "0.01")
	f.allowance(t, "grant-main", nil, f.payee)
	review := f.open(t, id)
	f.sim.mu.Lock()
	f.sim.maxFee = big.NewInt(50_000_000_000) // 120,000 gas at 50 gwei is 0.006 ETH
	f.sim.mu.Unlock()
	if _, err := f.click(id, review); apiCode(err) != "fee_cap_exceeded" {
		t.Fatalf("click = %v", err)
	}
	f.paidNothing(t)
	if !f.draftOpen(t, id) {
		t.Fatal("a refused payment closed its draft")
	}
}

// A draft's own fee cap below 0.005 ETH replaces it: the dialog shows it, and a quote above it
// is refused with fee_cap_exceeded.
func TestAllowanceKeepsTheDraftsSmallerFeeCap(t *testing.T) {
	f := newAllowanceFixture(t)
	id := f.draft(t, "0.01")
	f.allowance(t, "grant-main", nil, f.payee)
	d, err := f.h.store.GetDraft(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	calls, err := decodeDraft(d)
	if err != nil {
		t.Fatal(err)
	}
	feeCap := core.UnitsFromUint64(100_000_000_000_000)
	calls.Calls[0].FeeCap = &feeCap
	snapshot, err := encodeDraftCalls(calls.Calls)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.h.store.ChangeDraft(t.Context(), d, snapshot, false); err != nil {
		t.Fatal(err)
	}
	review := f.open(t, id)
	if review.Allowance == nil {
		t.Fatal("the draft with a fee cap has no offer")
	}
	if _, err := f.click(id, review); apiCode(err) != "fee_cap_exceeded" {
		t.Fatalf("click = %v", err)
	}
	if dialog := f.h.prompter.lastConfirm(); !strings.Contains(dialog.Detail, "Max network fee 0.0001 ETH") {
		t.Fatalf("dialog detail = %q", dialog.Detail)
	}
	f.paidNothing(t)
}

// The wallet and RPC scope is checked again after the dialog: a change while it is open stops
// the payment with grant_scope_changed, and nothing is sent.
func TestAllowanceClickChecksTheScopeAfterItsDialog(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, f *allowanceFixture){
		"another wallet account": func(t *testing.T, f *allowanceFixture) { setBridgeWallet(t, f.h, core.Address{0x77}, core.Anvil) },
		"simulation fallback setting": func(t *testing.T, f *allowanceFixture) {
			cfg, err := f.h.api.executionStore.GetExecutionConfig(context.Background())
			if err != nil {
				t.Error(err)
				return
			}
			cfg.AllowRPCSimulationFallback = !cfg.AllowRPCSimulationFallback
			if err := f.h.api.executionStore.SetExecutionConfig(context.Background(), cfg); err != nil {
				t.Error(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAllowanceFixture(t)
			id := f.draft(t, "0.01")
			f.allowance(t, "grant-main", nil, f.payee)
			review := f.open(t, id)
			f.h.prompter.mu.Lock()
			f.h.prompter.onConfirm = func(ConfirmRequest) { change(t, f) }
			f.h.prompter.mu.Unlock()
			if _, err := f.click(id, review); apiCode(err) != "grant_scope_changed" {
				t.Fatalf("click = %v", err)
			}
			if n := confirmCount(f.h.prompter); n != 1 {
				t.Fatalf("%d dialogs", n)
			}
			f.paidNothing(t)
		})
	}
}

// The per-payment cap of an allowance is part of eligibility: a draft above it is not offered,
// and a click on it is refused before any dialog.
func TestAllowancePerPaymentCapIsCheckedBeforeTheDialog(t *testing.T) {
	f := newAllowanceFixture(t)
	id := f.draft(t, "0.01")
	f.allowance(t, "grant-main", func(g *build.Grant) { g.PerPayment = core.UnitsFromUint64(5_000_000_000_000_000) }, f.payee)
	review := f.open(t, id)
	if review.Allowance != nil {
		t.Fatalf("offer above the per-payment cap: %+v", review.Allowance)
	}
	if _, err := f.click(id, review); apiCode(err) != "allowance_unavailable" {
		t.Fatalf("click = %v", err)
	}
	if n := confirmCount(f.h.prompter); n != 0 {
		t.Fatalf("%d dialogs", n)
	}
	f.paidNothing(t)
}

// VHA-002: A revoke initiated while the allowance confirmation dialog is open, or
// right before StageTransaction (during SimulateRedemption), stops PayDraftWithGrant
// with grant_revoking and broadcasts zero transactions.
func TestAllowancePaymentRefusesConcurrentRevoke(t *testing.T) {
	seedActiveDisable := func(t *testing.T, f *allowanceFixture, actionID, grantID string) {
		t.Helper()
		if err := f.h.api.executionStore.BeginCallAction(context.Background(), execution.CallAction{
			ID: actionID, Kind: execution.CallDisableGrant, GrantID: grantID, ChainID: core.Anvil,
			Sender: f.owner, Nonce: 1, State: string(attempt.Dispatching), Active: true,
			Snapshot: []byte("{}"), CreatedAtMs: 100, UpdatedAtMs: 100,
		}); err != nil {
			t.Errorf("BeginCallAction: %v", err)
		}
	}

	t.Run("revoked_during_confirm_dialog", func(t *testing.T) {
		f := newAllowanceFixture(t)
		id := f.draft(t, "0.01")
		vg := f.allowance(t, "grant-main", nil, f.payee)
		review := f.open(t, id)
		f.h.prompter.mu.Lock()
		f.h.prompter.onConfirm = func(ConfirmRequest) {
			seedActiveDisable(t, f, "rev-during-confirm", vg.ID)
		}
		f.h.prompter.mu.Unlock()
		if _, err := f.click(id, review); apiCode(err) != "grant_revoking" {
			t.Fatalf("click after mid-dialog revoke = %v, want grant_revoking", err)
		}
		f.paidNothing(t)
	})

	t.Run("revoked_right_before_stage_transaction", func(t *testing.T) {
		f := newAllowanceFixture(t)
		id := f.draft(t, "0.01")
		vg := f.allowance(t, "grant-main", nil, f.payee)
		review := f.open(t, id)
		var once sync.Once
		f.sim.mu.Lock()
		f.sim.during = func() {
			once.Do(func() {
				seedActiveDisable(t, f, "rev-before-stage", vg.ID)
			})
		}
		f.sim.mu.Unlock()
		if _, err := f.click(id, review); apiCode(err) != "grant_revoking" {
			t.Fatalf("click with revoke staged during sim = %v, want grant_revoking", err)
		}
		f.paidNothing(t)
	})
}
