package sim

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"time"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/preflight"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
)

// MaxCalls is the most calls one SimulateCalls session executes, over all batches.
const MaxCalls = 12

// maxRevertData bounds CallRevertError.Data.
const maxRevertData = 1 << 10

var approvalTopicHash = common.Hash(registry.TopicApproval)

// AllowanceQuery names one ERC-20 allowance to read, with the sender as owner.
type AllowanceQuery struct {
	Token   core.Address
	Spender core.Address
}

// ViewCall is a read-only eth_call that the fork executes from the sender.
type ViewCall struct {
	To   core.Address
	Data []byte
}

// CallsRequest describes unsigned calls from one account. SimulateCalls executes them in
// order, each as its own type-2 transaction, inside one fork session pinned at Head, so a
// later call sees the effects of the earlier ones.
type CallsRequest struct {
	// Calls is the first batch. It may be empty only when Next is set.
	Calls []chain.Payload
	// From is the sender of every call. It may be left zero when Calls is not empty.
	From core.Address
	// Head is the pinned source head, and Nonce is the sender's nonce at that head.
	Head  read.Head
	Nonce uint64
	// Tokens are the ERC-20 contracts whose balances are read for the sender and Watch.
	Tokens []core.Address
	// Watch lists other accounts to diff, such as transfer recipients.
	Watch []core.Address
	// Allowances and Views are read before the first call and after every batch.
	Allowances []AllowanceQuery
	Views      []ViewCall
	// FeeCapWei, when non-nil, caps the sum of MaxTotalFeeWei over all calls.
	FeeCapWei *big.Int
	// NowUnix, when not zero, is the caller's wall-clock time in unix seconds. The fork
	// clock restarts at the pinned head, so a call with a deadline can pass on the fork and
	// then revert on the real chain, which is later. With NowUnix, the first block of the
	// session gets the later of NowUnix and one second after the head.
	NowUnix uint64
	// Next, when non-nil, is called after each batch with the progress so far. It returns
	// the next batch for the same session, no calls to finish, or an error to abort.
	// SimulateCalls returns that error as it is, unless the pinned block was replaced or
	// the session could not be cleaned up. Next runs while the simulator is locked and the
	// run timeout is counting, so it must be quick and must not call the simulator.
	Next          func(done CallsProgress) ([]chain.Payload, error)
	CorrelationID core.CorrelationID
	// Credits, when set, are the least token amounts the sender must gain over the whole
	// session. Each token must be in Tokens. A shortfall fails the run with ErrEffects.
	Credits []ExpectedCredit
	// StETH, when not zero, is the stETH contract. A stETH transfer moves shares and can
	// credit 1 or 2 wei less than its amount, so a credit of this token may fall short by
	// at most 2 wei. No other token has a tolerance.
	StETH core.Address
}

// ExpectedCredit is a token amount the sender must gain over a call sequence.
type ExpectedCredit struct {
	Token  core.Address
	Amount *big.Int
}

// stETHShortfallWei is the most a stETH credit may fall short (Lido token integration
// guide, checked 2026-11-27, docs/design/chain.md section 5.4).
const stETHShortfallWei = 2

// CallsProgress is what Next sees: the sender's position after the calls executed so far.
// Deltas are signed, and the native deltas exclude gas. Every value is a copy, so Next can
// change it without a change to the result.
type CallsProgress struct {
	Executed        int
	TokenDelta      map[core.Address]*big.Int // token -> change since the session started
	NativeDelta     *big.Int
	LastTokenDelta  map[core.Address]*big.Int // token -> change over the last batch
	LastNativeDelta *big.Int
	Allowances      []*big.Int // current values, aligned with CallsRequest.Allowances
	Views           [][]byte   // current results, aligned with CallsRequest.Views
}

// CallOutcome is the receipt of one executed call.
type CallOutcome struct {
	GasUsed           uint64
	EffectiveGasPrice *big.Int
	Logs              []types.Log
}

// ValueMove is one call frame that carried native value, taken from the callTracer trace of
// an executed transaction. Reverted is set when the frame or a frame above it failed, which
// undid the move. Such frames are still listed, so a caller that ignores Reverted errs on
// the side of seeing too much. A failed CREATE has no address, and its To is zero.
type ValueMove struct {
	From, To core.Address
	Wei      *big.Int
	Reverted bool
}

// TokenMove is one ERC-20 Transfer log. An EIP-7708 native transfer log has the same shape
// and appears with Token set to registry.EIP7708System.
type TokenMove struct {
	Token, From, To core.Address
	Amount          *big.Int
}

// ApprovalEvent is one ERC-20 Approval log.
type ApprovalEvent struct {
	Token, Owner, Spender core.Address
	Amount                *big.Int
}

