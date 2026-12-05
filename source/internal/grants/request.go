// Package grants implements MetaMask Delegation Framework v1.3.0 (ERC-7715 +
// EIP-7702) permission request construction, strict returned-delegation
// verification, on-chain enforcer state queries, Exact-tier single grant
// redemption, and DT-39 periodic grant batching with single-grant fallback.
package grants

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/decode"
	"accesslayer/internal/chain/preflight"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/walletbridge"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
)

// GrantKind distinguishes one-time allowances from recurring periodic grants.
type GrantKind string

const (
	KindAllowance GrantKind = "allowance"
	KindPeriodic  GrantKind = "periodic"
	// KindX402 is an x402 budget grant (DA-51): periodic on chain, spent only through
	// per-payment redelegations, never by the allowance or schedule paths.
	KindX402 GrantKind = "x402"
)

var (
	// ErrInvalidGrant indicates malformed grant limits, recipients, or registry mismatch.
	ErrInvalidGrant = errors.New("grants: invalid grant")
	// ErrVerificationFailed indicates MetaMask's returned grant JSON failed delegation,
	// enforcer, caveat, or EIP-712 owner signature verification.
	ErrVerificationFailed = errors.New("grants: returned grant verification failed")
	// ErrOwnerNotDelegated indicates the owner account does not carry the EIP-7702
	// designator pointing to EIP7702StatelessDeleGator.
	ErrOwnerNotDelegated = errors.New("grants: owner account is not delegated to EIP7702StatelessDeleGator")
	// ErrFrameworkCode indicates required framework runtime is missing or differs from v1.3.0.
	ErrFrameworkCode = errors.New("grants: unexpected delegation framework code")
)

// PermissionRequest is the validated ERC-7715 wallet_requestExecutionPermissions
// payload ready for walletbridge.KindRequestGrant.
type PermissionRequest struct {
	ChainID        core.ChainID
	Kind           GrantKind
	PermissionType string
	Enforcers      []core.Address
	RawJSON        json.RawMessage
	// BridgeRequest carries the same approval to the typed wallet bridge.
	BridgeRequest *walletbridge.RequestGrantRequest
}

// VerifiedGrant is an owner-signed MetaMask Delegation Framework v1.3.0 grant
// whose permission context, caveats, EIP-712 signature, and owner EIP-7702
// designator have all been verified locally in Go.
type VerifiedGrant struct {
	ID                string
	ChainID           core.ChainID
	Asset             string
	Decimals          uint8
	Grant             build.Grant
	Delegation        build.Delegation
	DelegationHash    [32]byte
	PermissionContext []byte
	OwnerSmartAccount bool
	VerifiedAtBlock   uint64
}

func (vg VerifiedGrant) validate(reg registry.Registry) error {
	if vg.ID == "" || vg.ChainID != reg.ChainID || vg.DelegationHash != vg.Delegation.Hash() {
		return ErrInvalidGrant
	}
	token, err := resolveGrantToken(reg, vg.Grant)
	if err != nil || token.Symbol != vg.Asset || token.Decimals != vg.Decimals {
		return ErrInvalidGrant
	}
	want, err := vg.Grant.Delegation()
	if err != nil || want.Hash() != vg.DelegationHash {
		return ErrInvalidGrant
	}
	want.Signature, err = normalizeAndVerifyOwnerSig(vg.ChainID, vg.Delegation, vg.Grant.Owner)
	if err != nil {
		return err
	}
	expected, err := build.PermissionContext(want)
	if err != nil {
		return ErrInvalidGrant
	}
	got := vg.Delegation
	got.Signature = want.Signature
	actual, err := build.PermissionContext(got)
	if err != nil || !bytes.Equal(expected, actual) {
		return ErrInvalidGrant
	}
	return nil
}

// Kind returns whether g is an allowance or periodic grant.
func KindOf(g build.Grant) GrantKind {
	if g.X402 {
		return KindX402
	}
	if g.PeriodSeconds != 0 {
		return KindPeriodic
	}
	return KindAllowance
}

// IsSmartAccount reports whether bytecode is the exact 23-byte EIP-7702
// delegation designator (0xef0100 || EIP7702StatelessDeleGator).
func IsSmartAccount(code []byte) bool {
	target, ok := preflight.IsEIP7702DelegationCode(code)
	if !ok {
		return false
	}
	return target == registry.FrameworkAddress(registry.EIP7702StatelessDeleGator)
}

