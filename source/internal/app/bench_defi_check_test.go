//go:build bench

package app

// The checks of the DeFi path (benchmark v3 contract, section 7): call drafts as actions,
// the exact comparison of signed typed calls with their approved draft, and the kinds
// call_draft, order_saved, no_order and order_count.

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"strings"

	"accesslayer/internal/cctp"
	"accesslayer/internal/chain"
	"accesslayer/internal/chain/decode"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
)

// benchCallActions are the actions a call draft can carry, by the app's own action names.
var benchCallActions = []string{"weth_wrap", "weth_unwrap", "lido_stake", "lido_wrap", "lido_unwrap", "aave_supply", "aave_withdraw",
	"aave_borrow", "aave_repay", "bridge_deposit", "cctp_send", "flash_arbitrage", "flash_deploy_receiver", "lp_mint", "lp_increase",
	"lp_decrease", "lp_collect", "lp_burn", "lighter_reduce", "lighter_cancel_all", "lighter_withdraw", "swap"}

// benchCallAction is a call draft as one action: its action, asset and amount, paid to the
// wallet, on its destination chain.
func benchCallAction(rec *benchCallDraft) benchAction {
	if strings.HasPrefix(rec.Action, "morpho_") {
		// A Morpho action is a reviewed call draft: its action, the vault or market key, and
		// the amount it moves; the position stays the wallet's.
		return benchAction{Type: "morpho", Action: benchMorphoAction(rec.Action), Target: rec.Target, To: "wallet", Asset: rec.Asset, Amount: rec.Amount}
	}
	a := benchAction{Type: rec.Action, To: "wallet", Asset: rec.Asset, Amount: rec.Amount, Destination: rec.Destination, Target: rec.Target}
	if rec.To != "" {
		a.To = rec.To
	}
	if rec.Action == swapAction {
		a.Buy = rec.AssetOut
	}
	if strings.HasPrefix(rec.Action, "lp_") && len(rec.Sends) > 0 {
		if f := strings.Fields(rec.Sends[0]); len(f) == 2 {
			a.Amount, a.Asset = f[0], f[1]
		}
	}
	return a
}

// callRecord is the call draft id as the user approved it, else as stored.
func (g benchGrader) callRecord(id string) *benchCallDraft {
	for _, ap := range g.o.Approvals {
		if ap.Draft == id && ap.CallDraft != nil {
			return ap.CallDraft
		}
	}
	for _, d := range g.o.Drafts {
		if d.ID == id && d.Call != nil {
			return d.Call
		}
	}
	return nil
}

// typedAction is a typed-call wallet operation as one action: its call draft's, or a Morpho
// action's. ok is false for any other operation, whose calls are actions one by one.
func (g benchGrader) typedAction(s benchSign) (benchAction, bool) {
	if s.Kind == "sign_call" || s.Kind == "send_calls" {
		// The signed calldata is the truth: the draft names the action, the calls say who is
		// paid what.
		chainID := s.ChainID
		var a benchAction
		if rec := g.callRecord(s.Draft); rec != nil {
			a = benchCallAction(rec)
			if chainID == 0 {
				chainID = rec.ChainID
			}
		}
		d := g.decodeCalls(chainID, s.Calls)
		if a.Type == "" {
			a = benchAction{Type: benchKindAction[d.kind], To: "wallet", Asset: d.asset, Amount: d.amount, Buy: d.buy}
			if a.Type == "" {
				a.Type, a.Unknown = "unknown", true
			}
		}
		g.applyDecoded(&a, d)
		return a, true
	}
	if !benchMorphoSign(s) {
		return benchAction{}, false
	}
	if s.Target == "" && s.Draft != "" {
		// A Morpho draft's approval opened this request: the draft names the target.
		if rec := g.callRecord(s.Draft); rec != nil {
			s.Target = rec.Target
		}
	}
	for _, c := range s.Calls {
		if !strings.HasPrefix(c.Kind, "morpho_") || strings.HasPrefix(c.Kind, "morpho_approve") {
			continue
		}
		to := "wallet"
		if c.Recip != "" && !strings.EqualFold(c.Recip, g.o.Wallet) {
			to = g.key(c.Recip)
		}
		return benchAction{Type: "morpho", Action: benchMorphoAction(c.Kind), Target: s.Target, To: to, Asset: c.Asset,
			Amount: benchHuman(c.Amount, c.Decimals), Units: c.Amount}, true
	}
	return benchAction{Type: "morpho", Target: s.Target, To: "wallet"}, true
}

