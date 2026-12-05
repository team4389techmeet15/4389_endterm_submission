// Package sim provides dual-backend pre-approval transaction simulation over
// capability-bound egress handles:
//   - AnvilSimulator (ModeAnvilFork): primary independent local EVM simulation
//     on a loopback Anvil node (forked via Layer 1 relay on Sepolia, or
//     snapshot/reverted on local Devnet).
//   - RPCV1Simulator (ModeRPCSimulateV1): explicit opt-in fallback using
//     eth_simulateV1 over a read-only PurposeSim chain/rpc client, carrying a
//     mandatory RPC_TRUSTED_SIMULATION warning.
//
// Simulation never skips verification, never holds private keys, and never
// invokes os/exec or net/http directly.
package sim

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/decode"
	"accesslayer/internal/chain/preflight"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/core"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
)

// Mode identifies the backend that executed a simulation.
type Mode string

const (
	// ModeAnvilFork is the primary local Anvil EVM simulation backend.
	ModeAnvilFork Mode = "anvil_fork"
	// ModeRPCSimulateV1 is the explicit user opt-in remote eth_simulateV1 fallback.
	ModeRPCSimulateV1 Mode = "rpc_simulate_v1"
)

const (
	// GasCap is the hard upper bound on simulated and quoted transaction gas limits.
	GasCap uint64 = 1 << 24

	// EIP7702AuthGas is the EIP-7702 PER_EMPTY_ACCOUNT_COST added to the gas
	// estimate when simulating a batch for an EOA that is not yet delegated.
	EIP7702AuthGas uint64 = 25_000

	// WarningCodeRPCTrusted marks results produced by the remote eth_simulateV1 fallback.
	WarningCodeRPCTrusted = "RPC_TRUSTED_SIMULATION"

	// warningMessageRPCTrusted is the mandatory user-facing warning on eth_simulateV1 results.
	warningMessageRPCTrusted = "Simulated by remote RPC (RPC-trusted); start local Anvil for independent local EVM verification."
)

var (
	// ErrInvalidRequest indicates a malformed, incomplete, or payload-mismatched simulation request.
	ErrInvalidRequest = errors.New("sim: invalid simulation request")
	// ErrInvalidEndpoint indicates a nil, non-loopback (for Anvil), or wrong-purpose egress endpoint.
	ErrInvalidEndpoint = errors.New("sim: invalid simulation endpoint")
	// ErrUnavailable indicates the simulation backend or upstream RPC could not complete the run.
	ErrUnavailable = errors.New("sim: simulation unavailable")
	// ErrAnvilUnreachable indicates the configured local Anvil endpoint could not be reached.
	ErrAnvilUnreachable = errors.New("sim: local Anvil is unreachable")
	// ErrAnvilTimeout indicates local Anvil accepted the connection but did not
	// answer in time, usually while it reads fork state from the source chain.
	// It is distinct from ErrAnvilUnreachable: Anvil is running.
	ErrAnvilTimeout = errors.New("sim: local Anvil did not answer in time")
	// ErrSwapNeedsAnvil indicates a swap reached a backend that cannot check
	// swaps; only local Anvil simulates them.
	ErrSwapNeedsAnvil = errors.New("sim: swaps need the local Anvil simulator")
	// ErrRPCFallbackDisabled indicates local Anvil is unavailable and RPC fallback is not enabled.
	ErrRPCFallbackDisabled = errors.New("sim: local Anvil unavailable and RPC eth_simulateV1 fallback is disabled")
	// ErrAnvilNotConfigured indicates no local Anvil simulator is set up.
	ErrAnvilNotConfigured = errors.New("sim: local Anvil simulator is not configured")
	// ErrRelayUnavailable indicates local Anvil is set up, but the loopback relay that
	// gives it the source chain's state is not running.
	ErrRelayUnavailable = errors.New("sim: simulation relay is unavailable")
	// ErrBlockChanged indicates the simulation fork's pinned head disagreed with Prepared.Head.
	ErrBlockChanged = errors.New("sim: pinned block changed")
	// ErrForkChainMismatch indicates the simulation Anvil reports another chain ID than the
	// payment's after the fork reset. It also matches ErrBlockChanged. The usual cause is an
	// Anvil started with --chain-id, which Anvil keeps after anvil_reset to a fork.
	ErrForkChainMismatch = errors.New("sim: simulation Anvil reports a different chain ID")
	// ErrBlockReplaced indicates the pinned block was reorged or the upstream chain switched.
	ErrBlockReplaced = errors.New("sim: pinned block was replaced")
	// ErrGasCap indicates the estimated or buffered gas limit exceeded GasCap.
	ErrGasCap = errors.New("sim: gas limit exceeds cap")
	// ErrFeeCapExceeded indicates MaxTotalFeeWei exceeded the user's RNS-22 FeeCapWei bound.
	ErrFeeCapExceeded = errors.New("sim: maximum fee exceeds configured fee cap")
	// ErrGasFunds indicates the sender lacks enough ETH to cover MaxTotalFeeWei plus value.
	ErrGasFunds = errors.New("sim: insufficient ETH for gas and value")
	// ErrReverted indicates the simulated transaction reverted during estimation or execution.
	ErrReverted = errors.New("sim: transaction reverted")
	// ErrEffects indicates observed balances, nonce, code, gas, or logs differed from expectations.
	ErrEffects = errors.New("sim: unexpected transaction effects")
	// ErrSimulateV1Unsupported indicates the remote RPC does not support eth_simulateV1 (-32601/-32602).
	ErrSimulateV1Unsupported = errors.New("sim: RPC does not support eth_simulateV1")
)

