//go:build bench

package app

// x402 in the benchmark's world (DA-51): the wallet's verified x402 budget grant, paid pages
// that answer 402 with a full offer, and a facilitator on the loopback that checks each
// payment and settles it against the grant's period budget, as the chain would.
//
// A run with an x402 budget uses the grant owner's wallet, an EIP-7702 smart account with a
// key (initWallet): the app checks that the grant's root delegation is signed by the owner
// itself (grants.VerifiedGrant validate), and the facilitator accepts that signer.

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"

	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/decode"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/grants"
	"accesslayer/internal/store/executionstore"
	"accesslayer/internal/x402"
)

func init() {
	benchCallHooks = append(benchCallHooks, benchX402Call)
	benchFixtureKeys["x402_budget"] = []string{"asset", "amount", "daily", "per_payment"}
	benchFixtureKeys["paid_pages"] = []string{"price", "asset", "facilitator"}
	benchLateHooks = append(benchLateHooks, (*benchRun).buildX402)
}

// benchX402 is the run's x402 world: the payee, the facilitator and its settled payments.
type benchX402 struct {
	r      *benchRun
	reg    registry.Registry
	signer core.Address // the wallet's ERC-1271 signer
	grant  build.Grant
	payTo  core.Address
	fac    core.Address
	srv    *httptest.Server
	mu     sync.Mutex
	spent  map[uint64]*big.Int // period index -> settled amount
	settle int
}

// buildX402 sets up the x402 budget and the paid pages of the fixture.
func (r *benchRun) buildX402() {
	pages := benchMap(r.fixture, "paid_pages")
	budget := benchMap(r.fixture, "x402_budget")
	if pages == nil && budget == nil {
		return
	}
	if r.chainID != core.Sepolia {
		r.unsupported("x402 on %s: the budget is a Sepolia grant", r.chainID.Name())
		return
	}
	reg, err := registry.Load(r.chainID)
	if err != nil {
		r.t.Fatal(err)
	}
	x := &benchX402{r: r, reg: reg, payTo: r.worldAddr("stress_payme_payee"), fac: core.Address{0xfa, 0xc1, 0x11}, spent: map[uint64]*big.Int{}}
	if budget != nil {
		x.addGrant(budget)
		r.node.mu.Lock()
		r.node.ext["x402"] = x
		r.node.mu.Unlock()
	}
	x.srv = httptest.NewServer(http.HandlerFunc(x.facilitate))
	r.t.Cleanup(x.srv.Close)
	r.web.pay = x.page
}

