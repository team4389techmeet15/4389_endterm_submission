package session

import (
	"context"
	"crypto/ecdsa"
	"errors"

	"accesslayer/internal/chain/build"
	"accesslayer/internal/core"
	"github.com/ethereum/go-ethereum/crypto"
)

// ErrNotRedelegation reports a delegation the session key must not sign.
var ErrNotRedelegation = errors.New("session: only an x402 redelegation from this delegate may be signed")

// SignX402Redelegation signs p's redelegation with the session delegate key of
// (chainID, owner, secretRef) and returns it signed (DA-51). It refuses unless p checks
// out and the stored key is p's delegate, so the key signs nothing but a redelegation
// bound to one exact ERC-20 transfer under the owner's x402 grant.
func (m *KeyManager) SignX402Redelegation(ctx context.Context, chainID core.ChainID, owner core.Address, secretRef string, p build.X402Payment) (build.Delegation, error) {
	d, err := p.Redelegation()
	if err != nil {
		return build.Delegation{}, ErrNotRedelegation
	}
	if p.Grant.Owner != owner || d.Authority == build.RootAuthority {
		return build.Delegation{}, ErrNotRedelegation
	}
	digest := d.SigningHash(chainID)
	err = m.withPrivateKey(ctx, chainID, owner, secretRef, func(addr core.Address, priv *ecdsa.PrivateKey) error {
		if addr != d.Delegator {
			return ErrNotRedelegation
		}
		sig, err := crypto.Sign(digest[:], priv)
		if err != nil {
			return err
		}
		sig[64] += 27 // OpenZeppelin ECDSA.recover expects v in {27, 28}
		d.Signature = sig
		return nil
	})
	if err != nil {
		return build.Delegation{}, err
	}
	return d, nil
}
