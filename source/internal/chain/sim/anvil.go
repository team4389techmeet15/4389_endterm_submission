package sim

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/decode"
	"accesslayer/internal/chain/preflight"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/relay"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
)

const (
	defaultRunTimeout          = 60 * time.Second
	defaultStallCheckInterval  = 5 * time.Second
	defaultReceiptPollInterval = 20 * time.Millisecond
	anvilMaxRequestBytes       = 256 << 10
	anvilMaxResponseBytes      = 4 << 20
)

// RelayOpener is the narrow Layer 1 loopback sim-relay contract satisfied by *relay.Server.
type RelayOpener interface {
	Available() bool
	OpenSession(endpoint *egress.RPCEndpoint, corrID, scope string) (sessionURL string, closeFn func())
}

// AnvilConfig configures AnvilSimulator (ModeAnvilFork).
type AnvilConfig struct {
	// ChainID must be core.Sepolia (11155111) or core.Anvil (31337). Mainnet is refused.
	ChainID core.ChainID
	// AnvilEndpoint is the local Anvil JSON-RPC capability handle.
	// It MUST have Class() == egress.ClassLoopbackHTTP and Purpose() == egress.PurposeSim.
	AnvilEndpoint *egress.RPCEndpoint
	// UpstreamSimEndpoint is the PurposeSim upstream capability handle handed to
	// Relay.OpenSession on Sepolia. Unused on Devnet (31337).
	UpstreamSimEndpoint *egress.RPCEndpoint
	// Relay is the Layer 1 loopback sim-relay (127.0.0.1:42872), required on Sepolia.
	Relay RelayOpener
	// Source is the upstream read.Caller used for stallCheck reorg detection,
	// end-of-sim checkSource, and DT-41 eth_createAccessList warming.
	// If nil, AnvilSimulator binds a read-only rpc.Client to UpstreamSimEndpoint
	// (on Sepolia) or AnvilEndpoint (on Devnet).
	Source read.Caller
	// Amsterdam enables EIP-7708 native ETH transfer log checks (index 0).
	Amsterdam bool
	// RunTimeout bounds a single simulation run (default 60s).
	RunTimeout time.Duration
	// StallCheckInterval controls how often receipt polling calls checkSource
	// to detect upstream reorgs (default 5s; configurable for fast tests).
	StallCheckInterval time.Duration
	// ReceiptPollInterval controls eth_blockNumber polling frequency while waiting
	// for Anvil to mine the simulated transaction (default 20ms).
	ReceiptPollInterval time.Duration
	// WarmConcurrency bounds concurrent DT-41 fork warming reads (default 16).
	WarmConcurrency int
	// AllowAccessListWarming enables sending the unsigned transaction payload (and any
	// EIP-7702 inner calls) to upstream eth_createAccessList during DT-41 warming. It
	// defaults to false so unsigned transaction calldata is not sent to a remote RPC
	// unless RPC simulation fallback is explicitly allowed; account and read-only
	// balanceOf warming still run regardless.
	AllowAccessListWarming bool
	// DisableWarming disables DT-41 parallel fork warming (always skipped on Devnet).
	DisableWarming bool
}

// AnvilSimulator runs pre-approval transaction simulations on a local loopback
// Anvil instance via validated egress.RPCEndpoint handles.
type AnvilSimulator struct {
	cfg   AnvilConfig
	anvil *anvilRPCClient
	mu    sync.Mutex
}

// NewAnvilSimulator validates cfg and builds an AnvilSimulator.
// Remote (ClassPublicHTTPS) or wrong-purpose endpoints are hard-refused so Anvil
// admin JSON-RPC methods can never target non-loopback endpoints.
func NewAnvilSimulator(cfg AnvilConfig) (*AnvilSimulator, error) {
	if err := cfg.ChainID.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidEndpoint, err)
	}
	client, err := newAnvilRPCClient(cfg.AnvilEndpoint)
	if err != nil {
		return nil, err
	}
	if cfg.ChainID == core.Sepolia || cfg.Relay != nil || cfg.UpstreamSimEndpoint != nil {
		if cfg.Relay == nil {
			return nil, fmt.Errorf("%w: forked Anvil simulation requires Layer 1 relay", ErrInvalidEndpoint)
		}
		if cfg.UpstreamSimEndpoint == nil || cfg.UpstreamSimEndpoint.Purpose() != egress.PurposeSim {
			return nil, fmt.Errorf("%w: forked Anvil simulation requires PurposeSim upstream endpoint", ErrInvalidEndpoint)
		}
		if cfg.UpstreamSimEndpoint.SafeOrigin() == cfg.AnvilEndpoint.SafeOrigin() {
			return nil, fmt.Errorf("%w: simulation and source endpoints must be separate", ErrInvalidEndpoint)
		}
		if cfg.Source == nil {
			src, err := rpc.New(cfg.UpstreamSimEndpoint)
			if err != nil {
				return nil, fmt.Errorf("%w: %w", ErrInvalidEndpoint, err)
			}
			cfg.Source = src
		}
	} else {
		if cfg.Source == nil {
			src, err := rpc.New(cfg.AnvilEndpoint)
			if err != nil {
				return nil, fmt.Errorf("%w: %w", ErrInvalidEndpoint, err)
			}
			cfg.Source = src
		}
	}
	if cfg.RunTimeout <= 0 {
		cfg.RunTimeout = defaultRunTimeout
	}
	if cfg.StallCheckInterval <= 0 {
		cfg.StallCheckInterval = defaultStallCheckInterval
	}
	if cfg.ReceiptPollInterval <= 0 {
		cfg.ReceiptPollInterval = defaultReceiptPollInterval
	}
	if cfg.WarmConcurrency <= 0 {
		cfg.WarmConcurrency = defaultWarmConcurrency
	}
	return &AnvilSimulator{
		cfg:   cfg,
		anvil: client,
	}, nil
}

// Reachable probes the loopback Anvil endpoint with eth_chainId.
func (s *AnvilSimulator) Reachable(ctx context.Context) error {
	if s == nil || s.anvil == nil {
		return fmt.Errorf("%w: %w", ErrUnavailable, ErrAnvilUnreachable)
	}
	return probeAnvil(ctx, s.anvil)
}

// ProbeAnvil asks a loopback simulator endpoint for its chain ID, so a caller
// can refuse a payment before any request reaches the RPC provider.
func ProbeAnvil(ctx context.Context, ep *egress.RPCEndpoint) error {
	client, err := newAnvilRPCClient(ep)
	if err != nil {
		return err
	}
	return probeAnvil(ctx, client)
}

