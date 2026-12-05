// Package preflight validates payment, atomic batch, and delegated redemption
// preconditions against a header-verified, pinned chain snapshot before signing
// or broadcast.
package preflight

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/decode"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
)

var (
	// ErrAsset indicates the payment asset, token address, or decimals disagree with the registry.
	ErrAsset = errors.New("preflight: asset does not match registry")
	// ErrRecipient indicates an unsafe recipient (zero, self, reserved, token contract, or framework contract).
	ErrRecipient = errors.New("preflight: unsafe recipient")
	// ErrSenderCode indicates an account has arbitrary non-EIP-7702 contract bytecode.
	ErrSenderCode = errors.New("preflight: sender has non-7702 contract code")
	// ErrInsufficient indicates insufficient native or token balance for the required total.
	ErrInsufficient = errors.New("preflight: insufficient asset balance")
	// ErrPayload indicates independent build/decode round-trip verification detected a mismatch.
	ErrPayload = errors.New("preflight: payload does not match intent")
	// ErrBatch indicates invalid atomic batch bounds or inconsistent leg parameters.
	ErrBatch = errors.New("preflight: invalid batch")
	// ErrDelegation indicates an invalid, mismatched, or undeployed delegation redemption.
	ErrDelegation = errors.New("preflight: invalid delegation")
)

// ShortfallError is ErrInsufficient for a payment or a batch: the asset, its decimals, and
// how many more base units of it the sender needs.
type ShortfallError struct {
	Asset    string
	Decimals uint8
	Missing  *big.Int
}

func (e *ShortfallError) Error() string { return ErrInsufficient.Error() + ": " + e.Asset }

func (e *ShortfallError) Unwrap() error { return ErrInsufficient }

func shortfall(asset string, decimals uint8, have, need *big.Int) *ShortfallError {
	return &ShortfallError{Asset: asset, Decimals: decimals, Missing: new(big.Int).Sub(need, have)}
}

// Result holds verified preflight facts for a single ETH or ERC-20 payment.
type Result struct {
	Head                 read.Head
	Payload              chain.Payload
	Nonce                uint64
	AssetBalance         core.Units
	NativeBalance        core.Units
	RecipientCode        []byte
	SenderDelegated      bool
	SenderDelegateTarget core.Address
}

// BatchResult holds verified preflight facts for an EIP-7702 / ERC-7821 atomic batch.
type BatchResult struct {
	Head                 read.Head
	Payload              chain.Payload
	LegPayloads          []chain.Payload
	Nonce                uint64
	NativeBalance        core.Units
	AssetBalances        map[string]core.Units
	SenderDelegated      bool
	SenderDelegateTarget core.Address
}

// RedemptionInput pairs a Grant, signed Delegation, and intended Payment for preflight.
type RedemptionInput struct {
	Grant      build.Grant
	Delegation build.Delegation
	Payment    chain.Payment
}

// RedemptionResult holds verified preflight facts for 1 to 10 delegated redemptions.
type RedemptionResult struct {
	Head                 read.Head
	Payload              chain.Payload
	SessionNonce         uint64
	SessionNativeBalance core.Units
	SenderDelegated      bool
	SenderDelegateTarget core.Address
	AllOwnersDelegated   bool
	OwnerDelegated       map[core.Address]bool
}

// IsEIP7702DelegationCode reports whether code is a canonical 23-byte EIP-7702
// delegation designator (0xef0100 || 20-byte delegate address).
func IsEIP7702DelegationCode(code []byte) (core.Address, bool) {
	if len(code) != 23 || code[0] != 0xef || code[1] != 0x01 || code[2] != 0x00 {
		return core.Address{}, false
	}
	var target core.Address
	copy(target[:], code[3:23])
	return target, true
}

func validateSenderCode(code []byte) (delegated bool, target core.Address, err error) {
	if len(code) == 0 {
		return false, core.Address{}, nil
	}
	t, ok := IsEIP7702DelegationCode(code)
	if !ok {
		return false, core.Address{}, ErrSenderCode
	}
	return true, t, nil
}

func validateRecipient(from, to core.Address, reg registry.Registry) error {
	if to.IsZero() || to == from || registry.IsReserved(to) || reg.IsTokenContract(to) || registry.IsFrameworkContract(to) {
		return ErrRecipient
	}
	return nil
}

func matchRegistryAsset(reg registry.Registry, payment chain.Payment) (registry.Token, error) {
	tok, ok := reg.BySymbol(payment.Asset)
	if !ok || reg.ChainID != payment.ChainID || tok.Address != payment.Token || tok.Decimals != payment.Decimals {
		return registry.Token{}, ErrAsset
	}
	return tok, nil
}

