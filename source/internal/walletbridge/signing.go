package walletbridge

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"unicode"

	"accesslayer/internal/chain/decode"
	"accesslayer/internal/core"
)

const (
	// MinBatchCalls and MaxBatchCalls bound EIP-5792 / EIP-7702 atomic batch operations.
	MinBatchCalls = decode.MinBatch
	MaxBatchCalls = decode.MaxBatch

	maxGrantResultBodyBytes = 32768
	maxRawGrantBytes        = 24576
	maxBatchCallIDLen       = 128
	maxJustificationLen     = 160
)

var (
	// ErrInvalidSignRequest indicates a typed signing request failed Go validation.
	ErrInvalidSignRequest = errors.New("walletbridge: invalid sign transaction request")
	// ErrInvalidBatchRequest indicates a typed batch request failed Go validation.
	ErrInvalidBatchRequest = errors.New("walletbridge: invalid batch transaction request")
	// ErrInvalidGrantRequest indicates a typed ERC-7715 grant request failed Go validation.
	ErrInvalidGrantRequest = errors.New("walletbridge: invalid grant request")
)

// CallSummary carries the canonical payment fields cross-checked in Go (via
// chain/decode) and independently in plain TypeScript inside the bridge page.
type CallSummary struct {
	Kind      string `json:"kind"`            // "eth", "erc20", "swap", "approve" + "sell" (a token sale, in a batch only), or "approve" + "trade" (DA-84)
	Asset     string `json:"asset"`           // e.g. "ETH", "USDC"
	Recipient string `json:"recipient"`       // strict EIP-55 recipient address
	Amount    string `json:"amount"`          // canonical unsigned base-unit decimal string
	Token     string `json:"token,omitempty"` // strict EIP-55 token contract (erc20), or the token bought (swap)
	Decimals  uint8  `json:"decimals"`
	// Trade fields (kinds "approve" and "trade", DA-84). For a trade,
	// Asset/Token/Amount describe the input (Token is WETH9 for ETH input) and
	// Recipient is the trader; for an approval, Spender is the router.
	AssetOut     string `json:"assetOut,omitempty"`
	TokenOut     string `json:"tokenOut,omitempty"`
	MinOut       string `json:"minOut,omitempty"`
	DecimalsOut  uint8  `json:"decimalsOut,omitempty"`
	Spender      string `json:"spender,omitempty"`
	Receiver     string `json:"receiver,omitempty"`
	Source       string `json:"source,omitempty"`
	LoanFee      uint32 `json:"loanFee"` // always sent: a Balancer loan has fee 0
	BuyFee       uint32 `json:"buyFee,omitempty"`
	SellFee      uint32 `json:"sellFee,omitempty"`
	MinProfit    string `json:"minProfit,omitempty"`
	Destination  string `json:"destination,omitempty"`
	Domain       uint32 `json:"domain,omitempty"`
	MaxFee       string `json:"maxFee,omitempty"`
	Finality     uint32 `json:"finality,omitempty"`
	Market       string `json:"market,omitempty"`
	Side         string `json:"side,omitempty"`
	OrderType    uint8  `json:"orderType,omitempty"`
	SizeUSD      string `json:"sizeUsd,omitempty"`
	Trigger      string `json:"trigger,omitempty"`
	Acceptable   string `json:"acceptable,omitempty"`
	ExecutionFee string `json:"executionFee,omitempty"`
	LPData       string `json:"lpData,omitempty"`
}

// SignTxRequest is the typed request for a single ETH or ERC-20 transfer via eth_sendTransaction.
type SignTxRequest struct {
	From                 string
	To                   string
	ChainID              core.ChainID
	ValueWei             core.Units
	Data                 []byte
	MaxFeePerGas         *big.Int
	MaxPriorityFeePerGas *big.Int
	Summary              CallSummary
	// BeforeOpen persists the operation ID before the browser receives its token.
	BeforeOpen func(context.Context, Operation) error
}

// SignTxResult is the validated outcome of KindSignTx.
type SignTxResult struct {
	TxHash  [32]byte     `json:"-"`
	From    core.Address `json:"-"`
	ChainID core.ChainID `json:"chainId"`
}

// BatchCallSpec describes one constituent call inside a typed KindSendBatch request.
type BatchCallSpec struct {
	To       string
	ValueWei core.Units
	Data     []byte
	Summary  CallSummary
}

// SendBatchRequest is the typed request for a 2-to-10-call atomic EIP-5792 batch.
type SendBatchRequest struct {
	From    string
	ChainID core.ChainID
	Calls   []BatchCallSpec
	// BeforeOpen persists the operation ID before the browser receives its token.
	BeforeOpen func(context.Context, Operation) error
}

// SendBatchResult is the validated outcome of KindSendBatch.
type SendBatchResult struct {
	BatchCallID string       `json:"batchCallId"`
	TxHash      [32]byte     `json:"-"`
	From        core.Address `json:"-"`
	ChainID     core.ChainID `json:"chainId"`
}

// GrantPermissionType enumerates supported ERC-7715 permission kinds.
type GrantPermissionType string

const (
	GrantNativeAllowance GrantPermissionType = "native-token-allowance"
	GrantERC20Allowance  GrantPermissionType = "erc20-token-allowance"
	GrantNativePeriodic  GrantPermissionType = "native-token-periodic"
	GrantERC20Periodic   GrantPermissionType = "erc20-token-periodic"
)

// RequestGrantRequest is the typed request for an ERC-7715 wallet_requestExecutionPermissions call.
type RequestGrantRequest struct {
	From            string
	SessionSigner   string
	ChainID         core.ChainID
	PermissionType  GrantPermissionType
	Asset           string
	Token           string
	Decimals        uint8
	Recipients      []string
	AllowanceAmount core.Units
	PeriodAmount    core.Units
	PeriodSeconds   uint64
	StartTime       uint64
	Expiry          uint64
	Justification   string
	// X402 requests an x402 budget (DA-51): an ERC-20 periodic grant with no recipients
	// and no payee rule.
	X402       bool
	BeforeOpen func(context.Context, Operation) error
}

// RequestGrantResult is the validated outcome of KindRequestGrant.
type RequestGrantResult struct {
	RawGrantJSON json.RawMessage `json:"rawGrantJson"`
	From         core.Address    `json:"-"`
	ChainID      core.ChainID    `json:"chainId"`
}

type sessionCall struct {
	To       string      `json:"to"`
	ValueHex string      `json:"valueHex"`
	DataHex  string      `json:"dataHex"`
	Summary  CallSummary `json:"summary"`
}

