package decode

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"time"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
)

var (
	// ErrUnknownCall indicates a pair of call target and selector that names no supported
	// DeFi entry point.
	ErrUnknownCall = errors.New("decode: unknown DeFi call for this target")
	// ErrForeignProceeds indicates a DeFi call that credits an account other than the owner.
	ErrForeignProceeds = errors.New("decode: DeFi call proceeds do not go to the owner")
	// ErrForeignTarget indicates a DeFi call that touches a contract or token outside the registry.
	ErrForeignTarget = errors.New("decode: DeFi call touches a contract outside the registry")
)

// DefiKind names one supported DeFi entry point. The values are shared with the wallet
// bridge page, so they never change.
type DefiKind string

const (
	KindERC20Approve DefiKind = "erc20_approve"
	KindWETHDeposit  DefiKind = "weth_deposit"
	KindWETHWithdraw DefiKind = "weth_withdraw"
	KindAaveSupply   DefiKind = "aave_supply"
	KindAaveWithdraw DefiKind = "aave_withdraw"
	KindAaveBorrow   DefiKind = "aave_borrow"
	KindAaveRepay    DefiKind = "aave_repay"

	KindUniswapV3ExactIn      DefiKind = "uniswap_v3_exact_in"
	KindUniswapV3ExactOut     DefiKind = "uniswap_v3_exact_out"
	KindUniswapV2ETHForTokens DefiKind = "uniswap_v2_eth_for_tokens"
	KindUniswapV2TokensForETH DefiKind = "uniswap_v2_tokens_for_eth"

	KindLidoSubmit        DefiKind = "lido_submit"
	KindLidoStakeWrap     DefiKind = "lido_stake_wrap"
	KindWstETHWrap        DefiKind = "wsteth_wrap"
	KindWstETHUnwrap      DefiKind = "wsteth_unwrap"
	KindRocketPoolDeposit DefiKind = "rocketpool_deposit"

	// Lighter's testnet L1CoreMessaging calls (DA-96). The contract takes the account
	// from msg.sender, and a withdrawal pays only the owner's own L1 address.
	KindLighterCreateOrder DefiKind = "lighter_create_order"
	KindLighterCancelAll   DefiKind = "lighter_cancel_all_orders"
	KindLighterWithdraw    DefiKind = "lighter_withdraw"

	// The flash receiver (DA-87, DA-107): its CREATE2 deployment, and one arbitrage run on
	// the sender's own receiver, which pays its profit only to the sender.
	KindFlashDeploy    DefiKind = "flash_deploy_receiver"
	KindFlashArbitrage DefiKind = "flash_arbitrage"
	// Deposits from Sepolia (Proposals DA-109 and DA-110): an OP Stack L1StandardBridge
	// depositETHTo, an Arbitrum Inbox unsafeCreateRetryableTicket, and a Circle CCTP V2
	// depositForBurnWithHook with the forwarding hook. Each pays only the sender's own
	// address on the destination.
	KindOPDepositETH      DefiKind = "op_deposit_eth"
	KindArbitrumRetryable DefiKind = "arbitrum_retryable"
	KindCCTPBurnWithHook  DefiKind = "cctp_burn_with_hook"
	// Uniswap V3 liquidity on the position manager (Proposal DA-113): mint a position, add
	// to one, remove liquidity and collect it in one multicall, collect owed tokens, and
	// burn an empty position.
	KindV3Mint            DefiKind = "v3_mint"
	KindV3Increase        DefiKind = "v3_increase"
	KindV3DecreaseCollect DefiKind = "v3_decrease_collect"
	KindV3Collect         DefiKind = "v3_collect"
	KindV3Burn            DefiKind = "v3_burn"
)

// CCTPCall holds the burn terms of a CCTP depositForBurnWithHook: the destination
// domain, the most of the amount that Circle may keep, and the finality threshold.
type CCTPCall struct {
	Domain   uint32
	MaxFee   core.Units
	Finality uint32
}

// Lighter order types that L1CoreMessaging accepts (DA-96).
const (
	LighterOrderLimit  = 0
	LighterOrderMarket = 1
)