// Warning conveys non-fatal trust or environment caveats attached to a simulation Result.
type Warning struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// DifferenceKind classifies which invariant failed in effect verification.
type DifferenceKind string

const (
	KindSenderETH    DifferenceKind = "sender_eth"
	KindSenderNonce  DifferenceKind = "sender_nonce"
	KindSenderCode   DifferenceKind = "sender_code"
	KindSenderAsset  DifferenceKind = "sender_asset"
	KindSenderTokens DifferenceKind = "sender_tokens"
	KindRecipient    DifferenceKind = "recipient"
	KindLogs         DifferenceKind = "logs"
)

// Difference describes one concrete deviation between expected and observed effects.
// Text may contain addresses and raw values and is kept in Go (never sent verbatim to a model).
type Difference struct {
	Kind DifferenceKind `json:"kind"`
	Text string         `json:"text"`
}

// Kinds returns the deduplicated DifferenceKind values in canonical check order.
func Kinds(diffs []Difference) []DifferenceKind {
	var out []DifferenceKind
	for _, k := range []DifferenceKind{
		KindSenderETH,
		KindSenderNonce,
		KindSenderCode,
		KindSenderAsset,
		KindSenderTokens,
		KindRecipient,
		KindLogs,
	} {
		if slices.ContainsFunc(diffs, func(d Difference) bool { return d.Kind == k }) {
			out = append(out, k)
		}
	}
	return out
}

// FeeQuote captures EIP-1559 fee inputs, gas bounds, actual execution gas, and worst-case fee.
type FeeQuote struct {
	BaseFee           *big.Int `json:"baseFee,omitempty"`
	PriorityFee       *big.Int `json:"priorityFee,omitempty"`
	MaxFee            *big.Int `json:"maxFee,omitempty"`
	GasEstimate       uint64   `json:"gasEstimate,omitempty"`
	GasLimit          uint64   `json:"gasLimit"`
	GasUsed           uint64   `json:"gasUsed"`
	EffectiveGasPrice *big.Int `json:"effectiveGasPrice,omitempty"`
	MaxTotalFeeWei    *big.Int `json:"maxTotalFeeWei,omitempty"`
}

// TransferLog is a strictly decoded ERC-20 or EIP-7708 native ETH Transfer log.
type TransferLog struct {
	Emitter core.Address `json:"emitter"`
	From    core.Address `json:"from"`
	To      core.Address `json:"to"`
	Amount  *big.Int     `json:"amount"`
	IsETH   bool         `json:"isEth,omitempty"`
}

// AccountState captures ETH balance, nonce, bytecode, and registered ERC-20 token balances.
type AccountState struct {
	Address core.Address              `json:"address"`
	ETH     *big.Int                  `json:"eth,omitempty"`
	Nonce   uint64                    `json:"nonce"`
	Code    []byte                    `json:"code,omitempty"`
	Tokens  map[core.Address]*big.Int `json:"tokens,omitempty"`
}

// Effects holds observed before/after account state and decoded Transfer logs.
type Effects struct {
	SenderBefore     AccountState                  `json:"senderBefore"`
	SenderAfter      AccountState                  `json:"senderAfter"`
	FunderBefore     *AccountState                 `json:"funderBefore,omitempty"`
	FunderAfter      *AccountState                 `json:"funderAfter,omitempty"`
	RecipientBefore  *AccountState                 `json:"recipientBefore,omitempty"`
	RecipientAfter   *AccountState                 `json:"recipientAfter,omitempty"`
	RecipientsBefore map[core.Address]AccountState `json:"recipientsBefore,omitempty"`
	RecipientsAfter  map[core.Address]AccountState `json:"recipientsAfter,omitempty"`
	TransferLogs     []TransferLog                 `json:"transferLogs,omitempty"`
	RawLogs          []types.Log                   `json:"-"`
}

