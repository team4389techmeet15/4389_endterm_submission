package app

import (
	"accesslayer/internal/turn"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/morpho"
	"accesslayer/internal/store"
	"accesslayer/internal/walletbridge"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
)

// Morpho actions (DA-100). Every action is checked, built, simulated with balance and
// position probes on both sides, reviewed natively, and signed by the browser wallet.

// MorphoActionRequest asks for one Morpho action.
type MorphoActionRequest struct {
	// Action: vault_deposit, vault_withdraw, supply, withdraw, collateral_supply,
	// collateral_withdraw, borrow, or repay.
	Action string `json:"action"`
	Target string `json:"target"` // a pinned vault or market key
	Amount string `json:"amount"` // a decimal in the token's units; ignored with All
	All    bool   `json:"all"`    // withdraw, redeem, repay, or remove everything
}

// morphoMinHealth is the health factor a borrow or a collateral withdrawal must keep.
var morphoMinHealth = new(big.Int).Mul(big.NewInt(110), new(big.Int).Exp(big.NewInt(10), big.NewInt(16), nil)) // 1.10

var morphoActions = map[string]bool{
	"vault_deposit": true, "vault_withdraw": true, "supply": true, "withdraw": true,
	"collateral_supply": true, "collateral_withdraw": true, "borrow": true, "repay": true,
}

type morphoPlan struct {
	action    string
	kind      string // wallet bridge kind of the main call
	vault     *morpho.Vault
	market    *morpho.Market
	token     morpho.Token // the token that moves
	target    core.Address
	amount    *big.Int // base units moved, or the shares for an "all" by shares
	byShares  bool
	approve   *big.Int // exact approval before the action, if any
	reset     bool     // approve 0 after the action
	wrap      *big.Int // WETH to wrap first, if any
	data      []byte
	healthPre string
}

// RequestMorphoAction runs one Morpho action up to the browser wallet.
func (a *API) RequestMorphoAction(ctx context.Context, req MorphoActionRequest) (WalletOperationInfo, error) {
	var empty WalletOperationInfo
	if err := a.checkVenueHold(ctx, venueMorpho); err != nil {
		return empty, err
	}
	if a.actionBridge == nil || a.prompter == nil {
		return empty, NewError("bridge_unavailable", "Connect a browser wallet.")
	}
	if err := a.requireStore(); err != nil {
		return empty, err
	}
	ws, err := a.store.GetWalletState(ctx)
	if err != nil || ws == nil || ws.Source != store.WalletSourceBridge || ws.ReportedChainID == nil || core.ChainID(*ws.ReportedChainID) != core.Sepolia {
		return empty, NewError("wallet_required", "Connect your browser wallet on Ethereum Sepolia.")
	}
	owner := ws.Address
	if !morphoActions[req.Action] {
		return empty, NewError("invalid_action", "Choose vault_deposit, vault_withdraw, supply, withdraw, collateral_supply, collateral_withdraw, borrow, or repay.")
	}
	plan, err := a.morphoPlanFor(ctx, owner, req)
	if err != nil {
		return empty, err
	}
	rt, err := a.openChain(ctx, core.Sepolia)
	if err != nil {
		return empty, paymentError(err)
	}
	defer rt.close()
	head, err := rt.reader.RunPass(ctx, func(ctx context.Context, p *read.ReadPass) error {
		return a.planMorpho(ctx, p, &plan, owner, req.All)
	})
	if err != nil {
		if apiErr, ok := err.(*APIError); ok {
			return empty, apiErr
		}
		var unmet turn.RecoverableError
		if errors.As(err, &unmet) {
			return empty, unmet
		}
		return empty, mapChainAPIError(err)
	}
	calls, err := morphoCallsFor(&plan, owner)
	if err != nil {
		return empty, err
	}
	detail := "Any approval is exact and ends at zero."
	if plan.vault != nil {
		detail += fmt.Sprintf(" Vault %s at %s.", plan.vault.Name, plan.vault.Address.Checksum())
		if plan.vault.Own {
			detail += " This is your own vault: Access Layer read its factory and owner on chain; it is not on the pinned list."
		}
	} else {
		detail += fmt.Sprintf(" Market %s on Morpho Blue %s.", plan.market.Name, morpho.Blue.Checksum())
	}
	amountText := plan.amount.String()
	if req.All {
		amountText = "all"
	}
	return a.runMorpho(ctx, rt, head, morphoRun{
		owner:  owner,
		calls:  calls,
		probes: morphoProbes(plan, owner),
		effects: func(before, after, _ [][]byte) (string, error) {
			return morphoCheckEffects(plan, before, after)
		},
		detail:   detail,
		failText: "The Morpho action did not simulate successfully. Check your balance and the market's available liquidity.",
		row: store.MorphoAction{Action: plan.action, TargetKey: req.Target, Target: plan.target.Checksum(), Asset: plan.token.Symbol, Amount: amountText,
			Calldata: hexutil.Encode(plan.data)},
	})
}

// morphoCall is one wallet call of a Morpho action.
type morphoCall struct {
	to      core.Address
	data    []byte
	value   *big.Int
	summary walletbridge.CallSummary
	gas     uint64 // simulation gas limit; 0 is the simulator's default (3,000,000)
}

func morphoApproveCall(kind string, token morpho.Token, spender core.Address, amount *big.Int) morphoCall {
	d, _ := morpho.Approve(spender, amount)
	return morphoCall{to: token.Address, data: d, summary: walletbridge.CallSummary{Kind: kind, Asset: token.Symbol, Amount: amount.String(),
		Decimals: token.Decimals, Token: token.Address.Checksum(), Spender: spender.Checksum()}}
}