// CallsResult reports every effect SimulateCalls observed. It makes no judgment: a caller
// compares it with what the user authorized.
type CallsResult struct {
	Mode        Mode
	BlockNumber uint64 // the pinned head the run started from
	BlockHash   common.Hash
	// Batches holds the number of calls in each executed batch. Outcomes and Fees hold
	// one entry per call, in execution order.
	Batches  []int
	Outcomes []CallOutcome
	Fees     []FeeQuote
	// GasLimits holds the gas limit of each call's fee quote, the hint the wallet bridge
	// sends with the call.
	GasLimits  []uint64
	GasPaidWei *big.Int
	// NativeDelta and TokenDelta are signed and cover the sender and Watch. The sender's
	// native delta has the gas paid added back, so it shows moved value only.
	NativeDelta map[core.Address]*big.Int
	TokenDelta  map[core.Address]map[core.Address]*big.Int // account -> token -> delta
	// The allowance and view slices are aligned with the request. A view that reverted is nil.
	AllowancesBefore, AllowancesAfter []*big.Int
	ViewsBefore, ViewsAfter           [][]byte
	// TokenMoves, Approvals and OtherSenderEvents cover the logs of every call from every
	// emitter. See DecodeCallLogs for the exact rules.
	TokenMoves        []TokenMove
	Approvals         []ApprovalEvent
	OtherSenderEvents int
	ValueMoves        []ValueMove
	SenderNonceDelta  uint64
	SenderCodeChanged bool
	Warnings          []Warning
}

// CallRevertError reports which call reverted. It matches ErrReverted. Index counts from
// zero: over all batches of a SimulateCalls session, or over the calls of the one
// transaction of Simulate, SimulateBatch or SimulateRedemption, where a plain transaction is
// one call and an ERC-7821 atomic batch has one call per execution. Index is -1 when the
// simulator cannot name the call. Data is the revert data cut to maxRevertData bytes, and it
// is empty when the call reverted only once mined or the node sent none. Error never
// includes Data, because revert text comes from a contract and the caller decides who may
// see it; DecodeRevert gives its closed code.
type CallRevertError struct {
	Index int
	Data  []byte
}

func (e *CallRevertError) Error() string {
	if e.Index < 0 {
		return "sim: a call reverted"
	}
	return fmt.Sprintf("sim: call %d reverted", e.Index)
}

func (e *CallRevertError) Unwrap() error { return ErrReverted }

// CallsSimulator simulates call sequences. The Anvil backend implements it, and so does the
// RPCV1 backend over eth_simulateV1 (rpc_v1_calls.go).
type CallsSimulator interface {
	SimulateCalls(ctx context.Context, req CallsRequest) (CallsResult, error)
}

var _ CallsSimulator = (*AnvilSimulator)(nil)

