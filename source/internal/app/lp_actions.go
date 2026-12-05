package app

import (
	"context"
	"fmt"
	"math/big"
	"regexp"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/lp"
	"accesslayer/internal/store"
	"accesslayer/internal/trade/price"
	"accesslayer/internal/trade/venue"
	"accesslayer/internal/turn"
	"accesslayer/internal/walletbridge"

	"github.com/ethereum/go-ethereum/common/hexutil"
)

type LPActionRequest struct {
	Action     string `json:"action"`
	TokenID    string `json:"tokenId"`
	Fee        uint32 `json:"fee"`
	WETH       string `json:"weth"`
	USDC       string `json:"usdc"`
	LowerPrice string `json:"lowerPrice"`
	UpperPrice string `json:"upperPrice"`
	Percent    string `json:"percent"`
}

func (a *API) RequestLPAction(ctx context.Context, r LPActionRequest) (WalletOperationInfo, error) {
	// DA-99: a pinned contract that changed on chain holds the venue until the user
	// acknowledges the watcher alert.
	if err := a.checkVenueHold(ctx, venueUniswap); err != nil {
		return WalletOperationInfo{}, err
	}
	var empty WalletOperationInfo
	if a.actionBridge == nil || a.prompter == nil {
		return empty, NewError("bridge_unavailable", "Connect a browser wallet.")
	}
	if err := a.requireStore(); err != nil {
		return empty, err
	}
	ws, err := a.store.GetWalletState(ctx)
	if err != nil || ws == nil || ws.Source != store.WalletSourceBridge || ws.ReportedChainID == nil || *ws.ReportedChainID != uint64(core.Sepolia) {
		return empty, NewError("wallet_required", "Connect your browser wallet on Ethereum Sepolia.")
	}
	rt, err := a.openChain(ctx, core.Sepolia)
	if err != nil {
		return empty, err
	}
	defer rt.close()
	v, _ := rt.registry.V3TradeVenue()
	plan, err := prepareLP(ctx, rt.reader.RunPass, v, ws.Address, r, "")
	if err != nil {
		return empty, err
	}
	act, pool, data, wrapped, head := plan.act, plan.pool, plan.data, plan.wrapped, plan.head
	r.TokenID = plan.tokenID
	kind := "lp_" + r.Action
	calls := []walletbridge.BatchCallSpec{}
	simCalls := []sim.LPCall{}
	if wrapped != nil && wrapped.Sign() > 0 {
		wrap := sim.LPCall{To: pool.Token1, Data: lp.Encode("deposit()"), Value: wrapped}
		units, err := core.UnitsFromBigInt(wrapped)
		if err != nil {
			return empty, NewError("invalid_amount", "The WETH wrap is outside the supported range.")
		}
		calls = append(calls, walletbridge.BatchCallSpec{To: wrap.To.Checksum(), ValueWei: units, Data: wrap.Data, Summary: walletbridge.CallSummary{
			Kind: "weth_wrap", Asset: "WETH", Amount: wrapped.String(), Decimals: 18,
		}})
		simCalls = append(simCalls, sim.LPCall{To: wrap.To, Value: wrap.Value, Data: wrap.Data})
	}
	if act.Amount0 != nil {
		for _, approval := range []struct {
			token    core.Address
			asset    string
			decimals uint8
			amount   *big.Int
		}{
			{pool.Token0, "USDC", 6, act.Amount0}, {pool.Token1, "WETH", 18, act.Amount1},
		} {
			if approval.amount.Sign() == 0 {
				continue
			}
			d := lp.Encode("approve(address,uint256)", gmxAddrWord(v.PositionManager), approval.amount.FillBytes(make([]byte, 32)))
			calls = append(calls, walletbridge.BatchCallSpec{To: approval.token.Checksum(), Data: d, Summary: walletbridge.CallSummary{
				Kind: "lp_approve", Asset: approval.asset, Decimals: approval.decimals, Amount: approval.amount.String(), LPData: hexutil.Encode(d),
			}})
			simCalls = append(simCalls, sim.LPCall{To: approval.token, Data: d})
		}
	}
	summary := walletbridge.CallSummary{Kind: kind, Asset: "LP", Recipient: ws.Address.Checksum(), Amount: r.TokenID, LPData: hexutil.Encode(data)}
	calls = append(calls, walletbridge.BatchCallSpec{To: v.PositionManager.Checksum(), Data: data, Summary: summary})
	simCalls = append(simCalls, sim.LPCall{To: v.PositionManager, Data: data})
	simc, simNote, err := a.tradeSimClient(ctx, rt, head)
	if err != nil {
		return empty, err
	}
	result, err := sim.SimulateLPBatch(ctx, simc, head, ws.Address, simCalls)
	if err != nil {
		return empty, NewError("simulation_unavailable", "The V3 liquidity action did not simulate successfully. Check your available WETH and USDC and the current pool price.")
	}
	for i, call := range calls {
		if call.Summary.Kind == "lp_approve" &&
			(len(result.ReturnData[i]) != 32 || new(big.Int).SetBytes(result.ReturnData[i]).Cmp(big.NewInt(1)) != 0) {
			return empty, NewError("simulation_unavailable", "The exact token approval did not succeed in simulation.")
		}
	}
	detail, err := lpReview(r, act, result.ReturnData[len(result.ReturnData)-1], ws.Address, result.Logs[len(result.Logs)-1])
	if err != nil {
		if apiErr, ok := err.(*APIError); ok {
			return empty, apiErr
		}
		return empty, NewError("simulation_unavailable", "The simulation did not establish the reviewed liquidity outcome.")
	}
	reviewed := a.clock()
	profile := rt.profile
	rt.close()
	yes, err := a.prompter.Confirm(ctx, ConfirmRequest{Title: "Review Uniswap V3 liquidity", Message: detail, Detail: fmt.Sprintf("%s at block %d. ", simNote, head.Number) + lpReviewDetail(wrapped), ConfirmLabel: "Open wallet", CancelLabel: "Cancel"})
	if err != nil || !yes {
		return empty, NewError("approval_declined", "The liquidity action was cancelled.")
	}
	if err := a.recheckWalletAction(ctx, reviewed, tradeReviewTTL, ws.Address, core.Sepolia, &profile, venueUniswap); err != nil {
		return empty, err
	}
	browser, err := a.resolveWalletBrowser(ctx)
	if err != nil {
		return empty, err
	}
	before := func(ctx context.Context, op walletbridge.Operation) error {
		return a.store.BeginLP(ctx, store.LPAction{Operation: op.OperationID, Owner: ws.Address.Checksum(), TokenID: r.TokenID, Kind: r.Action, Status: "awaiting_wallet", Calldata: hexutil.Encode(data)})
	}
	var op walletbridge.Operation
	if len(calls) > 1 {
		op, err = a.actionBridge.StartSendBatch(ctx, browser, walletbridge.SendBatchRequest{From: ws.Address.Checksum(), ChainID: core.Sepolia, Calls: calls, BeforeOpen: before})
	} else {
		op, err = a.actionBridge.StartSignTx(ctx, browser, walletbridge.SignTxRequest{From: ws.Address.Checksum(), To: v.PositionManager.Checksum(), ChainID: core.Sepolia, Data: data, Summary: summary, BeforeOpen: before})
	}
	if err != nil {
		return empty, NewError("wallet_open_failed", "The browser wallet could not be opened.")
	}
	return WalletOperationInfo{OperationID: op.OperationID, Kind: string(op.Kind), MatchingCode: op.MatchingCode, TargetChainID: uint64(op.TargetChainID), ExpiresAtMs: op.ExpiresAt.UnixMilli()}, nil
}