func probeAnvil(ctx context.Context, client *anvilRPCClient) error {
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if raw, err := client.call(probeCtx, "eth_chainId"); err != nil || len(raw) == 0 {
		return fmt.Errorf("%w: %w", ErrUnavailable, ErrAnvilUnreachable)
	}
	return nil
}

// Simulate executes a single payment (or single delegated redemption when
// req.Funder is set) on local Anvil and verifies all state and log effects.
func (s *AnvilSimulator) Simulate(ctx context.Context, req Request) (Result, error) {
	if err := validateSingleRequest(req, s.cfg.ChainID); err != nil {
		return Result{}, err
	}
	if req.Swap != nil && req.Swap.Sell {
		// approve + sell run as one EIP-7702 batch: delegate the sender on the
		// fork, as an atomic batch does, then judge it with CheckSell.
		delegator := registry.FrameworkAddress(registry.EIP7702StatelessDeleGator)
		if delegator.IsZero() {
			return Result{}, fmt.Errorf("%w: missing delegator address", ErrInvalidRequest)
		}
		return s.execute(ctx, execPlan{
			head:          req.Prepared.Head,
			payload:       req.Prepared.Payload,
			payments:      []chain.Payment{req.Payment},
			reg:           req.Registry,
			delegator:     delegator,
			isBatch:       true,
			feeCapWei:     req.FeeCapWei,
			correlationID: req.CorrelationID,
			swap:          req.Swap,
		})
	}
	return s.execute(ctx, execPlan{
		head:          req.Prepared.Head,
		payload:       req.Prepared.Payload,
		payments:      []chain.Payment{req.Payment},
		reg:           req.Registry,
		funder:        req.Funder,
		feeCapWei:     req.FeeCapWei,
		correlationID: req.CorrelationID,
		single:        req.Funder.IsZero(),
		swap:          req.Swap,
	})
}

// SimulateBatch executes an EIP-7702 / ERC-7821 atomic batch of 2 to 10 payments
// on local Anvil, applying anvil_setCode on the fork if the sender is not yet
// delegated to the registry's EIP7702StatelessDeleGator.
func (s *AnvilSimulator) SimulateBatch(ctx context.Context, req BatchRequest) (Result, error) {
	delegator, err := validateBatchRequest(req, s.cfg.ChainID)
	if err != nil {
		return Result{}, err
	}
	return s.execute(ctx, execPlan{
		head:          req.Prepared.Head,
		payload:       req.Prepared.Payload,
		payments:      req.Payments,
		reg:           req.Registry,
		delegator:     delegator,
		isBatch:       true,
		feeCapWei:     req.FeeCapWei,
		correlationID: req.CorrelationID,
	})
}

// SimulateRedemption executes 1 to 10 MetaMask Delegation Framework v1.3.0
// redemptions submitted by the session key and funded by the owner account.
func (s *AnvilSimulator) SimulateRedemption(ctx context.Context, req RedemptionRequest) (Result, error) {
	funder, err := validateRedemptionRequest(req, s.cfg.ChainID)
	if err != nil {
		return Result{}, err
	}
	return s.execute(ctx, execPlan{
		head:          req.Prepared.Head,
		payload:       req.Prepared.Payload,
		payments:      req.Payments,
		reg:           req.Registry,
		funder:        funder,
		feeCapWei:     req.FeeCapWei,
		correlationID: req.CorrelationID,
	})
}

// SimulateRedemptionBatch executes 2 to 10 MetaMask Delegation Framework v1.3.0 redemptions.
func (s *AnvilSimulator) SimulateRedemptionBatch(ctx context.Context, req RedemptionRequest) (Result, error) {
	if len(req.Payments) < decode.MinBatch || len(req.Payments) > decode.MaxBatch {
		return Result{}, fmt.Errorf("%w: redemption batch requires %d to %d payments", ErrInvalidRequest, decode.MinBatch, decode.MaxBatch)
	}
	return s.SimulateRedemption(ctx, req)
}

type execPlan struct {
	head          read.Head
	payload       chain.Payload
	payments      []chain.Payment
	reg           registry.Registry
	delegator     core.Address
	funder        core.Address
	isBatch       bool
	single        bool
	swap          *Swap
	feeCapWei     *big.Int
	correlationID core.CorrelationID
}

// revertIndex is the CallRevertError index of a revert that is not traced further: 0 in a
// plain transaction, which is one call, and -1 otherwise.
func (p execPlan) revertIndex() int {
	if p.single {
		return 0
	}
	return -1
}

// revertedCall names the call of plan's transaction that reverted. An atomic batch stops at
// its first call that reverts, so that call ends the shortest prefix of the batch that
// reverts in eth_call on the same fork state. Any other answer, or a batch that does not
// decode, leaves the call unnamed.
func (s *AnvilSimulator) revertedCall(ctx context.Context, plan execPlan) int {
	if !plan.isBatch {
		return plan.revertIndex()
	}
	calls, err := decode.Batch(plan.payload.Data)
	if err != nil {
		return -1
	}
	for k := 1; k <= len(calls); k++ {
		_, err := s.ethCall(ctx, plan.payload.From, plan.payload.To, decode.BatchData(calls[:k]))
		var rpcErr *anvilRPCError
		switch {
		case err == nil:
		case errors.As(err, &rpcErr) && rpcErr.Reverted:
			return k - 1
		default:
			return -1
		}
	}
	return -1
}