// LighterCall holds the integer arguments of one Lighter call. A field the kind does not
// carry stays zero. Sizes and prices are in the market's own integer units.
type LighterCall struct {
	AccountIndex uint64 // uint48
	MarketIndex  uint64 // uint64, create order only
	BaseAmount   uint64 // uint48 order size, or uint64 withdraw amount
	Price        uint64 // uint32
	IsAsk        uint8  // 0 buy, 1 sell
	OrderType    uint8  // LighterOrderLimit or LighterOrderMarket
	AssetIndex   uint64 // uint16, withdraw only
	RouteType    uint8  // 0 perps, 1 spot, withdraw only
}

// FlashCall holds the plan fields of a flash_arbitrage call that DefiCall has no field
// for. Source is 0 for the Balancer vault and 1 for a Uniswap V3 pool, whose fee is LoanFee.
type FlashCall struct {
	Source                   uint8
	LoanFee, BuyFee, SellFee uint32
	MinMid, MinProfit        core.Units
}

// DefiCall holds every typed field recovered from one DeFi call. A field that the kind
// does not carry stays at its zero value, and the struct is comparable, so two calls are
// the same call exactly when they are ==.
type DefiCall struct {
	Kind     DefiKind
	Target   core.Address
	ValueWei core.Wei

	// Token is the approved token (the call target) for erc20_approve, the reserve asset
	// for the Aave kinds, and the stETH that wsteth_wrap spends.
	Token    core.Address
	TokenIn  core.Address
	TokenOut core.Address

	Spender    core.Address
	Recipient  core.Address // swap recipient, or the Aave withdraw "to"
	OnBehalfOf core.Address // Aave supply, borrow, and repay

	// Amount is the approved, wrapped, unwrapped, staked, deposited, supplied, withdrawn,
	// borrowed, or repaid amount. It equals ValueWei for every kind that carries value
	// except uniswap_v2_eth_for_tokens, whose AmountIn equals ValueWei, and it is zero when
	// Max is set.
	Amount    core.Units
	AmountIn  core.Units
	AmountOut core.Units
	MinOut    core.Units
	MaxIn     core.Units

	Fee      uint32
	Deadline uint64
	RateMode uint8
	// Max reports the uint256 max sentinel of an Aave withdraw or repay: the whole supplied
	// balance or the whole debt.
	Max bool

	Lighter LighterCall
	Flash   FlashCall
	CCTP    CCTPCall
	// Position holds the fields of a V3 liquidity call. TokenIn and TokenOut of a mint are
	// the pool's token0 and token1.
	Position PositionCall
}

// defiLayout is one entry point of a target: its selector, its Solidity signature, and
// either the exact number of static argument words of its kind or a decoder for a layout
// with dynamic arguments. A payable layout needs value above zero, which it records as
// ValueWei and Amount, and every other static layout refuses value. An empty layout is the
// call with empty calldata, which has no selector. defi_test.go recomputes each selector
// from sig.
type defiLayout struct {
	selector [4]byte
	sig      string
	kind     DefiKind
	words    int
	payable  bool
	empty    bool
	// raw marks a call with no selector whose decoder reads the whole calldata.
	raw    bool
	decode func(p chain.Payload, t Targets) (DefiCall, error)
}

// Selectors of Lighter's L1CoreMessaging calls (DA-96). defi_test.go recomputes each from
// its layout's sig.
var (
	SelectorLighterCreateOrder = [4]byte{0x38, 0x73, 0xd0, 0x62} // createOrder(uint48,uint64,uint48,uint32,uint8,uint8)
	SelectorLighterCancelAll   = [4]byte{0xa4, 0xb6, 0xf7, 0x56} // cancelAllOrders(uint48)
	SelectorLighterWithdraw    = [4]byte{0xd2, 0x01, 0x91, 0xbd} // withdraw(uint48,uint16,uint8,uint64)
)

// tokenLayouts are the calls that any listed token accepts.
var tokenLayouts = []defiLayout{
	{selector: registry.SelectorApprove, sig: "approve(address,uint256)", kind: KindERC20Approve, words: 2},
}

