package sim

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/core"
	"accesslayer/internal/staking"

	"github.com/ethereum/go-ethereum/common/hexutil"
)

// SimulateStaking runs one Lido action (DA-86) through eth_simulateV1
// on the Sepolia RPC at the pinned block and checks its effects. Balances are
// probed inside the simulated block on both sides of the call, and Lido's own
// conversion results are read in the same block, so the expected amounts are
// exact.
//
//	submit:  ETH -amount exactly; shares +getSharesByPooledEth(amount) exactly;
//	         stETH +amount within 2 wei; wstETH and allowance unchanged.
//	approve: allowance becomes amount; balances unchanged.
//	wrap:    allowance must equal amount before; stETH -amount within 2 wei;
//	         wstETH +getWstETHByStETH(amount) exactly; allowance ends at zero.
//	unwrap:  wstETH -amount exactly; shares +amount within 2 (never above);
//	         stETH +getStETHByWstETH(amount) within 2 wei.
//
// With validation off the simulated gas price is zero, so ETH deltas are exact.
func SimulateStaking(ctx context.Context, c read.Caller, h read.Head, chain core.ChainID, owner core.Address, action string, amount core.Units) (TradeResult, error) {
	return simulateStaking(ctx, c, h, chain, owner, action, amount, false)
}

// SimulateApproveAndWrap simulates the atomic batch stETH.approve(wstETH, amount) then
// wstETH.wrap(amount) in one block. It checks the wrap as SimulateStaking does, except that
// the allowance before the batch may be anything, and it requires the approval event.
func SimulateApproveAndWrap(ctx context.Context, c read.Caller, h read.Head, chain core.ChainID, owner core.Address, amount core.Units) (TradeResult, error) {
	return simulateStaking(ctx, c, h, chain, owner, staking.ActionWrap, amount, true)
}