// lpPlan is a checked liquidity action: the position manager call, the pool, the ETH to wrap
// into WETH first, the head it was read at, and the owner's position count at that head.
type lpPlan struct {
	act       lp.Action
	pool      registry.V3Pool
	data      []byte
	wrapped   *big.Int
	head      read.Head
	tokenID   string
	positions *big.Int
}

// prepareLP checks one liquidity action of owner at one verified head and builds its call.
// oneSide, when set to USDC or WETH, takes the amount of that token only and derives the
// other from the range and the pool price. The Wallet view and draft_action share it.
func prepareLP(ctx context.Context, run func(context.Context, func(context.Context, *read.ReadPass) error) (read.Head, error),
	v registry.V3TradeVenue, owner core.Address, r LPActionRequest, oneSide string) (lpPlan, error) {
	var err error
	if v.PositionManager.IsZero() || len(v.Pools) == 0 {
		return lpPlan{}, NewError("unsupported_action", "This network has no Uniswap V3 liquidity venue.")
	}
	if r.Action != "mint" && r.Action != "increase" && r.Action != "decrease" && r.Action != "collect" && r.Action != "burn" {
		return lpPlan{}, NewError("invalid_action", "Choose mint, increase, decrease, collect, or burn.")
	}
	act := lp.Action{Kind: r.Action}
	if r.Action != "mint" {
		id, ok := new(big.Int).SetString(r.TokenID, 10)
		if !ok || id.Sign() <= 0 || id.BitLen() > 256 {
			return lpPlan{}, NewError("invalid_position", "Enter a valid token ID.")
		}
		act.ID = id
		r.TokenID = id.String()
	}
	if r.Action == "mint" || r.Action == "increase" {
		act.Amount0, err = lpDecimal(r.USDC, 6)
		if err == nil {
			act.Amount1, err = lpDecimal(r.WETH, 18)
		}
		if err != nil || act.Amount0.Sign() < 0 || act.Amount1.Sign() < 0 || (act.Amount0.Sign() == 0 && act.Amount1.Sign() == 0) {
			return lpPlan{}, NewError("invalid_amount", "Enter valid WETH and USDC amounts, with at least one positive amount.")
		}
	}
	var pool registry.V3Pool
	var wrapped, positions *big.Int
	head, err := run(ctx, func(ctx context.Context, p *read.ReadPass) error {
		fee := r.Fee
		var existing *big.Int
		count, e := lpRead(ctx, p, v.PositionManager, 1, "balanceOf(address)", gmxAddrWord(owner))
		if e != nil {
			return e
		}
		positions = new(big.Int).SetBytes(count)
		if act.ID != nil {
			word := act.ID.FillBytes(make([]byte, 32))
			holder, e := lpRead(ctx, p, v.PositionManager, 1, "ownerOf(uint256)", word)
			if e != nil || new(big.Int).SetBytes(holder).Cmp(new(big.Int).SetBytes(owner[:])) != 0 {
				return NewError("invalid_owner", "The connected wallet does not own this position, or its ownership could not be verified.")
			}
			pos, e := lpRead(ctx, p, v.PositionManager, 12, "positions(uint256)", word)
			if e != nil {
				return e
			}
			at := func(i int) *big.Int { return new(big.Int).SetBytes(pos[i*32 : (i+1)*32]) }
			if at(4).BitLen() > 24 {
				return NewError("unsupported_pool", "This position is outside the pinned WETH/USDC pools.")
			}
			fee = uint32(at(4).Uint64())
			pool, e = lpPool(v, fee)
			if e != nil || at(2).Cmp(new(big.Int).SetBytes(pool.Token0[:])) != 0 || at(3).Cmp(new(big.Int).SetBytes(pool.Token1[:])) != 0 {
				return NewError("unsupported_pool", "This position is outside the pinned WETH/USDC pools.")
			}
			existing = at(7)
			act.Lower, act.Upper = int32(at(5).Int64()), int32(at(6).Int64())
			if r.Action == "burn" && (existing.Sign() != 0 || at(10).Sign() != 0 || at(11).Sign() != 0) {
				return NewError("position_not_empty", "This position still holds liquidity or owed tokens. Remove 100% of its liquidity first; that also collects the tokens to your wallet. Closing only deletes the empty position afterwards.")
			}
		}
		pool, e = lpPool(v, fee)
		if e != nil {
			return e
		}
		if r.Action == "collect" || r.Action == "burn" {
			return nil
		}
		if r.Action == "mint" {
			act.Lower, act.Upper, e = lpPriceRange(r.LowerPrice, r.UpperPrice, fee)
			if e != nil {
				return e
			}
		}
		slot, e := venue.ReadSlot0(ctx, p, pool)
		if e != nil {
			return e
		}
		// The minimums follow slot0, so refuse a spot price that the 10-minute
		// average does not support. A moved spot would set a moved minimum.
		mean, e := venue.ReadMeanTick(ctx, p, pool, twapWindowS)
		if e != nil {
			return NewError("pool_twap_unavailable", "The pool's 10-minute average price is unavailable, so the liquidity amounts cannot be bounded.")
		}
		if lpPriceUnstable(slot.Tick, mean) {
			return NewError("pool_price_unstable", "The pool price is far from its 10-minute average. Try again later.")
		}
		lo, e := price.SqrtRatioAtTick(act.Lower)
		if e != nil {
			return e
		}
		hi, e := price.SqrtRatioAtTick(act.Upper)
		if e != nil || hi.Cmp(lo) <= 0 {
			return NewError("invalid_range", "Enter a valid, ordered price range.")
		}
		if r.Action == "decrease" {
			pct, e := decimalToBase(r.Percent, 4)
			if e != nil || pct.Sign() <= 0 || pct.Cmp(big.NewInt(1_000_000)) > 0 {
				return NewError("invalid_amount", "Enter a percentage greater than zero and no more than 100%.")
			}
			act.Liquidity = new(big.Int).Mul(existing, pct)
			act.Liquidity.Div(act.Liquidity, big.NewInt(1_000_000))
			if act.Liquidity.Sign() == 0 {
				return NewError("invalid_amount", "The requested removal rounds to zero liquidity.")
			}
		} else if oneSide != "" {
			// One amount, of oneSide: the other comes from the range and the pool price.
			given, side := act.Amount0, 0
			if oneSide == "WETH" {
				given, side = act.Amount1, 1
			}
			liquidity, ok := lpOneSide(side, given, lo, hi, slot.SqrtPriceX96)
			if !ok {
				other := map[bool]string{true: "USDC", false: "WETH"}[oneSide == "WETH"]
				return turn.RecoverableError{Code: "range_needs_other_asset", Data: map[string]string{"asset": other, "why": "at the pool price this range takes only " + other}}
			}
			act.Liquidity = liquidity
			if act.Liquidity.Sign() == 0 || act.Liquidity.BitLen() > 128 {
				return NewError("invalid_amount", "The token amounts do not fund a position at this price and range.")
			}
			act.Amount0, act.Amount1 = lpAmounts(act.Liquidity, lo, hi, slot.SqrtPriceX96)
		} else {
			act.Liquidity = lpLiquidity(act.Amount0, act.Amount1, lo, hi, slot.SqrtPriceX96)
			if act.Liquidity.Sign() == 0 || act.Liquidity.BitLen() > 128 {
				return NewError("invalid_amount", "The token amounts do not fund a position at this price and range.")
			}
		}
		desired0, desired1 := lpAmounts(act.Liquidity, lo, hi, slot.SqrtPriceX96)
		act.Min0, act.Min1 = lpSlippageMin(desired0), lpSlippageMin(desired1)
		if act.Amount1 != nil && act.Amount1.Sign() > 0 {
			balance, err := lpRead(ctx, p, pool.Token1, 1, "balanceOf(address)", gmxAddrWord(owner))
			if err != nil {
				return err
			}
			wrapped = new(big.Int).Sub(act.Amount1, new(big.Int).SetBytes(balance))
		}
		return nil
	})
	if err != nil {
		if apiErr, ok := err.(*APIError); ok {
			return lpPlan{}, apiErr
		}
		return lpPlan{}, mapChainAPIError(err)
	}
	act.Deadline = head.TimeUnix + 540
	data, err := lp.Build(owner, pool, act)
	if err != nil {
		return lpPlan{}, NewError("invalid_liquidity", "The position amounts or price range do not produce a valid reviewed call.")
	}
	return lpPlan{act: act, pool: pool, data: data, wrapped: wrapped, head: head, tokenID: r.TokenID, positions: positions}, nil
}