// roleLayouts are the calls that a pinned contract accepts, by its role. A target that
// is also a listed token accepts tokenLayouts too.
var roleLayouts = map[registry.Role][]defiLayout{
	registry.RoleWETH: {
		{selector: [4]byte{0xd0, 0xe3, 0x0d, 0xb0}, sig: "deposit()", kind: KindWETHDeposit, payable: true},
		{selector: [4]byte{0x2e, 0x1a, 0x7d, 0x4d}, sig: "withdraw(uint256)", kind: KindWETHWithdraw, words: 1},
	},
	registry.RoleAavePool: {
		{selector: [4]byte{0x61, 0x7b, 0xa0, 0x37}, sig: "supply(address,uint256,address,uint16)", kind: KindAaveSupply, words: 4},
		{selector: [4]byte{0x69, 0x32, 0x8d, 0xec}, sig: "withdraw(address,uint256,address)", kind: KindAaveWithdraw, words: 3},
		{selector: [4]byte{0xa4, 0x15, 0xbc, 0xad}, sig: "borrow(address,uint256,uint256,uint16,address)", kind: KindAaveBorrow, words: 5},
		{selector: [4]byte{0x57, 0x3a, 0xde, 0x81}, sig: "repay(address,uint256,uint256,address)", kind: KindAaveRepay, words: 4},
	},
	registry.RoleUniswapV3Router: {
		{selector: selectorMulticallDeadline, sig: "multicall(uint256,bytes[])", decode: decodeRouter02},
	},
	registry.RoleV3PositionManager: {
		{selector: selectorV3Mint, sig: "mint((address,address,uint24,int24,int24,uint256,uint256,uint256,uint256,address,uint256))", decode: decodeV3Mint},
		{selector: selectorV3Increase, sig: "increaseLiquidity((uint256,uint256,uint256,uint256,uint256,uint256))", decode: decodeV3Increase},
		{selector: selectorMulticall, sig: "multicall(bytes[])", decode: decodeV3DecreaseCollect},
		{selector: selectorV3Collect, sig: "collect((uint256,address,uint128,uint128))", decode: decodeV3Collect},
		{selector: selectorV3Burn, sig: "burn(uint256)", decode: decodeV3Burn},
	},
	registry.RoleUniswapV2Router: {
		{selector: selectorV2ETHForTokens, sig: "swapExactETHForTokens(uint256,address[],address,uint256)", decode: decodeV2ETHForTokens},
		{selector: selectorV2TokensForETH, sig: "swapExactTokensForETH(uint256,uint256,address[],address,uint256)", decode: decodeV2TokensForETH},
	},
	registry.RoleStETH: {
		{selector: [4]byte{0xa1, 0x90, 0x3e, 0xab}, sig: "submit(address)", kind: KindLidoSubmit, words: 1, payable: true},
	},
	registry.RoleWstETH: {
		{selector: [4]byte{0xea, 0x59, 0x8c, 0xb0}, sig: "wrap(uint256)", decode: decodeWstETHWrap},
		{selector: [4]byte{0xde, 0x0e, 0x9a, 0x3e}, sig: "unwrap(uint256)", kind: KindWstETHUnwrap, words: 1},
		{kind: KindLidoStakeWrap, payable: true, empty: true},
	},
	registry.RoleRocketDepositPool: {
		{selector: [4]byte{0xd0, 0xe3, 0x0d, 0xb0}, sig: "deposit()", kind: KindRocketPoolDeposit, payable: true},
	},
	registry.RoleCanonicalBridge: {
		{selector: [4]byte{0x9a, 0x2a, 0xc6, 0xd5}, sig: "depositETHTo(address,uint32,bytes)", decode: decodeOPDepositETH},
	},
	registry.RoleArbitrumInbox: {
		{selector: [4]byte{0x6e, 0x6e, 0x8a, 0x6a}, sig: "unsafeCreateRetryableTicket(address,uint256,uint256,address,address,uint256,uint256,bytes)", decode: decodeArbitrumRetryable},
	},
	registry.RoleCCTPMessenger: {
		{selector: [4]byte{0x77, 0x9b, 0x43, 0x2d}, sig: "depositForBurnWithHook(uint256,uint32,bytes32,address,bytes32,uint256,uint32,bytes)", decode: decodeCCTPBurnWithHook},
	},
	registry.RoleLighterMessaging: {
		{selector: SelectorLighterCreateOrder, sig: "createOrder(uint48,uint64,uint48,uint32,uint8,uint8)", kind: KindLighterCreateOrder, words: 6},
		{selector: SelectorLighterCancelAll, sig: "cancelAllOrders(uint48)", kind: KindLighterCancelAll, words: 1},
		{selector: SelectorLighterWithdraw, sig: "withdraw(uint48,uint16,uint8,uint64)", kind: KindLighterWithdraw, words: 4},
	},
	// The CREATE2 deployer takes the salt and the init code with no selector.
	registry.RoleFlashDeployer: {
		{kind: KindFlashDeploy, raw: true, decode: decodeFlashDeploy},
	},
}

