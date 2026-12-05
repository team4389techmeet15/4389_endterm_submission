package sim

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"time"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/decode"
	"accesslayer/internal/chain/preflight"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
)

const (
	defaultRPCV1Timeout        = 30 * time.Second
	balanceOfReadGas    uint64 = 100_000
)

// RPCV1Config configures RPCV1Simulator (ModeRPCSimulateV1), the explicit opt-in
// remote eth_simulateV1 fallback backend.
type RPCV1Config struct {
	// ChainID must be core.Sepolia (11155111) or core.Anvil (31337). Mainnet is refused.
	ChainID core.ChainID
	// Endpoint is the PurposeSim capability handle used to build a read-only rpc.Client.
	Endpoint *egress.RPCEndpoint
	// Caller optionally supplies a read.Caller when Endpoint is nil (primarily for tests).
	Caller read.Caller
	// Amsterdam enables EIP-7708 native ETH transfer log checks (index 0).
	Amsterdam bool
	// Timeout bounds one RPC simulation run (default 30s).
	Timeout time.Duration
}

// RPCV1Simulator executes pre-approval transaction simulation using eth_simulateV1
// strictly over a read-only chain/rpc client bound to a PurposeSim egress endpoint.
// Every result carries ModeRPCSimulateV1 and the RPC_TRUSTED_SIMULATION warning.
type RPCV1Simulator struct {
	cfg    RPCV1Config
	caller read.Caller
}

// NewRPCV1Simulator validates cfg and constructs an RPCV1Simulator.
func NewRPCV1Simulator(cfg RPCV1Config) (*RPCV1Simulator, error) {
	if err := cfg.ChainID.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidEndpoint, err)
	}
	var caller read.Caller
	if cfg.Endpoint != nil {
		if cfg.Endpoint.Purpose() != egress.PurposeSim {
			return nil, fmt.Errorf("%w: RPCV1Simulator requires PurposeSim endpoint (got %s)", ErrInvalidEndpoint, cfg.Endpoint.Purpose())
		}
		client, err := rpc.New(cfg.Endpoint)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidEndpoint, err)
		}
		caller = client
	} else if cfg.Caller != nil {
		caller = cfg.Caller
	} else {
		return nil, fmt.Errorf("%w: missing PurposeSim endpoint", ErrInvalidEndpoint)
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultRPCV1Timeout
	}
	return &RPCV1Simulator{
		cfg:    cfg,
		caller: caller,
	}, nil
}

// Simulate runs a single payment (or single delegated redemption when Funder is set)
// via eth_simulateV1 at the pinned block.
func (s *RPCV1Simulator) Simulate(ctx context.Context, req Request) (Result, error) {
	if err := validateSingleRequest(req, s.cfg.ChainID); err != nil {
		return Result{}, err
	}
	// ponytail: swaps simulate on Anvil only; add CheckSwap here when the RPC fallback must cover them.
	if req.Swap != nil {
		return Result{}, fmt.Errorf("%w: %w", ErrUnavailable, ErrSwapNeedsAnvil)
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
	})
}

