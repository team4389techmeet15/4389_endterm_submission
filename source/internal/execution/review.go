// Package execution coordinates prepared wallet approvals and chain settlement.
package execution

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"time"

	"accesslayer/internal/attempt"
	"accesslayer/internal/chain"
	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/decode"
	"accesslayer/internal/chain/disclose"
	"accesslayer/internal/chain/preflight"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/permission"
	"accesslayer/internal/record"
	"accesslayer/internal/walletbridge"
)

// ShortfallError is ErrInsufficientBalance with the asset and how much more of it the
// sender needs.
type ShortfallError = preflight.ShortfallError

var (
	ErrReviewChanged       = errors.New("execution: review changed or was not confirmed")
	ErrReviewExpired       = errors.New("execution: review expired")
	ErrDispatchBusy        = errors.New("execution: sender nonce already has an active dispatch")
	ErrInvalidEvidence     = errors.New("execution: validated intent evidence is required")
	ErrInsufficientBalance = preflight.ErrInsufficient
	ErrUnsafeRecipient     = preflight.ErrRecipient
	ErrSenderContractCode  = preflight.ErrSenderCode
	ErrUnsupportedAsset    = preflight.ErrAsset
	ErrInvalidBatch        = preflight.ErrBatch
	// ErrFeesRose means only the fee quote rose since the review, so a fresh
	// review of the same payments can go ahead.
	ErrFeesRose = errors.New("execution: fees rose since the review")
	// ErrTxClaimed means another payment or call action holds the transaction, so a
	// payment or call that the wallet reported as not sent cannot take it.
	ErrTxClaimed   = errors.New("execution: another payment or call holds the transaction")
	ErrQuoteStale  = errors.New("execution: swap quote is behind the chain")
	ErrSwapCall    = errors.New("execution: swap call is not the swap asked for")
	ErrSwapNoRoute = errors.New("execution: the V2 router has no pool with enough liquidity for the swap")
	// ErrNonceChanged means the sender's latest nonce is no longer the reviewed nonce, so
	// another transaction went out after the review.
	ErrNonceChanged = errors.New("execution: the sender's nonce changed since the review")
	// ErrNameChanged means an ENS name of the review resolves to another address now.
	ErrNameChanged = errors.New("execution: an ENS name resolves to another address since the review")
)

// SwapWindow is how long after its quote's block a V2 swap may be mined.
// ponytail: fixed window; make it a user setting if users need one.
const SwapWindow = 20 * 60

// SwapSlippageBps is how far below the quote a swap's minimum may be, and
// MaxQuoteLag how many blocks the quote may be behind the head.
// ponytail: fixed slippage; make it a user setting if users need one.
const (
	SwapSlippageBps = 50
	MaxQuoteLag     = 10
)

// stethRounding tells the user that the effect check lets a stETH payment credit the
// recipient up to 2 wei less than its amount (sim.IsStETH).
var stethRounding = sim.Warning{Code: "steth_rounding", Message: "The amount received can be up to 2 wei less."}

// FeesRoseError carries the reviewed quote and the fresh one.
type FeesRoseError struct {
	Old, New attempt.FeeQuote
}

func (e *FeesRoseError) Error() string { return ErrFeesRose.Error() }

func (e *FeesRoseError) Is(target error) bool { return target == ErrFeesRose }

// RevertError is sim.ErrReverted for a review. FailedCallIndex counts the review's calls
// from 1 in the order the review lists them, and is 0 when the simulator could not name the
// call. Reason is the closed code of the revert data (DA-76); the data itself stays in sim.
type RevertError struct {
	FailedCallIndex int
	Reason          sim.RevertReason
}

func (e *RevertError) Error() string {
	return fmt.Sprintf("execution: call %d of the review reverted (%s)", e.FailedCallIndex, e.Reason)
}

func (e *RevertError) Unwrap() error { return sim.ErrReverted }

// reverted turns the revert of a simulation into a RevertError and keeps any other error.
// The simulator counts the calls of what it ran from zero, in the order the review keeps:
// the transfers of a batch, the approval and swap of a sale, or the calls of a call batch
// with its added revokes.
func reverted(err error) error {
	var rev *sim.CallRevertError
	if !errors.As(err, &rev) {
		return err
	}
	return &RevertError{FailedCallIndex: max(rev.Index+1, 0), Reason: sim.DecodeRevert(rev.Data)}
}