func (s *AnvilSimulator) execute(ctx context.Context, plan execPlan) (result Result, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if ctx == nil {
		ctx = context.Background()
	}
	corrID := plan.correlationID
	if corrID == "" || corrID.Validate() != nil {
		corrID, _ = core.NewCorrelationID()
	}
	ctx = core.WithRef(ctx, corrID)

	runCtx, cancel := context.WithTimeout(ctx, s.cfg.RunTimeout)
	defer cancel()

	// Deferred end-of-sim checkSource runs LAST (after evm_revert / relay closeFn)
	// so reorgs or chain switches always fail closed with ErrBlockReplaced.
	defer func() {
		checkCtx, done := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer done()
		checkErr := checkSource(checkCtx, s.cfg.Source, s.cfg.ChainID, plan.head)
		if checkErr != nil {
			if errors.Is(checkErr, ErrBlockReplaced) || err == nil {
				result, err = Result{}, checkErr
			}
		}
	}()

	// Fork / snapshot setup.
	closeFork, err := s.pinFork(ctx, runCtx, plan.head, corrID)
	if err != nil {
		return Result{}, err
	}
	defer closeFork()
	if s.cfg.Relay == nil {
		// Devnet (31337): snapshot and defer revert so local Devnet state is never
		// mutated by simulation.
		snapRaw, snapErr := s.anvil.call(runCtx, "evm_snapshot")
		if snapErr != nil {
			return Result{}, wrapAnvilError("evm_snapshot", snapErr)
		}
		var snapID string
		if json.Unmarshal(snapRaw, &snapID) != nil || !strings.HasPrefix(snapID, "0x") {
			return Result{}, fmt.Errorf("%w: malformed evm_snapshot id", ErrUnavailable)
		}
		defer func() {
			revCtx, done := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer done()
			revRaw, revErr := s.anvil.call(revCtx, "evm_revert", snapID)
			var ok bool
			if revErr != nil || json.Unmarshal(revRaw, &ok) != nil || !ok {
				if err == nil {
					result, err = Result{}, fmt.Errorf("%w: evm_revert failed", ErrUnavailable)
				}
			}
		}()
	}

	// DT-41 parallel fork warming (skipped on Devnet; unsigned payload access-list calls require AllowAccessListWarming).
	s.warm(runCtx, plan.head, plan.payload, plan.funder, plan.payments, plan.reg)

	// For EIP-7702 atomic batch, delegate sender on the fork via anvil_setCode if needed.
	extraGas := uint64(0)
	if plan.isBatch {
		code, cErr := s.readCode(runCtx, plan.payload.From)
		if cErr != nil {
			return Result{}, wrapAnvilError("sender code", cErr)
		}
		designator := eip7702Designator(plan.delegator)
		if !bytes.Equal(code, designator) {
			if len(code) > 0 {
				if _, is7702 := preflight.IsEIP7702DelegationCode(code); !is7702 {
					return Result{}, fmt.Errorf("%w: sender has non-7702 bytecode", ErrInvalidRequest)
				}
			}
			if _, setErr := s.anvil.call(runCtx, "anvil_setCode", plan.payload.From.LowerHex(), hexutil.Encode(designator)); setErr != nil {
				return Result{}, wrapAnvilError("anvil_setCode", setErr)
			}
			extraGas = EIP7702AuthGas
		}
	}

	beforeEff, err := s.captureState(runCtx, plan)
	if err != nil {
		return Result{}, wrapAnvilError("before state", err)
	}

	baseRes := Result{
		Mode:        ModeAnvilFork,
		BlockNumber: plan.head.Number,
		BlockHash:   plan.head.Hash,
	}

	// Estimate gas with EIP-8037 empty accessList so Anvil never takes the 21000 shortcut.
	estimate, revData, estErr := s.estimateGas(runCtx, plan.payload)
	if estErr != nil {
		if errors.Is(estErr, ErrReverted) {
			baseRes.RevertData = revData
			return baseRes, &CallRevertError{Index: s.revertedCall(runCtx, plan), Data: revData[:min(len(revData), maxRevertData)]}
		}
		if errors.Is(estErr, ErrGasFunds) {
			return baseRes, ErrGasFunds
		}
		return Result{}, wrapAnvilError("eth_estimateGas", estErr)
	}

	baseFee, priorityFee, feeErr := s.feeQuote(runCtx, plan.head.Number, true)
	if feeErr != nil {
		return Result{}, wrapAnvilError("fee quote", feeErr)
	}

	fees, err := quotePaymentFees(baseFee, priorityFee, estimate+extraGas)
	if err != nil {
		return Result{}, err
	}
	baseRes.Fees = fees

	// RNS-22 fee cap check before sending.
	if err := checkFeeCap(fees, plan.feeCapWei); err != nil {
		return baseRes, err
	}

	// Verify sender ETH covers MaxTotalFeeWei + payload Value.
	maxCost := addBig(fees.MaxTotalFeeWei, plan.payload.Value.BigInt())
	if beforeEff.SenderBefore.ETH == nil || beforeEff.SenderBefore.ETH.Cmp(maxCost) < 0 {
		return baseRes, ErrGasFunds
	}

	// Impersonate sender strictly around send + receipt, then stop and probe.
	// If the local loopback Anvil simulator already unlocks this built-in dev account
	// (eth_accounts), skip impersonation so stopImpersonatingAndProbe does not mine
	// a spurious probe tx or falsely report stuck impersonation.
	alreadyUnlocked := s.isLocalDevAccount(runCtx, plan.payload.From)
	impersonating := false
	if !alreadyUnlocked {
		if _, impErr := s.anvil.call(runCtx, "anvil_impersonateAccount", plan.payload.From.LowerHex()); impErr != nil {
			return Result{}, wrapAnvilError("anvil_impersonateAccount", impErr)
		}
		impersonating = true
	}
	defer func() {
		if !impersonating {
			return
		}
		stopCtx, done := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer done()
		if stopErr := s.stopImpersonatingAndProbe(stopCtx, plan.payload.From); stopErr != nil && err == nil {
			result, err = Result{}, stopErr
		}
	}()

	txHash, sendErr := s.sendType2Tx(runCtx, plan.payload, fees)
	if sendErr != nil {
		return Result{}, wrapAnvilError("eth_sendTransaction", sendErr)
	}
	baseRes.TxHash = txHash

	rec, recErr := s.waitReceipt(runCtx, plan.head, txHash)
	if recErr != nil {
		if errors.Is(recErr, ErrBlockReplaced) {
			return Result{}, recErr
		}
		return Result{}, wrapAnvilError("receipt", recErr)
	}

	if impersonating {
		impersonating = false
		if stopErr := s.stopImpersonatingAndProbe(runCtx, plan.payload.From); stopErr != nil {
			return Result{}, stopErr
		}
	}

	fees.GasUsed = uint64(rec.GasUsed)
	fees.EffectiveGasPrice = rec.EffectiveGasPrice.ToInt()
	baseRes.Fees = fees

	if uint64(rec.Status) != 1 {
		return baseRes, &CallRevertError{Index: plan.revertIndex()}
	}

	afterEff, err := s.captureState(runCtx, plan)
	if err != nil {
		return Result{}, wrapAnvilError("after state", err)
	}

	eff := mergeBeforeAfter(beforeEff, afterEff, rec.Logs)
	if decodedLogs, decErr := DecodeLogs(rec.Logs); decErr == nil {
		eff.TransferLogs = decodedLogs
	}
	baseRes.Effects = eff

	var diffs []Difference
	switch {
	case !plan.funder.IsZero():
		diffs = CheckRedemption(plan.payload.From, plan.funder, plan.payments, eff, fees, s.cfg.Amsterdam)
	case plan.swap != nil && plan.swap.Sell:
		allowance, aErr := s.readAllowance(runCtx, plan.payments[0].Token, plan.payload.From, plan.payments[0].To)
		if aErr != nil {
			return Result{}, wrapAnvilError("allowance", aErr)
		}
		diffs = CheckSell(plan.payments[0], *plan.swap, eff, fees, allowance)
	case plan.isBatch:
		diffs = CheckBatch(plan.payload.From, plan.payments, eff, fees, s.cfg.Amsterdam)
	case plan.swap != nil:
		diffs = CheckSwap(plan.payments[0], *plan.swap, eff, fees)
	default:
		diffs = CheckEffects(plan.payments[0], core.Address{}, eff, fees, s.cfg.Amsterdam)
	}

	if len(diffs) > 0 {
		baseRes.Differences = diffs
		return baseRes, fmt.Errorf("%w: %d unexpected effect(s)", ErrEffects, len(diffs))
	}
	return baseRes, nil
}

