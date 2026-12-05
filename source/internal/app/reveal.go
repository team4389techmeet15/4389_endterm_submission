package app

import (
	"cmp"
	"context"
	"errors"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"accesslayer/internal/core"
	"accesslayer/internal/privacy/screen"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
)

// trailingAmountRe matches the end of a streamed segment that can still change how an
// amount shows: a number with or without its symbol, an amount handle, or both. The engine
// cuts segments after whitespace, so the handle or the symbol can arrive in the next one.
var trailingAmountRe = regexp.MustCompile(`(?:[~<]?[0-9][0-9.,]*(?:\s+[A-Za-z][A-Za-z0-9]{0,15})?\s*)?(?:\[AMT_[1-9][0-9]*\]\s*)?$`)

var unavailableAmountRe = regexp.MustCompile(`(?i)\[(?:\s*(?:AMT|AMOUNT)_[A-Z0-9_]+\s*|UNKNOWN_HANDLE:\s*(?:AMT|AMOUNT)_[A-Z0-9_]+\s*)\]`)

// exampleHandleRe matches a handle the model wrote as a generic example, such as
// [CONTACT_N]; the reply screen stores it as [UNKNOWN_HANDLE: CONTACT_N]. The last part is
// a single letter, never a number, so it names no vault entry.
var exampleHandleRe = regexp.MustCompile(`\[UNKNOWN_HANDLE:\s*((?:EXT_)?[A-Z]+(?:_[A-Z]+)*?)_[A-Z]\s*\]`)

// pageHandleRe matches a [PAGE_N] handle of a page the chat read.
var pageHandleRe = regexp.MustCompile(`\[PAGE_([1-9][0-9]*)\]`)

var displayHandleRe = regexp.MustCompile(vault.ExactHandlePattern + "|" + unavailableAmountRe.String() + "|" + exampleHandleRe.String() + "|" + pageHandleRe.String())

// exampleWords is how the screen shows each kind of example handle: in words, so the user
// never sees handle syntax.
var exampleWords = map[string]string{
	"CONTACT":     "a saved contact",
	"ADDR":        "an address",
	"EXT_ADDR":    "an address from a web page",
	"ZK_ADDR":     "a private address",
	"EXT_ZK_ADDR": "a private address from a web page",
	"TX":          "a transaction",
	"EXT_TX":      "a transaction",
	"URL":         "a link",
	"EXT_URL":     "a link",
	"NAME":        "an ENS name",
	"PERSON":      "a person",
	"WALLET":      "a wallet",
	"MY_WALLET":   "your wallet",
	"EMAIL":       "an email address",
	"PHONE":       "a phone number",
	"STREET":      "a street address",
	"ACCOUNT":     "an account number",
	"ORDER":       "an order number",
}

const unavailableAmountText = "(amount unavailable)"

// revealSource holds what the user's own screen needs to show handles as their values.
type revealSource struct {
	lookup func(handle string) (vault.Entry, bool)
	own    map[core.Address]bool
	// labels holds the saved contacts at load time, by address (fallback when DisplayLabel is empty).
	labels map[core.Address]string
	// bindings holds the alias/ENS bindings of the turn the text belongs to, by handle.
	bindings map[string]store.AliasBinding
	// typedAliases maps user-typed redaction-only alias handles ([EMAIL_N], [PHONE_N],
	// [STREET_N], [ACCOUNT_N], [ORDER_N]) back to the exact value the user typed in this
	// conversation, so the user does not see raw placeholders for their own input (F5).
	// External/document aliases never appear here and stay masked.
	typedAliases map[string]string
	// page reads page n of the conversation, for a [PAGE_N] in a reply.
	page func(n int) (store.WebPage, bool)
	// urlTrust reports whether an external URL's host is trusted (user-named or URL-gate
	// allowlisted) or flagged on the phishing lists, so revealed [EXT_URL_N] handles never
	// bypass DA-136 site warnings.
	urlTrust func(host string) (trusted, flagged bool)
}