type sessionSignTx struct {
	From                    string      `json:"from"`
	To                      string      `json:"to"`
	ValueHex                string      `json:"valueHex"`
	DataHex                 string      `json:"dataHex"`
	MaxFeePerGasHex         string      `json:"maxFeePerGasHex,omitempty"`
	MaxPriorityFeePerGasHex string      `json:"maxPriorityFeePerGasHex,omitempty"`
	Summary                 CallSummary `json:"summary"`
}

type sessionSendBatch struct {
	From  string        `json:"from"`
	Calls []sessionCall `json:"calls"`
}

type sessionRequestGrant struct {
	From            string   `json:"from"`
	SessionSigner   string   `json:"sessionSigner"`
	PermissionType  string   `json:"permissionType"`
	Asset           string   `json:"asset"`
	Token           string   `json:"token,omitempty"`
	Decimals        uint8    `json:"decimals"`
	Recipients      []string `json:"recipients"`
	AllowanceHex    string   `json:"allowanceHex,omitempty"`
	PeriodAmountHex string   `json:"periodAmountHex,omitempty"`
	PeriodSeconds   uint64   `json:"periodSeconds"`
	StartTime       uint64   `json:"startTime"`
	Expiry          uint64   `json:"expiry"`
	Justification   string   `json:"justification,omitempty"`
	X402            bool     `json:"x402,omitempty"`
}

// validateSignTxRequest validates the call and optional EIP-1559 fee suggestions.
func validateSignTxRequest(req SignTxRequest) (core.Address, *sessionSignTx, error) {
	owner, payload, err := validateSignTxCall(req)
	if err != nil {
		return core.Address{}, nil, err
	}
	if req.MaxFeePerGas != nil {
		if req.MaxFeePerGas.Sign() <= 0 || req.MaxFeePerGas.BitLen() > 256 {
			return core.Address{}, nil, ErrInvalidSignRequest
		}
		payload.MaxFeePerGasHex = "0x" + req.MaxFeePerGas.Text(16)
	}
	if tip := req.MaxPriorityFeePerGas; tip != nil {
		if req.MaxFeePerGas == nil || tip.Sign() < 0 || tip.BitLen() > 256 || tip.Cmp(req.MaxFeePerGas) > 0 {
			return core.Address{}, nil, ErrInvalidSignRequest
		}
		payload.MaxPriorityFeePerGasHex = "0x" + tip.Text(16)
	}
	return owner, payload, nil
}

// validateSignTxCall verifies the transaction against its typed summary.
func validateSignTxCall(req SignTxRequest) (core.Address, *sessionSignTx, error) {
	if decode.MorphoKind(req.Summary.Kind) {
		owner, err := parseStrictEIP55(req.From)
		if err != nil {
			return core.Address{}, nil, err
		}
		return validateMorphoRequest(req, owner, false)
	}
	if strings.HasPrefix(req.Summary.Kind, "lp_") {
		owner, err := parseStrictEIP55(req.From)
		if err != nil {
			return core.Address{}, nil, err
		}
		return validateLPRequest(req, owner)
	}
	gmxKind := req.Summary.Kind == "gmx_order" || req.Summary.Kind == "gmx_cancel"
	if req.Summary.Kind == "weth_wrap" {
		fromAddr, err := parseStrictEIP55(req.From)
		if err != nil || fromAddr.IsZero() {
			return core.Address{}, nil, fmt.Errorf("%w: invalid EIP-55 sender address", ErrInvalidSignRequest)
		}
		return validateWrapRequest(req, fromAddr)
	}
	if err := req.ChainID.Validate(); err != nil {
		return core.Address{}, nil, fmt.Errorf("%w: %w", ErrInvalidSignRequest, err)
	}
	if gmxKind && req.ChainID != core.ArbitrumSepolia {
		return core.Address{}, nil, fmt.Errorf("%w: unsupported GMX chain %d", ErrInvalidSignRequest, req.ChainID)
	}
	fromAddr, err := parseStrictEIP55(req.From)
	if err != nil || fromAddr.IsZero() {
		return core.Address{}, nil, fmt.Errorf("%w: invalid EIP-55 sender address", ErrInvalidSignRequest)
	}
	if gmxKind {
		return validateGMXRequest(req, fromAddr)
	}
	if strings.HasPrefix(req.Summary.Kind, "lend_") {
		return validateLendingRequest(req, fromAddr)
	}
	if strings.HasPrefix(req.Summary.Kind, "stake_") {
		return validateStakingRequest(req, fromAddr)
	}
	if strings.HasPrefix(req.Summary.Kind, "flash_") || req.Summary.Kind == "bridge_deposit" || strings.HasPrefix(req.Summary.Kind, "cctp_") {
		return validateFlashBridgeRequest(req, fromAddr)
	}
	// A lone approve is signed only as an order's standing allowance to the chain's pinned
	// SwapRouter02 (DA-104); any other approval pairs with its spend in one batch.
	if req.Summary.Kind == "sell" || req.Summary.Kind == "approve" && !pinnedTradeRouter(req.ChainID, req.Summary.Spender) {
		return core.Address{}, nil, fmt.Errorf("%w: a token sale is signed only as an approve + sell batch", ErrInvalidSignRequest)
	}
	if req.Summary.Kind == "swap" && req.ChainID != core.Sepolia {
		return core.Address{}, nil, fmt.Errorf("%w: Uniswap V2 swaps require Sepolia", ErrInvalidSignRequest)
	}
	call, err := validateTypedCall(fromAddr, req.To, req.ValueWei, req.Data, req.Summary)
	if err != nil {
		return core.Address{}, nil, fmt.Errorf("%w: %w", ErrInvalidSignRequest, err)
	}
	// A single-transaction trade spends ETH, or a token through the user's standing
	// allowance to the pinned router (DA-104); any other token input needs its approval in
	// the same atomic batch.
	if (call.Summary.Kind == "approve" || call.Summary.Kind == "trade" && !strings.EqualFold(call.Summary.Asset, "ETH")) && !pinnedTradeRouter(req.ChainID, call.Summary.Spender) {
		return core.Address{}, nil, fmt.Errorf("%w: a token trade needs its approval in one atomic batch", ErrInvalidSignRequest)
	}
	return fromAddr, &sessionSignTx{
		From:     fromAddr.Checksum(),
		To:       call.To,
		ValueHex: call.ValueHex,
		DataHex:  call.DataHex,
		Summary:  call.Summary,
	}, nil
}

