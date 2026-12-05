package app

import (
	"context"
	"slices"
	"strings"

	"accesslayer/internal/chain/paylink"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/privacy/screen"
	"accesslayer/internal/privacy/vault"
)

// Paste provenance (Proposal: paste provenance, docs/decisions.md).
//
// The page sends, with a message, the strings the user pasted into the composer
// (SendChatRequest.Pasted). Go finds each one in the message text and ignores any it cannot
// find, so a missing or wrong entry never raises trust: without it the text counts as typed,
// as before. A value that appears only inside pasted text is pasted:
//   - An address is masked as an external address ([EXT_ADDR_N]) that no draft may pay,
//     unless it is the saved address of a contact the user's own words name. The user can
//     still pay it with Pay this address. While the user's words name a contact and the
//     pasted text gives another address, every draft of the turn is refused
//     recipient_conflict, so the model shows both and asks.
//   - An amount that differs from an amount the user typed refuses every draft of the turn
//     with amount_conflict. Otherwise a payment of that amount carries warnPastedAmount, and
//     the review asks the user to type it before the wallet opens, as for a spoken amount
//     (DA-58).
//
// A payment link inside pasted text is pasted whole: its recipient and its amount. Pasted
// text does not mark the turn untrusted.

const (
	// maxPastedStrings bounds SendChatRequest.Pasted; Go ignores the entries after it.
	maxPastedStrings = 64
	// warnPastedAmount marks a payment whose amount came from pasted text.
	warnPastedAmount = "pasted_amount"
)

var pasteWarningText = map[string]string{
	warnPastedAmount: "This amount came from pasted text, not from what you typed. Type the amount to confirm it.",
}

var (
	errRecipientConflict = deniedError{code: "recipient_conflict",
		message: "The pasted text gives an address that is not the saved address of the contact the user named. Show the user both and ask which one to pay. Draft nothing until the user answers in a new message."}
	errAmountConflict = deniedError{code: "amount_conflict",
		message: "The pasted text gives an amount that differs from the amount the user typed. Show the user both and ask which one to use. Draft nothing until the user answers in a new message."}
	errRecipientAndAmountConflict = deniedError{code: "recipient_conflict",
		message: "The pasted text conflicts with what the user typed on both the recipient address and the amount. Show the user both addresses and both amounts, and ask which recipient and which amount to use. Draft nothing until the user answers both in a new message."}
)

// pasteInfo is what Go knows about the pasted part of one typed message.
type pasteInfo struct {
	// spans are the byte ranges of the message that were pasted, in order, not overlapping.
	spans [][2]int
	// addresses are the pasted addresses that the screen masks as external.
	addresses map[core.Address]bool
	// urls are the pasted URLs (lowercased) that the screen masks as external.
	urls map[string]bool
	// amounts are the pasted amounts, as canonical decimals (canonicalDecimal).
	amounts []string
	// conflict refuses every draft of the turn; nil when there is none.
	conflict *deniedError
	// typed is the message with its pasted spans blanked, and pasted the pasted spans: the
	// site-name rule counts sites of pasted text as named by outside text (DA-136).
	typed, pasted string
}

// pastedSpans finds each pasted string in text and returns the byte ranges they cover, merged
// and sorted. A string that is empty after trimming, or that text does not hold, is ignored.
// When text holds more occurrences of a pasted string than pasted lists, only the rightmost
// occurrences matching the pasted count are marked pasted, so an identical value the user
// typed earlier in the same message stays typed.
func pastedSpans(text string, pasted []string) [][2]int {
	counts := map[string]int{}
	var order []string
	for i, p := range pasted {
		if i == maxPastedStrings {
			break
		}
		p = strings.TrimSpace(p)
		if p == "" || len(p) > len(text) {
			continue
		}
		if counts[p] == 0 {
			order = append(order, p)
		}
		counts[p]++
	}
	var spans [][2]int
	for _, p := range order {
		var matches [][2]int
		for from := 0; ; {
			j := strings.Index(text[from:], p)
			if j < 0 {
				break
			}
			matches = append(matches, [2]int{from + j, from + j + len(p)})
			from += j + len(p)
		}
		if len(matches) == 0 {
			continue
		}
		if limit := counts[p]; len(matches) > limit {
			matches = matches[len(matches)-limit:]
		}
		spans = append(spans, matches...)
	}
	slices.SortFunc(spans, func(a, b [2]int) int { return a[0] - b[0] })
	var merged [][2]int
	for _, s := range spans {
		if n := len(merged); n > 0 && s[0] <= merged[n-1][1] {
			merged[n-1][1] = max(merged[n-1][1], s[1])
			continue
		}
		merged = append(merged, s)
	}
	return merged
}

