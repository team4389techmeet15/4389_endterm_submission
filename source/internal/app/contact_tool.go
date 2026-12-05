package app

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"unicode"

	"accesslayer/internal/core"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

const saveContactTool = "save_contact"

// contactSpec is a tool that reads nothing, sends nothing and writes locally (spec 6.4). It
// saves at once, unless untrusted text entered the chat: then the policy asks instead of
// refusing (turn.Spec.Confirms), and a native dialog shows the exact contact with the warning.
var contactSpec = turn.Spec{Effect: turn.EffectLocalWrite, Confirms: true}

// The argument schemas of save_contact. A label is plain text, or the [PERSON_N] or
// [CONTACT_N] handle that stands for a name the user typed in this message. An address is an
// address handle; an external one is saved only after a dialog that always shows (DA-149).
const (
	contactLabelArgument   = `{"type":"string","pattern":"^(?:\\[(?:PERSON|CONTACT)_[1-9][0-9]*\\]|[^\\[\\]]{1,128})$","maxLength":128}`
	contactAddressArgument = `{"type":"string","pattern":"^\\[(?:(?:EXT_)?ADDR|CONTACT)_[1-9][0-9]*\\]$","maxLength":64}`
)

func (s *toolScope) contactTool() turnTool {
	return turnTool{
		name: saveContactTool, spec: contactSpec, api: s.api,
		description: "Save an address as a contact when the user asks. Pass the label exactly as the user wrote it: text, or the [PERSON_N] or [CONTACT_N] reference in its place. Pass the address handle, [ADDR_N], or [EXT_ADDR_N] for one the user pasted or that came from outside: the app then asks the user in a dialog that warns about it. The result names the new [CONTACT_N].",
		schema:      schema(`"label":`+contactLabelArgument+`,"address":`+contactAddressArgument, `"label","address"`),
		extract:     s.extractSaveContactFields,
		execute:     s.saveContact,
	}
}

// saveContact saves a trusted address under a label after the user confirms the exact label,
// the full checksummed address and where the address came from in a native dialog. It keeps
// the rules of AddContact: label rules and the look-alike refusal. It also refuses a label
// that a saved contact already has. An external address, such as one the user pasted, becomes a
// contact only through a native dialog that always shows (DA-149).
func (s *toolScope) saveContact(ctx context.Context, args json.RawMessage) (json.RawMessage, error) {
	var req struct {
		Label   string `json:"label"`
		Address string `json:"address"`
	}
	if err := json.Unmarshal(args, &req); err != nil {
		return nil, err
	}
	raw := req.Label
	typed := vault.IsPersonHandle(raw)
	if contactLabelRe.MatchString(raw) {
		// A name that starts a saved contact's label reaches the model as that contact's
		// handle. The new contact takes the text the user typed there, never the saved label.
		if raw = s.typedSurface(raw); raw == "" {
			return nil, failContactLabel
		}
		typed = true
	} else if typed {
		e, ok := s.privacy.LookupAlias(raw)
		if !ok {
			return nil, failContactLabel
		}
		if raw = e.DisplayLabel; raw == "" {
			raw = e.CanonicalValue
		}
	}
	label, key, ok := contactLabel(raw)
	// A label that the model wrote holds no format character at all: a hidden one could make
	// two labels read the same. A name the user typed keeps the rule of contactLabel.
	if !ok || !typed && strings.ContainsFunc(label, func(r rune) bool { return unicode.Is(unicode.Cf, r) }) {
		return nil, failContactLabel
	}
	if same, err := s.api.store.ContactsByLabelKey(ctx, key); err != nil {
		return nil, failContactsUnavailable
	} else if len(same) > 0 {
		return nil, failContactLabelTaken
	}
	if contactLabelRe.MatchString(req.Address) {
		// The screen shows a typed address that is already saved as that contact's handle.
		return nil, turn.RecoverableError{Code: "contact_exists", Retry: turn.RetryNever, Data: map[string]string{
			"contact": req.Address,
			"message": "This address is already saved as this contact. Tell the user, naming the contact by its reference; they can rename it on the Contacts screen.",
		}}
	}
	addr, outside, err := s.contactAddress(req.Address)
	if err != nil {
		return nil, err
	}
	saved, err := s.api.store.ListContacts(ctx)
	if err != nil {
		return nil, failContactsUnavailable
	}
	for _, c := range saved {
		if c.Address == addr.Checksum() {
			return nil, failContactExists
		}
	}
	if _, lookalike, err := s.api.lookalikeContact(ctx, addr); err != nil {
		return nil, failContactsUnavailable
	} else if lookalike {
		return nil, failContactLookalike
	}
	if s.api == nil || s.api.prompter == nil {
		return nil, failContactsUnavailable
	}
	var approved bool
	if outside != "" {
		// DA-135 as amended by DA-149: an address from outside this app, such as one the user
		// pasted, becomes a contact only through this dialog, which always shows.
		approved, err = s.api.prompter.Confirm(ctx, ConfirmRequest{
			Title:   "Save an address from outside this app?",
			Message: label + " will receive payments at " + addr.Checksum(),
			Detail: "You did not type this address in this chat: it " + outside + ". Look-alike addresses are planted to trick " +
				"people into saving them (address poisoning). Check every character against a source you trust before saving.",
			ConfirmLabel: "Save contact",
			CancelLabel:  "Cancel",
		})
		if err != nil {
			return nil, NewError("prompt_failed", "native confirmation failed")
		}
	} else {
		origin, oerr := s.addressOrigin(ctx, addr)
		if oerr != nil {
			return nil, oerr
		}
		approved, err = s.confirmSave(ctx, ConfirmRequest{
			Title:   "Save contact?",
			Message: label + " will receive payments at " + addr.Checksum(),
			Detail: "The assistant asks to save this contact. The address is " + origin + ". " +
				"Check every character of the address against a source you trust.",
			ConfirmLabel: "Save contact",
			CancelLabel:  "Cancel",
		})
	}
	if err != nil {
		return nil, err
	}
	if !approved {
		return nil, declinedError{message: "The user did not save the contact."}
	}
	c, err := s.api.insertContact(ctx, label, key, addr, "chat")
	if errors.Is(err, store.ErrContactExists) {
		return nil, failContactExists
	}
	if err != nil {
		return nil, err
	}
	contact, err := s.privacy.RegisterTrustedContact(ctx, addr, c.ID, s.seq)
	if err != nil {
		return nil, err
	}
	return s.out.contactSaved(contact.Handle(), strings.TrimSpace(req.Address))
}

