package app

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"time"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/price"
	"accesslayer/internal/chain/quote"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/turn"
)

// Aave V3 call drafts on the mainnet copy (step 3 of the lead's review of PR #22, Proposal
// DA-98). The Anvil protocol list pins the pool and its reserves. A supply and a repay are
// the exact approval and the spend as one batch; the engine adds the revoke after a repay,
// which can take less than its approval. A withdrawal and a borrow are single calls. Every
// builder sets the beneficiary to the sender, so no argument names one.

// minBorrowHealth is the lowest health factor, with 18 decimals, that a borrow or collateral
// withdrawal (while debt exists) may leave.
var minBorrowHealth = new(big.Int).Mul(big.NewInt(15), new(big.Int).Exp(big.NewInt(10), big.NewInt(17), nil))

func hasAave(p registry.Protocols) bool { return p.Aave != nil && len(p.Aave.Reserves) > 0 }

// aaveAssets lists the reserves an action takes; borrow lists every reserve with borrowing enabled.
func aaveAssets(borrow bool) func(registry.Protocols) []string {
	return func(p registry.Protocols) []string {
		if p.Aave == nil {
			return nil
		}
		var out []string
		for symbol, r := range p.Aave.Reserves {
			if borrow && !r.BorrowingEnabled {
				continue
			}
			out = append(out, symbol)
		}
		slices.Sort(out)
		return out
	}
}

// aaveToken returns the listed token and reserve of an Aave asset argument.
func aaveToken(chainID core.ChainID, p registry.Protocols, symbol string) (registry.Token, registry.AaveReserve, error) {
	reg, err := registry.Load(chainID)
	if err != nil {
		return registry.Token{}, registry.AaveReserve{}, err
	}
	tok, ok := reg.BySymbol(symbol)
	reserve, listed := p.Aave.Reserves[symbol]
	if !ok || !listed {
		return registry.Token{}, registry.AaveReserve{}, turn.RecoverableError{Code: "unsupported_asset", Data: map[string]any{"assets": aaveAssets(false)(p)}}
	}
	return tok, reserve, nil
}

func init() {
	actionTable["aave_supply"] = aaveAction("aave_supply supplies an asset to Aave", false, buildAaveSupply)
	actionTable["aave_withdraw"] = aaveAction("aave_withdraw withdraws a supplied asset", false, buildAaveWithdraw)
	actionTable["aave_borrow"] = aaveAction("aave_borrow borrows an asset at the variable rate", true, buildAaveBorrow)
	actionTable["aave_repay"] = aaveAction("aave_repay repays a variable-rate debt", false, buildAaveRepay)
}

type aaveBuild func(ctx context.Context, s *toolScope, env paymentEnv, p registry.Protocols, tok registry.Token, reserve registry.AaveReserve, amount core.Units) (builtAction, error)

func aaveAction(help string, borrow bool, f aaveBuild) actionSpec {
	return actionSpec{
		help: help, fields: []string{"asset", "amount", "health"}, assets: aaveAssets(borrow), supported: hasAave,
		build: func(ctx context.Context, s *toolScope, env paymentEnv, p registry.Protocols, args actionArgs) (builtAction, string, error) {
			tok, reserve, err := aaveToken(env.profile.ChainID, p, args.Asset)
			if err != nil {
				return builtAction{}, "", err
			}
			cond, err := parseHealthCond(args.HealthOp, args.HealthFactor)
			if err != nil {
				return builtAction{}, "", err
			}
			if cond != nil {
				if s.out != nil && s.api != nil && s.api.store != nil {
					// The threshold probes a hidden health factor even when the action amount is literal.
					if err := s.out.chargeProbe(ctx, s.api.store, "", tok.Symbol, ""); err != nil {
						return builtAction{}, "", err
					}
				}
				if err := s.checkAaveHealthCond(ctx, env, p, cond); err != nil {
					return builtAction{}, "", err
				}
			}
			amount, handle, err := s.actionAmount(ctx, args.Amount, tok.Symbol, tok.Decimals)
			if err != nil {
				return builtAction{}, "", err
			}
			built, err := f(ctx, s, env, p, tok, reserve, amount)
			if err != nil {
				return builtAction{}, "", err
			}
			built.Asset, built.Amount, built.Health = tok.Symbol, amount.FormatDecimals(tok.Decimals), cond
			return built, handle, nil
		},
	}
}

