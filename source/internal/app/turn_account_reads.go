package app

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"slices"
	"strconv"

	"accesslayer/internal/chain/quote"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

// Ported from feat/plan-layer:internal/app/turn_account_reads.go. Amounts follow the balance
// rule of the other chain reads (DA-38, Proposed): exact for a local model, and for a hosted
// model one significant digit and an [AMT_N] reference (resultBuilder.amounts).
const (
	chainLendingPositionTool = "chain_get_lending_position"
	chainAllowancesTool      = "chain_get_allowances"
)

// aaveBaseDecimals is the unit of Aave v3 account totals: the pool's oracle base currency,
// USD with 8 decimals on the Ethereum market that the pinned protocol list mirrors. The
// protocol list does not pin it.
const aaveBaseDecimals = 8

var maxUint256 = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))

// accountApplied states the assets Go read, so the model sees the exact scope covered.
type accountApplied struct {
	Assets []string `json:"assets,omitempty"`
}

// accountTools are the read tools for the user's own lending position and token allowances.
// Each is in the catalog whenever a wallet is set and the active chain's pinned protocol
// list supports it.
func (s *toolScope) accountTools(wallet *store.WalletState) turn.Catalog {
	if wallet == nil {
		return nil
	}
	protocols, err := registry.LoadProtocols(s.rpcProfile.ChainID)
	if err != nil {
		return nil
	}
	assets := schema(`"assets":{"type":"array","items":`+symbolArgument+`,"maxItems":16}`, ``)
	var tools turn.Catalog
	if protocols.Aave != nil {
		tools = append(tools, turnTool{
			name: chainLendingPositionTool, spec: readSpec, api: s.api,
			description: "Read the user's own position in the pinned lending pool: total collateral and debt, the health factor, and the supplied and borrowed amount of each asset. Omit assets to read all supported reserve assets.",
			schema:      assets,
			execute:     s.readLendingPosition,
		})
	}
	if len(protocols.Spenders()) > 0 {
		tools = append(tools, turnTool{
			name: chainAllowancesTool, spec: readSpec, api: s.api,
			description: "Read the user's own non-zero token allowances. A known spender shows its name, and any other spender an external handle. incomplete_assets lists tokens whose older approvals are not checked yet. unchecked_assets lists tokens this read could not check and why (rate_limited, refused by the provider, unavailable). Omit assets to check all supported tokens and also unverified_tokens: allowances on tokens the app does not know, by external handle; say they are unverified and never suggest calling or trusting those tokens. unverified_history says if older approvals on such tokens were not searched.",
			schema:      assets,
			execute:     s.readAllowances,
		})
	}
	return tools
}

// accountTokens returns the registry tokens an account read covers, in registry order:
// the requested assets if any were provided, else all matching tokens. A requested ETH
// stands for WETH, the token a pool or router holds.
func accountTokens(reg registry.Registry, requested []string, keep func(registry.Token) bool) []registry.Token {
	named := slices.Clone(requested)
	if slices.Contains(named, "ETH") && !slices.Contains(named, "WETH") {
		named = append(named, "WETH")
	}
	var out []registry.Token
	for _, tok := range reg.Tokens() {
		if !tok.IsNative() && keep(tok) && (len(named) == 0 || slices.Contains(named, tok.Symbol)) {
			out = append(out, tok)
		}
	}
	return out
}

// accountChain opens the active chain for a read of the user's own wallet, verified live
// through thread.Resolver. The caller closes the runtime.
func (s *toolScope) accountChain(ctx context.Context) (*chainRuntime, registry.Protocols, core.Address, error) {
	owner, err := s.resolver().ResolveReadAccount(ctx, vault.MyWalletHandle)
	if err != nil {
		if errors.Is(err, thread.ErrWalletChanged) || errors.Is(err, thread.ErrUntrustedHandle) {
			return nil, registry.Protocols{}, core.Address{}, errAccountChanged
		}
		return nil, registry.Protocols{}, core.Address{}, err
	}
	protocols, err := registry.LoadProtocols(s.rpcProfile.ChainID)
	if err != nil {
		return nil, registry.Protocols{}, core.Address{}, err
	}
	rt, err := s.api.openChainAtProfile(ctx, s.rpcProfile.ChainID, &s.rpcProfile)
	if err != nil {
		return nil, registry.Protocols{}, core.Address{}, err
	}
	return rt, protocols, owner, nil
}

