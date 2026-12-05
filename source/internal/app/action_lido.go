package app

import (
	"context"
	"math/big"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/quote"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
)

// Lido call drafts on the mainnet copy (step 2 of the lead's review of PR #22, Proposal
// DA-98). The Anvil protocol list pins stETH and wstETH; Sepolia pins no Lido, because Lido
// deprecated its Sepolia deployment, so these actions are offered only where the list
// pins Lido. A wrap is the exact approval and the wrap as one batch.

var wei18 = new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)

func hasLido(p registry.Protocols) bool { return p.Lido != nil }

func init() {
	actionTable["lido_stake"] = actionSpec{
		help: "lido_stake stakes ETH for stETH", fields: []string{"amount"}, supported: hasLido,
		build: func(ctx context.Context, s *toolScope, env paymentEnv, p registry.Protocols, args actionArgs) (builtAction, string, error) {
			amount, handle, err := s.actionAmount(ctx, args.Amount, "ETH", 18)
			if err != nil {
				return builtAction{}, "", err
			}
			payload, err := build.LidoSubmit(env.profile.ChainID, env.sender, p.Lido.StETH, amount)
			if err != nil {
				return builtAction{}, "", err
			}
			n := amount.BigInt()
			return builtAction{
				Calls: []chain.Payload{payload},
				// A stETH credit may fall short by 2 wei (sim.CheckCredits).
				Expected: execution.ExpectedEffects{Credits: []sim.ExpectedCredit{{Token: p.Lido.StETH, Amount: n}}, NativeDebit: n},
				Sends:    []callAmount{{n, 18, "ETH"}}, Receives: []callAmount{{n, 18, "stETH"}},
				Asset: "ETH", Amount: amount.FormatDecimals(18),
			}, handle, nil
		},
	}
	actionTable["lido_wrap"] = actionSpec{
		help: "lido_wrap wraps stETH into wstETH", fields: []string{"amount"}, supported: hasLido,
		build: func(ctx context.Context, s *toolScope, env paymentEnv, p registry.Protocols, args actionArgs) (builtAction, string, error) {
			amount, handle, err := s.actionAmount(ctx, args.Amount, "stETH", 18)
			if err != nil {
				return builtAction{}, "", err
			}
			rate, err := s.api.wstETHRate(ctx, env, *p.Lido)
			if err != nil {
				return builtAction{}, "", s.simulationFailure(ctx, err)
			}
			approve, err := build.Approve(env.profile.ChainID, env.sender, p.Lido.StETH, p.Lido.WstETH, amount)
			if err != nil {
				return builtAction{}, "", err
			}
			wrap, err := build.WstETHWrap(env.profile.ChainID, env.sender, p.Lido.WstETH, amount)
			if err != nil {
				return builtAction{}, "", err
			}
			n := amount.BigInt()
			// getWstETHByStETH rounds down, and the stETH share transfer may move up to
			// 2 wei more of the displayed balance.
			out := lessOne(new(big.Int).Div(new(big.Int).Mul(n, rate), wei18))
			return builtAction{
				Calls: []chain.Payload{approve, wrap},
				Expected: execution.ExpectedEffects{Credits: []sim.ExpectedCredit{{Token: p.Lido.WstETH, Amount: out}},
					Debits: []execution.TokenDebit{{Token: p.Lido.StETH, Amount: new(big.Int).Add(n, big.NewInt(2))}}},
				Sends: []callAmount{{n, 18, "stETH"}}, Receives: []callAmount{{out, 18, "wstETH"}},
				Asset: "stETH", Amount: amount.FormatDecimals(18),
			}, handle, nil
		},
	}
	actionTable["lido_unwrap"] = actionSpec{
		help: "lido_unwrap unwraps wstETH into stETH", fields: []string{"amount"}, supported: hasLido,
		build: func(ctx context.Context, s *toolScope, env paymentEnv, p registry.Protocols, args actionArgs) (builtAction, string, error) {
			amount, handle, err := s.actionAmount(ctx, args.Amount, "wstETH", 18)
			if err != nil {
				return builtAction{}, "", err
			}
			rate, err := s.api.wstETHRate(ctx, env, *p.Lido)
			if err != nil {
				return builtAction{}, "", s.simulationFailure(ctx, err)
			}
			unwrap, err := build.WstETHUnwrap(env.profile.ChainID, env.sender, p.Lido.WstETH, amount)
			if err != nil {
				return builtAction{}, "", err
			}
			n := amount.BigInt()
			out := lessOne(new(big.Int).Div(new(big.Int).Mul(n, wei18), rate))
			return builtAction{
				Calls: []chain.Payload{unwrap},
				Expected: execution.ExpectedEffects{Credits: []sim.ExpectedCredit{{Token: p.Lido.StETH, Amount: out}},
					Debits: []execution.TokenDebit{{Token: p.Lido.WstETH, Amount: n}}},
				Sends: []callAmount{{n, 18, "wstETH"}}, Receives: []callAmount{{out, 18, "stETH"}},
				Asset: "wstETH", Amount: amount.FormatDecimals(18),
			}, handle, nil
		},
	}
}

// lessOne is n less one wei of rounding, and at least 1.
func lessOne(n *big.Int) *big.Int {
	if n.Cmp(big.NewInt(1)) <= 0 {
		return big.NewInt(1)
	}
	return n.Sub(n, big.NewInt(1))
}

// wstETHRate reads wstETH.tokensPerStEth() at a verified head of the draft's chain: the
// wstETH that one stETH wraps into, with 18 decimals.
func (a *API) wstETHRate(ctx context.Context, env paymentEnv, lido registry.Lido) (*big.Int, error) {
	var rate core.Units
	err := a.readCallChain(ctx, env.profile.ChainID, env.sender, func(ctx context.Context, pass *read.ReadPass) error {
		var err error
		rate, err = quote.WstETHPerStETH(ctx, pass, lido)
		return err
	})
	if err != nil {
		return nil, err
	}
	if rate.IsZero() {
		return nil, quote.ErrInvalid
	}
	return rate.BigInt(), nil
}

// readCallChain runs one read pass on the typed-call chain of chainID.
func (a *API) readCallChain(ctx context.Context, chainID core.ChainID, owner core.Address, fn func(context.Context, *read.ReadPass) error) error {
	coord, done, err := a.callChain(ctx, chainID, owner)
	if err != nil {
		return err
	}
	defer done()
	_, err = coord.Reader.RunPass(ctx, fn)
	return err
}
