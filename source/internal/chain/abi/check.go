package abi

import (
	"context"
	"errors"
	"fmt"

	"accesslayer/internal/core"
)

// Checked is a contract as the chain and Sourcify describe it.
type Checked struct {
	Contract Contract
	// Source is what Sourcify holds for the address; Logic is what it holds for the
	// implementation of a proxy, or Source for a contract that is not a proxy.
	Source, Logic Verification
	// Verified says Sourcify verified the exact code at the address and, for a proxy, at its
	// implementation. Functions are the ABI's functions only when Verified.
	Verified  bool
	Functions []Function
}

// ErrCodeDiffers means Sourcify verified other code than the chain holds at the address.
var ErrCodeDiffers = errors.New("abi: Sourcify verified other code than the chain holds")

// Check reads a contract from the chain, then asks Sourcify about the code it found. Sourcify
// must have verified the same code: its answer counts only when the hash of the code it
// verified equals the hash the chain gives. A proxy is followed once, to an implementation
// that the chain names (Inspect, ConfirmImplementation); a proxy Sourcify resolves to more
// than one implementation is refused.
func Check(ctx context.Context, r Reader, f Fetcher, chainID core.ChainID, addr core.Address) (Checked, error) {
	c, err := Inspect(ctx, r, addr)
	if err != nil {
		return Checked{}, err
	}
	src, err := Lookup(ctx, f, chainID, addr)
	if err != nil {
		return Checked{}, err
	}
	out := Checked{Contract: c, Source: src}
	if src.Match == MatchNone {
		return out, nil
	}
	if src.CodeHash != c.CodeHash {
		return Checked{}, ErrCodeDiffers
	}
	switch len(src.Implementations) {
	case 0:
	case 1:
		if err := ConfirmImplementation(ctx, r, &out.Contract, src.Implementations[0]); err != nil {
			return Checked{}, err
		}
	default:
		return Checked{}, fmt.Errorf("%w: %s routes to %d implementations", ErrProxyUnsupported, src.ProxyType, len(src.Implementations))
	}
	out.Logic = src
	if out.Contract.Proxy != ProxyNone {
		logic, err := Lookup(ctx, f, chainID, out.Contract.Implementation)
		if err != nil {
			return Checked{}, err
		}
		if logic.Match == MatchNone {
			return out, nil
		}
		if logic.CodeHash != out.Contract.ImplementationCodeHash {
			return Checked{}, ErrCodeDiffers
		}
		out.Logic = logic
	}
	fns, err := Functions(out.Logic.ABI)
	if err != nil {
		return Checked{}, err
	}
	out.Verified, out.Functions = true, fns
	return out, nil
}