// pinFork puts the local Anvil at the pinned head: on Sepolia it resets the fork through
// one relay session, on Devnet it checks the node already sits there. The caller defers
// the returned close and holds s.mu.
func (s *AnvilSimulator) pinFork(ctx, runCtx context.Context, head read.Head, corrID core.CorrelationID) (func(), error) {
	if s.cfg.Relay == nil {
		return func() {}, s.verifyForkHead(runCtx, head)
	}
	if !s.cfg.Relay.Available() {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, ErrRelayUnavailable)
	}
	sessionURL, closeFn := s.cfg.Relay.OpenSession(s.cfg.UpstreamSimEndpoint, string(corrID), core.ScopeFrom(ctx))
	if !isValidRelaySessionURL(sessionURL) {
		closeFn()
		return nil, fmt.Errorf("%w: %w: no session", ErrUnavailable, ErrRelayUnavailable)
	}
	forkSpec := map[string]any{"forking": map[string]any{"jsonRpcUrl": sessionURL, "blockNumber": head.Number}}
	if _, err := s.anvil.call(runCtx, "anvil_reset", forkSpec); err != nil {
		closeFn()
		return nil, wrapAnvilError("anvil_reset", err)
	}
	if err := s.verifyForkHead(runCtx, head); err != nil {
		closeFn()
		return nil, err
	}
	return closeFn, nil
}

// SimulateV1 runs one eth_simulateV1 request on the local fork at the pinned head, so a
// DeFi simulation does not hand the unsigned transaction to the RPC provider (A-10). The
// source check that ends every Anvil run ends this one too.
func (s *AnvilSimulator) SimulateV1(ctx context.Context, head read.Head, payload any) (raw json.RawMessage, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	corrID := core.RefOf(ctx)
	if corrID == "" || corrID.Validate() != nil {
		corrID, _ = core.NewCorrelationID()
	}
	ctx = core.WithRef(ctx, corrID)
	runCtx, cancel := context.WithTimeout(ctx, s.cfg.RunTimeout)
	defer cancel()
	defer func() {
		checkCtx, done := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer done()
		if checkErr := checkSource(checkCtx, s.cfg.Source, s.cfg.ChainID, head); checkErr != nil && (errors.Is(checkErr, ErrBlockReplaced) || err == nil) {
			raw, err = nil, checkErr
		}
	}()
	closeFork, err := s.pinFork(ctx, runCtx, head, corrID)
	if err != nil {
		return nil, err
	}
	defer closeFork()
	// eth_simulateV1 does not change the node's state, so Devnet needs no snapshot.
	raw, err = s.anvil.call(runCtx, "eth_simulateV1", payload, hexutil.EncodeUint64(head.Number))
	if err != nil {
		return nil, wrapAnvilError("eth_simulateV1", err)
	}
	return raw, nil
}

func (s *AnvilSimulator) verifyForkHead(ctx context.Context, pinned read.Head) error {
	chainRaw, err := s.anvil.call(ctx, "eth_chainId")
	if err != nil {
		return wrapAnvilError("eth_chainId", err)
	}
	chainVal, err := parseJSONQuantity(chainRaw, 64)
	if err != nil {
		return fmt.Errorf("%w: malformed fork chainId", ErrUnavailable)
	}
	if core.ChainID(chainVal.Uint64()) != s.cfg.ChainID {
		return fmt.Errorf("%w: %w: fork chain %d != expected %d", ErrBlockChanged, ErrForkChainMismatch, chainVal.Uint64(), uint64(s.cfg.ChainID))
	}

	numRaw, err := s.anvil.call(ctx, "eth_blockNumber")
	if err != nil {
		return wrapAnvilError("eth_blockNumber", err)
	}
	numVal, err := parseJSONQuantity(numRaw, 64)
	if err != nil {
		return fmt.Errorf("%w: malformed fork blockNumber", ErrUnavailable)
	}
	if numVal.Uint64() != pinned.Number {
		return fmt.Errorf("%w: fork block %d != pinned %d", ErrBlockChanged, numVal.Uint64(), pinned.Number)
	}

	blkRaw, err := s.anvil.call(ctx, "eth_getBlockByNumber", hexutil.EncodeUint64(pinned.Number), false)
	if err != nil {
		return wrapAnvilError("eth_getBlockByNumber", err)
	}
	head, err := read.VerifyHeaderJSON(blkRaw)
	if err != nil {
		return fmt.Errorf("%w: fork header invalid: %v", ErrBlockChanged, err)
	}
	if head.Number != pinned.Number || head.Hash != pinned.Hash {
		return fmt.Errorf("%w: fork block %d hash %s != pinned %s", ErrBlockChanged, pinned.Number, head.Hash.Hex(), pinned.Hash.Hex())
	}
	return nil
}

func (s *AnvilSimulator) isLocalDevAccount(ctx context.Context, addr core.Address) bool {
	raw, err := s.anvil.call(ctx, "eth_accounts")
	if err != nil {
		return false
	}
	var accounts []string
	if json.Unmarshal(raw, &accounts) != nil {
		return false
	}
	for _, a := range accounts {
		parsed, pErr := core.ParseAddress(a)
		if pErr == nil && parsed == addr {
			return true
		}
	}
	return false
}

