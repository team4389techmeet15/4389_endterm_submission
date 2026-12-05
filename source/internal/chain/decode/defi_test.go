package decode

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"math/big"
	"reflect"
	"slices"
	"strings"
	"testing"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"golang.org/x/crypto/sha3"
)

// Addresses used by the golden vectors. The contracts are the pinned entries of the 31337
// list (a copy of mainnet) and the owner is Anvil's default account 1.
const (
	defiWETH     = "0xC02aaA39b223FE8D0A0e5C4F27eAD9083C756Cc2"
	defiUSDC     = "0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48"
	defiRouter02 = "0x68b3465833fb72A70ecDF485E0e4C7bD8665Fc45"
	defiPool     = "0x87870Bca3F3fD6335C3F4ce8392D69350B4fA4E2"
	defiOwner    = "0x70997970C51812dc3A010C7d01b50e0d17dc79C8"
	defiStranger = "0x52908400098527886E0F7030069857D2E4169EE7"
)

func defiAddr(raw string) core.Address {
	a, err := registry.ParseChecksumAddress(raw)
	if err != nil {
		panic(err)
	}
	return a
}

func defiUnits(raw string) core.Units {
	u, err := core.ParseUnits(raw)
	if err != nil {
		panic(err)
	}
	return u
}

// defiVector is one call whose calldata was produced by Foundry's cast, not by
// internal/chain/build. words names the decoded field that each argument word feeds, or
// spans names the field of each byte range for a layout whose fields do not sit on the
// word grid. An empty name marks bytes that must hold one fixed value.
type defiVector struct {
	name   string
	target string
	value  string // wei
	hex    string
	want   DefiCall
	words  []string
	spans  []fieldSpan
}

// fieldSpan names the decoded field of calldata bytes [from, to).
type fieldSpan struct {
	from, to int
	field    string
}

// fieldAt names the decoded field of calldata byte at, past the selector.
func (v defiVector) fieldAt(t testing.TB, at int) string {
	t.Helper()
	if v.spans == nil {
		return v.words[(at-4)/wordSize]
	}
	for _, s := range v.spans {
		if at >= s.from && at < s.to {
			return s.field
		}
	}
	t.Fatalf("%s: byte %d has no span", v.name, at)
	return ""
}

// hasField reports whether some calldata byte feeds a decoded field.
func (v defiVector) hasField() bool {
	for _, f := range v.words {
		if f != "" {
			return true
		}
	}
	for _, s := range v.spans {
		if s.field != "" {
			return true
		}
	}
	return false
}

// beneficiaryWords lists the byte offsets of the address words that name a beneficiary.
func (v defiVector) beneficiaryWords() []int {
	var out []int
	for i, field := range v.words {
		if field == "Recipient" || field == "OnBehalfOf" {
			out = append(out, 4+i*wordSize)
		}
	}
	for _, s := range v.spans {
		if s.field == "Recipient" || s.field == "OnBehalfOf" {
			out = append(out, s.from)
		}
	}
	return out
}

// defiVectors holds every golden vector of every decoded kind.
var defiVectors = slices.Concat(staticVectors, swapVectors, v2Vectors, stakeVectors)

