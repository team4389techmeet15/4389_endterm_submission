package app

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"sort"
	"strings"

	"accesslayer/internal/chain/abi"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/turn"
)

// contract_read calls a view function of a contract with eth_call at a verified block
// (docs/design/contract-calls.md, section 7; DA-65). The contract must be one that
// contract_lookup's checks verify: Go encodes the call from that verified ABI with
// go-ethereum's encoder (DA-64), so the model names a function and gives each argument as a
// handle, a pinned name or a plain number, and never writes calldata. What the contract
// returns is chain data from code someone else wrote, so it is screened like page text: an
// address becomes a pinned name or an [EXT_ADDR_N], and text is screened.
const contractReadTool = "contract_read"

const maxReadArgs = 8

var (
	errReadPrivate = deniedError{code: "private_argument",
		message: "In this chat, reads that name your accounts or contacts use chain_get_balance and chain_get_allowances, which keep amounts as references."}
	errNotVerified = turn.RecoverableError{Code: "not_verified", Retry: turn.RetryNever,
		Data: "Sourcify holds no verified source for this exact code, so Go has no ABI to call it with."}
	errNotView = turn.RecoverableError{Code: "not_view", Retry: turn.RetryNever,
		Data: "That function can change state. Only view and pure functions can be read."}
	errNoFunction = turn.RecoverableError{Code: "function_unknown", Retry: turn.RetryFixArguments,
		Data: "The verified ABI holds no function of that name, or several. Use the exact signature from contract_lookup."}
	errBadArgument = turn.RecoverableError{Code: "argument_invalid", Retry: turn.RetryFixArguments,
		Data: "Give one argument per input: an address as a handle or pinned name (never as 0x hex), an integer in decimal, true or false, or 0x hex for fixed bytes."}
	errUnsupportedType = turn.RecoverableError{Code: "type_unsupported", Retry: turn.RetryNever,
		Data: "This version reads only functions whose inputs and outputs are addresses, integers, bools, fixed bytes or text."}
	errCallReverted = turn.RecoverableError{Code: "call_reverted", Retry: turn.RetryNever,
		Data: "The contract reverted the call."}
)

const (
	contractTarget = `{"type":"string","pattern":"^(\\[(?:EXT_)?ADDR_[1-9][0-9]*\\]|[a-z][a-z0-9_.]{1,39}|[A-Za-z][A-Za-z0-9]{1,11})$","maxLength":64}`
	functionArg    = `{"type":"string","pattern":"^[A-Za-z_$][A-Za-z0-9_$]*(\\([a-z0-9,\\[\\]()]*\\))?$","maxLength":200}`
	readArg        = `{"type":"string","pattern":"^(\\[(?:MY_WALLET|(?:EXT_)?ADDR_[1-9][0-9]*|CONTACT_[1-9][0-9]*)\\]|[a-z][a-z0-9_.]{1,39}|[A-Za-z][A-Za-z0-9]{1,11}|-?[0-9]{1,78}|true|false|0x[0-9a-fA-F]{2,64})$","maxLength":80}`
)

// pinnedContracts names the pinned contracts and listed tokens of the active network, so the
// model can name them without an address.
func (s *toolScope) pinnedContracts() map[string]core.Address {
	out := map[string]core.Address{}
	if reg, err := registry.Load(s.rpcProfile.ChainID); err == nil {
		for _, t := range reg.Tokens() {
			if !t.IsNative() {
				out[t.Symbol] = t.Address
			}
		}
	}
	p, err := registry.LoadProtocols(s.rpcProfile.ChainID)
	if err != nil {
		return out
	}
	add := func(name string, a core.Address) {
		if !a.IsZero() {
			out[name] = a
		}
	}
	add("weth", p.WETH)
	add("ens.universal_resolver", p.ENSUniversalResolver)
	if u := p.UniswapV3; u != nil {
		add("uniswap_v3.router02", u.Router02)
		add("uniswap_v3.quoter_v2", u.QuoterV2)
		add("uniswap_v3.factory", u.Factory)
	}
	if u := p.UniswapV2; u != nil {
		add("uniswap_v2.router02", u.Router02)
		add("uniswap_v2.factory", u.Factory)
	}
	if a := p.Aave; a != nil {
		add("aave_v3.pool", a.Pool)
	}
	if l := p.Lido; l != nil {
		add("lido.steth", l.StETH)
		add("lido.wsteth", l.WstETH)
	}
	if r := p.RocketPool; r != nil {
		add("rocket_pool.storage", r.Storage)
		add("rocket_pool.deposit_pool", r.DepositPool)
	}
	return out
}