// lpOneSide returns the liquidity that amount of token0 (side 0) or token1 (side 1) funds
// at sqrt over the range, and false when the range takes only the other token at sqrt.
func lpOneSide(side int, amount, lo, hi, sqrt *big.Int) (*big.Int, bool) {
	plenty := new(big.Int).Lsh(big.NewInt(1), 200) // the other side never limits
	if side == 0 {
		if sqrt.Cmp(hi) >= 0 {
			return nil, false
		}
		return lpLiquidity(amount, plenty, lo, hi, sqrt), true
	}
	if sqrt.Cmp(lo) <= 0 {
		return nil, false
	}
	return lpLiquidity(plenty, amount, lo, hi, sqrt), true
}

func lpPriceRange(lower, upper string, fee uint32) (int32, int32, error) {
	spacing := map[uint32]int32{100: 1, 500: 10, 3000: 60, 10000: 200}[fee]
	l, le := parsePriceRatio(lower)
	h, he := parsePriceRatio(upper)
	if le != nil || he != nil || spacing == 0 || l.Cmp(h) >= 0 {
		return 0, 0, NewError("invalid_range", "Enter a lower price and a higher upper price.")
	}
	tick := func(p *big.Rat) (int32, error) {
		raw, e := lpPair().Raw(p)
		if e != nil {
			return 0, e
		}
		sqrt, e := price.SqrtFromRaw(raw, false)
		if e != nil {
			return 0, e
		}
		return price.TickAtSqrtRatio(sqrt)
	}
	// The human WETH price is inverse to the pool's token1/token0 ratio.
	lo, e := tick(h)
	if e != nil {
		return 0, 0, NewError("invalid_range", "The upper price is outside the supported range.")
	}
	hi, e := tick(l)
	if e != nil {
		return 0, 0, NewError("invalid_range", "The lower price is outside the supported range.")
	}
	lo, hi = lo/spacing*spacing, hi/spacing*spacing
	if lo >= hi {
		return 0, 0, NewError("invalid_range", "The range must span at least one pool tick spacing.")
	}
	return lo, hi, nil
}

