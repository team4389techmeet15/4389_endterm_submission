package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"

	"accesslayer/internal/calc"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/privacy/screen"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

// calcEvalTool is the pure local symbolic calculator tool. It evaluates exact
// base-unit arithmetic and conditional expressions over vault [AMT_N] handles
// (and typed decimals) with zero network egress.
const calcEvalTool = "calc_eval"

// maxCalcDerivedPerTurn caps how many derived handles one turn may register.
const maxCalcDerivedPerTurn = 32

var calcSpec = turn.Spec{
	Reads:  turn.ReadsPrivate,
	Egress: turn.EgressNone,
	Effect: turn.EffectNone,
}

const (
	calcStepIDArg  = `{"type":"string","pattern":"^[a-z][a-z0-9_]{0,15}$","maxLength":16}`
	calcOperandArg = `{"type":"string","pattern":"^(\\[AMT_[1-9][0-9]*\\]|(0|[1-9][0-9]*)(\\.[0-9]+)?|[a-z][a-z0-9_]{0,15})$","maxLength":40}`
	calcFactorArg  = `{"type":"string","pattern":"^((0|[1-9][0-9]{0,8})(\\.[0-9]{1,6})?|[a-z][a-z0-9_]{0,15})$","maxLength":16}`
	calcElseArg    = `{"type":"string","pattern":"^(none|\\[AMT_[1-9][0-9]*\\]|(0|[1-9][0-9]*)(\\.[0-9]+)?|[a-z][a-z0-9_]{0,15})$","maxLength":40}`
)

func (s *toolScope) calcTool() turnTool {
	obj := func(props, required string) string {
		return `{"type":"object","properties":{` + props + `},"required":[` + required + `],"additionalProperties":false}`
	}
	step := obj(`"id":`+calcStepIDArg+
		`,"scale":`+obj(`"of":`+calcOperandArg+`,"by":`+calcFactorArg, `"of","by"`)+
		`,"divide":`+obj(`"of":`+calcOperandArg+`,"by":`+calcOperandArg, `"of","by"`)+
		`,"subtract":`+obj(`"from":`+calcOperandArg+`,"minus":`+calcOperandArg, `"from","minus"`)+
		`,"sum":`+obj(`"of":{"type":"array","items":`+calcOperandArg+`,"maxItems":8}`, `"of"`)+
		`,"compare":`+obj(`"lhs":`+calcOperandArg+`,"op":{"type":"string","enum":["gt","gte","lt","lte","eq"]},"rhs":`+calcOperandArg, `"lhs","op","rhs"`)+
		`,"choose":`+obj(`"cases":{"type":"array","maxItems":8,"items":`+obj(`"when":`+calcStepIDArg+`,"then":`+calcOperandArg, `"when","then"`)+`}`+
		`,"else":`+calcElseArg+`,"asset":`+symbolArgument, `"cases","else"`),
		`"id"`)
	return turnTool{
		name: calcEvalTool,
		spec: calcSpec,
		api:  s.api,
		description: "Exact base-unit arithmetic over [AMT_N] handles and decimals. Each step has id and one of: " +
			"scale (amount * decimal or ratio, rounded down), divide (amount/decimal -> amount, or amount/amount -> ratio), " +
			"subtract (clamps at 0), sum, compare (gt/gte/lt/lte/eq), or choose (first matching compare case, else amount or none). " +
			"Returns derived [AMT_N] handles usable in transfer/swap/action drafts.",
		schema:  schema(`"steps":{"type":"array","maxItems":16,"items":`+step+`}`, `"steps"`),
		execute: s.runCalcEval,
	}
}