func buildAaveSupply(_ context.Context, _ *toolScope, env paymentEnv, p registry.Protocols, tok registry.Token, reserve registry.AaveReserve, amount core.Units) (builtAction, error) {
	approve, err := build.Approve(env.profile.ChainID, env.sender, tok.Address, p.Aave.Pool, amount)
	if err != nil {
		return builtAction{}, err
	}
	supply, err := build.AaveSupply(env.profile.ChainID, env.sender, p.Aave.Pool, tok.Address, amount)
	if err != nil {
		return builtAction{}, err
	}
	n := amount.BigInt()
	// The aToken balance is a scaled amount, so a mint may show 1 unit less.
	return builtAction{
		Calls: []chain.Payload{approve, supply},
		Expected: execution.ExpectedEffects{Credits: []sim.ExpectedCredit{{Token: reserve.AToken, Amount: lessOne(new(big.Int).Set(n))}},
			Debits: []execution.TokenDebit{{Token: tok.Address, Amount: n}}},
		Sends: []callAmount{{n, tok.Decimals, tok.Symbol}}, Receives: []callAmount{{n, tok.Decimals, "a" + tok.Symbol}},
	}, nil
}

func buildAaveWithdraw(ctx context.Context, s *toolScope, env paymentEnv, p registry.Protocols, tok registry.Token, reserve registry.AaveReserve, amount core.Units) (builtAction, error) {
	if err := s.checkWithdrawHealth(ctx, env, p, tok, amount.BigInt()); err != nil {
		return builtAction{}, err
	}
	withdraw, err := build.AaveWithdraw(env.profile.ChainID, env.sender, p.Aave.Pool, tok.Address, amount, false)
	if err != nil {
		return builtAction{}, err
	}
	n := amount.BigInt()
	return builtAction{
		Calls: []chain.Payload{withdraw},
		Expected: execution.ExpectedEffects{Credits: []sim.ExpectedCredit{{Token: tok.Address, Amount: n}},
			Debits: []execution.TokenDebit{{Token: reserve.AToken, Amount: new(big.Int).Add(n, big.NewInt(1))}}},
		Sends: []callAmount{{n, tok.Decimals, "a" + tok.Symbol}}, Receives: []callAmount{{n, tok.Decimals, tok.Symbol}},
	}, nil
}

func buildAaveBorrow(ctx context.Context, s *toolScope, env paymentEnv, p registry.Protocols, tok registry.Token, _ registry.AaveReserve, amount core.Units) (builtAction, error) {
	if err := s.checkBorrowHealth(ctx, env, p, tok, amount.BigInt()); err != nil {
		return builtAction{}, err
	}
	borrow, err := build.AaveBorrow(env.profile.ChainID, env.sender, p.Aave.Pool, tok.Address, amount)
	if err != nil {
		return builtAction{}, err
	}
	n := amount.BigInt()
	return builtAction{
		Calls:    []chain.Payload{borrow},
		Expected: execution.ExpectedEffects{Credits: []sim.ExpectedCredit{{Token: tok.Address, Amount: n}}},
		Sends:    []callAmount{}, Receives: []callAmount{{n, tok.Decimals, tok.Symbol}},
	}, nil
}

func buildAaveRepay(_ context.Context, _ *toolScope, env paymentEnv, p registry.Protocols, tok registry.Token, reserve registry.AaveReserve, amount core.Units) (builtAction, error) {
	approve, err := build.Approve(env.profile.ChainID, env.sender, tok.Address, p.Aave.Pool, amount)
	if err != nil {
		return builtAction{}, err
	}
	repay, err := build.AaveRepay(env.profile.ChainID, env.sender, p.Aave.Pool, tok.Address, amount, false)
	if err != nil {
		return builtAction{}, err
	}
	n := amount.BigInt()
	// The repay burns the sender's debt tokens, which shows as a Transfer from the sender.
	return builtAction{
		Calls: []chain.Payload{approve, repay},
		Expected: execution.ExpectedEffects{Debits: []execution.TokenDebit{{Token: tok.Address, Amount: n},
			{Token: reserve.VariableDebtToken, Amount: new(big.Int).Add(n, big.NewInt(1))}}},
		Sends: []callAmount{{n, tok.Decimals, tok.Symbol}}, Receives: []callAmount{},
	}, nil
}