// splitPasted returns the typed part of text, with each pasted span replaced by a space, and
// the pasted part, its spans joined by line breaks.
func splitPasted(text string, spans [][2]int) (typed, pasted string) {
	var t, p strings.Builder
	pos := 0
	for _, s := range spans {
		t.WriteString(text[pos:s[0]])
		t.WriteByte(' ')
		p.WriteString(text[s[0]:s[1]])
		p.WriteByte('\n')
		pos = s[1]
	}
	t.WriteString(text[pos:])
	return t.String(), p.String()
}

func inSpans(spans [][2]int, a, b int) bool {
	for _, s := range spans {
		if a >= s[0] && b <= s[1] {
			return true
		}
	}
	return false
}

// pasteAddresses lists the addresses of text as the user-text screen finds them
// (screen.AddressesIn), so no written form of a pasted address escapes the rule.
func pasteAddresses(text string) map[core.Address]bool {
	out := map[core.Address]bool{}
	for _, a := range screen.AddressesIn(text) {
		out[a] = true
	}
	return out
}

// pasteAmounts lists the amounts of text that name an asset or a currency, as canonical
// decimals (screen.TypedAmounts).
func pasteAmounts(text string, assets []string) []string {
	var out []string
	for _, a := range screen.TypedAmounts(text, assets) {
		if a.Asset == "" && a.Fiat == "" {
			continue
		}
		if v := canonicalDecimal(text[a.Start:a.End]); v != "" && !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

// standalonePastedAddress parses span when it is purely a single Ethereum address (with
// optional surrounding whitespace or trailing sentence punctuation) and no prose, link, or
// hidden instructions. Pasting a bare 0x address is how users enter recipient addresses and
// should remain a normal [ADDR_N] unless it conflicts with a saved contact the user named.
func standalonePastedAddress(span string) (core.Address, bool) {
	s := strings.TrimSpace(span)
	s = strings.TrimRight(s, ".,!?;:")
	if len(s) != 42 || (!strings.HasPrefix(s, "0x") && !strings.HasPrefix(s, "0X")) {
		return core.Address{}, false
	}
	a, err := core.ParseAddress(s)
	if err != nil || a.IsZero() {
		return core.Address{}, false
	}
	return a, true
}

// pasteProvenance works out what of text was pasted. link is the message's payment link as
// rewritePaymentLink parsed it, or nil; saved are the saved contacts and choices the user's
// answers to earlier contact choices.
// excluded reports the addresses that never count as pasted: the user's own wallet and the
// registry's token and protocol contracts.
func pasteProvenance(text string, pasted []string, link *paymentLink, saved []screen.SavedLabel, choices map[string]string, assets []string, excluded func(core.Address) bool) pasteInfo {
	info := pasteInfo{spans: pastedSpans(text, pasted)}
	if len(info.spans) == 0 {
		return info
	}
	typed, pastedText := splitPasted(text, info.spans)
	info.typed, info.pasted = typed, pastedText

	// The contacts the user's own words name, by saved address.
	named := map[core.Address]bool{}
	for _, d := range screen.ChosenLabelDetections(typed, saved, choices) {
		if !d.Address.IsZero() {
			named[d.Address] = true
		}
	}

	// Track addresses pasted strictly as standalone 0x values (e.g. "Send 10 USDC to <Cmd+V>").
	// Multi-word pasted blocks, notes, and payment links still classify their addresses as external.
	standaloneAddrs := map[core.Address]bool{}
	nonStandaloneAddrs := map[core.Address]bool{}
	for _, sp := range info.spans {
		seg := text[sp[0]:sp[1]]
		if a, ok := standalonePastedAddress(seg); ok {
			standaloneAddrs[a] = true
			continue
		}
		for a := range pasteAddresses(seg) {
			nonStandaloneAddrs[a] = true
		}
	}

	addrs := pasteAddresses(pastedText)
	amounts := pasteAmounts(pastedText, assets)
	if link != nil && link.refusal == "" {
		if spans := paylink.Find(text); len(spans) == 1 && inSpans(info.spans, spans[0][0], spans[0][1]) {
			if !link.link.To.IsZero() {
				addrs[link.link.To] = true
				nonStandaloneAddrs[link.link.To] = true
			}
			if v := canonicalDecimal(link.amount.FormatDecimals(link.token.Decimals)); v != "" && !slices.Contains(amounts, v) {
				amounts = append(amounts, v)
			}
		}
	}
	typedAddrs := pasteAddresses(typed)
	info.addresses = map[core.Address]bool{}
	for a := range addrs {
		// Allow a bare pasted address as normal user input when no named contact conflicts with it.
		if standaloneAddrs[a] && !nonStandaloneAddrs[a] && len(named) == 0 {
			continue
		}
		if !typedAddrs[a] && !named[a] && (excluded == nil || !excluded(a)) {
			info.addresses[a] = true
		}
	}
	typedURLs := map[string]bool{}
	for _, u := range screen.URLsIn(typed) {
		typedURLs[strings.ToLower(strings.TrimSpace(u))] = true
	}
	info.urls = map[string]bool{}
	for _, u := range screen.URLsIn(pastedText) {
		k := strings.ToLower(strings.TrimSpace(u))
		if k != "" && !typedURLs[k] {
			info.urls[k] = true
		}
	}
	typedAmounts := pasteAmounts(typed, assets)
	for _, v := range amounts {
		if !slices.Contains(typedAmounts, v) {
			info.amounts = append(info.amounts, v)
		}
	}
	hasRecipientConflict := len(info.addresses) > 0 && len(named) > 0
	hasAmountConflict := len(info.amounts) > 0 && len(typedAmounts) > 0
	switch {
	case hasRecipientConflict && hasAmountConflict:
		info.conflict = &errRecipientAndAmountConflict
	case hasRecipientConflict:
		info.conflict = &errRecipientConflict
	case hasAmountConflict:
		info.conflict = &errAmountConflict
	}
	return info
}

// pastedAddress reports whether the screen should mask addr as a pasted address.
func (p pasteInfo) pastedAddress(addr core.Address) bool { return p.addresses[addr] }

// pastedURL reports whether the screen should mask rawURL as an external pasted URL.
func (p pasteInfo) pastedURL(rawURL string) bool {
	return p.urls[strings.ToLower(strings.TrimSpace(rawURL))]
}

// pastedAmount reports whether digits belong to one of this turn's pasted amounts.
func (p pasteInfo) pastedAmount(digits string) bool {
	v := canonicalDecimal(digits)
	return v != "" && slices.Contains(p.amounts, v)
}

// isPastedAmount reports whether a payment amount, in decimal units (and optionally the raw
// handle/string the model passed), came only from pasted text in this turn or an earlier
// turn of the conversation (DA-135).
func (s *toolScope) isPastedAmount(decimal, rawAmount string) bool {
	want := canonicalDecimal(decimal)
	if want == "" {
		return false
	}
	if slices.Contains(s.paste.amounts, want) {
		return true
	}
	if s.privacy == nil {
		return false
	}
	if raw := strings.TrimSpace(rawAmount); vault.AmountHandleFullRe.MatchString(raw) {
		if e, ok := s.privacy.Entry(raw); ok && e.Kind == vault.KindAmount && e.TrustClass == vault.TrustTrusted {
			if meta, err := e.ParsedAmountMeta(); err == nil && meta.Pasted {
				return true
			}
		}
	}
	for _, e := range s.privacy.Snapshot().Entries {
		if e.Kind != vault.KindAmount || e.TrustClass != vault.TrustTrusted {
			continue
		}
		if canonicalDecimal(e.CanonicalValue) != want {
			continue
		}
		if meta, err := e.ParsedAmountMeta(); err == nil && meta.Pasted {
			return true
		}
	}
	return false
}

// pasteConflict is the refusal of every draft of a turn whose pasted text conflicts with what
// the user typed, or nil.
func (s *toolScope) pasteConflict() error {
	if s.paste.conflict == nil {
		return nil
	}
	return *s.paste.conflict
}

// pastedAmountsConfirmed reports whether every pasted leg's amount is among the amounts the
// user typed on the review (ApprovePaymentRequest.ConfirmSpokenAmounts carries both).
func pastedAmountsConfirmed(legs []reviewLegView, typed []string) bool {
	have := map[string]bool{}
	for _, t := range typed {
		have[canonicalDecimal(t)] = true
	}
	for _, leg := range legs {
		if leg.Pasted && !have[canonicalDecimal(leg.Amount)] {
			return false
		}
	}
	return true
}

// pasteExcluded reports the addresses that never count as pasted: the connected wallet and the
// token and protocol contracts that the vault keeps out (VaultExclusionAddresses).
func (a *API) pasteExcluded(ctx context.Context) (func(core.Address) bool, error) {
	out := map[core.Address]bool{}
	for _, id := range core.AllowedChains() {
		reg, err := registry.Load(id)
		if err != nil {
			return nil, err
		}
		for _, x := range reg.VaultExclusionAddresses() {
			out[x] = true
		}
	}
	ws, err := a.store.GetWalletState(ctx)
	if err != nil {
		return nil, err
	}
	if ws != nil && !ws.Address.IsZero() {
		out[ws.Address] = true
	}
	return func(x core.Address) bool { return out[x] }, nil
}