func validateSendBatchRequest(req SendBatchRequest) (core.Address, *sessionSendBatch, error) {
	if err := req.ChainID.Validate(); err != nil {
		return core.Address{}, nil, fmt.Errorf("%w: %w", ErrInvalidBatchRequest, err)
	}
	fromAddr, err := parseStrictEIP55(req.From)
	if err != nil || fromAddr.IsZero() {
		return core.Address{}, nil, fmt.Errorf("%w: invalid EIP-55 sender address", ErrInvalidBatchRequest)
	}
	if len(req.Calls) < MinBatchCalls || len(req.Calls) > MaxBatchCalls {
		return core.Address{}, nil, fmt.Errorf("%w: batch requires %d to %d calls", ErrInvalidBatchRequest, MinBatchCalls, MaxBatchCalls)
	}
	upgrades := 0
	for _, c := range req.Calls {
		if c.Summary.Kind == upgradeKind {
			upgrades++
		}
	}
	if upgrades > 0 && upgrades != len(req.Calls) {
		return core.Address{}, nil, fmt.Errorf("%w: an upgrade batch holds upgrade calls only", ErrInvalidBatchRequest)
	}
	calls := make([]sessionCall, len(req.Calls))
	for i, c := range req.Calls {
		validated, err := validateTypedCall(fromAddr, c.To, c.ValueWei, c.Data, c.Summary)
		if err != nil {
			return core.Address{}, nil, fmt.Errorf("%w: call %d: %w", ErrInvalidBatchRequest, i, err)
		}
		calls[i] = validated
	}
	for _, call := range calls {
		if strings.HasPrefix(call.Summary.Kind, "lp_") && req.ChainID != core.Sepolia {
			return core.Address{}, nil, fmt.Errorf("%w: Uniswap actions require Sepolia", ErrInvalidBatchRequest)
		}
		if strings.HasPrefix(call.Summary.Kind, "stake_") && req.ChainID != core.Sepolia {
			return core.Address{}, nil, fmt.Errorf("%w: Lido actions require Sepolia", ErrInvalidBatchRequest)
		}
		if strings.HasPrefix(call.Summary.Kind, "cctp_") && req.ChainID != core.Sepolia {
			return core.Address{}, nil, fmt.Errorf("%w: Circle transfers require Sepolia", ErrInvalidBatchRequest)
		}
		// Each call validates against the Sepolia WETH address, so the batch must be on Sepolia.
		if call.Summary.Kind == "weth_wrap" && req.ChainID != core.Sepolia {
			return core.Address{}, nil, fmt.Errorf("%w: a WETH wrap requires Sepolia", ErrInvalidBatchRequest)
		}
		if (call.Summary.Kind == "swap" || call.Summary.Kind == "sell" || (call.Summary.Kind == "approve" && call.Summary.Spender == "")) && req.ChainID != core.Sepolia {
			return core.Address{}, nil, fmt.Errorf("%w: Uniswap V2 swaps require Sepolia", ErrInvalidBatchRequest)
		}
	}
	if err := checkStakeBatch(calls); err != nil {
		return core.Address{}, nil, fmt.Errorf("%w: %w", ErrInvalidBatchRequest, err)
	}
	if err := checkCCTPBatch(calls); err != nil {
		return core.Address{}, nil, fmt.Errorf("%w: %w", ErrInvalidBatchRequest, err)
	}
	morphoBatch := false
	for _, call := range calls {
		morphoBatch = morphoBatch || decode.MorphoKind(call.Summary.Kind)
	}
	if morphoBatch {
		if req.ChainID != core.Sepolia {
			return core.Address{}, nil, fmt.Errorf("%w: Morpho actions require Sepolia", ErrInvalidBatchRequest)
		}
		if err := checkMorphoBatch(calls); err != nil {
			return core.Address{}, nil, fmt.Errorf("%w: %w", ErrInvalidBatchRequest, err)
		}
		return fromAddr, &sessionSendBatch{From: fromAddr.Checksum(), Calls: calls}, nil
	}
	if err := checkTradeBatch(calls); err != nil {
		return core.Address{}, nil, fmt.Errorf("%w: %w", ErrInvalidBatchRequest, err)
	}
	if err := checkSalePair(calls); err != nil {
		return core.Address{}, nil, fmt.Errorf("%w: %w", ErrInvalidBatchRequest, err)
	}
	return fromAddr, &sessionSendBatch{
		From:  fromAddr.Checksum(),
		Calls: calls,
	}, nil
}

// ValidateSignTx runs the bridge's own checks on a single-transaction sign request.
// The benchmark uses it to see a faulty request fail where the bridge would refuse it.
func ValidateSignTx(req SignTxRequest) error {
	_, _, err := validateSignTxRequest(req)
	return err
}

// ValidateSendBatch runs the bridge's own checks on a batch sign request.
func ValidateSendBatch(req SendBatchRequest) error {
	_, _, err := validateSendBatchRequest(req)
	return err
}

