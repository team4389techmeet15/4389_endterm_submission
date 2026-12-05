package walletbridge

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"accesslayer/internal/chain/decode"
	"accesslayer/internal/core"
)

// ErrInvalidSendCallsRequest indicates a typed DeFi call batch failed Go validation.
var ErrInvalidSendCallsRequest = errors.New("walletbridge: invalid send calls request")

// SignCallSpec describes one call of a typed send_calls batch. EIP-5792 calls carry no
// gas field, so a batch has no gas hint.
type SignCallSpec struct {
	To       string
	ValueWei core.Wei
	Data     []byte
	// Call holds the typed fields the caller expects, as in SignCallRequest.
	Call CallView
}

// SendCallsRequest is the typed request for 2 to 10 DeFi calls sent atomically through
// EIP-5792 wallet_sendCalls. Each call is checked as StartSignCall checks one, and the
// batch must keep the approval rule of decode.CheckApprovalPairs.
type SendCallsRequest struct {
	From    string
	ChainID core.ChainID
	Calls   []SignCallSpec
	// Targets, Labels and CheckTargets are required, and serve every call as in
	// SignCallRequest.
	Targets      decode.Targets
	Labels       Labels
	CheckTargets func(decode.DefiCall) error
	// TokenDecimals is required. It holds decimals() read at the review head for every
	// token of the batch, and nothing else, and each entry must equal the Labels entry.
	TokenDecimals map[core.Address]uint8
	// BeforeOpen persists the operation ID before the browser receives its token.
	BeforeOpen func(context.Context, Operation) error
}

type sessionTypedCall struct {
	To       string   `json:"to"`
	ValueHex string   `json:"valueHex"`
	DataHex  string   `json:"dataHex"`
	View     CallView `json:"view"`
}

type sessionSendCalls struct {
	From  string             `json:"from"`
	Calls []sessionTypedCall `json:"calls"`
	// Roles and Tokens cover every call of the batch, as in a sign_call session.
	Roles  map[string]string `json:"roles"`
	Tokens map[string]uint8  `json:"tokens"`
}

// StartSendCalls validates a typed batch of 2 to 10 DeFi calls (each one as
// StartSignCall validates it, the approval rule over the batch, and head decimals equal
// to the registry's for every token) and opens the bridge for an atomic
// wallet_sendCalls. A wallet without atomic batches answers atomic_unsupported.
func (b *Bridge) StartSendCalls(ctx context.Context, browserBundleID string, req SendCallsRequest) (Operation, error) {
	fromAddr, payload, err := validateSendCallsRequest(req, b.clock())
	if err != nil {
		return Operation{}, err
	}
	return b.startOperation(ctx, browserBundleID, KindSendCalls, req.ChainID, "", fromAddr, opPayload{sendCalls: payload}, req.BeforeOpen)
}

// ValidateSendCalls runs the bridge's own checks on a send_calls request at now.
func ValidateSendCalls(req SendCallsRequest, now time.Time) error {
	_, _, err := validateSendCallsRequest(req, now)
	return err
}

func validateSendCallsRequest(req SendCallsRequest, now time.Time) (core.Address, *sessionSendCalls, error) {
	refuse := func(err error) (core.Address, *sessionSendCalls, error) {
		return core.Address{}, nil, fmt.Errorf("%w: %w", ErrInvalidSendCallsRequest, err)
	}
	if err := req.ChainID.Validate(); err != nil {
		return refuse(err)
	}
	fromAddr, err := parseStrictEIP55(req.From)
	if err != nil || fromAddr.IsZero() {
		return refuse(errors.New("invalid EIP-55 sender address"))
	}
	if len(req.Calls) < MinBatchCalls || len(req.Calls) > MaxBatchCalls {
		return refuse(fmt.Errorf("a batch holds %d to %d calls", MinBatchCalls, MaxBatchCalls))
	}
	checks := callChecks{req.ChainID, fromAddr, req.Targets, req.CheckTargets, req.Labels, now}
	session := &sessionSendCalls{From: fromAddr.Checksum(), Roles: map[string]string{}}
	decoded := make([]decode.DefiCall, len(req.Calls))
	for i, spec := range req.Calls {
		c, err := checkTypedCall(checks, spec.To, spec.ValueWei, spec.Data, spec.Call)
		if err != nil {
			return refuse(fmt.Errorf("call %d: %w", i, err))
		}
		decoded[i] = c.decoded
		addRoles(session.Roles, c.decoded, req.Targets)
		session.Calls = append(session.Calls, sessionTypedCall{
			To:       c.to.Checksum(),
			ValueHex: unitsToHex(c.value),
			DataHex:  "0x" + hex.EncodeToString(c.data),
			View:     c.view,
		})
	}
	if err := decode.CheckApprovalPairs(decoded, fromAddr); err != nil {
		return refuse(err)
	}
	if session.Tokens, err = checkTokenDecimals(callTokens(req.Targets, decoded...), req.Labels, req.TokenDecimals); err != nil {
		return refuse(err)
	}
	return fromAddr, session, nil
}