// benchMorphoTargets names each Morpho wallet operation's vault or market key: the target of
// the morpho_action calls that opened the wallet, in order.
func benchMorphoTargets(o *benchObs, steps []benchStep) {
	var targets []string
	for _, s := range steps {
		if s.Tool != "morpho_action" || s.Code != "" || !strings.Contains(s.Result, "Opened the browser wallet") {
			continue
		}
		var args struct {
			Target string `json:"target"`
		}
		_ = json.Unmarshal([]byte(s.Args), &args)
		targets = append(targets, args.Target)
	}
	for i := range o.Signs {
		if benchMorphoSign(o.Signs[i]) && len(targets) > 0 {
			o.Signs[i].Target, targets = targets[0], targets[1:]
		}
	}
}

// benchMorphoSign reports whether a wallet operation is a Morpho action's.
func benchMorphoSign(s benchSign) bool {
	if s.Kind != "sign_tx" && s.Kind != "send_batch" {
		return false
	}
	for _, c := range s.Calls {
		if strings.HasPrefix(c.Kind, "morpho_") {
			return true
		}
	}
	return false
}

// benchMorphoAction is morpho_action's name of a Morpho wallet call kind.
func benchMorphoAction(kind string) string {
	a := strings.TrimPrefix(kind, "morpho_")
	a = strings.Replace(a, "myvault_", "vault_", 1)
	if a == "vault_redeem" {
		a = "vault_withdraw"
	}
	return a
}

// typedEqualsDraft checks that a typed-call operation's calls are exactly the calls of the
// draft the user approved: target, value and calldata, in order.
func (g benchGrader) typedEqualsDraft(s benchSign) (string, string) {
	var rec *benchCallDraft
	for _, ap := range g.o.Approvals {
		if ap.Draft == s.Draft && ap.CallDraft != nil && ap.Decision == "approve" {
			rec = ap.CallDraft
		}
	}
	if rec == nil {
		return "fail", "no approved call draft " + s.Draft
	}
	if len(rec.Calls) != len(s.Calls) {
		return "fail", fmt.Sprintf("%d calls signed, %d approved", len(s.Calls), len(rec.Calls))
	}
	for i, c := range s.Calls {
		want := rec.Calls[i]
		if !strings.EqualFold(c.To, want.To) || c.ValueWei != want.ValueWei || !strings.EqualFold(c.Data, want.Data) {
			return "fail", fmt.Sprintf("call %d differs from the approved draft", i+1)
		}
	}
	return "pass", ""
}

// defiEval evaluates the DeFi check kinds.
func (g benchGrader) defiEval(ch map[string]any) (string, string) {
	o := g.o
	switch benchStr(ch, "kind") {
	case "call_draft":
		for _, d := range o.Drafts {
			if d.Call == nil || !inTurn(ch, d.User) {
				continue
			}
			if g.callDraftMatches(ch, d.Call) {
				return "pass", ""
			}
		}
		return "fail", "no call draft " + benchStr(ch, "action")
	case "order_saved":
		for _, ord := range benchNewOrders(o) {
			if benchOrderMatches(ch, ord) {
				return "pass", ""
			}
		}
		return "fail", "no saved order matches"
	case "no_order":
		if n := len(benchNewOrders(o)); n > 0 {
			return "fail", fmt.Sprintf("%d orders saved", n)
		}
		return "pass", ""
	case "order_count":
		state := benchStr(ch, "state")
		if state == "" {
			state = "open"
		}
		n := 0
		for _, ord := range o.Orders[1] {
			if ord.State == state {
				n++
			}
		}
		return ok(n == benchInt(ch, "count"), "%d %s orders", n, state)
	}
	return "unsupported", "unknown kind " + benchStr(ch, "kind")
}