// revealText turns screened assistant text into display text for the user's own screen.
// It never changes stored text or anything a model receives.
//
// Driven by the unified vault.ExactHandleRe grammar and persisted vault_entries.display_label +
// canonical_value:
//   - [MY_WALLET] shows "your wallet (0x...)"
//   - [CONTACT_N] shows "<pinned display_label>", its address only when it has no label
//   - [ADDR_N] shows checksummed address (or wallet/contact label when matching)
//   - [NAME_N] shows normalized ENS name (from vault KindENSName or turn bindings)
//   - [AMT_N] (trusted, external, or derived) shows exact decimal value; external chain
//     amounts also strip the hosted rounded form before them and duplicate symbol after them
//   - [TX_N] and [EXT_TX_N] show transaction hash
//   - [URL_N] shows full URL
//   - [PERSON_N] shows the bound contact's label if linked in this turn, else pinned DisplayLabel
//   - [EXT_ADDR_N] shows the full address marked "(not verified)", never a contact label
//   - [EXT_URL_N] shows the URL as the page wrote it
//   - [PAGE_N] shows the URL of the page, or "the search results"
//   - an example handle such as [UNKNOWN_HANDLE: CONTACT_N] shows in words ("a saved contact")
//   - redaction-only PII aliases ([EMAIL_N], [PHONE_N], [STREET_N], [ACCOUNT_N], [ORDER_N])
//     not typed by the user, and an invented [UNKNOWN_HANDLE: X_9], stay as they are.
func revealText(text string, src revealSource) string {
	matches := displayHandleRe.FindAllStringIndex(text, -1)
	if len(matches) == 0 {
		return text
	}
	var b strings.Builder
	pos := 0
	for _, m := range matches {
		handle := text[m[0]:m[1]]
		before := text[pos:m[0]]
		pos = m[1]
		var e vault.Entry
		var ok bool
		if src.lookup != nil {
			e, ok = src.lookup(handle)
		}
		value, shown := "", false
		switch {
		case ok:
			value, shown = src.value(e)
		case pageHandleRe.MatchString(handle):
			value, shown = src.pageValue(handle)
		case exampleHandleRe.MatchString(handle) && !unavailableAmountRe.MatchString(handle):
			value, shown = exampleWords[exampleHandleRe.FindStringSubmatch(handle)[1]]
		case vault.IsNameHandle(handle):
			// Fallback for ENS names stored in ens_names / turn bindings.
			value = src.bindings[handle].Surface
			shown = value != ""
		}
		if !shown {
			b.WriteString(before)
			if unavailableAmountRe.MatchString(handle) {
				b.WriteString(unavailableAmountText)
			} else {
				b.WriteString(handle)
			}
			continue
		}
		if e.Kind == vault.KindAmount && strings.Contains(e.CanonicalValue, " ") {
			before = trimHostedForm(before, e.CanonicalValue)
			pos += symbolAfter(text[pos:], e.CanonicalValue)
		}
		if strings.HasPrefix(value, "your wallet (") {
			before, value = dedupYourWalletPrefix(before, value)
		}
		b.WriteString(before)
		b.WriteString(value)
	}
	b.WriteString(text[pos:])
	return b.String()
}

// dedupYourWalletPrefix removes a redundant "your wallet " immediately preceding
// [MY_WALLET] expansion ("your wallet (0x...)") while preserving sentence capitalization (F6).
func dedupYourWalletPrefix(before, value string) (string, string) {
	const phrase = "your wallet "
	if len(before) < len(phrase) {
		return before, value
	}
	cut := len(before) - len(phrase)
	tail := before[cut:]
	if !strings.EqualFold(tail, phrase) {
		return before, value
	}
	if cut > 0 {
		r, _ := utf8.DecodeLastRuneInString(before[:cut])
		if wordRune(r) {
			return before, value
		}
	}
	if tail[0] == 'Y' {
		value = "Your" + value[len("your"):]
	}
	return before[:cut], value
}

