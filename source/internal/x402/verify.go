package x402

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/crypto"

	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/decode"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
)

// ErrInvalidChain reports a permission context that does not pay the offer exactly.
var ErrInvalidChain = errors.New("x402: delegation chain does not authorize this payment")

// Verified is a permission context checked offline against an offer.
type Verified struct {
	Leaf, Root build.Delegation
	Session    core.Address
	Expiry     uint64
}

// VerifyPayment checks, without network calls, that p's permission context is a
// two-link chain where the payer's root delegation (owner ECDSA signature) delegates
// to a session key that makes an open redelegation of exactly one transfer of the
// offer's amount to its payTo, redeemable only by the offer's facilitators. A
// facilitator still simulates redeemDelegations
// before settling: only the chain decides whether the root grant has budget left.
func VerifyPayment(p Payment) (Verified, error) {
	o := p.Offer
	if p.DelegationManager != registry.FrameworkAddress(registry.DelegationManager) || !o.ChainID.IsAllowed() || o.Token.Symbol != "USDC" {
		return Verified{}, ErrInvalidChain
	}
	ds, err := decode.PermissionContext(p.PermissionContext)
	if err != nil || len(ds) != 2 {
		return Verified{}, ErrInvalidChain
	}
	leaf, root := toBuild(ds[0]), toBuild(ds[1])
	switch {
	case root.Delegator != p.Delegator || root.Authority != build.RootAuthority:
		return Verified{}, ErrInvalidChain
	case leaf.Delegator != root.Delegate || leaf.Delegate != build.AnyDelegate || leaf.Authority != root.Hash():
		return Verified{}, ErrInvalidChain
	}
	expiry, ok := timestampBefore(leaf.Caveats)
	if !ok {
		return Verified{}, ErrInvalidChain
	}
	grant, ok := rootGrant(root, o.Token.Address)
	if !ok {
		return Verified{}, ErrInvalidChain
	}
	payment := build.X402Payment{
		Grant: grant, Root: root, Facilitators: o.Facilitators, PayTo: o.PayTo, Amount: o.Amount, Expiry: expiry,
	}
	if expiry <= grant.Start || payment.Check() != nil || !sameCaveats(leaf.Caveats, payment.RedelegationCaveats()) {
		return Verified{}, ErrInvalidChain
	}
	if !signedBy(leaf, o.ChainID, leaf.Delegator) || !signedBy(root, o.ChainID, root.Delegator) {
		return Verified{}, ErrInvalidChain
	}
	return Verified{Leaf: leaf, Root: root, Session: leaf.Delegator, Expiry: expiry}, nil
}

func toBuild(d decode.Delegation) build.Delegation {
	cs := make([]build.Caveat, len(d.Caveats))
	for i, c := range d.Caveats {
		cs[i] = build.Caveat{Enforcer: c.Enforcer, Terms: c.Terms, Args: c.Args}
	}
	return build.Delegation{Delegate: d.Delegate, Delegator: d.Delegator, Authority: d.Authority, Caveats: cs, Salt: d.Salt, Signature: d.Signature}
}

func timestampBefore(cs []build.Caveat) (uint64, bool) {
	ts := registry.FrameworkAddress(registry.TimestampEnforcer)
	for _, c := range cs {
		if c.Enforcer == ts && len(c.Terms) == 32 {
			for _, b := range c.Terms[:24] {
				if b != 0 {
					return 0, false
				}
			}
			return binary.BigEndian.Uint64(c.Terms[24:32]), true
		}
	}
	return 0, false
}

func sameCaveats(got, want []build.Caveat) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i].Enforcer != want[i].Enforcer || !bytes.Equal(got[i].Terms, want[i].Terms) || !bytes.Equal(got[i].Args, want[i].Args) {
			return false
		}
	}
	return true
}

func rootGrant(root build.Delegation, token core.Address) (build.Grant, bool) {
	cs := root.Caveats
	if len(cs) != 4 || len(cs[0].Terms) != 116 || len(cs[2].Terms) != 32 || len(cs[3].Terms) != 32 {
		return build.Grant{}, false
	}
	period := cs[0].Terms
	amount, err := core.UnitsFromBigInt(new(big.Int).SetBytes(period[20:52]))
	if err != nil {
		return build.Grant{}, false
	}
	nonce, err := core.UnitsFromBigInt(new(big.Int).SetBytes(cs[3].Terms))
	if err != nil {
		return build.Grant{}, false
	}
	grant := build.Grant{
		Owner: root.Delegator, Session: root.Delegate, Token: token, X402: true,
		PeriodAmount: amount, PeriodSeconds: binary.BigEndian.Uint64(period[76:84]),
		Start: binary.BigEndian.Uint64(period[108:116]), Expiry: binary.BigEndian.Uint64(cs[2].Terms[24:32]),
		Nonce: &nonce, Salt: &root.Salt,
	}
	want, err := grant.Caveats()
	return grant, err == nil && sameCaveats(cs, want)
}

func signedBy(d build.Delegation, chainID core.ChainID, signer core.Address) bool {
	if len(d.Signature) != 65 || (d.Signature[64] != 27 && d.Signature[64] != 28) {
		return false
	}
	sig := bytes.Clone(d.Signature)
	sig[64] -= 27
	if !crypto.ValidateSignatureValues(sig[64], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:64]), true) {
		return false
	}
	digest := d.SigningHash(chainID)
	pub, err := crypto.SigToPub(digest[:], sig)
	return err == nil && core.Address(crypto.PubkeyToAddress(*pub)) == signer
}
