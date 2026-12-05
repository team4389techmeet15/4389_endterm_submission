package sim

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/lending"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
)

// SimulateLending reads balances on either side of the action inside the same
// simulated block so interest accrual between blocks cannot look like a deposit.
func SimulateLending(ctx context.Context, c read.Caller, h read.Head, reg registry.Registry, market lending.Market, owner core.Address, action string, amount core.Units) (TradeResult, error) {
	var result TradeResult
	if reg.ChainID != core.Sepolia {
		return result, fmt.Errorf("%w: lending requires Ethereum Sepolia", ErrInvalidRequest)
	}
	target, data, err := lending.Build(market, action, owner, amount)
	if err != nil {
		return result, err
	}
	if err = checkSource(ctx, c, reg.ChainID, h); err != nil {
		return result, err
	}
	type call struct {
		From string `json:"from"`
		To   string `json:"to"`
		Data string `json:"data"`
	}
	makeCall := func(to core.Address, d []byte) call { return call{owner.LowerHex(), to.LowerHex(), hexutil.Encode(d)} }
	probes := []call{makeCall(market.Underlying, encodeBalanceOf(owner)), makeCall(market.Receipt, append([]byte{0x1d, 0xa2, 0x4f, 0x3e}, addressWord(owner)...)), makeCall(market.Underlying, encodeAllowance(owner, market.Pool)), makeCall(balanceProbe, addressWord(owner)), makeCall(market.Pool, append([]byte{0xd1, 0x5e, 0x00, 0x53}, addressWord(market.Underlying)...))}
	for _, t := range reg.Tokens() {
		if t.Address != market.Underlying && t.Address != market.Receipt && !t.Address.IsZero() {
			probes = append(probes, makeCall(t.Address, encodeBalanceOf(owner)))
		}
	}
	calls := append([]call{}, probes...)
	calls = append(calls, makeCall(target, data))
	calls = append(calls, probes...)
	payload := map[string]any{"blockStateCalls": []any{map[string]any{"calls": calls, "stateOverrides": map[string]any{balanceProbe.LowerHex(): map[string]string{"code": hexutil.Encode(balanceProbeCode)}}}}, "validation": false}
	raw, err := c.Call(ctx, "eth_simulateV1", payload, hexutil.EncodeUint64(h.Number))
	if err != nil {
		return result, fmt.Errorf("%w: lending simulation: %v", ErrUnavailable, err)
	}
	var blocks []simV1BlockResult
	if json.Unmarshal(raw, &blocks) != nil || len(blocks) != 1 || len(blocks[0].Calls) != len(calls) {
		return result, ErrUnavailable
	}
	n := len(probes)
	responses := blocks[0].Calls
	for i, r := range responses {
		if i == n && action == "supply" && new(big.Int).SetBytes(responses[2].ReturnData).Cmp(amount.BigInt()) != 0 {
			return result, fmt.Errorf("%w: approve the exact supply amount first", ErrEffects)
		}
		if r.Status != 1 {
			return result, ErrReverted
		}
		if i != n && len(r.ReturnData) != 32 {
			return result, ErrUnavailable
		}
	}
	value := amount.BigInt()
	before := func(i int) *big.Int { return new(big.Int).SetBytes(responses[i].ReturnData) }
	after := func(i int) *big.Int { return before(i + n + 1) }
	// Aave V3 stores aToken units as amount divided by the liquidity index,
	// with half-up rounding in ray precision.
	index := before(4)
	if index.Sign() == 0 {
		return result, ErrUnavailable
	}
	scaled := new(big.Int).Mul(value, new(big.Int).Exp(big.NewInt(10), big.NewInt(27), nil))
	scaled.Add(scaled, new(big.Int).Rsh(new(big.Int).Set(index), 1)).Div(scaled, index)
	expected := []*big.Int{before(0), before(1), before(2)}
	switch action {
	case "approve":
		expected[2].Set(value)
	case "supply":
		expected[0].Sub(expected[0], value)
		expected[1].Add(expected[1], scaled)
		expected[2].SetUint64(0)
	case "withdraw":
		expected[0].Add(expected[0], value)
		expected[1].Sub(expected[1], scaled)
	}
	logs := make([]*types.Log, 0, len(responses[n].Logs))
	for i := range responses[n].Logs {
		logs = append(logs, &responses[n].Logs[i])
	}
	if !lending.MatchesEvent(logs, market, owner, action, amount) {
		return result, fmt.Errorf("%w: missing lending event", ErrEffects)
	}
	for i := range probes {
		want := before(i)
		if i < len(expected) {
			want = expected[i]
		}
		if after(i).Cmp(want) != 0 {
			return result, fmt.Errorf("%w: probe %d returned %s, expected %s", ErrEffects, i, after(i), want)
		}
	}
	priority, err := callBig(ctx, c, "eth_maxPriorityFeePerGas")
	if err != nil {
		return result, ErrUnavailable
	}
	fees, err := quoteFees(h.BaseFeeWei.BigInt(), priority, uint64(responses[n].GasUsed))
	if err != nil {
		return result, err
	}
	if before(3).Cmp(fees.MaxTotalFeeWei) < 0 {
		return result, ErrGasFunds
	}
	result.Fees = fees
	result.BlockNumber = h.Number
	result.Warnings = rpcTrustedWarnings()
	return result, checkSource(ctx, c, reg.ChainID, h)
}