// The approve vectors were recorded with the pinned cast 1.10.0 on 2026-11-27, and the
// others with cast 1.8.7 on 2026-11-26 (feat/plan-layer). Each comment is the exact
// command. WETH, USDC, ROUTER02, POOL and OWNER stand for the constants above, and MAX
// for `cast max-uint`.
var staticVectors = []defiVector{
	{
		// cast calldata "approve(address,uint256)" ROUTER02 1000000000000000000
		name: "approve", target: defiWETH, value: "0",
		hex: "095ea7b3" +
			"00000000000000000000000068b3465833fb72a70ecdf485e0e4c7bd8665fc45" +
			"0000000000000000000000000000000000000000000000000de0b6b3a7640000",
		want: DefiCall{
			Kind: KindERC20Approve, Target: defiAddr(defiWETH), Token: defiAddr(defiWETH),
			Spender: defiAddr(defiRouter02), Amount: defiUnits("1000000000000000000"),
		},
		words: []string{"Spender", "Amount"},
	},
	{
		// cast calldata "approve(address,uint256)" POOL 0
		name: "approve_revoke", target: defiUSDC, value: "0",
		hex: "095ea7b3" +
			"00000000000000000000000087870bca3f3fd6335c3f4ce8392d69350b4fa4e2" +
			"0000000000000000000000000000000000000000000000000000000000000000",
		want: DefiCall{
			Kind: KindERC20Approve, Target: defiAddr(defiUSDC), Token: defiAddr(defiUSDC),
			Spender: defiAddr(defiPool),
		},
		words: []string{"Spender", "Amount"},
	},
	{
		// cast calldata "deposit()"
		name: "weth_deposit", target: defiWETH, value: "1000000000000000000",
		hex: "d0e30db0",
		want: DefiCall{
			Kind: KindWETHDeposit, Target: defiAddr(defiWETH),
			ValueWei: defiUnits("1000000000000000000"), Amount: defiUnits("1000000000000000000"),
		},
	},
	{
		// cast calldata "withdraw(uint256)" 250000000000000000
		name: "weth_withdraw", target: defiWETH, value: "0",
		hex: "2e1a7d4d" +
			"00000000000000000000000000000000000000000000000003782dace9d90000",
		want: DefiCall{
			Kind: KindWETHWithdraw, Target: defiAddr(defiWETH), Amount: defiUnits("250000000000000000"),
		},
		words: []string{"Amount"},
	},
	{
		// cast calldata "supply(address,uint256,address,uint16)" USDC 1500000000 OWNER 0
		name: "aave_supply", target: defiPool, value: "0",
		hex: "617ba037" +
			"000000000000000000000000a0b86991c6218b36c1d19d4a2e9eb0ce3606eb48" +
			"0000000000000000000000000000000000000000000000000000000059682f00" +
			"00000000000000000000000070997970c51812dc3a010c7d01b50e0d17dc79c8" +
			"0000000000000000000000000000000000000000000000000000000000000000",
		want: DefiCall{
			Kind: KindAaveSupply, Target: defiAddr(defiPool), Token: defiAddr(defiUSDC),
			Amount: defiUnits("1500000000"), OnBehalfOf: defiAddr(defiOwner),
		},
		words: []string{"Token", "Amount", "OnBehalfOf", ""},
	},
	{
		// cast calldata "withdraw(address,uint256,address)" USDC 750000000 OWNER
		name: "aave_withdraw", target: defiPool, value: "0",
		hex: "69328dec" +
			"000000000000000000000000a0b86991c6218b36c1d19d4a2e9eb0ce3606eb48" +
			"000000000000000000000000000000000000000000000000000000002cb41780" +
			"00000000000000000000000070997970c51812dc3a010c7d01b50e0d17dc79c8",
		want: DefiCall{
			Kind: KindAaveWithdraw, Target: defiAddr(defiPool), Token: defiAddr(defiUSDC),
			Amount: defiUnits("750000000"), Recipient: defiAddr(defiOwner),
		},
		words: []string{"Token", "Amount", "Recipient"},
	},
	{
		// cast calldata "withdraw(address,uint256,address)" USDC MAX OWNER
		name: "aave_withdraw_max", target: defiPool, value: "0",
		hex: "69328dec" +
			"000000000000000000000000a0b86991c6218b36c1d19d4a2e9eb0ce3606eb48" +
			"ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff" +
			"00000000000000000000000070997970c51812dc3a010c7d01b50e0d17dc79c8",
		want: DefiCall{
			Kind: KindAaveWithdraw, Target: defiAddr(defiPool), Token: defiAddr(defiUSDC),
			Max: true, Recipient: defiAddr(defiOwner),
		},
		words: []string{"Token", "Amount+Max", "Recipient"},
	},
	{
		// cast calldata "borrow(address,uint256,uint256,uint16,address)" WETH 100000000000000000 2 0 OWNER
		name: "aave_borrow", target: defiPool, value: "0",
		hex: "a415bcad" +
			"000000000000000000000000c02aaa39b223fe8d0a0e5c4f27ead9083c756cc2" +
			"000000000000000000000000000000000000000000000000016345785d8a0000" +
			"0000000000000000000000000000000000000000000000000000000000000002" +
			"0000000000000000000000000000000000000000000000000000000000000000" +
			"00000000000000000000000070997970c51812dc3a010c7d01b50e0d17dc79c8",
		want: DefiCall{
			Kind: KindAaveBorrow, Target: defiAddr(defiPool), Token: defiAddr(defiWETH),
			Amount: defiUnits("100000000000000000"), RateMode: 2, OnBehalfOf: defiAddr(defiOwner),
		},
		words: []string{"Token", "Amount", "", "", "OnBehalfOf"},
	},
	{
		// cast calldata "repay(address,uint256,uint256,address)" WETH 40000000000000000 2 OWNER
		name: "aave_repay", target: defiPool, value: "0",
		hex: "573ade81" +
			"000000000000000000000000c02aaa39b223fe8d0a0e5c4f27ead9083c756cc2" +
			"000000000000000000000000000000000000000000000000008e1bc9bf040000" +
			"0000000000000000000000000000000000000000000000000000000000000002" +
			"00000000000000000000000070997970c51812dc3a010c7d01b50e0d17dc79c8",
		want: DefiCall{
			Kind: KindAaveRepay, Target: defiAddr(defiPool), Token: defiAddr(defiWETH),
			Amount: defiUnits("40000000000000000"), RateMode: 2, OnBehalfOf: defiAddr(defiOwner),
		},
		words: []string{"Token", "Amount", "", "OnBehalfOf"},
	},
	{
		// cast calldata "repay(address,uint256,uint256,address)" WETH MAX 2 OWNER
		name: "aave_repay_max", target: defiPool, value: "0",
		hex: "573ade81" +
			"000000000000000000000000c02aaa39b223fe8d0a0e5c4f27ead9083c756cc2" +
			"ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff" +
			"0000000000000000000000000000000000000000000000000000000000000002" +
			"00000000000000000000000070997970c51812dc3a010c7d01b50e0d17dc79c8",
		want: DefiCall{
			Kind: KindAaveRepay, Target: defiAddr(defiPool), Token: defiAddr(defiWETH),
			Max: true, RateMode: 2, OnBehalfOf: defiAddr(defiOwner),
		},
		words: []string{"Token", "Amount+Max", "", "OnBehalfOf"},
	},
}

func (v defiVector) payload(t testing.TB) chain.Payload {
	t.Helper()
	data, err := hex.DecodeString(v.hex)
	if err != nil {
		t.Fatalf("%s: %v", v.name, err)
	}
	return chain.Payload{
		ChainID: core.Anvil,
		From:    defiAddr(defiOwner),
		To:      defiAddr(v.target),
		Value:   defiUnits(v.value),
		Data:    data,
	}
}

func vectorByName(t testing.TB, name string) defiVector {
	t.Helper()
	for _, v := range defiVectors {
		if v.name == name {
			return v
		}
	}
	t.Fatalf("no vector %q", name)
	return defiVector{}
}

// changedFields names every DefiCall field that differs between a and b.
func changedFields(a, b DefiCall) []string {
	va, vb := reflect.ValueOf(a), reflect.ValueOf(b)
	var out []string
	for i := 0; i < va.NumField(); i++ {
		if va.Field(i).Interface() != vb.Field(i).Interface() {
			out = append(out, va.Type().Field(i).Name)
		}
	}
	return out
}