// Prepare checks one payment and its fixed payload against a pinned canonical chain snapshot.
func Prepare(ctx context.Context, reader *read.Reader, reg registry.Registry, payment chain.Payment) (Result, error) {
	return prepare(ctx, reader, reg, payment, nil)
}

// PrepareSwap checks a sale of payment.Amount ETH through the router at
// payment.To, as Prepare checks a transfer. The caller decodes swap first.
func PrepareSwap(ctx context.Context, reader *read.Reader, reg registry.Registry, payment chain.Payment, swap chain.Payload) (Result, error) {
	return prepare(ctx, reader, reg, payment, &swap)
}

func prepare(ctx context.Context, reader *read.Reader, reg registry.Registry, payment chain.Payment, swap *chain.Payload) (Result, error) {
	if reader == nil {
		return Result{}, ErrPayload
	}
	if err := reg.ChainID.Validate(); err != nil {
		return Result{}, err
	}
	if reader.ChainID() != reg.ChainID {
		return Result{}, read.ErrWrongChain
	}
	tok, err := matchRegistryAsset(reg, payment)
	if err != nil {
		return Result{}, err
	}
	if payment.From.IsZero() {
		return Result{}, build.ErrInvalidPayment
	}
	if err := validateRecipient(payment.From, payment.To, reg); err != nil {
		return Result{}, err
	}

	var payload chain.Payload
	switch {
	case swap == nil:
		payload, err = build.Transfer(payment)
		if err != nil {
			return Result{}, err
		}
		if len(decode.Compare(payload, payment)) != 0 {
			return Result{}, ErrPayload
		}
	case !tok.IsNative() && (swap.ChainID != payment.ChainID || swap.From != payment.From || swap.To != payment.From || !swap.Value.IsZero()):
		// A token sale is an approve + sell batch the sender sends to itself;
		// its calls were read strictly before this.
		return Result{}, ErrPayload
	case tok.IsNative() && (swap.ChainID != payment.ChainID || swap.From != payment.From || swap.To != payment.To || swap.Value != payment.Amount):
		return Result{}, ErrPayload
	default:
		payload = *swap
	}

	var result Result
	head, err := reader.RunPass(ctx, func(ctx context.Context, pass *read.ReadPass) error {
		result = Result{Payload: payload}
		senderCode, err := pass.Code(ctx, payment.From)
		if err != nil {
			return err
		}
		delegated, target, err := validateSenderCode(senderCode)
		if err != nil {
			return err
		}
		result.SenderDelegated = delegated
		result.SenderDelegateTarget = target

		result.RecipientCode, err = pass.Code(ctx, payment.To)
		if err != nil {
			return err
		}
		result.Nonce, err = pass.Nonce(ctx, payment.From)
		if err != nil {
			return err
		}
		result.NativeBalance, err = pass.Balance(ctx, payment.From)
		if err != nil {
			return err
		}
		if tok.IsNative() {
			result.AssetBalance = result.NativeBalance
		} else {
			if err := pass.VerifyToken(ctx, reg, tok); err != nil {
				return err
			}
			result.AssetBalance, err = pass.TokenBalance(ctx, reg, tok, payment.From)
			if err != nil {
				return err
			}
		}
		if result.AssetBalance.Cmp(payment.Amount) < 0 {
			return shortfall(payment.Asset, payment.Decimals, result.AssetBalance.BigInt(), payment.Amount.BigInt())
		}
		return nil
	})
	if err != nil {
		return Result{}, err
	}
	result.Head = head
	return result, nil
}