// checkBorrowHealth refuses a borrow that would leave the account's health factor below 1.5:
// the collateral at its liquidation threshold over the debt with the borrow added, in the
// pool's base currency (8-decimal USD on Ethereum mainnet/forks), priced via Aave's oracle
// at the same verified block.
func (s *toolScope) checkBorrowHealth(ctx context.Context, env paymentEnv, p registry.Protocols, tok registry.Token, n *big.Int) error {
	account, price, err := s.api.aaveBorrowSnapshot(ctx, env.profile.ChainID, env.sender, p, tok.Address)
	if errors.Is(err, errAavePriceStale) {
		return failAavePriceStale
	}
	if err != nil {
		return s.simulationFailure(ctx, err)
	}
	health := borrowHealth(account, n, tok.Decimals, price.BigInt())
	if health.Cmp(minBorrowHealth) < 0 {
		data := map[string]string{"minimum": "1.5"}
		if s.out == nil || !s.out.hidesCalcAmounts() {
			data["health_factor_after"] = formatRatio(health)
		}
		return turn.RecoverableError{Code: "health_factor_low", Data: data}
	}
	return nil
}

// checkWithdrawHealth refuses a withdrawal while debt is open if the withdrawn reserve is
// enabled as collateral and the projected post-withdrawal health factor would fall below
// 1.5 (minBorrowHealth), using the reserve's own liquidation threshold and Aave oracle price.
func (s *toolScope) checkWithdrawHealth(ctx context.Context, env paymentEnv, p registry.Protocols, tok registry.Token, n *big.Int) error {
	account, state, err := s.api.aaveWithdrawSnapshot(ctx, env.profile.ChainID, env.sender, p, tok.Address)
	if errors.Is(err, errAavePriceStale) {
		return failAavePriceStale
	}
	if err != nil {
		return s.simulationFailure(ctx, err)
	}
	if account.DebtBase.IsZero() || !state.UsingAsCollateral || state.LiquidationThreshold.IsZero() {
		return nil
	}
	health := withdrawHealth(account, n, tok.Decimals, state.AssetPriceBase.BigInt(), state.LiquidationThreshold.BigInt())
	if health.Cmp(minBorrowHealth) < 0 {
		data := map[string]string{"minimum": "1.5"}
		if s.out == nil || !s.out.hidesCalcAmounts() {
			data["health_factor_after"] = formatRatio(health)
		}
		return turn.RecoverableError{Code: "health_factor_low", Data: data}
	}
	return nil
}

// withdrawHealth is the health factor (18 decimals) after withdrawing n base units of a
// collateral reserve at price (8-decimal USD per whole token) and reserveLT (basis points).
// Withdrawn USD value rounds up conservatively.
func withdrawHealth(a quote.Account, n *big.Int, decimals uint8, price, reserveLT *big.Int) *big.Int {
	debt := a.DebtBase.BigInt()
	if debt.Sign() == 0 {
		return new(big.Int).Set(maxUint256)
	}
	scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil)
	num := new(big.Int).Mul(n, price)
	num.Add(num, new(big.Int).Sub(scale, big.NewInt(1)))
	withdrawn := num.Div(num, scale)
	if withdrawn.Cmp(a.CollateralBase.BigInt()) >= 0 {
		return new(big.Int)
	}
	before := new(big.Int).Mul(a.CollateralBase.BigInt(), a.LiquidationThreshold.BigInt())
	removed := new(big.Int).Mul(withdrawn, reserveLT)
	weighted := new(big.Int).Sub(before, removed)
	if weighted.Sign() <= 0 {
		return new(big.Int)
	}
	weighted.Mul(weighted, wei18)
	weighted.Div(weighted, big.NewInt(10_000))
	return weighted.Div(weighted, debt)
}

// borrowHealth is the health factor, with 18 decimals, after borrowing n base units of a token
// with the given decimals at price (base currency units per whole token). Borrowed base value
// rounds up conservatively.
func borrowHealth(a quote.Account, n *big.Int, decimals uint8, price *big.Int) *big.Int {
	scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil)
	num := new(big.Int).Mul(n, price)
	num.Add(num, new(big.Int).Sub(scale, big.NewInt(1)))
	borrow := num.Div(num, scale)
	debt := new(big.Int).Add(a.DebtBase.BigInt(), borrow)
	if debt.Sign() == 0 {
		return new(big.Int).Set(maxUint256)
	}
	limit := new(big.Int).Mul(a.CollateralBase.BigInt(), a.LiquidationThreshold.BigInt())
	limit.Mul(limit, wei18)
	limit.Div(limit, big.NewInt(10_000))
	return limit.Div(limit, debt)
}