func defiRegistries(t testing.TB) (registry.Protocols, registry.Registry) {
	t.Helper()
	protocols, err := registry.LoadProtocols(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	tokens, err := registry.Load(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	return protocols, tokens
}

func defiTargets(t testing.TB) Targets {
	t.Helper()
	return NewTargets(defiRegistries(t))
}

// allKinds lists every kind that DecodeCall returns.
var allKinds = []DefiKind{
	KindERC20Approve, KindWETHDeposit, KindWETHWithdraw,
	KindAaveSupply, KindAaveWithdraw, KindAaveBorrow, KindAaveRepay,
	KindUniswapV3ExactIn, KindUniswapV3ExactOut, KindUniswapV2ETHForTokens, KindUniswapV2TokensForETH,
	KindLidoSubmit, KindLidoStakeWrap, KindWstETHWrap, KindWstETHUnwrap, KindRocketPoolDeposit,
}

func keccakSelector(sig string) [4]byte {
	h := sha3.NewLegacyKeccak256()
	_, _ = h.Write([]byte(sig))
	return [4]byte(h.Sum(nil)[:4])
}

// staticWords counts the 32-byte words of a signature whose arguments are all static.
func staticWords(sig string) int {
	args := strings.Trim(sig[strings.Index(sig, "("):], "()")
	if args == "" {
		return 0
	}
	return strings.Count(args, ",") + 1
}

// TestSelectorsMatchSignatures recomputes every selector of the role and token tables and
// of the inner SwapRouter02 calls from its signature, checks the word count of each static
// layout, and checks that no target sees one selector twice.
func TestSelectorsMatchSignatures(t *testing.T) {
	check := func(table string, layouts []defiLayout) {
		seen := map[[4]byte]string{}
		empty := 0
		for _, l := range layouts {
			if l.raw {
				// The CREATE2 deployer call has no selector.
				continue
			}
			if l.empty {
				// The call with empty calldata has no selector.
				if empty++; empty > 1 || l.sig != "" {
					t.Errorf("%s: more than one empty-calldata call, or one with a signature", table)
				}
				continue
			}
			if got := keccakSelector(l.sig); got != l.selector {
				t.Errorf("%s: selector %x, keccak256(%q)[:4] = %x", table, l.selector, l.sig, got)
			}
			if l.decode == nil && l.words != staticWords(l.sig) {
				t.Errorf("%s: %s has %d argument words, signature has %d", table, l.sig, l.words, staticWords(l.sig))
			}
			if other, dup := seen[l.selector]; dup {
				t.Errorf("%s: %s and %s share selector %x", table, l.sig, other, l.selector)
			}
			seen[l.selector] = l.sig
		}
	}
	check("token", tokenLayouts)
	for role, layouts := range roleLayouts {
		// A target with a role can also be a listed token, so check both tables together.
		check(string(role)+"+token", append(slices.Clone(layouts), tokenLayouts...))
	}
	for _, inner := range router02Inner {
		if got := keccakSelector(inner.sig); got != inner.selector {
			t.Errorf("inner %s: selector %x, keccak256(%q)[:4] = %x", inner.kind, inner.selector, inner.sig, got)
		}
		if staticWords(inner.sig) != router02InnerWords {
			t.Errorf("inner %s has %d words, want %d", inner.kind, staticWords(inner.sig), router02InnerWords)
		}
	}
}

func TestDecodeCallGoldenVectors(t *testing.T) {
	protocols, tokens := defiRegistries(t)
	targets := NewTargets(protocols, tokens)
	owner := defiAddr(defiOwner)
	kinds := map[DefiKind]bool{}
	for _, v := range defiVectors {
		t.Run(v.name, func(t *testing.T) {
			got, err := DecodeCall(v.payload(t), targets)
			if err != nil {
				t.Fatalf("DecodeCall: %v", err)
			}
			if got != v.want {
				t.Fatalf("decoded %+v\nwant    %+v\ndiffers in %v", got, v.want, changedFields(got, v.want))
			}
			if err := CheckOwnProceeds(got, owner); err != nil {
				t.Fatalf("CheckOwnProceeds: %v", err)
			}
			if err := CheckTargets(got, protocols, tokens); err != nil {
				t.Fatalf("CheckTargets: %v", err)
			}
		})
		kinds[v.want.Kind] = true
	}
	if len(kinds) != len(allKinds) {
		t.Fatalf("vectors cover %d kinds, want %d", len(kinds), len(allKinds))
	}
}

// TestDecodeRefusesUnknownTargetSelector decodes by the role of the target first: the
// bytes of a WETH deposit sent anywhere but WETH name no call.
func TestDecodeRefusesUnknownTargetSelector(t *testing.T) {
	protocols, tokens := defiRegistries(t)
	targets := NewTargets(protocols, tokens)
	deposit := vectorByName(t, "weth_deposit").payload(t)
	for name, to := range map[string]core.Address{
		"unlisted address": defiAddr(defiStranger),
		"listed token":     defiAddr(defiUSDC),
		"lending pool":     protocols.Aave.Pool,
		"swap router":      protocols.UniswapV3.Router02,
		"quoter":           protocols.UniswapV3.QuoterV2,
	} {
		p := deposit
		p.To = to
		if got, err := DecodeCall(p, targets); !errors.Is(err, ErrUnknownCall) || got != (DefiCall{}) {
			t.Errorf("deposit() to the %s: got %+v, err = %v, want ErrUnknownCall", name, got, err)
		}
	}
	// Each pinned selector is refused on a target of another role.
	for _, v := range defiVectors {
		p := v.payload(t)
		p.To = protocols.UniswapV3.QuoterV2
		if _, err := DecodeCall(p, targets); !errors.Is(err, ErrUnknownCall) {
			t.Errorf("%s sent to the quoter: err = %v, want ErrUnknownCall", v.name, err)
		}
	}
	// An approve to the pool, which is no token, is refused before any word is read.
	approve := vectorByName(t, "approve").payload(t)
	approve.To = protocols.Aave.Pool
	if _, err := DecodeCall(approve, targets); !errors.Is(err, ErrUnknownCall) {
		t.Fatalf("approve on the pool: err = %v, want ErrUnknownCall", err)
	}
	// No targets refuse everything.
	if _, err := DecodeCall(deposit, nil); !errors.Is(err, ErrUnknownCall) {
		t.Fatalf("nil targets: err = %v, want ErrUnknownCall", err)
	}
	mixed := NewTargets(protocols, registry.Registry{ChainID: core.Sepolia})
	if _, err := DecodeCall(deposit, mixed); !errors.Is(err, ErrUnknownCall) {
		t.Fatalf("targets for two chains: err = %v, want ErrUnknownCall", err)
	}
}

func TestApproveZeroAnySpender(t *testing.T) {
	protocols, tokens := defiRegistries(t)
	targets := NewTargets(protocols, tokens)
	stranger := defiAddr(defiStranger)
	revoke := vectorByName(t, "approve_revoke").payload(t)
	// cast calldata "approve(address,uint256)" 0x52908400098527886E0F7030069857D2E4169EE7 0
	revoke.Data, _ = hex.DecodeString("095ea7b3" +
		"00000000000000000000000052908400098527886e0f7030069857d2e4169ee7" +
		"0000000000000000000000000000000000000000000000000000000000000000")
	c, err := DecodeCall(revoke, targets)
	if err != nil || c.Spender != stranger || !c.Amount.IsZero() {
		t.Fatalf("revoke for an unpinned spender: %+v, %v", c, err)
	}
	if err := CheckApprovalSpender(c, protocols); err != nil {
		t.Fatalf("CheckApprovalSpender(approve(stranger, 0)) = %v", err)
	}
	if err := CheckTargets(c, protocols, tokens); err != nil {
		t.Fatalf("CheckTargets(approve(stranger, 0)) = %v", err)
	}
	one := c
	one.Amount = core.UnitsFromUint64(1)
	if err := CheckApprovalSpender(one, protocols); !errors.Is(err, ErrForeignTarget) {
		t.Fatalf("CheckApprovalSpender(approve(stranger, 1)) = %v, want ErrForeignTarget", err)
	}
	if err := CheckTargets(one, protocols, tokens); !errors.Is(err, ErrForeignTarget) {
		t.Fatalf("CheckTargets(approve(stranger, 1)) = %v, want ErrForeignTarget", err)
	}
	for _, spender := range protocols.Spenders() {
		pinned := one
		pinned.Spender = spender
		if err := CheckApprovalSpender(pinned, protocols); err != nil {
			t.Errorf("CheckApprovalSpender(approve(%s, 1)) = %v", spender.Checksum(), err)
		}
	}
	// Other kinds name no spender and pass.
	if err := CheckApprovalSpender(vectorByName(t, "aave_supply").want, protocols); err != nil {
		t.Fatalf("CheckApprovalSpender(supply) = %v", err)
	}
}

// TestStrictDecodeFlipsEachWord is the action-tampering table. It changes every calldata
// byte of every vector in three ways. Each change must be refused, or must move exactly
// the one decoded field that the byte belongs to: a byte of a word that must be zero, a
// fixed word, or the padding of an address or narrow integer is always refused. A moved
// address field must then fail CheckOwnProceeds or CheckTargets.
func TestStrictDecodeFlipsEachWord(t *testing.T) {
	protocols, tokens := defiRegistries(t)
	targets := NewTargets(protocols, tokens)
	owner := defiAddr(defiOwner)
	for _, v := range defiVectors {
		t.Run(v.name, func(t *testing.T) {
			base := v.payload(t)
			if len(base.Data) == 0 {
				t.Skip("no calldata to flip")
			}
			accepted, refused := 0, 0
			for at := range base.Data {
				for _, flip := range []byte{0x01, 0x80, 0xff} {
					mutated := base
					mutated.Data = bytes.Clone(base.Data)
					mutated.Data[at] ^= flip
					got, err := DecodeCall(mutated, targets)
					if err != nil {
						if !errors.Is(err, ErrMalformed) && !errors.Is(err, ErrUnknownCall) {
							t.Fatalf("byte %d ^ %#x: untyped error %v", at, flip, err)
						}
						refused++
						continue
					}
					accepted++
					if at < 4 {
						t.Fatalf("byte %d ^ %#x: changed selector accepted as %s", at, flip, got.Kind)
					}
					field := v.fieldAt(t, at)
					if field == "" {
						t.Fatalf("byte %d ^ %#x: change to a fixed word accepted: %+v", at, flip, got)
					}
					changed := changedFields(got, v.want)
					if !slices.Equal(changed, strings.Split(field, "+")) {
						t.Fatalf("byte %d ^ %#x: changed fields %v, want only %s", at, flip, changed, field)
					}
					switch field {
					case "Recipient", "OnBehalfOf":
						if err := CheckOwnProceeds(got, owner); !errors.Is(err, ErrForeignProceeds) {
							t.Fatalf("byte %d ^ %#x: CheckOwnProceeds = %v for changed %s", at, flip, err, field)
						}
					case "Token", "Spender", "TokenIn", "TokenOut", "Fee":
						if v.name == "approve_revoke" && field == "Spender" {
							// A revoke may name any spender.
							continue
						}
						if err := CheckTargets(got, protocols, tokens); !errors.Is(err, ErrForeignTarget) {
							t.Fatalf("byte %d ^ %#x: CheckTargets = %v for changed %s", at, flip, err, field)
						}
					case "Amount", "Amount+Max", "AmountIn", "AmountOut", "MinOut", "MaxIn", "Deadline":
						// A value field: caught because the decoded call no longer equals the approved one.
					default:
						t.Fatalf("byte %d: vector names unknown field %q", at, field)
					}
				}
			}
			t.Logf("%d calldata bytes, %d mutations: %d refused, %d moved exactly one decoded field", len(base.Data), 3*len(base.Data), refused, accepted)
			if refused < 4*3 {
				t.Fatalf("only %d mutations refused", refused)
			}
			if v.hasField() && accepted == 0 {
				t.Fatal("no mutation reached a decoded field; the table checks nothing")
			}
		})
	}
}

func TestDecodeCallPayloadLevelMutations(t *testing.T) {
	protocols, tokens := defiRegistries(t)
	targets := NewTargets(protocols, tokens)
	for _, v := range defiVectors {
		t.Run(v.name, func(t *testing.T) {
			base := v.payload(t)
			refuse := func(name string, p chain.Payload, want error) {
				t.Helper()
				if got, err := DecodeCall(p, targets); !errors.Is(err, want) {
					t.Fatalf("%s: got %+v, err = %v, want %v", name, got, err, want)
				}
			}

			if len(base.Data) > 0 {
				short := base
				short.Data = base.Data[:len(base.Data)-1]
				refuse("truncated by one byte", short, ErrMalformed)
			}

			long := base
			long.Data = append(bytes.Clone(base.Data), 0)
			refuse("extended by one byte", long, ErrMalformed)

			word := base
			word.Data = append(bytes.Clone(base.Data), make([]byte, wordSize)...)
			if len(base.Data) == 0 {
				// Empty calldata grows into the zero selector, which no target knows.
				refuse("extended by one zero word", word, ErrUnknownCall)
			} else {
				refuse("extended by one zero word", word, ErrMalformed)
			}

			noTarget := base
			noTarget.To = core.Address{}
			refuse("zero target", noTarget, ErrMalformed)

			if !v.want.ValueWei.IsZero() {
				noValue := base
				noValue.Value = core.ZeroUnits()
				refuse("call without value", noValue, ErrMalformed)

				// The value moves ValueWei and the one amount field that mirrors it.
				mirror := "Amount"
				if !v.want.AmountIn.IsZero() {
					mirror = "AmountIn"
				}
				moreValue := base
				moreValue.Value = defiUnits("2000000000000000000")
				got, err := DecodeCall(moreValue, targets)
				if err != nil || !slices.Equal(changedFields(got, v.want), []string{"ValueWei", mirror}) {
					t.Fatalf("changed value: %+v, err = %v", got, err)
				}
			} else {
				withValue := base
				withValue.Value = core.UnitsFromUint64(1)
				refuse("value on a call that takes none", withValue, ErrMalformed)
			}

			// A target that is not pinned names no call.
			foreign := base
			foreign.To = defiAddr(defiStranger)
			refuse("foreign target", foreign, ErrUnknownCall)
		})
	}
}

// setWord returns the vector's payload with argument word i replaced.
func setWord(t *testing.T, name string, i int, word []byte) chain.Payload {
	t.Helper()
	p := vectorByName(t, name).payload(t)
	if len(word) != wordSize || 4+(i+1)*wordSize > len(p.Data) {
		t.Fatalf("bad word %d for %s", i, name)
	}
	copy(p.Data[4+i*wordSize:], word)
	return p
}

func uintWord(v uint64) []byte {
	w := make([]byte, wordSize)
	binary.BigEndian.PutUint64(w[wordSize-8:], v)
	return w
}

func TestDecodeCallRefusesNonCanonicalValues(t *testing.T) {
	targets := defiTargets(t)
	zero := make([]byte, wordSize)
	ones := bytes.Repeat([]byte{0xff}, wordSize)
	dirtyAddress := func(name string, i int) []byte {
		w := bytes.Clone(vectorByName(t, name).payload(t).Data[4+i*wordSize : 4+(i+1)*wordSize])
		w[0] = 0x01
		return w
	}
	high := func(byteFromRight int) []byte {
		w := make([]byte, wordSize)
		w[wordSize-1-byteFromRight] = 0x01
		return w
	}

	cases := []struct {
		name   string
		vector string
		word   int
		value  []byte
		why    string
	}{
		{"approve zero spender", "approve", 0, zero, "zero address"},
		{"approve dirty spender padding", "approve", 0, dirtyAddress("approve", 0), "high bytes in address"},
		{"approve unlimited", "approve", 1, ones, "approval above 2^128-1"},
		{"approve uint256 max minus one", "approve", 1, append(bytes.Repeat([]byte{0xff}, wordSize-1), 0xfe), "approval above 2^128-1"},
		{"approve 2^128", "approve", 1, high(16), "approval above 2^128-1"},
		{"approve top byte set", "approve", 1, high(31), "approval above 2^128-1"},
		{"weth withdraw zero", "weth_withdraw", 0, zero, "zero amount"},
		{"weth withdraw uint256 max", "weth_withdraw", 0, ones, "uint256 max is not an amount"},

		{"supply zero asset", "aave_supply", 0, zero, "zero address"},
		{"supply zero amount", "aave_supply", 1, zero, "zero amount"},
		{"supply uint256 max", "aave_supply", 1, ones, "uint256 max is not an amount"},
		{"supply zero onBehalfOf", "aave_supply", 2, zero, "zero address"},
		{"supply referral code 1", "aave_supply", 3, uintWord(1), "referral code must be 0"},
		{"supply referral code high byte", "aave_supply", 3, high(2), "referral code must be 0"},

		{"withdraw zero asset", "aave_withdraw", 0, zero, "zero address"},
		{"withdraw zero amount", "aave_withdraw", 1, zero, "zero amount"},
		{"withdraw zero recipient", "aave_withdraw", 2, zero, "zero address"},
		{"withdraw dirty recipient padding", "aave_withdraw", 2, dirtyAddress("aave_withdraw", 2), "high bytes in address"},

		{"borrow zero amount", "aave_borrow", 1, zero, "zero amount"},
		{"borrow uint256 max", "aave_borrow", 1, ones, "uint256 max is not an amount"},
		{"borrow rate mode 0", "aave_borrow", 2, zero, "interest rate mode must be 2"},
		{"borrow stable rate mode 1", "aave_borrow", 2, uintWord(1), "interest rate mode must be 2"},
		{"borrow rate mode 3", "aave_borrow", 2, uintWord(3), "interest rate mode must be 2"},
		{"borrow rate mode high byte", "aave_borrow", 2, append(bytes.Clone(high(31)[:wordSize-1]), 2), "interest rate mode must be 2"},
		{"borrow referral code 1", "aave_borrow", 3, uintWord(1), "referral code must be 0"},
		{"borrow zero onBehalfOf", "aave_borrow", 4, zero, "zero address"},

		{"repay zero amount", "aave_repay", 1, zero, "zero amount"},
		{"repay stable rate mode 1", "aave_repay", 2, uintWord(1), "interest rate mode must be 2"},
		{"repay zero onBehalfOf", "aave_repay", 3, zero, "zero address"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := DecodeCall(setWord(t, tc.vector, tc.word, tc.value), targets)
			if !errors.Is(err, ErrMalformed) || !strings.Contains(err.Error(), tc.why) {
				t.Fatalf("got %+v, err = %v, want ErrMalformed with %q", got, err, tc.why)
			}
		})
	}

	// uint256 max is accepted only as the Aave withdraw and repay sentinel.
	for _, name := range []string{"aave_withdraw", "aave_repay"} {
		got, err := DecodeCall(setWord(t, name, 1, ones), targets)
		if err != nil || !got.Max || !got.Amount.IsZero() {
			t.Fatalf("%s with uint256 max: %+v, err = %v", name, got, err)
		}
	}
	// An approve of zero is a revoke and is accepted.
	got, err := DecodeCall(setWord(t, "approve", 1, zero), targets)
	if err != nil || got.Kind != KindERC20Approve || !got.Amount.IsZero() {
		t.Fatalf("approve revoke: %+v, err = %v", got, err)
	}
	// 2^128-1 is the largest approval accepted.
	bound := append(make([]byte, wordSize-16), bytes.Repeat([]byte{0xff}, 16)...)
	got, err = DecodeCall(setWord(t, "approve", 1, bound), targets)
	if err != nil || got.Amount.BigInt().Cmp(new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 128), big.NewInt(1))) != 0 {
		t.Fatalf("approve of 2^128-1: %+v, err = %v", got, err)
	}
}