// ExpectedEnforcers returns the ordered MetaMask Delegation Framework v1.3.0
// caveat enforcer addresses required by build.Grant.Caveats() for g.
func ExpectedEnforcers(g build.Grant) []core.Address {
	if g.Token.IsZero() {
		return []core.Address{
			registry.FrameworkAddress(registry.NativeTokenPeriodTransferEnforcer),
			registry.FrameworkAddress(registry.ExactCalldataEnforcer),
			registry.FrameworkAddress(registry.TimestampEnforcer),
			registry.FrameworkAddress(registry.AllowedTargetsEnforcer),
			registry.FrameworkAddress(registry.NonceEnforcer),
		}
	}
	if g.X402 {
		return []core.Address{
			registry.FrameworkAddress(registry.ERC20PeriodTransferEnforcer),
			registry.FrameworkAddress(registry.ValueLteEnforcer),
			registry.FrameworkAddress(registry.TimestampEnforcer),
			registry.FrameworkAddress(registry.NonceEnforcer),
		}
	}
	return []core.Address{
		registry.FrameworkAddress(registry.ERC20PeriodTransferEnforcer),
		registry.FrameworkAddress(registry.ValueLteEnforcer),
		registry.FrameworkAddress(registry.TimestampEnforcer),
		registry.FrameworkAddress(registry.AllowedCalldataEnforcer),
		registry.FrameworkAddress(registry.NonceEnforcer),
	}
}

// BuildPermissionRequest constructs the canonical ERC-7715
// wallet_requestExecutionPermissions JSON payload for allowance (Total, optional
// Go-enforced ETH PerPayment) or periodic (PeriodAmount, PeriodSeconds) grants
// covering native ETH (1 to 20 recipients) or a listed ERC-20 token (1 recipient).
func BuildPermissionRequest(chainID core.ChainID, reg registry.Registry, g build.Grant) (PermissionRequest, error) {
	if err := chainID.Validate(); err != nil {
		return PermissionRequest{}, fmt.Errorf("%w: %w", ErrInvalidGrant, err)
	}
	if reg.ChainID != chainID {
		return PermissionRequest{}, fmt.Errorf("%w: registry chain mismatch", ErrInvalidGrant)
	}
	if err := g.Check(); err != nil {
		return PermissionRequest{}, fmt.Errorf("%w: %w", ErrInvalidGrant, err)
	}
	tok, err := resolveGrantToken(reg, g)
	if err != nil {
		return PermissionRequest{}, err
	}
	for _, r := range g.Recipients {
		if registry.IsReserved(r) || reg.IsTokenContract(r) || registry.IsFrameworkContract(r) {
			return PermissionRequest{}, fmt.Errorf("%w: recipient %s is restricted", ErrInvalidGrant, r.Checksum())
		}
	}

	kind := KindOf(g)
	enforcers := ExpectedEnforcers(g)
	data := map[string]any{
		"startTime": g.Start,
	}
	var justification string
	if kind == KindX402 {
		data["periodAmount"] = hexutil.EncodeBig(g.PeriodAmount.BigInt())
		data["periodDuration"] = g.PeriodSeconds
		justification = fmt.Sprintf(
			"Allow session delegate to pay x402 resources up to %s %s per %d second period.",
			g.PeriodAmount.FormatDecimals(tok.Decimals),
			tok.Symbol,
			g.PeriodSeconds,
		)
	} else if kind == KindAllowance {
		data["allowanceAmount"] = hexutil.EncodeBig(g.Total.BigInt())
		justification = fmt.Sprintf(
			"Allow session delegate to pay up to %s %s total to %d recipient(s).",
			g.Total.FormatDecimals(tok.Decimals),
			tok.Symbol,
			len(g.Recipients),
		)
	} else {
		data["periodAmount"] = hexutil.EncodeBig(g.PeriodAmount.BigInt())
		data["periodDuration"] = g.PeriodSeconds
		justification = fmt.Sprintf(
			"Allow session delegate to pay %s %s per %d second period to 1 recipient.",
			g.PeriodAmount.FormatDecimals(tok.Decimals),
			tok.Symbol,
			g.PeriodSeconds,
		)
	}
	data["justification"] = justification

	wireKind := kind
	if kind == KindX402 {
		wireKind = KindPeriodic
	}
	permType := "native-token-" + string(wireKind)
	if !tok.IsNative() {
		permType = "erc20-token-" + string(wireKind)
		data["tokenAddress"] = tok.Address.Checksum()
	}

	recipientHexes := make([]string, len(g.Recipients))
	for i, r := range g.Recipients {
		recipientHexes[i] = r.Checksum()
	}

	wire := map[string]any{
		"chainId": chainID.Hex(),
		"from":    g.Owner.Checksum(),
		"to":      g.Session.Checksum(),
		"permission": map[string]any{
			"type":                permType,
			"isAdjustmentAllowed": false,
			"data":                data,
		},
		"rules": []map[string]any{
			{"type": "expiry", "data": map[string]any{"timestamp": g.Expiry}},
			{"type": "payee", "data": map[string]any{"addresses": recipientHexes}},
		},
	}
	if g.X402 {
		// An x402 budget has no payee: each payment's redelegation names one.
		wire["rules"] = []map[string]any{{"type": "expiry", "data": map[string]any{"timestamp": g.Expiry}}}
	}

	rawJSON, err := json.Marshal(wire)
	if err != nil {
		return PermissionRequest{}, fmt.Errorf("grants: marshal permission request: %w", err)
	}

	tokChecksum := ""
	if !tok.IsNative() {
		tokChecksum = tok.Address.Checksum()
	}
	bridgeReq := &walletbridge.RequestGrantRequest{
		From: g.Owner.Checksum(), SessionSigner: g.Session.Checksum(), ChainID: chainID,
		PermissionType: walletbridge.GrantPermissionType(permType),
		Asset:          tok.Symbol, Token: tokChecksum, Decimals: tok.Decimals, Recipients: recipientHexes,
		AllowanceAmount: g.Total, PeriodAmount: g.PeriodAmount, PeriodSeconds: g.PeriodSeconds,
		StartTime: g.Start, Expiry: g.Expiry, Justification: justification, X402: g.X402,
	}

	return PermissionRequest{
		ChainID:        chainID,
		Kind:           kind,
		PermissionType: permType,
		Enforcers:      enforcers,
		RawJSON:        rawJSON,
		BridgeRequest:  bridgeReq,
	}, nil
}