func (s *toolScope) runCalcEval(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	req, err := calc.DecodeRequest(raw)
	if err != nil {
		return nil, mapCalcError(err)
	}
	masked := s.out != nil && s.out.hidesCalcAmounts()
	hooks := calc.Hooks{
		Resolve: func(operand string) (calc.Operand, error) {
			return s.resolveCalcOperand(ctx, operand, masked)
		},
		Decimals: s.calcDecimals,
		ChargeCompare: func(_ string, _ []string) error {
			if s.out == nil || s.api == nil {
				return nil
			}
			return s.out.chargeCalcProbe(ctx, s.api.store)
		},
	}

	steps, err := calc.Evaluate(req, hooks)
	if err != nil {
		return nil, mapCalcError(err)
	}

	results := make(map[string]any, len(steps))
	for _, st := range steps {
		switch st.Kind {
		case calc.KindBool:
			results[st.ID] = st.Bool
		case calc.KindRatio:
			results[st.ID] = "ratio"
		case calc.KindNone:
			results[st.ID] = "none"
		case calc.KindAmount:
			handle, err := s.registerCalcAmount(ctx, st)
			if err != nil {
				return nil, err
			}
			if s.out != nil {
				results[st.ID] = s.out.formatCalcAmount(st.Amount, st.Decimals, st.Asset, handle)
			} else {
				results[st.ID] = screen.FormatBalanceForModel(st.Amount, st.Decimals, st.Asset, false) + " " + handle
			}
		}
	}
	return json.Marshal(struct {
		Results map[string]any `json:"results"`
	}{Results: results})
}

func (s *toolScope) resolveCalcOperand(ctx context.Context, raw string, masked bool) (calc.Operand, error) {
	if vault.AmountHandleFullRe.MatchString(raw) {
		a, err := s.resolver().ResolveAmount(ctx, raw, "", 0, false)
		if err != nil {
			return calc.Operand{}, &calc.Error{
				Code:    "amount_unknown",
				Message: "Use an [AMT_N] reference from a balance read, user-typed amount, or earlier calculation.",
			}
		}
		sensitive := false
		switch {
		case a.TrustClass == vault.TrustTrusted:
			sensitive = false
		case a.TrustClass == vault.TrustDerived:
			sensitive = true
		case a.TrustClass == vault.TrustExternal && (a.Meta.Origin == "chain_read" || a.Meta.Origin == "document" || a.Meta.Origin == "note"):
			sensitive = true
		default:
			return calc.Operand{}, &calc.Error{
				Code:    "amount_unknown",
				Message: "External amounts of this type cannot be used in calculations.",
			}
		}
		asset := a.Asset
		typed := a.Meta
		if s.out != nil {
			if bound, ok := s.out.typedBindings(raw); ok {
				typed = bound
			}
		}
		for _, t := range s.typedAmounts {
			if t.Handle == raw && asset == "" {
				asset = t.Asset
			}
		}
		if asset == "" && len(typed.TypedFiat) == 0 && len(typed.TypedAssets) == 1 {
			asset = typed.TypedAssets[0]
		}
		if strings.EqualFold(asset, "AMT") {
			asset = ""
		}
		// Fiat USD amounts from documents/notes stay bound to USD-pegged assets (never ETH).
		if strings.EqualFold(asset, "USD") {
			fiatMeta := typed
			if !slices.ContainsFunc(fiatMeta.TypedFiat, func(tag string) bool { return strings.EqualFold(tag, "USD") }) {
				fiatMeta.TypedFiat = append(append([]string(nil), fiatMeta.TypedFiat...), "USD")
			}
			return calc.Operand{
				Digits:     a.Decimal,
				Handle:     raw,
				Sensitive:  sensitive,
				CheckAsset: checkCalcTypedAsset(fiatMeta, true),
			}, nil
		}
		checkAsset := checkCalcTypedAsset(typed, true)
		if asset == "" {
			return calc.Operand{Digits: a.Decimal, Handle: raw, Sensitive: sensitive, CheckAsset: checkAsset}, nil
		}
		decimals, ok := s.calcDecimals(asset)
		if !ok {
			return calc.Operand{}, &calc.Error{
				Code:    "asset_unknown",
				Message: "Use a supported asset symbol on the active network.",
			}
		}
		base := a.BaseUnits
		if base == nil || a.Decimals != decimals {
			var parsed bool
			base, parsed = calc.ParseBaseUnits(a.Decimal, decimals)
			if !parsed {
				return calc.Operand{}, &calc.Error{
					Code:    "amount_format",
					Message: "Amount exceeds the asset's decimal precision.",
				}
			}
		}
		label := calc.FormatBase(base, decimals) + " " + asset
		switch {
		case a.TrustClass == vault.TrustExternal && a.Meta.Origin == "chain_read":
			label = "balance " + label
		case a.TrustClass == vault.TrustExternal && a.Meta.Origin == "document":
			label = "document " + label
		case a.TrustClass == vault.TrustExternal && a.Meta.Origin == "note":
			label = "note " + label
		case a.TrustClass == vault.TrustDerived && a.Meta.Expr != "":
			label = a.Meta.Expr
		}
		return calc.Operand{
			Asset:      asset,
			Decimals:   decimals,
			Base:       new(big.Int).Set(base),
			Handle:     raw,
			Label:      label,
			Sensitive:  sensitive,
			CheckAsset: checkAsset,
		}, nil
	}

	// Plain decimal operand: allowed directly when amounts are not masked; when masked,
	// must match an exact user-typed trusted amount already recorded in the session vault.
	norm := strings.TrimSpace(raw)
	if !masked {
		if _, ok := calc.ParseBaseUnits(norm, 18); ok {
			var checkAsset func(string) error
			if s.out != nil {
				if typed, ok := s.out.typedBindings(norm); ok {
					checkAsset = checkCalcTypedAsset(typed, false)
				}
			}
			return calc.Operand{Digits: norm, CheckAsset: checkAsset}, nil
		}
		return calc.Operand{}, &calc.Error{
			Code:    "amount_format",
			Message: "Use a valid positive decimal or an [AMT_N] reference.",
		}
	}
	if handle, ok := s.matchTypedVaultDecimal(norm); ok {
		var checkAsset func(string) error
		if s.out != nil {
			var combined vault.AmountMeta
			if typed, ok := s.out.typedBindings(handle); ok {
				combined.TypedFiat = append(combined.TypedFiat, typed.TypedFiat...)
				combined.TypedAssets = append(combined.TypedAssets, typed.TypedAssets...)
			}
			if typed, ok := s.out.typedBindings(norm); ok {
				combined.TypedFiat = append(combined.TypedFiat, typed.TypedFiat...)
				combined.TypedAssets = append(combined.TypedAssets, typed.TypedAssets...)
			}
			checkAsset = checkCalcTypedAsset(combined, true)
		}
		return calc.Operand{Digits: norm, Handle: handle, CheckAsset: checkAsset}, nil
	}
	return calc.Operand{}, &calc.Error{
		Code:    "amount_not_typed",
		Message: "When privacy mode masks amounts, use an [AMT_N] reference or an exact number the user typed.",
	}
}