func TestDecodeCallRefusesUnknownSelectorsAndShortData(t *testing.T) {
	targets := defiTargets(t)
	for name, data := range map[string][]byte{
		"empty calldata":   nil,
		"three bytes":      {0x09, 0x5e, 0xa7},
		"selector cut off": {0xd0, 0xe3, 0x0d},
	} {
		if _, err := DecodeCall(chain.Payload{ChainID: core.Anvil, To: defiAddr(defiWETH), Data: data}, targets); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: err = %v, want ErrMalformed", name, err)
		}
	}
	args := make([]byte, 7*wordSize)
	for name, selector := range map[string][4]byte{
		"erc20 transfer":          {0xa9, 0x05, 0x9c, 0xbb},
		"erc20 transferFrom":      {0x23, 0xb8, 0x72, 0xdd},
		"erc20 increaseAllowance": {0x39, 0x50, 0x93, 0x51},
		"permit":                  {0xd5, 0x05, 0xac, 0xcf},
		"deposit off by one":      {0xd0, 0xe3, 0x0d, 0xb1},
		"zero selector":           {},
	} {
		data := append(selector[:], args...)
		if _, err := DecodeCall(chain.Payload{ChainID: core.Anvil, To: defiAddr(defiWETH), Data: data}, targets); !errors.Is(err, ErrUnknownCall) {
			t.Errorf("%s: err = %v, want ErrUnknownCall", name, err)
		}
	}
}

