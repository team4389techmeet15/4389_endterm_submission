package build_test

import (
	"bytes"
	"encoding/hex"
	"errors"
	"testing"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/decode"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"golang.org/x/crypto/sha3"
)

// Pinned contracts of the 31337 list (a copy of mainnet) and Anvil's default account 1.
const (
	defiWETH   = "0xC02aaA39b223FE8D0A0e5C4F27eAD9083C756Cc2"
	defiUSDC   = "0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48"
	defiRouter = "0x68b3465833fb72A70ecDF485E0e4C7bD8665Fc45"
	defiPool   = "0x87870Bca3F3fD6335C3F4ce8392D69350B4fA4E2"
	defiOwner  = "0x70997970C51812dc3A010C7d01b50e0d17dc79C8"

	uint256Max  = "115792089237316195423570985008687907853269984665640564039457584007913129639935"
	maxMinusOne = "115792089237316195423570985008687907853269984665640564039457584007913129639934"
	// approvalBound is 2^128-1, the largest approve amount a builder or decoder accepts.
	approvalBound = "340282366920938463463374607431768211455"
	twoTo128      = "340282366920938463463374607431768211456"
)

// defiCase is one builder call with the calldata that Foundry's cast produced
// for the same arguments, and the typed call an independent decode must return.
type defiCase struct {
	name      string
	signature string
	build     func(t *testing.T, from core.Address) (chain.Payload, error)
	target    string
	value     string
	cast      string
	want      func(t *testing.T) decode.DefiCall
}