// VerifyReturnedGrant parses MetaMask's returned ERC-7715 RawGrantJSON,
// strictly verifies the Delegation (Delegator == Owner, Delegate == Session,
// Authority == RootAuthority, non-empty 65-byte ECDSA Signature signed by Owner
// over the EIP-712 DelegationManager digest, caveats matching build.Grant.Caveats
// for registered framework enforcers), and checks the owner EIP-7702 designator
// and framework contract runtime at the same pinned block.
func VerifyReturnedGrant(
	ctx context.Context,
	reader *read.Reader,
	reg registry.Registry,
	grantID string,
	expected build.Grant,
	rawGrantJSON json.RawMessage,
) (VerifiedGrant, error) {
	if grantID == "" {
		return VerifiedGrant{}, fmt.Errorf("%w: empty grant id", ErrVerificationFailed)
	}
	if reader == nil {
		return VerifiedGrant{}, fmt.Errorf("%w: missing chain reader", ErrVerificationFailed)
	}
	chainID := reg.ChainID
	if err := chainID.Validate(); err != nil {
		return VerifiedGrant{}, fmt.Errorf("%w: %w", ErrVerificationFailed, err)
	}
	if reader.ChainID() != chainID {
		return VerifiedGrant{}, fmt.Errorf("%w: reader chain mismatch", ErrVerificationFailed)
	}
	if err := expected.Check(); err != nil {
		return VerifiedGrant{}, fmt.Errorf("%w: %w", ErrVerificationFailed, err)
	}
	tok, err := resolveGrantToken(reg, expected)
	if err != nil {
		return VerifiedGrant{}, fmt.Errorf("%w: %w", ErrVerificationFailed, err)
	}

	permCtxBytes, dmAddr, err := extractReturnedPermissionContext(rawGrantJSON)
	if err != nil {
		return VerifiedGrant{}, err
	}
	wantDM := registry.FrameworkAddress(registry.DelegationManager)
	if dmAddr != wantDM {
		return VerifiedGrant{}, fmt.Errorf("%w: delegationManager %s != %s", ErrVerificationFailed, dmAddr.Checksum(), wantDM.Checksum())
	}

	decodedDels, err := decode.PermissionContext(permCtxBytes)
	if err != nil || len(decodedDels) != 1 {
		return VerifiedGrant{}, fmt.Errorf("%w: permission context must contain exactly one canonical delegation", ErrVerificationFailed)
	}
	got := decodedDels[0]

	if got.Delegator != expected.Owner {
		return VerifiedGrant{}, fmt.Errorf("%w: delegator mismatch", ErrVerificationFailed)
	}
	if got.Delegate != expected.Session {
		return VerifiedGrant{}, fmt.Errorf("%w: delegate mismatch", ErrVerificationFailed)
	}
	if got.Authority != build.RootAuthority {
		return VerifiedGrant{}, fmt.Errorf("%w: authority is not RootAuthority", ErrVerificationFailed)
	}
	if len(got.Signature) != 65 {
		return VerifiedGrant{}, fmt.Errorf("%w: signature must be 65 bytes", ErrVerificationFailed)
	}

	var returnedNonce *core.Units
	for i, c := range got.Caveats {
		if !registry.IsFrameworkContract(c.Enforcer) {
			return VerifiedGrant{}, fmt.Errorf("%w: caveat %d uses unregistered enforcer %s", ErrVerificationFailed, i, c.Enforcer.Checksum())
		}
		if len(c.Args) != 0 {
			return VerifiedGrant{}, fmt.Errorf("%w: caveat %d has non-empty args", ErrVerificationFailed, i)
		}
		if c.Enforcer == registry.FrameworkAddress(registry.NonceEnforcer) {
			if len(c.Terms) != 32 {
				return VerifiedGrant{}, fmt.Errorf("%w: malformed NonceEnforcer terms", ErrVerificationFailed)
			}
			nVal, err := core.UnitsFromBigInt(new(big.Int).SetBytes(c.Terms))
			if err != nil {
				return VerifiedGrant{}, fmt.Errorf("%w: invalid NonceEnforcer value", ErrVerificationFailed)
			}
			returnedNonce = &nVal
		}
		if c.Enforcer == registry.FrameworkAddress(registry.TimestampEnforcer) {
			if len(c.Terms) != 32 {
				return VerifiedGrant{}, fmt.Errorf("%w: malformed TimestampEnforcer terms", ErrVerificationFailed)
			}
			for _, b := range c.Terms[:16] {
				if b != 0 {
					return VerifiedGrant{}, fmt.Errorf("%w: unexpected TimestampEnforcer afterThreshold", ErrVerificationFailed)
				}
			}
			for _, b := range c.Terms[16:24] {
				if b != 0 {
					return VerifiedGrant{}, fmt.Errorf("%w: TimestampEnforcer expiry overflows uint64", ErrVerificationFailed)
				}
			}
			gotExpiry := binary.BigEndian.Uint64(c.Terms[24:32])
			if gotExpiry != expected.Expiry {
				return VerifiedGrant{}, fmt.Errorf("%w: expiry %d != requested %d", ErrVerificationFailed, gotExpiry, expected.Expiry)
			}
		}
	}
	if returnedNonce == nil {
		return VerifiedGrant{}, fmt.Errorf("%w: missing NonceEnforcer caveat", ErrVerificationFailed)
	}

	bound := expected
	if bound.Nonce != nil {
		if *bound.Nonce != *returnedNonce {
			return VerifiedGrant{}, fmt.Errorf("%w: nonce caveat mismatch", ErrVerificationFailed)
		}
	} else {
		bound.Nonce = returnedNonce
	}
	if bound.Salt != nil {
		if *bound.Salt != got.Salt {
			return VerifiedGrant{}, fmt.Errorf("%w: salt mismatch", ErrVerificationFailed)
		}
	} else {
		s := got.Salt
		bound.Salt = &s
	}

	wantDel, err := bound.Delegation()
	if err != nil {
		return VerifiedGrant{}, fmt.Errorf("%w: reconstruct expected delegation: %w", ErrVerificationFailed, err)
	}
	if len(got.Caveats) != len(wantDel.Caveats) {
		return VerifiedGrant{}, fmt.Errorf("%w: caveat count %d != expected %d", ErrVerificationFailed, len(got.Caveats), len(wantDel.Caveats))
	}
	for i, wc := range wantDel.Caveats {
		gc := got.Caveats[i]
		if gc.Enforcer != wc.Enforcer || !bytes.Equal(gc.Terms, wc.Terms) || !bytes.Equal(gc.Args, wc.Args) {
			return VerifiedGrant{}, fmt.Errorf("%w: caveat %d differs from build.Grant.Caveats", ErrVerificationFailed, i)
		}
	}

	wantDel.Signature = bytes.Clone(got.Signature)
	wantCtx, err := build.PermissionContext(wantDel)
	if err != nil || !bytes.Equal(wantCtx, permCtxBytes) {
		return VerifiedGrant{}, fmt.Errorf("%w: permission context bytes differ from canonical delegation", ErrVerificationFailed)
	}

	// Verify EIP-712 ECDSA signature against owner.
	sigNorm, err := normalizeAndVerifyOwnerSig(chainID, wantDel, bound.Owner)
	if err != nil {
		return VerifiedGrant{}, err
	}
	wantDel.Signature = sigNorm

	head, err := reader.RunPass(ctx, func(ctx context.Context, pass *read.ReadPass) error {
		ownerCode, err := pass.Code(ctx, bound.Owner)
		if err != nil {
			return err
		}
		if !IsSmartAccount(ownerCode) {
			return ErrOwnerNotDelegated
		}
		return checkFrameworkCode(ctx, pass, chainID, bound)
	})
	if err != nil {
		if errors.Is(err, ErrFrameworkCode) {
			return VerifiedGrant{}, fmt.Errorf("%w: %w", ErrVerificationFailed, err)
		}
		return VerifiedGrant{}, err
	}

	return VerifiedGrant{
		ID:                grantID,
		ChainID:           chainID,
		Asset:             tok.Symbol,
		Decimals:          tok.Decimals,
		Grant:             bound,
		Delegation:        wantDel,
		DelegationHash:    wantDel.Hash(),
		PermissionContext: bytes.Clone(permCtxBytes),
		OwnerSmartAccount: true,
		VerifiedAtBlock:   head.Number,
	}, nil
}

