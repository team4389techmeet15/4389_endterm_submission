package abi

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"accesslayer/internal/core"
)

// Fetcher sends one Sourcify contract read for relPath (egress.SourcifyEndpoint).
type Fetcher interface {
	Get(ctx context.Context, relPath string) (status int, body []byte, err error)
}

// Match is Sourcify's verification level of a contract.
type Match string

const (
	// MatchNone means Sourcify holds no verified source for the code at the address.
	MatchNone Match = ""
	// MatchPartial means the source compiles to the deployed code except its metadata hash.
	MatchPartial Match = "match"
	// MatchExact means the source and its metadata compile to the deployed code byte for byte.
	MatchExact Match = "exact_match"
)

// ErrSourcifyUnavailable means Sourcify gave no usable answer.
var ErrSourcifyUnavailable = errors.New("abi: Sourcify unavailable")

// Verification is what Sourcify holds for one address.
type Verification struct {
	Match Match
	Name  string
	ABI   json.RawMessage
	// CodeHash is the hash of the deployed code Sourcify verified.
	CodeHash [32]byte
	// Implementations are the implementations Sourcify's proxy resolution names.
	ProxyType       string
	Implementations []core.Address
}

// SourceChain is the chain Sourcify knows the contracts of chainID by: the local network is a
// copy of mainnet (DA-48).
func SourceChain(chainID core.ChainID) (uint64, bool) {
	switch chainID {
	case core.Sepolia:
		return uint64(core.Sepolia), true
	case core.Anvil:
		return 1, true
	}
	return 0, false
}

type sourcifyAnswer struct {
	Match       *string `json:"match"`
	Compilation *struct {
		Name string `json:"name"`
	} `json:"compilation"`
	ABI             json.RawMessage `json:"abi"`
	ProxyResolution *struct {
		IsProxy         bool    `json:"isProxy"`
		ProxyType       *string `json:"proxyType"`
		Implementations []struct {
			Address core.Address `json:"address"`
		} `json:"implementations"`
	} `json:"proxyResolution"`
	RuntimeBytecode *struct {
		OnchainBytecode string `json:"onchainBytecode"`
	} `json:"runtimeBytecode"`
}

// Lookup asks Sourcify what it holds for addr on chainID. An address Sourcify does not know
// gives MatchNone and no error.
func Lookup(ctx context.Context, f Fetcher, chainID core.ChainID, addr core.Address) (Verification, error) {
	src, ok := SourceChain(chainID)
	if !ok {
		return Verification{}, fmt.Errorf("abi: no Sourcify chain for %d", uint64(chainID))
	}
	status, body, err := f.Get(ctx, fmt.Sprintf("/v2/contract/%d/%s", src, addr.Checksum()))
	if err != nil {
		return Verification{}, fmt.Errorf("%w: %v", ErrSourcifyUnavailable, err)
	}
	switch status {
	case http.StatusOK:
	case http.StatusNotFound:
		return Verification{}, nil
	default:
		return Verification{}, fmt.Errorf("%w: status %d", ErrSourcifyUnavailable, status)
	}
	var a sourcifyAnswer
	if err := json.Unmarshal(body, &a); err != nil {
		return Verification{}, fmt.Errorf("%w: %v", ErrSourcifyUnavailable, err)
	}
	if a.Match == nil {
		return Verification{}, nil
	}
	v := Verification{Match: Match(*a.Match), ABI: a.ABI}
	if v.Match != MatchExact && v.Match != MatchPartial {
		return Verification{}, fmt.Errorf("%w: match %q", ErrSourcifyUnavailable, *a.Match)
	}
	if a.Compilation == nil || a.RuntimeBytecode == nil || len(a.ABI) == 0 {
		return Verification{}, fmt.Errorf("%w: a verified answer without its name, code or ABI", ErrSourcifyUnavailable)
	}
	v.Name = a.Compilation.Name
	code, err := hex.DecodeString(strings.TrimPrefix(a.RuntimeBytecode.OnchainBytecode, "0x"))
	if err != nil || len(code) == 0 {
		return Verification{}, fmt.Errorf("%w: bad deployed code", ErrSourcifyUnavailable)
	}
	v.CodeHash = keccak(code)
	if p := a.ProxyResolution; p != nil && p.IsProxy {
		if p.ProxyType != nil {
			v.ProxyType = *p.ProxyType
		}
		for _, impl := range p.Implementations {
			v.Implementations = append(v.Implementations, impl.Address)
		}
	}
	return v, nil
}
