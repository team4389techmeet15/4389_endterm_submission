package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/privacy/screen"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
	"accesslayer/internal/store/executionstore"
	"accesslayer/internal/turn"
)

// Memory stage 1 tools: the model reads payment history, saved contacts and the user's
// preferences, and asks to save a preference. Only a native dialog the user confirms writes
// memory, and memory never approves a payment.
const (
	memoryRecallTool = "memory_recall"
	memorySaveTool   = "memory_save"
	memoryNoteTool   = "memory_note"
)

var (
	// memoryRecallSpec reads private records: a recall sets PrivateRead, so no web search
	// follows it in the turn. Resolving `about` can look up an ENS name over the RPC, which
	// sends only the value Go resolved, as the chain reads do.
	memoryRecallSpec = turn.Spec{Reads: turn.ReadsPrivate, Egress: turn.EgressResolved}
	// memorySaveSpec writes local memory after the user confirms (spec 8.2). The policy
	// refuses it after page text entered the turn, and once outside text entered the chat
	// (untrusted_write). memory_note has the same spec (DA-126, Proposed).
	// Its dialog shows the exact change, so after untrusted text the policy asks instead of
	// refusing (turn.Spec.Confirms) and the dialog opens with the warning.
	memorySaveSpec = turn.Spec{Effect: turn.EffectLocalWrite, Confirms: true}
)

// Recall bounds. A history or contacts recall reads at most recallScanReviews of the newest
// confirmed reviews in the window. The about filter runs in Go over those, so a payment to
// that recipient older than the newest recallScanReviews reviews is not found, and more then
// says only that more matches exist among the reviews read.
const (
	recallMaxLimit      = 5
	recallMaxDays       = 365
	recallDefaultDays   = 90
	recallScanReviews   = 200
	replyLengthShort    = "short"
	replyLengthNormal   = "normal"
	memoryHistorySource = "wallet history"
	memorySavedSource   = "saved by you"
)

// Results of the memory tools that a rule refuses.
var (
	errRecallArgs = toolFailure{code: "invalid_recall", retry: turn.RetryFixArguments,
		message: "since_days must be 1 to 365 and limit 1 to 5."}
	errInvalidPreference = toolFailure{code: "invalid_preference", retry: turn.RetryFixArguments,
		message: "default_asset and contact_asset must be a symbol from the network's asset list, and reply_length short or normal."}
	errContactNotSaved = toolFailure{code: "contact_not_saved", retry: turn.RetryFixArguments,
		message: "contact_asset needs a trusted contact, contact-bound alias, or typed address handle from this chat. The address need not be a saved contact."}
	errMemoryTainted = deniedError{code: "page_text_in_window",
		message: "This chat holds web content, so it cannot change memory. The user can change memory on the Memory screen."}
	errMemoryLocked = deniedError{code: "memory_save_locked",
		message: "The user declined a memory save in this chat, so saves are off for the rest of it."}
	errMemoryOnePerTurn = deniedError{code: "one_memory_save_in_a_turn",
		message: "One memory save runs in a turn. Ask the user in a new message."}
)

func (s *toolScope) memoryTools() turn.Catalog {
	tools := turn.Catalog{turnTool{
		name: memoryRecallTool, spec: memoryRecallSpec, api: s.api,
		description: "Read saved memory: history (sent payments, optional about/since_days), contacts (handles, asset, role), preferences, or notes (all); limit 1-5.",
		schema: schema(`"kind":{"type":"string","enum":["history","contacts","preferences","notes"]},"about":`+accountArgument+
			`,"since_days":{"type":"integer"},"limit":{"type":"integer"}`, `"kind"`),
		execute: s.recallMemory,
	}}
	if s.api.prompter != nil {
		tools = append(tools, turnTool{
			name: memorySaveTool, spec: memorySaveSpec, api: s.api,
			description: "Confirm in a native dialog to save a user-stated preference: default_asset (USD saves USDC), reply_length (short/normal), or contact_asset (with contact handle or typed [ADDR_N]).",
			schema: schema(`"key":{"type":"string","enum":["default_asset","reply_length","contact_asset"]},"value":{"type":"string","pattern":"^[A-Za-z0-9]{1,16}$","maxLength":16}`+
				`,"contact":`+payeeArgument, `"key","value"`),
			extract: s.extractMemorySaveFields,
			execute: s.saveMemory,
		}, turnTool{
			name: memoryNoteTool, spec: memorySaveSpec, api: s.api,
			description: "Confirm in a native dialog to save a note the user asked you to remember (save; text: their sentence as typed) or to forget one (forget; note: an ID from recall kind notes).",
			schema: schema(`"action":{"type":"string","enum":["save","forget"]},"text":{"type":"string","maxLength":600},"note":{"type":"string","pattern":"^n[1-9][0-9]*$","maxLength":12}`,
				`"action"`),
			extract: s.extractMemoryNoteFields,
			execute: s.noteMemory,
		})
	}
	return tools
}