func pinnedNames(m map[string]core.Address) string {
	names := make([]string, 0, len(m))
	for n := range m {
		names = append(names, n)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

func (s *toolScope) contractReadTool() turnTool {
	return turnTool{
		name: contractReadTool, spec: contractSpec, api: s.api,
		description: "Call a view function of a verified contract at the current block. Pass contract as an address handle or pinned name from contract_lookup, function by name or signature, and args as handle/pinned name, decimal integer, bool, or 0x fixed bytes.",
		schema: schema(`"contract":`+contractTarget+`,"function":`+functionArg+
			`,"args":{"type":"array","items":`+readArg+`,"maxItems":8}`, `"contract","function"`),
		extract: s.extractContractReadFields,
		execute: s.readContract,
	}
}

type readOutput struct {
	Name  string `json:"name,omitempty"`
	Type  string `json:"type"`
	Value any    `json:"value"`
	// Cut says returned text was cut to the turn's page text left.
	Cut bool `json:"cut,omitempty"`
}

func (s *toolScope) readContract(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	var args struct {
		Contract, Function string
		Args               []string
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	if len(args.Args) > maxReadArgs {
		return nil, errBadArgument
	}
	pinned := s.pinnedContracts()
	handle := strings.TrimSpace(args.Contract)
	target, err := s.contractAddressOrPinned(ctx, handle, pinned)
	if err != nil {
		return nil, err
	}
	_, targetPinned := lookupPinned(pinned, handle)
	argsPublic := true
	// Each argument is resolved by Go. In a hosted chat an argument may not name the user's
	// accounts or contacts: their reads keep amounts as references through the chain tools.
	texts := make([]string, len(args.Args))
	for i, a := range args.Args {
		a = strings.TrimSpace(a)
		switch {
		case strings.HasPrefix(a, "0x") && len(a) == 42:
			// An address is never written out: it comes from a handle or a pinned name.
			return nil, errBadArgument
		case a == "true", a == "false", integerArg(a), strings.HasPrefix(a, "0x"):
			texts[i] = a
		default:
			addr, private, err := s.argumentAddress(ctx, a, pinned)
			if err != nil {
				return nil, err
			}
			if private && s.out.refusesPrivateArguments() {
				return nil, errReadPrivate
			}
			if _, ok := lookupPinned(pinned, a); !ok {
				argsPublic = false
			}
			texts[i] = addr.LowerHex()
		}
	}
	if targetPinned && argsPublic {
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

	var outs []abi.Output
	publicRead := targetPinned && argsPublic
	_, err = rt.reader.RunPass(ctx, func(ctx context.Context, pass *read.ReadPass) error {
		checked, err := s.checkContract(ctx, pass, fetcher, target)
		if err != nil {
			return err
		}
		if !checked.Verified {
			return errNotVerified
		}
		if !publicRead && argsPublic && (checked.Source.Match == abi.MatchFactory || s.isPinnedFactoryPool(ctx, pass, target)) {
			publicRead = true
		}
		fn, err := abi.View(checked.Logic.ABI, strings.TrimSpace(args.Function))
		if err != nil {
			return err
		}
		data, err := abi.EncodeView(checked.Logic.ABI, fn, texts)
		if err != nil {
			return err
		}
		ret, err := pass.CallContract(ctx, target, data)
		if errors.Is(err, read.ErrReverted) {
			return errCallReverted
		}
		if err != nil {
			return err
		}
		outs, err = abi.DecodeView(checked.Logic.ABI, fn, ret)
		return err
	})
	if err := contractError(err); err != nil {
		return nil, err
	}
	if publicRead {
		turn.MarkPublicRead(ctx)
	}
	return s.screenOutputs(ctx, outs, pinned)
}

func (s *toolScope) pinnedFactories() abi.Factories {
	var f abi.Factories
	if p, err := registry.LoadProtocols(s.rpcProfile.ChainID); err == nil {
		if p.UniswapV3 != nil {
			f.UniswapV3 = p.UniswapV3.Factory
		}
		if p.UniswapV2 != nil {
			f.UniswapV2 = p.UniswapV2.Factory
		}
	}
	return f
}

func (s *toolScope) isPinnedFactoryPool(ctx context.Context, pass *read.ReadPass, addr core.Address) bool {
	_, ok, err := abi.CheckFactoryPool(ctx, pass, s.pinnedFactories(), addr)
	return err == nil && ok
}

// checkContract checks a contract with Sourcify and, when Sourcify holds no verified source,
// as a pool or pair that a pinned Uniswap factory names (abi.CheckFactoryPool).
func (s *toolScope) checkContract(ctx context.Context, pass *read.ReadPass, fetcher abi.Fetcher, addr core.Address) (abi.Checked, error) {
	checked, err := abi.Check(ctx, pass, fetcher, s.rpcProfile.ChainID, addr)
	if err != nil || checked.Verified {
		return checked, err
	}
	pool, ok, err := abi.CheckFactoryPool(ctx, pass, s.pinnedFactories(), addr)
	if err != nil || !ok {
		return checked, err
	}
	return pool, nil
}

// contractError maps a lookup or read failure to the result the model reads.
func contractError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, abi.ErrNoCode):
		return errNotAContract
	case errors.Is(err, abi.ErrProxyUnsupported):
		return errProxyUnsupported
	case errors.Is(err, abi.ErrCodeDiffers):
		return errCodeDiffers
	case errors.Is(err, abi.ErrSourcifyUnavailable):
		logCause("contract lookup", err)
		return errSourcifyUnavailable
	case errors.Is(err, abi.ErrNotView):
		return errNotView
	case errors.Is(err, abi.ErrNoFunction):
		return errNoFunction
	case errors.Is(err, abi.ErrUnsupportedType):
		return errUnsupportedType
	case errors.Is(err, abi.ErrBadArgument):
		return errBadArgument
	}
	return err
}

func integerArg(a string) bool {
	if strings.HasPrefix(a, "-") {
		a = a[1:]
	}
	return a != "" && strings.Trim(a, "0123456789") == ""
}

// lookupPinned resolves a pinned contract or listed token symbol, checking exact case
// first and falling back to case-insensitive match so symbols like stETH, wstETH, rETH,
// or USDC resolve cleanly regardless of case.
func lookupPinned(pinned map[string]core.Address, v string) (core.Address, bool) {
	if a, ok := pinned[v]; ok {
		return a, true
	}
	for name, a := range pinned {
		if strings.EqualFold(name, v) {
			return a, true
		}
	}
	return core.Address{}, false
}

// contractAddressOrPinned resolves a contract by pinned name or handle.
func (s *toolScope) contractAddressOrPinned(ctx context.Context, v string, pinned map[string]core.Address) (core.Address, error) {
	if a, ok := lookupPinned(pinned, v); ok {
		return a, nil
	}
	return s.contractAddress(ctx, v)
}

// argumentAddress resolves an address argument. private is false only for pinned protocol
// names; user accounts, contacts, and external handles ([EXT_ADDR_N]) are all marked private
// so strict privacy modes refuse 1-hop counterparty reads via contract_read.
func (s *toolScope) argumentAddress(ctx context.Context, v string, pinned map[string]core.Address) (core.Address, bool, error) {
	if a, ok := lookupPinned(pinned, v); ok {
		return a, false, nil
	}
	if s.privacy == nil {
		return core.Address{}, false, errBadArgument
	}
	if ref, ok := s.privacy.LookupExternalHandle(v); ok {
		entry, err := s.privacy.ResolveExternal(ref)
		if err == nil {
			if a, err := entry.Address(); err == nil {
				return a, true, nil
			}
		}
		return core.Address{}, false, errBadArgument
	}
	a, err := s.resolver().ResolveReadAccount(ctx, v)
	if err != nil {
		return core.Address{}, false, errBadArgument
	}
	return a, true, nil
}

// screenOutputs writes the decoded values for the model.
func (s *toolScope) screenOutputs(ctx context.Context, outs []abi.Output, pinned map[string]core.Address) (json.RawMessage, error) {
	names := map[core.Address]string{}
	for n, a := range pinned {
		names[a] = n
	}
	screened := make([]readOutput, len(outs))
	// TOB-12: while amounts are hidden, a returned integer may be the user's balance or
	// position, so the model gets an [AMT_N] handle for it and no digits.
	amounts := s.out.amounts()
	hidden := s.out.hidesCalcAmounts()
	for i, o := range outs {
		name, err := s.out.webText(ctx, o.Name)
		if err != nil {
			return nil, err
		}
		screened[i] = readOutput{Name: name, Type: o.Type}
		r := &screened[i]
		switch {
		case o.Address != nil:
			switch n, ok := names[*o.Address]; {
			case o.Address.IsZero():
				r.Value = "none (the zero address)"
			case ok:
				r.Value = n
			default:
				if r.Value, err = s.out.webPlainText(ctx, o.Address.Checksum()); err != nil {
					return nil, err
				}
			}
		case o.Int != nil && hidden && o.Type != "uint8" && o.Type != "int8":
			// An 8-bit value is a type field such as decimals, not an amount. An external
			// handle never becomes a draft amount (amount_not_typed).
			amounts.signed(o.Int, 0, "units", func(v string) { r.Value = v })
		case o.Int != nil:
			r.Value = o.Int.String()
		case o.Bool != nil:
			r.Value = *o.Bool
		case o.Bytes != nil && hidden:
			// Bytes can pack any value, an amount included, and no handle kind stands for them.
			r.Value = "withheld while amounts are hidden"
		case o.Bytes != nil:
			r.Value = "0x" + hex.EncodeToString(o.Bytes)
		case o.Text != nil:
			// Text a contract returns is web text, and it counts toward the turn's page text
			// (DA-67): it is cut to what is left before the screen reads it.
			text, cut := s.spendPageText(*o.Text)
			r.Cut = cut
			if r.Value, err = s.out.webText(ctx, text); err != nil {
				return nil, err
			}
		}
	}
	note, err := amounts.register(ctx)
	if err != nil {
		return nil, err
	}
	turn.MarkWebEvidence(ctx)
	return json.Marshal(struct {
		Outputs []readOutput `json:"outputs"`
		Note    string       `json:"note,omitempty"`
	}{screened, note})
}

// sourcify returns the Sourcify fetcher of the app, or the test override.
func (s *toolScope) sourcify(ctx context.Context) (abi.Fetcher, func(), error) {
	if s.api.sourcifyOverride != nil {
		return s.api.sourcifyOverride, func() {}, nil
	}
	tor, err := s.api.torSOCKS(ctx, s.api.serviceSnapshot(ctx))
	if err != nil {
		return nil, nil, err
	}
	ep, err := egress.NewSourcifyEndpoint(egress.SourcifyEndpointConfig{Journal: s.api.journal, TorSOCKS: tor})
	if err != nil {
		return nil, nil, err
	}
	return sourcifyFetcher{ep}, ep.Close, nil
}

// listedAddressRe finds the addresses that the screen left visible in the user's text: only
// a contract the app lists stays a plain address (ScreenChainAddress).
var listedAddressRe = regexp.MustCompile(`0x[0-9a-fA-F]{40}`)

// listedContractsLine is the [Environment] block's listed_contracts line: each contract the
// app lists that the user's text names by its address, with the names the tools take for
// it, such as "listed_contracts: 0x1c7D…7238 is USDC". The tools take no plain address, so
// without it the model cannot tell that the address and the name are one contract. It is ""
// when the text names none.
func (s *toolScope) listedContractsLine() string {
	pinned := s.pinnedContracts()
	var parts []string
	seen := map[core.Address]bool{}
	for _, m := range listedAddressRe.FindAllString(s.screened, -1) {
		addr, err := core.ParseAddress(m)
		if err != nil || seen[addr] {
			continue
		}
		seen[addr] = true
		var names []string
		for name, a := range pinned {
			if a == addr {
				names = append(names, name)
			}
		}
		if len(names) == 0 {
			continue
		}
		sort.Strings(names)
		parts = append(parts, addr.Checksum()+" is "+strings.Join(names, " or "))
	}
	if len(parts) == 0 {
		return ""
	}
	return "listed_contracts: " + strings.Join(parts, "; ")
}