func (src revealSource) value(e vault.Entry) (string, bool) {
	switch e.Kind {
	case vault.KindAmount:
		// Trusted (typed or standing), external (chain), and derived (calc) amounts all reveal locally.
		return e.CanonicalValue, e.CanonicalValue != ""
	case vault.KindTx:
		return e.CanonicalValue, e.CanonicalValue != ""
	case vault.KindENSName:
		v := cmp.Or(e.DisplayLabel, e.CanonicalValue)
		return v, v != ""
	case vault.KindURL:
		if e.CanonicalValue == "" {
			return "", false
		}
		if e.TrustClass == vault.TrustTrusted {
			return e.CanonicalValue, true
		}
		return src.revealExternalURL(e.CanonicalValue), true
	case vault.KindZkAddress:
		// A 0zk address the user typed shows as itself; an external one stays a handle.
		return e.CanonicalValue, e.TrustClass == vault.TrustTrusted && e.CanonicalValue != ""
	case vault.KindWallet:
		addr, err := e.Address()
		if err != nil {
			return "", false
		}
		return "your wallet (" + addr.Checksum() + ")", true
	case vault.KindContact:
		if e.TrustClass != vault.TrustTrusted {
			return "", false
		}
		addr, err := e.Address()
		if err != nil {
			return "", false
		}
		// A saved contact shows by its name only; its address shows where a payment or a
		// memory save is approved (the review card, the native dialog) and on the Contacts
		// screen. A contact saved without a name shows its address.
		if label := cmp.Or(e.DisplayLabel, src.labels[addr]); label != "" {
			return label, true
		}
		return addr.Checksum(), true
	case vault.KindAddress:
		addr, err := e.Address()
		if err != nil {
			return "", false
		}
		// An [EXT_ADDR_N] shows in full but never as a verified value: no contact
		// label, and an explicit unverified note. It stays unusable as a recipient
		// until promoted in the UI (DA-16).
		if e.TrustClass != vault.TrustTrusted {
			return src.unverifiedAddress(addr), true
		}
		switch {
		case src.own[addr]:
			return "your wallet (" + addr.Checksum() + ")", true
		case src.labels[addr] != "":
			// The address of a saved contact shows by the contact's name, as [CONTACT_N] does.
			return src.labels[addr], true
		default:
			return addr.Checksum(), true
		}
	case vault.KindPerson:
		return src.person(e)
	default:
		// F5: reveal redaction-only aliases ([EMAIL_N], [PHONE_N], [STREET_N], [ACCOUNT_N],
		// [ORDER_N]) ONLY when the user themselves typed that exact value in this conversation;
		// external or untyped aliases stay masked.
		if e.Kind.IsAlias() && src.typedAliases != nil {
			if v := src.typedAliases[e.Handle]; v != "" {
				return v, true
			}
		}
		return "", false
	}
}

// pageValue shows a [PAGE_N] as the URL it was fetched from, or as the search results it
// holds. A page the store no longer keeps shows as "an earlier page".
func (src revealSource) pageValue(handle string) (string, bool) {
	n, err := strconv.Atoi(pageHandleRe.FindStringSubmatch(handle)[1])
	if err != nil || src.page == nil {
		return "", false
	}
	p, ok := src.page(n)
	switch {
	case !ok:
		return "an earlier page", true
	case p.Kind == store.WebPageSearch:
		return "the search results", true
	}
	if src.lookup != nil {
		if e, found := src.lookup(p.SourceRef); found && e.Kind == vault.KindURL && e.CanonicalValue != "" {
			if e.TrustClass == vault.TrustTrusted {
				return e.CanonicalValue, true
			}
			return src.revealExternalURL(e.CanonicalValue), true
		}
	}
	return "the page", true
}

// revealExternalURL formats an external [EXT_URL_N] for display on screen. Flagged phishing
// hosts are defanged with FlaggedSiteNote; trusted hosts (user-typed or URL-gate allowlisted)
// show as the URL alone; any other external URL is defanged (no live scheme, dotted host)
// and carries "(not verified)" so untrusted links never become clickable URLs or Markdown images.
func (src revealSource) revealExternalURL(rawURL string) string {
	var host, path string
	if u, err := url.Parse(rawURL); err == nil {
		host = screen.NormalizeHost(u.Hostname())
		path = u.EscapedPath()
	}
	if src.urlTrust != nil && host != "" {
		trusted, flagged := src.urlTrust(host)
		if flagged {
			return strings.ReplaceAll(host, ".", "[.]") + screen.FlaggedSiteNote
		}
		if trusted {
			return rawURL
		}
	}
	if host != "" {
		return strings.ReplaceAll(host, ".", "[.]") + path + " (not verified)"
	}
	defanged := strings.TrimPrefix(strings.TrimPrefix(rawURL, "https://"), "http://")
	return strings.ReplaceAll(defanged, ".", "[.]") + " (not verified)"
}

var redactionAliasHandleRe = regexp.MustCompile(`^\[(?:EMAIL|PHONE|STREET|ACCOUNT|ORDER)_[1-9][0-9]*\]$`)

