package app

import (
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"accesslayer/internal/core"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
	"accesslayer/internal/store/executionstore"
)

// MandateRecord is one approval of an action with the request entries it covers and what
// was signed after it, as stored, with the result of checking every hash link.
type MandateRecord struct {
	Subject  string               `json:"subject"`
	Action   string               `json:"action"`
	Asked    []MandateAskedView   `json:"asked"`
	Approved *MandateApprovedView `json:"approved,omitempty"`
	Signed   []MandateSignedView  `json:"signed"`
	// Linked reports that every entry matches its hash and every link names the entry
	// before it. Problems says in plain words what does not.
	Linked   bool     `json:"linked"`
	Problems []string `json:"problems"`
	// Compared reports that the wallet accepted the signed calls, so they were compared
	// with the requests. Differences names each value that does not match.
	Compared    bool     `json:"compared"`
	Differences []string `json:"differences"`
}

// MandateAskedView is a stored request entry. Current marks the entry of this record's
// own turn; a batch approval also covers the requests of other turns.
type MandateAskedView struct {
	Hash    string       `json:"hash"`
	Intact  bool         `json:"intact"`
	Current bool         `json:"current"`
	Entry   mandateAsked `json:"entry"`
}

// MandateApprovedView is a stored approval entry.
type MandateApprovedView struct {
	Hash   string          `json:"hash"`
	Intact bool            `json:"intact"`
	Entry  mandateApproved `json:"entry"`
}

// MandateSignedView is a stored signed entry.
type MandateSignedView struct {
	Hash   string        `json:"hash"`
	Intact bool          `json:"intact"`
	Entry  mandateSigned `json:"entry"`
}

// HandleValue is one handle of a record and the address behind it. Turn names the turn
// whose conversation holds it; it is empty for a grant request.
type HandleValue struct {
	Handle string `json:"handle"`
	Value  string `json:"value"`
	Turn   string `json:"turn,omitempty"`
}

// Plain warnings of a MandateRecord.
const (
	problemAskedChanged    = "A request entry does not match its hash: it was changed after it was written."
	problemAskedMissing    = "The approval names a request entry that is not stored."
	problemAskedNotBound   = "The approval does not name the request of this record."
	problemApprovalChanged = "The approval entry does not match its hash: it was changed after it was written."
	problemApprovalMissing = "No approval entry links to this request."
	problemSignedChanged   = "The signed entry does not match its hash: it was changed after it was written."
	problemSignedUnlinked  = "The signed entry does not link to the approval above."
	problemSignedMissing   = "No signed entry is stored, but this action has a wallet answer or a transaction."
)

const storedMandateText = "What you asked, what you approved and what was signed for this action, linked by hash. Addresses appear as handles, and your request keeps the handles of its screened text."

// storedMandate is a stored entry read back. hash is the hash stored with the row and
// recomputed the hash of its body; they differ when the body changed after it was written.
type storedMandate struct {
	intact     bool
	hash       string
	recomputed string
}

func readMandate(row store.MandateEntry, into any) storedMandate {
	m := storedMandate{hash: hex.EncodeToString(row.Hash[:]), recomputed: mandateHashHex(row.Body)}
	var tag struct {
		Kind string `json:"kind"`
	}
	m.intact = m.recomputed == m.hash &&
		json.Unmarshal([]byte(row.Body), &tag) == nil && tag.Kind == string(row.Kind) &&
		json.Unmarshal([]byte(row.Body), into) == nil
	return m
}

// mandateOwner names what a record's mandate entries are filed under.
type mandateOwner int

const (
	mandateOwnerTurn mandateOwner = iota
	mandateOwnerGrant
	mandateOwnerCall
)