// SimulateCalls runs a call sequence on the Anvil backend. When Anvil is not configured or
// not reachable, it uses the RPCV1 backend only when both AllowRPCFallback and AllowRPCCalls
// are set, which only the mobile app does; otherwise it fails closed.
func (r *Router) SimulateCalls(ctx context.Context, req CallsRequest) (CallsResult, error) {
	if r == nil {
		return CallsResult{}, fmt.Errorf("%w: simulator router is nil", ErrUnavailable)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	backend, ok := r.cfg.Anvil.(CallsSimulator)
	if !ok {
		cause := r.cfg.AnvilMissing
		if cause == nil {
			cause = ErrAnvilNotConfigured
		}
		return r.callsFallback(ctx, req, fmt.Errorf("%w: call sequences need the local Anvil simulator", cause))
	}
	probe := r.cfg.AnvilProbe
	if probe == nil {
		if p, ok := r.cfg.Anvil.(reachabilityProbe); ok {
			probe = p.Reachable
		}
	}
	if probe != nil {
		if err := probe(ctx); err != nil {
			return r.callsFallback(ctx, req, fmt.Errorf("%w: probe failed", ErrAnvilUnreachable))
		}
	}
	return backend.SimulateCalls(ctx, req)
}

// callsFallback runs a call sequence on the RPCV1 backend when the fallback is allowed.
func (r *Router) callsFallback(ctx context.Context, req CallsRequest, cause error) (CallsResult, error) {
	if !r.cfg.AllowRPCFallback || !r.cfg.AllowRPCCalls {
		return CallsResult{}, fmt.Errorf("%w: %w: %w; call sequences have no RPC fallback here", ErrUnavailable, ErrRPCFallbackDisabled, cause)
	}
	backend, ok := r.cfg.RPCV1.(CallsSimulator)
	if !ok {
		return CallsResult{}, fmt.Errorf("%w: %w; RPC-trusted eth_simulateV1 fallback is enabled, but no RPCV1Simulator is configured", ErrUnavailable, cause)
	}
	return backend.SimulateCalls(ctx, req)
}

// SimulateCalls executes req on the local fork and reports every effect it observed: balance
// and allowance changes, every Transfer and Approval log, every frame that carried native
// value, and the view results. It reuses the steps of execute: the pinned fork, the
// impersonation leak probe, the gas estimate and fee quote, the receipt wait, and the source
// check that runs last. It fails closed: a trace it cannot read, or one that does not
// explain a native balance change, is ErrUnavailable and never an empty list. A session
// that could not stop its impersonation or revert its snapshot is ErrUnavailable too, and
// that outranks every other error of the run.
func (s *AnvilSimulator) SimulateCalls(ctx context.Context, req CallsRequest) (result CallsResult, err error) {
	from, err := validateCallsRequest(req, s.cfg.ChainID)
	if err != nil {
		return CallsResult{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if ctx == nil {
		ctx = context.Background()
	}
	corrID := req.CorrelationID
	if corrID == "" || corrID.Validate() != nil {
		corrID, _ = core.NewCorrelationID()
	}
	ctx = core.WithRef(ctx, corrID)
	runCtx, cancel := context.WithTimeout(ctx, s.cfg.RunTimeout)
	defer cancel()

	run := callsRun{
		s: s, req: req, from: from, accounts: callsAccounts(from, req.Watch),
		res: CallsResult{
			Mode: ModeAnvilFork, BlockNumber: req.Head.Number, BlockHash: req.Head.Hash,
			GasPaidWei: new(big.Int),
		},
	}

	// This function runs last, after the fork is closed. As in execute, a replaced pinned
	// block overrides the error of the run, including an error from Next. A cleanup failure
	// then outranks both, so a node that the session could not restore is never hidden.
	defer func() {
		checkCtx, done := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer done()
		cErr := checkSource(checkCtx, s.cfg.Source, s.cfg.ChainID, req.Head)
		if cErr != nil && (err == nil || errors.Is(cErr, ErrBlockReplaced)) {
			err = cErr
		}
		if run.cleanup != nil {
			err = cleanupFailure(run.cleanup, err)
		}
		if err != nil {
			result = CallsResult{}
		}
	}()

	closeFork, err := s.openFork(runCtx, ctx, req.Head, corrID)
	if err != nil {
		return CallsResult{}, err
	}
	defer func() {
		if cErr := closeFork(); cErr != nil {
			run.cleanup = cleanupFailure(cErr, run.cleanup)
		}
	}()

	start, err := run.state(runCtx)
	if err != nil {
		return CallsResult{}, wrapAnvilError("before state", err)
	}
	if start.nonce != req.Nonce {
		return CallsResult{}, fmt.Errorf("%w: sender nonce at the pinned head is %d, not %d", ErrInvalidRequest, start.nonce, req.Nonce)
	}
	// Fees are quoted once, while the fork is still at the pinned block.
	if run.baseFee, run.priorityFee, err = s.feeQuote(runCtx, req.Head.Number, false); err != nil {
		return CallsResult{}, wrapAnvilError("fee quote", err)
	}
	// The node keeps its clock running from this timestamp, so no block of the session is
	// behind the caller's wall clock.
	if req.NowUnix != 0 {
		next := hexutil.EncodeUint64(max(req.Head.TimeUnix+1, req.NowUnix))
		if _, err := s.anvil.call(runCtx, "evm_setNextBlockTimestamp", next); err != nil {
			return CallsResult{}, wrapAnvilError("evm_setNextBlockTimestamp", err)
		}
	}

	prev, cur, batch := start, start, req.Calls
	for {
		if len(batch) > 0 {
			// A batch that could not stop its impersonation ends the session.
			if err := run.batch(runCtx, ctx, batch); err != nil || run.cleanup != nil {
				return CallsResult{}, err
			}
			prev = cur
			if cur, err = run.state(runCtx); err != nil {
				return CallsResult{}, wrapAnvilError("after state", err)
			}
		}
		if req.Next == nil {
			break
		}
		if batch, err = req.Next(cur.progress(from, start, prev, len(run.res.Outcomes))); err != nil {
			return CallsResult{}, err
		}
		if len(batch) == 0 {
			break
		}
		if err := validateCalls(batch, s.cfg.ChainID, from, len(run.res.Outcomes)); err != nil {
			return CallsResult{}, err
		}
	}

	res := run.res
	// A run that executed nothing must not read as a clean simulation of a plan.
	if len(res.Outcomes) == 0 {
		return CallsResult{}, fmt.Errorf("%w: no calls were executed", ErrInvalidRequest)
	}
	res.SenderNonceDelta = cur.nonce - start.nonce
	res.SenderCodeChanged = !bytes.Equal(start.code, cur.code)
	res.NativeDelta = make(map[core.Address]*big.Int, len(run.accounts))
	res.TokenDelta = make(map[core.Address]map[core.Address]*big.Int, len(run.accounts))
	for _, account := range run.accounts {
		res.NativeDelta[account] = cur.nativeDelta(account, start)
		res.TokenDelta[account] = cur.tokenDelta(account, start)
	}
	res.AllowancesBefore, res.AllowancesAfter = start.allowances, cur.allowances
	res.ViewsBefore, res.ViewsAfter = start.views, cur.views
	if err := checkValueMoves(res); err != nil {
		return CallsResult{}, err
	}
	if len(req.Credits) > 0 {
		if err := CheckCredits(res, from, req.Credits, req.StETH); err != nil {
			return CallsResult{}, err
		}
	}
	return res, nil
}

// CreditShortError names the tokens whose credit fell short. It matches ErrEffects.
type CreditShortError struct {
	Tokens []core.Address
}

func (e *CreditShortError) Error() string {
	return fmt.Sprintf("sim: %d token credits fell short", len(e.Tokens))
}

func (e *CreditShortError) Unwrap() error { return ErrEffects }

// CheckCredits requires the sender's token delta over the session to reach each credit. A
// credit of steth, when steth is not zero, may fall short by at most 2 wei but needs a gain
// above zero; every other credit is exact. A token that the result does not cover falls
// short.
func CheckCredits(res CallsResult, sender core.Address, credits []ExpectedCredit, steth core.Address) error {
	var short []core.Address
	for _, c := range credits {
		if c.Token.IsZero() || c.Amount == nil || c.Amount.Sign() <= 0 {
			return fmt.Errorf("%w: a credit needs a token and an amount above zero", ErrInvalidRequest)
		}
		want := new(big.Int).Set(c.Amount)
		if !steth.IsZero() && c.Token == steth {
			// The bound never lets a credit pass with no gain.
			want.Sub(want, big.NewInt(stETHShortfallWei))
			if want.Sign() <= 0 {
				want.SetInt64(1)
			}
		}
		got := res.TokenDelta[sender][c.Token]
		if got == nil || got.Cmp(want) < 0 {
			short = append(short, c.Token)
		}
	}
	if len(short) > 0 {
		return &CreditShortError{Tokens: short}
	}
	return nil
}

// openFork pins the sim node to head the way execute does: on a relay it opens a session and
// resets the node to the pinned block, otherwise it takes a snapshot. The returned function
// closes the relay session or reverts the snapshot. execute holds the same steps inline.
func (s *AnvilSimulator) openFork(runCtx, ctx context.Context, head read.Head, corrID core.CorrelationID) (func() error, error) {
	if s.cfg.Relay != nil {
		if !s.cfg.Relay.Available() {
			return nil, fmt.Errorf("%w: %w", ErrUnavailable, ErrRelayUnavailable)
		}
		sessionURL, closeFn := s.cfg.Relay.OpenSession(s.cfg.UpstreamSimEndpoint, string(corrID), core.ScopeFrom(ctx))
		if !isValidRelaySessionURL(sessionURL) {
			closeFn()
			return nil, fmt.Errorf("%w: %w: no session", ErrUnavailable, ErrRelayUnavailable)
		}
		forkSpec := map[string]any{
			"forking": map[string]any{"jsonRpcUrl": sessionURL, "blockNumber": head.Number},
		}
		if _, err := s.anvil.call(runCtx, "anvil_reset", forkSpec); err != nil {
			closeFn()
			return nil, wrapAnvilError("anvil_reset", err)
		}
		if err := s.verifyForkHead(runCtx, head); err != nil {
			closeFn()
			return nil, err
		}
		return func() error { closeFn(); return nil }, nil
	}

	if err := s.verifyForkHead(runCtx, head); err != nil {
		return nil, err
	}
	snapRaw, err := s.anvil.call(runCtx, "evm_snapshot")
	if err != nil {
		return nil, wrapAnvilError("evm_snapshot", err)
	}
	var snapID string
	if json.Unmarshal(snapRaw, &snapID) != nil || !strings.HasPrefix(snapID, "0x") {
		return nil, fmt.Errorf("%w: malformed evm_snapshot id", ErrUnavailable)
	}
	return func() error {
		revCtx, done := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer done()
		revRaw, revErr := s.anvil.call(revCtx, "evm_revert", snapID)
		var ok bool
		if revErr != nil || json.Unmarshal(revRaw, &ok) != nil || !ok {
			return fmt.Errorf("%w: evm_revert failed", ErrUnavailable)
		}
		return nil
	}, nil
}

// callsRun is one SimulateCalls session.
type callsRun struct {
	s        *AnvilSimulator
	req      CallsRequest
	from     core.Address
	accounts []core.Address // the sender, then Watch without repeats
	// baseFee and priorityFee are quoted once at the pinned head and used for every call.
	baseFee, priorityFee *big.Int
	res                  CallsResult
	// cleanup is set when the session could not undo itself: the node kept signing for the
	// sender, or the snapshot revert failed.
	cleanup error
}

// cleanupFailure puts a cleanup failure in front of an earlier error. The result matches
// ErrUnavailable and not the earlier error, which stays in the text, so no caller takes a
// node that was not restored for a plain revert.
func cleanupFailure(cleanup, earlier error) error {
	if earlier == nil {
		return cleanup
	}
	return fmt.Errorf("%w; earlier error: %v", cleanup, earlier)
}

// batch sends calls as the sender. Impersonation covers only the sends of this batch: it is
// stopped and probed on every path before the state is read or Next runs. A stop that fails
// goes to r.cleanup.
func (r *callsRun) batch(runCtx, ctx context.Context, calls []chain.Payload) error {
	// A dev account that the node already unlocks is not impersonated, as in execute.
	if !r.s.isLocalDevAccount(runCtx, r.from) {
		if _, iErr := r.s.anvil.call(runCtx, "anvil_impersonateAccount", r.from.LowerHex()); iErr != nil {
			return wrapAnvilError("anvil_impersonateAccount", iErr)
		}
		defer func() {
			stopCtx, done := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer done()
			if stopErr := r.s.stopImpersonatingAndProbe(stopCtx, r.from); stopErr != nil {
				r.cleanup = stopErr
			}
		}()
	}
	for _, call := range calls {
		if err := r.call(runCtx, call); err != nil {
			return err
		}
	}
	r.res.Batches = append(r.res.Batches, len(calls))
	return nil
}

// call executes one call and appends what it observed to the result.
func (r *callsRun) call(ctx context.Context, call chain.Payload) error {
	s, index := r.s, len(r.res.Outcomes)

	// A call with calldata to an address that runs no code succeeds and does nothing, which
	// would pass any upper-bound check. An EIP-7702 account runs its delegate's code.
	if len(call.Data) > 0 {
		code, err := s.readCode(ctx, call.To)
		if err != nil {
			return wrapAnvilError("target code", err)
		}
		if delegate, ok := preflight.IsEIP7702DelegationCode(code); ok {
			if code, err = s.readCode(ctx, delegate); err != nil {
				return wrapAnvilError("delegate code", err)
			}
		}
		if len(code) == 0 {
			return fmt.Errorf("%w: call %d has calldata but its target has no code", ErrInvalidRequest, index)
		}
	}

	estimate, revertData, err := s.estimateGas(ctx, call)
	switch {
	case errors.Is(err, ErrReverted):
		return &CallRevertError{Index: index, Data: revertData[:min(len(revertData), maxRevertData)]}
	case errors.Is(err, ErrGasFunds):
		return ErrGasFunds
	case err != nil:
		return wrapAnvilError("eth_estimateGas", err)
	}
	fees, err := quoteFees(r.baseFee, r.priorityFee, estimate)
	if err != nil {
		return err
	}
	maxTotal := new(big.Int).Set(fees.MaxTotalFeeWei)
	for _, earlier := range r.res.Fees {
		maxTotal.Add(maxTotal, earlier.MaxTotalFeeWei)
	}
	if err := checkFeeCap(FeeQuote{MaxTotalFeeWei: maxTotal}, r.req.FeeCapWei); err != nil {
		return err
	}
	balance, err := s.readBalance(ctx, r.from)
	if err != nil {
		return wrapAnvilError("sender balance", err)
	}
	if balance.Cmp(addBig(fees.MaxTotalFeeWei, call.Value.BigInt())) < 0 {
		return ErrGasFunds
	}

	txHash, err := s.sendType2Tx(ctx, call, fees)
	if err != nil {
		return wrapAnvilError("eth_sendTransaction", err)
	}
	// Each call mines one block, so this one lands in the block after the calls before it.
	rec, err := s.waitReceiptAfter(ctx, r.req.Head, r.req.Head.Number+uint64(index), txHash)
	if err != nil {
		return wrapAnvilError("receipt", err)
	}
	if uint64(rec.Status) != 1 {
		return &CallRevertError{Index: index}
	}
	fees.GasUsed = uint64(rec.GasUsed)
	fees.EffectiveGasPrice = rec.EffectiveGasPrice.ToInt()
	if len(checkGasAndFeeBounds(fees)) != 0 {
		return fmt.Errorf("%w: receipt gas or price is outside the quote", ErrUnavailable)
	}
	moves, err := s.traceValueMoves(ctx, txHash, call)
	if err != nil {
		return err
	}

	logs := DecodeCallLogs(r.from, rec.Logs)
	r.res.Outcomes = append(r.res.Outcomes, CallOutcome{
		GasUsed: fees.GasUsed, EffectiveGasPrice: new(big.Int).Set(fees.EffectiveGasPrice), Logs: rec.Logs,
	})
	r.res.Fees = append(r.res.Fees, fees)
	r.res.GasLimits = append(r.res.GasLimits, fees.GasLimit)
	r.res.GasPaidWei.Add(r.res.GasPaidWei, feePaid(fees))
	r.res.ValueMoves = append(r.res.ValueMoves, moves...)
	r.res.TokenMoves = append(r.res.TokenMoves, logs.TokenMoves...)
	r.res.Approvals = append(r.res.Approvals, logs.Approvals...)
	r.res.OtherSenderEvents += len(logs.OtherSender)
	return nil
}

// callsState is what one read of the fork holds for the sender and the watched accounts.
type callsState struct {
	nonce      uint64
	code       []byte
	native     map[core.Address]*big.Int
	tokens     map[core.Address]map[core.Address]*big.Int // account -> token -> balance
	allowances []*big.Int
	views      [][]byte
}

// state reads the fork. The sender's native balance is stored with the gas paid so far
// added back, so every delta taken between two states excludes gas.
func (r *callsRun) state(ctx context.Context) (callsState, error) {
	s := r.s
	st := callsState{
		native: make(map[core.Address]*big.Int, len(r.accounts)),
		tokens: make(map[core.Address]map[core.Address]*big.Int, len(r.accounts)),
	}
	var err error
	if st.nonce, err = s.readNonce(ctx, r.from); err != nil {
		return callsState{}, err
	}
	if st.code, err = s.readCode(ctx, r.from); err != nil {
		return callsState{}, err
	}
	for _, account := range r.accounts {
		if st.native[account], err = s.readBalance(ctx, account); err != nil {
			return callsState{}, err
		}
		st.tokens[account] = make(map[core.Address]*big.Int, len(r.req.Tokens))
		for _, token := range r.req.Tokens {
			if st.tokens[account][token], err = s.readTokenBalance(ctx, token, account); err != nil {
				return callsState{}, err
			}
		}
	}
	st.native[r.from].Add(st.native[r.from], r.res.GasPaidWei)

	for _, q := range r.req.Allowances {
		out, err := s.ethCall(ctx, r.from, q.Token, encodeAllowance(r.from, q.Spender))
		if err != nil {
			return callsState{}, err
		}
		if len(out) != 32 {
			return callsState{}, fmt.Errorf("%w: allowance returned %d bytes", ErrUnavailable, len(out))
		}
		st.allowances = append(st.allowances, new(big.Int).SetBytes(out))
	}
	for _, view := range r.req.Views {
		out, err := s.ethCall(ctx, r.from, view.To, view.Data)
		var rpcErr *anvilRPCError
		switch {
		case errors.As(err, &rpcErr) && rpcErr.Reverted:
			out = nil
		case err != nil:
			return callsState{}, err
		case out == nil:
			out = []byte{} // nil is kept for a reverted view
		}
		st.views = append(st.views, out)
	}
	return st, nil
}

func (st callsState) nativeDelta(account core.Address, since callsState) *big.Int {
	return new(big.Int).Sub(st.native[account], since.native[account])
}

func (st callsState) tokenDelta(account core.Address, since callsState) map[core.Address]*big.Int {
	out := make(map[core.Address]*big.Int, len(st.tokens[account]))
	for token, balance := range st.tokens[account] {
		out[token] = new(big.Int).Sub(balance, since.tokens[account][token])
	}
	return out
}

// progress copies every value, because the same state later becomes part of the result.
func (st callsState) progress(from core.Address, start, prev callsState, executed int) CallsProgress {
	done := CallsProgress{
		Executed:        executed,
		TokenDelta:      st.tokenDelta(from, start),
		NativeDelta:     st.nativeDelta(from, start),
		LastTokenDelta:  st.tokenDelta(from, prev),
		LastNativeDelta: st.nativeDelta(from, prev),
	}
	for _, allowance := range st.allowances {
		done.Allowances = append(done.Allowances, new(big.Int).Set(allowance))
	}
	for _, view := range st.views {
		done.Views = append(done.Views, bytes.Clone(view)) // a reverted view stays nil
	}
	return done
}

func (s *AnvilSimulator) ethCall(ctx context.Context, from, to core.Address, data []byte) ([]byte, error) {
	callObj := map[string]any{
		"from": from.LowerHex(),
		"to":   to.LowerHex(),
		"data": hexutil.Encode(data),
	}
	raw, err := s.anvil.call(ctx, "eth_call", callObj, "latest")
	if err != nil {
		return nil, err
	}
	return parseJSONHexBytes(raw)
}

// encodeAllowance builds the 68-byte ERC-20 allowance(address,address) calldata.
func encodeAllowance(owner, spender core.Address) []byte {
	data := make([]byte, 68)
	data[0], data[1], data[2], data[3] = 0xdd, 0x62, 0xed, 0x3e
	copy(data[16:36], owner[:])
	copy(data[48:68], spender[:])
	return data
}

// callFrame is the part of a callTracer frame that value tracking reads.
type callFrame struct {
	Type  string      `json:"type"`
	From  string      `json:"from"`
	To    string      `json:"to"`
	Value string      `json:"value"`
	Error string      `json:"error"`
	Calls []callFrame `json:"calls"`
}

// traceValueMoves traces one mined transaction and returns every frame that carried value.
// Any failure is ErrUnavailable: an empty list would let "no value went to an unexpected
// recipient" pass with nothing checked.
func (s *AnvilSimulator) traceValueMoves(ctx context.Context, txHash common.Hash, call chain.Payload) ([]ValueMove, error) {
	raw, err := s.anvil.call(ctx, "debug_traceTransaction", txHash.Hex(), map[string]any{"tracer": "callTracer"})
	if err != nil {
		return nil, wrapAnvilError("debug_traceTransaction", err)
	}
	var root callFrame
	if json.Unmarshal(raw, &root) != nil {
		return nil, fmt.Errorf("%w: malformed call trace", ErrUnavailable)
	}
	// The root frame must be the call that was sent, which the receipt says succeeded.
	from, fromErr := core.ParseAddress(root.From)
	to, toErr := core.ParseAddress(root.To)
	value, valueErr := parseHexQuantity(root.Value, 256)
	if fromErr != nil || toErr != nil || valueErr != nil || root.Type != "CALL" || root.Error != "" ||
		from != call.From || to != call.To || value.Cmp(call.Value.BigInt()) != 0 {
		return nil, fmt.Errorf("%w: call trace does not match the transaction", ErrUnavailable)
	}
	return appendValueMoves(nil, root, false)
}

// appendValueMoves walks a callTracer frame and its children. Every frame with value moves
// that value from From to To, except a DELEGATECALL or STATICCALL: callTracer repeats the
// caller's value on a DELEGATECALL frame although nothing moves. An unknown frame type is
// reported, never skipped.
func appendValueMoves(out []ValueMove, frame callFrame, reverted bool) ([]ValueMove, error) {
	if frame.Type == "" {
		return nil, fmt.Errorf("%w: call trace frame has no type", ErrUnavailable)
	}
	reverted = reverted || frame.Error != ""
	if frame.Type != "DELEGATECALL" && frame.Type != "STATICCALL" && frame.Value != "" {
		wei, err := parseHexQuantity(frame.Value, 256)
		if err != nil {
			return nil, fmt.Errorf("%w: call trace frame has a malformed value", ErrUnavailable)
		}
		if wei.Sign() > 0 {
			from, fromErr := core.ParseAddress(frame.From)
			to, toErr := core.ParseAddress(frame.To)
			// Anvil gives a failed CREATE no address. Its value never left the creator.
			if frame.To == "" && frame.Error != "" {
				toErr = nil
			}
			if fromErr != nil || toErr != nil {
				return nil, fmt.Errorf("%w: call trace frame with value has no parties", ErrUnavailable)
			}
			out = append(out, ValueMove{From: from, To: to, Wei: wei, Reverted: reverted})
		}
	}
	for _, child := range frame.Calls {
		var err error
		if out, err = appendValueMoves(out, child, reverted); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// checkValueMoves requires the traces to explain the native balance change of the sender and
// of every watched account. A gap means a trace missed a move, so ValueMoves would be
// incomplete for the other accounts as well.
func checkValueMoves(res CallsResult) error {
	for account, delta := range res.NativeDelta {
		net := new(big.Int)
		for _, m := range res.ValueMoves {
			if m.Reverted {
				continue
			}
			if m.To == account {
				net.Add(net, m.Wei)
			}
			if m.From == account {
				net.Sub(net, m.Wei)
			}
		}
		if net.Cmp(delta) != 0 {
			return fmt.Errorf("%w: call traces do not explain a native balance change", ErrUnavailable)
		}
	}
	return nil
}

// LogEffects is what a list of receipt logs says, whatever contract emitted them.
type LogEffects struct {
	TokenMoves []TokenMove
	Approvals  []ApprovalEvent
	// OtherSender holds the remaining logs that name the sender in a topic.
	OtherSender []types.Log
}

// DecodeCallLogs sorts logs from any emitter. A log with the Transfer or Approval topic,
// two cleanly padded address topics and 32 bytes of data is a TokenMove or an ApprovalEvent.
// Any other log with a topic whose low 20 bytes are the sender goes to OtherSender. That
// covers ERC-721 and ERC-1155 transfers, ApprovalForAll and malformed Transfer logs, and
// also harmless protocol events that name the sender, such as a WETH9 Deposit, so a caller
// decides by emitter and topic. It is exported so a receipt can be read by the same rules.
func DecodeCallLogs(sender core.Address, logs []types.Log) LogEffects {
	var out LogEffects
	for _, l := range logs {
		a, b, amount, ok := decodeERC20Event(l)
		switch {
		case ok && l.Topics[0] == transferTopicHash:
			out.TokenMoves = append(out.TokenMoves, TokenMove{Token: core.Address(l.Address), From: a, To: b, Amount: amount})
		case ok && l.Topics[0] == approvalTopicHash:
			out.Approvals = append(out.Approvals, ApprovalEvent{Token: core.Address(l.Address), Owner: a, Spender: b, Amount: amount})
		case slices.ContainsFunc(l.Topics, func(t common.Hash) bool { return bytes.Equal(t[12:], sender[:]) }):
			out.OtherSender = append(out.OtherSender, l)
		}
	}
	return out
}

// decodeERC20Event reads the shape that ERC-20 Transfer and Approval share.
func decodeERC20Event(l types.Log) (a, b core.Address, amount *big.Int, ok bool) {
	if len(l.Topics) != 3 || len(l.Data) != 32 ||
		!bytes.Equal(l.Topics[1][:12], zeroAddressPad[:]) || !bytes.Equal(l.Topics[2][:12], zeroAddressPad[:]) {
		return a, b, nil, false
	}
	copy(a[:], l.Topics[1][12:])
	copy(b[:], l.Topics[2][12:])
	return a, b, new(big.Int).SetBytes(l.Data), true
}

func validateCallsRequest(req CallsRequest, expectedChain core.ChainID) (core.Address, error) {
	if err := expectedChain.Validate(); err != nil {
		return core.Address{}, fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	from := req.From
	if from.IsZero() && len(req.Calls) > 0 {
		from = req.Calls[0].From
	}
	switch {
	case from.IsZero():
		return core.Address{}, fmt.Errorf("%w: missing sender", ErrInvalidRequest)
	case len(req.Calls) == 0 && req.Next == nil:
		return core.Address{}, fmt.Errorf("%w: no calls", ErrInvalidRequest)
	case req.Head.Hash == (common.Hash{}):
		return core.Address{}, fmt.Errorf("%w: missing pinned head", ErrInvalidRequest)
	case req.FeeCapWei != nil && req.FeeCapWei.Sign() < 0:
		return core.Address{}, fmt.Errorf("%w: negative fee cap", ErrInvalidRequest)
	case slices.Contains(req.Tokens, core.Address{}) || slices.Contains(req.Watch, core.Address{}):
		return core.Address{}, fmt.Errorf("%w: zero address in tokens or watch", ErrInvalidRequest)
	}
	for _, c := range req.Credits {
		if !slices.Contains(req.Tokens, c.Token) || c.Amount == nil || c.Amount.Sign() <= 0 {
			return core.Address{}, fmt.Errorf("%w: a credit names a token outside Tokens or no amount", ErrInvalidRequest)
		}
	}
	return from, validateCalls(req.Calls, expectedChain, from, 0)
}

// validateCalls checks one batch that follows executed calls already run in the session.
func validateCalls(batch []chain.Payload, expectedChain core.ChainID, from core.Address, executed int) error {
	if executed+len(batch) > MaxCalls {
		return fmt.Errorf("%w: more than %d calls", ErrInvalidRequest, MaxCalls)
	}
	for i, call := range batch {
		if call.ChainID != expectedChain || call.From != from || call.To.IsZero() {
			return fmt.Errorf("%w: call %d has the wrong chain or sender, or no target", ErrInvalidRequest, executed+i)
		}
	}
	return nil
}

func callsAccounts(from core.Address, watch []core.Address) []core.Address {
	accounts := []core.Address{from}
	for _, account := range watch {
		if !slices.Contains(accounts, account) {
			accounts = append(accounts, account)
		}
	}
	return accounts
}