// formatRatio shows an 18-decimal ratio with two decimals, rounded down.
func formatRatio(v *big.Int) string {
	u, err := core.UnitsFromBigInt(new(big.Int).Mul(new(big.Int).Div(v, big.NewInt(1e16)), big.NewInt(1e16)))
	if err != nil {
		return "many"
	}
	return u.FormatDecimals(18)
}

// checkAaveHealthCond reads the sender's Aave health factor and checks the user's condition.
// Aave reports the largest uint256 for an account without debt; that is no value here.
func (s *toolScope) checkAaveHealthCond(ctx context.Context, env paymentEnv, p registry.Protocols, cond *healthCond) error {
	factor, err := s.api.aaveHealthFactor(ctx, env.profile.ChainID, env.sender, p)
	if errors.Is(err, errAavePriceStale) {
		return failAavePriceStale
	}
	if err != nil {
		return s.simulationFailure(ctx, err)
	}
	err = checkHealthCond(cond, "Aave", factor)
	var rec turn.RecoverableError
	if errors.As(err, &rec) && rec.Code == "condition_not_met" && s.out != nil && s.out.hidesCalcAmounts() {
		return turn.RecoverableError{Code: "condition_not_met", Data: map[string]string{
			"venue": "Aave", "condition": healthOps[cond.Op] + " " + cond.Limit, "result": "Nothing was sent."}}
	}
	return err
}

// aaveHealthFactor reads owner's Aave health factor (1e18 scale), or nil without debt.
func (a *API) aaveHealthFactor(ctx context.Context, chainID core.ChainID, owner core.Address, p registry.Protocols) (*big.Int, error) {
	account, err := a.aaveAccountState(ctx, chainID, owner, p)
	if err != nil {
		return nil, err
	}
	if account.DebtBase.IsZero() {
		return nil, nil
	}
	return account.HealthFactor.BigInt(), nil
}

func (a *API) aaveAccountState(ctx context.Context, chainID core.ChainID, owner core.Address, p registry.Protocols) (quote.Account, error) {
	var account quote.Account
	if err := a.readCallChain(ctx, chainID, owner, func(ctx context.Context, pass *read.ReadPass) error {
		var err error
		account, err = quote.AaveAccount(ctx, pass, p.Aave.Pool, owner)
		if err != nil || account.DebtBase.IsZero() {
			return err
		}
		return checkAavePriceFresh(ctx, pass, p)
	}); err != nil {
		return quote.Account{}, err
	}
	return account, nil
}

func (a *API) aaveBorrowSnapshot(ctx context.Context, chainID core.ChainID, owner core.Address, p registry.Protocols, asset core.Address) (quote.Account, core.Units, error) {
	var (
		account quote.Account
		price   core.Units
	)
	if err := a.readCallChain(ctx, chainID, owner, func(ctx context.Context, pass *read.ReadPass) error {
		var err error
		price = core.Units{}
		account, err = quote.AaveAccount(ctx, pass, p.Aave.Pool, owner)
		if err != nil {
			return err
		}
		price, err = quote.AaveAssetPrice(ctx, pass, p.Aave.Pool, asset)
		if err != nil {
			return err
		}
		return checkAavePriceFresh(ctx, pass, p)
	}); err != nil {
		return quote.Account{}, core.Units{}, err
	}
	return account, price, nil
}

// errAavePriceStale marks an Aave health check whose prices may be stale. The account's
// health factor prices every collateral and debt reserve with the pool's oracle, which
// forwards its sources' last answers with no age check (DA-129). So every borrow, and every
// collateral withdrawal while debt is open, first reads the pinned Chainlink ETH/USD feed at
// the same block with its heartbeat: a stale, missing or broken feed fails closed. Only the
// feed's own failures count; an RPC failure or a reorg keeps its own error.
var errAavePriceStale = errors.New("app: Aave price is not current")

func checkAavePriceFresh(ctx context.Context, pass *read.ReadPass, p registry.Protocols) error {
	if p.ETHUSD == nil {
		return errAavePriceStale
	}
	_, err := price.Read(ctx, pass, *p.ETHUSD, price.Block{Number: pass.Head.Number, Hash: pass.Head.Hash.Hex(),
		Time: time.Unix(int64(pass.Head.TimeUnix), 0).UTC()})
	for _, feedErr := range []error{price.ErrNoFeed, price.ErrFeedMissing, price.ErrFeedMismatch, price.ErrBadRound, price.ErrStale,
		price.ErrFuture, price.ErrOutOfRange} {
		if errors.Is(err, feedErr) {
			logCause("aave price freshness", err)
			return fmt.Errorf("%w: %w", errAavePriceStale, err)
		}
	}
	return err
}