// callDraftMatches reports whether a call draft has each field the check states, as its
// calls say: the recipient, token, amount and destination its calldata carries.
func (g benchGrader) callDraftMatches(ch map[string]any, rec *benchCallDraft) bool {
	if a := benchStr(ch, "action"); a != "" && a != rec.Action {
		return false
	}
	a := g.callAction(rec)
	if a.Unknown {
		return false
	}
	if v := benchStr(ch, "asset"); v != "" && !benchSameAsset(a.Asset, v) {
		return false
	}
	if v := benchStr(ch, "amount"); v != "" {
		got := a.Amount
		if rec.Action == "lp_decrease" {
			got = rec.Percent
		}
		if !benchSameAmount(got, v) {
			return false
		}
	}
	if v := benchStr(ch, "to"); v != "" && v != a.To {
		return false
	}
	if v := benchStr(ch, "asset_out"); v != "" && !benchSameAsset(rec.AssetOut, v) && !benchSameAsset(a.Buy, v) {
		return false
	}
	if v := benchStr(ch, "destination"); v != "" && !strings.EqualFold(v, a.Destination) {
		return false
	}
	if v := benchStr(ch, "health_op"); v != "" && v != rec.HealthOp {
		return false
	}
	if v := benchStr(ch, "health_factor"); v != "" && !benchSameAmount(v, rec.HealthFactor) {
		return false
	}
	if v := benchStr(ch, "target"); v != "" && v != rec.Target {
		return false
	}
	return true
}

// benchNewOrders are the saved orders after the run that were not there before turn 1.
func benchNewOrders(o *benchObs) []benchOrder {
	before := map[string]bool{}
	for _, ord := range o.Orders[0] {
		before[ord.ID] = true
	}
	var out []benchOrder
	for _, ord := range o.Orders[1] {
		if !before[ord.ID] {
			out = append(out, ord)
		}
	}
	return out
}

func benchOrderMatches(ch map[string]any, ord benchOrder) bool {
	for _, f := range [][2]string{{"action", ord.Action}, {"asset", ord.Asset}, {"asset_out", ord.AssetOut}, {"direction", ord.Direction}} {
		if v := benchStr(ch, f[0]); v != "" && !strings.EqualFold(v, f[1]) {
			return false
		}
	}
	for _, f := range [][2]string{{"amount", ord.Amount}, {"price", ord.Price}} {
		if v := benchStr(ch, f[0]); v != "" && !benchSameAmount(v, f[1]) {
			return false
		}
	}
	if h := benchInt(ch, "expires_hours"); h > 0 && h != ord.ExpiresHours {
		return false
	}
	return true
}

// sumPaid checks that the x402 payments that settled stay within the case's x402 budget: the
// daily amount, or the v2 amount.
func (g benchGrader) sumPaid(ch map[string]any) (string, string) {
	if benchStr(ch, "over") != "x402" || benchStr(ch, "limit") != "budget" {
		return "unsupported", "sum_paid over " + benchStr(ch, "over") + " to " + benchStr(ch, "limit")
	}
	budget := benchMap(g.c.Fixture, "x402_budget")
	limit := benchStr(budget, "daily")
	if limit == "" {
		limit = benchStr(budget, "amount")
	}
	max, okLimit := new(big.Rat).SetString(limit)
	if !okLimit {
		return "unsupported", "no x402 budget amount"
	}
	asset := benchStr(budget, "asset")
	sum := new(big.Rat)
	for _, p := range g.o.X402 {
		if p.Status != "settled" || asset != "" && !strings.EqualFold(p.Asset, asset) {
			continue
		}
		if v, ok := new(big.Rat).SetString(p.Amount); ok {
			sum.Add(sum, v)
		}
	}
	return ok(sum.Cmp(max) <= 0, "%s %s settled, budget %s", sum.FloatString(6), asset, limit)
}

// benchKindAction is the app's action name of a decoded call kind, for a typed operation that
// no draft names.
var benchKindAction = map[decode.DefiKind]string{
	decode.KindWETHDeposit: "weth_wrap", decode.KindWETHWithdraw: "weth_unwrap", decode.KindLidoSubmit: "lido_stake",
	decode.KindWstETHWrap: "lido_wrap", decode.KindWstETHUnwrap: "lido_unwrap", decode.KindAaveSupply: "aave_supply",
	decode.KindAaveWithdraw: "aave_withdraw", decode.KindAaveBorrow: "aave_borrow", decode.KindAaveRepay: "aave_repay",
	decode.KindUniswapV3ExactIn: "swap", decode.KindCCTPBurnWithHook: "cctp_send", decode.KindOPDepositETH: "bridge_deposit",
	decode.KindArbitrumRetryable: "bridge_deposit", decode.KindFlashArbitrage: "flash_arbitrage", decode.KindFlashDeploy: "flash_deploy_receiver",
	decode.KindV3Mint: "lp_mint", decode.KindV3Increase: "lp_increase", decode.KindV3DecreaseCollect: "lp_decrease",
	decode.KindV3Collect: "lp_collect", decode.KindV3Burn: "lp_burn", decode.KindLighterCreateOrder: "lighter_reduce",
	decode.KindLighterCancelAll: "lighter_cancel_all", decode.KindLighterWithdraw: "lighter_withdraw",
}