// addMandates adds the mandate records filed under scope: a turn, a grant request or a call
// action.
func (a *API) addMandates(ctx context.Context, rec *ActionRecord, rows []store.MandateEntry, scope string, owner mandateOwner) error {
	var asked []MandateAskedView
	var approvals []MandateApprovedView
	var approvalHashes []string
	var signed []MandateSignedView
	askedByHash := map[string]int{}
	for _, row := range rows {
		switch row.Kind {
		case store.MandateAsked:
			var e mandateAsked
			m := readMandate(row, &e)
			askedByHash[m.hash] = len(asked)
			asked = append(asked, MandateAskedView{Hash: m.hash, Intact: m.intact, Current: true, Entry: e})
		case store.MandateApproved:
			var e mandateApproved
			m := readMandate(row, &e)
			approvals = append(approvals, MandateApprovedView{Hash: m.hash, Intact: m.intact, Entry: e})
			approvalHashes = append(approvalHashes, m.recomputed)
		case store.MandateSigned:
			var e mandateSigned
			m := readMandate(row, &e)
			signed = append(signed, MandateSignedView{Hash: m.hash, Intact: m.intact, Entry: e})
		}
	}

	// A batch approval also names the requests of other turns.
	var missing [][32]byte
	for _, ap := range approvals {
		for _, h := range ap.Entry.Binds {
			if _, ok := askedByHash[h]; ok {
				continue
			}
			if raw, err := hex.DecodeString(h); err == nil && len(raw) == 32 {
				missing = append(missing, [32]byte(raw))
			}
		}
	}
	others, err := a.store.MandateEntriesByHash(ctx, missing)
	if err != nil {
		return err
	}
	for _, row := range others {
		if row.Kind != store.MandateAsked {
			continue
		}
		var e mandateAsked
		m := readMandate(row, &e)
		if _, ok := askedByHash[m.hash]; !ok {
			askedByHash[m.hash] = len(asked)
			asked = append(asked, MandateAskedView{Hash: m.hash, Intact: m.intact, Current: false, Entry: e})
		}
	}

	chains := make([]MandateRecord, len(approvals))
	bound := map[string]bool{}
	for i, ap := range approvals {
		c := MandateRecord{Subject: ap.Entry.Subject, Action: ap.Entry.Action, Asked: []MandateAskedView{}, Signed: []MandateSignedView{}, Problems: []string{}, Differences: []string{}}
		approval := ap
		c.Approved = &approval
		if !ap.Intact {
			c.Problems = append(c.Problems, problemApprovalChanged)
		}
		ownBound := false
		for _, h := range ap.Entry.Binds {
			j, ok := askedByHash[h]
			if !ok {
				c.Problems = append(c.Problems, problemAskedMissing)
				continue
			}
			bound[h] = true
			view := asked[j]
			c.Asked = append(c.Asked, view)
			ownBound = ownBound || view.Current
			if !view.Intact {
				c.Problems = append(c.Problems, problemAskedChanged)
			}
		}
		if !ownBound {
			c.Problems = append(c.Problems, problemAskedNotBound)
		}
		chains[i] = c
	}

	// A signed entry joins the approval whose hash it names or, failing that, the latest
	// approval of its action, where its broken link shows.
	var orphans []MandateRecord
	for _, s := range signed {
		at := -1
		for i, ap := range approvals {
			if len(s.Entry.Binds) == 1 && s.Entry.Binds[0] == ap.Hash {
				at = i
			}
		}
		if at < 0 {
			for i, ap := range approvals {
				if ap.Entry.Action == s.Entry.Action {
					at = i
				}
			}
		}
		if at < 0 {
			orphans = append(orphans, MandateRecord{Subject: s.Entry.Subject, Action: s.Entry.Action, Asked: []MandateAskedView{},
				Signed: []MandateSignedView{s}, Problems: []string{problemSignedUnlinked}, Differences: []string{}})
			continue
		}
		c := &chains[at]
		c.Signed = append(c.Signed, s)
		if !s.Intact {
			c.Problems = append(c.Problems, problemSignedChanged)
		}
		if len(s.Entry.Binds) != 1 || s.Entry.Binds[0] != approvalHashes[at] {
			c.Problems = append(c.Problems, problemSignedUnlinked)
		}
	}
	// An approved action without a signed entry: the wallet may never have answered, or its
	// answer was not stored. A known answer or transaction means the entry is missing.
	for i := range chains {
		c := &chains[i]
		if len(c.Signed) > 0 || c.Approved.Entry.Decision != decisionApproved {
			continue
		}
		answered, err := a.actionAnswered(ctx, c.Subject, c.Action)
		if err != nil {
			return err
		}
		if answered {
			c.Problems = append(c.Problems, problemSignedMissing)
		}
	}
	for _, v := range asked {
		if v.Current && !bound[v.Hash] {
			orphans = append(orphans, MandateRecord{Subject: v.Entry.Subject, Asked: []MandateAskedView{v}, Signed: []MandateSignedView{},
				Problems: []string{problemApprovalMissing}, Differences: []string{}})
		}
	}
	for _, c := range append(chains, orphans...) {
		c.Problems = uniqueStrings(c.Problems)
		c.Linked = len(c.Problems) == 0
		compareSigned(&c)
		rec.Mandates = append(rec.Mandates, c)
	}
	if len(rows) > 0 {
		rec.StoredLocally = append(rec.StoredLocally, storedMandateText)
	}
	handles, err := a.mandateHandles(ctx, rec.Mandates, scope, owner)
	if err != nil {
		return err
	}
	rec.Handles = append(rec.Handles, handles...)
	return nil
}