// BuildDisablePayload constructs and independently decodes the owner's
// DelegationManager.disableDelegation payload to permanently revoke a grant on-chain.
func BuildDisablePayload(vg VerifiedGrant) (chain.Payload, error) {
	pl, err := build.Disable(vg.ChainID, vg.Delegation)
	if err != nil {
		return chain.Payload{}, err
	}
	decoded, err := decode.Disable(pl.Data)
	if err != nil {
		return chain.Payload{}, fmt.Errorf("grants: disable calldata failed decode: %w", err)
	}
	ctxBytes, err := build.PermissionContext(vg.Delegation)
	if err != nil {
		return chain.Payload{}, err
	}
	stored, err := decode.PermissionContext(ctxBytes)
	if err != nil || len(stored) != 1 || !sameDecodedDelegation(decoded, stored[0]) {
		return chain.Payload{}, errors.New("grants: disable payload does not match stored delegation")
	}
	if pl.To != registry.FrameworkAddress(registry.DelegationManager) || !pl.Value.IsZero() || pl.From != vg.Grant.Owner {
		return chain.Payload{}, errors.New("grants: disable payload header mismatch")
	}
	return pl, nil
}

func sameDecodedDelegation(a, b decode.Delegation) bool {
	return a.Delegate == b.Delegate &&
		a.Delegator == b.Delegator &&
		a.Authority == b.Authority &&
		a.Salt == b.Salt &&
		bytes.Equal(a.Signature, b.Signature) &&
		slices.EqualFunc(a.Caveats, b.Caveats, func(x, y decode.Caveat) bool {
			return x.Enforcer == y.Enforcer && bytes.Equal(x.Terms, y.Terms) && bytes.Equal(x.Args, y.Args)
		})
}

