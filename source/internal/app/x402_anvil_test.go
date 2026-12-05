package app

import (
	"compress/gzip"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/execution"
	"accesslayer/internal/grants"
	"accesslayer/internal/store"
	"accesslayer/internal/store/executionstore"
	"accesslayer/internal/web"
	"accesslayer/internal/x402"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

func installX402Framework(t *testing.T, url string) {
	t.Helper()
	file, err := os.Open("../../testdata/grantframework/runtime-sepolia.json.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	compressed, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	defer compressed.Close()
	var codes map[string]string
	if err := json.NewDecoder(compressed).Decode(&codes); err != nil {
		t.Fatal(err)
	}
	for address, code := range codes {
		mustAnvil(t, url, "anvil_setCode", address, code)
	}
}

// Balances in this fixture use the address word as the storage slot.
func x402TestTokenRuntime(decimals byte) string {
	a := newEVMAsm()
	a.selector()
	a.onSelector(0x70a08231, "balanceOf")
	a.onSelector(0x313ce567, "decimals")
	a.onSelector(0xa9059cbb, "transfer")
	a.revert()
	a.label("decimals")
	a.push(decimals)
	a.returnTop()
	a.label("balanceOf")
	a.push(4)
	a.op(0x35, 0x54) // CALLDATALOAD, SLOAD
	a.returnTop()
	a.label("transfer")
	a.push(36)
	a.op(0x35)
	a.push(64)
	a.op(0x52) // Amount in memory at 64.
	a.push(64)
	a.op(0x51, 0x33, 0x54, 0x03, 0x33, 0x55) // Debit caller.
	a.push(64)
	a.op(0x51)
	a.push(4)
	a.op(0x35, 0x54, 0x01) // Add to recipient balance.
	a.push(4)
	a.op(0x35, 0x55)
	a.push(4)
	a.op(0x35, 0x33) // Transfer topics, recipient and caller.
	a.push(x402TransferTopic[:]...)
	a.push(32)
	a.push(64)
	a.op(0xa3)
	a.push(1)
	a.returnTop()
	return a.hex()
}

func TestX402PaysAndRevokesOnAnvil(t *testing.T) {
	const chainID = core.Anvil
	reg, err := registry.Load(chainID)
	if err != nil {
		t.Fatal(err)
	}
	token, _ := reg.BySymbol("USDC")
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	owner := core.Address(crypto.PubkeyToAddress(key.PublicKey))
	// Fund a synthetic owner and use the default local account as facilitator. The offer
	// lists a second facilitator, as MetaMask's facilitator pool does.
	facilitator, _ := core.ParseAddress(anvilAccount0)
	second := core.Address{0xfe, 0x01}
	facilitators := []core.Address{facilitator, second} // ascending
	recipient := core.Address{0x34}
	manager := registry.FrameworkAddress(registry.DelegationManager)
	c := newCallOnAnvil(t, func(url string) {
		installX402Framework(t, url)
		mustAnvil(t, url, "anvil_setBalance", owner.Checksum(), "0x56bc75e2d63100000")
		mustAnvil(t, url, "anvil_setCode", owner.Checksum(), "0xef0100"+registry.FrameworkAddress(registry.EIP7702StatelessDeleGator).LowerHex()[2:])
		mustAnvil(t, url, "anvil_setCode", token.Address.Checksum(), x402TestTokenRuntime(token.Decimals))
		mustAnvil(t, url, "anvil_setStorageAt", token.Address.Checksum(), fmt.Sprintf("0x%064x", owner[:]), "0x"+strings.Repeat("0", 58)+"0f4240")
	})
	h := c.h
	c.owner = owner
	setBridgeWallet(t, h, owner, chainID)
	ctx := t.Context()
	keys, err := h.api.grantKeys()
	if err != nil {
		t.Fatal(err)
	}
	session, err := h.api.executionStore.EnsureSessionDelegate(ctx, keys, chainID, owner)
	if err != nil {
		t.Fatal(err)
	}
	now := uint64(h.api.clock().Unix())
	nonce, salt := core.ZeroUnits(), core.UnitsFromUint64(2)
	g := build.Grant{Owner: owner, Session: session, Token: token.Address, X402: true,
		Start: now - 10, Expiry: now + 3600, PeriodSeconds: 3600, PeriodAmount: core.UnitsFromUint64(1_000_000),
		Nonce: &nonce, Salt: &salt}
	root, err := g.Delegation()
	if err != nil {
		t.Fatal(err)
	}
	digest := root.SigningHash(chainID)
	root.Signature, err = crypto.Sign(digest[:], key)
	if err != nil {
		t.Fatal(err)
	}
	root.Signature[64] += 27
	vg := grants.VerifiedGrant{ID: "x402-anvil", ChainID: chainID, Asset: "USDC", Decimals: token.Decimals,
		Grant: g, Delegation: root, DelegationHash: root.Hash()}
	if err := h.api.executionStore.SaveVerifiedGrant(ctx, executionstore.StoredGrant{Grant: vg, RiskHash: [32]byte{1}}); err != nil {
		t.Fatal(err)
	}
	amount := core.UnitsFromUint64(200_000)
	var challenge atomic.Value
	var redeemed atomic.Int32
	// hold makes the merchant keep a verified payment without redeeming it.
	var hold atomic.Bool
	var held atomic.Pointer[x402.Payment]
	var firstRedeem atomic.Value
	merchant := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw := r.Header.Get(egress.HeaderPaymentSignature)
		if raw == "" {
			w.Header().Set(egress.HeaderPaymentRequired, challenge.Load().(string))
			w.WriteHeader(http.StatusPaymentRequired)
			return
		}
		p, err := x402.DecodePayment(raw, chainID, reg)
		if err == nil {
			_, err = x402.VerifyPayment(p)
		}
		if err != nil || p.Offer.Amount != amount || p.Offer.PayTo != recipient || !slices.Equal(p.Offer.Facilitators, facilitators) {
			t.Errorf("facilitator refused payment: %v", err)
			w.WriteHeader(http.StatusPaymentRequired)
			return
		}
		if hold.Load() {
			held.Store(&p)
			fmt.Fprint(w, "{\"results\":[{\"title\":\"Held\",\"url\":\"https://example.com\",\"content\":\"Held\"}]}")
			return
		}
		execution := build.X402Payment{Grant: g, PayTo: recipient, Amount: amount}.X402Execution()
		data, err := build.RedeemX402(chainID, facilitator, p.PermissionContext, execution)
		if err != nil {
			t.Errorf("build redemption: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		call := map[string]string{
			"from": facilitator.Checksum(), "to": manager.Checksum(), "data": hexutil.Encode(data), "gas": "0x7a120",
		}
		if _, err := anvilCall(c.url, "eth_estimateGas", call); err != nil {
			t.Errorf("estimate redemption: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		tx, err := anvilCall(c.url, "eth_sendTransaction", call)
		if err != nil {
			t.Errorf("send redemption: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var hash string
		if err := json.Unmarshal(tx, &hash); err != nil || hash == "" {
			t.Errorf("decode transaction hash: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		// Omit PAYMENT-RESPONSE to make Verity find the redemption on chain by leaf hash.
		firstRedeem.CompareAndSwap(nil, call["data"])
		redeemed.Add(1)
		fmt.Fprint(w, "{\"results\":[{\"title\":\"Paid data\",\"url\":\"https://example.com\",\"content\":\"The paid result\"}]}")
	}))
	t.Cleanup(merchant.Close)
	setChallenge := func(price core.Units) {
		t.Helper()
		req, err := x402.Requirement(chainID, token.Address, recipient, facilitators, price, 60)
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := x402.EncodeRequired(x402.PaymentRequired{Version: x402.Version,
			Resource: &x402.Resource{URL: merchant.URL + "/search"}, Accepts: []json.RawMessage{req}})
		if err != nil {
			t.Fatal(err)
		}
		challenge.Store(encoded)
	}
	setChallenge(amount)
	ep, err := egress.NewSearchEndpoint(egress.SearchEndpointConfig{BaseURL: merchant.URL, Journal: quietTestJournal{}})
	if err != nil {
		t.Fatal(err)
	}
	defer ep.Close()
	search, err := web.NewSearXNG(ep, nil)
	if err != nil {
		t.Fatal(err)
	}
	search.Payer = h.api.newX402Payer(store.X402KindSearch, merchant.URL, false)
	results, err := search.Search(ctx, "ethereum transaction fees")
	if err != nil || len(results) != 1 || redeemed.Load() != 1 {
		t.Fatalf("paid request: %d results, %d redemptions, %v", len(results), redeemed.Load(), err)
	}
	waitLong(t, "the x402 redemption to be confirmed", c.url, 8*time.Second, func() bool {
		h.api.reconcileX402Payments(ctx)
		rows, err := h.store.ListX402Payments(ctx, 10)
		return err == nil && len(rows) == 1 && rows[0].Status == store.X402Settled
	})
	bal := mustAnvil(t, c.url, "eth_call", map[string]string{
		"to": token.Address.Checksum(), "data": fmt.Sprintf("0x70a08231%064x", recipient[:]),
	}, "latest")
	var value hexutil.Bytes
	if err := json.Unmarshal(bal, &value); err != nil || new(big.Int).SetBytes(value).Uint64() != 200_000 {
		t.Fatalf("recipient balance = %s, %v", bal, err)
	}

	// The chain itself refuses what the app never signs: a replay, a changed recipient
	// or amount, a payment above the period limit, and a payment after its expiry.
	redeemableBy := func(from core.Address, pc []byte, payTo core.Address, price core.Units) bool {
		t.Helper()
		execution := build.X402Payment{Grant: g, PayTo: payTo, Amount: price}.X402Execution()
		data, err := build.RedeemX402(chainID, from, pc, execution)
		if err != nil {
			t.Fatal(err)
		}
		_, err = anvilCall(c.url, "eth_estimateGas", map[string]string{
			"from": from.Checksum(), "to": manager.Checksum(), "data": hexutil.Encode(data), "gas": "0x7a120",
		})
		return err == nil
	}
	redeemable := func(pc []byte, payTo core.Address, price core.Units) bool {
		t.Helper()
		return redeemableBy(facilitator, pc, payTo, price)
	}
	if _, err := anvilCall(c.url, "eth_estimateGas", map[string]string{
		"from": facilitator.Checksum(), "to": manager.Checksum(), "data": firstRedeem.Load().(string), "gas": "0x7a120",
	}); err == nil {
		t.Fatal("a redeemed payment can be redeemed again")
	}
	hold.Store(true)
	if _, err := search.Search(ctx, "ethereum transaction fees"); err != nil || held.Load() == nil {
		t.Fatalf("held payment: %v", err)
	}
	pc := held.Load().PermissionContext
	if !redeemable(pc, recipient, amount) {
		t.Fatal("the held payment cannot be redeemed as signed")
	}
	// The open leaf lets any listed facilitator redeem, and RedeemerEnforcer stops anyone else.
	if !redeemableBy(second, pc, recipient, amount) || redeemableBy(core.Address{0x99, 0x01}, pc, recipient, amount) {
		t.Fatal("the facilitator list does not decide who can redeem")
	}
	if redeemable(pc, core.Address{0x35}, amount) || redeemable(pc, recipient, core.UnitsFromUint64(199_999)) {
		t.Fatal("a changed recipient or amount can be redeemed")
	}
	slip := func(price uint64) []byte {
		t.Helper()
		pay := build.X402Payment{Grant: g, Root: root, Facilitators: facilitators, PayTo: recipient,
			Amount: core.UnitsFromUint64(price), Expiry: now + 600, Salt: core.UnitsFromUint64(price)}
		leaf, err := keys.SignX402Redelegation(ctx, chainID, owner, "", pay)
		if err != nil {
			t.Fatal(err)
		}
		pc, err := build.PermissionContextChain(leaf, root)
		if err != nil {
			t.Fatal(err)
		}
		return pc
	}
	// 800000 of the 1000000 period limit is left on chain.
	if !redeemable(slip(100_000), recipient, core.UnitsFromUint64(100_000)) || redeemable(slip(900_000), recipient, core.UnitsFromUint64(900_000)) {
		t.Fatal("the period limit does not bound a payment on chain")
	}
	// The app subtracts the unredeemed held payment: 700000 fits the chain but not 600000.
	setChallenge(core.UnitsFromUint64(700_000))
	_, err = h.api.newX402Payer(store.X402KindSearch, merchant.URL, false).Pay(ctx, merchant.URL+"/search", challenge.Load().(string))
	if apiCode(err) != "x402_budget_exhausted" {
		t.Fatalf("payment above the unreserved budget: %v", err)
	}
	setChallenge(amount)
	hold.Store(false)
	mustAnvil(t, c.url, "evm_increaseTime", 120)
	mustAnvil(t, c.url, "evm_mine")
	if redeemable(pc, recipient, amount) {
		t.Fatal("an expired payment can be redeemed")
	}
	h.notifier.mu.Lock()
	before := len(h.notifier.notices)
	h.notifier.mu.Unlock()
	waitLong(t, "the expired payment to be marked unused", c.url, 8*time.Second, func() bool {
		h.api.reconcileX402Payments(ctx)
		view, err := h.api.ListX402Payments(ctx, ListX402PaymentsRequest{})
		if err != nil || len(view.Payments) != 2 {
			return false
		}
		for _, p := range view.Payments {
			if p.ExpiredUnused != (p.Status == store.X402Signed) {
				return false
			}
		}
		return true
	})
	h.notifier.mu.Lock()
	updated := slices.ContainsFunc(h.notifier.notices[before:], func(n Notice) bool { return n.Kind == "x402.updated" })
	h.notifier.mu.Unlock()
	if !updated {
		t.Fatal("the Grants view was not notified about the expired payment")
	}

	c.forkSimulator(t)
	revoke, err := h.api.RevokeGrant(ctx, RevokeGrantRequest{GrantID: vg.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := search.Search(ctx, "ethereum transaction fees"); err == nil || redeemed.Load() != 1 {
		t.Fatalf("payment while revoke is pending: %d redemptions, %v", redeemed.Load(), err)
	}
	req := c.bridge.disables[0]
	action, err := h.api.executionStore.GetCallAction(ctx, revoke.ActionID)
	if err != nil {
		t.Fatal(err)
	}
	var snapshot execution.CallSnapshot
	if err := json.Unmarshal(action.Snapshot, &snapshot); err != nil {
		t.Fatal(err)
	}
	to, id := common.HexToAddress(req.To), new(big.Int).SetUint64(uint64(chainID))
	tx, err := types.SignNewTx(key, types.LatestSignerForChainID(id), &types.DynamicFeeTx{
		ChainID: id, Nonce: action.Nonce, To: &to, Data: req.Data, Gas: req.GasLimit,
		GasFeeCap: snapshot.Review.Quote.MaxFee.BigInt(), GasTipCap: snapshot.Review.Quote.PriorityFee.BigInt(),
	})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := tx.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	var hash common.Hash
	if err := json.Unmarshal(mustAnvil(t, c.url, "eth_sendRawTransaction", hexutil.Encode(encoded)), &hash); err != nil || hash != tx.Hash() {
		t.Fatalf("broadcast revoke: %s, %v", hash.Hex(), err)
	}
	c.answerHash(t, c.operation(t, revoke.Operation.OperationID), revoke.ActionID, hash)
	listed, err := h.api.ListGrants(ctx, ListGrantsRequest{})
	if err != nil || len(listed.Grants) != 1 || listed.Grants[0].Status != string(grants.StatusRevoked) {
		t.Fatalf("chain revoke: %+v, %v", listed.Grants, err)
	}
	if _, err := search.Search(ctx, "ethereum transaction fees"); err == nil || redeemed.Load() != 1 {
		t.Fatalf("revoked payment: %d redemptions, %v", redeemed.Load(), err)
	}
}