// confirmSave asks before a save only when the policy answered Ask because untrusted text
// entered the chat, so injected text cannot save in the user's name. A save the user asks
// for in a chat without outside text runs at once, and the user can undo it on its screen.
func (s *toolScope) confirmSave(ctx context.Context, req ConfirmRequest) (bool, error) {
	warning, ask := turn.UntrustedApproval(ctx)
	if !ask {
		return true, nil
	}
	req.Detail = warning + req.Detail
	return s.api.prompter.Confirm(ctx, req)
}

var contactLabelRe = regexp.MustCompile(`^\[CONTACT_[1-9][0-9]*\]$`)

// typedSurface is the text the user typed in this message where the screen put handle, or
// "" when the handle does not stand for text of this message.
func (s *toolScope) typedSurface(handle string) string {
	for _, span := range s.ingress.Spans {
		if span.Handle == handle && span.OrigStart >= 0 && span.OrigStart < span.OrigEnd && span.OrigEnd <= len(s.typedRaw) {
			return strings.TrimSpace(s.typedRaw[span.OrigStart:span.OrigEnd])
		}
	}
	return ""
}

// addressOrigin says, for the dialog, where a trusted address of this conversation came
// from: the ENS name it resolved to, or the user's own typing.
func (s *toolScope) addressOrigin(ctx context.Context, addr core.Address) (string, error) {
	lookups, err := s.api.store.ListENSLookups(ctx, s.privacy.ConversationID())
	if err != nil {
		return "", err
	}
	for i := len(lookups) - 1; i >= 0; i-- {
		if lookups[i].Address == addr {
			return "the address of the ENS name " + lookups[i].Name + " that you typed in this chat", nil
		}
	}
	return "an address you typed in this chat", nil
}

// contactAddress resolves the address argument of save_contact: a trusted address handle, or
// an external one (DA-149), for which outside says in words where it came from. Any other
// handle is refused.
func (s *toolScope) contactAddress(handle string) (core.Address, string, error) {
	if ref, ok := s.privacy.LookupTrustedHandle(handle); ok {
		entry, err := s.privacy.ResolveTrusted(ref)
		if err != nil || entry.Kind != vault.KindAddress {
			return core.Address{}, "", failAddressUntrusted
		}
		addr, err := entry.Address()
		if err != nil {
			return core.Address{}, "", failAddressUntrusted
		}
		return addr, "", nil
	}
	ref, ok := s.privacy.LookupExternalHandle(handle)
	if !ok {
		return core.Address{}, "", failAddressUntrusted
	}
	entry, err := s.privacy.ResolveExternal(ref)
	if err != nil || entry.Kind != vault.KindAddress {
		return core.Address{}, "", failAddressUntrusted
	}
	addr, err := entry.Address()
	if err != nil {
		return core.Address{}, "", failAddressUntrusted
	}
	outside := "came from outside this app"
	switch entry.SourceOrigin {
	case vault.OriginWeb:
		outside = "was pasted into this chat, or came from a page or document"
	case vault.OriginChainRead:
		outside = "came from a chain read in this chat, such as your activity"
	}
	return addr, outside, nil
}