// aaveVariableRate is the only interest rate mode accepted.
const aaveVariableRate = 2

// DecodeCall recovers the typed fields of one supported DeFi call from an unsigned
// payload. The role of p.To picks the selector table first: a listed token accepts only
// approve, a pinned contract only the calls of its role, and any other pair of target and
// selector fails with ErrUnknownCall. So the same bytes, such as deposit(), decode by the
// contract they are sent to.
//
// It accepts only the exact canonical calldata of each entry point: the exact length,
// canonical offsets, clean padding in every address and narrow integer word, no zero
// address, no zero amount (except an approve that revokes), no approval above 2^128-1 (a
// larger allowance is unlimited in practice), referral code 0, the variable rate mode, no
// price limit, a swap recipient equal to the sender, and uint256 max only as the Aave
// withdraw or repay sentinel. Value must be zero for every kind except weth_deposit and
// uniswap_v2_eth_for_tokens, which need value above zero.
func DecodeCall(p chain.Payload, t Targets) (DefiCall, error) {
	if p.To.IsZero() {
		return DefiCall{}, malformed("zero call target")
	}
	if t == nil {
		return DefiCall{}, fmt.Errorf("%w: no targets", ErrUnknownCall)
	}
	var layouts []defiLayout
	if role, ok := t.Role(p.To); ok {
		layouts = append(layouts, roleLayouts[role]...)
	}
	if t.IsToken(p.To) {
		layouts = append(layouts, tokenLayouts...)
	}
	if len(layouts) == 0 && isFlashReceiver(p, t) {
		return decodeFlashRun(p)
	}
	if len(layouts) == 0 {
		return DefiCall{}, fmt.Errorf("%w: target is not a pinned contract or a listed token", ErrUnknownCall)
	}
	if at := slices.IndexFunc(layouts, func(l defiLayout) bool { return l.raw }); at >= 0 {
		return layouts[at].decode(p, t)
	}
	if len(p.Data) == 0 {
		if at := slices.IndexFunc(layouts, func(l defiLayout) bool { return l.empty }); at >= 0 {
			return payableCall(p, layouts[at].kind)
		}
	}
	if len(p.Data) < 4 {
		return DefiCall{}, malformed("calldata shorter than 4-byte selector")
	}
	selector := [4]byte(p.Data[:4])
	at := slices.IndexFunc(layouts, func(l defiLayout) bool { return !l.empty && l.selector == selector })
	if at < 0 {
		return DefiCall{}, fmt.Errorf("%w: selector %x", ErrUnknownCall, selector)
	}
	layout := layouts[at]
	if layout.decode != nil {
		return layout.decode(p, t)
	}
	if len(p.Data) != 4+layout.words*wordSize {
		return DefiCall{}, malformed(fmt.Sprintf("%s expects %d argument bytes, got %d", layout.kind, layout.words*wordSize, len(p.Data)-4))
	}

	c := DefiCall{Kind: layout.kind, Target: p.To}
	if layout.payable {
		var err error
		if c, err = payableCall(p, layout.kind); err != nil {
			return DefiCall{}, err
		}
	} else if !p.Value.IsZero() {
		return DefiCall{}, malformed(fmt.Sprintf("%s must not carry value", c.Kind))
	}

	args := defiArgs{b: p.Data[4:]}
	switch c.Kind {
	case KindLidoSubmit:
		if !args.holds(0, 0) {
			args.fail("Lido referral must be the zero address")
		}
	case KindERC20Approve:
		c.Token = p.To
		c.Spender = args.address(0)
		c.Amount = args.approval(1)
	case KindWETHWithdraw, KindWstETHUnwrap:
		c.Amount = args.amount(0)
	case KindAaveSupply:
		c.Token = args.address(0)
		c.Amount = args.amount(1)
		c.OnBehalfOf = args.address(2)
		args.equals(3, 0, "referral code")
	case KindAaveWithdraw:
		c.Token = args.address(0)
		c.Amount, c.Max = args.amountOrMax(1)
		c.Recipient = args.address(2)
	case KindAaveBorrow:
		c.Token = args.address(0)
		c.Amount = args.amount(1)
		args.equals(2, aaveVariableRate, "interest rate mode")
		c.RateMode = aaveVariableRate
		args.equals(3, 0, "referral code")
		c.OnBehalfOf = args.address(4)
	case KindAaveRepay:
		c.Token = args.address(0)
		c.Amount, c.Max = args.amountOrMax(1)
		args.equals(2, aaveVariableRate, "interest rate mode")
		c.RateMode = aaveVariableRate
		c.OnBehalfOf = args.address(3)
	case KindLighterCreateOrder:
		c.Lighter = LighterCall{
			AccountIndex: args.narrow(0, 48),
			MarketIndex:  args.narrow(1, 64),
			BaseAmount:   args.positive(2, 48),
			Price:        args.positive(3, 32),
			IsAsk:        uint8(args.narrow(4, 8)),
			OrderType:    uint8(args.narrow(5, 8)),
		}
		if c.Lighter.IsAsk > 1 {
			args.fail("order side must be 0 or 1")
		}
		if c.Lighter.OrderType != LighterOrderLimit && c.Lighter.OrderType != LighterOrderMarket {
			args.fail("order type must be limit or market")
		}
	case KindLighterCancelAll:
		c.Lighter = LighterCall{AccountIndex: args.narrow(0, 48)}
	case KindLighterWithdraw:
		c.Lighter = LighterCall{
			AccountIndex: args.narrow(0, 48),
			AssetIndex:   args.positive(1, 16),
			RouteType:    uint8(args.narrow(2, 8)),
			BaseAmount:   args.positive(3, 64),
		}
		if c.Lighter.RouteType > 1 {
			args.fail("route type must be 0 or 1")
		}
	}
	if args.err != nil {
		return DefiCall{}, args.err
	}
	return c, nil
}