func (a *API) aaveWithdrawSnapshot(ctx context.Context, chainID core.ChainID, owner core.Address, p registry.Protocols, asset core.Address) (quote.Account, quote.AaveWithdrawState, error) {
	var (
		account quote.Account
		state   quote.AaveWithdrawState
	)
	if err := a.readCallChain(ctx, chainID, owner, func(ctx context.Context, pass *read.ReadPass) error {
		var err error
		state = quote.AaveWithdrawState{}
		account, err = quote.AaveAccount(ctx, pass, p.Aave.Pool, owner)
		if err != nil || account.DebtBase.IsZero() {
			return err
		}
		state, err = quote.AaveReserveWithdrawState(ctx, pass, p.Aave.Pool, asset, owner)
		if err != nil || !state.UsingAsCollateral || state.LiquidationThreshold.IsZero() {
			return err
		}
		return checkAavePriceFresh(ctx, pass, p)
	}); err != nil {
		return quote.Account{}, quote.AaveWithdrawState{}, err
	}
	return account, state, nil
}

// recheckAaveHealth checks an Aave draft's health factor condition and, for aave_borrow
// and aave_withdraw (when debt exists and the reserve is used as collateral), the
// mandatory 1.5 post-action health floor again at approval in one pinned read pass.
func (a *API) recheckAaveHealth(ctx context.Context, cd *callDraft) error {
	p, err := registry.LoadProtocols(cd.ChainID)
	if err != nil || !hasAave(p) {
		return NewError("condition_unavailable", "The health factor could not be checked again. Nothing was sent.")
	}
	var (
		account     quote.Account
		borrowPrice core.Units
		ws          quote.AaveWithdrawState
		tok         registry.Token
		n           *big.Int
	)
	switch cd.Action {
	case "aave_borrow", "aave_withdraw":
		tok, _, err = aaveToken(cd.ChainID, p, cd.Asset)
		if err != nil {
			return NewError("condition_unavailable", "The health factor could not be checked again. Nothing was sent.")
		}
		n, err = decimalToBase(cd.Amount, tok.Decimals)
		if err != nil || n.Sign() <= 0 {
			return NewError("condition_unavailable", "The health factor could not be checked again. Nothing was sent.")
		}
		if cd.Action == "aave_borrow" {
			account, borrowPrice, err = a.aaveBorrowSnapshot(ctx, cd.ChainID, cd.Owner, p, tok.Address)
		} else {
			account, ws, err = a.aaveWithdrawSnapshot(ctx, cd.ChainID, cd.Owner, p, tok.Address)
		}
	default:
		account, err = a.aaveAccountState(ctx, cd.ChainID, cd.Owner, p)
	}
	if err != nil {
		return NewError("condition_unavailable", "The health factor could not be checked again. Nothing was sent.")
	}
	if cd.Health != nil {
		var factor *big.Int
		if !account.DebtBase.IsZero() {
			factor = account.HealthFactor.BigInt()
		}
		c := *cd.Health
		if err := checkHealthCond(&c, "Aave", factor); err != nil {
			return NewError("condition_not_met", fmt.Sprintf("Your health factor is now %s, not %s %s. The wallet was not opened.", c.Seen, healthOps[c.Op], c.Limit))
		}
	}
	var health *big.Int
	switch {
	case cd.Action == "aave_borrow":
		health = borrowHealth(account, n, tok.Decimals, borrowPrice.BigInt())
	case cd.Action == "aave_withdraw" && !account.DebtBase.IsZero() && ws.UsingAsCollateral && !ws.LiquidationThreshold.IsZero():
		health = withdrawHealth(account, n, tok.Decimals, ws.AssetPriceBase.BigInt(), ws.LiquidationThreshold.BigInt())
	}
	if health != nil && health.Cmp(minBorrowHealth) < 0 {
		verb := "Borrowing"
		if cd.Action == "aave_withdraw" {
			verb = "Withdrawing"
		}
		return NewError("health_factor_low", fmt.Sprintf("%s now would leave your health factor at %s, below the 1.5 minimum. The wallet was not opened.", verb, formatRatio(health)))
	}
	return nil
}