// morphoRun is a built Morpho action: its wallet calls, the probes read on both sides of
// them in the same simulated block, the effect check, and its history row.
type morphoRun struct {
	owner  core.Address
	calls  []morphoCall
	probes []sim.LPCall
	// effects gets the probes before and after the calls and each call's return data; it
	// returns the review text or refuses.
	effects  func(before, after, results [][]byte) (string, error)
	detail   string
	failText string
	row      store.MorphoAction
	// gasCap raises the simulator's fee-quote gas cap for this action (vault deployment).
	gasCap uint64
	// headCheck refuses at the head the read pass ran at, such as a pending timelock.
	headCheck func(read.Head) error
	// beforeOpen runs with the operation ID after the history row is written.
	beforeOpen func(ctx context.Context, operation string, results [][]byte) error
}

// runMorpho simulates a built action, checks its effects, asks in a native review, and
// opens the browser wallet: one transaction for one call, an atomic batch otherwise.
func (a *API) runMorpho(ctx context.Context, rt *chainRuntime, head read.Head, r morphoRun) (WalletOperationInfo, error) {
	var empty WalletOperationInfo
	var simCalls []sim.LPCall
	specs := make([]walletbridge.BatchCallSpec, len(r.calls))
	for i, c := range r.calls {
		c.summary.LPData = hexutil.Encode(c.data)
		r.calls[i] = c
		units := core.Units{}
		if c.value != nil && c.value.Sign() > 0 {
			u, err := core.UnitsFromBigInt(c.value)
			if err != nil {
				return empty, NewError("invalid_amount", "An amount is outside the supported range.")
			}
			units = u
		}
		specs[i] = walletbridge.BatchCallSpec{To: c.to.Checksum(), ValueWei: units, Data: c.data, Summary: c.summary}
		simCalls = append(simCalls, sim.LPCall{To: c.to, Data: c.data, Value: c.value, GasLimit: c.gas})
	}
	all := append(append(append([]sim.LPCall{}, r.probes...), simCalls...), r.probes...)
	gasCap := sim.GasCap
	if r.gasCap > gasCap {
		gasCap = r.gasCap
	}
	simc, simNote, err := a.tradeSimClient(ctx, rt, head)
	if err != nil {
		return empty, err
	}
	result, err := sim.SimulateLPBatchCap(ctx, simc, head, r.owner, all, gasCap)
	if err != nil {
		return empty, simulationFailure(err, r.failText)
	}
	n := len(r.probes)
	before, results, after := result.ReturnData[:n], result.ReturnData[n:n+len(simCalls)], result.ReturnData[n+len(simCalls):]
	review, err := r.effects(before, after, results)
	if err != nil {
		if apiErr, ok := err.(*APIError); ok {
			return empty, apiErr
		}
		return empty, NewError("simulation_effects", "The simulated Morpho action did not have the expected effect, so nothing was sent.")
	}
	browser, err := a.resolveWalletBrowser(ctx)
	if err != nil {
		return empty, err
	}
	// The quote counts the probes' gas too, so the maximum fee shown is slightly high.
	how := "one transaction"
	if len(specs) > 1 {
		how = fmt.Sprintf("%d calls as one atomic batch", len(specs))
	}
	detail := fmt.Sprintf("%s at block %d. Maximum network fee %s ETH. The wallet signs %s. %s",
		simNote, head.Number, formatBaseString(result.Fees.MaxTotalFeeWei.String(), 18), how, r.detail)
	reviewed := a.clock()
	profile := rt.profile
	rt.close()
	yes, err := a.prompter.Confirm(ctx, ConfirmRequest{Title: "Review Morpho action", Message: review, Detail: healthCondText(healthCondFrom(ctx)) + detail, ConfirmLabel: "Open wallet", CancelLabel: "Cancel"})
	if err != nil || !yes {
		return empty, NewError("approval_declined", "The Morpho action was cancelled.")
	}
	if err := a.recheckWalletAction(ctx, reviewed, tradeReviewTTL, r.owner, core.Sepolia, &profile, venueMorpho); err != nil {
		return empty, err
	}
	row := r.row
	row.Owner, row.Status, row.Batch, row.CreatedMs = r.owner.Checksum(), "awaiting_wallet", len(specs) > 1, a.clock().UnixMilli()
	if row.Calldata == "" {
		row.Calldata = hexutil.Encode(r.calls[len(r.calls)-1].data)
	}
	beforeOpen := func(ctx context.Context, op walletbridge.Operation) error {
		row.Operation = op.OperationID
		if err := a.store.BeginMorpho(ctx, row); err != nil {
			return err
		}
		if r.beforeOpen != nil {
			return r.beforeOpen(ctx, op.OperationID, results)
		}
		return nil
	}
	var op walletbridge.Operation
	if len(specs) > 1 {
		op, err = a.actionBridge.StartSendBatch(ctx, browser, walletbridge.SendBatchRequest{From: r.owner.Checksum(), ChainID: core.Sepolia, Calls: specs, BeforeOpen: beforeOpen})
	} else {
		c := r.calls[0]
		op, err = a.actionBridge.StartSignTx(ctx, browser, walletbridge.SignTxRequest{From: r.owner.Checksum(), To: c.to.Checksum(), ChainID: core.Sepolia, Data: c.data, Summary: c.summary, BeforeOpen: beforeOpen})
	}
	if err != nil {
		return empty, NewError("wallet_open_failed", "The browser wallet could not be opened.")
	}
	return WalletOperationInfo{OperationID: op.OperationID, Kind: string(op.Kind), MatchingCode: op.MatchingCode, TargetChainID: uint64(op.TargetChainID), ExpiresAtMs: op.ExpiresAt.UnixMilli()}, nil
}