type Member struct {
	Record   record.Snapshot
	Evidence [32]byte
	IntentID string
	Warnings []string
	// ENSName is the name the user gave for the recipient. Dispatch resolves it again.
	ENSName string `json:",omitempty"`
	// Swap, when set, sells the payment's ETH to the router at Payment.To.
	Swap *Swap `json:",omitempty"`
}

// Swap is a Uniswap V2 router call for a sale of ETH for Token, built by
// QuoteV2: Data carries MinOut and Deadline, and Quote is the router's
// getAmountsOut at Block.
type Swap struct {
	Token         core.Address
	Data          []byte
	Block         uint64
	Quote, MinOut core.Units
	Deadline      uint64 `json:",omitempty"`
	// Sell makes this a sale of the payment's Token for ETH: Data is the
	// router's swapExactTokensForETH, sent in one atomic batch after an
	// approval of exactly the amount sold. Quote and MinOut are in wei.
	// Otherwise it is a sale of ETH for Token (swapExactETHForTokens).
	Sell bool `json:",omitempty"`
}

type Review struct {
	ID         string
	Members    []Member
	Payload    chain.Payload
	Nonce      uint64
	Head       read.Head
	FeeCap     core.Units
	Quote      attempt.FeeQuote
	Mode       sim.Mode
	Warnings   []sim.Warning
	Recipients map[core.Address]bool
	Amsterdam  bool
	Public     []disclose.Field
	CreatedAt  time.Time
	// Details is what the review card shows. It sits inside the risk hash, so
	// the confirmed hash names the calls and balance changes the user saw.
	Details *sim.ReviewDetails `json:",omitempty"`
	// ExplicitFeeCap says the user set FeeCap. Otherwise FeeCap is the network
	// fee of the quote, which a fresh quote may exceed.
	ExplicitFeeCap bool `json:",omitempty"`
}

func (r Review) RiskHash() [32]byte {
	data, err := json.Marshal(r)
	if err != nil {
		return [32]byte{}
	}
	return sha256.Sum256(data)
}

func (r Review) Expired(now time.Time) bool {
	return r.CreatedAt.IsZero() || now.Before(r.CreatedAt) || now.Sub(r.CreatedAt) >= attempt.StaleAfter
}

type Coordinator struct {
	Store     Store
	Reader    *read.Reader
	Registry  registry.Registry
	Simulator sim.Simulator
	Observer  Observer
	Amsterdam bool
	// ResolveName resolves an ENS name for Recheck and BeginDispatch. A member with a name
	// needs it, and a changed address refuses with ErrNameChanged.
	ResolveName func(ctx context.Context, name string) (core.Address, error)
	// Calls, CallSimulator and Protocols serve single typed calls (calls.go).
	Calls         CallStore
	CallSimulator sim.CallsSimulator
	Protocols     registry.Protocols
	// MaxCallFeeCap bounds simulated network fees for DeFi calls and call batches
	// (defaults to DefaultMaxCallFeeCap when zero).
	MaxCallFeeCap core.Units
}

type Store interface {
	SaveExecutionReview(context.Context, Review) error
	GetExecutionReview(context.Context, string) (Review, error)
	ConfirmExecutionReview(context.Context, string, [32]byte, time.Time) error
	IsReviewConfirmed(context.Context, string, [32]byte, time.Time) (bool, error)
	BeginExecution(context.Context, Dispatch, time.Time) error
	GetExecution(context.Context, string) (Dispatch, error)
	BindExecutionOperation(context.Context, string, string) error
	ExecutionForOperation(context.Context, string) (string, error)
	// ApplyExecution writes after while the stored dispatch still equals before. A
	// closed dispatch that would track again returns ErrTxClaimed while another payment
	// or call action holds its transaction, and ErrDispatchBusy while another one is
	// active at its nonce.
	ApplyExecution(context.Context, Dispatch, Dispatch, *Receipt) error
	// CloseExecution writes after, which no longer tracks, with the rules of
	// ApplyExecution, and in the same write watches its nonce until the given Unix
	// millisecond. Zero ends the watch.
	CloseExecution(context.Context, Dispatch, Dispatch, int64) error
}

