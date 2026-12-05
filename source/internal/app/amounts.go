package app

import (
	"strings"
	"unicode"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/privacy/screen"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
)

// typedAmount is one amount the user typed in this turn that the model sees as Handle.
// Asset is the registry symbol typed directly after the digits, or "".
type typedAmount struct {
	Handle, Digits, Asset string
	// Remembered marks an amount the user typed without its asset, whose asset memory gave
	// (DA-125, Proposed).
	Remembered bool
}

// allowedAssets returns every registered asset symbol of the allowed chains once, so a
// typed amount is found whichever network is active.
func allowedAssets() ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, id := range core.AllowedChains() {
		reg, err := registry.Load(id)
		if err != nil {
			return nil, err
		}
		for _, tok := range reg.Tokens() {
			if !seen[tok.Symbol] {
				seen[tok.Symbol] = true
				out = append(out, tok.Symbol)
			}
		}
	}
	return out, nil
}

// typedAmountsIn pairs each trusted reference in the model text with its digits and the
// asset typed directly after them in the exact text. exact is modelText with each trusted
// reference written back, so walking both gives each reference's place in exact.
func typedAmountsIn(privacy *thread.Coordinator, modelText, exact string, assets []string) []typedAmount {
	if len(assets) == 0 {
		return nil
	}
	asset := map[int]string{}
	for _, a := range screen.TypedAmounts(exact, assets) {
		asset[a.Start] = a.Asset
	}
	var out []typedAmount
	shift := 0
	for _, m := range vault.AmountHandleRe.FindAllStringIndex(modelText, -1) {
		h := modelText[m[0]:m[1]]
		e, ok := privacy.Entry(h)
		if !ok || e.Kind != vault.KindAmount || e.TrustClass != vault.TrustTrusted {
			continue
		}
		out = append(out, typedAmount{Handle: h, Digits: e.CanonicalValue, Asset: asset[m[0]+shift]})
		shift += len(e.CanonicalValue) - len(h)
	}
	return out
}

// askAmountAsset returns the single unambiguous listed asset named by an open amount
// ask_user question (falling back to the most recent user message if the question omits an
// asset), or "" when zero or multiple assets are named (Eval #3).
func askAmountAsset(q *store.Question, priorMsgs []store.Message, assets []string) string {
	if q == nil || q.Kind != store.QuestionValue || q.ValueType != "amount" || len(assets) == 0 {
		return ""
	}
	if sym, count := singleListedAsset(q.Text, assets); count == 1 {
		return sym
	} else if count > 1 {
		return ""
	}
	for i := len(priorMsgs) - 1; i >= 0; i-- {
		if priorMsgs[i].Role != store.RoleUser {
			continue
		}
		if sym, count := singleListedAsset(priorMsgs[i].Text, assets); count == 1 {
			return sym
		}
		return ""
	}
	return ""
}

func singleListedAsset(text string, assets []string) (string, int) {
	byLow := make(map[string]string, len(assets)+1)
	for _, a := range assets {
		if a = strings.TrimSpace(a); a != "" {
			byLow[strings.ToLower(a)] = a
		}
	}
	if eth, ok := byLow["eth"]; ok {
		byLow["ether"] = eth
	}
	seen := map[string]bool{}
	var found string
	words := strings.FieldsFunc(text, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	for _, w := range words {
		if sym, ok := byLow[strings.ToLower(w)]; ok && !seen[sym] {
			seen[sym] = true
			found = sym
		}
	}
	if len(seen) != 1 {
		return "", len(seen)
	}
	return found, 1
}