// planMorpho reads what the action needs at one block and fills the plan.
func (a *API) planMorpho(ctx context.Context, p *read.ReadPass, plan *morphoPlan, owner core.Address, all bool) error {
	balanceOf := func(token core.Address) (*big.Int, error) {
		w, err := morphoRead(ctx, p, token, morpho.Call(morpho.SelBalanceOf, morpho.AddrWord(owner)), 1)
		if err != nil {
			return nil, err
		}
		return w[0], nil
	}
	short := func(what string) error {
		return NewError("insufficient_funds", fmt.Sprintf("The wallet holds less %s than that.", what))
	}
	if plan.vault != nil {
		v := *plan.vault
		var err error
		if v.Own {
			err = verifyOwnMorphoVault(ctx, p, v, owner)
		} else {
			err = verifyMorphoVault(ctx, p, v)
		}
		if err != nil {
			return err
		}
		// An own vault's calls have their own wallet bridge kinds.
		defer func() {
			if v.Own {
				plan.kind = strings.Replace(plan.kind, "morpho_vault_", "morpho_myvault_", 1)
			}
		}()
		switch plan.action {
		case "vault_deposit":
			bal, err := balanceOf(v.Asset.Address)
			if err != nil {
				return err
			}
			if bal.Cmp(plan.amount) < 0 {
				return short(v.Asset.Symbol)
			}
			plan.kind, plan.approve = "morpho_vault_deposit", plan.amount
		case "vault_withdraw":
			if v.Version == 2 {
				// Vault V2 returns 0 from maxWithdraw and maxRedeem by design: plan from the
				// share balance and previewRedeem; the simulation shows what the vault pays.
				bal, err := morphoRead(ctx, p, v.Address, morpho.Call(morpho.SelBalanceOf, morpho.AddrWord(owner)), 1)
				if err != nil {
					return err
				}
				if bal[0].Sign() == 0 {
					return NewError("nothing_to_withdraw", "You have nothing in this vault.")
				}
				if all {
					plan.kind, plan.amount, plan.byShares = "morpho_vault_redeem", bal[0], true
					return nil
				}
				worth, err := morphoRead(ctx, p, v.Address, morpho.Call(morpho.SelPreviewRedeem, morpho.UintWord(bal[0])), 1)
				if err != nil {
					return err
				}
				if worth[0].Cmp(plan.amount) < 0 {
					return NewError("withdraw_exceeds_available", fmt.Sprintf("You hold about %s %s in this vault.", formatBaseString(worth[0].String(), v.Asset.Decimals), v.Asset.Symbol))
				}
				plan.kind = "morpho_vault_withdraw"
				return nil
			}
			if all {
				shares, err := morphoRead(ctx, p, v.Address, morpho.Call(morpho.SelMaxRedeem, morpho.AddrWord(owner)), 1)
				if err != nil {
					return err
				}
				if shares[0].Sign() == 0 {
					return NewError("nothing_to_withdraw", "You have nothing this vault can pay out right now.")
				}
				// maxRedeem rounds down, which can leave a dust share. Redeem the whole
				// balance when the gap is worth at most one base unit; the simulation
				// still has to succeed.
				bal, err := morphoRead(ctx, p, v.Address, morpho.Call(morpho.SelBalanceOf, morpho.AddrWord(owner)), 1)
				if err != nil {
					return err
				}
				redeem := shares[0]
				if gap := new(big.Int).Sub(bal[0], shares[0]); gap.Sign() > 0 {
					worth, err := morphoRead(ctx, p, v.Address, morpho.Call(morpho.SelConvertAssets, morpho.UintWord(gap)), 1)
					if err != nil {
						return err
					}
					// Only when the vault can pay the whole balance: after a reallocation the
					// vault can be a unit short, and then maxRedeem is the most it pays.
					full, err := morphoRead(ctx, p, v.Address, morpho.Call(morpho.SelPreviewRedeem, morpho.UintWord(bal[0])), 1)
					if err != nil {
						return err
					}
					maxW, err := morphoRead(ctx, p, v.Address, morpho.Call(morpho.SelMaxWithdraw, morpho.AddrWord(owner)), 1)
					if err != nil {
						return err
					}
					if worth[0].Cmp(big.NewInt(1)) <= 0 && maxW[0].Cmp(full[0]) >= 0 {
						redeem = bal[0]
					}
				}
				plan.kind, plan.amount, plan.byShares = "morpho_vault_redeem", redeem, true
				return nil
			}
			maxW, err := morphoRead(ctx, p, v.Address, morpho.Call(morpho.SelMaxWithdraw, morpho.AddrWord(owner)), 1)
			if err != nil {
				return err
			}
			if maxW[0].Cmp(plan.amount) < 0 {
				return NewError("withdraw_exceeds_available", fmt.Sprintf("This vault can pay you at most %s %s right now.", formatBaseString(maxW[0].String(), v.Asset.Decimals), v.Asset.Symbol))
			}
			plan.kind = "morpho_vault_withdraw"
		}
		return nil
	}
	m := *plan.market
	if err := verifyMorphoMarket(ctx, p, m); err != nil {
		return err
	}
	id := m.Params.ID()
	st, err := readMorphoMarket(ctx, p, id)
	if err != nil {
		return err
	}
	pos, err := readMorphoPosition(ctx, p, id, owner)
	if err != nil {
		return err
	}
	price, err := morphoRead(ctx, p, m.Params.Oracle, morpho.SelPrice, 1)
	if err != nil {
		return err
	}
	h := morpho.PositionHealth(pos.BorrowShares, pos.Collateral, st.BorrowAssets, st.BorrowShares, price[0], m.Params.LLTV)
	if h.Factor != nil {
		plan.healthPre = trimDecimals(formatBaseString(h.Factor.String(), 18), 2)
	}
	// A health factor condition the user typed is checked here, at the plan's own block.
	if err := checkHealthCond(healthCondFrom(ctx), "Morpho market "+m.Name, h.Factor); err != nil {
		return err
	}
	liquidity := new(big.Int).Sub(st.SupplyAssets, st.BorrowAssets)
	switch plan.action {
	case "supply":
		bal, err := balanceOf(m.Loan.Address)
		if err != nil {
			return err
		}
		if bal.Cmp(plan.amount) < 0 {
			return short(m.Loan.Symbol)
		}
		plan.kind, plan.approve = "morpho_supply", plan.amount
	case "withdraw":
		plan.kind = "morpho_withdraw"
		supplied := morpho.ToAssetsDown(pos.SupplyShares, st.SupplyAssets, st.SupplyShares)
		if all {
			if pos.SupplyShares.Sign() == 0 {
				return NewError("nothing_to_withdraw", "You have nothing lent in this market.")
			}
			if supplied.Cmp(liquidity) > 0 {
				return NewError("withdraw_exceeds_available", fmt.Sprintf("The market can pay out at most %s %s right now, less than all you lent.", formatBaseString(liquidity.String(), m.Loan.Decimals), m.Loan.Symbol))
			}
			plan.amount, plan.byShares = pos.SupplyShares, true
			return nil
		}
		if supplied.Cmp(plan.amount) < 0 {
			return NewError("withdraw_exceeds_supplied", "That is more than you have lent in this market.")
		}
		if liquidity.Cmp(plan.amount) < 0 {
			return NewError("withdraw_exceeds_available", fmt.Sprintf("The market can pay out at most %s %s right now.", formatBaseString(liquidity.String(), m.Loan.Decimals), m.Loan.Symbol))
		}
	case "collateral_supply":
		bal, err := balanceOf(m.Collateral.Address)
		if err != nil {
			return err
		}
		plan.kind, plan.approve = "morpho_collateral_supply", plan.amount
		if bal.Cmp(plan.amount) < 0 {
			if m.Collateral.Address != morpho.WETH9 {
				return short(m.Collateral.Symbol)
			}
			// Wrap the missing WETH from ETH in the same batch, as liquidity does.
			missing := new(big.Int).Sub(plan.amount, bal)
			eth, err := p.Balance(ctx, owner)
			if err != nil {
				return err
			}
			if eth.BigInt().Cmp(missing) <= 0 {
				return short("WETH and ETH")
			}
			plan.wrap = missing
		}
	case "collateral_withdraw":
		plan.kind = "morpho_collateral_withdraw"
		if all {
			if pos.Collateral.Sign() == 0 {
				return NewError("nothing_to_withdraw", "You have no collateral in this market.")
			}
			plan.amount = new(big.Int).Set(pos.Collateral)
		} else if pos.Collateral.Cmp(plan.amount) < 0 {
			return NewError("withdraw_exceeds_supplied", "That is more collateral than you have in this market.")
		}
	case "borrow":
		plan.kind = "morpho_borrow"
		if liquidity.Cmp(plan.amount) < 0 {
			return NewError("borrow_exceeds_available", fmt.Sprintf("The market can lend at most %s %s right now.", formatBaseString(liquidity.String(), m.Loan.Decimals), m.Loan.Symbol))
		}
		if pos.Collateral.Sign() == 0 {
			return NewError("no_collateral", fmt.Sprintf("Add %s collateral to this market before borrowing.", m.Collateral.Symbol))
		}
	case "repay":
		plan.kind = "morpho_repay"
		if pos.BorrowShares.Sign() == 0 {
			return NewError("nothing_to_repay", "You have no debt in this market.")
		}
		debt := h.Borrowed
		bal, err := balanceOf(m.Loan.Address)
		if err != nil {
			return err
		}
		if all {
			// Repay by shares, so no dust is left. Interest accrues until inclusion, so the
			// approval holds 0.1% more and is reset to 0 in the same batch.
			plan.amount, plan.byShares, plan.reset = pos.BorrowShares, true, true
			if plan.approve == nil {
				buffer := new(big.Int).Add(new(big.Int).Quo(debt, big.NewInt(1000)), big.NewInt(1))
				plan.approve = new(big.Int).Add(debt, buffer)
			}
			if plan.approve.Cmp(debt) < 0 {
				return NewError("review_changed", "Debt increased beyond the reviewed repayment limit. Ask for a new draft.")
			}
			if bal.Cmp(plan.approve) < 0 {
				return short(m.Loan.Symbol + " to repay everything")
			}
			return nil
		}
		if plan.amount.Cmp(debt) > 0 {
			return NewError("repay_exceeds_debt", fmt.Sprintf("Your debt is about %s %s. Say `repay all` to repay it exactly.", formatBaseString(debt.String(), m.Loan.Decimals), m.Loan.Symbol))
		}
		if bal.Cmp(plan.amount) < 0 {
			return short(m.Loan.Symbol)
		}
		plan.approve = plan.amount
	}
	return nil
}