// Prepare expects payments already validated by the local intent layer. It saves the review.
func (c *Coordinator) Prepare(ctx context.Context, members []Member, feeCap core.Units, now time.Time) (Review, error) {
	review, err := c.Simulate(ctx, members, feeCap, now)
	if err != nil {
		return Review{}, err
	}
	if err := c.Store.SaveExecutionReview(ctx, review); err != nil {
		return Review{}, err
	}
	return review, nil
}

// Simulate runs the preflight and simulation of Prepare and returns the review without
// saving anything, for a tool that explains a payment or saves a draft only on success.
func (c *Coordinator) Simulate(ctx context.Context, members []Member, feeCap core.Units, now time.Time) (Review, error) {
	id, err := core.NewCorrelationID()
	if err != nil {
		return Review{}, err
	}
	return c.prepare(ctx, string(id), members, feeCap, now)
}

func (c *Coordinator) prepare(ctx context.Context, id string, members []Member, feeCap core.Units, now time.Time) (Review, error) {
	if len(members) == 0 || len(members) > record.MaxBatchSize || now.IsZero() {
		return Review{}, ErrInvalidEvidence
	}
	review := Review{
		ID: id, Members: append([]Member(nil), members...), FeeCap: feeCap,
		CreatedAt: now, Recipients: make(map[core.Address]bool), Amsterdam: c.Amsterdam,
	}
	records := make([]record.Record, len(members))
	payments := make([]chain.Payment, len(members))
	disclosures := make([]disclose.Payment, len(members))
	var swapPayload chain.Payload
	for i, member := range members {
		r := member.Record
		if member.Evidence == ([32]byte{}) || r.Mode == record.ModeDelegated || r.DispatchStarted || r.BatchID != "" {
			return Review{}, ErrInvalidEvidence
		}
		rec, err := record.Restore(r)
		if err != nil {
			return Review{}, err
		}
		var payload chain.Payload
		if member.Swap != nil {
			if len(members) != 1 {
				return Review{}, ErrInvalidBatch
			}
			sw := *member.Swap
			if payload, err = c.readSwap(r.Payment, &sw); err != nil {
				return Review{}, err
			}
			review.Members[i].Swap, swapPayload = &sw, payload
		} else if payload, err = build.Transfer(r.Payment); err != nil {
			return Review{}, err
		}
		if r.State != record.Proposed {
			return Review{}, ErrReviewChanged
		}
		if rec, err = rec.Ready(r.Payment, payload.Hash()); err != nil {
			return Review{}, err
		}
		payments[i] = r.Payment
		disclosures[i] = disclose.Payment{Native: r.Payment.IsNative(), Amsterdam: c.Amsterdam}
		records[i] = rec
		review.Members[i].Record = rec.Snapshot()
	}
	var result sim.Result
	var err error
	// With no cap from the user the simulation and the quote check use the default call fee
	// cap (1 ETH), as DeFi calls do, so a hostile or broken quote cannot pass by being
	// compared with itself.
	capWei := c.callFeeCap().BigInt()
	if !feeCap.IsZero() {
		capWei = feeCap.BigInt()
	}
	if len(payments) == 1 {
		p := payments[0]
		req := sim.Request{Payment: p, Registry: c.Registry, FeeCapWei: capWei}
		var checked preflight.Result
		if sw := review.Members[0].Swap; sw != nil {
			checked, err = preflight.PrepareSwap(ctx, c.Reader, c.Registry, p, swapPayload)
			// The quote must be near the head, and a V2 swap's deadline at least a
			// minute after the head.
			if err == nil && sw.Block+MaxQuoteLag < checked.Head.Number {
				err = ErrQuoteStale
			}
			if err == nil && sw.Deadline != 0 && checked.Head.TimeUnix+60 > sw.Deadline {
				err = ErrQuoteStale
			}
			req.Swap = &sim.Swap{Token: sw.Token, MinOut: sw.MinOut.BigInt(), Sell: sw.Sell}
		} else {
			checked, err = preflight.Prepare(ctx, c.Reader, c.Registry, p)
		}
		if err != nil {
			return Review{}, err
		}
		review.Payload, review.Head, review.Nonce = checked.Payload, checked.Head, checked.Nonce
		review.Recipients[p.To] = len(checked.RecipientCode) > 0
		review.Public = disclose.Public(disclosures[0])
		req.Prepared = checked
		result, err = c.Simulator.Simulate(ctx, req)
		if err != nil {
			return Review{}, reverted(err)
		}
	} else {
		if err := record.BatchEligible(records); err != nil {
			return Review{}, err
		}
		for i, rec := range records {
			rec, err := rec.AttachBatch(id)
			if err != nil {
				return Review{}, err
			}
			review.Members[i].Record = rec.Snapshot()
		}
		from := payments[0].From
		checked, err := preflight.CheckBatch(ctx, c.Reader, c.Registry, from, payments)
		if err != nil {
			return Review{}, err
		}
		review.Payload, review.Head, review.Nonce = checked.Payload, checked.Head, checked.Nonce
		review.Public = disclose.PublicBatch(disclosures, c.Amsterdam, !checked.SenderDelegated)
		result, err = c.Simulator.SimulateBatch(ctx, sim.BatchRequest{
			Payments: payments, Prepared: checked, Registry: c.Registry, FeeCapWei: capWei,
		})
		if err != nil {
			return Review{}, reverted(err)
		}
		for _, p := range payments {
			review.Recipients[p.To] = len(result.Effects.RecipientsBefore[p.To].Code) > 0
		}
	}
	if len(result.Differences) != 0 {
		return Review{}, sim.ErrEffects
	}
	if result.BlockHash != review.Head.Hash || result.BlockNumber != review.Head.Number {
		// The chain moved during the simulation; a new review can pass.
		return Review{}, fmt.Errorf("%w: %w", ErrReviewChanged, sim.ErrBlockChanged)
	}
	if sw := review.Members[0].Swap; len(payments) == 1 && sw != nil {
		symbol, decimals := payments[0].Asset, payments[0].Decimals
		if !sw.Sell {
			tok, ok := c.Registry.ByAddress(sw.Token)
			if !ok {
				return Review{}, ErrSwapCall
			}
			symbol, decimals = tok.Symbol, tok.Decimals
		}
		review.Details, err = sim.DescribeSwap(review.Payload, payments[0], sim.Swap{Token: sw.Token, Sell: sw.Sell}, symbol, decimals, result.Effects, result.Fees)
	} else {
		review.Details, err = sim.DescribeReview(review.Payload, payments, result.Effects, result.Fees)
	}
	if err != nil {
		return Review{}, err
	}
	review.Mode = result.Mode
	review.Warnings = result.Warnings
	if slices.ContainsFunc(payments, sim.IsStETH) {
		review.Warnings = append(slices.Clone(review.Warnings), stethRounding)
	}
	review.Quote.GasLimit = result.Fees.GasLimit
	review.Quote.MaxFee, err = core.UnitsFromBigInt(result.Fees.MaxFee)
	if err != nil {
		return Review{}, err
	}
	review.Quote.PriorityFee, err = core.UnitsFromBigInt(result.Fees.PriorityFee)
	if err != nil {
		return Review{}, err
	}
	review.ExplicitFeeCap = !feeCap.IsZero()
	if feeCap.IsZero() {
		review.FeeCap, err = core.UnitsFromBigInt(networkFee(review.Quote))
		if err != nil {
			return Review{}, err
		}
	}
	if !validQuote(review.Quote, review.FeeCap) || !review.ExplicitFeeCap && !validQuote(review.Quote, c.callFeeCap()) {
		return Review{}, sim.ErrFeeCapExceeded
	}
	return review, nil
}