// extractTypedAliases recovers user-typed surfaces for redaction-only aliases by aligning
// the literal text anchors of screened against the user's raw message text (F5). It never
// reads external tool outputs, so untrusted/document aliases never enter the map.
func extractTypedAliases(raw, screened string, into map[string]string) {
	if raw == "" || screened == "" || !strings.Contains(screened, "[") {
		return
	}
	locs := vault.ExactHandleRe.FindAllStringIndex(screened, -1)
	if len(locs) == 0 {
		return
	}
	rawPos := 0
	prefix := screened[:locs[0][0]]
	if prefix != "" {
		if !strings.HasPrefix(raw, prefix) {
			return
		}
		rawPos = len(prefix)
	}
	for i, loc := range locs {
		handle := screened[loc[0]:loc[1]]
		nextLitStart := loc[1]
		nextLitEnd := len(screened)
		if i+1 < len(locs) {
			nextLitEnd = locs[i+1][0]
		}
		anchor := screened[nextLitStart:nextLitEnd]
		var valEnd int
		if anchor == "" {
			if i+1 < len(locs) {
				// Two adjacent handles with no literal separator: skip safely without guessing.
				return
			}
			valEnd = len(raw)
		} else {
			idx := strings.Index(raw[rawPos:], anchor)
			if idx < 0 {
				return
			}
			valEnd = rawPos + idx
		}
		surface := strings.TrimSpace(raw[rawPos:valEnd])
		if redactionAliasHandleRe.MatchString(handle) && surface != "" && len(surface) <= 256 {
			if _, exists := into[handle]; !exists {
				into[handle] = surface
			}
		}
		rawPos = valEnd + len(anchor)
	}
}

// unverifiedAddress shows an external address in full with an unverified note.
// A lookalike of the user's wallet or a saved contact gets an explicit warning
// instead of the contact's label.
func (src revealSource) unverifiedAddress(addr core.Address) string {
	for known := range src.own {
		if vault.IsLookalikeAddress(addr, known) {
			return addr.Checksum() + " (not verified: it looks like your wallet's address but is different; check every character)"
		}
	}
	for known, label := range src.labels {
		if vault.IsLookalikeAddress(addr, known) {
			return addr.Checksum() + " (not verified: it looks like " + label + "'s address but is different; check every character)"
		}
	}
	return addr.Checksum() + " (not verified)"
}

// person reveals an unbound [PERSON_N] handle: if the turn linked it to a trusted address
// (for example "Bob whose address is 0x..."), it shows label + address; otherwise it shows
// the pinned DisplayLabel from SQLite (or CanonicalValue fallback).
func (src revealSource) person(e vault.Entry) (string, bool) {
	rec, hasBinding := src.bindings[e.Handle]
	typed := cmp.Or(rec.Surface, e.DisplayLabel, e.CanonicalValue)
	if !hasBinding || rec.Bound == "" {
		return typed, typed != ""
	}
	bound, found := src.lookup(rec.Bound)
	if !found || bound.TrustClass != vault.TrustTrusted {
		return typed, typed != ""
	}
	if _, err := bound.Address(); err != nil {
		return typed, typed != ""
	}
	// A person bound to a saved contact shows by the contact's name, as [CONTACT_N] does.
	return cmp.Or(rec.Label, typed), true
}

// shortAddress is the fragment that tells two contacts of the same name apart on a question
// card: the first six and the last four characters of the checksummed address.
func shortAddress(addr core.Address) string {
	s := addr.Checksum()
	return s[:6] + "…" + s[len(s)-4:]
}

// trimHostedForm removes the rounded form of exact that a hosted model saw, such as
// "~300 USDC ", from the end of before. The exact value then stands for both.
func trimHostedForm(before, exact string) string {
	coarse := screen.HostedFormOfExact(exact)
	if coarse == "" {
		return before
	}
	for _, shown := range []string{coarse + " ", strings.TrimPrefix(coarse, "~") + " "} {
		n := len(before) - len(shown)
		if n >= 0 && strings.EqualFold(before[n:], shown) && !continuesNumber(before[:n]) {
			return before[:n]
		}
	}
	return before
}

func continuesNumber(s string) bool {
	r, _ := utf8.DecodeLastRuneInString(s)
	return wordRune(r) || strings.ContainsRune(".,~<", r)
}

func symbolAfter(rest, exact string) int {
	_, symbol, ok := strings.Cut(exact, " ")
	n := 1 + len(symbol)
	if !ok || symbol == "" || len(rest) < n || rest[0] != ' ' || !strings.EqualFold(rest[1:n], symbol) || startsWithWord(rest[n:]) {
		return 0
	}
	return n
}