// SimulateBatch runs an EIP-7702 / ERC-7821 atomic batch of 2 to 10 payments
// via eth_simulateV1 at the pinned block.
func (s *RPCV1Simulator) SimulateBatch(ctx context.Context, req BatchRequest) (Result, error) {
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

// SimulateRedemption runs 1 to 10 MetaMask Delegation Framework v1.3.0 redemptions
// via eth_simulateV1 at the pinned block.
func (s *RPCV1Simulator) SimulateRedemption(ctx context.Context, req RedemptionRequest) (Result, error) {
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

// SimulateRedemptionBatch runs 2 to 10 MetaMask Delegation Framework v1.3.0 redemptions
// via eth_simulateV1 at the pinned block.
func (s *RPCV1Simulator) SimulateRedemptionBatch(ctx context.Context, req RedemptionRequest) (Result, error) {
	if len(req.Payments) < decode.MinBatch || len(req.Payments) > decode.MaxBatch {
		return Result{}, fmt.Errorf("%w: redemption batch requires %d to %d payments", ErrInvalidRequest, decode.MinBatch, decode.MaxBatch)
	}
	return s.SimulateRedemption(ctx, req)
}

type simV1CallResult struct {
	ReturnData hexutil.Bytes  `json:"returnData"`
	Logs       []types.Log    `json:"logs"`
	GasUsed    hexutil.Uint64 `json:"gasUsed"`
	Status     hexutil.Uint64 `json:"status"`
	Error      *struct {
		Code int    `json:"code"`
		Data string `json:"data,omitempty"`
	} `json:"error,omitempty"`
}

type simV1BlockResult struct {
	BaseFeePerGas *hexutil.Big      `json:"baseFeePerGas,omitempty"`
	Calls         []simV1CallResult `json:"calls"`
}

type balanceCheckTarget struct {
	role  string // "sender", "funder", or "recipient"
	owner core.Address
	token core.Address
}

func (s *RPCV1Simulator) execute(ctx context.Context, plan execPlan) (result Result, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	corrID := plan.correlationID
	if corrID == "" || corrID.Validate() != nil {
		corrID, _ = core.NewCorrelationID()
	}
	ctx = core.WithRef(ctx, corrID)

	runCtx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()

	// Verify pinned block + chain before simulation starts.
	if err := checkSource(runCtx, s.caller, s.cfg.ChainID, plan.head); err != nil {
		return Result{}, err
	}

	// Deferred end-of-sim checkSource detects reorgs or chain switches during simulation.
	defer func() {
		checkCtx, done := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer done()
		checkErr := checkSource(checkCtx, s.caller, s.cfg.ChainID, plan.head)
		if checkErr != nil {
			if errors.Is(checkErr, ErrBlockReplaced) || err == nil {
				result, err = Result{}, checkErr
			}
		}
	}()

	blockHex := hexutil.EncodeUint64(plan.head.Number)
	beforeEff, err := s.captureStateAt(runCtx, blockHex, plan)
	if err != nil {
		return Result{}, fmt.Errorf("%w: before state: %w", ErrUnavailable, err)
	}

	var stateOverrides map[string]any
	needsBatchDelegation := false
	if plan.isBatch {
		designator := eip7702Designator(plan.delegator)
		if !bytes.Equal(beforeEff.SenderBefore.Code, designator) {
			if len(beforeEff.SenderBefore.Code) > 0 {
				if _, is7702 := preflight.IsEIP7702DelegationCode(beforeEff.SenderBefore.Code); !is7702 {
					return Result{}, fmt.Errorf("%w: sender has non-7702 bytecode", ErrInvalidRequest)
				}
			}
			needsBatchDelegation = true
			stateOverrides = map[string]any{
				plan.payload.From.LowerHex(): map[string]any{
					"code": hexutil.Encode(designator),
				},
			}
		}
	}

	baseRes := Result{
		Mode:        ModeRPCSimulateV1,
		BlockNumber: plan.head.Number,
		BlockHash:   plan.head.Hash,
		Warnings:    rpcTrustedWarnings(),
	}

	baseFee, priorityFee, err := s.feeQuoteAt(runCtx, blockHex, plan.head)
	if err != nil {
		return Result{}, fmt.Errorf("%w: fees: %w", ErrUnavailable, err)
	}

	var fees FeeQuote
	if !needsBatchDelegation {
		estimate, revData, estErr := s.estimateGasAt(runCtx, blockHex, plan.payload)
		if estErr != nil {
			if errors.Is(estErr, ErrReverted) {
				baseRes.RevertData = revData
				return baseRes, &CallRevertError{Index: plan.revertIndex(), Data: revData[:min(len(revData), maxRevertData)]}
			}
			return Result{}, fmt.Errorf("%w: eth_estimateGas: %w", ErrUnavailable, estErr)
		}
		fees, err = quotePaymentFees(baseFee, priorityFee, estimate)
		if err != nil {
			return Result{}, err
		}
		baseRes.Fees = fees
		if err := checkFeeCap(fees, plan.feeCapWei); err != nil {
			return baseRes, err
		}
		maxCost := addBig(fees.MaxTotalFeeWei, plan.payload.Value.BigInt())
		if beforeEff.SenderBefore.ETH == nil || beforeEff.SenderBefore.ETH.Cmp(maxCost) < 0 {
			return baseRes, ErrGasFunds
		}
	} else {
		// Sender is not yet EIP-7702 delegated; quote with GasCap budget for eth_simulateV1
		// and enforce exact GasLimit / FeeCap / GasFunds using call 0's GasUsed + EIP7702AuthGas.
		maxFee := new(big.Int).Add(new(big.Int).Lsh(baseFee, 1), priorityFee)
		fees = FeeQuote{
			BaseFee:        new(big.Int).Set(baseFee),
			PriorityFee:    new(big.Int).Set(priorityFee),
			MaxFee:         maxFee,
			GasLimit:       GasCap,
			MaxTotalFeeWei: new(big.Int).Mul(new(big.Int).SetUint64(GasCap), maxFee),
		}
	}

	// Build simulated blocks:
	//   Block 0, Call 0:    the actual payment / batch / redemption tx under real baseFee + validation:true
	//   Block 1, Calls 0..K-1 (when ERC-20 balanceOf reads are needed):
	//                       read-only post-tx balanceOf(sender/funder/recipient) with
	//                       blockOverrides.baseFeePerGas = 0x0 and maxFeePerGas = 0x0 so
	//                       strict validation:true nodes (Geth/Nethermind/Reth) never reject
	//                       the zero-address read calls with -38012 (max fee < base fee).
	txCall := map[string]any{
		"from":                 plan.payload.From.LowerHex(),
		"to":                   plan.payload.To.LowerHex(),
		"value":                hexutil.EncodeBig(plan.payload.Value.BigInt()),
		"data":                 hexutil.Encode(plan.payload.Data),
		"gas":                  hexutil.Uint64(fees.GasLimit),
		"maxFeePerGas":         (*hexutil.Big)(fees.MaxFee),
		"maxPriorityFeePerGas": (*hexutil.Big)(fees.PriorityFee),
		"type":                 "0x2",
	}

	var balanceCalls []map[string]any
	var targets []balanceCheckTarget

	for _, tok := range plan.reg.Tokens() {
		if tok.IsNative() {
			continue
		}
		if _, present := beforeEff.SenderBefore.Tokens[tok.Address]; !present {
			continue
		}
		targets = append(targets, balanceCheckTarget{
			role:  "sender",
			owner: plan.payload.From,
			token: tok.Address,
		})
		balanceCalls = append(balanceCalls, map[string]any{
			"to":           tok.Address.LowerHex(),
			"data":         hexutil.Encode(encodeBalanceOf(plan.payload.From)),
			"gas":          hexutil.Uint64(balanceOfReadGas),
			"maxFeePerGas": "0x0",
		})
	}
	if !plan.funder.IsZero() {
		for _, tok := range plan.reg.Tokens() {
			if tok.IsNative() {
				continue
			}
			if beforeEff.FunderBefore == nil {
				continue
			}
			if _, present := beforeEff.FunderBefore.Tokens[tok.Address]; !present {
				continue
			}
			targets = append(targets, balanceCheckTarget{
				role:  "funder",
				owner: plan.funder,
				token: tok.Address,
			})
			balanceCalls = append(balanceCalls, map[string]any{
				"to":           tok.Address.LowerHex(),
				"data":         hexutil.Encode(encodeBalanceOf(plan.funder)),
				"gas":          hexutil.Uint64(balanceOfReadGas),
				"maxFeePerGas": "0x0",
			})
		}
	}

	type recipTok struct {
		recipient core.Address
		token     core.Address
	}
	seenRecipTok := make(map[recipTok]bool)
	for _, p := range plan.payments {
		if p.IsNative() {
			continue
		}
		k := recipTok{recipient: p.To, token: p.Token}
		if seenRecipTok[k] {
			continue
		}
		seenRecipTok[k] = true
		targets = append(targets, balanceCheckTarget{
			role:  "recipient",
			owner: p.To,
			token: p.Token,
		})
		balanceCalls = append(balanceCalls, map[string]any{
			"to":           p.Token.LowerHex(),
			"data":         hexutil.Encode(encodeBalanceOf(p.To)),
			"gas":          hexutil.Uint64(balanceOfReadGas),
			"maxFeePerGas": "0x0",
		})
	}

	txBlockCall := map[string]any{
		"calls": []map[string]any{txCall},
	}
	if len(stateOverrides) > 0 {
		txBlockCall["stateOverrides"] = stateOverrides
	}
	blockStateCalls := []map[string]any{txBlockCall}
	if len(balanceCalls) > 0 {
		blockStateCalls = append(blockStateCalls, map[string]any{
			"blockOverrides": map[string]any{
				"baseFeePerGas": "0x0",
			},
			"calls": balanceCalls,
		})
	}

	// Strictly set validation: true and traceTransfers: false (avoiding the
	// Amsterdam synthetic 0xEeee... duplicate native transfer bug).
	simPayload := map[string]any{
		"blockStateCalls": blockStateCalls,
		"validation":      true,
		"traceTransfers":  false,
	}

	rawSim, simErr := s.caller.Call(runCtx, "eth_simulateV1", simPayload, blockHex)
	if simErr != nil {
		var rem *rpc.RemoteError
		if errors.As(simErr, &rem) && (rem.Code == -32601 || rem.Code == -32602) {
			return Result{}, fmt.Errorf("%w: RPC returned code %d", ErrSimulateV1Unsupported, rem.Code)
		}
		return Result{}, fmt.Errorf("%w: eth_simulateV1: %w", ErrUnavailable, simErr)
	}

	wantBlocks := len(blockStateCalls)
	var blocks []simV1BlockResult
	if err := json.Unmarshal(rawSim, &blocks); err != nil || len(blocks) != wantBlocks {
		return Result{}, fmt.Errorf("%w: malformed eth_simulateV1 response", ErrUnavailable)
	}
	simBlock := blocks[0]
	if len(simBlock.Calls) != 1 {
		return Result{}, fmt.Errorf("%w: eth_simulateV1 returned %d tx calls, want 1", ErrUnavailable, len(simBlock.Calls))
	}
	var balanceResults []simV1CallResult
	if len(targets) > 0 {
		balanceResults = blocks[1].Calls
		if len(balanceResults) != len(targets) {
			return Result{}, fmt.Errorf("%w: eth_simulateV1 returned %d balance calls, want %d", ErrUnavailable, len(balanceResults), len(targets))
		}
	}

	call0 := simBlock.Calls[0]
	if uint64(call0.Status) != 1 {
		if len(call0.ReturnData) > 0 {
			baseRes.RevertData = slices.Clone(call0.ReturnData)
		} else if call0.Error != nil && call0.Error.Data != "" {
			if b, bErr := parseHexBytes(call0.Error.Data); bErr == nil {
				baseRes.RevertData = b
			}
		}
		return baseRes, &CallRevertError{Index: plan.revertIndex(), Data: baseRes.RevertData[:min(len(baseRes.RevertData), maxRevertData)]}
	}

	if needsBatchDelegation {
		var qErr error
		fees, qErr = quoteFees(baseFee, priorityFee, uint64(call0.GasUsed)+EIP7702AuthGas)
		if qErr != nil {
			return Result{}, qErr
		}
		baseRes.Fees = fees
		if err := checkFeeCap(fees, plan.feeCapWei); err != nil {
			return baseRes, err
		}
		if beforeEff.SenderBefore.ETH == nil || beforeEff.SenderBefore.ETH.Cmp(fees.MaxTotalFeeWei) < 0 {
			return baseRes, ErrGasFunds
		}
	}

	simBaseFee := baseFee
	if simBlock.BaseFeePerGas != nil {
		simBaseFee = simBlock.BaseFeePerGas.ToInt()
	}
	var effGasPrice *big.Int
	if simBaseFee.Cmp(fees.MaxFee) > 0 {
		effGasPrice = new(big.Int).Set(simBaseFee)
	} else {
		effGasPrice = new(big.Int).Add(simBaseFee, fees.PriorityFee)
		if effGasPrice.Cmp(fees.MaxFee) > 0 {
			effGasPrice = new(big.Int).Set(fees.MaxFee)
		}
	}
	fees.GasUsed = uint64(call0.GasUsed)
	fees.EffectiveGasPrice = effGasPrice
	baseRes.Fees = fees

	// Parse post-tx ERC-20 balanceOf results from Calls 1..K.
	senderAfterTokens := make(map[core.Address]*big.Int)
	var funderAfterTokens map[core.Address]*big.Int
	if !plan.funder.IsZero() {
		funderAfterTokens = make(map[core.Address]*big.Int)
	}
	recipAfter := make(map[core.Address]AccountState, len(beforeEff.RecipientsBefore))
	for addr, rb := range beforeEff.RecipientsBefore {
		recipAfter[addr] = AccountState{
			Address: addr,
			Code:    slices.Clone(rb.Code),
			Tokens:  make(map[core.Address]*big.Int),
		}
	}

	for i, target := range targets {
		cr := balanceResults[i]
		if uint64(cr.Status) != 1 || len(cr.ReturnData) != 32 {
			return Result{}, fmt.Errorf("%w: post-tx balanceOf call %d failed or returned %d bytes", ErrUnavailable, i+1, len(cr.ReturnData))
		}
		bal := new(big.Int).SetBytes(cr.ReturnData)
		switch target.role {
		case "sender":
			senderAfterTokens[target.token] = bal
		case "funder":
			funderAfterTokens[target.token] = bal
		case "recipient":
			st := recipAfter[target.owner]
			if st.Tokens == nil {
				st.Tokens = make(map[core.Address]*big.Int)
			}
			st.Tokens[target.token] = bal
			recipAfter[target.owner] = st
		}
	}

	eff := Effects{
		SenderBefore: beforeEff.SenderBefore,
		SenderAfter: AccountState{
			Address: plan.payload.From,
			Nonce:   beforeEff.SenderBefore.Nonce + 1,
			Code:    slices.Clone(beforeEff.SenderBefore.Code),
			Tokens:  senderAfterTokens,
		},
		FunderBefore:     beforeEff.FunderBefore,
		RecipientsBefore: beforeEff.RecipientsBefore,
		RecipientsAfter:  recipAfter,
		RawLogs:          slices.Clone(call0.Logs),
	}
	if beforeEff.FunderBefore != nil {
		eff.FunderAfter = &AccountState{
			Address: plan.funder,
			Nonce:   beforeEff.FunderBefore.Nonce,
			Code:    slices.Clone(beforeEff.FunderBefore.Code),
			Tokens:  funderAfterTokens,
		}
	}
	if len(plan.payments) == 1 {
		rBefore := beforeEff.RecipientsBefore[plan.payments[0].To]
		rAfter := recipAfter[plan.payments[0].To]
		eff.RecipientBefore = &rBefore
		eff.RecipientAfter = &rAfter
	}
	if decodedLogs, decErr := DecodeLogs(call0.Logs); decErr == nil {
		eff.TransferLogs = decodedLogs
	}
	baseRes.Effects = eff

	diffs := checkRPCV1Effects(plan.payload.From, plan.funder, plan.payments, eff, fees, s.cfg.Amsterdam)
	if len(diffs) > 0 {
		baseRes.Differences = diffs
		return baseRes, fmt.Errorf("%w: %d unexpected effect(s)", ErrEffects, len(diffs))
	}
	return baseRes, nil
}

// estimateGasAt returns the revert data with ErrReverted, as AnvilSimulator.estimateGas does.
func (s *RPCV1Simulator) estimateGasAt(ctx context.Context, blockHex string, payload chain.Payload) (uint64, []byte, error) {
	callObj := map[string]any{
		"from":       payload.From.LowerHex(),
		"to":         payload.To.LowerHex(),
		"value":      hexutil.EncodeBig(payload.Value.BigInt()),
		"data":       hexutil.Encode(payload.Data),
		"accessList": []any{},
	}
	raw, err := s.caller.Call(ctx, "eth_estimateGas", callObj, blockHex)
	if err != nil {
		var rem *rpc.RemoteError
		if errors.As(err, &rem) && rem.Code == 3 {
			return 0, rem.RevertData(), ErrReverted
		}
		return 0, nil, err
	}
	val, err := parseJSONQuantity(raw, 64)
	if err != nil {
		return 0, nil, err
	}
	return val.Uint64(), nil, nil
}

func (s *RPCV1Simulator) feeQuoteAt(ctx context.Context, blockHex string, pinned read.Head) (*big.Int, *big.Int, error) {
	var baseFee *big.Int
	if !pinned.BaseFeeWei.IsZero() {
		baseFee = pinned.BaseFeeWei.BigInt()
	} else {
		blkRaw, err := s.caller.Call(ctx, "eth_getBlockByNumber", blockHex, false)
		if err != nil {
			return nil, nil, err
		}
		var hdr struct {
			BaseFee *hexutil.Big `json:"baseFeePerGas"`
		}
		if err := json.Unmarshal(blkRaw, &hdr); err != nil || hdr.BaseFee == nil {
			return nil, nil, fmt.Errorf("%w: block missing baseFeePerGas", ErrUnavailable)
		}
		baseFee = hdr.BaseFee.ToInt()
	}

	prioRaw, prioErr := s.caller.Call(ctx, "eth_maxPriorityFeePerGas")
	if prioErr == nil {
		if prio, err := parseJSONQuantity(prioRaw, 256); err == nil {
			return baseFee, prio, nil
		}
	}

	fallback, fbErr := feeHistoryMedian(ctx, s.caller.Call, pinned.Number)
	if fbErr != nil {
		return nil, nil, fbErr
	}
	return baseFee, fallback, nil
}

func (s *RPCV1Simulator) captureStateAt(ctx context.Context, blockHex string, plan execPlan) (Effects, error) {
	paid := paidTokenSet(plan.payments)
	senderState, err := s.readAccountAt(ctx, blockHex, plan.payload.From, plan.reg, paid)
	if err != nil {
		return Effects{}, err
	}
	eff := Effects{
		SenderBefore:     senderState,
		RecipientsBefore: make(map[core.Address]AccountState),
	}
	if !plan.funder.IsZero() {
		funderState, err := s.readAccountAt(ctx, blockHex, plan.funder, plan.reg, paid)
		if err != nil {
			return Effects{}, err
		}
		eff.FunderBefore = &funderState
	}

	for _, p := range plan.payments {
		st, ok := eff.RecipientsBefore[p.To]
		if !ok {
			ethRaw, err := s.caller.Call(ctx, "eth_getBalance", p.To.LowerHex(), blockHex)
			if err != nil {
				return Effects{}, err
			}
			ethBal, err := parseJSONQuantity(ethRaw, 256)
			if err != nil {
				return Effects{}, err
			}
			codeRaw, err := s.caller.Call(ctx, "eth_getCode", p.To.LowerHex(), blockHex)
			if err != nil {
				return Effects{}, err
			}
			code, err := parseJSONHexBytes(codeRaw)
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
				bal, err := s.readTokenBalanceAt(ctx, blockHex, p.Token, p.To)
				if err != nil {
					return Effects{}, err
				}
				st.Tokens[p.Token] = bal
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

func (s *RPCV1Simulator) readAccountAt(ctx context.Context, blockHex string, addr core.Address, reg registry.Registry, paid map[core.Address]bool) (AccountState, error) {
	ethRaw, err := s.caller.Call(ctx, "eth_getBalance", addr.LowerHex(), blockHex)
	if err != nil {
		return AccountState{}, err
	}
	ethBal, err := parseJSONQuantity(ethRaw, 256)
	if err != nil {
		return AccountState{}, err
	}
	nonceRaw, err := s.caller.Call(ctx, "eth_getTransactionCount", addr.LowerHex(), blockHex)
	if err != nil {
		return AccountState{}, err
	}
	nonceVal, err := parseJSONQuantity(nonceRaw, 64)
	if err != nil {
		return AccountState{}, err
	}
	codeRaw, err := s.caller.Call(ctx, "eth_getCode", addr.LowerHex(), blockHex)
	if err != nil {
		return AccountState{}, err
	}
	code, err := parseJSONHexBytes(codeRaw)
	if err != nil {
		return AccountState{}, err
	}
	tokens := make(map[core.Address]*big.Int)
	for _, tok := range reg.Tokens() {
		if tok.IsNative() {
			continue
		}
		bal, err := s.readTokenBalanceAt(ctx, blockHex, tok.Address, addr)
		if err != nil {
			if s.cfg.ChainID == core.Anvil && !paid[tok.Address] {
				tokCodeRaw, cErr := s.caller.Call(ctx, "eth_getCode", tok.Address.LowerHex(), blockHex)
				if cErr == nil {
					if tokCode, pErr := parseJSONHexBytes(tokCodeRaw); pErr == nil && len(tokCode) == 0 {
						continue
					}
				}
			}
			return AccountState{}, err
		}
		tokens[tok.Address] = bal
	}
	return AccountState{
		Address: addr,
		ETH:     ethBal,
		Nonce:   nonceVal.Uint64(),
		Code:    code,
		Tokens:  tokens,
	}, nil
}

func (s *RPCV1Simulator) readTokenBalanceAt(ctx context.Context, blockHex string, token, owner core.Address) (*big.Int, error) {
	callObj := map[string]any{
		"to":   token.LowerHex(),
		"data": hexutil.Encode(encodeBalanceOf(owner)),
	}
	raw, err := s.caller.Call(ctx, "eth_call", callObj, blockHex)
	if err != nil {
		return nil, err
	}
	out, err := parseJSONHexBytes(raw)
	if err != nil || len(out) != 32 {
		return nil, fmt.Errorf("%w: balanceOf returned %d bytes", ErrUnavailable, len(out))
	}
	return new(big.Int).SetBytes(out), nil
}