// payableCall is a call whose only argument is its value: the ETH staked, wrapped or
// deposited, credited to the sender.
func payableCall(p chain.Payload, kind DefiKind) (DefiCall, error) {
	if p.Value.IsZero() {
		return DefiCall{}, malformed(fmt.Sprintf("%s without value", kind))
	}
	return DefiCall{Kind: kind, Target: p.To, ValueWei: p.Value, Amount: p.Value}, nil
}

// CheckOwnProceeds verifies that every beneficiary field the kind carries (swap
// recipient, Aave "to" and onBehalfOf) is the owner. It reads the decoded fields only, and
// every kind also moves funds of msg.sender: approve and the WETH calls act on it, a
// borrow pays it, and supply and repay pull from it. The result therefore means "own
// proceeds" only when the payload sender is the owner. The caller must check that, as
// VerifyCall does.
func CheckOwnProceeds(c DefiCall, owner core.Address) error {
	if owner.IsZero() {
		return fmt.Errorf("%w: zero owner", ErrForeignProceeds)
	}
	var beneficiary core.Address
	switch c.Kind {
	case KindERC20Approve, KindWETHDeposit, KindWETHWithdraw,
		KindLidoSubmit, KindLidoStakeWrap, KindWstETHWrap, KindWstETHUnwrap, KindRocketPoolDeposit:
		return nil
	case KindV3Increase, KindV3Burn:
		// The manager acts on a position that msg.sender owns or may manage, and pays nothing.
		return nil
	case KindAaveWithdraw, KindUniswapV3ExactIn, KindUniswapV3ExactOut, KindUniswapV2ETHForTokens, KindUniswapV2TokensForETH,
		KindFlashDeploy, KindFlashArbitrage, KindOPDepositETH, KindArbitrumRetryable, KindCCTPBurnWithHook,
		KindV3Mint, KindV3DecreaseCollect, KindV3Collect:
		beneficiary = c.Recipient
	case KindAaveSupply, KindAaveBorrow, KindAaveRepay:
		beneficiary = c.OnBehalfOf
	case KindLighterCreateOrder, KindLighterCancelAll, KindLighterWithdraw:
		// L1CoreMessaging acts on the account of msg.sender, and a withdrawal pays only
		// that account's L1 owner.
		return nil
	default:
		return fmt.Errorf("%w: unknown call kind %q", ErrForeignProceeds, c.Kind)
	}
	if beneficiary != owner {
		return fmt.Errorf("%w: %s names another account", ErrForeignProceeds, c.Kind)
	}
	return nil
}

