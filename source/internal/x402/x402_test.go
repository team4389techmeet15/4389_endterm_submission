package x402

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"slices"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"

	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/decode"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/secrets"
	"accesslayer/internal/session"
)

var (
	payTo       = core.Address{0x50, 0x01}
	facilitator = core.Address{0xfa, 0xc1}
)

func sepoliaUSDC(t *testing.T) (registry.Registry, registry.Token) {
	t.Helper()
	reg, err := registry.Load(core.Sepolia)
	if err != nil {
		t.Fatal(err)
	}
	usdc, ok := reg.BySymbol("USDC")
	if !ok {
		t.Fatal("no USDC on Sepolia")
	}
	return reg, usdc
}

func required(t *testing.T, accepts ...json.RawMessage) string {
	t.Helper()
	h, err := EncodeRequired(PaymentRequired{Version: Version, Resource: &Resource{URL: "https://api.example.com/data"}, Accepts: accepts})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestSelectPicksThePayableRequirement(t *testing.T) {
	reg, usdc := sepoliaUSDC(t)
	good, _ := Requirement(core.Sepolia, usdc.Address, payTo, []core.Address{facilitator}, units(10000), 60)
	eip3009 := json.RawMessage(`{"scheme":"exact","network":"eip155:11155111","amount":"1","asset":"` + usdc.Address.Checksum() + `","payTo":"` + payTo.Checksum() + `","maxTimeoutSeconds":60,"extra":{"name":"USDC","version":"2"}}`)
	otherChain, _ := Requirement(core.Anvil, usdc.Address, payTo, []core.Address{facilitator}, units(1), 60)
	noFac := json.RawMessage(strings.Replace(string(good), facilitator.Checksum(), "", 1))
	weth, _ := reg.BySymbol("WETH")
	nonUSDC, _ := Requirement(core.Sepolia, weth.Address, payTo, []core.Address{facilitator}, units(1), 60)
	pr, err := DecodeRequired(required(t, eip3009, otherChain, noFac, nonUSDC, good))
	if err != nil {
		t.Fatal(err)
	}
	o, err := Select(pr, core.Sepolia, reg)
	if err != nil || o.PayTo != payTo || !slices.Equal(o.Facilitators, []core.Address{facilitator}) || o.Amount.String() != "10000" || o.Token.Symbol != "USDC" || o.ResourceHost() != "api.example.com" {
		t.Fatalf("offer = %+v, %v", o, err)
	}
	pr, _ = DecodeRequired(required(t, eip3009))
	if _, err := Select(pr, core.Sepolia, reg); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("eip3009 only: err = %v", err)
	}
	pr, _ = DecodeRequired(required(t, nonUSDC))
	if _, err := Select(pr, core.Sepolia, reg); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("WETH only: err = %v", err)
	}
	for _, bad := range []string{"", "!!", base64.StdEncoding.EncodeToString([]byte(`{"x402Version":1,"accepts":[{}]}`)),
		base64.StdEncoding.EncodeToString([]byte(`{"x402Version":2,"accepts":[]}`))} {
		if _, err := DecodeRequired(bad); !errors.Is(err, ErrMalformed) {
			t.Fatalf("DecodeRequired(%q) err = %v", bad, err)
		}
	}
	for _, amt := range []string{"0", "-1", "01", "1.5", "abc", strings.Repeat("9", 80)} {
		if _, ok := parseAmount(amt); ok {
			t.Fatalf("amount %q accepted", amt)
		}
	}
}