func morphoCalldata(plan morphoPlan, owner core.Address) ([]byte, error) {
	zero := new(big.Int)
	switch plan.action {
	case "vault_deposit":
		return morpho.VaultDeposit(plan.amount, owner)
	case "vault_withdraw":
		if plan.byShares {
			return morpho.VaultRedeem(plan.amount, owner, owner)
		}
		return morpho.VaultWithdraw(plan.amount, owner, owner)
	}
	p := plan.market.Params
	switch plan.action {
	case "supply":
		return morpho.Supply(p, plan.amount, owner)
	case "withdraw":
		if plan.byShares {
			return morpho.Withdraw(p, zero, plan.amount, owner, owner)
		}
		return morpho.Withdraw(p, plan.amount, zero, owner, owner)
	case "collateral_supply":
		return morpho.SupplyCollateral(p, plan.amount, owner)
	case "collateral_withdraw":
		return morpho.WithdrawCollateral(p, plan.amount, owner, owner)
	case "borrow":
		return morpho.Borrow(p, plan.amount, owner, owner)
	case "repay":
		if plan.byShares {
			return morpho.Repay(p, zero, plan.amount, owner)
		}
		return morpho.Repay(p, plan.amount, zero, owner)
	}
	return nil, morpho.ErrParams
}

// Probe order: 0 the moving token's wallet balance, 1 its allowance to the target, then
// for a vault 2 the wallet's shares; for a market 2 the position (3 words), 3 the market
// (6 words), and 4 the oracle price.
func morphoProbes(plan morphoPlan, owner core.Address) []sim.LPCall {
	probes := []sim.LPCall{
		{To: plan.token.Address, Data: morpho.Call(morpho.SelBalanceOf, morpho.AddrWord(owner))},
		{To: plan.token.Address, Data: morpho.Call(morpho.SelAllowance, morpho.AddrWord(owner), morpho.AddrWord(plan.target))},
	}
	if plan.vault != nil {
		return append(probes, sim.LPCall{To: plan.vault.Address, Data: morpho.Call(morpho.SelBalanceOf, morpho.AddrWord(owner))})
	}
	id := plan.market.Params.ID()
	return append(probes,
		sim.LPCall{To: morpho.Blue, Data: morpho.Call(morpho.SelPosition, morpho.IDWord(id), morpho.AddrWord(owner))},
		sim.LPCall{To: morpho.Blue, Data: morpho.Call(morpho.SelMarket, morpho.IDWord(id))},
		sim.LPCall{To: plan.market.Params.Oracle, Data: morpho.SelPrice},
	)
}