type positionRow struct {
	token              registry.Token
	supplied, borrowed core.Units
}

func (s *toolScope) parseAccountAssets(raw json.RawMessage) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var args struct {
		Assets []string `json:"assets"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	return s.resolveRequestedAssets(args.Assets)
}

func (s *toolScope) readLendingPosition(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	requested, err := s.parseAccountAssets(raw)
	if err != nil {
		return nil, err
	}
	var account quote.Account
	var rows []positionRow
	var applied accountApplied
	rt, protocols, owner, err := s.accountChain(ctx)
	if err != nil {
		return nil, err
	}
	defer rt.close()
	if protocols.Aave == nil {
		return nil, turn.RecoverableError{Code: "lending_pool_not_listed", Retry: turn.RetryNever}
	}
	head, err := rt.reader.RunPass(ctx, func(ctx context.Context, pass *read.ReadPass) error {
		pool := protocols.Aave.Pool
		if code, err := pass.Code(ctx, pool); err != nil {
			return err
		} else if len(code) == 0 {
			return turn.RecoverableError{Code: "lending_pool_not_deployed", Retry: turn.RetryNever}
		}
		var err error
		if account, err = quote.AaveAccount(ctx, pass, pool, owner); err != nil {
			return err
		}
		rows, applied = nil, accountApplied{}
		for _, tok := range accountTokens(rt.registry, requested, func(t registry.Token) bool { _, ok := protocols.Aave.Reserves[t.Symbol]; return ok }) {
			reserve := protocols.Aave.Reserves[tok.Symbol]
			applied.Assets = append(applied.Assets, tok.Symbol)
			supplied, err := quote.ERC20Balance(ctx, pass, reserve.AToken, owner)
			if err != nil {
				return err
			}
			borrowed, err := quote.ERC20Balance(ctx, pass, reserve.VariableDebtToken, owner)
			if err != nil {
				return err
			}
			if !supplied.IsZero() || !borrowed.IsZero() {
				rows = append(rows, positionRow{tok, supplied, borrowed})
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var out struct {
		Collateral   string         `json:"collateral"`
		Debt         string         `json:"debt"`
		HealthFactor string         `json:"health_factor"`
		Supplied     []string       `json:"supplied,omitempty"`
		Borrowed     []string       `json:"borrowed,omitempty"`
		Block        *uint64        `json:"block,omitempty"`
		Applied      accountApplied `json:"applied"`
		Note         string         `json:"note,omitempty"`
	}
	out.Applied = applied
	out.Block = s.out.block(head.Number)
	amounts := s.out.amounts()
	amounts.balance(account.CollateralBase.BigInt(), aaveBaseDecimals, "USD", func(v string) { out.Collateral = v })
	amounts.balance(account.DebtBase.BigInt(), aaveBaseDecimals, "USD", func(v string) { out.Debt = v })
	out.HealthFactor = s.out.healthFactor(account)
	for _, row := range rows {
		if !row.supplied.IsZero() {
			out.Supplied = append(out.Supplied, "")
			i := len(out.Supplied) - 1
			amounts.balance(row.supplied.BigInt(), row.token.Decimals, row.token.Symbol, func(v string) { out.Supplied[i] = v })
		}
		if !row.borrowed.IsZero() {
			out.Borrowed = append(out.Borrowed, "")
			i := len(out.Borrowed) - 1
			amounts.balance(row.borrowed.BigInt(), row.token.Decimals, row.token.Symbol, func(v string) { out.Borrowed[i] = v })
		}
	}
	if out.Note, err = amounts.register(ctx); err != nil {
		return nil, err
	}
	return json.Marshal(out)
}

func (s *toolScope) readAllowances(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	requested, err := s.parseAccountAssets(raw)
	if err != nil {
		return nil, err
	}
	rt, protocols, owner, err := s.accountChain(ctx)
	if err != nil {
		return nil, err
	}
	defer rt.close()
	tokens := accountTokens(rt.registry, requested, func(registry.Token) bool { return true })
	// Asking for named assets skips the scan for unlisted tokens (DA-146).
	unverified := len(requested) == 0
	res, err := s.api.readAllowancesAt(ctx, rt, protocols, owner, tokens, unverified)
	if err != nil {
		return nil, err
	}
	others := res.others
	var out struct {
		Allowances        []string `json:"allowances"`
		AssetsNotDeployed []string `json:"assets_not_deployed,omitempty"`
		IncompleteAssets  []string `json:"incomplete_assets,omitempty"`
		UnverifiedTokens  []string `json:"unverified_tokens,omitempty"`
		UnverifiedPartial bool     `json:"unverified_incomplete,omitempty"`
		// UnverifiedHistory says why older approvals on unlisted tokens were not searched:
		// not_allowed_by_provider or failed (DA-147).
		UnverifiedHistory string `json:"unverified_history,omitempty"`
		// UncheckedAssets are tokens this read could not check, each with its reason.
		UncheckedAssets []string `json:"unchecked_assets,omitempty"`
		// AllSentFound says that the walk of the wallet's own transactions found every
		// approval it sent (DA-148); OwnWalked is that walk's progress while it runs, and
		// OwnNote why it cannot cover them.
		AllSentFound bool           `json:"all_sent_approvals_found,omitempty"`
		OwnWalked    string         `json:"own_transactions_walked,omitempty"`
		OwnNote      string         `json:"own_transactions_note,omitempty"`
		Block        *uint64        `json:"block,omitempty"`
		Applied      accountApplied `json:"applied"`
		Note         string         `json:"note,omitempty"`
	}
	out.Allowances = []string{}
	out.Block = s.out.block(res.head.Number)
	out.AllSentFound = res.walk.covers()
	switch {
	case res.walk.failure != "":
		out.OwnNote = "the provider keeps no old state, so the wallet's own transactions cannot be walked"
	case res.walk.hasCode:
		out.OwnNote = "the wallet has code, so others' transactions can approve for it"
	case !out.AllSentFound:
		v := res.walk.view()
		out.OwnWalked = strconv.FormatUint(v.Walked, 10) + " of " + strconv.FormatUint(v.Transactions, 10) + ", continuing in the background"
	}
	amounts := s.out.amounts()
	for _, r := range res.tokens {
		out.Applied.Assets = append(out.Applied.Assets, r.token.Symbol)
		switch {
		case r.failure != "":
			out.UncheckedAssets = append(out.UncheckedAssets, r.token.Symbol+": "+r.failure)
			continue
		case r.notDeployed:
			out.AssetsNotDeployed = append(out.AssetsNotDeployed, r.token.Symbol)
			continue
		case !r.complete():
			out.IncompleteAssets = append(out.IncompleteAssets, r.token.Symbol)
		}
		for _, f := range r.findings {
			spender, err := s.spenderForModel(ctx, f)
			if err != nil {
				return nil, err
			}
			out.Allowances = append(out.Allowances, spender+": unlimited "+r.token.Symbol)
			if f.units.BigInt().Cmp(maxUint256) != 0 {
				i := len(out.Allowances) - 1
				amounts.balance(f.units.BigInt(), r.token.Decimals, r.token.Symbol, func(v string) { out.Allowances[i] = spender + ": " + v })
			}
		}
	}
	// Unverified tokens: by handle, with no symbol and no amount, which the token itself reports.
	if unverified {
		out.UnverifiedPartial = !others.complete()
		switch others.history {
		case "":
		case failRefused:
			out.UnverifiedHistory = "not_allowed_by_provider"
		default:
			out.UnverifiedHistory = "failed"
		}
		for _, f := range others.findings {
			spender, err := s.spenderForModel(ctx, allowanceFinding{spender: f.spender, name: spenderName(protocols, rt.registry, f.spender)})
			if err != nil {
				return nil, err
			}
			token, err := s.out.address(ctx, f.token, nil)
			if err != nil {
				return nil, err
			}
			size := "limited"
			if f.units.BigInt().Cmp(maxUint256) == 0 {
				size = "unlimited"
			}
			out.UnverifiedTokens = append(out.UnverifiedTokens, spender+": "+size+" of unverified token "+token)
		}
	}
	if out.Note, err = amounts.register(ctx); err != nil {
		return nil, err
	}
	return json.Marshal(out)
}

// spenderForModel names a spender for the model: a pinned spender by its protocol name, and
// any other spender by the handle of a chain-read address.
func (s *toolScope) spenderForModel(ctx context.Context, f allowanceFinding) (string, error) {
	if f.name != "" {
		return f.name, nil
	}
	return s.out.address(ctx, f.spender, nil)
}