// CheckApprovalSpender lets an approval of zero name any spender, because it removes an
// allowance. A non-zero approval must name a pinned spender. Other kinds pass.
func CheckApprovalSpender(c DefiCall, p registry.Protocols) error {
	if c.Kind != KindERC20Approve || c.Amount.IsZero() {
		return nil
	}
	if _, ok := p.Spender(c.Spender); !ok {
		return fmt.Errorf("%w: approve spender is not a pinned spender", ErrForeignTarget)
	}
	return nil
}

// CheckTargets verifies that the call touches pinned contracts only: an approve targets a
// listed token and passes CheckApprovalSpender, a WETH call targets the registry WETH, and
// an Aave call targets the registry pool with a listed asset that has a pinned reserve. A
// pinned protocol contract is never accepted as a token, whatever token list the caller
// passes. CheckTargets does not see the payload: the caller must require that the payload
// chain id is p.ChainID, as VerifyCall does.
func CheckTargets(c DefiCall, p registry.Protocols, tokens registry.Registry) error {
	foreign := func(what string) error { return fmt.Errorf("%w: %s", ErrForeignTarget, what) }
	if p.ChainID.Validate() != nil || p.ChainID != tokens.ChainID {
		return foreign("protocol and token registries are for different chains")
	}
	switch c.Kind {
	case KindERC20Approve:
		if !tokens.IsTokenContract(c.Target) || c.Token != c.Target {
			return foreign("approve target is not a listed token")
		}
		if err := CheckApprovalSpender(c, p); err != nil {
			return err
		}
	case KindWETHDeposit, KindWETHWithdraw:
		if p.WETH.IsZero() || c.Target != p.WETH {
			return foreign("target is not the registry WETH")
		}
	case KindUniswapV3ExactIn, KindUniswapV3ExactOut:
		if p.UniswapV3 == nil || c.Target != p.UniswapV3.Router02 {
			return foreign("target is not the registry swap router")
		}
		if !tokens.IsTokenContract(c.TokenIn) || !tokens.IsTokenContract(c.TokenOut) {
			return foreign("swap token is not a listed token")
		}
		if !slices.Contains(p.UniswapV3.FeeTiers, c.Fee) {
			return foreign("swap fee is not a registry fee tier")
		}
	case KindUniswapV2ETHForTokens, KindUniswapV2TokensForETH:
		if p.UniswapV2 == nil || c.Target != p.UniswapV2.Router02 {
			return foreign("target is not the registry V2 router")
		}
		in, okIn := tokens.ByAddress(c.TokenIn)
		out, okOut := tokens.ByAddress(c.TokenOut)
		if !okIn || !okOut {
			return foreign("swap token is not a listed token")
		}
		pair := [2]string{in.Symbol, out.Symbol}
		if !slices.ContainsFunc(p.UniswapV2.Pairs, func(q [2]string) bool {
			return q == pair || (q[0] == pair[1] && q[1] == pair[0])
		}) {
			return foreign("pair is not a registry V2 pair")
		}
	case KindLidoSubmit:
		if p.Lido == nil || c.Target != p.Lido.StETH {
			return foreign("target is not the registry stETH")
		}
	case KindLidoStakeWrap, KindWstETHWrap, KindWstETHUnwrap:
		if p.Lido == nil || c.Target != p.Lido.WstETH {
			return foreign("target is not the registry wstETH")
		}
		if c.Kind == KindWstETHWrap && c.Token != p.Lido.StETH {
			return foreign("wrap does not spend the registry stETH")
		}
	case KindRocketPoolDeposit:
		if p.RocketPool == nil || c.Target != p.RocketPool.DepositPool {
			return foreign("target is not the registry deposit pool")
		}
	case KindLighterCreateOrder, KindLighterCancelAll, KindLighterWithdraw:
		if p.Lighter == nil || c.Target != p.Lighter.Messaging {
			return foreign("target is not the registry Lighter messaging contract")
		}
	case KindFlashDeploy:
		if p.Flash == nil || c.Target != p.Flash.Create2Deployer {
			return foreign("target is not the registry CREATE2 deployer")
		}
	case KindFlashArbitrage:
		if p.Flash == nil || p.UniswapV3 == nil || c.Recipient.IsZero() || c.Target != FlashReceiver(p.Flash.Create2Deployer, c.Recipient) {
			return foreign("target is not the owner's flash receiver")
		}
		usdc, ok := tokens.BySymbol("USDC")
		if c.Token != p.WETH && (!ok || c.Token != usdc.Address) {
			return foreign("flash token is not the registry WETH or USDC")
		}
		fees := []uint32{c.Flash.BuyFee, c.Flash.SellFee}
		if c.Flash.Source == 1 {
			fees = append(fees, c.Flash.LoanFee)
		}
		for _, fee := range fees {
			if !slices.Contains(p.UniswapV3.FeeTiers, fee) {
				return foreign("flash pool fee is not a registry fee tier")
			}
		}
	case KindV3Mint, KindV3Increase, KindV3DecreaseCollect, KindV3Collect, KindV3Burn:
		if p.UniswapV3 == nil || p.UniswapV3.PositionManager.IsZero() || c.Target != p.UniswapV3.PositionManager {
			return foreign("target is not the registry position manager")
		}
		if c.Kind == KindV3Mint && !slices.ContainsFunc(p.UniswapV3.Pools, func(q registry.V3Pool) bool {
			return q.Token0 == c.TokenIn && q.Token1 == c.TokenOut && q.Fee == c.Fee
		}) {
			return foreign("mint pool is not a registry pool")
		}
	case KindOPDepositETH:
		if dest, ok := p.BridgeDestination(c.Target); !ok || dest == registry.ArbitrumSepolia {
			return foreign("target is not a registry L1StandardBridge")
		}
	case KindArbitrumRetryable:
		if p.Bridges == nil || c.Target != p.Bridges.ArbitrumSepolia.Inbox {
			return foreign("target is not the registry Arbitrum Inbox")
		}
	case KindCCTPBurnWithHook:
		if p.CCTP == nil || c.Target != p.CCTP.TokenMessenger || c.Token != p.CCTP.USDC {
			return foreign("target or token is not the registry CCTP TokenMessenger and USDC")
		}
	case KindAaveSupply, KindAaveWithdraw, KindAaveBorrow, KindAaveRepay:
		if p.Aave == nil || c.Target != p.Aave.Pool {
			return foreign("target is not the registry lending pool")
		}
		asset, ok := tokens.ByAddress(c.Token)
		if !ok {
			return foreign("asset is not a listed token")
		}
		if _, ok := p.Aave.Reserves[asset.Symbol]; !ok {
			return foreign("asset has no pinned reserve")
		}
	default:
		return foreign(fmt.Sprintf("unknown call kind %q", c.Kind))
	}
	for _, token := range []core.Address{c.Token, c.TokenIn, c.TokenOut} {
		if p.IsProtocolContract(token) {
			return foreign("token is a pinned protocol contract")
		}
	}
	return nil
}