func validateRequestGrantRequest(req RequestGrantRequest) (core.Address, *sessionRequestGrant, error) {
	if err := req.ChainID.Validate(); err != nil {
		return core.Address{}, nil, fmt.Errorf("%w: %w", ErrInvalidGrantRequest, err)
	}
	fromAddr, err := parseStrictEIP55(req.From)
	if err != nil || fromAddr.IsZero() {
		return core.Address{}, nil, fmt.Errorf("%w: invalid EIP-55 owner address", ErrInvalidGrantRequest)
	}
	sessionAddr, err := parseStrictEIP55(req.SessionSigner)
	if err != nil || sessionAddr.IsZero() || sessionAddr == fromAddr {
		return core.Address{}, nil, fmt.Errorf("%w: invalid EIP-55 session signer", ErrInvalidGrantRequest)
	}
	const maxExactJSInteger = 1<<53 - 1
	allowance := req.PermissionType == GrantNativeAllowance || req.PermissionType == GrantERC20Allowance
	if allowance {
		if req.AllowanceAmount.IsZero() || !req.PeriodAmount.IsZero() || req.PeriodSeconds != 0 {
			return core.Address{}, nil, ErrInvalidGrantRequest
		}
	} else if req.PeriodAmount.IsZero() || !req.AllowanceAmount.IsZero() ||
		req.PeriodSeconds == 0 || req.PeriodSeconds > maxExactJSInteger {
		return core.Address{}, nil, ErrInvalidGrantRequest
	}
	if req.StartTime == 0 || req.Expiry <= req.StartTime || req.Expiry > maxExactJSInteger {
		return core.Address{}, nil, fmt.Errorf("%w: invalid start/expiry window", ErrInvalidGrantRequest)
	}
	maxRecipients := 1
	if req.PermissionType == GrantNativeAllowance {
		maxRecipients = 20
	}
	if req.X402 {
		if req.PermissionType != GrantERC20Periodic || len(req.Recipients) != 0 {
			return core.Address{}, nil, fmt.Errorf("%w: an x402 budget is an ERC-20 periodic grant with no recipients", ErrInvalidGrantRequest)
		}
	} else if len(req.Recipients) == 0 || len(req.Recipients) > maxRecipients {
		return core.Address{}, nil, fmt.Errorf("%w: invalid recipient count", ErrInvalidGrantRequest)
	}
	recipients := make([]string, 0, len(req.Recipients))
	for _, raw := range req.Recipients {
		addr, err := parseStrictEIP55(raw)
		if err != nil || addr.IsZero() || addr == fromAddr || addr == sessionAddr || raw == req.Token ||
			slices.Contains(recipients, addr.Checksum()) {
			return core.Address{}, nil, fmt.Errorf("%w: invalid or duplicate recipient", ErrInvalidGrantRequest)
		}
		recipients = append(recipients, addr.Checksum())
	}
	asset := strings.TrimSpace(req.Asset)
	if !validAssetSymbol(asset) {
		return core.Address{}, nil, fmt.Errorf("%w: invalid asset symbol", ErrInvalidGrantRequest)
	}

	var tokenChecksum string
	switch req.PermissionType {
	case GrantNativePeriodic, GrantNativeAllowance:
		if !strings.EqualFold(asset, "ETH") || req.Token != "" || req.Decimals != 18 {
			return core.Address{}, nil, fmt.Errorf("%w: native grant requires ETH with 18 decimals and empty token", ErrInvalidGrantRequest)
		}
	case GrantERC20Periodic, GrantERC20Allowance:
		if strings.EqualFold(asset, "ETH") || req.Token == "" {
			return core.Address{}, nil, fmt.Errorf("%w: ERC-20 grant requires non-ETH asset and token address", ErrInvalidGrantRequest)
		}
		tokAddr, err := parseStrictEIP55(req.Token)
		if err != nil || tokAddr.IsZero() || tokAddr == fromAddr || tokAddr == sessionAddr {
			return core.Address{}, nil, fmt.Errorf("%w: invalid EIP-55 token address", ErrInvalidGrantRequest)
		}
		tokenChecksum = tokAddr.Checksum()
	default:
		return core.Address{}, nil, fmt.Errorf("%w: unsupported permission type", ErrInvalidGrantRequest)
	}

	var allowanceHex, periodHex string
	if allowance {
		allowanceHex = unitsToHex(req.AllowanceAmount)
	} else {
		periodHex = unitsToHex(req.PeriodAmount)
	}
	return fromAddr, &sessionRequestGrant{
		From:            fromAddr.Checksum(),
		SessionSigner:   sessionAddr.Checksum(),
		PermissionType:  string(req.PermissionType),
		Asset:           asset,
		Token:           tokenChecksum,
		Decimals:        req.Decimals,
		Recipients:      recipients,
		AllowanceHex:    allowanceHex,
		PeriodAmountHex: periodHex,
		PeriodSeconds:   req.PeriodSeconds,
		X402:            req.X402,
		StartTime:       req.StartTime,
		Expiry:          req.Expiry,
		Justification:   sanitizeJustification(req.Justification),
	}, nil
}