func TestCheckOwnProceeds(t *testing.T) {
	owner := defiAddr(defiOwner)
	thief := defiAddr(defiStranger)
	for _, v := range defiVectors {
		c := v.want
		if err := CheckOwnProceeds(c, owner); err != nil {
			t.Errorf("%s: owner refused: %v", v.name, err)
		}
		if err := CheckOwnProceeds(c, core.Address{}); !errors.Is(err, ErrForeignProceeds) {
			t.Errorf("%s: zero owner err = %v, want ErrForeignProceeds", v.name, err)
		}
		// Every kind that names a beneficiary must refuse another account in that field.
		hasBeneficiary := false
		for _, edit := range []func(*DefiCall) bool{
			func(c *DefiCall) bool { ok := !c.Recipient.IsZero(); c.Recipient = thief; return ok },
			func(c *DefiCall) bool { ok := !c.OnBehalfOf.IsZero(); c.OnBehalfOf = thief; return ok },
		} {
			changed := v.want
			if !edit(&changed) {
				continue
			}
			hasBeneficiary = true
			if err := CheckOwnProceeds(changed, owner); !errors.Is(err, ErrForeignProceeds) {
				t.Errorf("%s: foreign beneficiary err = %v, want ErrForeignProceeds", v.name, err)
			}
		}
		switch c.Kind {
		case KindERC20Approve, KindWETHDeposit, KindWETHWithdraw,
			KindLidoSubmit, KindLidoStakeWrap, KindWstETHWrap, KindWstETHUnwrap, KindRocketPoolDeposit:
			if hasBeneficiary {
				t.Errorf("%s: unexpected beneficiary field", v.name)
			}
		default:
			if !hasBeneficiary {
				t.Errorf("%s: no beneficiary field was checked", v.name)
			}
		}
	}
	if err := CheckOwnProceeds(DefiCall{Kind: "flash_loan", Recipient: owner, OnBehalfOf: owner}, owner); !errors.Is(err, ErrForeignProceeds) {
		t.Fatalf("unknown kind err = %v, want ErrForeignProceeds", err)
	}
	if err := CheckOwnProceeds(DefiCall{}, owner); !errors.Is(err, ErrForeignProceeds) {
		t.Fatalf("zero call err = %v, want ErrForeignProceeds", err)
	}
}