func wordAt(b []byte, i int) *big.Int {
	if len(b) < (i+1)*32 {
		return nil
	}
	return new(big.Int).SetBytes(b[i*32 : (i+1)*32])
}

// morphoCheckEffects checks the simulated effects against the plan and returns the review
// text. Allowances must end at zero; a borrow or collateral removal must keep health.
func morphoCheckEffects(plan morphoPlan, before, after [][]byte) (string, error) {
	words := []int{1, 1, 1}
	if plan.market != nil {
		words = []int{1, 1, 3, 6, 1}
	}
	if len(before) != len(words) || len(after) != len(words) {
		return "", sim.ErrEffects
	}
	for i, n := range words {
		if len(before[i]) < n*32 || len(after[i]) < n*32 {
			return "", sim.ErrEffects
		}
	}
	tok := plan.token
	amt := func(n *big.Int) string { return formatBaseString(n.String(), tok.Decimals) + " " + tok.Symbol }
	balB, balA := wordAt(before[0], 0), wordAt(after[0], 0)
	allowA := wordAt(after[1], 0)
	if balB == nil || balA == nil || allowA == nil {
		return "", fmt.Errorf("%w: probe", sim.ErrEffects)
	}
	if allowA.Sign() != 0 {
		return "", fmt.Errorf("%w: allowance left after the batch", sim.ErrEffects)
	}
	spent := new(big.Int).Sub(balB, balA) // positive when tokens left the wallet
	if plan.wrap != nil {
		spent.Add(spent, plan.wrap) // wrapped WETH arrived first, then left
	}
	got := new(big.Int).Neg(spent)
	if plan.vault != nil {
		sharesB, sharesA := wordAt(before[2], 0), wordAt(after[2], 0)
		v := plan.vault
		switch plan.action {
		case "vault_deposit":
			if spent.Cmp(plan.amount) != 0 || sharesA.Cmp(sharesB) <= 0 {
				return "", fmt.Errorf("%w: deposit effects", sim.ErrEffects)
			}
			return fmt.Sprintf("Deposit %s into Morpho vault %s. You receive %s vault shares (simulated).", amt(plan.amount), v.Name, new(big.Int).Sub(sharesA, sharesB)), nil
		default:
			// By shares, exactly the requested shares burn; a rounding dust share worth no
			// assets may stay, as the vault's maxRedeem rounds down.
			burned := new(big.Int).Sub(sharesB, sharesA)
			if got.Sign() <= 0 || sharesA.Cmp(sharesB) >= 0 || (!plan.byShares && got.Cmp(plan.amount) != 0) || (plan.byShares && burned.Cmp(plan.amount) != 0) {
				return "", fmt.Errorf("%w: withdraw effects", sim.ErrEffects)
			}
			return fmt.Sprintf("Withdraw %s from Morpho vault %s to your wallet (simulated).", amt(got), v.Name), nil
		}
	}
	m := plan.market
	posB, posA := before[2], after[2]
	mktA := after[3]
	price := wordAt(after[4], 0)
	if len(posB) < 96 || len(posA) < 96 || len(mktA) < 192 || price == nil {
		return "", fmt.Errorf("%w: probe", sim.ErrEffects)
	}
	supB, supA := wordAt(posB, 0), wordAt(posA, 0)
	borB, borA := wordAt(posB, 1), wordAt(posA, 1)
	colB, colA := wordAt(posB, 2), wordAt(posA, 2)
	hAfter := morpho.PositionHealth(borA, colA, wordAt(mktA, 2), wordAt(mktA, 3), price, m.Params.LLTV)
	healthText := func() string {
		before := plan.healthPre
		if before == "" {
			before = "no debt"
		}
		if hAfter.Factor == nil {
			return fmt.Sprintf(" Health factor: %s before, no debt after.", before)
		}
		return fmt.Sprintf(" Health factor: %s before, %s after; liquidation if %s falls to %s %s.", before,
			trimDecimals(formatBaseString(hAfter.Factor.String(), 18), 2), m.Collateral.Symbol,
			morpho.OraclePriceUSD(hAfter.LiquidationP, m.Collateral.Decimals, m.Loan.Decimals), m.Loan.Symbol)
	}
	keepsHealth := func() error {
		if hAfter.Factor != nil && hAfter.Factor.Cmp(morphoMinHealth) < 0 {
			return NewError("health_too_low", fmt.Sprintf("After this, your health factor would be %s, below the 1.10 Access Layer requires. Borrow or remove less.",
				trimDecimals(formatBaseString(hAfter.Factor.String(), 18), 2)))
		}
		return nil
	}
	switch plan.action {
	case "supply":
		if spent.Cmp(plan.amount) != 0 || supA.Cmp(supB) <= 0 {
			return "", fmt.Errorf("%w: supply effects", sim.ErrEffects)
		}
		return fmt.Sprintf("Lend %s in Morpho market %s, credited to your wallet.", amt(plan.amount), m.Name), nil
	case "withdraw":
		if got.Sign() <= 0 || supA.Cmp(supB) >= 0 || (!plan.byShares && got.Cmp(plan.amount) != 0) || (plan.byShares && new(big.Int).Sub(supB, supA).Cmp(plan.amount) != 0) {
			return "", fmt.Errorf("%w: withdraw effects", sim.ErrEffects)
		}
		return fmt.Sprintf("Withdraw %s you lent in Morpho market %s to your wallet.", amt(got), m.Name), nil
	case "collateral_supply":
		if new(big.Int).Sub(colA, colB).Cmp(plan.amount) != 0 || spent.Cmp(plan.amount) != 0 {
			return "", fmt.Errorf("%w: collateral effects", sim.ErrEffects)
		}
		text := fmt.Sprintf("Add %s collateral to your position in Morpho market %s.", amt(plan.amount), m.Name)
		if plan.wrap != nil {
			text += fmt.Sprintf(" The batch first wraps %s ETH into WETH.", formatBaseString(plan.wrap.String(), 18))
		}
		return text + healthText(), nil
	case "collateral_withdraw":
		if new(big.Int).Sub(colB, colA).Cmp(plan.amount) != 0 || got.Cmp(plan.amount) != 0 {
			return "", fmt.Errorf("%w: collateral effects", sim.ErrEffects)
		}
		if err := keepsHealth(); err != nil {
			return "", err
		}
		return fmt.Sprintf("Take %s collateral back from Morpho market %s to your wallet.", amt(plan.amount), m.Name) + healthText(), nil
	case "borrow":
		if got.Cmp(plan.amount) != 0 || borA.Cmp(borB) <= 0 {
			return "", fmt.Errorf("%w: borrow effects", sim.ErrEffects)
		}
		if err := keepsHealth(); err != nil {
			return "", err
		}
		return fmt.Sprintf("Borrow %s from Morpho market %s to your wallet.", amt(plan.amount), m.Name) + healthText(), nil
	case "repay":
		if spent.Sign() <= 0 || borA.Cmp(borB) >= 0 || (plan.byShares && (borA.Sign() != 0 || new(big.Int).Sub(borB, borA).Cmp(plan.amount) != 0)) || (!plan.byShares && spent.Cmp(plan.amount) != 0) {
			return "", fmt.Errorf("%w: repay effects", sim.ErrEffects)
		}
		what := amt(spent)
		if plan.byShares {
			what = "all your debt, " + what
		}
		return fmt.Sprintf("Repay %s in Morpho market %s.", what, m.Name) + healthText(), nil
	}
	return "", fmt.Errorf("%w: unknown action", sim.ErrEffects)
}