func resolveGrantToken(reg registry.Registry, g build.Grant) (registry.Token, error) {
	if g.Token.IsZero() {
		tok, ok := reg.BySymbol("ETH")
		if !ok {
			return registry.Token{}, fmt.Errorf("%w: ETH missing from registry", ErrInvalidGrant)
		}
		return tok, nil
	}
	tok, ok := reg.ByAddress(g.Token)
	if !ok {
		return registry.Token{}, fmt.Errorf("%w: token %s is not in registry", ErrInvalidGrant, g.Token.Checksum())
	}
	if g.X402 && tok.Symbol != "USDC" {
		return registry.Token{}, fmt.Errorf("%w: x402 requires USDC", ErrInvalidGrant)
	}
	return tok, nil
}

type returnedGrantObject struct {
	Context           string `json:"context"`
	PermissionContext string `json:"permissionContext"`
	DelegationManager string `json:"delegationManager"`
	SignerMeta        *struct {
		DelegationManager string `json:"delegationManager"`
	} `json:"signerMeta"`
}

func extractReturnedPermissionContext(raw json.RawMessage) ([]byte, core.Address, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, core.Address{}, fmt.Errorf("%w: empty grant JSON", ErrVerificationFailed)
	}
	var obj returnedGrantObject
	switch trimmed[0] {
	case '[':
		var arr []returnedGrantObject
		if err := json.Unmarshal(trimmed, &arr); err != nil || len(arr) != 1 {
			return nil, core.Address{}, fmt.Errorf("%w: expected single-element grant array", ErrVerificationFailed)
		}
		obj = arr[0]
	case '{':
		if err := json.Unmarshal(trimmed, &obj); err != nil {
			return nil, core.Address{}, fmt.Errorf("%w: malformed grant JSON", ErrVerificationFailed)
		}
	default:
		return nil, core.Address{}, fmt.Errorf("%w: unexpected grant JSON type", ErrVerificationFailed)
	}

	ctxHex := strings.TrimSpace(obj.Context)
	if ctxHex == "" {
		ctxHex = strings.TrimSpace(obj.PermissionContext)
	}
	if !strings.HasPrefix(ctxHex, "0x") || len(ctxHex) < 4 || len(ctxHex)%2 != 0 {
		return nil, core.Address{}, fmt.Errorf("%w: missing or malformed permission context hex", ErrVerificationFailed)
	}
	ctxBytes, err := hex.DecodeString(ctxHex[2:])
	if err != nil || len(ctxBytes) == 0 {
		return nil, core.Address{}, fmt.Errorf("%w: invalid permission context hex", ErrVerificationFailed)
	}

	dmRaw := strings.TrimSpace(obj.DelegationManager)
	if obj.SignerMeta != nil && strings.TrimSpace(obj.SignerMeta.DelegationManager) != "" {
		dmRaw = strings.TrimSpace(obj.SignerMeta.DelegationManager)
	}
	if dmRaw == "" {
		return nil, core.Address{}, fmt.Errorf("%w: missing delegationManager address", ErrVerificationFailed)
	}
	dmAddr, err := core.ParseAddress(dmRaw)
	if err != nil {
		return nil, core.Address{}, fmt.Errorf("%w: invalid delegationManager address", ErrVerificationFailed)
	}
	return ctxBytes, dmAddr, nil
}

