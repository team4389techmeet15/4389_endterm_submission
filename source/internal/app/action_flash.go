package app

import (
	"bytes"
	"context"
	"errors"
	"math/big"
	"strings"
	"time"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/flash"
	"accesslayer/internal/turn"
)

// Flash arbitrage call drafts (step 13 of the lead's review of PR #22, Proposal DA-107).
// flash_deploy_receiver deploys the user's own CREATE2 receiver (contracts/src/FlashArb.sol,
// owner fixed at deploy); its expected effect is code at the receiver that answers owner()
// with the user. flash_arbitrage runs one arbitrage through that receiver when the read-only
// quote is profitable: it must credit the user at least half the quoted profit and may take
// no token from the user. Every address comes from the Sepolia protocol list.

// selectorOwner is owner() of the receiver, the public immutable of FlashArb.sol.
var selectorOwner = []byte{0x8d, 0xa5, 0xcb, 0x5b}

func hasFlash(p registry.Protocols) bool { return p.Flash != nil }

func init() {
	actionTable["flash_deploy_receiver"] = actionSpec{
		help: "flash_deploy_receiver deploys the user's own flash arbitrage receiver", supported: hasFlash, build: buildFlashDeploy,
	}
	actionTable["flash_arbitrage"] = actionSpec{
		help:   "flash_arbitrage runs a flash arbitrage of asset and amount through the receiver if it quotes a profit",
		fields: []string{"asset", "amount"}, supported: hasFlash, build: buildFlashArbitrage,
		assets: func(registry.Protocols) []string { return []string{"USDC", "WETH"} },
	}
}

// receiverDeployed reads the code at the user's receiver: none, or the expected runtime. Any
// other code is the recoverable receiver_mismatch.
func (s *toolScope) receiverDeployed(ctx context.Context, env paymentEnv, receiver core.Address) (bool, error) {
	var deployed bool
	err := s.api.readCallChain(ctx, env.profile.ChainID, env.sender, func(ctx context.Context, pass *read.ReadPass) error {
		code, err := pass.Code(ctx, receiver)
		if err != nil {
			return err
		}
		switch {
		case len(code) == 0:
		case bytes.Equal(code, flash.ExpectedRuntime(env.sender)):
			deployed = true
		default:
			return turn.RecoverableError{Code: "receiver_mismatch"}
		}
		return nil
	})
	return deployed, err
}

func buildFlashDeploy(ctx context.Context, s *toolScope, env paymentEnv, _ registry.Protocols, _ actionArgs) (builtAction, string, error) {
	call, receiver, err := flash.BuildDeploy(env.profile.ChainID, env.sender, flash.CreationCode())
	if err != nil {
		return builtAction{}, "", turn.RecoverableError{Code: "unsupported_action", Data: map[string]string{"chain": env.profile.ChainID.Name()}}
	}
	deployed, err := s.receiverDeployed(ctx, env, receiver)
	if err != nil {
		return builtAction{}, "", recoverableOr(ctx, s, err)
	}
	if deployed {
		return builtAction{}, "", turn.RecoverableError{Code: "already_deployed"}
	}
	owner := make([]byte, 32)
	copy(owner[12:], env.sender[:])
	return builtAction{
		Calls: []chain.Payload{{ChainID: env.profile.ChainID, From: env.sender, To: call.To, Data: call.Data}},
		Expected: execution.ExpectedEffects{NativeDebit: new(big.Int),
			Views: []execution.ExpectedView{{Call: sim.ViewCall{To: receiver, Data: selectorOwner}, After: owner}}},
	}, "", nil
}

func buildFlashArbitrage(ctx context.Context, s *toolScope, env paymentEnv, _ registry.Protocols, args actionArgs) (builtAction, string, error) {
	d, err := flash.Sepolia(env.profile.ChainID)
	if err != nil {
		return builtAction{}, "", turn.RecoverableError{Code: "unsupported_action", Data: map[string]string{"chain": env.profile.ChainID.Name()}}
	}
	token, decimals := d.USDC, uint8(6)
	if args.Asset == "WETH" {
		token, decimals = d.WETH9, 18
	}
	amount, handle, err := s.actionAmount(ctx, args.Amount, args.Asset, decimals)
	if err != nil {
		return builtAction{}, "", err
	}
	receiver, err := flash.Create2Address(env.sender, flash.CreationCode())
	if err != nil {
		return builtAction{}, "", err
	}
	deployed, err := s.receiverDeployed(ctx, env, receiver)
	if err != nil {
		return builtAction{}, "", recoverableOr(ctx, s, err)
	}
	if !deployed {
		return builtAction{}, "", turn.RecoverableError{Code: "receiver_missing", Data: map[string]string{"action": "flash_deploy_receiver"}}
	}
	opp, err := s.api.findFlashAPI(ctx, FlashArbRequest{Token: args.Asset, Amount: amount.BigInt().String(), Source: "auto"}, true)
	if err != nil {
		return builtAction{}, "", recoverableOr(ctx, s, err)
	}
	mid, ok1 := new(big.Int).SetString(opp.QuoteMid, 10)
	net, ok2 := new(big.Int).SetString(opp.NetProfit, 10)
	if !opp.Profitable || !ok1 || !ok2 || net.Sign() <= 0 {
		return builtAction{}, "", turn.RecoverableError{Code: "no_opportunity", Data: map[string]string{"asset": args.Asset}}
	}
	// The Wallet view's margins: 0.5% under the middle quote, and half the net profit.
	mid.Mul(mid, big.NewInt(995)).Div(mid, big.NewInt(1000))
	minProfit := new(big.Int).Div(net, big.NewInt(2))
	if minProfit.Sign() == 0 {
		minProfit.SetInt64(1)
	}
	if opp.Source != "uniswap" {
		return builtAction{}, "", turn.RecoverableError{Code: "no_opportunity", Data: map[string]string{"asset": args.Asset}}
	}
	plan := flash.Plan{Source: flash.Uniswap, LoanFee: opp.LoanFeeTier, BorrowToken: token, Amount: amount.BigInt(), BuyFee: opp.BuyFee, SellFee: opp.SellFee,
		MinMid: mid, MinProfit: minProfit, Deadline: uint64(s.api.clock().Add(10 * time.Minute).Unix())}
	call, err := flash.BuildRun(env.profile.ChainID, receiver, plan, uint64(s.api.clock().Unix()))
	if err != nil {
		return builtAction{}, "", turn.RecoverableError{Code: "invalid_arguments", Data: map[string]string{"asset": args.Asset}}
	}
	symbol := strings.ToUpper(args.Asset)
	return builtAction{
		Calls:    []chain.Payload{{ChainID: env.profile.ChainID, From: env.sender, To: call.To, Data: call.Data}},
		Expected: execution.ExpectedEffects{Credits: []sim.ExpectedCredit{{Token: token, Amount: minProfit}}, NativeDebit: new(big.Int)},
		Sends:    []callAmount{}, Receives: []callAmount{{minProfit, decimals, symbol}},
		Asset: symbol, Amount: amount.FormatDecimals(decimals),
	}, handle, nil
}

// recoverableOr keeps a recoverable refusal or an app error's code, and maps any other error
// as a simulation failure.
func recoverableOr(ctx context.Context, s *toolScope, err error) error {
	var re turn.RecoverableError
	if errors.As(err, &re) {
		return err
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return recoverableAPI(apiErr)
	}
	return s.simulationFailure(ctx, err)
}