func (s *AnvilSimulator) stopImpersonatingAndProbe(ctx context.Context, from core.Address) error {
	if _, err := s.anvil.call(ctx, "anvil_stopImpersonatingAccount", from.LowerHex()); err != nil {
		return fmt.Errorf("%w: stop impersonating: %w", ErrUnavailable, err)
	}
	probe := map[string]any{
		"from":  from.LowerHex(),
		"to":    from.LowerHex(),
		"value": "0x0",
	}
	if _, err := s.anvil.call(ctx, "eth_sendTransaction", probe); err == nil {
		return fmt.Errorf("%w: sender account remained impersonated after stop", ErrUnavailable)
	}
	return nil
}

func (s *AnvilSimulator) estimateGas(ctx context.Context, payload chain.Payload) (uint64, []byte, error) {
	callObj := map[string]any{
		"from":       payload.From.LowerHex(),
		"to":         payload.To.LowerHex(),
		"value":      hexutil.EncodeBig(payload.Value.BigInt()),
		"data":       hexutil.Encode(payload.Data),
		"accessList": []any{},
	}
	raw, err := s.anvil.call(ctx, "eth_estimateGas", callObj, "latest")
	if err != nil {
		var aErr *anvilRPCError
		if errors.As(err, &aErr) {
			if aErr.InsufficientFunds {
				return 0, nil, ErrGasFunds
			}
			if aErr.Reverted {
				return 0, aErr.RevertData, ErrReverted
			}
		}
		return 0, nil, err
	}
	val, err := parseJSONQuantity(raw, 64)
	if err != nil {
		return 0, nil, fmt.Errorf("%w: malformed gas estimate", ErrUnavailable)
	}
	return val.Uint64(), nil, nil
}

// feeQuote is the base fee and tip of a quote. networkTip asks the forked network for the
// tip; otherwise the tip is the local Anvil's, a fixed 1 gwei. Calls keep the fixed tip: their
// approval re-quotes and refuses any higher tip (FeesRoseError), and a live tip moves every
// block. shortcut: payments only get the live tip, until call approval allows a tip margin.
func (s *AnvilSimulator) feeQuote(ctx context.Context, pinnedBlock uint64, networkTip bool) (*big.Int, *big.Int, error) {
	blkRaw, err := s.anvil.call(ctx, "eth_getBlockByNumber", "latest", false)
	if err != nil {
		return nil, nil, err
	}
	var hdr struct {
		BaseFee *hexutil.Big `json:"baseFeePerGas"`
	}
	if err := json.Unmarshal(blkRaw, &hdr); err != nil || hdr.BaseFee == nil {
		return nil, nil, fmt.Errorf("%w: block missing baseFeePerGas", ErrUnavailable)
	}
	baseFee := hdr.BaseFee.ToInt()

	// A forked Anvil answers eth_maxPriorityFeePerGas from its own empty history, a fixed
	// 1 gwei. Source is the forked network's endpoint (Anvil itself when nothing is forked).
	call := func(ctx context.Context, method string, args ...any) (json.RawMessage, error) {
		return s.anvil.call(ctx, method, args...)
	}
	if networkTip {
		call = s.cfg.Source.Call
	}
	prioRaw, prioErr := call(ctx, "eth_maxPriorityFeePerGas")
	if prioErr == nil {
		prio, pErr := parseJSONQuantity(prioRaw, 256)
		if pErr == nil {
			return baseFee, prio, nil
		}
	}

	fallback, fbErr := feeHistoryMedian(ctx, call, pinnedBlock)
	if fbErr != nil {
		return nil, nil, fbErr
	}
	return baseFee, fallback, nil
}

func feeHistoryMedian(
	ctx context.Context,
	callFn func(context.Context, string, ...any) (json.RawMessage, error),
	pinnedBlock uint64,
) (*big.Int, error) {
	raw, err := callFn(ctx, "eth_feeHistory", "0xa", hexutil.EncodeUint64(pinnedBlock), []int{50})
	if err != nil {
		return nil, err
	}
	var history struct {
		Reward [][]hexutil.Big `json:"reward"`
	}
	if err := json.Unmarshal(raw, &history); err != nil || len(history.Reward) == 0 {
		return nil, fmt.Errorf("%w: empty or malformed fee history", ErrUnavailable)
	}
	rewards := make([]*big.Int, len(history.Reward))
	for i, row := range history.Reward {
		if len(row) != 1 {
			return nil, fmt.Errorf("%w: malformed fee history row", ErrUnavailable)
		}
		rewards[i] = row[0].ToInt()
	}
	slices.SortFunc(rewards, func(a, b *big.Int) int { return a.Cmp(b) })
	mid := len(rewards) / 2
	if len(rewards)%2 != 0 {
		return rewards[mid], nil
	}
	return new(big.Int).Rsh(new(big.Int).Add(rewards[mid-1], rewards[mid]), 1), nil
}

func (s *AnvilSimulator) sendType2Tx(ctx context.Context, payload chain.Payload, fees FeeQuote) (common.Hash, error) {
	txObj := map[string]any{
		"from":                 payload.From.LowerHex(),
		"to":                   payload.To.LowerHex(),
		"value":                hexutil.EncodeBig(payload.Value.BigInt()),
		"data":                 hexutil.Encode(payload.Data),
		"gas":                  hexutil.Uint64(fees.GasLimit),
		"maxFeePerGas":         (*hexutil.Big)(fees.MaxFee),
		"maxPriorityFeePerGas": (*hexutil.Big)(fees.PriorityFee),
		"type":                 "0x2",
	}
	raw, err := s.anvil.call(ctx, "eth_sendTransaction", txObj)
	if err != nil {
		return common.Hash{}, err
	}
	var hash common.Hash
	if err := json.Unmarshal(raw, &hash); err != nil || hash == (common.Hash{}) {
		return common.Hash{}, fmt.Errorf("%w: malformed tx hash", ErrUnavailable)
	}
	return hash, nil
}

type anvilReceipt struct {
	Status            hexutil.Uint64 `json:"status"`
	GasUsed           hexutil.Uint64 `json:"gasUsed"`
	EffectiveGasPrice *hexutil.Big   `json:"effectiveGasPrice"`
	Logs              []types.Log    `json:"logs"`
}