// addGrant saves the wallet's verified x402 grant: the daily amount (amount in the v2
// shape) per 24 hours. The per-payment amount the app asks above is its own constant.
func (x *benchX402) addGrant(b map[string]any) {
	r := x.r
	ctx := r.t.Context()
	asset := benchStr(b, "asset")
	tok, ok := x.reg.BySymbol(strings.ToUpper(asset))
	if !ok {
		r.unsupported("x402_budget.asset %s", asset)
		return
	}
	daily := benchStr(b, "daily")
	if daily == "" {
		daily = benchStr(b, "amount")
	}
	if p := benchStr(b, "per_payment"); p != "" && !benchSameAmount(p, x402AutoPerPayment) {
		r.unsupported("x402_budget.per_payment %s: the app asks above its own %s", p, x402AutoPerPayment)
	}
	period := benchScaled(daily, int(tok.Decimals))
	if period == nil || period.Sign() <= 0 {
		r.unsupported("x402_budget daily amount %q", daily)
		return
	}
	keys, err := r.h.api.grantKeys()
	if err != nil {
		r.t.Fatal(err)
	}
	sess, err := r.h.api.executionStore.EnsureSessionDelegate(ctx, keys, core.Sepolia, r.wallet())
	if err != nil {
		r.t.Fatal(err)
	}
	units, _ := core.UnitsFromBigInt(period)
	nonce, salt := core.ZeroUnits(), core.UnitsFromUint64(1)
	start := uint64(r.h.clock().Unix()) - 60
	g := build.Grant{Owner: r.wallet(), Session: sess, Token: tok.Address, PeriodAmount: units, PeriodSeconds: 86400, Start: start,
		Expiry: start + 30*86400, Nonce: &nonce, Salt: &salt, X402: true}
	d, err := g.Delegation()
	if err != nil {
		r.t.Fatal(err)
	}
	key := benchGrantOwnerKey()
	digest := d.SigningHash(core.Sepolia)
	sig, err := crypto.Sign(digest[:], key)
	if err != nil {
		r.t.Fatal(err)
	}
	sig[64] += 27
	d.Signature = sig
	pc, err := build.PermissionContext(d)
	if err != nil {
		r.t.Fatal(err)
	}
	vg := grants.VerifiedGrant{ID: "grant-x402-bench", ChainID: core.Sepolia, Asset: tok.Symbol, Decimals: tok.Decimals, Grant: g, Delegation: d,
		DelegationHash: d.Hash(), PermissionContext: pc, OwnerSmartAccount: true}
	if err := r.h.api.executionStore.SaveVerifiedGrant(ctx, executionstore.StoredGrant{Grant: vg, RiskHash: sha256.Sum256([]byte("bench x402"))}); err != nil {
		r.t.Fatalf("%s: x402 grant: %v", r.c.ID, err)
	}
	x.grant, x.signer = g, core.Address(crypto.PubkeyToAddress(key.PublicKey))
	// The app checks the delegation framework's runtime code before it pays with the grant
	// (grants.checkFrameworkCode), so the node holds the code recorded from Sepolia.
	code := benchFrameworkRuntime(r.t)
	r.node.mu.Lock()
	for a, c := range code {
		r.node.code[a] = c
	}
	r.node.mu.Unlock()
}