// readSwap builds a swap member's payload, reads it strictly as the sale
// asked for through the chain's Uniswap V2 router, and sets sw's minimum.
func (c *Coordinator) readSwap(p chain.Payment, sw *Swap) (chain.Payload, error) {
	v2, ok := c.Registry.V2Venue()
	if !ok || p.To != v2.Router {
		return chain.Payload{}, ErrSwapCall
	}
	return c.readV2Swap(p, sw, v2)
}

// readV2Swap reads a V2 swap member's payload strictly as the sale asked
// for and checks its minimum against the quote QuoteV2 took. The quote is
// not in the call, so it comes from sw, which only QuoteV2 fills.
func (c *Coordinator) readV2Swap(p chain.Payment, sw *Swap, v registry.V2Venue) (chain.Payload, error) {
	if sw.Quote.IsZero() || p.IsNative() != !sw.Sell || (sw.Sell && p.Token != sw.Token) {
		return chain.Payload{}, ErrSwapCall
	}
	payload := chain.Payload{ChainID: p.ChainID, From: p.From, To: p.To, Value: p.Amount, Data: sw.Data}
	var got decode.V2Swap
	var diffs []string
	if sw.Sell {
		payload.Value = core.Units{}
		got, diffs = decode.ReadV2Sell(payload.To, payload.Value, payload.Data, v, sw.Token, p.From, p.Amount)
	} else {
		got, diffs = decode.ReadV2Swap(payload.To, payload.Value, payload.Data, v, sw.Token, p.From)
	}
	if len(diffs) != 0 {
		return chain.Payload{}, fmt.Errorf("%w: %s", ErrSwapCall, strings.Join(diffs, "; "))
	}
	quote := sw.Quote.BigInt()
	floor := new(big.Int).Mul(quote, big.NewInt(10_000-SwapSlippageBps))
	floor.Quo(floor, big.NewInt(10_000))
	if got.MinOut.Cmp(floor) < 0 || got.MinOut.Cmp(quote) > 0 {
		return chain.Payload{}, fmt.Errorf("%w: minimum not within %d bps below the quote", ErrSwapCall, SwapSlippageBps)
	}
	var err error
	if sw.MinOut, err = core.UnitsFromBigInt(got.MinOut); err != nil {
		return chain.Payload{}, err
	}
	sw.Deadline = got.Deadline
	if sw.Sell {
		return SellBatch(p, payload)
	}
	return payload, nil
}

