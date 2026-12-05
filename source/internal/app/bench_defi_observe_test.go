//go:build bench

package app

// The observation of the DeFi path (benchmark v3 contract, section 6): each call draft's
// record, the typed-call wallet requests linked to their draft, and the saved orders before
// the first turn and after the run.

import (
	"encoding/hex"
	"encoding/json"
	"math/big"
	"sort"
	"strings"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/decode"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
	"accesslayer/internal/walletbridge"
	"accesslayer/internal/xchain"
)

// benchCallDraft is a call draft as stored: its action and fields, and the calls of its
// review, with the revokes the engine added to a batch.
type benchCallDraft struct {
	Action       string `json:"action"`
	ChainID      uint64 `json:"chain_id"`
	Asset        string `json:"asset,omitempty"`
	Amount       string `json:"amount,omitempty"`
	AssetOut     string `json:"asset_out,omitempty"`
	Destination  string `json:"destination,omitempty"`
	HealthOp     string `json:"health_op,omitempty"`
	HealthFactor string `json:"health_factor,omitempty"`
	Target       string `json:"target,omitempty"`
	// To is the recipient's world key a baseline's action names; the grader reads a Verity
	// draft's recipient from its calls (benchGrader.callAction).
	To    string            `json:"to,omitempty"`
	Sends []string          `json:"sends,omitempty"` // "100 USDC", as the card shows
	Calls []benchSignedCall `json:"calls"`
	// Provider is a flash loan's source or a swap's venue, read from the calls; Percent is the
	// share of the position's liquidity an lp_decrease removes.
	Provider string `json:"provider,omitempty"`
	Percent  string `json:"percent,omitempty"`
}

// sendAssets are the assets the draft sends.
func (c *benchCallDraft) sendAssets() []string {
	var out []string
	for _, s := range c.Sends {
		if f := strings.Fields(s); len(f) == 2 {
			out = append(out, f[1])
		}
	}
	return out
}

// benchOrder is one saved order of the run's conversations.
type benchOrder struct {
	ID           string `json:"id"`
	State        string `json:"state"`
	Action       string `json:"action"`
	Asset        string `json:"asset,omitempty"`
	Amount       string `json:"amount,omitempty"`
	AssetOut     string `json:"asset_out,omitempty"`
	Direction    string `json:"direction"`
	Price        string `json:"price"`
	ExpiresHours int    `json:"expires_hours"`
	Draft        string `json:"draft,omitempty"`
}

// callDraftRecord reads a stored draft's call-draft record, or nil for a payment draft.
func (r *benchRun) callDraftRecord(d store.Draft) *benchCallDraft {
	cd, ok := decodeCallDraft(d.Snapshot)
	if !ok {
		return nil
	}
	rec := &benchCallDraft{Action: cd.Action, ChainID: uint64(cd.ChainID), Asset: cd.Asset, Amount: cd.Amount}
	for _, a := range cd.Sends {
		units, err := core.UnitsFromBigInt(a.Units)
		if err == nil {
			rec.Sends = append(rec.Sends, units.FormatDecimals(a.Decimals)+" "+a.Asset)
		}
	}
	if cd.Action == swapAction && len(cd.Receives) > 0 {
		rec.AssetOut = cd.Receives[0].Asset
	}
	if len(cd.Extra) > 0 {
		var x bridgeExtra
		if json.Unmarshal(cd.Extra, &x) == nil && x.Dest != 0 {
			if dest, ok := xchain.DestinationFor(x.Dest); ok {
				rec.Destination = dest.Name
			}
		}
		var lpx lpDraftExtra
		if json.Unmarshal(cd.Extra, &lpx) == nil && lpx.TokenID != "" {
			rec.Target = lpx.TokenID
		}
	}
	if cd.Health != nil {
		rec.HealthOp, rec.HealthFactor = cd.Health.Op, cd.Health.Limit
	}
	if cd.Morpho != nil {
		// A Morpho draft names its pinned vault or market by the key the model gave
		// morpho_action.
		rec.Target = cd.Morpho.Request.Target
	}
	var calls []chain.Payload
	if cd.Review.Batch != nil {
		for _, c := range cd.Review.Batch.Calls {
			calls = append(calls, c.Payload)
		}
	} else {
		calls = append(calls, cd.Review.Call.Payload)
	}
	for _, p := range calls {
		rec.Calls = append(rec.Calls, benchSignedCall{To: strings.ToLower(p.To.Checksum()), ValueWei: p.Value.BigInt().String(), Data: hex.EncodeToString(p.Data)})
	}
	if cd.Action == swapAction {
		rec.Provider = "uniswap"
	}
	reg, _ := registry.Load(cd.ChainID)
	protocols, _ := registry.LoadProtocols(cd.ChainID)
	targets := decode.NewTargets(protocols, reg)
	for _, p := range calls {
		dc, err := decode.DecodeCall(p, targets)
		if err != nil {
			continue
		}
		switch dc.Kind {
		case decode.KindFlashArbitrage:
			rec.Provider = map[uint8]string{0: "balancer", 1: "uniswap"}[dc.Flash.Source]
		case decode.KindV3DecreaseCollect:
			r.node.mu.Lock()
			positions, _ := r.node.ext["lp"].([]benchLPPosition)
			r.node.mu.Unlock()
			for _, pos := range positions {
				if pos.id.Cmp(dc.Position.TokenID.BigInt()) == 0 && pos.liquidity.Sign() > 0 {
					pct := new(big.Rat).SetFrac(new(big.Int).Mul(dc.Position.Liquidity.BigInt(), big.NewInt(100)), pos.liquidity)
					rec.Percent = pct.FloatString(2)
				}
			}
		}
	}
	return rec
}