// CheckBatch validates 2 to 10 payments for an EIP-7702 / ERC-7821 atomic batch,
// verifying build+decode round-trip parity, sender bytecode (accepting EOA or
// 23-byte EIP-7702 delegation designators, refusing arbitrary contracts), and
// aggregate balances across all legs at one pinned canonical head.
func CheckBatch(ctx context.Context, reader *read.Reader, reg registry.Registry, from core.Address, payments []chain.Payment) (BatchResult, error) {
	if reader == nil {
		return BatchResult{}, ErrBatch
	}
	if err := reg.ChainID.Validate(); err != nil {
		return BatchResult{}, err
	}
	if reader.ChainID() != reg.ChainID {
		return BatchResult{}, read.ErrWrongChain
	}
	if from.IsZero() || len(payments) < build.MinBatch || len(payments) > build.MaxBatch {
		return BatchResult{}, ErrBatch
	}

	legs := make([]chain.Payload, len(payments))
	needBySymbol := make(map[string]*big.Int)
	usedTokens := make(map[string]registry.Token)

	for i, p := range payments {
		if p.ChainID != reg.ChainID || p.From != from {
			return BatchResult{}, ErrBatch
		}
		tok, err := matchRegistryAsset(reg, p)
		if err != nil {
			return BatchResult{}, err
		}
		if err := validateRecipient(from, p.To, reg); err != nil {
			return BatchResult{}, err
		}
		leg, err := build.Transfer(p)
		if err != nil {
			return BatchResult{}, err
		}
		if len(decode.Compare(leg, p)) != 0 {
			return BatchResult{}, ErrPayload
		}
		legs[i] = leg

		sym := strings.ToUpper(tok.Symbol)
		usedTokens[sym] = tok
		sum := needBySymbol[sym]
		if sum == nil {
			sum = new(big.Int)
			needBySymbol[sym] = sum
		}
		sum.Add(sum, p.Amount.BigInt())
		if sum.BitLen() > 256 {
			return BatchResult{}, ErrBatch
		}
	}

	batchPayload, err := build.Batch(reg.ChainID, from, legs)
	if err != nil {
		return BatchResult{}, err
	}
	if len(decode.CompareBatch(batchPayload, legs)) != 0 {
		return BatchResult{}, ErrPayload
	}

	var result BatchResult
	head, err := reader.RunPass(ctx, func(ctx context.Context, pass *read.ReadPass) error {
		result = BatchResult{
			Payload:       batchPayload,
			LegPayloads:   legs,
			AssetBalances: make(map[string]core.Units, len(usedTokens)),
		}
		senderCode, err := pass.Code(ctx, from)
		if err != nil {
			return err
		}
		delegated, target, err := validateSenderCode(senderCode)
		if err != nil {
			return err
		}
		result.SenderDelegated = delegated
		result.SenderDelegateTarget = target

		result.Nonce, err = pass.Nonce(ctx, from)
		if err != nil {
			return err
		}
		result.NativeBalance, err = pass.Balance(ctx, from)
		if err != nil {
			return err
		}

		for sym, tok := range usedTokens {
			var bal core.Units
			if tok.IsNative() {
				bal = result.NativeBalance
			} else {
				if err := pass.VerifyToken(ctx, reg, tok); err != nil {
					return err
				}
				bal, err = pass.TokenBalance(ctx, reg, tok, from)
				if err != nil {
					return err
				}
			}
			result.AssetBalances[tok.Symbol] = bal
			if bal.BigInt().Cmp(needBySymbol[sym]) < 0 {
				return shortfall(tok.Symbol, tok.Decimals, bal.BigInt(), needBySymbol[sym])
			}
		}
		return nil
	})
	if err != nil {
		return BatchResult{}, err
	}
	result.Head = head
	return result, nil
}