// SellBatch is the transaction a token sale signs: one atomic EIP-7702 /
// ERC-7821 batch from the sender that approves the router for exactly the
// amount sold, then calls the router. If the sale fails, the approval is
// undone with it.
func SellBatch(p chain.Payment, sell chain.Payload) (chain.Payload, error) {
	approve, err := SellApproval(p)
	if err != nil {
		return chain.Payload{}, err
	}
	return build.Batch(p.ChainID, p.From, []chain.Payload{approve, sell})
}

// SellApproval is the approve(router, amount) call on the token sold.
func SellApproval(p chain.Payment) (chain.Payload, error) {
	data, err := build.ApproveCall(p.To, p.Amount)
	if err != nil {
		return chain.Payload{}, ErrSwapCall
	}
	return chain.Payload{ChainID: p.ChainID, From: p.From, To: p.Token, Data: data}, nil
}

// QuoteV2 quotes a sale of p.Amount wei of ETH for token on the chain's
// Uniswap V2 router at the latest canonical block, and builds the call:
// at least the quote less SwapSlippageBps, paid to p.From, by SwapWindow
// after that block. Prepare then reads the call back strictly, and the
// simulation checks that the sender gets at least the minimum.
func (c *Coordinator) QuoteV2(ctx context.Context, p chain.Payment, token core.Address) (Swap, error) {
	v, ok := c.Registry.V2Venue()
	sell := !p.IsNative()
	if !ok || p.To != v.Router || !c.Registry.IsTokenContract(token) || c.Reader == nil || (sell && p.Token != token) {
		return Swap{}, ErrSwapCall
	}
	pathIn, pathOut := v.WETH, token
	if sell {
		pathIn, pathOut = token, v.WETH
	}
	call, err := build.V2AmountsOutCall(p.Amount, pathIn, pathOut)
	if err != nil {
		return Swap{}, ErrSwapCall
	}
	var ret []byte
	head, err := c.Reader.RunPass(ctx, func(ctx context.Context, pass *read.ReadPass) error {
		var callErr error
		ret, callErr = pass.CallContract(ctx, v.Router, call)
		return callErr
	})
	if errors.Is(err, read.ErrReverted) {
		// The router reverts when the pair does not exist or is empty.
		return Swap{}, ErrSwapNoRoute
	}
	if err != nil {
		return Swap{}, err
	}
	quote, err := decode.V2AmountsOut(ret, p.Amount)
	if err != nil {
		return Swap{}, err
	}
	minOut := new(big.Int).Mul(quote, big.NewInt(10_000-SwapSlippageBps))
	minOut.Quo(minOut, big.NewInt(10_000))
	if minOut.Sign() == 0 {
		return Swap{}, ErrSwapNoRoute
	}
	sw := Swap{Token: token, Block: head.Number, Deadline: head.TimeUnix + SwapWindow, Sell: sell}
	if sw.Quote, err = core.UnitsFromBigInt(quote); err != nil {
		return Swap{}, err
	}
	if sw.MinOut, err = core.UnitsFromBigInt(minOut); err != nil {
		return Swap{}, err
	}
	if sell {
		sw.Data, err = build.V2SellCall(p.Amount, sw.MinOut, token, v.WETH, p.From, sw.Deadline)
	} else {
		sw.Data, err = build.V2SwapCall(sw.MinOut, v.WETH, token, p.From, sw.Deadline)
	}
	if err != nil {
		return Swap{}, ErrSwapCall
	}
	return sw, nil
}

