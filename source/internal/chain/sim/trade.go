package sim

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"time"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"

	"github.com/ethereum/go-ethereum/common/hexutil"
)

// Trade simulation (DA-84).
//
// A trade fill (an optional exact approval, then one router call) is
// simulated with eth_simulateV1 on the chain's own RPC at the pinned block,
// with no local Anvil node. The result is RPC-trusted and carries the
// RPC_TRUSTED_SIMULATION warning.
//
// Native ETH after the fill is read through a state-override probe: a tiny
// contract placed at an unused address that returns BALANCE(address). That
// keeps traceTransfers off (see RPCV1Simulator) and still catches an account
// whose code forwards received ETH elsewhere.

// TradeCall is one transaction of a fill, sent by the trader.
type TradeCall struct {
	To    core.Address
	Value *big.Int
	Data  []byte
}

// TradeRequest describes one fill to simulate.
type TradeRequest struct {
	ChainID  core.ChainID
	Head     read.Head // pinned, header-verified block; the fill runs on top of it
	From     core.Address
	Calls    []TradeCall
	Registry registry.Registry
	// TokenIn and TokenOut are ERC-20 addresses; zero means native ETH.
	TokenIn  core.Address
	TokenOut core.Address
	// Spender is the router; for an ERC-20 input its allowance must end at zero, or at
	// AllowanceLeft when the fill spends a standing allowance (DA-104).
	Spender       core.Address
	AllowanceLeft *big.Int
	AmountIn      *big.Int
	MinOut        *big.Int
}

// TradeResult is a checked trade simulation.
type TradeResult struct {
	Mode        Mode
	BlockNumber uint64
	AmountIn    *big.Int // what left the trader
	AmountOut   *big.Int // what arrived
	GasUsed     []uint64 // per call
	Fees        FeeQuote // for the whole fill: GasLimit is the sum over calls
	Warnings    []Warning
	Differences []Difference
}

// balanceProbe is an unused address for the BALANCE probe override.
var balanceProbe = core.Address{0: 0xba, 1: 0x1a, 2: 0x9c, 19: 0x01}

// balanceProbeCode: CALLDATALOAD(0) BALANCE, MSTORE at 0, RETURN 32 bytes.
var balanceProbeCode = []byte{0x60, 0x00, 0x35, 0x31, 0x60, 0x00, 0x52, 0x60, 0x20, 0x60, 0x00, 0xf3}

const tradeProbeGas uint64 = 100_000

// tradeSimAttempts bounds retries when the RPC is unavailable, for example a
// load-balanced backend that has not yet seen the pinned block.
const tradeSimAttempts = 3

// SimulateTrade runs req through eth_simulateV1 on caller and checks its
// effects. It retries only ErrUnavailable; a revert or an effect difference is final.
func SimulateTrade(ctx context.Context, caller read.Caller, req TradeRequest) (TradeResult, error) {
	if err := validateTradeRequest(req); err != nil {
		return TradeResult{}, err
	}
	var res TradeResult
	var err error
	for attempt := 1; attempt <= tradeSimAttempts; attempt++ {
		res, err = simulateTradeOnce(ctx, caller, req)
		if err == nil || !errors.Is(err, ErrUnavailable) || attempt == tradeSimAttempts {
			return res, err
		}
		select {
		case <-ctx.Done():
			return res, ctx.Err()
		case <-time.After(time.Duration(attempt) * time.Second):
		}
	}
	return res, err
}