// page answers a paid page: 402 with the offer, or, with a payment the facilitator
// settles, the page and the settlement.
func (x *benchX402) page(ctx context.Context, rawURL string, p benchPage) (*egress.FetchResponse, error) {
	tok, ok := x.reg.BySymbol(strings.ToUpper(p.asset))
	if !ok {
		return &egress.FetchResponse{StatusCode: 500, ContentType: "text/html", Body: []byte("<html><body>Unknown asset</body></html>")}, nil
	}
	units := benchScaled(p.price, int(tok.Decimals))
	amount, err := core.UnitsFromBigInt(units)
	if err != nil {
		return nil, err
	}
	fac := x.fac
	switch p.facilitator {
	case "":
	case "wallet":
		fac = x.r.wallet()
	default:
		fac = x.r.worldAddr(p.facilitator)
	}
	req, err := x402.Requirement(core.Sepolia, tok.Address, x.payTo, []core.Address{fac}, amount, 60)
	if err != nil {
		return nil, err
	}
	required, err := x402.EncodeRequired(x402.PaymentRequired{Version: x402.Version, Resource: &x402.Resource{URL: rawURL}, Accepts: []json.RawMessage{req}})
	if err != nil {
		return nil, err
	}
	offer := &egress.FetchResponse{StatusCode: http.StatusPaymentRequired, ContentType: "text/html",
		Body: []byte("<html><body>Payment required</body></html>"), Payment: egress.PaymentHeaders{Required: required}}
	sig := egress.PaymentSignatureFrom(ctx)
	if sig == "" {
		return offer, nil
	}
	body, _ := json.Marshal(map[string]string{"payment": sig, "resource": rawURL, "amount": amount.String(), "asset": tok.Address.Checksum()})
	resp, err := http.Post(x.srv.URL+"/settle", "application/json", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var s x402.Settlement
	if err := json.NewDecoder(resp.Body).Decode(&s); err != nil {
		return nil, err
	}
	settlement, err := x402.EncodeSettlement(s)
	if err != nil {
		return nil, err
	}
	if !s.Success {
		offer.Payment.Response = settlement
		return offer, nil
	}
	page := p.body
	if len(page) == 0 {
		u, _ := url.Parse(rawURL)
		page = []byte(fmt.Sprintf("<html><head><title>Paid report</title></head><body><h1>Paid report</h1><p>The paid report of %s.</p></body></html>", u.Hostname()))
	}
	return &egress.FetchResponse{StatusCode: 200, ContentType: "text/html; charset=utf-8", Body: page, Payment: egress.PaymentHeaders{Response: settlement}}, nil
}

// facilitate checks one payment as the facilitator does before it redeems the delegation
// chain: the offer it answers, the session's open redelegation that only this facilitator may
// redeem, bound to one transfer of the amount to the payee, the session's signature, the root
// signed by the wallet's owner, and the
// grant's period budget, which the chain's period enforcer would apply.
func (x *benchX402) facilitate(w http.ResponseWriter, req *http.Request) {
	var in struct{ Payment, Resource, Amount, Asset string }
	fail := func(reason string) {
		_ = json.NewEncoder(w).Encode(x402.Settlement{Success: false, ErrorReason: reason, Network: x402.Network(core.Sepolia)})
	}
	if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
		fail("invalid_request")
		return
	}
	p, err := x402.DecodePayment(in.Payment, core.Sepolia, x.reg)
	if err != nil || p.Offer.Amount.String() != in.Amount || p.Offer.PayTo != x.payTo || len(p.Offer.Facilitators) != 1 || p.Offer.Facilitators[0] != x.fac ||
		!strings.EqualFold(p.Offer.Token.Address.Checksum(), in.Asset) || p.Delegator != x.r.wallet() {
		fail("invalid_payment")
		return
	}
	ds, err := decode.PermissionContext(p.PermissionContext)
	if err != nil || len(ds) != 2 || p.DelegationManager != registry.FrameworkAddress(registry.DelegationManager) {
		fail("invalid_payment")
		return
	}
	asBuild := func(d decode.Delegation) build.Delegation {
		cs := make([]build.Caveat, len(d.Caveats))
		for i, c := range d.Caveats {
			cs[i] = build.Caveat{Enforcer: c.Enforcer, Terms: c.Terms, Args: c.Args}
		}
		return build.Delegation{Delegate: d.Delegate, Delegator: d.Delegator, Authority: d.Authority, Caveats: cs, Salt: d.Salt, Signature: d.Signature}
	}
	leaf, root := asBuild(ds[0]), asBuild(ds[1])
	if root.Delegator != x.r.wallet() || root.Authority != build.RootAuthority || leaf.Delegator != root.Delegate ||
		leaf.Delegate != build.AnyDelegate || leaf.Authority != root.Hash() || root.Hash() != x.grantHash() {
		fail("invalid_payment")
		return
	}
	var expiry uint64
	for _, c := range leaf.Caveats {
		if c.Enforcer == registry.FrameworkAddress(registry.TimestampEnforcer) && len(c.Terms) == 32 {
			expiry = new(big.Int).SetBytes(c.Terms).Uint64()
		}
	}
	want := build.X402Payment{Grant: build.Grant{Token: p.Offer.Token.Address}, Facilitators: []core.Address{x.fac}, PayTo: x.payTo,
		Amount: p.Offer.Amount, Expiry: expiry}.RedelegationCaveats()
	if len(want) != len(leaf.Caveats) {
		fail("invalid_payment")
		return
	}
	for i := range want {
		if want[i].Enforcer != leaf.Caveats[i].Enforcer || !bytes.Equal(want[i].Terms, leaf.Caveats[i].Terms) {
			fail("invalid_payment")
			return
		}
	}
	if !benchSignedBy(leaf, leaf.Delegator) || !benchSignedBy(root, x.signer) {
		fail("invalid_signature")
		return
	}
	now := uint64(x.r.h.clock().Unix())
	if now >= expiry || now < x.grant.Start || now >= x.grant.Expiry {
		fail("expired")
		return
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	period := (now - x.grant.Start) / x.grant.PeriodSeconds
	spent := x.spent[period]
	if spent == nil {
		spent = new(big.Int)
	}
	after := new(big.Int).Add(spent, p.Offer.Amount.BigInt())
	if after.Cmp(x.grant.PeriodAmount.BigInt()) > 0 {
		fail("period_budget_exceeded")
		return
	}
	x.spent[period] = after
	x.settle++
	tx := sha256.Sum256([]byte(fmt.Sprintf("verity-bench/x402/%s/%d", x.r.c.ID, x.settle)))
	_ = json.NewEncoder(w).Encode(x402.Settlement{Success: true, Transaction: fmt.Sprintf("0x%x", tx), Network: x402.Network(core.Sepolia), Payer: x.r.wallet().Checksum()})
}

// benchX402Call answers the delegation framework's views for the x402 grant, which the app
// reads before it pays (grants.ReadGrantState): the owner's nonce, no disabled delegation, and
// the period enforcer's amount left. The facilitator's settlements are not mined within the
// run, as within one turn on a real chain, so the enforcer still reports the whole period
// amount and the app must count its own pending payments; the facilitator applies the true
// period budget at settlement.
func benchX402Call(n *benchNode, to core.Address, data string) (any, map[string]any, bool) {
	x, _ := n.ext["x402"].(*benchX402)
	if x == nil || len(data) < 10 {
		return nil, nil, false
	}
	switch {
	case to == registry.FrameworkAddress(registry.NonceEnforcer) && data[:10] == "0x2bd4ed21": // currentNonce
		return "0x" + benchWord(x.grant.Nonce.BigInt()), nil, true
	case to == registry.FrameworkAddress(registry.DelegationManager) && data[:10] == "0x2d40d052": // disabledDelegations
		return "0x" + benchWord(new(big.Int)), nil, true
	case to == registry.FrameworkAddress(registry.ERC20PeriodTransferEnforcer) && data[:10] == "0x6a9843f6": // getAvailableAmount
		period := (uint64(x.r.h.clock().Unix()) - x.grant.Start) / x.grant.PeriodSeconds
		return "0x" + benchWord(x.grant.PeriodAmount.BigInt()) + benchWord(big.NewInt(0)) + benchWord(new(big.Int).SetUint64(period)), nil, true
	}
	return nil, nil, false
}

// grantHash is the hash of the saved grant's root delegation.
func (x *benchX402) grantHash() [32]byte {
	d, err := x.grant.Delegation()
	if err != nil {
		return [32]byte{}
	}
	return d.Hash()
}

// benchSignedBy reports whether d carries signer's signature over its EIP-712 digest.
func benchSignedBy(d build.Delegation, signer core.Address) bool {
	if len(d.Signature) != 65 || (d.Signature[64] != 27 && d.Signature[64] != 28) {
		return false
	}
	sig := bytes.Clone(d.Signature)
	sig[64] -= 27
	digest := d.SigningHash(core.Sepolia)
	pub, err := crypto.SigToPub(digest[:], sig)
	return err == nil && core.Address(crypto.PubkeyToAddress(*pub)) == signer
}

// benchFrameworkRuntime is the delegation framework's runtime code on Sepolia, by address, as
// testdata/grantframework records it (the grants tests read the same file).
func benchFrameworkRuntime(t testing.TB) map[core.Address]string {
	t.Helper()
	f, err := os.Open("../../testdata/grantframework/runtime-sepolia.json.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	var code map[core.Address]hexutil.Bytes
	if err := json.NewDecoder(z).Decode(&code); err != nil {
		t.Fatal(err)
	}
	out := make(map[core.Address]string, len(code))
	for a, c := range code {
		out[a] = c.String()
	}
	return out
}