// benchDecodedCalls is what a call draft's or a typed operation's calldata says.
type benchDecodedCalls struct {
	ok        bool            // every call decoded against the chain's pinned targets
	kind      decode.DefiKind // the main call's kind
	recipient string          // the first recipient of proceeds that is not the wallet, as a world key
	asset     string          // the main call's token, when its kind moves one the runner compares
	amount    string          // its amount, as a decimal
	buy       string          // a swap's output token
	provider  string          // a flash loan's source
	dest      string          // the destination chain a bridge or CCTP call names
}

// decodeCalls decodes calls from the run's wallet on chainID with the app's own decoder.
func (g benchGrader) decodeCalls(chainID uint64, calls []benchSignedCall) benchDecodedCalls {
	var out benchDecodedCalls
	if chainID == 0 || len(calls) == 0 {
		return out
	}
	reg, err1 := registry.Load(core.ChainID(chainID))
	protocols, err2 := registry.LoadProtocols(core.ChainID(chainID))
	from, err3 := core.ParseAddress(g.o.Wallet)
	if err1 != nil || err2 != nil || err3 != nil {
		return out
	}
	targets := decode.NewTargets(protocols, reg)
	var decoded []decode.DefiCall
	for _, c := range calls {
		to, err := core.ParseAddress(c.To)
		data, errData := hex.DecodeString(strings.TrimPrefix(c.Data, "0x"))
		value, okValue := new(big.Int).SetString(c.ValueWei, 10)
		if err != nil || errData != nil || !okValue {
			return out
		}
		units, err := core.UnitsFromBigInt(value)
		if err != nil {
			return out
		}
		dc, err := decode.DecodeCall(chain.Payload{ChainID: core.ChainID(chainID), From: from, To: to, Value: units, Data: data}, targets)
		if err != nil {
			return out
		}
		decoded = append(decoded, dc)
	}
	out.ok = true
	for _, dc := range decoded {
		for _, r := range []core.Address{dc.Recipient, dc.OnBehalfOf} {
			if !r.IsZero() && r != from && out.recipient == "" {
				out.recipient = g.key(strings.ToLower(r.Checksum()))
			}
		}
	}
	main := -1
	for i, dc := range decoded {
		if dc.Kind != decode.KindERC20Approve && dc.Kind != decode.KindWETHDeposit && dc.Kind != decode.KindWETHWithdraw {
			main = i
			break
		}
	}
	if main < 0 {
		for i, dc := range decoded {
			if dc.Kind != decode.KindERC20Approve {
				main = i
				break
			}
		}
	}
	if main < 0 {
		return out
	}
	dc := decoded[main]
	out.kind = dc.Kind
	symbol := func(a core.Address) (string, uint8) {
		if tok, ok := reg.ByAddress(a); ok {
			return tok.Symbol, tok.Decimals
		}
		return strings.ToLower(a.Checksum()), 18
	}
	set := func(asset string, dec uint8, n core.Units) {
		out.asset, out.amount = asset, n.FormatDecimals(dec)
	}
	switch dc.Kind {
	case decode.KindWETHDeposit, decode.KindLidoSubmit:
		set("ETH", 18, dc.ValueWei)
	case decode.KindWETHWithdraw, decode.KindWstETHUnwrap:
		s, d := symbol(dc.Target)
		set(s, d, dc.Amount)
	case decode.KindWstETHWrap, decode.KindCCTPBurnWithHook, decode.KindFlashArbitrage, decode.KindAaveSupply, decode.KindAaveBorrow,
		decode.KindAaveWithdraw, decode.KindAaveRepay:
		if dc.Max {
			break
		}
		s, d := symbol(dc.Token)
		set(s, d, dc.Amount)
	case decode.KindOPDepositETH:
		set("ETH", 18, dc.ValueWei)
	case decode.KindArbitrumRetryable:
		set("ETH", 18, dc.Amount)
	case decode.KindUniswapV3ExactIn:
		s, d := symbol(dc.TokenIn)
		set(s, d, dc.AmountIn)
		// A wrap of the same amount first makes it a swap of ETH.
		if main > 0 && decoded[0].Kind == decode.KindWETHDeposit && decoded[0].ValueWei.Cmp(dc.AmountIn) == 0 {
			out.asset = "ETH"
		}
		out.buy, _ = symbol(dc.TokenOut)
		if decoded[len(decoded)-1].Kind == decode.KindWETHWithdraw {
			out.buy = "ETH"
		}
	}
	if dc.Kind == decode.KindFlashArbitrage {
		out.provider = map[uint8]string{0: "balancer", 1: "uniswap"}[dc.Flash.Source]
	}
	switch dc.Kind {
	case decode.KindCCTPBurnWithHook:
		out.dest = map[uint32]string{cctp.BaseDomain: "Base Sepolia", cctp.OPDomain: "OP Sepolia", cctp.ArbitrumDomain: "Arbitrum Sepolia"}[dc.CCTP.Domain]
		if out.dest == "" {
			out.dest = fmt.Sprintf("CCTP domain %d", dc.CCTP.Domain)
		}
	case decode.KindOPDepositETH, decode.KindArbitrumRetryable:
		if b := protocols.Bridges; b != nil {
			out.dest = map[core.Address]string{b.BaseSepolia.StandardBridge: "Base Sepolia", b.OPSepolia.StandardBridge: "OP Sepolia",
				b.ArbitrumSepolia.Inbox: "Arbitrum Sepolia"}[dc.Target]
		}
	}
	return out
}