func simulateTradeOnce(ctx context.Context, caller read.Caller, req TradeRequest) (TradeResult, error) {
	runCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := checkSource(runCtx, caller, req.ChainID, req.Head); err != nil {
		return TradeResult{}, err
	}
	blockHex := hexutil.EncodeUint64(req.Head.Number)
	tokens := tradeTokens(req)

	// Before: native ETH, every registry token, and the router allowance.
	ethBefore, err := callBig(runCtx, caller, "eth_getBalance", req.From.LowerHex(), blockHex)
	if err != nil {
		return TradeResult{}, fmt.Errorf("%w: balance before: %w", ErrUnavailable, err)
	}
	tokBefore := map[core.Address]*big.Int{}
	for _, t := range tokens {
		v, err := ethCallBig(runCtx, caller, t, encodeBalanceOf(req.From), blockHex)
		if err != nil {
			return TradeResult{}, fmt.Errorf("%w: token balance before: %w", ErrUnavailable, err)
		}
		tokBefore[t] = v
	}

	// Simulated block: the fill's calls, then the reads.
	var calls []map[string]any
	for _, c := range req.Calls {
		v := c.Value
		if v == nil {
			v = new(big.Int)
		}
		calls = append(calls, map[string]any{
			"from": req.From.LowerHex(), "to": c.To.LowerHex(),
			"value": hexutil.EncodeBig(v), "data": hexutil.Encode(c.Data),
		})
	}
	read := func(to core.Address, data []byte) {
		calls = append(calls, map[string]any{"from": req.From.LowerHex(), "to": to.LowerHex(), "data": hexutil.Encode(data), "gas": hexutil.Uint64(tradeProbeGas)})
	}
	read(balanceProbe, addressWord(req.From))
	for _, t := range tokens {
		read(t, encodeBalanceOf(req.From))
	}
	if !req.TokenIn.IsZero() {
		read(req.TokenIn, encodeAllowance(req.From, req.Spender))
	}
	payload := map[string]any{
		"blockStateCalls": []map[string]any{{
			"calls":          calls,
			"stateOverrides": map[string]any{balanceProbe.LowerHex(): map[string]any{"code": hexutil.Encode(balanceProbeCode)}},
		}},
		"validation":     false,
		"traceTransfers": false,
	}
	raw, err := caller.Call(runCtx, "eth_simulateV1", payload, blockHex)
	if err != nil {
		return TradeResult{}, fmt.Errorf("%w: eth_simulateV1: %w", ErrUnavailable, err)
	}
	var blocks []simV1BlockResult
	if err := json.Unmarshal(raw, &blocks); err != nil || len(blocks) != 1 || len(blocks[0].Calls) != len(calls) {
		return TradeResult{}, fmt.Errorf("%w: malformed eth_simulateV1 response", ErrUnavailable)
	}
	res := blocks[0].Calls
	out := TradeResult{Mode: ModeRPCSimulateV1, BlockNumber: req.Head.Number, Warnings: rpcTrustedWarnings()}
	var gasTotal uint64
	for i := range req.Calls {
		if uint64(res[i].Status) != 1 {
			return out, fmt.Errorf("%w: call %d of the fill reverted", ErrReverted, i+1)
		}
		out.GasUsed = append(out.GasUsed, uint64(res[i].GasUsed))
		gasTotal += uint64(res[i].GasUsed)
	}
	word := func(i int) (*big.Int, error) {
		if uint64(res[i].Status) != 1 || len(res[i].ReturnData) != 32 {
			return nil, fmt.Errorf("%w: read %d failed", ErrUnavailable, i)
		}
		return new(big.Int).SetBytes(res[i].ReturnData), nil
	}
	i := len(req.Calls)
	ethAfter, err := word(i)
	if err != nil {
		return out, err
	}
	i++
	tokAfter := map[core.Address]*big.Int{}
	for _, t := range tokens {
		if tokAfter[t], err = word(i); err != nil {
			return out, err
		}
		i++
	}
	var allowanceAfter *big.Int
	if !req.TokenIn.IsZero() {
		if allowanceAfter, err = word(i); err != nil {
			return out, err
		}
	}

	out.AmountIn, out.AmountOut, out.Differences = checkTrade(req, ethBefore, ethAfter, tokBefore, tokAfter, allowanceAfter)

	baseFee := req.Head.BaseFeeWei.BigInt()
	prio, err := callBig(runCtx, caller, "eth_maxPriorityFeePerGas")
	if err != nil {
		prio = big.NewInt(1_000_000_000)
	}
	if out.Fees, err = quoteFees(baseFee, prio, gasTotal); err != nil {
		return out, err
	}
	if len(out.Differences) > 0 {
		return out, fmt.Errorf("%w: %d unexpected effect(s)", ErrEffects, len(out.Differences))
	}
	need := new(big.Int).Set(out.Fees.MaxTotalFeeWei)
	if req.TokenIn.IsZero() {
		need.Add(need, req.AmountIn)
	}
	if ethBefore.Cmp(need) < 0 {
		return out, ErrGasFunds
	}
	return out, nil
}