func normalizeAndVerifyOwnerSig(chainID core.ChainID, d build.Delegation, owner core.Address) ([]byte, error) {
	sig := bytes.Clone(d.Signature)
	if len(sig) != 65 {
		return nil, fmt.Errorf("%w: signature must be 65 bytes", ErrVerificationFailed)
	}
	if sig[64] < 27 {
		if sig[64] != 0 && sig[64] != 1 {
			return nil, fmt.Errorf("%w: invalid signature recovery id", ErrVerificationFailed)
		}
		sig[64] += 27
	} else if sig[64] != 27 && sig[64] != 28 {
		return nil, fmt.Errorf("%w: invalid signature recovery id", ErrVerificationFailed)
	}

	rec := bytes.Clone(sig)
	rec[64] -= 27
	if !crypto.ValidateSignatureValues(rec[64], new(big.Int).SetBytes(rec[:32]), new(big.Int).SetBytes(rec[32:64]), true) {
		return nil, fmt.Errorf("%w: owner signature has invalid r or noncanonical s", ErrVerificationFailed)
	}
	digest := d.SigningHash(chainID)
	pub, err := crypto.SigToPub(digest[:], rec)
	if err != nil {
		return nil, fmt.Errorf("%w: owner signature recovery failed", ErrVerificationFailed)
	}
	if core.Address(crypto.PubkeyToAddress(*pub)) != owner {
		return nil, fmt.Errorf("%w: signature signer does not match grant owner", ErrVerificationFailed)
	}
	return sig, nil
}
