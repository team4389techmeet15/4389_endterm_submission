package sim

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"time"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/preflight"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/core"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
)

// Call sequences over eth_simulateV1 (Proposal, docs/design/mobile.md, section 4). A phone
// cannot run Anvil, so the RPCV1 backend also runs the call sequences of call drafts. Every
// result carries ModeRPCSimulateV1 and the RPC_TRUSTED_SIMULATION warning: the provider
// executed the calls, and it sees them before the user signs.
//
// One round sends two eth_simulateV1 requests over the same simulated blocks: block 0 holds
// nothing, and block i holds batch i.
//
//   - The checked run has validation on, with each call's nonce, gas limit and fees, so the
//     calls pass the node's own checks as transactions. It gives the status, gas used and
//     logs of every call.
//   - The read run has validation off and a gas price of zero, so no gas is paid and every
//     native balance change is moved value only, as CallsResult wants. Its calls run with
//     the gas cap, which gives the gas each call used and so its fee quote. After each block
//     it reads the balances, allowances and views, and, unless EIP-7708 logs exist
//     (Amsterdam), traceTransfers reports every value transfer as a log.
//
// Native balances and the sender's code hash are read by a tiny reader contract that the
// read run places by state override at an address nothing uses: it returns BALANCE or
// EXTCODEHASH of the address in its calldata. When Next returns another batch, the next
// round simulates every batch from the pinned block again.

var (
	// balanceReaderCode returns BALANCE(calldataload(0)): PUSH1 0, CALLDATALOAD, BALANCE,
	// PUSH1 0, MSTORE, PUSH1 32, PUSH1 0, RETURN.
	balanceReaderCode = []byte{0x60, 0x00, 0x35, 0x31, 0x60, 0x00, 0x52, 0x60, 0x20, 0x60, 0x00, 0xf3}
	// codeHashReaderCode returns EXTCODEHASH(calldataload(0)) the same way.
	codeHashReaderCode = []byte{0x60, 0x00, 0x35, 0x3f, 0x60, 0x00, 0x52, 0x60, 0x20, 0x60, 0x00, 0xf3}
	balanceReader      = core.Address(common.HexToAddress("0x00000000000000000000000000000000a1ba1a1c"))
	codeHashReader     = core.Address(common.HexToAddress("0x00000000000000000000000000000000a1c0de1c"))
	// traceTransferEmitter is the synthetic emitter of traceTransfers logs.
	traceTransferEmitter = common.HexToAddress("0xEeeeeEeeeEeEeeEeEeEeeEEEeeeeEeeeeeeeEEeE")
)

// readGas bounds one read of the read run.
const readGas uint64 = 1_000_000

var _ CallsSimulator = (*RPCV1Simulator)(nil)