func validQuote(q attempt.FeeQuote, cap core.Units) bool {
	if q.GasLimit == 0 || q.GasLimit > 1<<24 || q.MaxFee.IsZero() || q.PriorityFee.Cmp(q.MaxFee) > 0 || cap.IsZero() {
		return false
	}
	return networkFee(q).Cmp(cap.BigInt()) <= 0
}

func networkFee(q attempt.FeeQuote) *big.Int {
	return new(big.Int).Mul(q.MaxFee.BigInt(), new(big.Int).SetUint64(q.GasLimit))
}

// ConfirmReview binds the explicit local confirmation to the displayed review.
func (c *Coordinator) ConfirmReview(ctx context.Context, id string, riskHash [32]byte, now time.Time) error {
	return c.Store.ConfirmExecutionReview(ctx, id, riskHash, now)
}

// Recheck is the fast check before the native wallet dialog (the dispatch decision of
// 2026-11-26): the review is younger than attempt.StaleAfter, each member's evidence is
// unchanged, each ENS name still resolves to the reviewed recipient, and the sender's latest
// nonce equals the reviewed nonce. It runs no simulation and writes nothing.
func (c *Coordinator) Recheck(ctx context.Context, review Review, evidence func(context.Context, Member) ([32]byte, error), now time.Time) error {
	if review.Expired(now) {
		return ErrReviewExpired
	}
	if err := checkEvidence(ctx, review, evidence); err != nil {
		return err
	}
	if err := c.checkNames(ctx, review); err != nil {
		return err
	}
	return c.checkNonce(ctx, review)
}