// recordMorphoWalletResult stores the wallet's answer to a Morpho action.
func recordMorphoWalletResult(ctx context.Context, a *API, result walletbridge.Result) (bool, error) {
	if a.store == nil || (result.Kind != walletbridge.KindSendBatch && result.Kind != walletbridge.KindSignTx) {
		return false, nil
	}
	status, hash := string(result.Status), ""
	if result.Status == walletbridge.StatusOK {
		switch {
		case result.SignTx != nil:
			hash = hexutil.Encode(result.SignTx.TxHash[:])
		case result.SendBatch != nil:
			hash = hexutil.Encode(result.SendBatch.TxHash[:])
		default:
			return false, nil
		}
		status = "submitted"
	}
	handled, err := a.store.MorphoWalletResult(ctx, result.OperationID, status, hash, result.ErrorCode, result.ErrorMessage)
	if handled && err == nil && status != "submitted" {
		// A vault the wallet never created frees its name.
		err = a.store.SetMorphoVaultStatus(ctx, result.OperationID, "failed")
	}
	return handled, err
}

// reconcileMorpho settles submitted actions from receipts two blocks deep: confirmed when
// the receipt succeeded and the action's contract emitted a log, reverted otherwise. A
// single call is also matched against its reviewed target and calldata.
func (a *API) reconcileMorpho(ctx context.Context, owner core.Address) error {
	rows, err := a.store.MorphoActions(ctx, owner.Checksum(), true)
	if err != nil || len(rows) == 0 {
		return err
	}
	rt, err := a.openChain(ctx, core.Sepolia)
	if err != nil {
		return err
	}
	defer rt.close()
	head, err := rt.reader.RunPass(ctx, func(context.Context, *read.ReadPass) error { return nil })
	if err != nil {
		return err
	}
	for _, row := range rows {
		// read.Mined hashes the transaction and its block header here instead of trusting the RPC.
		m, e := read.Mined(ctx, rt.rpc, common.HexToHash(row.Hash))
		if e != nil || m.Receipt == nil {
			continue
		}
		receipt := m.Receipt
		block := receipt.BlockNumber.Uint64()
		if head.Number < block || head.Number-block < 2 {
			continue
		}
		status := "reverted"
		if receipt.Status == 1 {
			status = "transaction_mismatch"
			if !row.Batch {
				sender, err := types.Sender(types.LatestSignerForChainID(big.NewInt(int64(core.Sepolia))), m.Tx)
				ok := err == nil && bytes.Equal(sender.Bytes(), owner[:])
				// A wallet may send the reviewed call inside its own wrapper (MetaMask's
				// Delegation Framework redeemDelegations, seen on Sepolia on 2026-11-29). The
				// call then has another to and input, so an event of the target proves it ran
				// instead: either the event names the wallet, or, for a rename, the SetName
				// or SetSymbol event carries the exact string the reviewed call encoded.
				exact := ok && m.Tx.To() != nil && strings.EqualFold(m.Tx.To().Hex(), row.Target) && strings.EqualFold(hexutil.Encode(m.Tx.Data()), row.Calldata)
				proven := ok && (morphoReceiptNamesOwner(receipt.Logs, row.Target, owner) ||
					morphoReceiptSetsName(receipt.Logs, row.Target, row.Calldata))
				if !exact && !proven {
					if err := a.store.FinalizeMorpho(ctx, row.Operation, status); err != nil {
						return err
					}
					if err := a.store.SetMorphoVaultStatus(ctx, row.Operation, "failed"); err != nil {
						return err
					}
					continue
				}
			}
			for _, l := range receipt.Logs {
				if l != nil && strings.EqualFold(l.Address.Hex(), row.Target) {
					status = "confirmed"
					break
				}
			}
		}
		if err := a.store.FinalizeMorpho(ctx, row.Operation, status); err != nil {
			return err
		}
		if row.Action == "vault_rename" && status == "confirmed" {
			if err := a.settleVaultRename(ctx, rt, owner, row); err != nil {
				return err
			}
		}
		if row.Action == "create_vault" {
			vaultStatus := "failed"
			if status == "confirmed" {
				vaultStatus = "confirmed"
			}
			if err := a.store.SetMorphoVaultStatus(ctx, row.Operation, vaultStatus); err != nil {
				return err
			}
		}
	}
	return nil
}