func lpLiquidity(a0, a1, lo, hi, sqrt *big.Int) *big.Int {
	q96 := new(big.Int).Lsh(big.NewInt(1), 96)
	liq0 := func(l, h *big.Int) *big.Int {
		p := new(big.Int).Mul(l, h)
		p.Div(p, q96).Mul(p, a0)
		return p.Div(p, new(big.Int).Sub(h, l))
	}
	liq1 := func(l, h *big.Int) *big.Int {
		return new(big.Int).Div(new(big.Int).Mul(a1, q96), new(big.Int).Sub(h, l))
	}
	if sqrt.Cmp(lo) <= 0 {
		return liq0(lo, hi)
	}
	if sqrt.Cmp(hi) >= 0 {
		return liq1(lo, hi)
	}
	l0, l1 := liq0(sqrt, hi), liq1(lo, sqrt)
	if l0.Cmp(l1) < 0 {
		return l0
	}
	return l1
}

// lpTwapMaxTicks bounds how far slot0 may sit from the pool's 600-second mean
// tick before a liquidity action is refused. 100 ticks is about a 1% price move,
// the same tolerance as the amount minimums.
const lpTwapMaxTicks = 100

// lpPriceUnstable reports whether the spot tick is too far from the mean tick.
func lpPriceUnstable(slotTick, meanTick int32) bool {
	d := int64(slotTick) - int64(meanTick)
	if d < 0 {
		d = -d
	}
	return d > lpTwapMaxTicks
}

// lpSlippageMin is 99% of an expected amount, rounded up, so the minimum is
// never looser than 1%. Zero stays zero for a one-sided range.
func lpSlippageMin(x *big.Int) *big.Int {
	if x.Sign() == 0 {
		return new(big.Int)
	}
	if v := price.FloorBps(x, 100); v != nil {
		return v
	}
	return new(big.Int)
}

var lpZero = regexp.MustCompile(`^0+(?:\.0+)?$`)

func lpDecimal(text string, decimals uint8) (*big.Int, error) {
	if lpZero.MatchString(text) {
		return new(big.Int), nil
	}
	return decimalToBase(text, decimals)
}

func lpReviewDetail(wrapped *big.Int) string {
	detail := "This action uses the pinned Uniswap V3 position manager on Ethereum Sepolia. Deposits use WETH and USDC with exact token approvals."
	if wrapped != nil && wrapped.Sign() > 0 {
		detail += " The atomic wallet batch wraps " + formatBaseString(wrapped.String(), 18) + " ETH to WETH first."
	}
	return detail
}