// payeeArgument is a [CONTACT_N], contact-bound [PERSON_N], or typed [ADDR_N] handle.
const payeeArgument = `{"type":"string","pattern":"^\\[(?:CONTACT|ADDR|PERSON)_[1-9][0-9]*\\]$","maxLength":32}`

// recallItem is one remembered record as the model reads it: handles, symbols and dates.
// PreferredAsset is a contact's saved payment asset, and Role its generic role, a word of
// the store's closed list such as friend or landlord.
type recallItem struct {
	Kind     string `json:"kind"`
	To       string `json:"to,omitempty"`
	Contact  string `json:"contact,omitempty"`
	Amount   string `json:"amount,omitempty"`
	Asset    string `json:"asset,omitempty"`
	Date     string `json:"date,omitempty"`
	State    string `json:"state,omitempty"`
	Payments int    `json:"payments,omitempty"`
	LastPaid string `json:"last_paid,omitempty"`
	// PreferredAsset and Role describe a contact.
	PreferredAsset string `json:"preferred_asset,omitempty"`
	Role           string `json:"role,omitempty"`
	Key            string `json:"key,omitempty"`
	Value          string `json:"value,omitempty"`
	// Note is a memory note's ID, and Text its screened text inside the data marker.
	Note   string `json:"note,omitempty"`
	Text   string `json:"text,omitempty"`
	Source string `json:"source"`
}

// recallResult is one recall. More says that more items matched than limit returned.
// Recipients summarizes a history recall per recipient of its items.
type recallResult struct {
	Items      []recallItem      `json:"items"`
	Recipients []recipientAssets `json:"recipients,omitempty"`
	More       bool              `json:"more,omitempty"`
	Note       string            `json:"note,omitempty"`
}

// recipientAssets is what the history says about one recipient: how many of its payments the
// recall read, the assets they were in, newest first, and the asset the user saved for the
// contact, if any.
type recipientAssets struct {
	To             string   `json:"to"`
	Payments       int      `json:"payments"`
	Assets         []string `json:"assets"`
	PreferredAsset string   `json:"preferred_asset,omitempty"`
}