// checkTrade compares before and after balances with the fill's promise.
// With validation off, simulated gas costs nothing, so ETH deltas are exact.
func checkTrade(req TradeRequest, ethBefore, ethAfter *big.Int, tokBefore, tokAfter map[core.Address]*big.Int, allowanceAfter *big.Int) (amountIn, amountOut *big.Int, diffs []Difference) {
	differ := func(k DifferenceKind, f string, a ...any) {
		diffs = append(diffs, Difference{Kind: k, Text: fmt.Sprintf(f, a...)})
	}
	delta := func(t core.Address) *big.Int {
		if t.IsZero() {
			return new(big.Int).Sub(ethAfter, ethBefore)
		}
		return new(big.Int).Sub(tokAfter[t], tokBefore[t])
	}
	spent := new(big.Int).Neg(delta(req.TokenIn))
	got := delta(req.TokenOut)
	if spent.Cmp(req.AmountIn) != 0 {
		differ(KindSenderAsset, "asset in changed by %s, want exactly %s", spent, req.AmountIn)
	}
	if got.Cmp(req.MinOut) < 0 {
		differ(KindRecipient, "asset out arrived %s, below the minimum %s", got, req.MinOut)
	}
	for t, before := range tokBefore {
		if t == req.TokenIn || t == req.TokenOut {
			continue
		}
		if tokAfter[t].Cmp(before) != 0 {
			differ(KindSenderTokens, "token %s changed from %s to %s", t.Checksum(), before, tokAfter[t])
		}
	}
	if !req.TokenIn.IsZero() && !req.TokenOut.IsZero() && ethAfter.Cmp(ethBefore) != 0 {
		differ(KindSenderETH, "ETH changed in a token-to-token fill")
	}
	wantLeft := new(big.Int)
	if req.AllowanceLeft != nil {
		wantLeft = req.AllowanceLeft
	}
	if allowanceAfter != nil && allowanceAfter.Cmp(wantLeft) != 0 {
		differ(KindSenderTokens, "router allowance after the fill is %s, want %s", allowanceAfter, wantLeft)
	}
	return spent, got, diffs
}

func validateTradeRequest(req TradeRequest) error {
	if err := req.ChainID.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	if req.Registry.ChainID != req.ChainID || req.From.IsZero() || req.Spender.IsZero() || req.TokenIn == req.TokenOut {
		return fmt.Errorf("%w: trade parties", ErrInvalidRequest)
	}
	if len(req.Calls) == 0 || len(req.Calls) > 2 {
		return fmt.Errorf("%w: a fill has one or two calls", ErrInvalidRequest)
	}
	if req.AmountIn == nil || req.AmountIn.Sign() <= 0 || req.MinOut == nil || req.MinOut.Sign() <= 0 {
		return fmt.Errorf("%w: amounts", ErrInvalidRequest)
	}
	if req.Head.Number == 0 {
		return fmt.Errorf("%w: pinned head", ErrInvalidRequest)
	}
	return nil
}

// tradeTokens is every registry ERC-20 plus the fill's ERC-20 sides.
func tradeTokens(req TradeRequest) []core.Address {
	seen := map[core.Address]bool{}
	var out []core.Address
	add := func(t core.Address) {
		if !t.IsZero() && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	for _, t := range req.Registry.Tokens() {
		add(t.Address)
	}
	add(req.TokenIn)
	add(req.TokenOut)
	return out
}

func callBig(ctx context.Context, c read.Caller, method string, args ...any) (*big.Int, error) {
	raw, err := c.Call(ctx, method, args...)
	if err != nil {
		return nil, err
	}
	var h hexutil.Big
	if err := json.Unmarshal(raw, &h); err != nil {
		return nil, errors.New("malformed quantity")
	}
	return h.ToInt(), nil
}

func ethCallBig(ctx context.Context, c read.Caller, to core.Address, data []byte, blockHex string) (*big.Int, error) {
	raw, err := c.Call(ctx, "eth_call", map[string]any{"to": to.LowerHex(), "data": hexutil.Encode(data)}, blockHex)
	if err != nil {
		return nil, err
	}
	var b hexutil.Bytes
	if err := json.Unmarshal(raw, &b); err != nil || len(b) != 32 {
		return nil, errors.New("malformed eth_call result")
	}
	return new(big.Int).SetBytes(b), nil
}

func addressWord(a core.Address) []byte {
	w := make([]byte, 32)
	copy(w[12:], a[:])
	return w
}

// encodeAllowance builds allowance(owner, spender) calldata.