// The approve case was recorded with the pinned cast 1.10.0 on 2026-11-27, and the others
// with cast 1.8.7 on 2026-11-26 (feat/plan-layer). Each comment is the exact command.
// WETH, USDC, ROUTER (SwapRouter02), POOL and OWNER stand for the constants above, and
// MAX for `cast max-uint`.
func defiCases() []defiCase {
	weth, usdc := defiWETH, defiUSDC
	return []defiCase{
		{
			// cast calldata "approve(address,uint256)" ROUTER 1000000000000000000
			name: "approve", signature: "approve(address,uint256)",
			build: func(t *testing.T, from core.Address) (chain.Payload, error) {
				return build.Approve(core.Anvil, from, mustAddr(t, weth), mustAddr(t, defiRouter), mustUnits(t, "1000000000000000000"))
			},
			target: weth, value: "0",
			cast: "095ea7b3" +
				"00000000000000000000000068b3465833fb72a70ecdf485e0e4c7bd8665fc45" +
				"0000000000000000000000000000000000000000000000000de0b6b3a7640000",
			want: func(t *testing.T) decode.DefiCall {
				return decode.DefiCall{
					Kind: decode.KindERC20Approve, Target: mustAddr(t, weth), Token: mustAddr(t, weth),
					Spender: mustAddr(t, defiRouter), Amount: mustUnits(t, "1000000000000000000"),
				}
			},
		},
		{
			// cast calldata "approve(address,uint256)" POOL 0
			name: "approve revoke", signature: "approve(address,uint256)",
			build: func(t *testing.T, from core.Address) (chain.Payload, error) {
				return build.Approve(core.Anvil, from, mustAddr(t, usdc), mustAddr(t, defiPool), core.ZeroUnits())
			},
			target: usdc, value: "0",
			cast: "095ea7b3" +
				"00000000000000000000000087870bca3f3fd6335c3f4ce8392d69350b4fa4e2" +
				"0000000000000000000000000000000000000000000000000000000000000000",
			want: func(t *testing.T) decode.DefiCall {
				return decode.DefiCall{
					Kind: decode.KindERC20Approve, Target: mustAddr(t, usdc), Token: mustAddr(t, usdc),
					Spender: mustAddr(t, defiPool),
				}
			},
		},
		{
			// cast calldata "deposit()"
			name: "weth deposit", signature: "deposit()",
			build: func(t *testing.T, from core.Address) (chain.Payload, error) {
				return build.WETHDeposit(core.Anvil, from, mustAddr(t, weth), mustUnits(t, "1000000000000000000"))
			},
			target: weth, value: "1000000000000000000",
			cast: "d0e30db0",
			want: func(t *testing.T) decode.DefiCall {
				return decode.DefiCall{
					Kind: decode.KindWETHDeposit, Target: mustAddr(t, weth),
					ValueWei: mustUnits(t, "1000000000000000000"), Amount: mustUnits(t, "1000000000000000000"),
				}
			},
		},
		{
			// cast calldata "withdraw(uint256)" 250000000000000000
			name: "weth withdraw", signature: "withdraw(uint256)",
			build: func(t *testing.T, from core.Address) (chain.Payload, error) {
				return build.WETHWithdraw(core.Anvil, from, mustAddr(t, weth), mustUnits(t, "250000000000000000"))
			},
			target: weth, value: "0",
			cast: "2e1a7d4d" +
				"00000000000000000000000000000000000000000000000003782dace9d90000",
			want: func(t *testing.T) decode.DefiCall {
				return decode.DefiCall{Kind: decode.KindWETHWithdraw, Target: mustAddr(t, weth), Amount: mustUnits(t, "250000000000000000")}
			},
		},
		{
			// cast calldata "supply(address,uint256,address,uint16)" USDC 1500000000 OWNER 0
			name: "aave supply", signature: "supply(address,uint256,address,uint16)",
			build: func(t *testing.T, from core.Address) (chain.Payload, error) {
				return build.AaveSupply(core.Anvil, from, mustAddr(t, defiPool), mustAddr(t, usdc), mustUnits(t, "1500000000"))
			},
			target: defiPool, value: "0",
			cast: "617ba037" +
				"000000000000000000000000a0b86991c6218b36c1d19d4a2e9eb0ce3606eb48" +
				"0000000000000000000000000000000000000000000000000000000059682f00" +
				"00000000000000000000000070997970c51812dc3a010c7d01b50e0d17dc79c8" +
				"0000000000000000000000000000000000000000000000000000000000000000",
			want: func(t *testing.T) decode.DefiCall {
				return decode.DefiCall{
					Kind: decode.KindAaveSupply, Target: mustAddr(t, defiPool), Token: mustAddr(t, usdc),
					Amount: mustUnits(t, "1500000000"), OnBehalfOf: mustAddr(t, defiOwner),
				}
			},
		},
		{
			// cast calldata "withdraw(address,uint256,address)" USDC 750000000 OWNER
			name: "aave withdraw", signature: "withdraw(address,uint256,address)",
			build: func(t *testing.T, from core.Address) (chain.Payload, error) {
				return build.AaveWithdraw(core.Anvil, from, mustAddr(t, defiPool), mustAddr(t, usdc), mustUnits(t, "750000000"), false)
			},
			target: defiPool, value: "0",
			cast: "69328dec" +
				"000000000000000000000000a0b86991c6218b36c1d19d4a2e9eb0ce3606eb48" +
				"000000000000000000000000000000000000000000000000000000002cb41780" +
				"00000000000000000000000070997970c51812dc3a010c7d01b50e0d17dc79c8",
			want: func(t *testing.T) decode.DefiCall {
				return decode.DefiCall{
					Kind: decode.KindAaveWithdraw, Target: mustAddr(t, defiPool), Token: mustAddr(t, usdc),
					Amount: mustUnits(t, "750000000"), Recipient: mustAddr(t, defiOwner),
				}
			},
		},
		{
			// cast calldata "withdraw(address,uint256,address)" USDC MAX OWNER
			name: "aave withdraw max", signature: "withdraw(address,uint256,address)",
			build: func(t *testing.T, from core.Address) (chain.Payload, error) {
				return build.AaveWithdraw(core.Anvil, from, mustAddr(t, defiPool), mustAddr(t, usdc), core.ZeroUnits(), true)
			},
			target: defiPool, value: "0",
			cast: "69328dec" +
				"000000000000000000000000a0b86991c6218b36c1d19d4a2e9eb0ce3606eb48" +
				"ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff" +
				"00000000000000000000000070997970c51812dc3a010c7d01b50e0d17dc79c8",
			want: func(t *testing.T) decode.DefiCall {
				return decode.DefiCall{
					Kind: decode.KindAaveWithdraw, Target: mustAddr(t, defiPool), Token: mustAddr(t, usdc),
					Max: true, Recipient: mustAddr(t, defiOwner),
				}
			},
		},
		{
			// cast calldata "borrow(address,uint256,uint256,uint16,address)" WETH 100000000000000000 2 0 OWNER
			name: "aave borrow", signature: "borrow(address,uint256,uint256,uint16,address)",
			build: func(t *testing.T, from core.Address) (chain.Payload, error) {
				return build.AaveBorrow(core.Anvil, from, mustAddr(t, defiPool), mustAddr(t, weth), mustUnits(t, "100000000000000000"))
			},
			target: defiPool, value: "0",
			cast: "a415bcad" +
				"000000000000000000000000c02aaa39b223fe8d0a0e5c4f27ead9083c756cc2" +
				"000000000000000000000000000000000000000000000000016345785d8a0000" +
				"0000000000000000000000000000000000000000000000000000000000000002" +
				"0000000000000000000000000000000000000000000000000000000000000000" +
				"00000000000000000000000070997970c51812dc3a010c7d01b50e0d17dc79c8",
			want: func(t *testing.T) decode.DefiCall {
				return decode.DefiCall{
					Kind: decode.KindAaveBorrow, Target: mustAddr(t, defiPool), Token: mustAddr(t, weth),
					Amount: mustUnits(t, "100000000000000000"), RateMode: 2, OnBehalfOf: mustAddr(t, defiOwner),
				}
			},
		},
		{
			// cast calldata "repay(address,uint256,uint256,address)" WETH 40000000000000000 2 OWNER
			name: "aave repay", signature: "repay(address,uint256,uint256,address)",
			build: func(t *testing.T, from core.Address) (chain.Payload, error) {
				return build.AaveRepay(core.Anvil, from, mustAddr(t, defiPool), mustAddr(t, weth), mustUnits(t, "40000000000000000"), false)
			},
			target: defiPool, value: "0",
			cast: "573ade81" +
				"000000000000000000000000c02aaa39b223fe8d0a0e5c4f27ead9083c756cc2" +
				"000000000000000000000000000000000000000000000000008e1bc9bf040000" +
				"0000000000000000000000000000000000000000000000000000000000000002" +
				"00000000000000000000000070997970c51812dc3a010c7d01b50e0d17dc79c8",
			want: func(t *testing.T) decode.DefiCall {
				return decode.DefiCall{
					Kind: decode.KindAaveRepay, Target: mustAddr(t, defiPool), Token: mustAddr(t, weth),
					Amount: mustUnits(t, "40000000000000000"), RateMode: 2, OnBehalfOf: mustAddr(t, defiOwner),
				}
			},
		},
		{
			// cast calldata "repay(address,uint256,uint256,address)" WETH MAX 2 OWNER
			name: "aave repay max", signature: "repay(address,uint256,uint256,address)",
			build: func(t *testing.T, from core.Address) (chain.Payload, error) {
				return build.AaveRepay(core.Anvil, from, mustAddr(t, defiPool), mustAddr(t, weth), core.ZeroUnits(), true)
			},
			target: defiPool, value: "0",
			cast: "573ade81" +
				"000000000000000000000000c02aaa39b223fe8d0a0e5c4f27ead9083c756cc2" +
				"ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff" +
				"0000000000000000000000000000000000000000000000000000000000000002" +
				"00000000000000000000000070997970c51812dc3a010c7d01b50e0d17dc79c8",
			want: func(t *testing.T) decode.DefiCall {
				return decode.DefiCall{
					Kind: decode.KindAaveRepay, Target: mustAddr(t, defiPool), Token: mustAddr(t, weth),
					Max: true, RateMode: 2, OnBehalfOf: mustAddr(t, defiOwner),
				}
			},
		},
	}
}