func (s *toolScope) recallMemory(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	var args struct {
		Kind      string `json:"kind"`
		About     string `json:"about"`
		SinceDays *int   `json:"since_days"`
		Limit     *int   `json:"limit"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	days, limit := recallDefaultDays, recallMaxLimit
	if args.SinceDays != nil {
		days = *args.SinceDays
	}
	if args.Limit != nil {
		limit = *args.Limit
	}
	if days < 1 || days > recallMaxDays || limit < 1 || limit > recallMaxLimit {
		return nil, errRecallArgs
	}
	switch args.Kind {
	case "preferences":
		return s.recallPreferences(ctx)
	case "contacts":
		return s.recallContacts(ctx, limit)
	case "notes":
		return s.recallNotes(ctx)
	default:
		return s.recallHistory(ctx, strings.TrimSpace(args.About), days, limit)
	}
}

func (s *toolScope) recallPreferences(ctx context.Context) (json.RawMessage, error) {
	p, err := s.api.store.GetPreferences(ctx)
	if err != nil {
		return nil, err
	}
	res := recallResult{Items: []recallItem{}}
	add := func(key, value string, ms int64) {
		if value != "" {
			res.Items = append(res.Items, recallItem{Kind: "preference", Key: key, Value: value, Date: day(ms), Source: memorySavedSource})
		}
	}
	add(store.PrefDefaultAsset, p.DefaultAsset, p.DefaultAssetUpdatedMs)
	add(store.PrefReplyLength, p.ReplyLength, p.ReplyLengthUpdatedMs)
	// An address's payment asset names the address by the handle this chat already has for
	// it: [CONTACT_N] for a saved contact, else the [ADDR_N] the user typed. An address this
	// chat has not seen is left out, so a recall mints no new handle for it; it applies once the
	// user types it.
	byAddress, err := s.api.store.AddressAssets(ctx)
	if err != nil {
		return nil, err
	}
	unseen := 0
	for _, k := range slices.Sorted(maps.Keys(byAddress)) {
		a := byAddress[k]
		addr, err := core.ParseAddress(a.Address)
		if err != nil {
			continue
		}
		to, ok, err := s.chatPayeeHandle(ctx, addr)
		if err != nil {
			return nil, err
		}
		if !ok {
			unseen++
			continue
		}
		res.Items = append(res.Items, recallItem{Kind: "preference", Key: store.PrefContactAsset, To: to, Value: a.Asset, Date: day(a.UpdatedMs), Source: memorySavedSource})
	}
	if len(res.Items) == 0 && unseen == 0 {
		res.Note = "The user has saved no preferences."
	}
	if unseen > 0 {
		res.Note = "The user saved a payment asset for " + strconv.Itoa(unseen) + " address(es) not named in this chat; each applies when the user types that address."
	}
	// A model asked what it remembers may read only the preferences, so the note names the rest
	// of memory: the saved contacts and the payment history (DA-125, Proposed).
	res.Note = strings.TrimSpace(res.Note + " Memory also holds the saved contacts, with each one's payment asset, the payment history and the user's notes: recall kind contacts, history and notes to read them.")
	return json.Marshal(res)
}

// recallHistory lists payments the connected wallet broadcast on the active network, newest
// first, each with a receipt. Each recipient is this chat's handle: [CONTACT_N] for a saved
// contact, else the chain-read handle. Amounts follow the privacy mode through the Result
// Builder.
func (s *toolScope) recallHistory(ctx context.Context, about string, days, limit int) (json.RawMessage, error) {
	res := recallResult{Items: []recallItem{}}
	if !s.hasWallet {
		res.Note = "No wallet is connected, so there is no payment history to read."
		return json.Marshal(res)
	}
	if s.rpcProfile.ChainID == 0 {
		res.Note = "No network is active, so there is no payment history to read."
		return json.Marshal(res)
	}
	var want core.Address
	if about != "" {
		addr, err := s.readAccount(ctx, about, nil)
		if err != nil {
			return nil, err
		}
		want = addr
	}
	since := s.api.clock().Add(-time.Duration(days) * 24 * time.Hour).UnixMilli()
	payments, err := s.api.executionStore.PaymentHistory(ctx, s.rpcProfile.ChainID, s.wallet, since, recallScanReviews)
	if err != nil {
		return nil, err
	}
	batch := s.out.amounts()
	handles := map[core.Address]string{}
	var order []core.Address
	var matched []executionstore.HistoryPayment
	for _, p := range payments {
		if about != "" && p.Payment.To != want {
			continue
		}
		matched = append(matched, p)
		if len(res.Items) == limit {
			res.More = true
			continue
		}
		to, ok := handles[p.Payment.To]
		if !ok {
			var err error
			if to, err = s.memoryAddress(ctx, p.Payment.To); err != nil {
				return nil, err
			}
			handles[p.Payment.To] = to
			order = append(order, p.Payment.To)
		}
		item := recallItem{Kind: "payment", To: to, Asset: p.Payment.Asset, Date: day(p.ConfirmedMs), State: paymentState(p.Status), Source: memoryHistorySource}
		i := len(res.Items)
		res.Items = append(res.Items, item)
		batch.exact(p.Payment.Amount.BigInt(), p.Payment.Decimals, p.Payment.Asset, func(v string) { res.Items[i].Amount = v })
	}
	note, err := batch.register(ctx)
	if err != nil {
		return nil, err
	}
	res.Recipients, err = s.recipientSummary(ctx, order, handles, matched)
	if err != nil {
		return nil, err
	}
	res.Note = strings.TrimSpace(note + " " + askAssetNote(res.Recipients))
	return json.Marshal(res)
}

// recipientSummary counts, for each recipient of the recall's items, the payments the recall
// read and the assets they were in, newest first, with the contact's saved asset. It names
// only recipients the items already name, so it shows no other part of the history.
func (s *toolScope) recipientSummary(ctx context.Context, order []core.Address, handles map[core.Address]string, matched []executionstore.HistoryPayment) ([]recipientAssets, error) {
	if len(order) == 0 {
		return nil, nil
	}
	saved, err := s.api.store.ContactAssets(ctx)
	if err != nil {
		return nil, err
	}
	byAddress, err := s.api.store.AddressAssets(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]recipientAssets, 0, len(order))
	for _, addr := range order {
		r := recipientAssets{To: handles[addr], Assets: []string{}}
		for _, p := range matched {
			if p.Payment.To != addr {
				continue
			}
			r.Payments++
			if !slices.Contains(r.Assets, p.Payment.Asset) {
				r.Assets = append(r.Assets, p.Payment.Asset)
			}
		}
		if ge, ok, err := s.contactEntityByAddress(ctx, addr); err != nil {
			return nil, err
		} else if ok {
			r.PreferredAsset = saved[ge.ID].Asset
		}
		if r.PreferredAsset == "" {
			r.PreferredAsset = byAddress[strings.ToLower(addr.Checksum())].Asset
		}
		out = append(out, r)
	}
	return out, nil
}

// askAssetNote tells the model to ask which asset to use for a recipient paid in more than
// one asset that has no saved asset.
func askAssetNote(recipients []recipientAssets) string {
	var ask []string
	for _, r := range recipients {
		if len(r.Assets) > 1 && r.PreferredAsset == "" {
			ask = append(ask, r.To)
		}
	}
	if len(ask) == 0 {
		return ""
	}
	return strings.Join(ask, ", ") + " was paid in more than one asset and has no saved asset: unless the user named the asset, ask which one to use."
}

// recallContacts lists saved contacts as this chat's handles, each with how often and when
// the wallet last paid it in the last year. Labels stay in Go: the model never sees them.
func (s *toolScope) recallContacts(ctx context.Context, limit int) (json.RawMessage, error) {
	contacts, err := s.api.store.ListGlobalEntities(ctx, store.GlobalKindContact)
	if err != nil {
		return nil, err
	}
	paid := map[string]int{}
	last := map[string]int64{}
	if s.hasWallet && s.rpcProfile.ChainID != 0 {
		since := s.api.clock().Add(-recallMaxDays * 24 * time.Hour).UnixMilli()
		payments, err := s.api.executionStore.PaymentHistory(ctx, s.rpcProfile.ChainID, s.wallet, since, recallScanReviews)
		if err != nil {
			return nil, err
		}
		for _, p := range payments {
			k := p.Payment.To.Checksum()
			paid[k]++
			last[k] = max(last[k], p.ConfirmedMs)
		}
	}
	// Most paid first, then by when the contact was saved.
	slices.SortStableFunc(contacts, func(a, b store.GlobalEntity) int { return paid[b.CanonicalValue] - paid[a.CanonicalValue] })
	saved, err := s.api.store.ContactAssets(ctx)
	if err != nil {
		return nil, err
	}
	res := recallResult{Items: []recallItem{}}
	for _, c := range contacts {
		if len(res.Items) == limit {
			res.More = true
			break
		}
		ref, err := s.privacy.ProjectEntity(ctx, vault.EntityID(c.ID), s.seq)
		if err != nil {
			return nil, screenError{err}
		}
		item := recallItem{Kind: "contact", Contact: ref.Handle(), Payments: paid[c.CanonicalValue], Source: memorySavedSource,
			PreferredAsset: saved[c.ID].Asset, Role: c.GenericRole}
		if ms := last[c.CanonicalValue]; ms > 0 {
			item.LastPaid = day(ms)
		}
		res.Items = append(res.Items, item)
	}
	if len(res.Items) == 0 {
		res.Note = "The user has saved no contacts."
	}
	return json.Marshal(res)
}

// memoryAddress is this chat's handle for an address from memory: a saved contact becomes
// its [CONTACT_N], even one not yet used in this chat; any other address gets the chain-read
// handle, so a stranger from history is never payable.
func (s *toolScope) memoryAddress(ctx context.Context, addr core.Address) (string, error) {
	ge, ok, err := s.contactEntityByAddress(ctx, addr)
	if err != nil {
		return "", err
	}
	if ok {
		ref, err := s.privacy.ProjectEntity(ctx, vault.EntityID(ge.ID), s.seq)
		if err != nil {
			return "", screenError{err}
		}
		return ref.Handle(), nil
	}
	return s.out.address(ctx, addr, nil)
}

// chatPayeeHandle is this chat's payable handle for addr: [CONTACT_N] for a saved contact,
// else the [ADDR_N] the user typed in this chat. ok is false when the chat holds neither.
func (s *toolScope) chatPayeeHandle(ctx context.Context, addr core.Address) (string, bool, error) {
	if _, ok, err := s.contactEntityByAddress(ctx, addr); err != nil {
		return "", false, err
	} else if ok {
		h, err := s.memoryAddress(ctx, addr)
		return h, err == nil, err
	}
	if ref, ok := s.privacy.LookupTypedAddress(addr); ok {
		return ref.Handle(), true, nil
	}
	return "", false, nil
}

// contactEntityByAddress returns the saved contact at addr, if there is one.
func (s *toolScope) contactEntityByAddress(ctx context.Context, addr core.Address) (store.GlobalEntity, bool, error) {
	ge, err := s.api.store.GetGlobalEntityByAddress(ctx, addr.Checksum())
	switch {
	case err == nil:
		return ge, ge.Kind == store.GlobalKindContact, nil
	case errors.Is(err, store.ErrNotFound):
		return store.GlobalEntity{}, false, nil
	}
	return store.GlobalEntity{}, false, err
}

// contactEntity returns the saved contact that a trusted [CONTACT_N], [ADDR_N], or
// contact-bound [PERSON_N] handle of this chat names. External handles are never accepted.
func (s *toolScope) contactEntity(ctx context.Context, handle string) (store.GlobalEntity, bool, error) {
	if b, ok := s.aliasBindings[handle]; ok && !b.Contact.IsZero() && s.privacy != nil {
		entry, err := s.privacy.ResolveTrusted(b.Contact)
		if err != nil {
			return store.GlobalEntity{}, false, nil
		}
		handle = entry.Handle
	}
	if !vault.TrustedAddressHandleRe.MatchString(handle) || vault.TrustedAddressHandleRe.FindString(handle) != handle {
		return store.GlobalEntity{}, false, nil
	}
	addr, err := s.readAccount(ctx, handle, nil)
	if err != nil {
		return store.GlobalEntity{}, false, nil
	}
	return s.contactEntityByAddress(ctx, addr)
}

// contactAssetsLine is the [Environment] block's contact_assets line: the saved payment
// asset of each saved contact and typed address this turn's text names (whether by
// [CONTACT_N], pasted [ADDR_N], or contact-bound [PERSON_N]), or "" when none has one.
// It holds this chat's handles and symbols from a closed list only.
func (s *toolScope) contactAssetsLine(ctx context.Context) string {
	var handles []string
	for _, h := range screen.PayeeHandlesRe.FindAllString(s.screened, -1) {
		if !slices.Contains(handles, h) {
			handles = append(handles, h)
		}
	}
	if len(handles) == 0 {
		return ""
	}
	var parts []string
	for _, h := range handles {
		// Spec 10.3: never resolve an ENS [NAME_N] handle over RPC outside an explicit tool call.
		if vault.IsNameHandle(h) {
			continue
		}
		addr, err := s.readAccount(ctx, h, nil)
		if err != nil {
			continue
		}
		a, err := s.api.payeeAsset(ctx, addr)
		if err != nil {
			logCause("memory contact assets", err)
			return ""
		}
		if a != "" {
			parts = append(parts, h+"="+a)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "contact_assets: " + strings.Join(parts, "; ")
}

// amountAssetsLine is the [Environment] block's amount_assets line: the asset memory gave each
// amount this turn's text holds without its asset (DA-125, Proposed), such as
// "amount_assets: [AMT_1]=USDC", or "" when there is none. It holds handles and symbols only.
func (s *toolScope) amountAssetsLine() string {
	var parts []string
	for _, t := range s.typedAmounts {
		if t.Remembered && !slices.Contains(parts, t.Handle+"="+t.Asset) {
			parts = append(parts, t.Handle+"="+t.Asset)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "amount_assets: " + strings.Join(parts, "; ")
}

func paymentState(status string) string {
	switch status {
	case "succeeded":
		return "confirmed"
	case "reverted":
		return "reverted"
	default:
		return "submitted"
	}
}

func day(ms int64) string {
	if ms <= 0 {
		return ""
	}
	return time.UnixMilli(ms).UTC().Format(time.DateOnly)
}

// saveMemory saves one preference after the user confirms it in a native dialog. It refuses
// in a chat that holds web content anywhere the model can see, after a decline in the chat,
// for a second save in one turn, and for a value outside the closed lists.
func (s *toolScope) saveMemory(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	var args struct {
		Key     string `json:"key"`
		Value   string `json:"value"`
		Contact string `json:"contact"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	switch {
	case s.api == nil || s.api.prompter == nil:
		return nil, errMemoryNoDialog
	case s.memorySaved:
		return nil, errMemoryOnePerTurn
	case s.api.memoryLocked(s.convID):
		return nil, errMemoryLocked
	case s.windowTainted() && !untrustedApproved(ctx):
		return nil, errMemoryTainted
	}
	change := store.PreferenceChange{Key: args.Key}
	var message, detail string
	if args.Key == store.PrefContactAsset {
		handle := strings.TrimSpace(args.Contact)
		if b, ok := s.aliasBindings[handle]; ok && !b.Contact.IsZero() && s.privacy != nil {
			entry, err := s.privacy.ResolveTrusted(b.Contact)
			if err != nil {
				return nil, errContactNotSaved
			}
			handle = entry.Handle
		}
		if !vault.TrustedAddressHandleRe.MatchString(handle) || vault.TrustedAddressHandleRe.FindString(handle) != handle {
			return nil, errContactNotSaved
		}
		addr, err := s.readAccount(ctx, handle, nil)
		if err != nil {
			return nil, errContactNotSaved
		}
		contact, ok, err := s.contactEntityByAddress(ctx, addr)
		if err != nil {
			return nil, err
		}
		value, _, valid := s.preferenceValue(store.PrefDefaultAsset, args.Value)
		if !valid {
			return nil, errInvalidPreference
		}
		change.Value = value
		if ok {
			change.ContactID = contact.ID
			// The dialog is the app's own screen, so it names the contact as the user saved it.
			message = "Pay " + contact.Label + " in " + value
			detail = "Contact address " + contact.CanonicalValue + ". Verity will use this whenever you pay this contact, unless you name another asset. You can change or forget it on the Memory screen."
		} else {
			// An address the user typed that is no saved contact keeps its asset by address,
			// in this chat and in every later one.
			full := addr.Checksum()
			change.Key, change.Address = store.PrefAddressAsset, full
			message = "Pay " + full[:6] + "..." + full[len(full)-4:] + " in " + value
			detail = "Address " + full + ". Verity will use this whenever you pay this address, unless you name another asset. It is not saved as a contact. You can change or forget it on the Memory screen."
		}
	} else {
		value, label, ok := s.preferenceValue(args.Key, args.Value)
		if !ok {
			return nil, errInvalidPreference
		}
		change.Value = value
		message, detail = label+": "+value, "Verity will use this in every chat. You can change or forget it on the Memory screen."
	}
	s.memorySaved = true
	warning, _ := turn.UntrustedApproval(ctx)
	approved, err := s.api.prompter.Confirm(ctx, ConfirmRequest{
		Title: "Save to memory?", Message: message, Detail: warning + detail,
		ConfirmLabel: "Save", CancelLabel: "Don't save",
	})
	if err != nil {
		return nil, err
	}
	if !approved {
		s.api.lockMemory(s.convID)
		return nil, declinedError{message: "The user declined to save this to memory. Saves are off for the rest of this chat."}
	}
	if err := s.api.store.SetPreferences(ctx, []store.PreferenceChange{change}, store.PrefSourceChat, s.api.clock().UnixMilli()); err != nil {
		return nil, err
	}
	out := struct {
		Saved   bool   `json:"saved"`
		Key     string `json:"key"`
		Contact string `json:"contact,omitempty"`
		Value   string `json:"value"`
	}{true, args.Key, "", change.Value}
	if args.Key == store.PrefContactAsset {
		out.Contact = strings.TrimSpace(args.Contact)
	}
	return json.Marshal(out)
}

// usdWords are what users call the dollar when they name a payment asset. No registry token
// is the dollar itself, so a save of one of them stores USDC, which the dialog shows before
// anything is saved (DA-125, Proposed).
var usdWords = map[string]bool{"usd": true, "dollar": true, "dollars": true}

// preferenceValue checks a preference against its closed list and returns its stored value
// and the label the dialog shows.
func (s *toolScope) preferenceValue(key, value string) (string, string, bool) {
	value = strings.TrimSpace(value)
	switch key {
	case store.PrefDefaultAsset:
		if usdWords[strings.ToLower(value)] {
			value = "USDC"
		}
		for _, a := range s.assets {
			if strings.EqualFold(a, value) {
				return a, "Default asset", true
			}
		}
	case store.PrefReplyLength:
		if v := strings.ToLower(value); v == replyLengthShort || v == replyLengthNormal {
			return v, "Reply length", true
		}
	}
	return "", "", false
}

// rememberedAmountFunc returns the screen hook that binds one bare payment amount of the
// user's text to the payment asset memory gives (DA-125, Proposed), or nil when the user saved
// none or memory cannot be read, so a failure only leaves the number unbound. The asset follows
// the payee handles of the screened text, as the contact_assets line does: each saved contact
// named gives its saved asset, or else the default asset, any other payee gives the default
// asset, and they must all agree; a text that names no payee gets the default asset, as the
// preferences line says. The asset must be one the active network offers, so a saved asset of
// another network binds nothing and the model asks. assets lists every known symbol, which the
// text must not hold.
//
// A text that names no payee, as in "Pay 5" after the chat settled who is paid, uses
// priorPayees: the payee handles of the user's own earlier messages in the chat
// (priorPayeeHandles). It binds only when they name exactly one payee, and takes that payee's
// saved asset, else the default asset.
func (a *API) rememberedAmountFunc(ctx context.Context, assets []string, priorPayees []string) func(string, func(string) (string, bool)) (screen.TypedAmount, bool) {
	prefs, err := a.store.GetPreferences(ctx)
	if err != nil {
		logCause("memory remembered amount", err)
		return nil
	}
	saved, err := a.store.ContactAssets(ctx)
	if err != nil {
		logCause("memory remembered amount", err)
		return nil
	}
	typedAssets, err := a.store.AddressAssets(ctx)
	if err != nil {
		logCause("memory remembered amount", err)
		return nil
	}
	if prefs.DefaultAsset == "" && len(saved) == 0 && len(typedAssets) == 0 {
		return nil
	}
	// byAddress holds a saved contact's asset, else the asset saved for the address itself.
	byAddress := map[string]string{}
	for k, v := range typedAssets {
		byAddress[k] = v.Asset
	}
	if len(saved) > 0 {
		contacts, err := a.store.ListGlobalEntities(ctx, store.GlobalKindContact)
		if err != nil {
			logCause("memory remembered amount", err)
			return nil
		}
		for _, ge := range contacts {
			if asset := saved[ge.ID].Asset; asset != "" {
				byAddress[strings.ToLower(ge.CanonicalValue)] = asset
			}
		}
	}
	return func(text string, payeeAddress func(string) (string, bool)) (screen.TypedAmount, bool) {
		chosen, named := prefs.DefaultAsset, false
		for _, h := range screen.PayeeHandlesRe.FindAllString(text, -1) {
			asset := prefs.DefaultAsset
			if vault.TrustedAddressHandleRe.MatchString(h) {
				addr, ok := payeeAddress(h)
				switch {
				case ok:
					asset = cmp.Or(byAddress[strings.ToLower(addr)], prefs.DefaultAsset)
				case vault.ContactHandleRe.MatchString(h):
					return screen.TypedAmount{}, false
				}
			}
			if named && !strings.EqualFold(asset, chosen) {
				return screen.TypedAmount{}, false
			}
			chosen, named = asset, true
		}
		settled := false
		if !named {
			var addr string
			if addr, settled = settledPayee(priorPayees, payeeAddress); settled && addr != "" {
				chosen = cmp.Or(byAddress[strings.ToLower(addr)], chosen)
			}
		}
		if chosen == "" {
			return screen.TypedAmount{}, false
		}
		amount, ok := screen.RememberedAmount(text, assets, chosen)
		if !ok && settled {
			amount, ok = screen.RememberedAmountForSettledPayee(text, assets, chosen)
		}
		if !ok {
			return screen.TypedAmount{}, false
		}
		// The network is read only for a text that holds a bare payment amount.
		active, err := a.activeNetworkAssets(ctx)
		if err != nil {
			logCause("memory remembered amount", err)
			return screen.TypedAmount{}, false
		}
		i := slices.IndexFunc(active, func(sym string) bool { return strings.EqualFold(sym, chosen) })
		if i < 0 {
			return screen.TypedAmount{}, false
		}
		amount.Asset = active[i]
		return amount, true
	}
}

// settledPayee reports whether the user's earlier messages name exactly one payee, and its
// address when it is a saved contact or a typed address. Two handles for one address count as
// one payee. A [PERSON_N] or [NAME_N] counts as a payee with no address here: an ENS name can
// change what it resolves to, and a person the user never bound to a contact has none. A
// contact or address handle the vault no longer resolves makes the payee unknown.
func settledPayee(handles []string, payeeAddress func(string) (string, bool)) (string, bool) {
	seen := map[string]bool{}
	var addr string
	for _, h := range handles {
		key := h
		if vault.TrustedAddressHandleRe.MatchString(h) {
			a, ok := payeeAddress(h)
			if !ok {
				return "", false
			}
			key, addr = strings.ToLower(a), a
		}
		seen[key] = true
	}
	if len(seen) != 1 {
		return "", false
	}
	return addr, true
}

// priorPayeeHandles returns the payee handles of the user's own earlier messages in the
// conversation, each once, in order. A [PERSON_N] the user bound to a saved contact becomes
// that contact's handle. Payees the agent brought in, such as contacts a recall listed or
// addresses a chain read returned, appear in no user message, so they never count. It returns
// nil when the messages cannot be read, so a failure binds nothing.
func (a *API) priorPayeeHandles(ctx context.Context, convID string) []string {
	// A turn keeps the user's text as the screen left it, with handles; the stored message
	// keeps what the user typed.
	turns, err := a.store.ListTurns(ctx, convID)
	if err != nil {
		logCause("memory prior payees", err)
		return nil
	}
	bound := map[string]string{}
	for _, t := range turns {
		for _, b := range t.AliasBindings {
			if b.Bound != "" && vault.ContactHandleRe.MatchString(b.Bound) {
				bound[b.Alias] = b.Bound
			}
		}
	}
	var out []string
	for _, t := range turns {
		for _, h := range screen.PayeeHandlesRe.FindAllString(t.ScreenedUserText, -1) {
			h = cmp.Or(bound[h], h)
			if !slices.Contains(out, h) {
				out = append(out, h)
			}
		}
	}
	return out
}

// payeeAsset is the payment asset memory holds for addr: a saved contact's asset, else the
// asset saved for the address itself, or "".
func (a *API) payeeAsset(ctx context.Context, addr core.Address) (string, error) {
	ge, err := a.store.GetGlobalEntityByAddress(ctx, addr.Checksum())
	switch {
	case err == nil && ge.Kind == store.GlobalKindContact:
		saved, err := a.store.ContactAssets(ctx)
		if err != nil {
			return "", err
		}
		if asset := saved[ge.ID].Asset; asset != "" {
			return asset, nil
		}
	case err != nil && !errors.Is(err, store.ErrNotFound):
		return "", err
	}
	byAddress, err := a.store.AddressAssets(ctx)
	if err != nil {
		return "", err
	}
	return byAddress[strings.ToLower(addr.Checksum())].Asset, nil
}

// windowTainted reports whether any earlier turn of the chat holds page text. Its reply was
// shaped by web content, so text it led to must not become memory.
func (s *toolScope) windowTainted() bool { return s.priorTainted }

// untrustedApproved reports whether the policy let this call run only with the user's yes in
// its dialog (turn.UntrustedApproval). The tool then opens its dialog with the warning
// instead of refusing a chat that holds web content.
func untrustedApproved(ctx context.Context) bool {
	_, ok := turn.UntrustedApproval(ctx)
	return ok
}

// anyTainted reports whether an earlier turn holds page text.
func anyTainted(prior []turn.Prior) bool {
	return slices.ContainsFunc(prior, func(p turn.Prior) bool { return p.Tainted })
}

// preferencesLine is the [Environment] block's preferences line, or "" when the user saved
// none. Its values come from closed lists, so it holds no private value and no free text.
func preferencesLine(p store.Preferences) string {
	var parts []string
	if p.DefaultAsset != "" {
		parts = append(parts, "default_asset="+p.DefaultAsset)
	}
	if p.ReplyLength != "" {
		parts = append(parts, "reply_length="+p.ReplyLength)
	}
	if len(parts) == 0 {
		return ""
	}
	return "preferences: " + strings.Join(parts, "; ")
}

// memoryLocked reports whether the user declined a memory save in the conversation.
func (a *API) memoryLocked(convID string) bool {
	a.memoryMu.Lock()
	defer a.memoryMu.Unlock()
	return a.memoryLocks[convID]
}

// lockMemory turns memory saves off for the rest of a conversation. It lives in memory only.
func (a *API) lockMemory(convID string) {
	a.memoryMu.Lock()
	defer a.memoryMu.Unlock()
	if a.memoryLocks == nil {
		a.memoryLocks = make(map[string]bool)
	}
	a.memoryLocks[convID] = true
}