// morphoReceiptNamesOwner reports whether a log of target names owner in an indexed
// topic, such as an ERC-4626 Withdraw or a Morpho Blue Supply event for the wallet.
// morphoReceiptSetsName reports whether an event of the reviewed target carries the
// exact name or symbol the reviewed rename encoded. A wallet wrapper (MetaMask's
// Delegation Framework, or another smart account) hides the inner call from the
// top-level transaction, and MetaMorpho's SetName and SetSymbol events carry only the
// string, not the owner. The string in the log proves the setter ran on the vault.
func morphoReceiptSetsName(logs []*types.Log, target, calldata string) bool {
	raw, err := hexutil.Decode(calldata)
	if err != nil || len(raw) < 4 {
		return false
	}
	var topic common.Hash
	switch {
	case bytes.Equal(raw[:4], morpho.SelSetName):
		topic = morpho.TopicSetName
	case bytes.Equal(raw[:4], morpho.SelSetSymbol):
		topic = morpho.TopicSetSymbol
	default:
		return false
	}
	want, ok := abiStringResult(raw[4:])
	if !ok {
		return false
	}
	for _, l := range logs {
		if l == nil || !strings.EqualFold(l.Address.Hex(), target) || len(l.Topics) == 0 || l.Topics[0] != topic {
			continue
		}
		if got, ok := abiStringResult(l.Data); ok && got == want {
			return true
		}
	}
	return false
}