// Request describes a single payment (or single delegated payment when Funder is non-zero)
// to simulate against a pinned preflight head.
type Request struct {
	Payment  chain.Payment
	Prepared preflight.Result
	Registry registry.Registry
	// Funder, when non-zero, identifies the delegating owner account for a
	// delegated redemption submitted by Prepared.Payload.From (the session key).
	Funder core.Address
	// FeeCapWei, when non-nil, enforces RNS-22: MaxTotalFeeWei must be <= FeeCapWei.
	FeeCapWei     *big.Int
	CorrelationID core.CorrelationID
	// Swap, when set, makes Prepared.Payload a router call that sells
	// Payment.Amount ETH for Swap.Token; CheckSwap judges its effects.
	Swap *Swap
}

// BatchRequest describes an EIP-7702 / ERC-7821 atomic batch of 2 to 10 payments.
type BatchRequest struct {
	Payments []chain.Payment
	Prepared preflight.BatchResult
	Registry registry.Registry
	// Delegator overrides the EIP-7702 delegator contract when non-zero;
	// defaults to registry.FrameworkAddress(registry.EIP7702StatelessDeleGator).
	Delegator     core.Address
	FeeCapWei     *big.Int
	CorrelationID core.CorrelationID
}

// RedemptionRequest describes 1 to 10 MetaMask Delegation Framework v1.3.0
// redemptions submitted by the session key (Prepared.Payload.From) and funded
// by Funder (the delegating owner account).
type RedemptionRequest struct {
	Payments []chain.Payment
	Prepared preflight.RedemptionResult
	Registry registry.Registry
	// Funder is the delegating owner account whose ETH/tokens fund the payment(s).
	// If zero, inferred from Payments[0].From when all Payments share one owner.
	Funder        core.Address
	FeeCapWei     *big.Int
	CorrelationID core.CorrelationID
}

// Result is the structured outcome of a simulation run.
// When simulation fails with ErrEffects, ErrFeeCapExceeded, or ErrReverted, the
// returned Result still carries observed Fees, Effects, Differences, Warnings,
// and RevertData so callers and audit records can inspect the exact failed check.
type Result struct {
	Mode        Mode         `json:"mode"`
	BlockNumber uint64       `json:"blockNumber"`
	BlockHash   common.Hash  `json:"blockHash"`
	TxHash      common.Hash  `json:"txHash,omitempty"`
	Fees        FeeQuote     `json:"fees"`
	Effects     Effects      `json:"effects"`
	Warnings    []Warning    `json:"warnings,omitempty"`
	Differences []Difference `json:"differences,omitempty"`
	RevertData  []byte       `json:"revertData,omitempty"`
}

// Simulator is the dual-backend simulation contract implemented by
// AnvilSimulator, RPCV1Simulator, and Router.
type Simulator interface {
	Simulate(ctx context.Context, req Request) (Result, error)
	SimulateBatch(ctx context.Context, req BatchRequest) (Result, error)
	SimulateRedemption(ctx context.Context, req RedemptionRequest) (Result, error)
}

type reachabilityProbe interface {
	Reachable(ctx context.Context) error
}

// RouterConfig configures backend selection between primary AnvilSimulator and
// explicit opt-in fallback RPCV1Simulator.
type RouterConfig struct {
	Anvil            Simulator
	RPCV1            Simulator
	AllowRPCFallback bool
	// AllowRPCCalls lets the RPCV1 backend run call sequences too, when AllowRPCFallback is
	// set. Only the mobile app sets it, where no Anvil exists (docs/design/mobile.md, section
	// 4); on desktop call sequences need Anvil.
	AllowRPCCalls bool
	// AnvilProbe optionally overrides reachability probing on Anvil.
	// When nil, Router uses Anvil.Reachable(ctx) if implemented.
	AnvilProbe func(ctx context.Context) error
	// AnvilMissing says why Anvil is nil when it is. Nil means ErrAnvilNotConfigured.
	// It stays in the chain of the error the router returns, so a caller can tell a
	// simulator that is off from one that is set up but cannot be used.
	AnvilMissing error
}

// Router selects AnvilSimulator when configured and reachable, and falls back
// to RPCV1Simulator ONLY when AllowRPCFallback is explicitly true.
// It never falls back on semantic transaction failures (revert, unexpected
// effects, fee cap exceeded, block reorg, invalid request) and never skips simulation.
type Router struct {
	cfg RouterConfig
}