func uniqueStrings(in []string) []string {
	out := []string{}
	for _, s := range in {
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

// compareSigned compares the calls the wallet accepted with the requests they serve.
func compareSigned(c *MandateRecord) {
	if c.Subject != mandatePayment || len(c.Signed) == 0 {
		return
	}
	s := c.Signed[len(c.Signed)-1].Entry
	if s.Wallet.Status != "ok" {
		return
	}
	c.Compared = true
	diff := map[string]bool{}
	if len(s.Calls) != len(c.Asked) {
		diff["calls"] = true
	}
	for _, a := range c.Asked {
		i := slices.IndexFunc(s.Calls, func(call mandateCall) bool { return call.Turn == a.Entry.Turn })
		if i < 0 {
			diff["calls"] = true
			continue
		}
		d, want := s.Calls[i].Decoded, a.Entry.Constraints
		if len(want.Recipients) != 1 || d.Recipient != want.Recipients[0] {
			diff["recipient"] = true
		}
		if d.Amount != want.Amount {
			diff["amount"] = true
		}
		if d.Asset != want.Asset {
			diff["asset"] = true
		}
		if s.Wallet.Chain != want.Chain {
			diff["network"] = true
		}
	}
	for _, name := range []string{"recipient", "amount", "asset", "network", "calls"} {
		if diff[name] {
			c.Differences = append(c.Differences, name)
		}
	}
}

// mandateHandles resolves the handles of the mandate records for the local view.
func (a *API) mandateHandles(ctx context.Context, mandates []MandateRecord, scope string, owner mandateOwner) ([]HandleValue, error) {
	switch owner {
	case mandateOwnerGrant:
		return a.grantHandles(ctx, scope, mandates)
	case mandateOwnerCall:
		return a.callHandles(ctx, scope, mandates)
	}
	type key struct{ turn, handle string }
	seen := map[key]bool{}
	var keys []key
	add := func(turn string, texts ...string) {
		if turn == "" {
			return
		}
		for _, text := range texts {
			for _, h := range mandateHandleRe.FindAllString(text, -1) {
				if k := (key{turn, h}); !seen[k] {
					seen[k] = true
					keys = append(keys, k)
				}
			}
		}
	}
	for _, m := range mandates {
		for _, v := range m.Asked {
			add(v.Entry.Turn, append([]string{v.Entry.Text}, v.Entry.Constraints.Recipients...)...)
		}
		if m.Approved != nil {
			for _, l := range append(append([]mandateLine{}, m.Approved.Entry.Dialog.Message...), m.Approved.Entry.Dialog.Detail...) {
				add(l.Turn, l.Text)
			}
		}
		for _, s := range m.Signed {
			for _, call := range s.Entry.Calls {
				add(call.Turn, call.Target, call.Decoded.Recipient)
			}
		}
	}
	// An address handle resolves from what the approval's review stored: its sender and each
	// member's recipient. The vault's [MY_WALLET] is never read, because a later turn can bind
	// it to another account. A review that no longer matches the approval's risk hash
	// resolves nothing.
	values := map[key]string{}
	for _, m := range mandates {
		if m.Approved == nil || m.Subject != mandatePayment {
			continue
		}
		review, err := a.executionStore.GetExecutionReview(ctx, m.Approved.Entry.Action)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if risk := review.RiskHash(); hex.EncodeToString(risk[:]) != m.Approved.Entry.RiskHash {
			continue
		}
		// The approval binds one request entry per member, in member order. The calls of one
		// draft share a turn, so a member's entry is found by its position.
		for i, member := range review.Members {
			turn := member.Record.TurnID
			values[key{turn, vault.MyWalletHandle}] = review.Payload.From.Checksum()
			if len(m.Asked) != len(review.Members) {
				continue
			}
			if e := m.Asked[i].Entry; e.Turn == turn && len(e.Constraints.Recipients) == 1 {
				values[key{turn, e.Constraints.Recipients[0]}] = member.Record.Payment.To.Checksum()
			}
		}
	}
	// A name handle resolves from the names the user typed in the turn's conversation.
	for _, k := range keys {
		if _, ok := values[k]; ok || !vault.NameHandleFullRe.MatchString(k.handle) {
			continue
		}
		t, err := a.store.TurnRecordByID(ctx, k.turn)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		n, err := a.store.LookupENSName(ctx, t.ConversationID, k.handle)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		values[k] = n.Name
	}
	// Amount references and naming aliases resolve from the rows of their own turn. An
	// amount entry keeps the value it was minted with. An alias resolves through the binding
	// the turn stored and the vault address of the bound contact or typed address, which
	// never changes. An alias bound to [MY_WALLET] is left out, because a later turn can
	// bind [MY_WALLET] to another account. A value from the review takes precedence.
	read := map[string]bool{}
	for _, k := range keys {
		if read[k.turn] || !strings.HasPrefix(k.handle, "[AMT_") && !strings.HasPrefix(k.handle, "[CONTACT_") && !namingAlias(k.handle) {
			continue
		}
		read[k.turn] = true
		turnValues, err := a.turnHandleValues(ctx, k.turn)
		if err != nil {
			return nil, err
		}
		for h, v := range turnValues {
			if _, set := values[key{k.turn, h}]; !set {
				values[key{k.turn, h}] = v
			}
		}
	}
	out := []HandleValue{}
	for _, k := range keys {
		if v, ok := values[k]; ok {
			out = append(out, HandleValue{Handle: k.handle, Value: v, Turn: k.turn})
		}
	}
	slices.SortFunc(out, func(x, y HandleValue) int {
		if c := strings.Compare(x.Turn, y.Turn); c != 0 {
			return c
		}
		return strings.Compare(x.Handle, y.Handle)
	})
	return out, nil
}

// turnHandleValues returns the values of the amount references and naming aliases of one
// turn, by handle, for the local view only.
func (a *API) turnHandleValues(ctx context.Context, turnID string) (map[string]string, error) {
	t, err := a.store.TurnRecordByID(ctx, turnID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	_, entries, err := a.store.LoadVaultEntries(ctx, t.ConversationID)
	if err != nil {
		return nil, err
	}
	byHandle := map[string]store.VaultEntry{}
	out := map[string]string{}
	for _, e := range entries {
		byHandle[e.Handle] = e
		switch vault.Kind(e.Kind) {
		case vault.KindAmount:
			if e.CanonicalValue != "" {
				out[e.Handle] = e.CanonicalValue
			}
		case vault.KindContact:
			if e.CanonicalValue != "" {
				if e.DisplayLabel != "" {
					out[e.Handle] = e.DisplayLabel + " (" + e.CanonicalValue + ")"
				} else {
					out[e.Handle] = e.CanonicalValue
				}
			}
		}
	}
	for _, b := range t.AliasBindings {
		if b.Bound == vault.MyWalletHandle {
			continue
		}
		typed := cmp.Or(b.Surface, byHandle[b.Alias].CanonicalValue)
		bound, ok := byHandle[b.Bound]
		addr, err := core.ParseAddress(bound.CanonicalValue)
		switch k := vault.Kind(bound.Kind); {
		case b.Bound != "" && ok && err == nil && vault.TrustClass(bound.TrustClass) == vault.TrustTrusted && (k == vault.KindContact || k == vault.KindAddress):
			out[b.Alias] = cmp.Or(b.Label, typed) + " (" + addr.Checksum() + ")"
		case typed != "":
			out[b.Alias] = typed
		}
	}
	return out, nil
}

// Placeholders of a grant request's mandate entries.
const (
	grantOwnerHandle     = "[OWNER]"
	grantRecipientHandle = "[RECIPIENT_%d]"
)

// grantHandles resolves the placeholders of a grant request from its stored terms.
func (a *API) grantHandles(ctx context.Context, operationID string, mandates []MandateRecord) ([]HandleValue, error) {
	if len(mandates) == 0 {
		return nil, nil
	}
	req, err := a.executionStore.GrantRequestByID(ctx, operationID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	terms := req.Approval.Grant
	out := []HandleValue{{Handle: grantOwnerHandle, Value: terms.Owner.Checksum()}}
	for i, r := range terms.Recipients {
		out = append(out, HandleValue{Handle: fmt.Sprintf(grantRecipientHandle, i+1), Value: r.Checksum()})
	}
	return out, nil
}

// actionAnswered reports whether the wallet answered an action or a transaction for it is
// known: the payment's dispatch holds a transaction hash or an observation, or the grant
// request is no longer waiting.
func (a *API) actionAnswered(ctx context.Context, subject, action string) (bool, error) {
	switch subject {
	case mandatePayment:
		d, err := a.executionStore.GetExecution(ctx, action)
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if d.Observation != nil {
			return true, nil
		}
		for _, at := range d.Attempts {
			if at.TxHash != ([32]byte{}) {
				return true, nil
			}
		}
		return false, nil
	case mandateGrant:
		req, err := a.executionStore.GrantRequestByID(ctx, action)
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return err == nil && req.Status != executionstore.GrantWaiting, err
	case mandateRevokeAllowance, mandateDisableGrant, mandateLighterCall, mandateCallDraft:
		call, err := a.executionStore.GetCallAction(ctx, action)
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return err == nil && call.TxHash != ([32]byte{}), err
	default:
		return false, nil
	}
}