// SimulateCalls runs a call sequence over eth_simulateV1 at the pinned head. It checks what
// the Anvil backend checks, and fails closed the same way: a trace that does not explain a
// native balance change, a call that fails in either run, or a pinned block that was
// replaced.
func (s *RPCV1Simulator) SimulateCalls(ctx context.Context, req CallsRequest) (result CallsResult, err error) {
	from, err := validateCallsRequest(req, s.cfg.ChainID)
	if err != nil {
		return CallsResult{}, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	corrID := req.CorrelationID
	if corrID == "" || corrID.Validate() != nil {
		corrID, _ = core.NewCorrelationID()
	}
	ctx = core.WithRef(ctx, corrID)
	runCtx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()

	if err := checkSource(runCtx, s.caller, s.cfg.ChainID, req.Head); err != nil {
		return CallsResult{}, err
	}
	defer func() {
		checkCtx, done := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer done()
		if cErr := checkSource(checkCtx, s.caller, s.cfg.ChainID, req.Head); cErr != nil && (err == nil || errors.Is(cErr, ErrBlockReplaced)) {
			err = cErr
		}
		if err != nil {
			result = CallsResult{}
		}
	}()

	blockHex := hexutil.EncodeUint64(req.Head.Number)
	nonce, err := s.nonceAt(runCtx, from, blockHex)
	if err != nil {
		return CallsResult{}, fmt.Errorf("%w: sender nonce: %w", ErrUnavailable, err)
	}
	if nonce != req.Nonce {
		return CallsResult{}, fmt.Errorf("%w: sender nonce at the pinned head is %d, not %d", ErrInvalidRequest, nonce, req.Nonce)
	}
	baseFee, priorityFee, err := s.feeQuoteAt(runCtx, blockHex, req.Head)
	if err != nil {
		return CallsResult{}, fmt.Errorf("%w: fees: %w", ErrUnavailable, err)
	}

	run := v1CallsRun{s: s, req: req, from: from, accounts: callsAccounts(from, req.Watch), blockHex: blockHex,
		baseFee: baseFee, priorityFee: priorityFee}
	var batches [][]chain.Payload
	if len(req.Calls) > 0 {
		batches = append(batches, req.Calls)
	}
	for {
		if err := run.checkTargets(runCtx, batches); err != nil {
			return CallsResult{}, err
		}
		round, err := run.round(runCtx, batches)
		if err != nil {
			return CallsResult{}, err
		}
		if req.Next == nil {
			result = round
			break
		}
		executed := 0
		for _, b := range batches {
			executed += len(b)
		}
		states := run.states
		start, cur, prev := states[0], states[len(states)-1], states[0]
		if len(states) > 1 {
			prev = states[len(states)-2]
		}
		next, err := req.Next(cur.progress(from, start, prev, executed))
		if err != nil {
			return CallsResult{}, err
		}
		if len(next) == 0 {
			result = round
			break
		}
		if err := validateCalls(next, s.cfg.ChainID, from, executed); err != nil {
			return CallsResult{}, err
		}
		batches = append(batches, next)
	}
	if len(result.Outcomes) == 0 {
		return CallsResult{}, fmt.Errorf("%w: no calls were executed", ErrInvalidRequest)
	}
	if err := checkValueMoves(result); err != nil {
		return CallsResult{}, err
	}
	if len(req.Credits) > 0 {
		if err := CheckCredits(result, from, req.Credits, req.StETH); err != nil {
			return CallsResult{}, err
		}
	}
	return result, nil
}

// v1CallsRun is one SimulateCalls session over eth_simulateV1.
type v1CallsRun struct {
	s                    *RPCV1Simulator
	req                  CallsRequest
	from                 core.Address
	accounts             []core.Address
	blockHex             string
	baseFee, priorityFee *big.Int
	// states holds the state before the first batch and after each batch of the last round.
	states    []callsState
	codeHash  [][]byte // the sender's code hash, aligned with states
	checkedTo map[core.Address]bool
}

// checkTargets refuses a call with calldata to an address that runs no code at the pinned
// head, as the Anvil backend does. An EIP-7702 account runs its delegate's code.
func (r *v1CallsRun) checkTargets(ctx context.Context, batches [][]chain.Payload) error {
	if r.checkedTo == nil {
		r.checkedTo = map[core.Address]bool{}
	}
	index := 0
	for _, batch := range batches {
		for _, call := range batch {
			if len(call.Data) > 0 && !r.checkedTo[call.To] {
				code, err := r.s.codeAt(ctx, call.To, r.blockHex)
				if err != nil {
					return fmt.Errorf("%w: target code: %w", ErrUnavailable, err)
				}
				if delegate, ok := preflight.IsEIP7702DelegationCode(code); ok {
					if code, err = r.s.codeAt(ctx, delegate, r.blockHex); err != nil {
						return fmt.Errorf("%w: delegate code: %w", ErrUnavailable, err)
					}
				}
				if len(code) == 0 {
					return fmt.Errorf("%w: call %d has calldata but its target has no code", ErrInvalidRequest, index)
				}
				r.checkedTo[call.To] = true
			}
			index++
		}
	}
	return nil
}

// round simulates every batch from the pinned head and builds the result.
func (r *v1CallsRun) round(ctx context.Context, batches [][]chain.Payload) (CallsResult, error) {
	// The read run: balances and gas used, with no gas paid.
	readBlocks, reads := r.readRun(batches)
	readOut, err := r.s.simulate(ctx, readBlocks, false, !r.s.cfg.Amsterdam, r.blockHex)
	if err != nil {
		return CallsResult{}, err
	}
	var gasUsed []uint64
	var valueMoves []ValueMove
	r.states, r.codeHash = nil, nil
	index := 0
	for b, block := range readOut {
		calls := 0
		if b > 0 {
			calls = len(batches[b-1])
		}
		if len(block.Calls) != calls+len(reads) {
			return CallsResult{}, fmt.Errorf("%w: eth_simulateV1 returned %d calls in block %d, want %d", ErrUnavailable, len(block.Calls), b, calls+len(reads))
		}
		for i := 0; i < calls; i++ {
			c := block.Calls[i]
			if uint64(c.Status) != 1 {
				return CallsResult{}, &CallRevertError{Index: index, Data: revertData(c)}
			}
			gasUsed = append(gasUsed, uint64(c.GasUsed))
			moves, err := traceMoves(c.Logs, r.s.cfg.Amsterdam)
			if err != nil {
				return CallsResult{}, err
			}
			valueMoves = append(valueMoves, moves...)
			index++
		}
		st, hash, err := r.parseReads(block.Calls[calls:], reads)
		if err != nil {
			return CallsResult{}, err
		}
		r.states = append(r.states, st)
		r.codeHash = append(r.codeHash, hash)
	}

	// Fees from the gas each call used, checked as one total against the fee cap and the
	// sender's balance.
	res := CallsResult{
		Mode: ModeRPCSimulateV1, BlockNumber: r.req.Head.Number, BlockHash: r.req.Head.Hash,
		GasPaidWei: new(big.Int), Warnings: rpcTrustedWarnings(),
	}
	total, need := new(big.Int), new(big.Int)
	for i, used := range gasUsed {
		fees, err := quoteFees(r.baseFee, r.priorityFee, used)
		if err != nil {
			return CallsResult{}, err
		}
		res.Fees = append(res.Fees, fees)
		total.Add(total, fees.MaxTotalFeeWei)
		need.Add(need, fees.MaxTotalFeeWei)
		need.Add(need, r.callAt(batches, i).Value.BigInt())
	}
	if err := checkFeeCap(FeeQuote{MaxTotalFeeWei: total}, r.req.FeeCapWei); err != nil {
		return CallsResult{}, err
	}
	if before := r.states[0].native[r.from]; before == nil || before.Cmp(need) < 0 {
		return CallsResult{}, ErrGasFunds
	}

	// The checked run: the calls as real transactions.
	checkedOut, err := r.s.simulate(ctx, r.checkedRun(batches, res.Fees), true, false, r.blockHex)
	if err != nil {
		return CallsResult{}, err
	}
	index = 0
	for b, block := range checkedOut {
		calls := 0
		if b > 0 {
			calls = len(batches[b-1])
		}
		if len(block.Calls) != calls {
			return CallsResult{}, fmt.Errorf("%w: eth_simulateV1 returned %d calls in block %d, want %d", ErrUnavailable, len(block.Calls), b, calls)
		}
		baseFee := r.baseFee
		if block.BaseFeePerGas != nil {
			baseFee = block.BaseFeePerGas.ToInt()
		}
		for _, c := range block.Calls {
			if uint64(c.Status) != 1 {
				return CallsResult{}, &CallRevertError{Index: index, Data: revertData(c)}
			}
			fees := res.Fees[index]
			fees.GasUsed = uint64(c.GasUsed)
			fees.EffectiveGasPrice = effectiveGasPrice(baseFee, fees)
			if len(checkGasAndFeeBounds(fees)) != 0 {
				return CallsResult{}, fmt.Errorf("%w: simulated gas or price is outside the quote", ErrUnavailable)
			}
			res.Fees[index] = fees
			res.GasLimits = append(res.GasLimits, fees.GasLimit)
			res.GasPaidWei.Add(res.GasPaidWei, feePaid(fees))
			logs := DecodeCallLogs(r.from, c.Logs)
			res.Outcomes = append(res.Outcomes, CallOutcome{GasUsed: fees.GasUsed, EffectiveGasPrice: new(big.Int).Set(fees.EffectiveGasPrice), Logs: c.Logs})
			res.TokenMoves = append(res.TokenMoves, logs.TokenMoves...)
			res.Approvals = append(res.Approvals, logs.Approvals...)
			res.OtherSenderEvents += len(logs.OtherSender)
			index++
		}
		if b > 0 {
			res.Batches = append(res.Batches, calls)
		}
	}
	res.ValueMoves = valueMoves

	start, cur := r.states[0], r.states[len(r.states)-1]
	res.SenderNonceDelta = uint64(index)
	res.SenderCodeChanged = !bytes.Equal(r.codeHash[0], r.codeHash[len(r.codeHash)-1])
	res.NativeDelta = make(map[core.Address]*big.Int, len(r.accounts))
	res.TokenDelta = make(map[core.Address]map[core.Address]*big.Int, len(r.accounts))
	for _, account := range r.accounts {
		res.NativeDelta[account] = cur.nativeDelta(account, start)
		res.TokenDelta[account] = cur.tokenDelta(account, start)
	}
	res.AllowancesBefore, res.AllowancesAfter = start.allowances, cur.allowances
	res.ViewsBefore, res.ViewsAfter = start.views, cur.views
	return res, nil
}

func (r *v1CallsRun) callAt(batches [][]chain.Payload, i int) chain.Payload {
	for _, b := range batches {
		if i < len(b) {
			return b[i]
		}
		i -= len(b)
	}
	return chain.Payload{}
}

// v1Read is one read of the read run.
type v1Read struct {
	kind    string // "native", "token", "allowance", "view" or "codehash"
	account core.Address
	token   core.Address
}

func (r *v1CallsRun) readRun(batches [][]chain.Payload) ([]map[string]any, []v1Read) {
	var reads []v1Read
	var calls []map[string]any
	add := func(rd v1Read, to core.Address, data []byte) {
		reads = append(reads, rd)
		calls = append(calls, map[string]any{
			"from": r.from.LowerHex(), "to": to.LowerHex(), "data": hexutil.Encode(data), "gas": hexutil.Uint64(readGas),
		})
	}
	for _, account := range r.accounts {
		add(v1Read{kind: "native", account: account}, balanceReader, common.LeftPadBytes(account[:], 32))
		for _, token := range r.req.Tokens {
			add(v1Read{kind: "token", account: account, token: token}, token, encodeBalanceOf(account))
		}
	}
	for _, q := range r.req.Allowances {
		add(v1Read{kind: "allowance"}, q.Token, encodeAllowance(r.from, q.Spender))
	}
	for _, v := range r.req.Views {
		add(v1Read{kind: "view"}, v.To, v.Data)
	}
	add(v1Read{kind: "codehash"}, codeHashReader, common.LeftPadBytes(r.from[:], 32))

	overrides := map[string]any{
		balanceReader.LowerHex():  map[string]any{"code": hexutil.Encode(balanceReaderCode)},
		codeHashReader.LowerHex(): map[string]any{"code": hexutil.Encode(codeHashReaderCode)},
	}
	blocks := []map[string]any{r.block(0, calls, overrides)}
	for i, batch := range batches {
		var all []map[string]any
		for _, call := range batch {
			all = append(all, map[string]any{
				"from": call.From.LowerHex(), "to": call.To.LowerHex(), "value": hexutil.EncodeBig(call.Value.BigInt()),
				"data": hexutil.Encode(call.Data), "gas": hexutil.Uint64(GasCap), "gasPrice": "0x0",
			})
		}
		blocks = append(blocks, r.block(i+1, append(all, calls...), nil))
	}
	return blocks, reads
}

func (r *v1CallsRun) checkedRun(batches [][]chain.Payload, fees []FeeQuote) []map[string]any {
	blocks := []map[string]any{r.block(0, []map[string]any{}, nil)}
	nonce, index := r.req.Nonce, 0
	for i, batch := range batches {
		var calls []map[string]any
		for _, call := range batch {
			f := fees[index]
			calls = append(calls, map[string]any{
				"from": call.From.LowerHex(), "to": call.To.LowerHex(), "value": hexutil.EncodeBig(call.Value.BigInt()),
				"data": hexutil.Encode(call.Data), "gas": hexutil.Uint64(f.GasLimit), "nonce": hexutil.Uint64(nonce),
				"maxFeePerGas": (*hexutil.Big)(f.MaxFee), "maxPriorityFeePerGas": (*hexutil.Big)(f.PriorityFee), "type": "0x2",
			})
			nonce++
			index++
		}
		blocks = append(blocks, r.block(i+1, calls, nil))
	}
	return blocks
}

// block builds one block of a run. The first block of both runs gets the same timestamp,
// the later of NowUnix and one second after the head, so a call with a deadline sees the
// caller's clock; the node numbers and times the later blocks itself.
func (r *v1CallsRun) block(i int, calls []map[string]any, overrides map[string]any) map[string]any {
	b := map[string]any{"calls": calls}
	if i == 0 && r.req.NowUnix != 0 {
		b["blockOverrides"] = map[string]any{"time": hexutil.Uint64(max(r.req.Head.TimeUnix+1, r.req.NowUnix))}
	}
	if len(overrides) > 0 {
		b["stateOverrides"] = overrides
	}
	return b
}

// parseReads turns the reads after one block into a state.
func (r *v1CallsRun) parseReads(results []simV1CallResult, reads []v1Read) (callsState, []byte, error) {
	st := callsState{
		native: make(map[core.Address]*big.Int, len(r.accounts)),
		tokens: make(map[core.Address]map[core.Address]*big.Int, len(r.accounts)),
	}
	var hash []byte
	for i, rd := range reads {
		c := results[i]
		ok := uint64(c.Status) == 1
		word := func() (*big.Int, error) {
			if !ok || len(c.ReturnData) != 32 {
				return nil, fmt.Errorf("%w: a %s read failed or returned %d bytes", ErrUnavailable, rd.kind, len(c.ReturnData))
			}
			return new(big.Int).SetBytes(c.ReturnData), nil
		}
		switch rd.kind {
		case "native":
			v, err := word()
			if err != nil {
				return callsState{}, nil, err
			}
			st.native[rd.account] = v
		case "token":
			v, err := word()
			if err != nil {
				return callsState{}, nil, err
			}
			if st.tokens[rd.account] == nil {
				st.tokens[rd.account] = make(map[core.Address]*big.Int, len(r.req.Tokens))
			}
			st.tokens[rd.account][rd.token] = v
		case "allowance":
			v, err := word()
			if err != nil {
				return callsState{}, nil, err
			}
			st.allowances = append(st.allowances, v)
		case "view":
			switch {
			case !ok:
				st.views = append(st.views, nil) // nil is kept for a reverted view
			case c.ReturnData == nil:
				st.views = append(st.views, []byte{})
			default:
				st.views = append(st.views, bytes.Clone(c.ReturnData))
			}
		case "codehash":
			if !ok || len(c.ReturnData) != 32 {
				return callsState{}, nil, fmt.Errorf("%w: the code hash read failed", ErrUnavailable)
			}
			hash = bytes.Clone(c.ReturnData)
		}
	}
	for _, account := range r.accounts {
		if st.tokens[account] == nil {
			st.tokens[account] = map[core.Address]*big.Int{}
		}
	}
	return st, hash, nil
}

// traceMoves reads the value transfers of one call of the read run: the traceTransfers
// logs, or the EIP-7708 logs when the chain emits those itself.
func traceMoves(logs []types.Log, amsterdam bool) ([]ValueMove, error) {
	emitter := traceTransferEmitter
	if amsterdam {
		emitter = common.Address(registry.EIP7708System)
	}
	var out []ValueMove
	for _, l := range logs {
		if l.Address != emitter {
			continue
		}
		a, b, amount, ok := decodeERC20Event(l)
		if !ok || l.Topics[0] != transferTopicHash {
			return nil, fmt.Errorf("%w: a value transfer log is malformed", ErrUnavailable)
		}
		if amount.Sign() > 0 {
			out = append(out, ValueMove{From: a, To: b, Wei: amount})
		}
	}
	return out, nil
}

func revertData(c simV1CallResult) []byte {
	data := []byte(c.ReturnData)
	if len(data) == 0 && c.Error != nil && c.Error.Data != "" {
		if b, err := parseHexBytes(c.Error.Data); err == nil {
			data = b
		}
	}
	return data[:min(len(data), maxRevertData)]
}

func effectiveGasPrice(baseFee *big.Int, fees FeeQuote) *big.Int {
	if baseFee.Cmp(fees.MaxFee) > 0 {
		return new(big.Int).Set(baseFee)
	}
	p := new(big.Int).Add(baseFee, fees.PriorityFee)
	if p.Cmp(fees.MaxFee) > 0 {
		return new(big.Int).Set(fees.MaxFee)
	}
	return p
}

// simulate sends one eth_simulateV1 request and returns its blocks.
func (s *RPCV1Simulator) simulate(ctx context.Context, blocks []map[string]any, validation, traceTransfers bool, blockHex string) ([]simV1BlockResult, error) {
	payload := map[string]any{"blockStateCalls": blocks, "validation": validation, "traceTransfers": traceTransfers}
	raw, err := s.caller.Call(ctx, "eth_simulateV1", payload, blockHex)
	if err != nil {
		var rem *rpc.RemoteError
		if errors.As(err, &rem) && (rem.Code == -32601 || rem.Code == -32602) {
			return nil, fmt.Errorf("%w: RPC returned code %d", ErrSimulateV1Unsupported, rem.Code)
		}
		return nil, fmt.Errorf("%w: eth_simulateV1: %w", ErrUnavailable, err)
	}
	var out []simV1BlockResult
	if err := json.Unmarshal(raw, &out); err != nil || len(out) != len(blocks) {
		return nil, fmt.Errorf("%w: malformed eth_simulateV1 response", ErrUnavailable)
	}
	return out, nil
}

func (s *RPCV1Simulator) nonceAt(ctx context.Context, account core.Address, blockHex string) (uint64, error) {
	raw, err := s.caller.Call(ctx, "eth_getTransactionCount", account.LowerHex(), blockHex)
	if err != nil {
		return 0, err
	}
	var q hexutil.Uint64
	if err := json.Unmarshal(raw, &q); err != nil {
		return 0, err
	}
	return uint64(q), nil
}

func (s *RPCV1Simulator) codeAt(ctx context.Context, account core.Address, blockHex string) ([]byte, error) {
	raw, err := s.caller.Call(ctx, "eth_getCode", account.LowerHex(), blockHex)
	if err != nil {
		return nil, err
	}
	return parseJSONHexBytes(raw)
}