func simulateStaking(ctx context.Context, c read.Caller, h read.Head, chain core.ChainID, owner core.Address, action string, amount core.Units, approveFirst bool) (TradeResult, error) {
	var result TradeResult
	l, err := staking.Sepolia(chain)
	if err != nil {
		return result, fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	call, err := staking.Build(chain, action, owner, amount)
	if err != nil {
		return result, fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	if err := checkSource(ctx, c, chain, h); err != nil {
		return result, err
	}
	type simCall struct {
		From  string `json:"from"`
		To    string `json:"to"`
		Data  string `json:"data"`
		Value string `json:"value,omitempty"`
		Gas   string `json:"gas,omitempty"`
	}
	probe := func(to core.Address, sel []byte, args ...[]byte) simCall {
		d := append([]byte{}, sel...)
		for _, a := range args {
			d = append(d, a...)
		}
		return simCall{From: owner.LowerHex(), To: to.LowerHex(), Data: hexutil.Encode(d), Gas: hexutil.EncodeUint64(tradeProbeGas)}
	}
	n := amount.BigInt()
	amountWord := n.FillBytes(make([]byte, 32))
	// Probes in a fixed order: 0 ETH, 1 stETH, 2 shares, 3 wstETH, 4 allowance(owner, wstETH).
	probes := []simCall{
		probe(balanceProbe, nil, addressWord(owner)),
		probe(l.StETH, []byte{0x70, 0xa0, 0x82, 0x31}, addressWord(owner)),
		probe(l.StETH, staking.SelSharesOf, addressWord(owner)),
		probe(l.WstETH, []byte{0x70, 0xa0, 0x82, 0x31}, addressWord(owner)),
		probe(l.StETH, []byte{0xdd, 0x62, 0xed, 0x3e}, addressWord(owner), addressWord(l.WstETH)),
	}
	// Lido's conversion for this amount, read in the same block before the action.
	var conversion simCall
	switch action {
	case staking.ActionStake:
		conversion = probe(l.StETH, staking.SelGetSharesByPooledEth, amountWord)
	case staking.ActionWrap:
		conversion = probe(l.WstETH, staking.SelGetWstETHByStETH, amountWord)
	default:
		conversion = probe(l.WstETH, staking.SelGetStETHByWstETH, amountWord)
	}
	value := ""
	if call.Value.Sign() > 0 {
		value = hexutil.EncodeBig(call.Value)
	}
	calls := append([]simCall{}, probes...)
	calls = append(calls, conversion)
	if approveFirst {
		approve, err := staking.Build(chain, staking.ActionApprove, owner, amount)
		if err != nil {
			return result, fmt.Errorf("%w: %w", ErrInvalidRequest, err)
		}
		calls = append(calls, simCall{From: owner.LowerHex(), To: approve.To.LowerHex(), Data: hexutil.Encode(approve.Data)})
	}
	calls = append(calls, simCall{From: owner.LowerHex(), To: call.To.LowerHex(), Data: hexutil.Encode(call.Data), Value: value})
	calls = append(calls, probes...)
	payload := map[string]any{
		"blockStateCalls": []any{map[string]any{
			"calls":          calls,
			"stateOverrides": map[string]any{balanceProbe.LowerHex(): map[string]string{"code": hexutil.Encode(balanceProbeCode)}},
		}},
		"validation":     false,
		"traceTransfers": false,
	}
	raw, err := c.Call(ctx, "eth_simulateV1", payload, hexutil.EncodeUint64(h.Number))
	if err != nil {
		return result, fmt.Errorf("%w: staking simulation: %v", ErrUnavailable, err)
	}
	var blocks []simV1BlockResult
	if json.Unmarshal(raw, &blocks) != nil || len(blocks) != 1 || len(blocks[0].Calls) != len(calls) {
		return result, fmt.Errorf("%w: malformed staking simulation", ErrUnavailable)
	}
	res := blocks[0].Calls
	np := len(probes)
	conv, act := np, np+1
	approveAt := -1
	if approveFirst {
		approveAt, act = np+1, np+2
	}
	for i, r := range res {
		if r.Status != 1 {
			if i == act || i == approveAt {
				return result, fmt.Errorf("%w: the staking call reverted", ErrReverted)
			}
			return result, fmt.Errorf("%w: read %d failed", ErrUnavailable, i)
		}
		if i != act && i != approveAt && len(r.ReturnData) != 32 {
			return result, fmt.Errorf("%w: read %d returned %d bytes", ErrUnavailable, i, len(r.ReturnData))
		}
	}
	word := func(i int) *big.Int { return new(big.Int).SetBytes(res[i].ReturnData) }
	before := func(k int) *big.Int { return word(k) }
	after := func(k int) *big.Int { return word(act + 1 + k) }
	delta := func(k int) *big.Int { return new(big.Int).Sub(after(k), before(k)) }
	expected := word(conv)

	var diffs []Difference
	differ := func(k DifferenceKind, f string, a ...any) {
		diffs = append(diffs, Difference{Kind: k, Text: fmt.Sprintf(f, a...)})
	}
	within := func(got, want *big.Int, tol int64) bool {
		d := new(big.Int).Sub(got, want)
		return d.CmpAbs(big.NewInt(tol)) <= 0
	}
	neg := func(x *big.Int) *big.Int { return new(big.Int).Neg(x) }
	same := func(k int, name string) {
		if delta(k).Sign() != 0 {
			differ(KindSenderTokens, "%s changed by %s", name, delta(k))
		}
	}
	switch action {
	case staking.ActionStake:
		if delta(0).Cmp(neg(n)) != 0 {
			differ(KindSenderETH, "ETH changed by %s, want -%s", delta(0), n)
		}
		if delta(2).Cmp(expected) != 0 {
			differ(KindRecipient, "shares rose by %s, want %s", delta(2), expected)
		}
		if !within(delta(1), n, 2) || delta(1).Cmp(n) > 0 {
			differ(KindRecipient, "stETH rose by %s, want %s within 2 wei", delta(1), n)
		}
		same(3, "wstETH")
		same(4, "allowance")
		result.AmountIn, result.AmountOut = new(big.Int).Set(n), delta(1)
	case staking.ActionApprove:
		if after(4).Cmp(n) != 0 {
			differ(KindSenderTokens, "allowance is %s, want %s", after(4), n)
		}
		same(0, "ETH")
		same(1, "stETH")
		same(3, "wstETH")
		result.AmountIn, result.AmountOut = new(big.Int), new(big.Int)
	case staking.ActionWrap:
		if !approveFirst && before(4).Cmp(n) != 0 {
			return result, fmt.Errorf("%w: approve exactly the wrap amount first (allowance %s, amount %s)", ErrEffects, before(4), n)
		}
		if !within(delta(1), neg(n), 2) {
			differ(KindSenderAsset, "stETH changed by %s, want -%s within 2 wei", delta(1), n)
		}
		if delta(3).Cmp(expected) != 0 {
			differ(KindRecipient, "wstETH rose by %s, want %s", delta(3), expected)
		}
		if after(4).Sign() != 0 {
			differ(KindSenderTokens, "allowance after wrap is %s, want 0", after(4))
		}
		same(0, "ETH")
		result.AmountIn, result.AmountOut = new(big.Int).Set(n), delta(3)
	case staking.ActionUnwrap:
		if delta(3).Cmp(neg(n)) != 0 {
			differ(KindSenderAsset, "wstETH changed by %s, want -%s", delta(3), n)
		}
		// unwrap converts wstETH to stETH and transfers it, which converts back to
		// shares rounding down: shares may land up to 2 below the amount, never above.
		if !within(delta(2), n, 2) || delta(2).Cmp(n) > 0 {
			differ(KindRecipient, "shares rose by %s, want %s within 2", delta(2), n)
		}
		if !within(delta(1), expected, 2) {
			differ(KindRecipient, "stETH rose by %s, want %s within 2 wei", delta(1), expected)
		}
		same(0, "ETH")
		same(4, "allowance")
		result.AmountIn, result.AmountOut = new(big.Int).Set(n), delta(1)
	}
	result.Differences = diffs
	result.Mode, result.BlockNumber, result.Warnings = ModeRPCSimulateV1, h.Number, rpcTrustedWarnings()
	result.GasUsed = []uint64{uint64(res[act].GasUsed)}
	gas := uint64(res[act].GasUsed)
	if approveFirst {
		result.GasUsed = []uint64{uint64(res[approveAt].GasUsed), gas}
		gas += uint64(res[approveAt].GasUsed)
	}
	prio, err := callBig(ctx, c, "eth_maxPriorityFeePerGas")
	if err != nil {
		prio = big.NewInt(1_000_000_000)
	}
	if result.Fees, err = quoteFees(h.BaseFeeWei.BigInt(), prio, gas); err != nil {
		return result, err
	}
	if len(diffs) > 0 {
		return result, fmt.Errorf("%w: %d unexpected effect(s)", ErrEffects, len(diffs))
	}
	need := new(big.Int).Set(result.Fees.MaxTotalFeeWei)
	if action == staking.ActionStake {
		need.Add(need, n)
	}
	if before(0).Cmp(need) < 0 {
		return result, ErrGasFunds
	}
	// Confirm the receipt event shape against what the receipt check expects.
	var logs []staking.Log
	emitted := res[act].Logs
	if approveFirst {
		emitted = append(append(emitted[:0:0], res[approveAt].Logs...), emitted...)
	}
	for _, g := range emitted {
		var addr core.Address
		copy(addr[:], g.Address[:])
		var topics [][32]byte
		for _, t := range g.Topics {
			topics = append(topics, [32]byte(t))
		}
		logs = append(logs, staking.Log{Address: addr, Topics: topics, Data: g.Data})
	}
	if !staking.MatchesReceipt(l, action, owner, amount, logs) ||
		(approveFirst && !staking.MatchesReceipt(l, staking.ActionApprove, owner, amount, logs)) {
		return result, fmt.Errorf("%w: the simulated call did not emit the expected event", ErrEffects)
	}
	return result, checkSource(ctx, c, chain, h)
}