func (s *AnvilSimulator) waitReceipt(ctx context.Context, pinned read.Head, txHash common.Hash) (*anvilReceipt, error) {
	return s.waitReceiptAfter(ctx, pinned, pinned.Number, txHash)
}

// waitReceiptAfter waits until the fork is past block after, which a call sequence moves
// forward by one for each call it has already mined.
func (s *AnvilSimulator) waitReceiptAfter(ctx context.Context, pinned read.Head, after uint64, txHash common.Hash) (*anvilReceipt, error) {
	nextStallCheck := time.Now().Add(s.cfg.StallCheckInterval)
	for {
		raw, err := s.anvil.call(ctx, "eth_blockNumber")
		if err != nil {
			return nil, err
		}
		num, err := parseJSONQuantity(raw, 64)
		if err != nil {
			return nil, fmt.Errorf("%w: malformed eth_blockNumber", ErrUnavailable)
		}
		if num.Uint64() > after {
			break
		}
		if time.Now().After(nextStallCheck) {
			if err := checkSource(ctx, s.cfg.Source, s.cfg.ChainID, pinned); err != nil {
				return nil, err
			}
			nextStallCheck = time.Now().Add(s.cfg.StallCheckInterval)
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("%w: timed out waiting for fork block: %w", ErrUnavailable, ctx.Err())
		case <-time.After(s.cfg.ReceiptPollInterval):
		}
	}

	raw, err := s.anvil.call(ctx, "eth_getTransactionReceipt", txHash.Hex())
	if err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, fmt.Errorf("%w: missing receipt after block mined", ErrUnavailable)
	}
	var rec anvilReceipt
	if err := json.Unmarshal(trimmed, &rec); err != nil || rec.EffectiveGasPrice == nil {
		return nil, fmt.Errorf("%w: malformed receipt or missing effectiveGasPrice", ErrUnavailable)
	}
	return &rec, nil
}

func paidTokenSet(payments []chain.Payment) map[core.Address]bool {
	out := make(map[core.Address]bool)
	for _, p := range payments {
		if !p.IsNative() {
			out[p.Token] = true
		}
	}
	return out
}

func (s *AnvilSimulator) captureState(ctx context.Context, plan execPlan) (Effects, error) {
	paid := paidTokenSet(plan.payments)
	senderState, err := s.readAccountFull(ctx, plan.payload.From, plan.reg, paid)
	if err != nil {
		return Effects{}, err
	}
	eff := Effects{
		SenderBefore:     senderState,
		RecipientsBefore: make(map[core.Address]AccountState),
	}
	if !plan.funder.IsZero() {
		funderState, err := s.readAccountFull(ctx, plan.funder, plan.reg, paid)
		if err != nil {
			return Effects{}, err
		}
		eff.FunderBefore = &funderState
	}

	for _, p := range plan.payments {
		st, ok := eff.RecipientsBefore[p.To]
		if !ok {
			ethBal, err := s.readBalance(ctx, p.To)
			if err != nil {
				return Effects{}, err
			}
			code, err := s.readCode(ctx, p.To)
			if err != nil {
				return Effects{}, err
			}
			st = AccountState{
				Address: p.To,
				ETH:     ethBal,
				Code:    code,
				Tokens:  make(map[core.Address]*big.Int),
			}
		}
		if !p.IsNative() {
			if _, exists := st.Tokens[p.Token]; !exists {
				tokBal, err := s.readTokenBalance(ctx, p.Token, p.To)
				if err != nil {
					return Effects{}, err
				}
				st.Tokens[p.Token] = tokBal
			}
		}
		eff.RecipientsBefore[p.To] = st
	}

	if len(plan.payments) == 1 {
		r := eff.RecipientsBefore[plan.payments[0].To]
		eff.RecipientBefore = &r
	}
	return eff, nil
}

func mergeBeforeAfter(before, after Effects, rawLogs []types.Log) Effects {
	out := Effects{
		SenderBefore:     before.SenderBefore,
		SenderAfter:      after.SenderBefore,
		FunderBefore:     before.FunderBefore,
		FunderAfter:      after.FunderBefore,
		RecipientBefore:  before.RecipientBefore,
		RecipientAfter:   after.RecipientBefore,
		RecipientsBefore: before.RecipientsBefore,
		RecipientsAfter:  after.RecipientsBefore,
		RawLogs:          slices.Clone(rawLogs),
	}
	return out
}

func (s *AnvilSimulator) readAccountFull(ctx context.Context, addr core.Address, reg registry.Registry, paid map[core.Address]bool) (AccountState, error) {
	ethBal, err := s.readBalance(ctx, addr)
	if err != nil {
		return AccountState{}, err
	}
	nonce, err := s.readNonce(ctx, addr)
	if err != nil {
		return AccountState{}, err
	}
	code, err := s.readCode(ctx, addr)
	if err != nil {
		return AccountState{}, err
	}
	tokens := make(map[core.Address]*big.Int)
	for _, tok := range reg.Tokens() {
		if tok.IsNative() {
			continue
		}
		bal, err := s.readTokenBalance(ctx, tok.Address, addr)
		if err != nil {
			// On a stock local Anvil node, optional registry mock ERC-20 contracts may not be deployed.
			// Only omit non-paid tokens on core.Anvil when on-chain bytecode is strictly empty;
			// paid tokens, deployed contracts, and all Sepolia tokens fail closed.
			if s.cfg.ChainID == core.Anvil && !paid[tok.Address] {
				tokCode, cErr := s.readCode(ctx, tok.Address)
				if cErr == nil && len(tokCode) == 0 {
					continue
				}
			}
			return AccountState{}, err
		}
		tokens[tok.Address] = bal
	}
	return AccountState{
		Address: addr,
		ETH:     ethBal,
		Nonce:   nonce,
		Code:    code,
		Tokens:  tokens,
	}, nil
}

func (s *AnvilSimulator) readBalance(ctx context.Context, addr core.Address) (*big.Int, error) {
	raw, err := s.anvil.call(ctx, "eth_getBalance", addr.LowerHex(), "latest")
	if err != nil {
		return nil, err
	}
	return parseJSONQuantity(raw, 256)
}

func (s *AnvilSimulator) readNonce(ctx context.Context, addr core.Address) (uint64, error) {
	raw, err := s.anvil.call(ctx, "eth_getTransactionCount", addr.LowerHex(), "latest")
	if err != nil {
		return 0, err
	}
	v, err := parseJSONQuantity(raw, 64)
	if err != nil {
		return 0, err
	}
	return v.Uint64(), nil
}