func TestCheckTargets(t *testing.T) {
	protocols, tokens := defiRegistries(t)
	stranger := defiAddr(defiStranger)
	steth, ok := tokens.BySymbol("stETH")
	if !ok {
		t.Fatal("stETH missing from the 31337 registry")
	}
	usdc := defiAddr(defiUSDC)
	uni := protocols.UniswapV3

	cases := []struct {
		name   string
		vector string
		edit   func(*DefiCall)
		why    string
	}{
		{"approve on a non-token", "approve", func(c *DefiCall) { c.Target, c.Token = stranger, stranger }, "approve target is not a listed token"},
		{"approve on the router", "approve", func(c *DefiCall) { c.Target, c.Token = uni.Router02, uni.Router02 }, "approve target is not a listed token"},
		{"approve with inconsistent token", "approve", func(c *DefiCall) { c.Token = usdc }, "approve target is not a listed token"},
		{"approve to a stranger", "approve", func(c *DefiCall) { c.Spender = stranger }, "approve spender is not a pinned spender"},
		{"approve to the quoter", "approve", func(c *DefiCall) { c.Spender = uni.QuoterV2 }, "approve spender is not a pinned spender"},
		{"approve to the factory", "approve", func(c *DefiCall) { c.Spender = uni.Factory }, "approve spender is not a pinned spender"},
		{"approve to WETH", "approve", func(c *DefiCall) { c.Spender = protocols.WETH }, "approve spender is not a pinned spender"},
		{"approve to an aToken", "approve", func(c *DefiCall) { c.Spender = protocols.Aave.Reserves["USDC"].AToken }, "approve spender is not a pinned spender"},
		{"approve to another token", "approve", func(c *DefiCall) { c.Spender = usdc }, "approve spender is not a pinned spender"},
		{"approve to the deposit pool", "approve", func(c *DefiCall) { c.Spender = protocols.RocketPool.DepositPool }, "approve spender is not a pinned spender"},

		{"deposit into another token", "weth_deposit", func(c *DefiCall) { c.Target = usdc }, "target is not the registry WETH"},
		{"deposit into a stranger", "weth_deposit", func(c *DefiCall) { c.Target = stranger }, "target is not the registry WETH"},
		{"withdraw from a stranger", "weth_withdraw", func(c *DefiCall) { c.Target = stranger }, "target is not the registry WETH"},

		{"supply to a foreign pool", "aave_supply", func(c *DefiCall) { c.Target = stranger }, "target is not the registry lending pool"},
		{"supply to the router", "aave_supply", func(c *DefiCall) { c.Target = uni.Router02 }, "target is not the registry lending pool"},
		{"borrow from a foreign pool", "aave_borrow", func(c *DefiCall) { c.Target = stranger }, "target is not the registry lending pool"},
		{"repay to a foreign pool", "aave_repay_max", func(c *DefiCall) { c.Target = stranger }, "target is not the registry lending pool"},
		{"withdraw from a foreign pool", "aave_withdraw_max", func(c *DefiCall) { c.Target = stranger }, "target is not the registry lending pool"},
		{"supply an unlisted asset", "aave_supply", func(c *DefiCall) { c.Token = stranger }, "asset is not a listed token"},
		{"borrow an aToken", "aave_borrow", func(c *DefiCall) { c.Token = protocols.Aave.Reserves["WETH"].AToken }, "asset is not a listed token"},
		{"withdraw the zero address", "aave_withdraw", func(c *DefiCall) { c.Token = core.Address{} }, "asset is not a listed token"},
		{"supply a listed token without a reserve", "aave_supply", func(c *DefiCall) { c.Token = steth.Address }, "asset has no pinned reserve"},

		{"unknown kind", "approve", func(c *DefiCall) { c.Kind = "flash_loan" }, "unknown call kind"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := vectorByName(t, tc.vector).want
			if err := CheckTargets(c, protocols, tokens); err != nil {
				t.Fatalf("unchanged call refused: %v", err)
			}
			tc.edit(&c)
			err := CheckTargets(c, protocols, tokens)
			if !errors.Is(err, ErrForeignTarget) || !strings.Contains(err.Error(), tc.why) {
				t.Fatalf("err = %v, want ErrForeignTarget with %q", err, tc.why)
			}
		})
	}

	// A registry without the protocol section, the zero registry, and a token list for
	// another chain all refuse every call.
	sepolia, err := registry.Load(core.Sepolia)
	if err != nil {
		t.Fatal(err)
	}
	wethOnly := registry.Protocols{ChainID: core.Anvil, WETH: protocols.WETH}
	for _, v := range defiVectors {
		if err := CheckTargets(v.want, registry.Protocols{}, registry.Registry{}); !errors.Is(err, ErrForeignTarget) {
			t.Errorf("%s: zero registries err = %v, want ErrForeignTarget", v.name, err)
		}
		if err := CheckTargets(v.want, protocols, sepolia); !errors.Is(err, ErrForeignTarget) {
			t.Errorf("%s: mixed chains err = %v, want ErrForeignTarget", v.name, err)
		}
		// Without a pinned spender only a revoke passes, so the WETH calls and the revoke
		// are the only ones a WETH-only list accepts.
		passes := v.want.Kind == KindWETHDeposit || v.want.Kind == KindWETHWithdraw || v.name == "approve_revoke"
		if err := CheckTargets(v.want, wethOnly, tokens); passes != (err == nil) {
			t.Errorf("%s: weth-only registry err = %v", v.name, err)
		}
	}
}