// VerifyCall is the one entry point for a caller that holds an unsigned payload. It runs
// every check of this file that needs no clock: the payload is on the chain of both
// registries, its sender is the owner, its calldata decodes by its target, every
// beneficiary it names is the owner, and it touches pinned contracts only.
func VerifyCall(p chain.Payload, owner core.Address, protocols registry.Protocols, tokens registry.Registry) (DefiCall, error) {
	if p.ChainID.Validate() != nil || p.ChainID != protocols.ChainID || tokens.ChainID != protocols.ChainID {
		return DefiCall{}, fmt.Errorf("%w: payload chain is not the registry chain", ErrForeignTarget)
	}
	if owner.IsZero() || p.From != owner {
		return DefiCall{}, fmt.Errorf("%w: payload sender is not the owner", ErrForeignProceeds)
	}
	c, err := DecodeCall(p, NewTargets(protocols, tokens))
	if err != nil {
		return DefiCall{}, err
	}
	if err := CheckOwnProceeds(c, owner); err != nil {
		return DefiCall{}, err
	}
	if err := CheckTargets(c, protocols, tokens); err != nil {
		return DefiCall{}, err
	}
	return c, nil
}

// DeadlineWithin reports whether a swap deadline is later than now and at most maxWindow
// after it. DecodeCall has no clock, so it accepts any deadline from 1 to 2^64-1, and a far
// deadline keeps a signed swap valid at its signed limit for as long as someone holds it
// back. A caller therefore checks the window before the wallet signs. A kind that carries
// no deadline passes.
func DeadlineWithin(c DefiCall, now time.Time, maxWindow time.Duration) bool {
	if c.Deadline == 0 {
		return true
	}
	start := now.Unix()
	if start < 0 || maxWindow <= 0 {
		return false
	}
	return c.Deadline > uint64(start) && c.Deadline-uint64(start) <= uint64(maxWindow/time.Second)
}