// validateTypedCall validates a canonical native ETH transfer or canonical
// 68-byte ERC-20 transfer(address,uint256) call using internal/chain/decode
// and verifies exact parity with CallSummary.
func validateTypedCall(fromAddr core.Address, toRaw string, valueWei core.Units, data []byte, summary CallSummary) (sessionCall, error) {
	if summary.Kind == upgradeKind {
		return validateUpgradeCall(fromAddr, toRaw, valueWei, data, summary)
	}
	if decode.MorphoKind(summary.Kind) {
		_, sess, err := validateMorphoRequest(SignTxRequest{From: fromAddr.Checksum(), To: toRaw, ChainID: core.Sepolia, ValueWei: valueWei, Data: data, Summary: summary}, fromAddr, true)
		if err != nil {
			return sessionCall{}, err
		}
		return sessionCall{To: sess.To, ValueHex: sess.ValueHex, DataHex: sess.DataHex, Summary: sess.Summary}, nil
	}
	if strings.HasPrefix(summary.Kind, "lp_") {
		_, sess, err := validateLPRequest(SignTxRequest{From: fromAddr.Checksum(), To: toRaw, ChainID: core.Sepolia, ValueWei: valueWei, Data: data, Summary: summary}, fromAddr)
		if err != nil {
			return sessionCall{}, err
		}
		return sessionCall{To: sess.To, ValueHex: sess.ValueHex, DataHex: sess.DataHex, Summary: sess.Summary}, nil
	}
	// A Lido call in a batch is checked exactly as when it is signed alone; checkStakeBatch
	// then allows only the approve-then-wrap pair.
	if strings.HasPrefix(summary.Kind, "stake_") {
		_, sess, err := validateStakingRequest(SignTxRequest{From: fromAddr.Checksum(), To: toRaw, ChainID: core.Sepolia, ValueWei: valueWei, Data: data, Summary: summary}, fromAddr)
		if err != nil {
			return sessionCall{}, err
		}
		return sessionCall{To: sess.To, ValueHex: sess.ValueHex, DataHex: sess.DataHex, Summary: sess.Summary}, nil
	}
	// A Circle call in a batch is checked exactly as when it is signed alone; checkCCTPBatch
	// then allows only the approve-then-burn pair.
	if strings.HasPrefix(summary.Kind, "cctp_") {
		_, sess, err := validateFlashBridgeRequest(SignTxRequest{From: fromAddr.Checksum(), To: toRaw, ChainID: core.Sepolia, ValueWei: valueWei, Data: data, Summary: summary}, fromAddr)
		if err != nil {
			return sessionCall{}, err
		}
		return sessionCall{To: sess.To, ValueHex: sess.ValueHex, DataHex: sess.DataHex, Summary: sess.Summary}, nil
	}
	if summary.Kind == "weth_wrap" {
		_, sess, err := validateWrapRequest(SignTxRequest{From: fromAddr.Checksum(), To: toRaw, ChainID: core.Sepolia, ValueWei: valueWei, Data: data, Summary: summary}, fromAddr)
		if err != nil {
			return sessionCall{}, err
		}
		return sessionCall{To: sess.To, ValueHex: sess.ValueHex, DataHex: sess.DataHex, Summary: sess.Summary}, nil
	}
	// A trade approval names its router as Spender; a token sale's approval names it as
	// Recipient and is checked below.
	if summary.Kind == "trade" || summary.Kind == "approve" && summary.Spender != "" {
		return validateTradeCall(fromAddr, toRaw, valueWei, data, summary)
	}
	toAddr, err := parseStrictEIP55(toRaw)
	if err != nil || toAddr.IsZero() {
		return sessionCall{}, errors.New("invalid EIP-55 target address")
	}
	recipientAddr, err := parseStrictEIP55(summary.Recipient)
	if err != nil || recipientAddr.IsZero() || recipientAddr == fromAddr {
		return sessionCall{}, errors.New("invalid EIP-55 summary recipient")
	}
	summaryAmt, err := core.ParseUnits(summary.Amount)
	if err != nil || summaryAmt.IsZero() {
		return sessionCall{}, errors.New("invalid summary amount")
	}
	asset := strings.TrimSpace(summary.Asset)
	if !validAssetSymbol(asset) {
		return sessionCall{}, errors.New("invalid asset symbol")
	}

	switch summary.Kind {
	case "eth":
		if !strings.EqualFold(asset, "ETH") || summary.Token != "" || summary.Decimals != 18 {
			return sessionCall{}, errors.New("native ETH summary mismatch")
		}
		if len(data) != 0 {
			return sessionCall{}, errors.New("native ETH call must have empty calldata")
		}
		if toAddr != recipientAddr || valueWei != summaryAmt || valueWei.IsZero() {
			return sessionCall{}, errors.New("native ETH payload does not match summary")
		}
		return sessionCall{
			To:       toAddr.Checksum(),
			ValueHex: unitsToHex(valueWei),
			DataHex:  "0x",
			Summary: CallSummary{
				Kind:      "eth",
				Asset:     "ETH",
				Recipient: recipientAddr.Checksum(),
				Amount:    summaryAmt.String(),
				Decimals:  18,
			},
		}, nil

	case "erc20":
		if strings.EqualFold(asset, "ETH") || summary.Token == "" {
			return sessionCall{}, errors.New("ERC-20 summary requires non-ETH asset and token")
		}
		tokenAddr, err := parseStrictEIP55(summary.Token)
		if err != nil || tokenAddr.IsZero() || tokenAddr != toAddr || tokenAddr == recipientAddr {
			return sessionCall{}, errors.New("ERC-20 target does not match summary token")
		}
		if !valueWei.IsZero() {
			return sessionCall{}, errors.New("ERC-20 transfer must carry zero ETH value")
		}
		decodedRecipient, decodedAmount, err := decode.Transfer(data)
		if err != nil {
			return sessionCall{}, fmt.Errorf("non-canonical ERC-20 calldata: %w", err)
		}
		if decodedRecipient != recipientAddr || decodedAmount != summaryAmt {
			return sessionCall{}, errors.New("decoded ERC-20 calldata does not match summary")
		}
		return sessionCall{
			To:       toAddr.Checksum(),
			ValueHex: "0x0",
			DataHex:  "0x" + hex.EncodeToString(data),
			Summary: CallSummary{
				Kind:      "erc20",
				Asset:     asset,
				Recipient: recipientAddr.Checksum(),
				Amount:    summaryAmt.String(),
				Token:     tokenAddr.Checksum(),
				Decimals:  summary.Decimals,
			},
		}, nil

	case "swap":
		// A sale of Amount wei of ETH through the pinned Sepolia Uniswap V2 router for
		// Token, paid to the signer. Independently decode the full calldata here.
		tokenAddr, err := parseStrictEIP55(summary.Token)
		if !strings.EqualFold(asset, "ETH") || summary.Decimals != 18 || err != nil || tokenAddr.IsZero() || tokenAddr == recipientAddr || tokenAddr == sepoliaWETH {
			return sessionCall{}, errors.New("swap summary mismatch")
		}
		if toAddr != sepoliaV2Router || recipientAddr != sepoliaV2Router || valueWei != summaryAmt {
			return sessionCall{}, errors.New("swap payload does not match summary")
		}
		sw, err := decode.ParseV2Swap(data)
		if err != nil || sw.Recipient != fromAddr || sw.TokenIn != sepoliaWETH || sw.TokenOut != tokenAddr || sw.MinOut.Sign() <= 0 || sw.Deadline == 0 {
			return sessionCall{}, errors.New("swap payload does not match summary")
		}
		return sessionCall{
			To:       toAddr.Checksum(),
			ValueHex: unitsToHex(valueWei),
			DataHex:  "0x" + hex.EncodeToString(data),
			Summary: CallSummary{
				Kind:      "swap",
				Asset:     "ETH",
				Recipient: recipientAddr.Checksum(),
				Amount:    summaryAmt.String(),
				Token:     tokenAddr.Checksum(),
				Decimals:  18,
			},
		}, nil

	case "approve", "sell":
		// Half of a token sale: approve(router, amount) on the token, then the
		// pinned Sepolia V2 router's swapExactTokensForETH selling exactly that amount.
		// checkSalePair requires both, in that order, and nothing else.
		tokenAddr, err := parseStrictEIP55(summary.Token)
		if err != nil || tokenAddr.IsZero() || tokenAddr == recipientAddr || tokenAddr == sepoliaWETH || strings.EqualFold(asset, "ETH") {
			return sessionCall{}, errors.New("token sale summary mismatch")
		}
		if recipientAddr != sepoliaV2Router {
			return sessionCall{}, errors.New("token sale must target the pinned V2 router")
		}
		if !valueWei.IsZero() {
			return sessionCall{}, errors.New("a token sale call must carry zero ETH value")
		}
		if summary.Kind == "approve" {
			spender, amount, err := decode.Approve(data)
			if err != nil || toAddr != tokenAddr || spender != recipientAddr || amount != summaryAmt {
				return sessionCall{}, errors.New("approval does not match summary")
			}
		} else {
			sw, err := decode.ParseV2Sell(data)
			if err != nil || toAddr != recipientAddr || sw.AmountIn.Cmp(summaryAmt.BigInt()) != 0 ||
				sw.MinOut.Sign() <= 0 || sw.Recipient != fromAddr || sw.Deadline == 0 ||
				sw.TokenIn != tokenAddr || sw.TokenOut != sepoliaWETH {
				return sessionCall{}, errors.New("sale payload does not match summary")
			}
		}
		return sessionCall{
			To:       toAddr.Checksum(),
			ValueHex: "0x0",
			DataHex:  "0x" + hex.EncodeToString(data),
			Summary: CallSummary{
				Kind:      summary.Kind,
				Asset:     asset,
				Recipient: recipientAddr.Checksum(),
				Amount:    summaryAmt.String(),
				Token:     tokenAddr.Checksum(),
				Decimals:  summary.Decimals,
			},
		}, nil

	default:
		return sessionCall{}, errors.New("unsupported call kind")
	}
}