func TestDecodeRequiredRequiresAnAbsoluteHTTPResource(t *testing.T) {
	for _, resource := range []*Resource{nil, {}, {URL: "/data"}, {URL: "//example.com/data"},
		{URL: "ftp://example.com/data"}, {URL: "https://"}, {URL: "https://user@example.com/data"},
		{URL: "https://example.com/data#fragment"}, {URL: "https://example.com:99999/data"}} {
		header, err := EncodeRequired(PaymentRequired{Version: Version, Resource: resource, Accepts: []json.RawMessage{json.RawMessage(`{}`)}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := DecodeRequired(header); !errors.Is(err, ErrMalformed) {
			t.Errorf("DecodeRequired with resource %+v = %v", resource, err)
		}
	}
	for _, resource := range []string{"https://example.com/data?type=1", "http://127.0.0.1:8080/data", "http://[::1]:8080/data"} {
		header, err := EncodeRequired(PaymentRequired{Version: Version, Resource: &Resource{URL: resource}, Accepts: []json.RawMessage{json.RawMessage(`{}`)}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := DecodeRequired(header); err != nil {
			t.Errorf("DecodeRequired with resource %q = %v", resource, err)
		}
	}
}

func signRoot(t *testing.T, d build.Delegation, key *ecdsa.PrivateKey) build.Delegation {
	t.Helper()
	digest := d.SigningHash(core.Sepolia)
	sig, err := crypto.Sign(digest[:], key)
	if err != nil {
		t.Fatal(err)
	}
	sig[64] += 27
	d.Signature = sig
	return d
}

type fixture struct {
	reg      registry.Registry
	offer    Offer
	keys     *session.KeyManager
	owner    core.Address
	sessionA core.Address
	pay      build.X402Payment
}

func newFixture(t *testing.T, amount int64) fixture {
	t.Helper()
	reg, usdc := sepoliaUSDC(t)
	ownerKey, _ := crypto.GenerateKey()
	owner := core.Address(crypto.PubkeyToAddress(ownerKey.PublicKey))
	keys, err := session.NewKeyManager(secrets.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	sess, err := keys.Create(context.Background(), core.Sepolia, owner)
	if err != nil {
		t.Fatal(err)
	}
	nonce, salt := core.ZeroUnits(), units(7)
	g := build.Grant{Owner: owner, Session: sess, Token: usdc.Address, PeriodAmount: units(5_000_000), PeriodSeconds: 86400,
		Start: 1000, Expiry: 2_000_000_000, Nonce: &nonce, Salt: &salt, X402: true}
	root, err := g.Delegation()
	if err != nil {
		t.Fatal(err)
	}
	root = signRoot(t, root, ownerKey)
	req, _ := Requirement(core.Sepolia, usdc.Address, payTo, []core.Address{facilitator}, units(amount), 60)
	pr, _ := DecodeRequired(required(t, req))
	o, err := Select(pr, core.Sepolia, reg)
	if err != nil {
		t.Fatal(err)
	}
	pay := build.X402Payment{Grant: g, Root: root, Facilitators: o.Facilitators, PayTo: o.PayTo, Amount: o.Amount, Expiry: 1_800_000_000, Salt: units(99)}
	return fixture{reg: reg, offer: o, keys: keys, owner: owner, sessionA: sess, pay: pay}
}

func (f fixture) header(t *testing.T) string {
	t.Helper()
	leaf, err := f.keys.SignX402Redelegation(context.Background(), core.Sepolia, f.owner, "", f.pay)
	if err != nil {
		t.Fatal(err)
	}
	pc, err := build.PermissionContextChain(leaf, f.pay.Root)
	if err != nil {
		t.Fatal(err)
	}
	h, err := EncodePayment(f.offer, f.owner, pc)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestPaymentRoundTripVerifies(t *testing.T) {
	f := newFixture(t, 250_000)
	h := f.header(t)
	p, err := DecodePayment(h, core.Sepolia, f.reg)
	if err != nil {
		t.Fatal(err)
	}
	v, err := VerifyPayment(p)
	if err != nil {
		t.Fatal(err)
	}
	// The leaf is open, and only the listed facilitator may redeem it.
	last := v.Leaf.Caveats[len(v.Leaf.Caveats)-1]
	if v.Session != f.sessionA || v.Expiry != 1_800_000_000 || v.Leaf.Delegate != build.AnyDelegate ||
		last.Enforcer != registry.FrameworkAddress(registry.RedeemerEnforcer) || !bytes.Equal(last.Terms, facilitator[:]) {
		t.Fatalf("verified = %+v", v)
	}
	// The facilitator redeems exactly transfer(payTo, amount) on the token.
	exec := f.pay.X402Execution()
	if core.Address(exec[:20]) != f.offer.Token.Address || len(exec) != 20+32+68 {
		t.Fatalf("execution = %x", exec)
	}
	if _, err := build.RedeemX402(core.Sepolia, facilitator, p.PermissionContext, exec); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyRejectsTamperedPayments(t *testing.T) {
	f := newFixture(t, 250_000)
	p, _ := DecodePayment(f.header(t), core.Sepolia, f.reg)

	higher := p
	higher.Offer.Amount = units(250_001)
	other := p
	other.Offer.PayTo = core.Address{0x66}
	wrongFac := p
	wrongFac.Offer.Facilitators = []core.Address{{0x77}}
	moreFac := p
	moreFac.Offer.Facilitators = []core.Address{facilitator, {0xfe}}
	wrongPayer := p
	wrongPayer.Delegator = core.Address{0x88}
	flipped := p
	flipped.PermissionContext = append([]byte{}, p.PermissionContext...)
	flipped.PermissionContext[len(flipped.PermissionContext)-40] ^= 1
	for name, bad := range map[string]Payment{"amount": higher, "payTo": other, "facilitator": wrongFac, "facilitators": moreFac, "payer": wrongPayer, "bytes": flipped} {
		if _, err := VerifyPayment(bad); err == nil {
			t.Fatalf("%s: tampered payment verified", name)
		}
	}
}

func TestVerifyPaymentRequiresCanonicalSignaturesAndEmptyCaveatArgs(t *testing.T) {
	f := newFixture(t, 250_000)
	p, err := DecodePayment(f.header(t), core.Sepolia, f.reg)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		index int
		alter func(*build.Delegation)
	}{
		{"leaf signature", 0, makeHighS},
		{"root signature", 1, makeHighS},
		{"leaf args", 0, func(d *build.Delegation) { d.Caveats[0].Args = []byte{1} }},
		{"root args", 1, func(d *build.Delegation) { d.Caveats[0].Args = []byte{1} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decoded, err := decode.PermissionContext(p.PermissionContext)
			if err != nil {
				t.Fatal(err)
			}
			chain := []build.Delegation{toBuild(decoded[0]), toBuild(decoded[1])}
			tc.alter(&chain[tc.index])
			bad := p
			bad.PermissionContext, err = build.PermissionContextChain(chain...)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := VerifyPayment(bad); !errors.Is(err, ErrInvalidChain) {
				t.Fatalf("VerifyPayment = %v", err)
			}
		})
	}
}

func makeHighS(d *build.Delegation) {
	sig := bytes.Clone(d.Signature)
	s := new(big.Int).SetBytes(sig[32:64])
	s.Sub(crypto.S256().Params().N, s).FillBytes(sig[32:64])
	sig[64] = 55 - sig[64]
	d.Signature = sig
}

func TestSessionKeySignsOnlyBoundRedelegations(t *testing.T) {
	f := newFixture(t, 250_000)
	ctx := context.Background()
	over := f.pay
	over.Amount = units(5_000_001) // above the grant's period amount
	late := f.pay
	late.Expiry = f.pay.Grant.Expiry + 1
	notX402 := f.pay
	notX402.Grant.X402 = false
	toOwner := f.pay
	toOwner.PayTo = f.owner
	for name, p := range map[string]build.X402Payment{"over": over, "late": late, "notX402": notX402, "toOwner": toOwner} {
		if _, err := f.keys.SignX402Redelegation(ctx, core.Sepolia, f.owner, "", p); !errors.Is(err, session.ErrNotRedelegation) {
			t.Fatalf("%s: err = %v", name, err)
		}
	}
}

func TestDecodeSettlementKeepsOnlySafeFields(t *testing.T) {
	h, _ := EncodeSettlement(Settlement{Success: false, ErrorReason: "insufficient_funds <script>", Transaction: "0x12", Network: "eip155:11155111"})
	s, err := DecodeSettlement(h)
	if err != nil || s.Transaction != "" || s.ErrorReason != "insufficient_fundsscript" {
		t.Fatalf("settlement = %+v, %v", s, err)
	}
	tx := "0x" + strings.Repeat("ab", 32)
	h, _ = EncodeSettlement(Settlement{Success: true, Transaction: tx})
	if s, _ := DecodeSettlement(h); !s.Success || s.Transaction != tx {
		t.Fatalf("settlement = %+v", s)
	}
}

func units(v int64) core.Units { return core.UnitsFromUint64(uint64(v)) }

// MetaMask's x402 server (@metamask/x402 1.0.0) publishes extra.assetTransferMethod and
// extra.facilitatorAddresses, next to the name and version that ExactEvmScheme adds. The
// addresses are the Base Sepolia facilitators that MetaMask's /supported listed on
// 2026-12-01, given here out of order and with a repeat.
func TestSelectAcceptsMetaMaskRequirement(t *testing.T) {
	reg, err := registry.Load(core.BaseSepolia)
	if err != nil {
		t.Fatal(err)
	}
	usdc, _ := reg.BySymbol("USDC")
	a, b, c := "0xC066ac5D385419B1A8c43A0E146fA439837a8B8c", "0xB01caEa8c6C47bbf4F4b4c5080Ca642043359C2E", "0xB42F812A44c22cc6b861478900401ee759EbEAD6"
	req := func(facs string) json.RawMessage {
		extra := `{"name":"USDC","version":"2","assetTransferMethod":"erc7710"` + facs + `}`
		return json.RawMessage(`{"scheme":"exact","network":"eip155:84532","amount":"10000","asset":"` + usdc.Address.Checksum() +
			`","payTo":"` + payTo.Checksum() + `","maxTimeoutSeconds":300,"extra":` + extra + `}`)
	}
	pr, err := DecodeRequired(required(t, req(`,"facilitatorAddresses":["`+a+`","`+b+`","`+c+`","`+strings.ToLower(a)+`"]`)))
	if err != nil {
		t.Fatal(err)
	}
	o, err := Select(pr, core.BaseSepolia, reg)
	if err != nil {
		t.Fatal(err)
	}
	if got := o.FacilitatorList(); got != b+","+c+","+a {
		t.Fatalf("facilitators = %s", got)
	}
	nine := strings.Repeat(`"`+a+`",`, 8) + `"` + b + `"`
	for name, facs := range map[string]string{
		"missing": ``, "empty": `,"facilitatorAddresses":[]`, "nine": `,"facilitatorAddresses":[` + nine + `]`,
		"zero":    `,"facilitatorAddresses":["0x0000000000000000000000000000000000000000"]`,
		"any":     `,"facilitatorAddresses":["0x0000000000000000000000000000000000000a11"]`,
		"manager": `,"facilitatorAddresses":["` + registry.FrameworkAddress(registry.DelegationManager).Checksum() + `"]`,
		"string":  `,"facilitatorAddresses":"` + a + `"`,
	} {
		pr, err := DecodeRequired(required(t, req(facs)))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Select(pr, core.BaseSepolia, reg); !errors.Is(err, ErrUnsupported) {
			t.Fatalf("%s: err = %v", name, err)
		}
	}
}