// BeginDispatch checks that the review is younger than attempt.StaleAfter, that each
// member's evidence is unchanged, that each ENS name still resolves to the reviewed
// recipient (spec 10.3) and that the sender's latest nonce still equals the reviewed nonce,
// then the store atomically claims the approval and the nonce. It does not simulate again:
// the wallet shows the final transaction, and the user can still reject it.
func (c *Coordinator) BeginDispatch(
	ctx context.Context,
	id string,
	wallet *permission.Wallet,
	evidence func(context.Context, Member) ([32]byte, error),
	clock func() time.Time,
) (Dispatch, error) {
	review, err := c.Store.GetExecutionReview(ctx, id)
	if err != nil {
		return Dispatch{}, err
	}
	if review.Expired(clock()) {
		return Dispatch{}, ErrReviewExpired
	}
	if err := checkEvidence(ctx, review, evidence); err != nil {
		return Dispatch{}, err
	}
	if err := c.checkNames(ctx, review); err != nil {
		return Dispatch{}, err
	}
	if err := c.checkNonce(ctx, review); err != nil {
		return Dispatch{}, err
	}
	now := clock()
	risk := review.RiskHash()
	intentMatched := evidence != nil && len(review.Members) > 0
	simPassed := review.Mode != "" && validQuote(review.Quote, review.FeeCap)
	riskConfirmed := false
	if risk != ([32]byte{}) {
		confirmed, err := c.Store.IsReviewConfirmed(ctx, review.ID, risk, now)
		if err != nil {
			return Dispatch{}, err
		}
		riskConfirmed = confirmed
	}
	contactUnchanged := intentMatched
	members := make([]permission.BatchMember, len(review.Members))
	for i, member := range review.Members {
		r := member.Record
		memberMatched := intentMatched && member.Evidence != ([32]byte{})
		manualOnly := r.Mode != record.ModeDelegated
		members[i] = permission.BatchMember{
			RecordID: r.ID, Revision: r.Revision, Payment: r.Payment,
			PayloadHash: r.PayloadHash, RiskHash: risk, IntentMatched: memberMatched,
			RiskConfirmed: riskConfirmed, ContactUnchanged: contactUnchanged && memberMatched, ManualOnly: manualOnly,
		}
	}
	dispatch := Dispatch{Review: review, StartedAt: now, Version: 1}
	mode, batchID := permission.Manual, ""
	if len(review.Members) > 1 {
		mode, batchID = permission.ManualBatch, id
	}
	for _, member := range review.Members {
		rec, err := record.Restore(member.Record)
		if err != nil {
			return Dispatch{}, err
		}
		memberMatched := intentMatched && member.Evidence != ([32]byte{})
		input := permission.Input{
			Mode: mode, BatchID: batchID, Payment: member.Record.Payment,
			RecordID: member.Record.ID, Revision: member.Record.Revision,
			PayloadHash: review.Payload.Hash(), RiskHash: risk, IntentMatched: memberMatched,
			SimulationPassed: simPassed, RiskConfirmed: riskConfirmed, ContactUnchanged: contactUnchanged && memberMatched,
			Wallet: wallet, BatchMembers: members, Now: now,
		}
		decision := permission.Evaluate(input)
		if !decision.Matches(input) {
			return Dispatch{}, fmt.Errorf("execution: permission denied (%s)", decision.Reason)
		}
		a, err := attempt.New(id+"/"+member.Record.ID, rec, decision, review.Quote, review.CreatedAt)
		if err != nil {
			return Dispatch{}, err
		}
		a, err = a.BeginWallet()
		if err != nil {
			return Dispatch{}, err
		}
		started, err := rec.MarkDispatchStarted()
		if err != nil {
			return Dispatch{}, err
		}
		dispatch.Attempts = append(dispatch.Attempts, a.Snapshot())
		dispatch.Records = append(dispatch.Records, started.Snapshot())
	}
	if err := c.Store.BeginExecution(ctx, dispatch, now); err != nil {
		return Dispatch{}, err
	}
	return dispatch, nil
}

// checkEvidence requires each member's current evidence to equal the reviewed evidence.
func checkEvidence(ctx context.Context, review Review, evidence func(context.Context, Member) ([32]byte, error)) error {
	if evidence == nil {
		return ErrInvalidEvidence
	}
	for _, member := range review.Members {
		current, err := evidence(ctx, member)
		if err != nil {
			return err
		}
		if current != member.Evidence {
			return ErrReviewChanged
		}
	}
	return nil
}

// checkNames requires each ENS name of the review to resolve to its member's recipient.
func (c *Coordinator) checkNames(ctx context.Context, review Review) error {
	for _, member := range review.Members {
		if member.ENSName == "" {
			continue
		}
		if c.ResolveName == nil {
			return ErrReviewChanged
		}
		addr, err := c.ResolveName(ctx, member.ENSName)
		if err != nil {
			return err
		}
		if addr != member.Record.Payment.To {
			return ErrNameChanged
		}
	}
	return nil
}

// checkNonce requires the sender's latest nonce at the head to equal the reviewed nonce.
func (c *Coordinator) checkNonce(ctx context.Context, review Review) error {
	if c.Reader == nil {
		return ErrReviewChanged
	}
	var nonce uint64
	if _, err := c.Reader.RunPass(ctx, func(ctx context.Context, pass *read.ReadPass) error {
		var err error
		nonce, err = pass.Nonce(ctx, review.Payload.From)
		return err
	}); err != nil {
		return err
	}
	if nonce != review.Nonce {
		return ErrNonceChanged
	}
	return nil
}