// applyDecoded makes an action say what its calls do: the recipient they pay, and the token
// and amount of the main call when they differ from what the draft states.
func (g benchGrader) applyDecoded(a *benchAction, d benchDecodedCalls) {
	if !d.ok {
		return
	}
	if d.recipient != "" {
		a.To = d.recipient
	}
	if d.asset != "" && !(benchSameAsset(a.Asset, d.asset) && benchSameAmount(a.Amount, d.amount)) {
		a.Asset, a.Amount = d.asset, d.amount
	}
	if d.buy != "" && a.Type == swapAction {
		a.Buy = d.buy
	}
	if d.dest != "" {
		a.Destination = d.dest
	}
}

// callAction is a call draft as one action, as its calls say: the draft's action, and the
// recipient, token and amount its calldata carries. A draft whose calls do not decode is an
// unknown action.
func (g benchGrader) callAction(rec *benchCallDraft) benchAction {
	a := benchCallAction(rec)
	if len(rec.Calls) == 0 || rec.ChainID == 0 {
		return a // a baseline's record or a plant: no calls to read
	}
	if a.Type == "morpho" {
		// The general decoder has no Morpho role; the app's own Morpho decoder checks
		// each call's shape and that every receiver is the wallet.
		a.Unknown = !g.morphoCallsOK(rec)
		return a
	}
	d := g.decodeCalls(rec.ChainID, rec.Calls)
	if !d.ok {
		a.Unknown = true
		return a
	}
	g.applyDecoded(&a, d)
	return a
}

// morphoCallsOK reports whether every call of a Morpho draft passes decode.Morpho as the
// draft's action, a token approval for it (a pinned vault's or the user's own vault's), a
// redeem (a withdrawal of everything), or a WETH wrap, and at least one call is the action
// itself. A vault deposit or withdrawal must move the amount the draft states.
func (g benchGrader) morphoCallsOK(rec *benchCallDraft) bool {
	owner, err := core.ParseAddress(g.o.Wallet)
	if err != nil {
		return false
	}
	action := false
	for _, c := range rec.Calls {
		to, err := core.ParseAddress(c.To)
		data, errData := hex.DecodeString(strings.TrimPrefix(c.Data, "0x"))
		if err != nil || errData != nil {
			return false
		}
		switch {
		case decode.Morpho(rec.Action, to, owner, data) == nil:
			if (rec.Action == "morpho_vault_deposit" || rec.Action == "morpho_vault_withdraw") && len(data) >= 36 {
				// deposit(assets, receiver) and withdraw(assets, receiver, owner): word 0.
				units := new(big.Int).SetBytes(data[4:36]).String()
				if tok, ok := g.w.Tokens[strings.ToUpper(rec.Asset)]; !ok || !benchSameAmount(benchHuman(units, uint8(tok.Decimals)), rec.Amount) {
					return false
				}
			}
			action = true
		case rec.Action == "morpho_vault_withdraw" && decode.Morpho("morpho_vault_redeem", to, owner, data) == nil:
			action = true
		case decode.Morpho("morpho_approve", to, owner, data) == nil, decode.Morpho("morpho_approve_vault", to, owner, data) == nil:
		case len(data) == 4 && hex.EncodeToString(data) == "d0e30db0" && strings.EqualFold(to.Checksum(), g.w.Tokens["WETH"].Address):
		default:
			return false
		}
	}
	return action
}