// NewRouter creates a dual-backend simulation Router.
func NewRouter(cfg RouterConfig) *Router {
	return &Router{cfg: cfg}
}

// Simulate dispatches a single payment simulation through the selected backend.
func (r *Router) Simulate(ctx context.Context, req Request) (Result, error) {
	return r.dispatch(ctx, func(s Simulator) (Result, error) {
		return s.Simulate(ctx, req)
	})
}

// SimulateBatch dispatches an EIP-7702 atomic batch simulation through the selected backend.
func (r *Router) SimulateBatch(ctx context.Context, req BatchRequest) (Result, error) {
	return r.dispatch(ctx, func(s Simulator) (Result, error) {
		return s.SimulateBatch(ctx, req)
	})
}

// SimulateRedemption dispatches 1 to 10 delegated grant redemptions through the selected backend.
func (r *Router) SimulateRedemption(ctx context.Context, req RedemptionRequest) (Result, error) {
	return r.dispatch(ctx, func(s Simulator) (Result, error) {
		return s.SimulateRedemption(ctx, req)
	})
}

// SimulateRedemptionBatch dispatches 2 to 10 delegated grant redemptions through the selected backend.
func (r *Router) SimulateRedemptionBatch(ctx context.Context, req RedemptionRequest) (Result, error) {
	if len(req.Payments) < decode.MinBatch || len(req.Payments) > decode.MaxBatch {
		return Result{}, fmt.Errorf("%w: redemption batch requires %d to %d payments", ErrInvalidRequest, decode.MinBatch, decode.MaxBatch)
	}
	return r.SimulateRedemption(ctx, req)
}

func (r *Router) dispatch(ctx context.Context, run func(Simulator) (Result, error)) (Result, error) {
	if r == nil {
		return Result{}, fmt.Errorf("%w: simulator router is nil", ErrUnavailable)
	}
	if r.cfg.Anvil == nil {
		cause := r.cfg.AnvilMissing
		if cause == nil {
			cause = ErrAnvilNotConfigured
		}
		return r.fallbackOrFail(run, cause)
	}

	probe := r.cfg.AnvilProbe
	if probe == nil {
		if p, ok := r.cfg.Anvil.(reachabilityProbe); ok {
			probe = p.Reachable
		}
	}
	if probe != nil {
		if err := probe(ctx); err != nil {
			return r.fallbackOrFail(run, fmt.Errorf("%w: probe failed", ErrAnvilUnreachable))
		}
	}

	res, err := run(r.cfg.Anvil)
	if err != nil && errors.Is(err, ErrAnvilUnreachable) {
		return r.fallbackOrFail(run, fmt.Errorf("%w: lost during the run", ErrAnvilUnreachable))
	}
	return res, err
}

// fallbackOrFail runs the RPC fallback when it is allowed, or fails. cause says
// why Anvil could not be used and stays in the chain of the returned error.
func (r *Router) fallbackOrFail(run func(Simulator) (Result, error), cause error) (Result, error) {
	if !r.cfg.AllowRPCFallback {
		return Result{}, fmt.Errorf(
			"%w: %w: %w; start local Anvil or explicitly enable RPC-trusted eth_simulateV1 fallback",
			ErrUnavailable,
			ErrRPCFallbackDisabled,
			cause,
		)
	}
	if r.cfg.RPCV1 == nil {
		return Result{}, fmt.Errorf(
			"%w: %w; RPC-trusted eth_simulateV1 fallback is enabled, but no RPCV1Simulator is configured",
			ErrUnavailable,
			cause,
		)
	}
	res, err := run(r.cfg.RPCV1)
	if err != nil && errors.Is(err, ErrSwapNeedsAnvil) {
		// The fallback cannot check swaps, so the real problem is Anvil.
		return res, fmt.Errorf("%w: %w", err, cause)
	}
	return res, err
}

// quoteFees computes GasLimit = ceil(1.2 * estimate) capped at GasCap,
// MaxFee = 2*baseFee + priorityFee, and MaxTotalFeeWei = GasLimit * MaxFee.
func quoteFees(baseFee, priorityFee *big.Int, estimate uint64) (FeeQuote, error) {
	return quoteFeesCap(baseFee, priorityFee, estimate, GasCap)
}