// FuzzDecodeCall checks that arbitrary payloads never panic, and that every accepted
// payload has the exact length of its kind, a clean value, and no zero address in a field
// its kind carries.
func FuzzDecodeCall(f *testing.F) {
	for _, v := range defiVectors {
		f.Add(v.payload(f).Data, uint64(0), uint8(0))
		f.Add(v.payload(f).Data, uint64(1), uint8(1))
		f.Add(v.payload(f).Data, uint64(0), uint8(2))
	}
	f.Add([]byte{}, uint64(0), uint8(0))
	f.Add([]byte{0xd0, 0xe3, 0x0d, 0xb0}, uint64(7), uint8(0))
	protocols, tokens := defiRegistries(f)
	targets := NewTargets(protocols, tokens)
	tos := []core.Address{protocols.WETH, protocols.Aave.Pool, defiAddr(defiUSDC), {}}
	f.Fuzz(func(t *testing.T, data []byte, value uint64, to uint8) {
		p := chain.Payload{ChainID: core.Anvil, From: defiAddr(defiOwner), To: tos[int(to)%len(tos)], Value: core.UnitsFromUint64(value), Data: data}
		c, err := DecodeCall(p, targets)
		if err != nil {
			if c != (DefiCall{}) {
				t.Fatalf("error %v with a non-zero call %+v", err, c)
			}
			if !errors.Is(err, ErrMalformed) && !errors.Is(err, ErrUnknownCall) {
				t.Fatalf("untyped error %v", err)
			}
			return
		}
		layouts := slices.Concat(roleLayouts[registry.RoleWETH], roleLayouts[registry.RoleAavePool], tokenLayouts)
		at := slices.IndexFunc(layouts, func(l defiLayout) bool { return l.kind == c.Kind && len(data) >= 4 && l.selector == [4]byte(data[:4]) })
		if at < 0 || len(data) != 4+layouts[at].words*wordSize {
			t.Fatalf("accepted %x as %s", data, c.Kind)
		}
		if p.To.IsZero() || c.Target != p.To {
			t.Fatalf("accepted target %s", c.Target)
		}
		if (c.Kind == KindWETHDeposit) != (value != 0) || c.ValueWei != p.Value {
			t.Fatalf("accepted %s with value %d", c.Kind, value)
		}
		switch c.Kind {
		case KindAaveWithdraw:
			if c.Recipient.IsZero() {
				t.Fatalf("%s accepted with a zero recipient", c.Kind)
			}
		case KindAaveSupply, KindAaveBorrow, KindAaveRepay:
			if c.OnBehalfOf.IsZero() {
				t.Fatalf("%s accepted with a zero onBehalfOf", c.Kind)
			}
		}
		if c.Max && (c.Kind != KindAaveWithdraw && c.Kind != KindAaveRepay || !c.Amount.IsZero()) {
			t.Fatalf("%s accepted with Max and amount %s", c.Kind, c.Amount)
		}
	})
}