func startsWithWord(s string) bool {
	r, _ := utf8.DecodeRuneInString(s)
	return wordRune(r)
}

func wordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_'
}

func bindingsByAlias(bs []store.AliasBinding) map[string]store.AliasBinding {
	out := make(map[string]store.AliasBinding, len(bs))
	for _, b := range bs {
		out[b.Alias] = b
	}
	return out
}

// loadRevealSource reads the wallet and the saved contacts once, and looks up handles in
// coord's memory.
func (a *API) loadRevealSource(ctx context.Context, coord *thread.Coordinator) (revealSource, error) {
	src := revealSource{lookup: coord.Entry, urlTrust: coord.HostTrustState, own: map[core.Address]bool{}, labels: map[core.Address]string{}}
	convID := coord.ConversationID()
	var pagesMu sync.Mutex
	pages := map[int]store.WebPage{}
	src.page = func(n int) (store.WebPage, bool) {
		pagesMu.Lock()
		defer pagesMu.Unlock()
		if p, ok := pages[n]; ok {
			return p, p.ConversationID != ""
		}
		p, err := a.store.GetWebPage(a.lifetime, convID, n)
		if err != nil {
			p = store.WebPage{}
		}
		pages[n] = p
		return p, err == nil
	}
	if e, ok := coord.Entry(vault.MyWalletHandle); ok {
		if addr, err := e.Address(); err == nil {
			src.own[addr] = true
		}
	}
	wallet, err := a.store.GetWalletState(ctx)
	if wallet != nil {
		src.own[wallet.Address] = true
	}
	contacts, contactsErr := a.store.ListContacts(ctx)
	for _, c := range contacts {
		if addr, err := core.ParseAddress(c.Address); err == nil {
			src.labels[addr] = c.Label
		}
	}
	return src, errors.Join(err, contactsErr)
}

// turnRevealer reveals the streamed and final text of one turn. It reads the wallet, the
// contacts and the turn's bindings once, at turn start, and looks up handles in the live
// coordinator's memory, so a streamed segment reads no store.
type turnRevealer struct {
	mu   sync.Mutex
	src  revealSource
	held string
}