// checkSalePair allows an approval only as the first half of a token sale:
// exactly [approve, sell] on the same token, router and amount. Any other
// batch may hold neither kind.
func checkSalePair(calls []sessionCall) error {
	// An approval followed by a Uniswap V3 trade is checked by checkTradeBatch instead.
	trade := batchHasKind(calls, "trade")
	sale := false
	for _, c := range calls {
		if c.Summary.Kind == "sell" || c.Summary.Kind == "approve" && !trade {
			sale = true
		}
	}
	if !sale {
		return nil
	}
	if len(calls) != 2 || calls[0].Summary.Kind != "approve" || calls[1].Summary.Kind != "sell" {
		return errors.New("a token sale must be exactly approve then sell")
	}
	a, s := calls[0].Summary, calls[1].Summary
	if a.Token != s.Token || a.Recipient != s.Recipient || a.Amount != s.Amount || a.Asset != s.Asset {
		return errors.New("the approval does not match the sale")
	}
	return nil
}

// batchHasKind reports whether any call of a batch has the summary kind.
func batchHasKind(calls []sessionCall, kind string) bool {
	for _, c := range calls {
		if c.Summary.Kind == kind {
			return true
		}
	}
	return false
}

func parseStrictEIP55(raw string) (core.Address, error) {
	addr, err := core.ParseAddress(raw)
	if err != nil {
		return core.Address{}, err
	}
	if raw != addr.Checksum() {
		return core.Address{}, core.ErrInvalidChecksum
	}
	return addr, nil
}

func parseTxHashHex(raw string) ([32]byte, bool) {
	if len(raw) != 66 || raw[0] != '0' || raw[1] != 'x' {
		return [32]byte{}, false
	}
	var out [32]byte
	n, err := hex.Decode(out[:], []byte(raw[2:]))
	if err != nil || n != 32 || out == ([32]byte{}) {
		return [32]byte{}, false
	}
	return out, true
}

func validBatchCallID(raw string) bool {
	if len(raw) == 0 || len(raw) > maxBatchCallIDLen {
		return false
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c < 0x21 || c > 0x7e {
			return false
		}
	}
	return true
}

func compactGrantJSON(raw json.RawMessage) (json.RawMessage, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || len(trimmed) > maxRawGrantBytes {
		return nil, false
	}
	if trimmed[0] != '{' && trimmed[0] != '[' {
		return nil, false
	}
	if !json.Valid(trimmed) {
		return nil, false
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, trimmed); err != nil {
		return nil, false
	}
	if buf.Len() > maxRawGrantBytes {
		return nil, false
	}
	return json.RawMessage(buf.Bytes()), true
}

func unitsToHex(u core.Units) string {
	return "0x" + u.BigInt().Text(16)
}

func validAssetSymbol(s string) bool {
	if len(s) == 0 || len(s) > 16 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= '0' && c <= '9') || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
		if !ok {
			return false
		}
	}
	return true
}

func sanitizeJustification(raw string) string {
	if raw == "" {
		return ""
	}
	var b strings.Builder
	count := 0
	for _, r := range raw {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			continue
		}
		b.WriteRune(r)
		count++
		if count >= maxJustificationLen {
			break
		}
	}
	return strings.TrimSpace(b.String())
}

// validateTradeCall checks an exact router approval or a SwapRouter02 fill
// against its summary with the independent decoder in internal/chain/decode.
func validateTradeCall(fromAddr core.Address, toRaw string, valueWei core.Units, data []byte, summary CallSummary) (sessionCall, error) {
	toAddr, err := parseStrictEIP55(toRaw)
	if err != nil || toAddr.IsZero() {
		return sessionCall{}, errors.New("invalid EIP-55 target address")
	}
	token, err := parseStrictEIP55(summary.Token)
	if err != nil || token.IsZero() {
		return sessionCall{}, errors.New("invalid EIP-55 input token")
	}
	spender, err := parseStrictEIP55(summary.Spender)
	if err != nil || spender.IsZero() || spender == fromAddr {
		return sessionCall{}, errors.New("invalid EIP-55 router")
	}
	amount, err := core.ParseUnits(summary.Amount)
	if err != nil || amount.IsZero() {
		return sessionCall{}, errors.New("invalid summary amount")
	}
	asset := strings.TrimSpace(summary.Asset)
	if !validAssetSymbol(asset) {
		return sessionCall{}, errors.New("invalid asset symbol")
	}
	clean := CallSummary{Kind: summary.Kind, Asset: asset, Amount: amount.String(), Token: token.Checksum(), Decimals: summary.Decimals, Spender: spender.Checksum()}

	if summary.Kind == "approve" {
		if strings.EqualFold(asset, "ETH") || toAddr != token || !valueWei.IsZero() {
			return sessionCall{}, errors.New("approval must call the input token with no ETH")
		}
		gotSpender, gotAmount, err := decode.ApproveRaw(data)
		if err != nil || gotSpender != spender || gotAmount.Cmp(amount.BigInt()) != 0 {
			return sessionCall{}, errors.New("decoded approval does not match summary")
		}
		return sessionCall{To: toAddr.Checksum(), ValueHex: "0x0", DataHex: "0x" + hex.EncodeToString(data), Summary: clean}, nil
	}

	recipient, err := parseStrictEIP55(summary.Recipient)
	if err != nil || recipient != fromAddr {
		return sessionCall{}, errors.New("a trade must pay the trader")
	}
	tokenOut, err := parseStrictEIP55(summary.TokenOut)
	if err != nil || tokenOut.IsZero() || tokenOut == token {
		return sessionCall{}, errors.New("invalid EIP-55 output token")
	}
	minOut, err := core.ParseUnits(summary.MinOut)
	if err != nil || minOut.IsZero() {
		return sessionCall{}, errors.New("invalid summary minimum output")
	}
	assetOut := strings.TrimSpace(summary.AssetOut)
	if !validAssetSymbol(assetOut) || strings.EqualFold(assetOut, asset) {
		return sessionCall{}, errors.New("invalid output asset symbol")
	}
	if toAddr != spender {
		return sessionCall{}, errors.New("a trade must call the router")
	}
	f, err := decode.UniswapV3Fill(data)
	if err != nil {
		return sessionCall{}, fmt.Errorf("non-canonical trade calldata: %w", err)
	}
	ethIn, ethOut := strings.EqualFold(asset, "ETH"), strings.EqualFold(assetOut, "ETH")
	if f.TokenIn != token || f.TokenOut != tokenOut || f.Recipient != fromAddr ||
		f.AmountIn.Cmp(amount.BigInt()) != 0 || f.MinOut.Cmp(minOut.BigInt()) != 0 ||
		f.RefundETH != ethIn || f.Unwrap != ethOut || (ethIn && ethOut) {
		return sessionCall{}, errors.New("decoded trade does not match summary")
	}
	if ethIn && valueWei != amount || !ethIn && !valueWei.IsZero() {
		return sessionCall{}, errors.New("trade ETH value does not match summary")
	}
	clean.Recipient, clean.AssetOut, clean.TokenOut = fromAddr.Checksum(), assetOut, tokenOut.Checksum()
	clean.MinOut, clean.DecimalsOut = minOut.String(), summary.DecimalsOut
	return sessionCall{To: toAddr.Checksum(), ValueHex: unitsToHex(valueWei), DataHex: "0x" + hex.EncodeToString(data), Summary: clean}, nil
}