// TestCheckTargetsRefusesProtocolContractListedAsToken gives CheckTargets a token list
// that wrongly lists a pinned protocol contract. The rule "a pinned protocol contract is
// never a token" must hold for any list, not only for the embedded one that LoadProtocols
// validates.
func TestCheckTargetsRefusesProtocolContractListedAsToken(t *testing.T) {
	protocols, _ := defiRegistries(t)
	const why = "token is a pinned protocol contract"
	contracts := map[string]core.Address{
		"router":        protocols.UniswapV3.Router02,
		"quoter":        protocols.UniswapV3.QuoterV2,
		"factory":       protocols.UniswapV3.Factory,
		"pool":          protocols.Aave.Pool,
		"aToken":        protocols.Aave.Reserves["USDC"].AToken,
		"variable debt": protocols.Aave.Reserves["WETH"].VariableDebtToken,
		"deposit pool":  protocols.RocketPool.DepositPool,
		"resolver":      protocols.ENSUniversalResolver,
	}
	for name, contract := range contracts {
		t.Run(name, func(t *testing.T) {
			tokens, err := registry.LoadWithExtraTokens(core.Anvil, []registry.Token{{Symbol: "FAKE", Decimals: 18, Address: contract}})
			if err != nil {
				t.Fatalf("token list with %s as a token: %v", name, err)
			}
			// The pool also gets a reserve entry for the fake symbol, so the Aave kinds
			// reach the rule instead of failing on a missing reserve.
			withReserve := protocols
			withReserve.Aave = &registry.AaveV3{Pool: protocols.Aave.Pool, Reserves: map[string]registry.AaveReserve{"FAKE": {}}}
			for k, v := range protocols.Aave.Reserves {
				withReserve.Aave.Reserves[k] = v
			}
			calls := map[string]DefiCall{}
			revoke := vectorByName(t, "approve_revoke").want
			revoke.Target, revoke.Token = contract, contract
			calls["approve"] = revoke
			for _, vector := range []string{"aave_supply", "aave_withdraw_max", "aave_borrow", "aave_repay"} {
				c := vectorByName(t, vector).want
				c.Token = contract
				calls[vector] = c
			}
			for kind, c := range calls {
				err := CheckTargets(c, withReserve, tokens)
				if !errors.Is(err, ErrForeignTarget) || !strings.Contains(err.Error(), why) {
					t.Errorf("%s: err = %v, want ErrForeignTarget with %q", kind, err, why)
				}
			}
		})
	}

	// The rule does not refuse an extra token at an ordinary address.
	stranger := defiAddr(defiStranger)
	tokens, err := registry.LoadWithExtraTokens(core.Anvil, []registry.Token{{Symbol: "FAKE", Decimals: 18, Address: stranger}})
	if err != nil {
		t.Fatal(err)
	}
	approve := vectorByName(t, "approve").want
	approve.Target, approve.Token = stranger, stranger
	if err := CheckTargets(approve, protocols, tokens); err != nil {
		t.Errorf("approve of an ordinary extra token refused: %v", err)
	}
	for _, v := range defiVectors {
		if err := CheckTargets(v.want, protocols, tokens); err != nil {
			t.Errorf("%s refused: %v", v.name, err)
		}
	}
}

// TestVerifyCall checks the single entry point: the chain and the sender of the payload,
// which DecodeCall, CheckOwnProceeds and CheckTargets never see, and then every refusal of
// those three.
func TestVerifyCall(t *testing.T) {
	protocols, tokens := defiRegistries(t)
	owner := defiAddr(defiOwner)
	other := defiAddr(defiStranger)
	sepolia, err := registry.Load(core.Sepolia)
	if err != nil {
		t.Fatal(err)
	}

	for _, v := range defiVectors {
		t.Run(v.name, func(t *testing.T) {
			base := v.payload(t)
			got, err := VerifyCall(base, owner, protocols, tokens)
			if err != nil || got != v.want {
				t.Fatalf("VerifyCall = %+v, %v, want %+v", got, err, v.want)
			}

			refusals := []struct {
				name string
				edit func(*chain.Payload)
				want error
				why  string
			}{
				{"mainnet payload", func(p *chain.Payload) { p.ChainID = core.Mainnet }, ErrForeignTarget, "payload chain"},
				{"sepolia payload", func(p *chain.Payload) { p.ChainID = core.Sepolia }, ErrForeignTarget, "payload chain"},
				{"unknown chain payload", func(p *chain.Payload) { p.ChainID = 424242 }, ErrForeignTarget, "payload chain"},
				{"zero chain payload", func(p *chain.Payload) { p.ChainID = 0 }, ErrForeignTarget, "payload chain"},
				{"another sender", func(p *chain.Payload) { p.From = other }, ErrForeignProceeds, "payload sender"},
				{"zero sender", func(p *chain.Payload) { p.From = core.Address{} }, ErrForeignProceeds, "payload sender"},
				{"unknown chain and another sender", func(p *chain.Payload) { p.ChainID, p.From = 424242, core.Address{0xbb} }, ErrForeignTarget, "payload chain"},
				{"foreign target", func(p *chain.Payload) { p.To = other }, ErrUnknownCall, ""},
				{"zero target", func(p *chain.Payload) { p.To = core.Address{} }, ErrMalformed, ""},
				{"truncated calldata", func(p *chain.Payload) { p.Data = p.Data[:len(p.Data)-1] }, ErrMalformed, ""},
				{"unknown selector", func(p *chain.Payload) { p.Data = append([]byte{0xa9, 0x05, 0x9c, 0xbb}, p.Data[4:]...) }, ErrUnknownCall, ""},
			}
			for _, tc := range refusals {
				if len(base.Data) < 4 && (tc.name == "truncated calldata" || tc.name == "unknown selector") {
					continue
				}
				p := base
				p.Data = bytes.Clone(base.Data)
				tc.edit(&p)
				got, err := VerifyCall(p, owner, protocols, tokens)
				if !errors.Is(err, tc.want) || !strings.Contains(err.Error(), tc.why) || got != (DefiCall{}) {
					t.Errorf("%s: got %+v, err = %v, want %v with %q", tc.name, got, err, tc.want, tc.why)
				}
			}

			// A sender that is not the owner is refused even when the payload names that
			// sender as its own beneficiary.
			if got, err := VerifyCall(base, other, protocols, tokens); !errors.Is(err, ErrForeignProceeds) || got != (DefiCall{}) {
				t.Errorf("another owner: got %+v, err = %v", got, err)
			}
			if _, err := VerifyCall(base, core.Address{}, protocols, tokens); !errors.Is(err, ErrForeignProceeds) {
				t.Errorf("zero owner: err = %v", err)
			}
			// Registries for another chain, or no registries, refuse the payload.
			if _, err := VerifyCall(base, owner, protocols, sepolia); !errors.Is(err, ErrForeignTarget) {
				t.Errorf("token list for another chain: err = %v", err)
			}
			if _, err := VerifyCall(base, owner, registry.Protocols{}, registry.Registry{}); !errors.Is(err, ErrForeignTarget) {
				t.Errorf("zero registries: err = %v", err)
			}

			// A beneficiary other than the owner is refused: by the decoder, which ties a
			// swap recipient to the sender, or by CheckOwnProceeds.
			for _, at := range v.beneficiaryWords() {
				p := base
				p.Data = bytes.Clone(base.Data)
				copy(p.Data[at+12:], other[:])
				if _, err := VerifyCall(p, owner, protocols, tokens); !errors.Is(err, ErrForeignProceeds) && !errors.Is(err, ErrMalformed) {
					t.Errorf("foreign beneficiary at byte %d: err = %v", at, err)
				}
			}
		})
	}
}