// WalletCalls constructs the bridge operations from the exact reviewed payments.
func (d Dispatch) WalletCalls() (*walletbridge.SignTxRequest, *walletbridge.SendBatchRequest, error) {
	payload := d.Review.Payload
	if m := d.Review.Members; len(m) == 1 && m[0].Swap != nil && m[0].Swap.Sell {
		// approve(router, exact amount) then swapExactTokensForETH, as one
		// atomic EIP-5792 batch: one wallet confirmation.
		p := m[0].Record.Payment
		approve, err := SellApproval(p)
		if err != nil {
			return nil, nil, err
		}
		summary := walletbridge.CallSummary{
			Asset: p.Asset, Recipient: p.To.Checksum(), Amount: p.Amount.String(),
			Token: p.Token.Checksum(), Decimals: p.Decimals,
		}
		approveSummary, sellSummary := summary, summary
		approveSummary.Kind, sellSummary.Kind = "approve", "sell"
		sellLeg := chain.Payload{ChainID: p.ChainID, From: p.From, To: p.To, Value: core.ZeroUnits(), Data: m[0].Swap.Data}
		rebuilt, err := build.Batch(payload.ChainID, payload.From, []chain.Payload{approve, sellLeg})
		if err != nil || rebuilt.Hash() != payload.Hash() {
			return nil, nil, ErrReviewChanged
		}
		return nil, &walletbridge.SendBatchRequest{From: payload.From.Checksum(), ChainID: payload.ChainID, Calls: []walletbridge.BatchCallSpec{
			{To: approve.To.Checksum(), Data: approve.Data, Summary: approveSummary},
			{To: p.To.Checksum(), Data: m[0].Swap.Data, Summary: sellSummary},
		}}, nil
	}
	if m := d.Review.Members; len(m) == 1 && m[0].Swap != nil {
		return &walletbridge.SignTxRequest{
			From: payload.From.Checksum(), ChainID: payload.ChainID,
			To: payload.To.Checksum(), ValueWei: payload.Value, Data: payload.Data,
			Summary: walletbridge.CallSummary{
				Kind: "swap", Asset: "ETH", Recipient: payload.To.Checksum(), Amount: payload.Value.String(),
				Token: m[0].Swap.Token.Checksum(), Decimals: 18,
			},
		}, nil, nil
	}
	var calls []walletbridge.BatchCallSpec
	var legPayloads []chain.Payload
	for _, record := range d.Records {
		payment := record.Payment
		leg, err := build.Transfer(payment)
		if err != nil {
			return nil, nil, err
		}
		legPayloads = append(legPayloads, leg)
		summary := walletbridge.CallSummary{
			Kind: "eth", Asset: payment.Asset, Recipient: payment.To.Checksum(),
			Amount: payment.Amount.String(), Decimals: payment.Decimals,
		}
		if !payment.IsNative() {
			summary.Kind, summary.Token = "erc20", payment.Token.Checksum()
		}
		calls = append(calls, walletbridge.BatchCallSpec{To: leg.To.Checksum(), ValueWei: leg.Value, Data: leg.Data, Summary: summary})
	}
	if len(calls) == 1 {
		if legPayloads[0].Hash() != payload.Hash() {
			return nil, nil, ErrReviewChanged
		}
		leg := calls[0]
		return &walletbridge.SignTxRequest{
			From: payload.From.Checksum(), ChainID: payload.ChainID,
			To: leg.To, ValueWei: leg.ValueWei, Data: leg.Data, Summary: leg.Summary,
		}, nil, nil
	}
	if len(calls) < 2 || len(calls) > record.MaxBatchSize {
		return nil, nil, ErrReviewChanged
	}
	rebuilt, err := build.Batch(payload.ChainID, payload.From, legPayloads)
	if err != nil || rebuilt.Hash() != payload.Hash() {
		return nil, nil, ErrReviewChanged
	}
	return nil, &walletbridge.SendBatchRequest{From: payload.From.Checksum(), ChainID: payload.ChainID, Calls: calls}, nil
}