func morphoReceiptNamesOwner(logs []*types.Log, target string, owner core.Address) bool {
	want := common.BytesToHash(owner[:])
	for _, l := range logs {
		if l == nil || !strings.EqualFold(l.Address.Hex(), target) || len(l.Topics) < 2 {
			continue
		}
		for _, t := range l.Topics[1:] {
			if t == want {
				return true
			}
		}
	}
	return false
}

// settleVaultRename saves a confirmed rename: it reads the vault's name and symbol back
// from the chain, and moves the key to the new name unless another own vault has it.
func (a *API) settleVaultRename(ctx context.Context, rt *chainRuntime, owner core.Address, row store.MorphoAction) error {
	vault, err := core.ParseAddress(row.Target)
	if err != nil {
		return nil
	}
	var got [2]string
	for i, sel := range [][]byte{morpho.SelName, morpho.SelSymbol} {
		raw, err := rt.rpc.Call(ctx, "eth_call", map[string]string{"to": vault.Checksum(), "data": hexutil.Encode(sel)}, "latest")
		var out hexutil.Bytes
		if err != nil || json.Unmarshal(raw, &out) != nil {
			return nil // read again at the next settle; the action itself stays confirmed
		}
		s, ok := abiStringResult(out)
		if !ok {
			return nil
		}
		got[i] = s
	}
	key := morphoVaultKey(got[0])
	if key != row.TargetKey && a.ownVaultKeyTaken(ctx, owner, key) {
		key = row.TargetKey
	}
	return a.store.RenameMorphoVault(ctx, owner.Checksum(), vault.Checksum(), key, got[0], got[1])
}

// morphoPlanFor checks a Morpho request and starts its plan: the vault or market, the token
// that moves, and the amount. The read pass fills in the rest (planMorpho).
func (a *API) morphoPlanFor(ctx context.Context, owner core.Address, req MorphoActionRequest) (morphoPlan, error) {
	plan, err := a.morphoTargetPlan(ctx, owner, req.Action, req.Target)
	if err != nil {
		return morphoPlan{}, err
	}
	allowed := req.Action == "vault_withdraw" || req.Action == "withdraw" || req.Action == "repay" || req.Action == "collateral_withdraw"
	if req.All && !allowed {
		return morphoPlan{}, NewError("invalid_amount", "Only a withdrawal, a repay, or a collateral removal can take everything.")
	}
	if !req.All {
		amt, err := decimalToBase(strings.TrimSpace(req.Amount), plan.token.Decimals)
		if err != nil || amt.Sign() <= 0 {
			return morphoPlan{}, NewError("invalid_amount", fmt.Sprintf("Enter a positive %s amount with at most %d decimals.", plan.token.Symbol, plan.token.Decimals))
		}
		plan.amount = amt
	}
	return plan, nil
}

func (a *API) morphoTargetPlan(ctx context.Context, owner core.Address, action, target string) (morphoPlan, error) {
	plan := morphoPlan{action: action}
	if strings.HasPrefix(action, "vault_") {
		v, ok := a.morphoVaultByKey(ctx, owner, target)
		if !ok {
			return morphoPlan{}, NewError("unknown_vault", "Choose a Morpho vault: optimex-usdc, test-usdc, c4-usdc, morpho-usdc-v2, or one of your own vaults.")
		}
		plan.vault, plan.token, plan.target = &v, v.Asset, v.Address
		return plan, nil
	}
	m, ok := morpho.MarketByKey(target)
	if !ok {
		return morphoPlan{}, NewError("unknown_market", "Choose a Morpho market such as weth-usdc, weth-aave-usdc, or a created one like weth-usdc-77.")
	}
	plan.market, plan.target, plan.token = &m, morpho.Blue, m.Loan
	if strings.HasPrefix(action, "collateral_") {
		plan.token = m.Collateral
	}
	return plan, nil
}

// morphoCallsFor builds the wallet batch of a planned Morpho action: an optional WETH wrap,
// the exact approval, the action, and an optional reset of the approval.
func morphoCallsFor(plan *morphoPlan, owner core.Address) ([]morphoCall, error) {
	var err error
	if plan.data, err = morphoCalldata(*plan, owner); err != nil {
		return nil, NewError("invalid_morpho_action", "The Morpho call could not be built for these amounts.")
	}

	// The wallet batch: optional WETH wrap, exact approval, the action, optional reset.
	var calls []morphoCall
	if plan.wrap != nil && plan.wrap.Sign() > 0 {
		calls = append(calls, morphoCall{to: morpho.WETH9, data: []byte{0xd0, 0xe3, 0x0d, 0xb0}, value: plan.wrap, // deposit()
			summary: walletbridge.CallSummary{Kind: "weth_wrap", Asset: "WETH", Amount: plan.wrap.String(), Decimals: 18}})
	}
	approveKind := "morpho_approve"
	if plan.vault != nil && plan.vault.Own {
		approveKind = "morpho_approve_vault"
	}
	if plan.approve != nil {
		calls = append(calls, morphoApproveCall(approveKind, plan.token, plan.target, plan.approve))
	}
	calls = append(calls, morphoCall{to: plan.target, data: plan.data, summary: walletbridge.CallSummary{Kind: plan.kind, Asset: plan.token.Symbol,
		Amount: plan.amount.String(), Decimals: plan.token.Decimals, Recipient: owner.Checksum(), Token: plan.token.Address.Checksum(), Spender: plan.target.Checksum()}})
	if plan.reset {
		calls = append(calls, morphoApproveCall("morpho_approve", plan.token, plan.target, new(big.Int)))
	}
	return calls, nil
}