// checkCalcTypedAsset enforces fiat-currency and prior-turn asset bindings from typed
// vault entries so calc_eval cannot launder "$50" into 50 ETH or "100 USDC" into 100 ETH.
func checkCalcTypedAsset(typed vault.AmountMeta, checkAssets bool) func(string) error {
	if len(typed.TypedFiat) == 0 && (!checkAssets || len(typed.TypedAssets) == 0) {
		return nil
	}
	return func(asset string) error {
		if len(typed.TypedFiat) > 0 {
			if !slices.ContainsFunc(typed.TypedAssets, func(a string) bool { return strings.EqualFold(a, asset) }) &&
				!slices.ContainsFunc(typed.TypedFiat, func(tag string) bool { return pegged(asset, tag) }) {
				return failCurrencyUnit.with(map[string][]string{"units": typed.TypedFiat})
			}
			return nil
		}
		if checkAssets && len(typed.TypedAssets) > 0 &&
			!slices.ContainsFunc(typed.TypedAssets, func(a string) bool { return strings.EqualFold(a, asset) }) {
			return failReferenceAsset.with(map[string]string{"asset": typed.TypedAssets[0]})
		}
		return nil
	}
}

func (s *toolScope) matchTypedVaultDecimal(decimal string) (string, bool) {
	if s.privacy == nil {
		return "", false
	}
	target := normalizeDecimalLiteral(decimal)
	if target == "" {
		return "", false
	}
	for _, e := range s.privacy.Snapshot().Entries {
		if e.Kind != vault.KindAmount || e.TrustClass != vault.TrustTrusted {
			continue
		}
		numPart, _, _ := strings.Cut(e.CanonicalValue, " ")
		if normalizeDecimalLiteral(numPart) == target {
			return e.Handle, true
		}
	}
	return "", false
}

func normalizeDecimalLiteral(raw string) string {
	s := strings.ReplaceAll(strings.TrimSpace(raw), ",", "")
	if _, ok := calc.ParseBaseUnits(s, 18); !ok {
		return ""
	}
	if !strings.Contains(s, ".") {
		return s
	}
	whole, frac, _ := strings.Cut(s, ".")
	frac = strings.TrimRight(frac, "0")
	if frac == "" {
		return whole
	}
	return whole + "." + frac
}