func (s *AnvilSimulator) readCode(ctx context.Context, addr core.Address) ([]byte, error) {
	raw, err := s.anvil.call(ctx, "eth_getCode", addr.LowerHex(), "latest")
	if err != nil {
		return nil, err
	}
	return parseJSONHexBytes(raw)
}

func (s *AnvilSimulator) readTokenBalance(ctx context.Context, token, owner core.Address) (*big.Int, error) {
	callObj := map[string]any{
		"to":   token.LowerHex(),
		"data": hexutil.Encode(encodeBalanceOf(owner)),
	}
	raw, err := s.anvil.call(ctx, "eth_call", callObj, "latest")
	if err != nil {
		return nil, err
	}
	out, err := parseJSONHexBytes(raw)
	if err != nil || len(out) != 32 {
		return nil, fmt.Errorf("%w: balanceOf returned %d bytes", ErrUnavailable, len(out))
	}
	return new(big.Int).SetBytes(out), nil
}

// readAllowance reads ERC-20 allowance(owner, spender) on the fork.
func (s *AnvilSimulator) readAllowance(ctx context.Context, token, owner, spender core.Address) (*big.Int, error) {
	data := append([]byte{0xdd, 0x62, 0xed, 0x3e}, common.LeftPadBytes(owner[:], 32)...)
	data = append(data, common.LeftPadBytes(spender[:], 32)...)
	raw, err := s.anvil.call(ctx, "eth_call", map[string]any{"to": token.LowerHex(), "data": hexutil.Encode(data)}, "latest")
	if err != nil {
		return nil, err
	}
	out, err := parseJSONHexBytes(raw)
	if err != nil || len(out) != 32 {
		return nil, fmt.Errorf("%w: allowance returned %d bytes", ErrUnavailable, len(out))
	}
	return new(big.Int).SetBytes(out), nil
}

func isValidRelaySessionURL(raw string) bool {
	prefix := "http://" + relay.ListenAddr + "/s/"
	if !strings.HasPrefix(raw, prefix) {
		return false
	}
	tok := strings.TrimPrefix(raw, prefix)
	if len(tok) != 32 {
		return false
	}
	for i := 0; i < len(tok); i++ {
		c := tok[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// simulationSteps names every step of a simulation run that can fail on
// Anvil, in run order. A run on a fork skips evm_snapshot and one on Devnet
// skips anvil_reset, so a step keeps its number in both.
var simulationSteps = []string{
	"anvil_reset",
	"eth_chainId",
	"eth_blockNumber",
	"eth_getBlockByNumber",
	"evm_snapshot",
	"sender code",
	"anvil_setCode",
	"before state",
	"eth_estimateGas",
	"fee quote",
	"anvil_impersonateAccount",
	"eth_sendTransaction",
	"receipt",
	"after state",
	// A token sale reads the router's allowance after the run (CheckSell).
	"allowance",
	// A DeFi run (SimulateV1) pins the fork, then asks it one eth_simulateV1.
	"eth_simulateV1",
}

// StepCount is the number of steps in a simulation run.
func StepCount() int { return len(simulationSteps) }

// StepError says which step of a simulation run failed and, when Anvil answered
// with a JSON-RPC error, its numeric code. Both are safe to show. Anvil's message
// text is never kept. It wraps ErrUnavailable, so errors.Is checks are unchanged.
type StepError struct {
	// Step is the 1-based number of the step in the run, or 0 for an unknown step.
	Step int
	// Name is this package's label for the step.
	Name string
	// Code is Anvil's JSON-RPC error code, or 0 when the step failed another way.
	Code int
	err  error
}

func (e *StepError) Error() string {
	if e.err == nil {
		return fmt.Sprintf("%v: step %d (%s)", ErrUnavailable, e.Step, e.Name)
	}
	return e.err.Error()
}

func (e *StepError) Unwrap() error {
	if e.err == nil {
		return ErrUnavailable
	}
	return e.err
}

func wrapAnvilError(step string, err error) error {
	if errors.Is(err, ErrAnvilUnreachable) {
		return fmt.Errorf("%w: %w: %s", ErrUnavailable, ErrAnvilUnreachable, step)
	}
	if errors.Is(err, ErrBlockChanged) || errors.Is(err, ErrBlockReplaced) ||
		errors.Is(err, ErrReverted) || errors.Is(err, ErrGasFunds) ||
		errors.Is(err, ErrGasCap) || errors.Is(err, ErrFeeCapExceeded) ||
		errors.Is(err, ErrEffects) || errors.Is(err, ErrInvalidRequest) {
		return err
	}
	if errors.Is(err, ErrAnvilTimeout) {
		return &StepError{Step: slices.Index(simulationSteps, step) + 1, Name: step,
			err: fmt.Errorf("%w: %w: %s", ErrUnavailable, ErrAnvilTimeout, step)}
	}
	se := &StepError{Step: slices.Index(simulationSteps, step) + 1, Name: step,
		err: fmt.Errorf("%w: %s: %w", ErrUnavailable, step, err)}
	var rpcErr *anvilRPCError
	if errors.As(err, &rpcErr) {
		se.Code = rpcErr.Code
	}
	return se
}

// Controlled loopback-only JSON-RPC client for local Anvil admin + simulation calls.
// Bound strictly to validated egress.ClassLoopbackHTTP + egress.PurposeSim handles;
// never imports net/http or os/exec and never exposes admin methods on internal/chain/rpc.

var anvilAllowedMethods = map[string]bool{
	"eth_chainId":                    true,
	"eth_accounts":                   true,
	"eth_blockNumber":                true,
	"eth_getBlockByNumber":           true,
	"eth_getBalance":                 true,
	"eth_getCode":                    true,
	"eth_getStorageAt":               true,
	"eth_getTransactionCount":        true,
	"eth_call":                       true,
	"eth_simulateV1":                 true, // read-only; DeFi simulations (SimulateV1)
	"eth_estimateGas":                true,
	"eth_maxPriorityFeePerGas":       true,
	"eth_feeHistory":                 true,
	"eth_getTransactionReceipt":      true,
	"eth_sendTransaction":            true,
	"debug_traceTransaction":         true,
	"anvil_reset":                    true,
	"evm_snapshot":                   true,
	"evm_revert":                     true,
	"evm_setNextBlockTimestamp":      true,
	"anvil_setCode":                  true,
	"anvil_setStorageAt":             true,
	"anvil_impersonateAccount":       true,
	"anvil_stopImpersonatingAccount": true,
}

type anvilRPCError struct {
	Code              int
	Reverted          bool
	InsufficientFunds bool
	RevertData        []byte
}

func (e *anvilRPCError) Error() string {
	return fmt.Sprintf("sim anvil RPC error (code %d)", e.Code)
}

type anvilRPCClient struct {
	ep   *egress.RPCEndpoint
	next atomic.Uint64
}

func newAnvilRPCClient(ep *egress.RPCEndpoint) (*anvilRPCClient, error) {
	if ep == nil {
		return nil, fmt.Errorf("%w: nil Anvil endpoint", ErrInvalidEndpoint)
	}
	if ep.Class() != egress.ClassLoopbackHTTP {
		return nil, fmt.Errorf("%w: Anvil endpoint must be ClassLoopbackHTTP (got %s)", ErrInvalidEndpoint, ep.Class())
	}
	if ep.Purpose() != egress.PurposeSim {
		return nil, fmt.Errorf("%w: Anvil endpoint must have PurposeSim (got %s)", ErrInvalidEndpoint, ep.Purpose())
	}
	return &anvilRPCClient{ep: ep}, nil
}

func (c *anvilRPCClient) call(ctx context.Context, method string, args ...any) (json.RawMessage, error) {
	if c == nil || c.ep == nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, ErrAnvilUnreachable)
	}
	if !anvilAllowedMethods[method] {
		return nil, fmt.Errorf("%w: disallowed Anvil method %q", ErrInvalidEndpoint, method)
	}
	params := args
	if params == nil {
		params = []any{}
	}
	id := c.next.Add(1)
	body, err := json.Marshal(struct {
		JSONRPC string `json:"jsonrpc"`
		ID      uint64 `json:"id"`
		Method  string `json:"method"`
		Params  []any  `json:"params"`
	}{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	})
	if err != nil || len(body) > anvilMaxRequestBytes {
		return nil, fmt.Errorf("%w: request encode failed", ErrUnavailable)
	}

	resp, err := c.ep.PostJSON(ctx, body)
	if err != nil {
		if errors.Is(err, egress.ErrDialFailed) {
			return nil, fmt.Errorf("%w: %w", ErrUnavailable, ErrAnvilUnreachable)
		}
		if errors.Is(err, egress.ErrTimeout) {
			// Anvil is up but slow, for example while anvil_reset forks
			// through the relay. Do not report it as not running.
			return nil, fmt.Errorf("%w: %w", ErrUnavailable, ErrAnvilTimeout)
		}
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	if resp == nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, ErrAnvilUnreachable)
	}
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("%w: Anvil HTTP status %d", ErrUnavailable, resp.StatusCode)
	}
	if len(resp.Body) > anvilMaxResponseBytes {
		return nil, fmt.Errorf("%w: Anvil response exceeds byte limit", ErrUnavailable)
	}
	return decodeAnvilEnvelope(resp.Body, id)
}

