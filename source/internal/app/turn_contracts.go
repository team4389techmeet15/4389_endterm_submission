package app

import (
	"context"
	"encoding/json"
	"strings"

	"accesslayer/internal/chain/abi"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/turn"
)

// contract_lookup checks a contract before the model plans a call to it
// (docs/design/contract-calls.md, section 3). Go reads its code at a verified block first, so
// an address without contract code (a person's account) is never sent anywhere. For a
// contract, Go follows a proxy to the implementation the chain names, then asks Sourcify,
// through Tor, for the verified source of exactly that code. Names and function names come
// from whoever verified the contract, so the result is screened like page text.
const contractLookupTool = "contract_lookup"

// maxContractFunctions bounds the functions one lookup shows the model.
const maxContractFunctions = 64

var contractSpec = turn.Spec{Reads: turn.ReadsPrivate, Ingests: true, Egress: turn.EgressService}

var (
	errNotAContract = deniedError{code: "not_a_contract",
		message: "That address holds no contract code, so it was not looked up anywhere."}
	errContractHandle = deniedError{code: "contract_unknown",
		message: "Pass an [ADDR_N] the user typed, a web [EXT_ADDR_N], or a pinned protocol name."}
	errProxyUnsupported = turn.RecoverableError{Code: "proxy_unsupported", Retry: turn.RetryNever,
		Data: "The contract hands its calls to code Go cannot name from the chain, so it cannot be called."}
	errCodeDiffers = turn.RecoverableError{Code: "code_differs", Retry: turn.RetryNever,
		Data: "Sourcify verified other code than the chain holds at this address."}
	errSourcifyUnavailable = turn.RecoverableError{Code: "sourcify_unavailable", Retry: turn.RetryLater,
		Data: "The verified source service did not answer."}
)

func (s *toolScope) contractTool() turnTool {
	return turnTool{
		name: contractLookupTool, spec: contractSpec, api: s.api,
		description: "Check a contract's Sourcify verification, proxy/implementation, and ABI functions. Pass [EXT_ADDR_N], [ADDR_N], or a pinned name (" +
			pinnedNames(s.pinnedContracts()) + ").",
		schema:  schema(`"contract":`+contractTarget, `"contract"`),
		extract: s.extractContractLookupFields,
		execute: s.lookupContract,
	}
}

type contractFunction struct {
	Signature  string   `json:"signature"`
	Mutability string   `json:"mutability"`
	Inputs     []string `json:"inputs,omitempty"`
}

type contractResult struct {
	Contract           string             `json:"contract"`
	Verified           bool               `json:"verified"`
	Match              string             `json:"match"`
	Name               string             `json:"name,omitempty"`
	Proxy              string             `json:"proxy,omitempty"`
	ImplementationName string             `json:"implementation_name,omitempty"`
	Functions          []contractFunction `json:"functions,omitempty"`
	FunctionsTruncated bool               `json:"functions_truncated,omitempty"`
}

func (s *toolScope) lookupContract(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	var args struct{ Contract string }
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	handle := strings.TrimSpace(args.Contract)
	pinned := s.pinnedContracts()
	addr, err := s.contractAddressOrPinned(ctx, handle, pinned)
	if err != nil {
		return nil, err
	}
	_, isPinned := lookupPinned(pinned, handle)
	if isPinned {
		turn.MarkPublicRead(ctx)
	}
	rt, err := s.api.openChainAtProfile(ctx, s.rpcProfile.ChainID, &s.rpcProfile)
	if err != nil {
		return nil, err
	}
	defer rt.close()
	fetcher, closeFetcher, err := s.sourcify(ctx)
	if err != nil {
		return nil, err
	}
	defer closeFetcher()

	var checked abi.Checked
	publicTarget := isPinned
	_, err = rt.reader.RunPass(ctx, func(ctx context.Context, pass *read.ReadPass) error {
		var err error
		checked, err = s.checkContract(ctx, pass, fetcher, addr)
		if err != nil {
			return err
		}
		if !publicTarget && (checked.Source.Match == abi.MatchFactory || (checked.Verified && s.isPinnedFactoryPool(ctx, pass, addr))) {
			publicTarget = true
		}
		return nil
	})
	if err := contractError(err); err != nil {
		return nil, err
	}
	if publicTarget {
		turn.MarkPublicRead(ctx)
	}
	return s.screenContract(ctx, handle, checked)
}

// contractAddress resolves a contract handle. Only web-sourced [EXT_ADDR_N] and user-typed
// [ADDR_N] handles are permitted; saved contacts ([CONTACT_N]), [MY_WALLET], and private
// chain-read counterparties are refused so private accounts never reach Sourcify.
func (s *toolScope) contractAddress(_ context.Context, handle string) (core.Address, error) {
	if s.privacy == nil {
		return core.Address{}, errContractHandle
	}
	if ref, ok := s.privacy.LookupExternalHandle(handle); ok {
		entry, err := s.privacy.ResolveExternal(ref)
		if err != nil || entry.Kind != vault.KindAddress || entry.SourceOrigin != vault.OriginWeb {
			return core.Address{}, errContractHandle
		}
		return entry.Address()
	}
	if ref, ok := s.privacy.LookupTrustedHandle(handle); ok {
		entry, err := s.privacy.ResolveTrusted(ref)
		if err != nil || entry.Kind != vault.KindAddress || entry.Handle == vault.MyWalletHandle {
			return core.Address{}, errContractHandle
		}
		return entry.Address()
	}
	return core.Address{}, errContractHandle
}

// screenContract writes the lookup for the model. Every name came from whoever verified the
// contract, so each passes the page screen; contract names and parameter names are wrapped
// in [DATA]...[/DATA], while canonical ABI signatures stay outside the data marker so
// contract_read can name them verbatim.
func (s *toolScope) screenContract(ctx context.Context, handle string, c abi.Checked) (json.RawMessage, error) {
	text := func(raw string) (string, error) { return s.out.webPlainText(ctx, raw) }
	named := func(raw string) (string, error) { return s.out.webText(ctx, raw) }
	out := contractResult{Contract: handle, Verified: c.Verified, Match: string(c.Source.Match), Proxy: string(c.Contract.Proxy)}
	if out.Match == "" {
		out.Match = "none"
	}
	var err error
	if out.Name, err = named(c.Source.Name); err != nil {
		return nil, err
	}
	if c.Contract.Proxy != abi.ProxyNone {
		if out.ImplementationName, err = named(c.Logic.Name); err != nil {
			return nil, err
		}
	}
	for i, f := range c.Functions {
		if i == maxContractFunctions {
			out.FunctionsTruncated = true
			break
		}
		sig, err := text(f.Signature)
		if err != nil {
			return nil, err
		}
		cf := contractFunction{Signature: sig, Mutability: f.Mutability}
		for _, in := range f.Inputs {
			name, err := named(in.Name)
			if err != nil {
				return nil, err
			}
			cf.Inputs = append(cf.Inputs, name)
		}
		out.Functions = append(out.Functions, cf)
	}
	turn.MarkWebEvidence(ctx)
	return json.Marshal(out)
}

// sourcifyFetcher adapts the Sourcify endpoint to abi.Fetcher.
type sourcifyFetcher struct{ ep *egress.SourcifyEndpoint }

func (f sourcifyFetcher) Get(ctx context.Context, relPath string) (int, []byte, error) {
	resp, err := f.ep.Get(ctx, relPath)
	if err != nil {
		return 0, nil, err
	}
	return resp.StatusCode, resp.Body, nil
}