// checkTradeBatch requires a batch holding any trade call to be exactly an
// approval of the trade's input token and amount to the trade's router,
// followed by that trade.
// checkStakeBatch allows Lido calls in a batch only as the pair stake_approve then
// stake_wrap of the same amount: the wrap that approves exactly what it spends.
func checkStakeBatch(calls []sessionCall) error {
	staking := false
	for _, c := range calls {
		staking = staking || strings.HasPrefix(c.Summary.Kind, "stake_")
	}
	if !staking {
		return nil
	}
	if len(calls) != 2 || calls[0].Summary.Kind != "stake_approve" || calls[1].Summary.Kind != "stake_wrap" ||
		calls[0].Summary.Amount != calls[1].Summary.Amount {
		return errors.New("a staking batch is exactly an approval and a wrap of the same amount")
	}
	return nil
}

func checkCCTPBatch(calls []sessionCall) error {
	circle := false
	for _, c := range calls {
		circle = circle || strings.HasPrefix(c.Summary.Kind, "cctp_")
	}
	if !circle {
		return nil
	}
	if len(calls) != 2 || calls[0].Summary.Kind != "cctp_approve" || calls[1].Summary.Kind != "cctp_burn" ||
		calls[0].Summary.Amount != calls[1].Summary.Amount {
		return errors.New("a Circle batch is exactly an approval and a burn of the same amount")
	}
	return nil
}

func checkTradeBatch(calls []sessionCall) error {
	lpBatch := false
	for _, c := range calls {
		lpBatch = lpBatch || strings.HasPrefix(c.Summary.Kind, "lp_")
	}
	if lpBatch {
		last := calls[len(calls)-1]
		if last.Summary.Kind != "lp_mint" && last.Summary.Kind != "lp_increase" {
			return errors.New("liquidity deposit batch must end with a mint or increase")
		}
		seen := map[string]bool{}
		for i, c := range calls[:len(calls)-1] {
			if i == 0 && c.Summary.Kind == "weth_wrap" {
				continue
			}
			if c.Summary.Kind != "lp_approve" || seen[c.To] {
				return errors.New("liquidity batch carries one approval per input token")
			}
			seen[c.To] = true
			data, _ := hex.DecodeString(strings.TrimPrefix(last.DataHex, "0x"))
			word := 5
			if last.Summary.Kind == "lp_increase" {
				word = 1
			}
			if c.To == sepoliaWETH.Checksum() {
				word++
			}
			desired := new(big.Int).SetBytes(data[4+word*32 : 4+(word+1)*32])
			if desired.Sign() == 0 || desired.String() != c.Summary.Amount {
				return errors.New("liquidity approval differs from reviewed input")
			}
		}
		return nil
	}
	// An approval followed by a token sale is checked by checkSalePair instead.
	sale := batchHasKind(calls, "sell")
	trade := false
	for _, c := range calls {
		trade = trade || c.Summary.Kind == "trade" || c.Summary.Kind == "approve" && !sale
	}
	if !trade {
		return nil
	}
	if len(calls) != 2 || calls[0].Summary.Kind != "approve" || calls[1].Summary.Kind != "trade" {
		return errors.New("a trade batch is exactly an approval followed by its trade")
	}
	a, t := calls[0].Summary, calls[1].Summary
	if a.Token != t.Token || a.Amount != t.Amount || a.Spender != t.Spender || calls[0].To != t.Token {
		return errors.New("the approval does not match the trade's input and router")
	}
	return nil
}

func validateLendingRequest(req SignTxRequest, owner core.Address) (core.Address, *sessionSignTx, error) {
	s := req.Summary
	invalid := func(msg string) (core.Address, *sessionSignTx, error) {
		return core.Address{}, nil, fmt.Errorf("%w: %s", ErrInvalidSignRequest, msg)
	}
	if req.ChainID != core.Sepolia {
		return invalid("lending runs on Ethereum Sepolia only")
	}
	to, err := parseStrictEIP55(req.To)
	if err != nil || to.IsZero() {
		return invalid("invalid EIP-55 target address")
	}
	token, err1 := parseStrictEIP55(s.Token)
	pool, err2 := parseStrictEIP55(s.Spender)
	recipient, err3 := parseStrictEIP55(s.Recipient)
	amount, err4 := core.ParseUnits(s.Amount)
	if err1 != nil || err2 != nil || err3 != nil || err4 != nil || token.IsZero() || pool.IsZero() || token == pool || amount.IsZero() {
		return invalid("invalid lending summary")
	}
	asset := strings.TrimSpace(s.Asset)
	if !validAssetSymbol(asset) || strings.EqualFold(asset, "ETH") || recipient != owner || !req.ValueWei.IsZero() {
		return invalid("lending summary does not name the signer, an ERC-20 asset, and zero ETH")
	}
	call, err := decode.AaveV3Call(req.Data)
	if err != nil || "lend_"+call.Action != s.Kind || call.Amount.Cmp(amount.BigInt()) != 0 {
		return invalid("decoded lending call does not match summary")
	}
	switch call.Action {
	case "approve":
		if to != token || call.Spender != pool {
			return invalid("approval must call the asset and name the pool")
		}
	default:
		if to != pool || call.Asset != token || call.Beneficiary != owner {
			return invalid("supply and withdraw must call the pool for the signer's asset")
		}
	}
	clean := CallSummary{Kind: s.Kind, Asset: asset, Amount: amount.String(), Decimals: s.Decimals,
		Recipient: owner.Checksum(), Token: token.Checksum(), Spender: pool.Checksum()}
	return owner, &sessionSignTx{From: owner.Checksum(), To: to.Checksum(), ValueHex: "0x0", DataHex: "0x" + hex.EncodeToString(req.Data), Summary: clean}, nil
}