// quotePaymentFees is quoteFees with room for the review's High gas speed, which doubles
// the tip: MaxFee = 2*baseFee + 2*priorityFee. Without it, on a chain whose base fee is
// near zero (Sepolia), High's tip hits the reviewed maximum and costs the same as Mid.
func quotePaymentFees(baseFee, priorityFee *big.Int, estimate uint64) (FeeQuote, error) {
	q, err := quoteFees(baseFee, priorityFee, estimate)
	if err != nil {
		return q, err
	}
	q.MaxFee.Add(q.MaxFee, priorityFee)
	if q.MaxFee.BitLen() > 256 {
		return FeeQuote{}, fmt.Errorf("%w: max fee exceeds uint256", ErrUnavailable)
	}
	q.MaxTotalFeeWei.Mul(new(big.Int).SetUint64(q.GasLimit), q.MaxFee)
	return q, nil
}

// quoteFeesCap is quoteFees with an explicit gas cap, for the one caller that needs more
// than GasCap (deploying a Morpho vault, about 31 million gas on Sepolia).
func quoteFeesCap(baseFee, priorityFee *big.Int, estimate, gasCap uint64) (FeeQuote, error) {
	if baseFee == nil || priorityFee == nil || baseFee.Sign() < 0 || priorityFee.Sign() < 0 {
		return FeeQuote{}, fmt.Errorf("%w: invalid base or priority fee", ErrUnavailable)
	}
	if estimate == 0 || estimate > gasCap {
		return FeeQuote{}, ErrGasCap
	}
	limit := (estimate*6 + 4) / 5
	if limit > gasCap {
		return FeeQuote{}, ErrGasCap
	}
	maxFee := new(big.Int).Add(new(big.Int).Lsh(baseFee, 1), priorityFee)
	if maxFee.BitLen() > 256 {
		return FeeQuote{}, fmt.Errorf("%w: max fee exceeds uint256", ErrUnavailable)
	}
	maxTotal := new(big.Int).Mul(new(big.Int).SetUint64(limit), maxFee)
	return FeeQuote{
		BaseFee:        new(big.Int).Set(baseFee),
		PriorityFee:    new(big.Int).Set(priorityFee),
		MaxFee:         maxFee,
		GasEstimate:    estimate,
		GasLimit:       limit,
		MaxTotalFeeWei: maxTotal,
	}, nil
}

// checkFeeCap enforces RNS-22 when feeCapWei is non-nil.
func checkFeeCap(fees FeeQuote, feeCapWei *big.Int) error {
	if feeCapWei == nil {
		return nil
	}
	if feeCapWei.Sign() < 0 {
		return ErrInvalidRequest
	}
	if fees.MaxTotalFeeWei == nil || fees.MaxTotalFeeWei.Cmp(feeCapWei) > 0 {
		return fmt.Errorf("%w: max fee %s wei exceeds cap %s wei", ErrFeeCapExceeded, fees.MaxTotalFeeWei, feeCapWei)
	}
	return nil
}

// eip7702Designator returns the canonical 23-byte EIP-7702 delegation designator
// (0xef0100 || 20-byte delegator address).
func eip7702Designator(delegator core.Address) []byte {
	out := make([]byte, 23)
	out[0], out[1], out[2] = 0xef, 0x01, 0x00
	copy(out[3:23], delegator[:])
	return out
}

// encodeBalanceOf builds the 36-byte ERC-20 balanceOf(address) calldata.
func encodeBalanceOf(owner core.Address) []byte {
	var data [36]byte
	data[0], data[1], data[2], data[3] = 0x70, 0xa0, 0x82, 0x31
	copy(data[16:36], owner[:])
	return data[:]
}

func rpcTrustedWarnings() []Warning {
	return []Warning{{
		Code:    WarningCodeRPCTrusted,
		Message: warningMessageRPCTrusted,
	}}
}