// defiArgs reads fixed 32-byte argument words by index. DecodeCall checks the exact
// calldata length first, so every index is in range. The first refused word is kept in
// err, and DecodeCall checks it once after reading all fields.
type defiArgs struct {
	b   []byte
	err error
}

func (a *defiArgs) fail(what string) {
	if a.err == nil {
		a.err = malformed(what)
	}
}

func (a *defiArgs) word(i int) []byte {
	return a.b[i*wordSize : (i+1)*wordSize]
}

// address reads an address word with 12 zero high bytes and refuses the zero address.
func (a *defiArgs) address(i int) core.Address {
	addr, err := addressWord(a.word(i))
	if err != nil {
		a.fail(fmt.Sprintf("word %d: non-zero high bytes in address word", i))
		return core.Address{}
	}
	if addr.IsZero() {
		a.fail(fmt.Sprintf("word %d: zero address", i))
	}
	return addr
}

// allowance reads a uint256 that may be zero and refuses the uint256 max sentinel.
func (a *defiArgs) allowance(i int) core.Units {
	if isAllOnes(a.word(i)) {
		a.fail(fmt.Sprintf("word %d: uint256 max is not an amount", i))
		return core.Units{}
	}
	u, err := core.UnitsFromBigInt(new(big.Int).SetBytes(a.word(i)))
	if err != nil {
		a.fail(fmt.Sprintf("word %d: amount overflow", i))
	}
	return u
}

// approval reads an approve amount that may be zero (a revoke): its 16 high bytes must be zero.
func (a *defiArgs) approval(i int) core.Units {
	w := a.word(i)
	for _, b := range w[:wordSize-16] {
		if b != 0 {
			a.fail(fmt.Sprintf("word %d: approval above 2^128-1", i))
			return core.Units{}
		}
	}
	return a.allowance(i)
}

// amount reads a uint256 above zero and refuses the uint256 max sentinel.
func (a *defiArgs) amount(i int) core.Units {
	u := a.allowance(i)
	if u.IsZero() {
		a.fail(fmt.Sprintf("word %d: zero amount", i))
	}
	return u
}

// amountOrMax reads a uint256 above zero, and reports the uint256 max sentinel as max with
// a zero amount.
func (a *defiArgs) amountOrMax(i int) (core.Units, bool) {
	if isAllOnes(a.word(i)) {
		return core.Units{}, true
	}
	return a.amount(i), false
}

// positive reads an unsigned integer of at most 64 bits: every byte above the given width
// must be zero and the value must be above zero.
func (a *defiArgs) positive(i int, bits int) uint64 {
	w := a.word(i)
	for _, b := range w[:wordSize-bits/8] {
		if b != 0 {
			a.fail(fmt.Sprintf("word %d: non-zero high bytes in uint%d word", i, bits))
			return 0
		}
	}
	v := binary.BigEndian.Uint64(w[wordSize-8:])
	if v == 0 {
		a.fail(fmt.Sprintf("word %d: zero uint%d", i, bits))
	}
	return v
}

// narrow reads an unsigned integer of at most 64 bits that may be zero: every byte above
// the given width must be zero.
func (a *defiArgs) narrow(i int, bits int) uint64 {
	w := a.word(i)
	for _, b := range w[:wordSize-bits/8] {
		if b != 0 {
			a.fail(fmt.Sprintf("word %d: non-zero high bytes in uint%d word", i, bits))
			return 0
		}
	}
	return binary.BigEndian.Uint64(w[wordSize-8:])
}

// holds reports whether word i holds exactly v.
func (a *defiArgs) holds(i int, v uint64) bool {
	w := a.word(i)
	return bytes.Equal(w[:wordSize-8], make([]byte, wordSize-8)) && binary.BigEndian.Uint64(w[wordSize-8:]) == v
}

// equals requires the whole word to hold exactly want.
func (a *defiArgs) equals(i int, want byte, what string) {
	var word [wordSize]byte
	word[wordSize-1] = want
	if !bytes.Equal(a.word(i), word[:]) {
		a.fail(fmt.Sprintf("%s must be %d", what, want))
	}
}

func isAllOnes(w []byte) bool {
	for _, b := range w {
		if b != 0xff {
			return false
		}
	}
	return true
}