// CheckRedemption validates 1 to 10 MetaMask Delegation Framework v1.3.0
// redemptions sharing a session key, checking recipient safety, grant/delegation
// invariants, independent decode.RedeemAll + CompareRedemption round-trip,
// on-chain DelegationManager code, session & owner EIP-7702 status, and
// aggregate owner balances at one pinned canonical head.
func CheckRedemption(ctx context.Context, reader *read.Reader, reg registry.Registry, redemptions []RedemptionInput) (RedemptionResult, error) {
	if reader == nil {
		return RedemptionResult{}, ErrDelegation
	}
	if err := reg.ChainID.Validate(); err != nil {
		return RedemptionResult{}, err
	}
	if reader.ChainID() != reg.ChainID {
		return RedemptionResult{}, read.ErrWrongChain
	}
	if len(redemptions) == 0 || len(redemptions) > build.MaxBatch {
		return RedemptionResult{}, ErrDelegation
	}

	session := redemptions[0].Grant.Session
	if session.IsZero() {
		return RedemptionResult{}, ErrDelegation
	}

	type ownerAssetKey struct {
		owner core.Address
		sym   string
	}
	buildInputs := make([]build.Redemption, len(redemptions))
	wants := make([]decode.Expected, len(redemptions))
	storedDels := make([]decode.Delegation, len(redemptions))
	owners := make(map[core.Address]bool)
	usedTokens := make(map[string]registry.Token)
	needByOwnerAsset := make(map[ownerAssetKey]*big.Int)

	for i, r := range redemptions {
		if r.Grant.Session != session {
			return RedemptionResult{}, ErrDelegation
		}
		if err := r.Grant.Check(); err != nil {
			return RedemptionResult{}, ErrDelegation
		}
		tok, err := matchRegistryAsset(reg, r.Payment)
		if err != nil {
			return RedemptionResult{}, err
		}
		if r.Payment.From != r.Grant.Owner || r.Delegation.Delegator != r.Grant.Owner ||
			r.Delegation.Delegate != session || len(r.Delegation.Signature) == 0 ||
			r.Payment.Token != r.Grant.Token {
			return RedemptionResult{}, ErrDelegation
		}
		if err := validateRecipient(r.Payment.From, r.Payment.To, reg); err != nil {
			return RedemptionResult{}, err
		}
		leg, err := build.Transfer(r.Payment)
		if err != nil {
			return RedemptionResult{}, err
		}
		if len(decode.Compare(leg, r.Payment)) != 0 {
			return RedemptionResult{}, ErrPayload
		}

		ctxBytes, err := build.PermissionContext(r.Delegation)
		if err != nil {
			return RedemptionResult{}, ErrDelegation
		}
		parsedStored, err := decode.PermissionContext(ctxBytes)
		if err != nil || len(parsedStored) != 1 {
			return RedemptionResult{}, ErrPayload
		}
		storedDels[i] = parsedStored[0]
		buildInputs[i] = build.Redemption{
			Grant:      r.Grant,
			Delegation: r.Delegation,
			Payment:    leg,
		}
		wants[i] = decode.Expected{
			Native:    tok.IsNative(),
			Token:     tok.Address,
			Recipient: r.Payment.To,
			Amount:    r.Payment.Amount,
		}

		owners[r.Grant.Owner] = true
		sym := strings.ToUpper(tok.Symbol)
		usedTokens[sym] = tok
		k := ownerAssetKey{owner: r.Grant.Owner, sym: sym}
		sum := needByOwnerAsset[k]
		if sum == nil {
			sum = new(big.Int)
			needByOwnerAsset[k] = sum
		}
		sum.Add(sum, r.Payment.Amount.BigInt())
		if sum.BitLen() > 256 {
			return RedemptionResult{}, ErrDelegation
		}
	}

	payload, err := build.RedeemBatch(buildInputs)
	if err != nil {
		return RedemptionResult{}, err
	}
	decodedReds, err := decode.RedeemAll(payload.Data)
	if err != nil || len(decodedReds) != len(redemptions) {
		return RedemptionResult{}, ErrPayload
	}
	for i := range decodedReds {
		if len(decode.CompareRedemption(decodedReds[i], storedDels[i], wants[i])) != 0 {
			return RedemptionResult{}, ErrPayload
		}
	}

	dmAddr := registry.FrameworkAddress(registry.DelegationManager)
	delegatorImpl := registry.FrameworkAddress(registry.EIP7702StatelessDeleGator)

	var result RedemptionResult
	head, err := reader.RunPass(ctx, func(ctx context.Context, pass *read.ReadPass) error {
		result = RedemptionResult{
			Payload:            payload,
			OwnerDelegated:     make(map[core.Address]bool, len(owners)),
			AllOwnersDelegated: true,
		}

		dmCode, err := pass.Code(ctx, dmAddr)
		if err != nil {
			return err
		}
		if len(dmCode) == 0 {
			return fmt.Errorf("%w: DelegationManager has no code on-chain", ErrDelegation)
		}

		sessionCode, err := pass.Code(ctx, session)
		if err != nil {
			return err
		}
		sDel, sTarget, err := validateSenderCode(sessionCode)
		if err != nil {
			return err
		}
		result.SenderDelegated = sDel
		result.SenderDelegateTarget = sTarget

		result.SessionNonce, err = pass.Nonce(ctx, session)
		if err != nil {
			return err
		}
		result.SessionNativeBalance, err = pass.Balance(ctx, session)
		if err != nil {
			return err
		}

		// Verify all used ERC-20 tokens once.
		for _, tok := range usedTokens {
			if !tok.IsNative() {
				if err := pass.VerifyToken(ctx, reg, tok); err != nil {
					return err
				}
			}
		}

		// Verify each owner's EIP-7702 delegation status and sufficient balance.
		for owner := range owners {
			ownerCode, err := pass.Code(ctx, owner)
			if err != nil {
				return err
			}
			oDel, oTarget, err := validateSenderCode(ownerCode)
			if err != nil {
				return err
			}
			if oDel && oTarget != delegatorImpl {
				return fmt.Errorf("%w: owner delegated to unexpected contract %s", ErrDelegation, oTarget.Checksum())
			}
			result.OwnerDelegated[owner] = oDel
			if !oDel {
				result.AllOwnersDelegated = false
			}
		}

		for k, need := range needByOwnerAsset {
			tok := usedTokens[k.sym]
			var bal core.Units
			if tok.IsNative() {
				bal, err = pass.Balance(ctx, k.owner)
			} else {
				bal, err = pass.TokenBalance(ctx, reg, tok, k.owner)
			}
			if err != nil {
				return err
			}
			if bal.BigInt().Cmp(need) < 0 {
				return fmt.Errorf("%w: %s", ErrInsufficient, tok.Symbol)
			}
		}
		return nil
	})
	if err != nil {
		return RedemptionResult{}, err
	}
	result.Head = head
	return result, nil
}