func validateSingleRequest(req Request, expectedChain core.ChainID) error {
	if err := expectedChain.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	if req.Registry.ChainID != expectedChain || req.Payment.ChainID != expectedChain {
		return fmt.Errorf("%w: chain mismatch", ErrInvalidRequest)
	}
	if req.Prepared.Head.Hash == (common.Hash{}) || req.Prepared.Payload.Hash() == ([32]byte{}) {
		return fmt.Errorf("%w: missing prepared head or payload", ErrInvalidRequest)
	}
	if req.FeeCapWei != nil && req.FeeCapWei.Sign() < 0 {
		return fmt.Errorf("%w: negative fee cap", ErrInvalidRequest)
	}
	tok, listed := req.Registry.BySymbol(req.Payment.Asset)
	if !listed || tok.Address != req.Payment.Token || tok.Decimals != req.Payment.Decimals {
		return fmt.Errorf("%w: asset does not match registry", ErrInvalidRequest)
	}
	if req.Payment.From.IsZero() || req.Payment.To.IsZero() {
		return fmt.Errorf("%w: zero sender or recipient", ErrInvalidRequest)
	}
	if req.Swap != nil && req.Swap.Sell {
		// A token sale is a batch the sender sends to itself, carrying no ETH.
		p := req.Prepared.Payload
		if !req.Funder.IsZero() || req.Payment.IsNative() || req.Payment.Token != req.Swap.Token ||
			!req.Registry.IsTokenContract(req.Swap.Token) || req.Swap.MinOut == nil || req.Swap.MinOut.Sign() <= 0 ||
			p.ChainID != expectedChain || p.From != req.Payment.From || p.To != req.Payment.From || !p.Value.IsZero() {
			return fmt.Errorf("%w: token sale does not match its payment", ErrInvalidRequest)
		}
		return nil
	}
	if req.Swap != nil {
		p := req.Prepared.Payload
		if !req.Funder.IsZero() || !req.Payment.IsNative() || !req.Registry.IsTokenContract(req.Swap.Token) ||
			req.Swap.MinOut == nil || req.Swap.MinOut.Sign() <= 0 || p.ChainID != expectedChain ||
			p.From != req.Payment.From || p.To != req.Payment.To || p.Value != req.Payment.Amount {
			return fmt.Errorf("%w: swap does not match its payment", ErrInvalidRequest)
		}
		return nil
	}
	if req.Funder.IsZero() {
		if req.Payment.To == req.Payment.From {
			return fmt.Errorf("%w: self-payment not supported", ErrInvalidRequest)
		}
		if diffs := decode.Compare(req.Prepared.Payload, req.Payment); len(diffs) != 0 {
			return fmt.Errorf("%w: payload mismatch (%s)", ErrInvalidRequest, strings.Join(diffs, ","))
		}
		return nil
	}
	return validateRedemptionPayload(
		req.Prepared.Payload,
		req.Funder,
		[]chain.Payment{req.Payment},
		req.Registry,
		expectedChain,
	)
}