func decodeAnvilEnvelope(data []byte, wantID uint64) (json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	opening, err := dec.Token()
	if err != nil || opening != json.Delim('{') {
		return nil, fmt.Errorf("%w: malformed Anvil JSON-RPC envelope", ErrUnavailable)
	}
	fields := make(map[string]json.RawMessage, 4)
	for dec.More() {
		key, err := dec.Token()
		name, ok := key.(string)
		_, dup := fields[name]
		if err != nil || !ok || dup {
			return nil, fmt.Errorf("%w: malformed Anvil JSON-RPC envelope", ErrUnavailable)
		}
		if name != "jsonrpc" && name != "id" && name != "result" && name != "error" {
			return nil, fmt.Errorf("%w: unexpected field in Anvil JSON-RPC envelope", ErrUnavailable)
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, fmt.Errorf("%w: malformed Anvil JSON-RPC value", ErrUnavailable)
		}
		fields[name] = raw
	}
	closing, err := dec.Token()
	if err != nil || closing != json.Delim('}') {
		return nil, fmt.Errorf("%w: malformed Anvil JSON-RPC envelope", ErrUnavailable)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%w: trailing tokens in Anvil response", ErrUnavailable)
	}

	rawVer, hasVer := fields["jsonrpc"]
	rawID, hasID := fields["id"]
	if !hasVer || !hasID {
		return nil, fmt.Errorf("%w: missing jsonrpc or id", ErrUnavailable)
	}
	var ver string
	var id uint64
	if json.Unmarshal(rawVer, &ver) != nil || ver != "2.0" || json.Unmarshal(rawID, &id) != nil || id != wantID {
		return nil, fmt.Errorf("%w: jsonrpc version or id mismatch", ErrUnavailable)
	}

	result, hasResult := fields["result"]
	rawErr, hasErr := fields["error"]
	if hasResult == hasErr {
		return nil, fmt.Errorf("%w: ambiguous Anvil response", ErrUnavailable)
	}
	if hasErr {
		return nil, decodeAnvilRPCError(rawErr)
	}
	return append(json.RawMessage(nil), result...), nil
}

// decodeAnvilRPCError extracts the error code, safe boolean revert/insufficient-funds
// classifications, and validated 0x-hex revert bytes while discarding untrusted text.
func decodeAnvilRPCError(raw json.RawMessage) error {
	var errObj struct {
		Code    *int            `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &errObj); err != nil || errObj.Code == nil {
		return fmt.Errorf("%w: malformed Anvil error object", ErrUnavailable)
	}
	var revBytes []byte
	if len(errObj.Data) > 0 {
		var hexStr string
		if json.Unmarshal(errObj.Data, &hexStr) == nil {
			if b, err := parseHexBytes(hexStr); err == nil && len(b) <= 16<<10 {
				revBytes = b
			}
		}
	}
	// Anvil puts a contract's revert text in the message, so a contract can write "insufficient
	// funds" there. Code 3 or revert data mark a revert, and only an error without either can be
	// the account's own shortage of ETH.
	msgLower := strings.ToLower(errObj.Message)
	reverted := *errObj.Code == 3 || len(revBytes) > 0 || strings.Contains(msgLower, "revert")
	insufficient := !reverted && strings.Contains(msgLower, "insufficient funds")
	return &anvilRPCError{
		Code:              *errObj.Code,
		Reverted:          reverted,
		InsufficientFunds: insufficient,
		RevertData:        revBytes,
	}
}
