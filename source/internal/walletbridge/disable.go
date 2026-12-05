package walletbridge

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"accesslayer/internal/chain/decode"
	"accesslayer/internal/core"
)

const (
	// MinCallGasLimit and MaxCallGasLimit bound the gas limit hint of a typed contract
	// call. The page sends the hint as the transaction's gas field.
	MinCallGasLimit = 21_000
	MaxCallGasLimit = 1 << 24

	// delegationManagerAddress is the MetaMask Delegation Framework v1.3.0
	// DelegationManager (internal/chain/registry/framework.go). This package may not
	// import the registry, so disable_test.go checks this copy against it, and the page
	// holds its own copy.
	delegationManagerAddress = "0xdb9B1e94B5b69Df7e401DDbedE43491141047dB3"

	// maxExactJSInteger is the largest integer a page number holds exactly.
	maxExactJSInteger = 1<<53 - 1
	// maxTokenDecimals is the token registry's bound: 10^77 fits in uint256.
	maxTokenDecimals = 77
)

// ErrInvalidDisableGrantRequest indicates a typed grant revoke request failed Go validation.
var ErrInvalidDisableGrantRequest = errors.New("walletbridge: invalid disable grant request")

// GrantTerms is the display text of the grant a disable_grant call revokes. The page
// shows it beside what it decodes from the calldata, and labels it as coming from
// Access Layer. For x402 the bridge also checks the budget terms in the caveats.
type GrantTerms struct {
	Asset     string `json:"asset"`     // e.g. "USDC" or "ETH"
	Amount    string `json:"amount"`    // canonical base-unit decimal: per period, or the total
	Recipient string `json:"recipient"` // strict EIP-55 payee, empty for an x402 budget
	Decimals  uint8  `json:"decimals"`
	// PeriodSeconds is zero for a total allowance.
	PeriodSeconds uint64 `json:"periodSeconds"`
	ExpiresAt     uint64 `json:"expiresAt"` // Unix seconds
	X402          bool   `json:"x402,omitempty"`
}

// DisableGrantRequest is the typed request for one DelegationManager.disableDelegation
// call via eth_sendTransaction, as grants.BuildDisablePayload builds it.
type DisableGrantRequest struct {
	From    string
	To      string
	ChainID core.ChainID
	// ValueWei must be zero. It is here so that a caller that copies a payload cannot
	// drop a value silently: a payload with value is refused.
	ValueWei core.Wei
	Data     []byte
	// GasLimit is the simulated gas limit, MinCallGasLimit to MaxCallGasLimit.
	GasLimit uint64
	Terms    GrantTerms
	// BeforeOpen persists the operation ID before the browser receives its token.
	BeforeOpen func(context.Context, Operation) error
}

type sessionDisableGrant struct {
	From     string `json:"from"`
	To       string `json:"to"`
	ValueHex string `json:"valueHex"`
	DataHex  string `json:"dataHex"`
	GasHex   string `json:"gasHex"`
	// Delegate is the decoded session key in EIP-55 form. The page decodes it again and
	// shows this text only when the two match.
	Delegate string     `json:"delegate"`
	Terms    GrantTerms `json:"terms"`
}

// StartDisableGrant validates a typed grant revoke request (EIP-55 addresses,
// Sepolia/Anvil chain, the framework DelegationManager as target, zero value,
// calldata that decodes as a canonical disableDelegation of a delegation whose
// delegator is the sender, a bounded gas hint, displayable terms) and opens the bridge.
func (b *Bridge) StartDisableGrant(ctx context.Context, browserBundleID string, req DisableGrantRequest) (Operation, error) {
	fromAddr, payload, err := validateDisableGrantRequest(req)
	if err != nil {
		return Operation{}, err
	}
	return b.startOperation(ctx, browserBundleID, KindDisableGrant, req.ChainID, "", fromAddr, opPayload{disableGrant: payload}, req.BeforeOpen)
}

func validateDisableGrantRequest(req DisableGrantRequest) (core.Address, *sessionDisableGrant, error) {
	refuse := func(what string) (core.Address, *sessionDisableGrant, error) {
		return core.Address{}, nil, fmt.Errorf("%w: %s", ErrInvalidDisableGrantRequest, what)
	}
	data := bytes.Clone(req.Data)
	if err := req.ChainID.Validate(); err != nil {
		return refuse(err.Error())
	}
	fromAddr, err := parseStrictEIP55(req.From)
	if err != nil || fromAddr.IsZero() {
		return refuse("invalid EIP-55 sender address")
	}
	if req.To != delegationManagerAddress {
		return refuse("target is not the framework DelegationManager")
	}
	if !req.ValueWei.IsZero() {
		return refuse("disableDelegation must not carry value")
	}
	delegation, err := decode.Disable(data)
	if err != nil {
		return refuse(err.Error())
	}
	if delegation.Delegator != fromAddr {
		return refuse("the delegation's delegator is not the sender")
	}
	gasHex, err := gasHintHex(req.GasLimit)
	if err != nil {
		return refuse(err.Error())
	}
	if err := checkGrantTerms(req.Terms, delegation); err != nil {
		return refuse(err.Error())
	}
	return fromAddr, &sessionDisableGrant{
		From:     fromAddr.Checksum(),
		To:       delegationManagerAddress,
		ValueHex: "0x0",
		DataHex:  "0x" + hex.EncodeToString(data),
		GasHex:   gasHex,
		Delegate: delegation.Delegate.Checksum(),
		Terms:    req.Terms,
	}, nil
}

// gasHintHex checks a gas limit hint and renders it as the page's gas quantity.
func gasHintHex(limit uint64) (string, error) {
	if limit < MinCallGasLimit || limit > MaxCallGasLimit {
		return "", fmt.Errorf("gas limit hint %d is outside %d to %d", limit, MinCallGasLimit, MaxCallGasLimit)
	}
	return "0x" + strconv.FormatUint(limit, 16), nil
}

// checkGrantTerms accepts exactly the text the page can show: a symbol, a canonical
// non-zero amount, decimals the registry allows, and times a page number holds
// exactly. Only an x402 budget can omit a payee.
func checkGrantTerms(g GrantTerms, d decode.Delegation) error {
	if !validAssetSymbol(g.Asset) {
		return errors.New("invalid grant asset symbol")
	}
	amount, err := core.ParseUnits(g.Amount)
	if err != nil || amount.IsZero() || amount.String() != g.Amount {
		return errors.New("grant amount is not a canonical non-zero base-unit decimal")
	}
	native := strings.EqualFold(g.Asset, "ETH")
	if g.Decimals > maxTokenDecimals || (native && g.Decimals != 18) {
		return errors.New("invalid grant decimals")
	}
	if g.PeriodSeconds > maxExactJSInteger || g.ExpiresAt == 0 || g.ExpiresAt > maxExactJSInteger {
		return errors.New("grant period or expiry out of range")
	}
	if g.X402 {
		const maxDateSeconds = 8_640_000_000_000 // JavaScript Date range
		if g.Recipient != "" || native || g.PeriodSeconds == 0 || g.ExpiresAt > maxDateSeconds ||
			!d.MatchesX402Budget(amount, g.PeriodSeconds, g.ExpiresAt) {
			return errors.New("invalid x402 budget terms")
		}
		return nil
	}
	recipient, err := parseStrictEIP55(g.Recipient)
	if err != nil || recipient.IsZero() || recipient == d.Delegator {
		return errors.New("invalid EIP-55 grant recipient")
	}
	return nil
}