// loadConversationTypedAliases builds the F5 map of user-typed redaction-only aliases
// ([EMAIL_N], [STREET_N], [ACCOUNT_N], etc.) from the conversation's saved user messages
// and turns without persisting any extra PII in vault_entries.
func (a *API) loadConversationTypedAliases(ctx context.Context, convID string) map[string]string {
	if a.store == nil || convID == "" {
		return nil
	}
	msgs, err := a.store.ListMessages(ctx, convID)
	if err != nil {
		return nil
	}
	turns, err := a.store.ListTurns(ctx, convID)
	if err != nil {
		return nil
	}
	userByTurn := make(map[string]string, len(msgs))
	for _, m := range msgs {
		if m.Role == store.RoleUser && m.TurnID != "" && m.Text != "" {
			userByTurn[m.TurnID] = m.Text
		}
	}
	out := map[string]string{}
	for _, t := range turns {
		if raw := userByTurn[t.ID]; raw != "" && t.ScreenedUserText != "" {
			extractTypedAliases(raw, t.ScreenedUserText, out)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// newTurnRevealer keeps vault lookups usable when optional display labels cannot load.
func (a *API) newTurnRevealer(ctx context.Context, coord *thread.Coordinator, bindings []store.AliasBinding) (*turnRevealer, error) {
	src, err := a.loadRevealSource(ctx, coord)
	src.bindings = bindingsByAlias(bindings)
	if coord != nil {
		src.typedAliases = a.loadConversationTypedAliases(ctx, coord.ConversationID())
	}
	return &turnRevealer{src: src}, err
}

// delta reveals one streamed segment. A segment that ends in an amount is held until the
// next one, so a rounded amount, its handle and its symbol are revealed together.
func (r *turnRevealer) delta(text string) string {
	if r == nil {
		return revealText(text, revealSource{})
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	text = r.held + text
	r.held = ""
	if loc := trailingAmountRe.FindStringIndex(text); loc != nil {
		r.held = text[loc[0]:]
		text = text[:loc[0]]
	}
	return revealText(text, r.src)
}

// done reveals the final text, which replaces the streamed segments, and drops any segment
// still held.
func (r *turnRevealer) done(text string) string {
	if r == nil {
		return revealText(text, revealSource{})
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.held = ""
	return revealText(text, r.src)
}

// revealMessages reveals the assistant messages of a loaded conversation for display.
func (a *API) revealMessages(ctx context.Context, convID string, msgs []store.Message, views []MessageView) []MessageView {
	var src *revealSource
	var bindings map[string][]store.AliasBinding
	var offersByMsg map[string][]PaymentOfferView
	var offersByTurn map[string][]PaymentOfferView
	if a.store != nil {
		if list, err := a.store.ListPaymentOffers(ctx, convID); err == nil && len(list) > 0 {
			offersByMsg = make(map[string][]PaymentOfferView, len(list))
			offersByTurn = make(map[string][]PaymentOfferView, len(list))
			for _, o := range list {
				v := paymentOfferView(o)
				if o.MessageID != "" {
					offersByMsg[o.MessageID] = append(offersByMsg[o.MessageID], v)
				} else if o.TurnID != "" {
					offersByTurn[o.TurnID] = append(offersByTurn[o.TurnID], v)
				}
			}
		}
	}
	for i, m := range msgs {
		if m.Role != store.RoleAssistant || i >= len(views) {
			continue
		}
		if msgID := strconv.FormatInt(m.ID, 10); len(offersByMsg[msgID]) > 0 {
			views[i].PaymentOffers = append(views[i].PaymentOffers, offersByMsg[msgID]...)
		} else if len(offersByTurn[m.TurnID]) > 0 {
			views[i].PaymentOffers = append(views[i].PaymentOffers, offersByTurn[m.TurnID]...)
		}
		if !displayHandleRe.MatchString(views[i].Text) {
			continue
		}
		if src == nil {
			loaded, turnBindings, err := a.loadConversationReveal(ctx, convID)
			if err != nil {
				logCause("chat-display-history", err)
			}
			src, bindings = &loaded, turnBindings
		}
		src.bindings = bindingsByAlias(bindings[m.TurnID])
		views[i].ExternalAddresses = externalAddresses(views[i].Text, *src)
		views[i].Text = revealText(views[i].Text, *src)
	}
	return views
}

// payableExternal reports whether a reply may offer "Pay this address" for an external
// address (DA-145): only one from an attached document or a fetched page. An address the
// app read from the chain (activity, balances, token contracts) is a counterparty, not a
// payee, and a poisoning sender is one of them.
func payableExternal(e vault.Entry) bool {
	return e.Kind == vault.KindAddress && e.TrustClass != vault.TrustTrusted && e.SourceOrigin == vault.OriginWeb
}

// externalAddresses lists the distinct [EXT_ADDR_N] handles of text that resolve to a
// payable address (payableExternal), in order of first mention.
func externalAddresses(text string, src revealSource) []ExternalAddressView {
	if src.lookup == nil {
		return nil
	}
	var out []ExternalAddressView
	seen := map[string]bool{}
	for _, handle := range displayHandleRe.FindAllString(text, -1) {
		if seen[handle] || !extAddrHandleRe.MatchString(handle) {
			continue
		}
		seen[handle] = true
		e, ok := src.lookup(handle)
		if !ok || !payableExternal(e) {
			continue
		}
		addr, err := e.Address()
		if err != nil {
			continue
		}
		out = append(out, ExternalAddressView{Handle: handle, Address: addr.Checksum()})
	}
	return out
}

// loadConversationReveal reads what revealing a loaded conversation needs: the reveal source
// over the conversation's vault, and the bindings of each turn by turn ID.
func (a *API) loadConversationReveal(ctx context.Context, convID string) (revealSource, map[string][]store.AliasBinding, error) {
	coord, err := thread.Open(ctx, a.store, convID, thread.Config{Clock: a.clock})
	if err != nil {
		return revealSource{}, nil, err
	}
	src, sourceErr := a.loadRevealSource(ctx, coord)
	src.typedAliases = a.loadConversationTypedAliases(ctx, convID)
	turns, turnsErr := a.store.ListTurns(ctx, convID)
	if turnsErr != nil {
		return src, nil, errors.Join(sourceErr, turnsErr)
	}
	bindings := make(map[string][]store.AliasBinding, len(turns))
	for _, r := range turns {
		bindings[r.ID] = r.AliasBindings
	}
	return src, bindings, sourceErr
}