func (s *toolScope) calcDecimals(asset string) (uint8, bool) {
	reg, err := registry.Load(s.rpcProfile.ChainID)
	if err != nil {
		return 0, false
	}
	tok, ok := reg.BySymbol(strings.ToUpper(strings.TrimSpace(asset)))
	return tok.Decimals, ok
}

func (s *toolScope) registerCalcAmount(ctx context.Context, st calc.StepResult) (string, error) {
	if s.calcDerived >= maxCalcDerivedPerTurn {
		return "", turn.RecoverableError{
			Code:  "calc_limit",
			Retry: turn.RetryNever,
			Data:  "No more computed amounts are left in this turn.",
		}
	}
	display := screen.FormatBalanceForModel(st.Amount, st.Decimals, st.Asset, false)
	expr := st.Expr
	if expr != "" {
		expr = fmt.Sprintf("%s = %s", expr, display)
	}
	origin := "derived"
	var inheritedSource *store.ExternalHandleSource
	if s.privacy != nil {
		for _, in := range st.Inputs {
			entry, ok := s.privacy.Entry(in)
			if !ok {
				continue
			}
			meta, mErr := entry.ParsedAmountMeta()
			if mErr != nil {
				continue
			}
			switch meta.Origin {
			case "document", "calc_document":
				origin = "calc_document"
				if s.api != nil && s.api.store != nil && inheritedSource == nil {
					if src, found, sErr := s.api.store.GetExternalHandleSource(ctx, s.privacy.ConversationID(), in); sErr == nil && found {
						cp := src
						inheritedSource = &cp
					}
				}
			case "note", "calc_note":
				if origin != "calc_document" {
					origin = "calc_note"
					if s.api != nil && s.api.store != nil && inheritedSource == nil {
						if src, found, sErr := s.api.store.GetExternalHandleSource(ctx, s.privacy.ConversationID(), in); sErr == nil && found {
							cp := src
							inheritedSource = &cp
						}
					}
				}
			}
		}
	}
	ref, err := s.privacy.RegisterDerivedAmount(ctx, s.seq, display, vault.AmountMeta{
		Asset:     st.Asset,
		Decimals:  st.Decimals,
		BaseUnits: st.Amount.String(),
		Origin:    origin,
		Expr:      expr,
		Inputs:    st.Inputs,
	})
	if err != nil {
		return "", err
	}
	if origin == "calc_document" || origin == "calc_note" {
		kind := store.ExternalSourceDocument
		label := "attached document"
		refID := ""
		if origin == "calc_note" {
			kind = store.ExternalSourceNote
			label = "your saved note"
		}
		if inheritedSource != nil {
			kind, refID, label = inheritedSource.SourceKind, inheritedSource.SourceRef, inheritedSource.SourceLabel
		}
		s.recordExternalHandleList(ctx, []string{ref.Handle()}, kind, refID, label)
	}
	s.calcDerived++
	return ref.Handle(), nil
}

// attachDerivedLineage adds Go-written calculation lineage from vault AmountMeta to a
// transfer or swap proposal card. Reading directly from the vault preserves lineage across turns.
func (s *toolScope) attachDerivedLineage(action *admittedPayment, rawAmount string) {
	if s.privacy == nil || !vault.AmountHandleFullRe.MatchString(rawAmount) {
		return
	}
	entry, ok := s.privacy.Entry(rawAmount)
	if !ok || entry.Kind != vault.KindAmount || entry.TrustClass != vault.TrustDerived {
		return
	}
	meta, err := entry.ParsedAmountMeta()
	if err != nil || strings.TrimSpace(meta.Expr) == "" {
		return
	}
	line := "Calculated amount: " + meta.Expr + "."
	action.Proposal.Warnings = append([]string{line}, action.Proposal.Warnings...)
}

func mapCalcError(err error) error {
	var tf toolFailure
	if errors.As(err, &tf) {
		return tf
	}
	var rec turn.RecoverableError
	if errors.As(err, &rec) {
		return rec
	}
	var ce *calc.Error
	if errors.As(err, &ce) {
		return turn.RecoverableError{Code: ce.Code, Data: ce.Message}
	}
	return err
}