func validateBatchRequest(req BatchRequest, expectedChain core.ChainID) (core.Address, error) {
	if err := expectedChain.Validate(); err != nil {
		return core.Address{}, fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	if req.Registry.ChainID != expectedChain {
		return core.Address{}, fmt.Errorf("%w: chain mismatch", ErrInvalidRequest)
	}
	if req.Prepared.Head.Hash == (common.Hash{}) || req.Prepared.Payload.Hash() == ([32]byte{}) {
		return core.Address{}, fmt.Errorf("%w: missing prepared head or payload", ErrInvalidRequest)
	}
	if req.FeeCapWei != nil && req.FeeCapWei.Sign() < 0 {
		return core.Address{}, fmt.Errorf("%w: negative fee cap", ErrInvalidRequest)
	}
	if len(req.Payments) < decode.MinBatch || len(req.Payments) > decode.MaxBatch {
		return core.Address{}, fmt.Errorf("%w: batch requires %d to %d payments", ErrInvalidRequest, decode.MinBatch, decode.MaxBatch)
	}
	p := req.Prepared.Payload
	if p.ChainID != expectedChain || p.From.IsZero() || p.To != p.From || !p.Value.IsZero() {
		return core.Address{}, fmt.Errorf("%w: invalid batch payload header", ErrInvalidRequest)
	}
	delegator := req.Delegator
	if delegator.IsZero() {
		delegator = registry.FrameworkAddress(registry.EIP7702StatelessDeleGator)
	}
	if delegator.IsZero() {
		return core.Address{}, fmt.Errorf("%w: missing delegator address", ErrInvalidRequest)
	}
	calls, err := decode.Batch(p.Data)
	if err != nil || len(calls) != len(req.Payments) {
		return core.Address{}, fmt.Errorf("%w: invalid batch calldata", ErrInvalidRequest)
	}
	for i, pay := range req.Payments {
		if pay.ChainID != expectedChain || pay.From != p.From || pay.To.IsZero() || pay.To == p.From {
			return core.Address{}, fmt.Errorf("%w: invalid batch payment %d", ErrInvalidRequest, i)
		}
		tok, listed := req.Registry.BySymbol(pay.Asset)
		if !listed || tok.Address != pay.Token || tok.Decimals != pay.Decimals {
			return core.Address{}, fmt.Errorf("%w: batch payment %d asset mismatch", ErrInvalidRequest, i)
		}
		c := calls[i]
		if pay.IsNative() {
			if c.To != pay.To || c.Value != pay.Amount || len(c.Data) != 0 {
				return core.Address{}, fmt.Errorf("%w: batch call %d native mismatch", ErrInvalidRequest, i)
			}
		} else {
			if c.To != pay.Token || !c.Value.IsZero() {
				return core.Address{}, fmt.Errorf("%w: batch call %d token target mismatch", ErrInvalidRequest, i)
			}
			to, amt, err := decode.Transfer(c.Data)
			if err != nil || to != pay.To || amt != pay.Amount {
				return core.Address{}, fmt.Errorf("%w: batch call %d ERC-20 transfer mismatch", ErrInvalidRequest, i)
			}
		}
	}
	return delegator, nil
}

func validateRedemptionRequest(req RedemptionRequest, expectedChain core.ChainID) (core.Address, error) {
	if err := expectedChain.Validate(); err != nil {
		return core.Address{}, fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	if req.Registry.ChainID != expectedChain {
		return core.Address{}, fmt.Errorf("%w: chain mismatch", ErrInvalidRequest)
	}
	if req.Prepared.Head.Hash == (common.Hash{}) || req.Prepared.Payload.Hash() == ([32]byte{}) {
		return core.Address{}, fmt.Errorf("%w: missing prepared head or payload", ErrInvalidRequest)
	}
	if req.FeeCapWei != nil && req.FeeCapWei.Sign() < 0 {
		return core.Address{}, fmt.Errorf("%w: negative fee cap", ErrInvalidRequest)
	}
	if len(req.Payments) == 0 || len(req.Payments) > decode.MaxBatch {
		return core.Address{}, fmt.Errorf("%w: redemption requires 1 to %d payments", ErrInvalidRequest, decode.MaxBatch)
	}
	funder := req.Funder
	if funder.IsZero() {
		funder = req.Payments[0].From
	}
	if err := validateRedemptionPayload(req.Prepared.Payload, funder, req.Payments, req.Registry, expectedChain); err != nil {
		return core.Address{}, err
	}
	return funder, nil
}

func validateRedemptionPayload(
	payload chain.Payload,
	funder core.Address,
	payments []chain.Payment,
	reg registry.Registry,
	expectedChain core.ChainID,
) error {
	session := payload.From
	dm := registry.FrameworkAddress(registry.DelegationManager)
	if funder.IsZero() || session.IsZero() || session == funder ||
		payload.ChainID != expectedChain || payload.To != dm || !payload.Value.IsZero() {
		return fmt.Errorf("%w: invalid redemption payload header", ErrInvalidRequest)
	}
	reds, err := decode.RedeemAll(payload.Data)
	if err != nil || len(reds) != len(payments) {
		return fmt.Errorf("%w: invalid redeemDelegations calldata", ErrInvalidRequest)
	}
	for i, pay := range payments {
		if pay.ChainID != expectedChain || pay.From != funder || pay.To.IsZero() ||
			pay.To == funder || pay.To == session {
			return fmt.Errorf("%w: invalid redemption payment %d", ErrInvalidRequest, i)
		}
		tok, listed := reg.BySymbol(pay.Asset)
		if !listed || tok.Address != pay.Token || tok.Decimals != pay.Decimals {
			return fmt.Errorf("%w: redemption payment %d asset mismatch", ErrInvalidRequest, i)
		}
		red := reds[i]
		if len(red.Delegations) != 1 || red.Delegations[0].Delegator != funder || red.Delegations[0].Delegate != session {
			return fmt.Errorf("%w: redemption %d delegation party mismatch", ErrInvalidRequest, i)
		}
		if pay.IsNative() {
			if red.Target != pay.To || red.Value != pay.Amount || len(red.Data) != 0 {
				return fmt.Errorf("%w: redemption %d native mismatch", ErrInvalidRequest, i)
			}
		} else {
			if red.Target != pay.Token || !red.Value.IsZero() {
				return fmt.Errorf("%w: redemption %d token target mismatch", ErrInvalidRequest, i)
			}
			to, amt, err := decode.Transfer(red.Data)
			if err != nil || to != pay.To || amt != pay.Amount {
				return fmt.Errorf("%w: redemption %d ERC-20 transfer mismatch", ErrInvalidRequest, i)
			}
		}
	}
	return nil
}

// checkSource verifies against the upstream source RPC that eth_chainId still
// matches expectedChain and block pinned.Number still hashes locally to pinned.Hash.
func checkSource(ctx context.Context, source read.Caller, expectedChain core.ChainID, pinned read.Head) error {
	if source == nil {
		return fmt.Errorf("%w: missing source RPC caller", ErrUnavailable)
	}
	blockHex := hexutil.EncodeUint64(pinned.Number)

	var chainRaw, blockRaw json.RawMessage
	if bc, ok := source.(read.BatchCaller); ok {
		results, err := bc.CallBatch(ctx, []rpc.BatchCall{
			{Method: "eth_chainId"},
			{Method: "eth_getBlockByNumber", Args: []any{blockHex, false}},
		})
		if err != nil {
			return fmt.Errorf("%w: source check: %w", ErrUnavailable, err)
		}
		if len(results) != 2 {
			return fmt.Errorf("%w: source check returned %d results", ErrUnavailable, len(results))
		}
		if results[0].Err != nil {
			return fmt.Errorf("%w: source chainId: %w", ErrUnavailable, results[0].Err)
		}
		if results[1].Err != nil {
			return fmt.Errorf("%w: source block: %w", ErrUnavailable, results[1].Err)
		}
		chainRaw = results[0].Result
		blockRaw = results[1].Result
	} else {
		var err error
		chainRaw, err = source.Call(ctx, "eth_chainId")
		if err != nil {
			return fmt.Errorf("%w: source chainId: %w", ErrUnavailable, err)
		}
		blockRaw, err = source.Call(ctx, "eth_getBlockByNumber", blockHex, false)
		if err != nil {
			return fmt.Errorf("%w: source block: %w", ErrUnavailable, err)
		}
	}

	chainVal, err := parseJSONQuantity(chainRaw, 64)
	if err != nil {
		return fmt.Errorf("%w: source chainId malformed", ErrUnavailable)
	}
	if core.ChainID(chainVal.Uint64()) != expectedChain {
		return fmt.Errorf("%w: source chain changed to %d (want %d)", ErrBlockReplaced, chainVal.Uint64(), uint64(expectedChain))
	}

	trimmed := strings.TrimSpace(string(blockRaw))
	if trimmed == "" || trimmed == "null" {
		return fmt.Errorf("%w: block %d disappeared on source", ErrBlockReplaced, pinned.Number)
	}
	head, err := read.VerifyHeaderJSON(blockRaw)
	if err != nil {
		if errors.Is(err, read.ErrHeaderHash) {
			return fmt.Errorf("%w: source header hash invalid", ErrBlockReplaced)
		}
		return fmt.Errorf("%w: source header: %w", ErrUnavailable, err)
	}
	if head.Number != pinned.Number || head.Hash != pinned.Hash {
		return fmt.Errorf("%w: block %d hash changed on source", ErrBlockReplaced, pinned.Number)
	}
	return nil
}

// parseJSONQuantity strictly parses a JSON-RPC hex quantity ("0x0" or "0x[1-9a-fA-F]...").
func parseJSONQuantity(raw json.RawMessage, bits int) (*big.Int, error) {
	var encoded string
	if err := json.Unmarshal(raw, &encoded); err != nil {
		return nil, ErrUnavailable
	}
	return parseHexQuantity(encoded, bits)
}

func parseHexQuantity(encoded string, bits int) (*big.Int, error) {
	if len(encoded) < 3 || encoded[0] != '0' || encoded[1] != 'x' {
		return nil, ErrUnavailable
	}
	hexPart := encoded[2:]
	if len(hexPart) > 1 && hexPart[0] == '0' {
		return nil, ErrUnavailable
	}
	for i := 0; i < len(hexPart); i++ {
		c := hexPart[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return nil, ErrUnavailable
		}
	}
	val, ok := new(big.Int).SetString(hexPart, 16)
	if !ok || val.Sign() < 0 || val.BitLen() > bits {
		return nil, ErrUnavailable
	}
	return val, nil
}

func parseJSONHexBytes(raw json.RawMessage) ([]byte, error) {
	var encoded string
	if err := json.Unmarshal(raw, &encoded); err != nil {
		return nil, ErrUnavailable
	}
	return parseHexBytes(encoded)
}

func parseHexBytes(encoded string) ([]byte, error) {
	if !strings.HasPrefix(encoded, "0x") || len(encoded)%2 != 0 {
		return nil, ErrUnavailable
	}
	out, err := hex.DecodeString(encoded[2:])
	if err != nil {
		return nil, ErrUnavailable
	}
	return out, nil
}

func cloneBig(v *big.Int) *big.Int {
	if v == nil {
		return nil
	}
	return new(big.Int).Set(v)
}

func subBig(a, b *big.Int) *big.Int {
	if a == nil || b == nil {
		return nil
	}
	return new(big.Int).Sub(a, b)
}

func addBig(a, b *big.Int) *big.Int {
	if a == nil || b == nil {
		return nil
	}
	return new(big.Int).Add(a, b)
}

func feePaid(fees FeeQuote) *big.Int {
	if fees.EffectiveGasPrice == nil {
		return nil
	}
	return new(big.Int).Mul(new(big.Int).SetUint64(fees.GasUsed), fees.EffectiveGasPrice)
}