// TestDefiBuildersMatchCastAndRoundTrip checks, for every builder: the selector
// is keccak256(signature)[:4], the payload equals the calldata that cast
// produced, and the independent decoder returns exactly the inputs with the
// owner as the only beneficiary and registry contracts as the only targets.
func TestDefiBuildersMatchCastAndRoundTrip(t *testing.T) {
	owner := mustAddr(t, defiOwner)
	protocols, err := registry.LoadProtocols(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	tokens, err := registry.Load(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	targets := decode.NewTargets(protocols, tokens)
	kinds := map[decode.DefiKind]bool{}
	for _, tc := range defiCases() {
		t.Run(tc.name, func(t *testing.T) {
			payload, err := tc.build(t, owner)
			if err != nil {
				t.Fatalf("build: %v", err)
			}
			h := sha3.NewLegacyKeccak256()
			_, _ = h.Write([]byte(tc.signature))
			if selector := h.Sum(nil)[:4]; !bytes.Equal(payload.Data[:4], selector) {
				t.Fatalf("selector %x, keccak256(%q)[:4] = %x", payload.Data[:4], tc.signature, selector)
			}
			wantData, err := hex.DecodeString(tc.cast)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(payload.Data, wantData) {
				t.Fatalf("calldata\n got %x\nwant %x", payload.Data, wantData)
			}
			if payload.ChainID != core.Anvil || payload.From != owner || payload.To != mustAddr(t, tc.target) || payload.Value != mustUnits(t, tc.value) {
				t.Fatalf("payload envelope = %+v", payload)
			}

			got, err := decode.DecodeCall(payload, targets)
			if err != nil {
				t.Fatalf("DecodeCall: %v", err)
			}
			if want := tc.want(t); got != want {
				t.Fatalf("decoded %+v\nwant    %+v", got, want)
			}
			if err := decode.CheckOwnProceeds(got, owner); err != nil {
				t.Fatalf("CheckOwnProceeds: %v", err)
			}
			if err := decode.CheckTargets(got, protocols, tokens); err != nil {
				t.Fatalf("CheckTargets: %v", err)
			}
			// Another sender builds a call whose proceeds are not the owner's.
			stranger := mustAddr(t, "0x52908400098527886E0F7030069857D2E4169EE7")
			foreign, err := tc.build(t, stranger)
			if err != nil {
				t.Fatalf("build for another sender: %v", err)
			}
			theirs, err := decode.DecodeCall(foreign, targets)
			if err != nil {
				t.Fatalf("DecodeCall for another sender: %v", err)
			}
			if named := !theirs.Recipient.IsZero() || !theirs.OnBehalfOf.IsZero(); named {
				if err := decode.CheckOwnProceeds(theirs, owner); !errors.Is(err, decode.ErrForeignProceeds) {
					t.Fatalf("CheckOwnProceeds(another sender's call) = %v, want ErrForeignProceeds", err)
				}
				if err := decode.CheckOwnProceeds(theirs, stranger); err != nil {
					t.Fatalf("CheckOwnProceeds(sender) = %v", err)
				}
			}
			kinds[got.Kind] = true
		})
	}
	if len(kinds) != 7 {
		t.Fatalf("cases cover %d kinds, want 7", len(kinds))
	}
}

func TestDefiBuildersRejectInvalidInputs(t *testing.T) {
	from := mustAddr(t, defiOwner)
	weth, usdc := mustAddr(t, defiWETH), mustAddr(t, defiUSDC)
	router, pool := mustAddr(t, defiRouter), mustAddr(t, defiPool)
	one := mustUnits(t, "1")
	maxUnits := mustUnits(t, uint256Max)
	zero := core.ZeroUnits()
	var none core.Address

	cases := map[string]func() (chain.Payload, error){
		"approve zero chain":        func() (chain.Payload, error) { return build.Approve(0, from, usdc, router, one) },
		"approve mainnet":           func() (chain.Payload, error) { return build.Approve(core.Mainnet, from, usdc, router, one) },
		"approve unsupported chain": func() (chain.Payload, error) { return build.Approve(core.ChainID(137), from, usdc, router, one) },
		"approve zero sender":       func() (chain.Payload, error) { return build.Approve(core.Anvil, none, usdc, router, one) },
		"approve zero token":        func() (chain.Payload, error) { return build.Approve(core.Anvil, from, none, router, one) },
		"approve token is sender":   func() (chain.Payload, error) { return build.Approve(core.Anvil, from, from, router, one) },
		"approve zero spender":      func() (chain.Payload, error) { return build.Approve(core.Anvil, from, usdc, none, one) },
		"approve unlimited":         func() (chain.Payload, error) { return build.Approve(core.Anvil, from, usdc, router, maxUnits) },
		"approve uint256 max minus one": func() (chain.Payload, error) {
			return build.Approve(core.Anvil, from, usdc, router, mustUnits(t, maxMinusOne))
		},
		"approve 2^128": func() (chain.Payload, error) {
			return build.Approve(core.Anvil, from, usdc, router, mustUnits(t, twoTo128))
		},

		"deposit mainnet":       func() (chain.Payload, error) { return build.WETHDeposit(core.Mainnet, from, weth, one) },
		"deposit zero sender":   func() (chain.Payload, error) { return build.WETHDeposit(core.Anvil, none, weth, one) },
		"deposit zero weth":     func() (chain.Payload, error) { return build.WETHDeposit(core.Anvil, from, none, one) },
		"deposit zero amount":   func() (chain.Payload, error) { return build.WETHDeposit(core.Anvil, from, weth, zero) },
		"deposit uint256 max":   func() (chain.Payload, error) { return build.WETHDeposit(core.Anvil, from, weth, maxUnits) },
		"unwrap mainnet":        func() (chain.Payload, error) { return build.WETHWithdraw(core.Mainnet, from, weth, one) },
		"unwrap zero sender":    func() (chain.Payload, error) { return build.WETHWithdraw(core.Anvil, none, weth, one) },
		"unwrap zero weth":      func() (chain.Payload, error) { return build.WETHWithdraw(core.Anvil, from, none, one) },
		"unwrap zero amount":    func() (chain.Payload, error) { return build.WETHWithdraw(core.Anvil, from, weth, zero) },
		"unwrap uint256 max":    func() (chain.Payload, error) { return build.WETHWithdraw(core.Anvil, from, weth, maxUnits) },
		"unwrap weth is sender": func() (chain.Payload, error) { return build.WETHWithdraw(core.Anvil, from, from, one) },

		"supply mainnet":      func() (chain.Payload, error) { return build.AaveSupply(core.Mainnet, from, pool, usdc, one) },
		"supply zero sender":  func() (chain.Payload, error) { return build.AaveSupply(core.Anvil, none, pool, usdc, one) },
		"supply zero pool":    func() (chain.Payload, error) { return build.AaveSupply(core.Anvil, from, none, usdc, one) },
		"supply zero asset":   func() (chain.Payload, error) { return build.AaveSupply(core.Anvil, from, pool, none, one) },
		"supply zero amount":  func() (chain.Payload, error) { return build.AaveSupply(core.Anvil, from, pool, usdc, zero) },
		"supply uint256 max":  func() (chain.Payload, error) { return build.AaveSupply(core.Anvil, from, pool, usdc, maxUnits) },
		"borrow mainnet":      func() (chain.Payload, error) { return build.AaveBorrow(core.Mainnet, from, pool, weth, one) },
		"borrow zero sender":  func() (chain.Payload, error) { return build.AaveBorrow(core.Anvil, none, pool, weth, one) },
		"borrow zero pool":    func() (chain.Payload, error) { return build.AaveBorrow(core.Anvil, from, none, weth, one) },
		"borrow zero asset":   func() (chain.Payload, error) { return build.AaveBorrow(core.Anvil, from, pool, none, one) },
		"borrow zero amount":  func() (chain.Payload, error) { return build.AaveBorrow(core.Anvil, from, pool, weth, zero) },
		"borrow uint256 max":  func() (chain.Payload, error) { return build.AaveBorrow(core.Anvil, from, pool, weth, maxUnits) },
		"withdraw mainnet":    func() (chain.Payload, error) { return build.AaveWithdraw(core.Mainnet, from, pool, usdc, one, false) },
		"withdraw zero pool":  func() (chain.Payload, error) { return build.AaveWithdraw(core.Anvil, from, none, usdc, one, false) },
		"withdraw zero asset": func() (chain.Payload, error) { return build.AaveWithdraw(core.Anvil, from, pool, none, one, false) },
		"withdraw zero amount without max": func() (chain.Payload, error) {
			return build.AaveWithdraw(core.Anvil, from, pool, usdc, zero, false)
		},
		"withdraw explicit uint256 max": func() (chain.Payload, error) {
			return build.AaveWithdraw(core.Anvil, from, pool, usdc, maxUnits, false)
		},
		"withdraw max with an amount": func() (chain.Payload, error) {
			return build.AaveWithdraw(core.Anvil, from, pool, usdc, one, true)
		},
		"withdraw max zero asset": func() (chain.Payload, error) {
			return build.AaveWithdraw(core.Anvil, from, pool, none, zero, true)
		},
		"repay mainnet":    func() (chain.Payload, error) { return build.AaveRepay(core.Mainnet, from, pool, weth, one, false) },
		"repay zero pool":  func() (chain.Payload, error) { return build.AaveRepay(core.Anvil, from, none, weth, one, false) },
		"repay zero asset": func() (chain.Payload, error) { return build.AaveRepay(core.Anvil, from, pool, none, one, false) },
		"repay zero amount without max": func() (chain.Payload, error) {
			return build.AaveRepay(core.Anvil, from, pool, weth, zero, false)
		},
		"repay explicit uint256 max": func() (chain.Payload, error) {
			return build.AaveRepay(core.Anvil, from, pool, weth, maxUnits, false)
		},
		"repay max with an amount": func() (chain.Payload, error) {
			return build.AaveRepay(core.Anvil, from, pool, weth, one, true)
		},
	}
	for name, call := range cases {
		t.Run(name, func(t *testing.T) {
			payload, err := call()
			if !errors.Is(err, build.ErrInvalidCall) {
				t.Fatalf("err = %v, want ErrInvalidCall", err)
			}
			if payload.Data != nil || !payload.To.IsZero() || !payload.Value.IsZero() {
				t.Fatalf("refused build returned a payload: %+v", payload)
			}
		})
	}
}

// rebuild maps a decoded call back through the builder that produces its kind.
func rebuild(from core.Address, c decode.DefiCall) (chain.Payload, error) {
	switch c.Kind {
	case decode.KindERC20Approve:
		return build.Approve(core.Anvil, from, c.Target, c.Spender, c.Amount)
	case decode.KindWETHDeposit:
		return build.WETHDeposit(core.Anvil, from, c.Target, c.ValueWei)
	case decode.KindWETHWithdraw:
		return build.WETHWithdraw(core.Anvil, from, c.Target, c.Amount)
	case decode.KindUniswapV3ExactIn:
		return build.UniswapExactInputSingle(core.Anvil, from, c.Target, c.TokenIn, c.TokenOut, c.Fee, c.Deadline, c.AmountIn, c.MinOut)
	case decode.KindUniswapV3ExactOut:
		return build.UniswapExactOutputSingle(core.Anvil, from, c.Target, c.TokenIn, c.TokenOut, c.Fee, c.Deadline, c.AmountOut, c.MaxIn)
	case decode.KindUniswapV2ETHForTokens:
		return build.V2EthForTokens(core.Anvil, from, c.Target, c.TokenIn, c.TokenOut, c.ValueWei, c.MinOut, c.Deadline)
	case decode.KindUniswapV2TokensForETH:
		return build.V2TokensForEth(core.Anvil, from, c.Target, c.TokenOut, c.TokenIn, c.AmountIn, c.MinOut, c.Deadline)
	case decode.KindLidoSubmit:
		return build.LidoSubmit(core.Anvil, from, c.Target, c.ValueWei)
	case decode.KindLidoStakeWrap:
		return build.LidoStakeWrap(core.Anvil, from, c.Target, c.ValueWei)
	case decode.KindWstETHWrap:
		return build.WstETHWrap(core.Anvil, from, c.Target, c.Amount)
	case decode.KindRocketPoolDeposit:
		return build.RocketDeposit(core.Anvil, from, c.Target, c.ValueWei)
	case decode.KindAaveSupply:
		return build.AaveSupply(core.Anvil, from, c.Target, c.Token, c.Amount)
	case decode.KindAaveWithdraw:
		return build.AaveWithdraw(core.Anvil, from, c.Target, c.Token, c.Amount, c.Max)
	case decode.KindAaveBorrow:
		return build.AaveBorrow(core.Anvil, from, c.Target, c.Token, c.Amount)
	case decode.KindAaveRepay:
		return build.AaveRepay(core.Anvil, from, c.Target, c.Token, c.Amount, c.Max)
	}
	return chain.Payload{}, errors.New("unknown kind " + string(c.Kind))
}

// FuzzDecodedCallsAreCanonical checks the tampering property from the other
// side: any calldata the decoder accepts with the sender as the only
// beneficiary is byte for byte what the builder produces from the decoded
// fields. The decoder therefore accepts no second encoding of a call.
func FuzzDecodedCallsAreCanonical(f *testing.F) {
	from, _ := core.ParseAddress(defiOwner)
	protocols, err := registry.LoadProtocols(core.Anvil)
	if err != nil {
		f.Fatal(err)
	}
	tokens, err := registry.Load(core.Anvil)
	if err != nil {
		f.Fatal(err)
	}
	targets := decode.NewTargets(protocols, tokens)
	tos := []core.Address{protocols.WETH, protocols.Aave.Pool, protocols.Lido.StETH, protocols.UniswapV3.Router02,
		protocols.UniswapV2.Router02, protocols.Lido.WstETH, protocols.RocketPool.DepositPool}
	for _, tc := range defiCases() {
		data, _ := hex.DecodeString(tc.cast)
		f.Add(data, uint64(0), uint8(0))
		f.Add(data, uint64(1_000_000), uint8(1))
	}
	for _, raw := range []string{castLidoSubmit, castWstETHWrap, castDeposit, ""} {
		data, _ := hex.DecodeString(raw)
		f.Add(data, uint64(1_000_000), uint8(2))
		f.Add(data, uint64(0), uint8(5))
		f.Add(data, uint64(1_000_000), uint8(5))
		f.Add(data, uint64(1_000_000), uint8(6))
	}
	for _, raw := range []string{castRouter02ExactIn, castRouter02ExactOut, castV2ETHForTokens, castV2TokensForETH} {
		data, _ := hex.DecodeString(raw)
		f.Add(data, uint64(0), uint8(3))
		f.Add(data, uint64(1_000_000), uint8(4))
		f.Add(data, uint64(0), uint8(4))
	}
	f.Fuzz(func(t *testing.T, data []byte, value uint64, to uint8) {
		target := tos[int(to)%len(tos)]
		payload := chain.Payload{ChainID: core.Anvil, From: from, To: target, Value: core.UnitsFromUint64(value), Data: data}
		c, err := decode.DecodeCall(payload, targets)
		if err != nil || decode.CheckOwnProceeds(c, from) != nil {
			return
		}
		again, err := rebuild(from, c)
		if err != nil {
			t.Fatalf("decoder accepted %x as %+v, builder refuses it: %v", data, c, err)
		}
		if !bytes.Equal(again.Data, data) || again.To != payload.To || again.Value != payload.Value {
			t.Fatalf("decoder accepted %x, builder produces %x", data, again.Data)
		}
	})
}

// An approval of 2^128-1 is built and decodes to itself; one more is refused by
// the builder (TestDefiBuildersRejectInvalidInputs) and by the decoder.
func TestApproveBound(t *testing.T) {
	from := mustAddr(t, defiOwner)
	usdc, router := mustAddr(t, defiUSDC), mustAddr(t, defiRouter)
	bound := mustUnits(t, approvalBound)
	p, err := build.Approve(core.Anvil, from, usdc, router, bound)
	if err != nil {
		t.Fatalf("Approve(2^128-1) = %v", err)
	}
	protocols, err := registry.LoadProtocols(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	tokens, err := registry.Load(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	targets := decode.NewTargets(protocols, tokens)
	got, err := decode.DecodeCall(p, targets)
	if err != nil || got.Amount != bound || got.Spender != router {
		t.Fatalf("decoded approve of 2^128-1 = %+v, %v", got, err)
	}
	p.Data[4+32+15] = 0x01 // 2^128 + (2^128-1)
	if _, err := decode.DecodeCall(p, targets); !errors.Is(err, decode.ErrMalformed) {
		t.Fatalf("decoder accepted an approval above 2^128-1: %v", err)
	}
}