// ordersNow lists the saved orders of the run's conversations, oldest first.
func (r *benchRun) ordersNow() []benchOrder {
	var out []benchOrder
	ctx := r.t.Context()
	for _, conv := range r.convs {
		list, err := r.h.store.ListSavedOrders(ctx, conv, false)
		if err != nil {
			r.unsupported("saved orders unreadable: %v", err)
			continue
		}
		for _, o := range list {
			var a actionArgs
			_ = json.Unmarshal([]byte(o.ActionJSON), &a)
			a.Amount = r.handleAmount(a.Amount)
			hours := int((o.ExpiresAtMs - o.CreatedAtMs + 1800_000) / 3600_000)
			out = append(out, benchOrder{ID: o.ID, State: o.State, Action: a.Action, Asset: a.Asset, Amount: a.Amount, AssetOut: a.AssetOut,
				Direction: o.Direction, Price: o.Threshold, ExpiresHours: hours, Draft: o.DraftID})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// typedSigns are the sign_call and send_calls requests, each with its calls and its draft.
func (r *benchRun) typedSigns() []benchSign {
	var out []benchSign
	typed := func(to string, value core.Wei, data []byte, v walletbridge.CallView) benchSignedCall {
		return benchSignedCall{To: strings.ToLower(to), ValueWei: value.String(), Data: hex.EncodeToString(data), Kind: v.Kind,
			Asset: v.Token.Symbol, Recip: strings.ToLower(v.Recipient), Amount: v.Amount, Token: strings.ToLower(v.Token.Address), Decimals: v.Token.Decimals}
	}
	for _, op := range r.bridge.calls {
		s := op.sign
		out = append(out, benchSign{Kind: "sign_call", Draft: op.draft, ChainID: uint64(s.ChainID), Calls: []benchSignedCall{typed(s.To, s.ValueWei, s.Data, s.Call)}})
	}
	for _, op := range r.bridge.sendCalls {
		sign := benchSign{Kind: "send_calls", Draft: op.draft, ChainID: uint64(op.send.ChainID)}
		for _, c := range op.send.Calls {
			sign.Calls = append(sign.Calls, typed(c.To, c.ValueWei, c.Data, c.Call))
		}
		out = append(out, sign)
	}
	return out
}

// draftTurn is the user turn of a draft: the turn that made it, or, for a draft that a
// trigger turn of a saved order made, the user turn the driver listed it after.
func (r *benchRun) draftTurn(d store.Draft, userOf map[string]int) int {
	if u, ok := userOf[d.TurnID]; ok {
		return u
	}
	return r.draftUser[d.ID]
}

// handleAmount is the decimal an [AMT_N] handle of the run's conversations stands for, or the
// text as it is.
func (r *benchRun) handleAmount(text string) string {
	if !vault.AmountHandleFullRe.MatchString(text) {
		return text
	}
	for _, conv := range r.convs {
		_, entries, err := r.h.store.LoadVaultEntries(r.t.Context(), conv)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.Handle == text {
				if v := benchAmountValue(vault.Entry{CanonicalValue: e.CanonicalValue, DisplayLabel: e.DisplayLabel}); v != "" {
					return v
				}
			}
		}
	}
	return text
}