// validateStakingRequest checks a Lido staking call (DA-86) against
// its summary with the independent decoder in internal/chain/decode. Token is
// stETH and Spender is wstETH; the trader is the only beneficiary.
//
//	stake_submit:  stETH.submit(0) with value = amount, asset ETH
//	stake_approve: stETH.approve(wstETH, amount), asset stETH
//	stake_wrap:    wstETH.wrap(amount), asset stETH
//	stake_unwrap:  wstETH.unwrap(amount), asset wstETH
func validateStakingRequest(req SignTxRequest, owner core.Address) (core.Address, *sessionSignTx, error) {
	s := req.Summary
	invalid := func(msg string) (core.Address, *sessionSignTx, error) {
		return core.Address{}, nil, fmt.Errorf("%w: %s", ErrInvalidSignRequest, msg)
	}
	if req.ChainID != core.Sepolia {
		return invalid("staking runs on Ethereum Sepolia only")
	}
	to, err := parseStrictEIP55(req.To)
	if err != nil || to.IsZero() {
		return invalid("invalid EIP-55 target address")
	}
	stETH, err1 := parseStrictEIP55(s.Token)
	wstETH, err2 := parseStrictEIP55(s.Spender)
	recipient, err3 := parseStrictEIP55(s.Recipient)
	amount, err4 := core.ParseUnits(s.Amount)
	if err1 != nil || err2 != nil || err3 != nil || err4 != nil || stETH.IsZero() || wstETH.IsZero() || stETH == wstETH || amount.IsZero() || recipient != owner || s.Decimals != 18 {
		return invalid("invalid staking summary")
	}
	call, err := decode.LidoStakingCall(req.Data)
	if err != nil || "stake_"+call.Action != s.Kind {
		return invalid("decoded staking call does not match summary")
	}
	wantAsset, wantTo := map[string]string{"submit": "ETH", "approve": "stETH", "wrap": "stETH", "unwrap": "wstETH"}[call.Action], stETH
	if call.Action == "wrap" || call.Action == "unwrap" {
		wantTo = wstETH
	}
	if s.Asset != wantAsset || to != wantTo {
		return invalid("staking call targets the wrong contract or asset")
	}
	switch call.Action {
	case "submit":
		if req.ValueWei != amount {
			return invalid("stake value does not match summary")
		}
	default:
		if !req.ValueWei.IsZero() || call.Amount.Cmp(amount.BigInt()) != 0 {
			return invalid("staking amount or ETH value does not match summary")
		}
		if call.Action == "approve" && call.Spender != wstETH {
			return invalid("approval must name wstETH")
		}
	}
	clean := CallSummary{Kind: s.Kind, Asset: s.Asset, Amount: amount.String(), Decimals: 18,
		Recipient: owner.Checksum(), Token: stETH.Checksum(), Spender: wstETH.Checksum()}
	return owner, &sessionSignTx{From: owner.Checksum(), To: to.Checksum(), ValueHex: unitsToHex(req.ValueWei), DataHex: "0x" + hex.EncodeToString(req.Data), Summary: clean}, nil
}

var sepoliaV2Router = mustBridgeAddress("0xeE567Fe1712Faf6149d80dA1E6934E354124CfE3")

// tradeRouters are the pinned Uniswap V3 SwapRouter02 of each chain (DA-84, read from
// internal/chain/registry/protocols/sepolia.json). A standing allowance and a lone token-in
// trade may name only this router (DA-104). The router spends only its caller's tokens, so
// the allowance can be used only by trades the user signs.
var tradeRouters = map[core.ChainID]string{
	core.Sepolia: "0x3bFA4769FB09eefC5a80d6E87c3B9C650f7Ae48E",
}

func pinnedTradeRouter(chain core.ChainID, spender string) bool {
	want, ok := tradeRouters[chain]
	return ok && spender == want
}

// upgradeKind is a call that only carries an EIP-5792 atomic batch: the wallet switches the
// account to a smart account (EIP-7702) before it sends the batch (Proposal DA-141). Each
// call goes to the signer's own account with no value and no data, so the batch moves
// nothing, and a batch with one holds no other kind.
const upgradeKind = "upgrade"

// UpgradeCalls is the smallest batch the bridge accepts that asks the wallet to switch
// from to a smart account: two calls that move nothing.
func UpgradeCalls(from core.Address) []BatchCallSpec {
	call := BatchCallSpec{To: from.Checksum(), Summary: CallSummary{Kind: upgradeKind, Asset: "ETH", Recipient: from.Checksum(), Amount: "0", Decimals: 18}}
	calls := make([]BatchCallSpec, MinBatchCalls)
	for i := range calls {
		calls[i] = call
	}
	return calls
}

func validateUpgradeCall(fromAddr core.Address, toRaw string, valueWei core.Units, data []byte, summary CallSummary) (sessionCall, error) {
	toAddr, err := parseStrictEIP55(toRaw)
	if err != nil || toAddr != fromAddr {
		return sessionCall{}, errors.New("an upgrade call goes to the signer's own account")
	}
	recipient, err := parseStrictEIP55(summary.Recipient)
	if err != nil || recipient != fromAddr || summary.Amount != "0" || summary.Asset != "ETH" || summary.Token != "" || summary.Decimals != 18 {
		return sessionCall{}, errors.New("upgrade summary mismatch")
	}
	if !valueWei.IsZero() || len(data) != 0 {
		return sessionCall{}, errors.New("an upgrade call carries no value and no data")
	}
	return sessionCall{
		To: fromAddr.Checksum(), ValueHex: unitsToHex(valueWei), DataHex: "0x",
		Summary: CallSummary{Kind: upgradeKind, Asset: "ETH", Recipient: fromAddr.Checksum(), Amount: "0", Decimals: 18},
	}, nil
}
