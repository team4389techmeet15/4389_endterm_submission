package app

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"unicode"

	"accesslayer/internal/core"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

const saveContactTool = "save_contact"

// contactSpec is a tool that reads nothing, sends nothing and writes locally (spec 6.4). Its
// native dialog shows the exact contact, so after untrusted text the policy asks instead of
// refusing (turn.Spec.Confirms), and the dialog carries the warning.
var contactSpec = turn.Spec{Effect: turn.EffectLocalWrite, Confirms: true}

// The argument schemas of save_contact. A label is plain text or the [PERSON_N] handle of a
// name the user typed. An address is an address handle; the tool refuses an external one.
const (
	contactLabelArgument   = `{"type":"string","pattern":"^(?:\\[PERSON_[1-9][0-9]*\\]|[^\\[\\]]{1,128})$","maxLength":128}`
	contactAddressArgument = `{"type":"string","pattern":"^\\[(?:EXT_)?ADDR_[1-9][0-9]*\\]$","maxLength":64}`
)

func (s *toolScope) contactTool() turnTool {
	return turnTool{
		name: saveContactTool, spec: contactSpec, api: s.api,
		description: "Ask the user, in a native dialog, to save an address the user typed as a contact under a label. Pass the label as text or as the user's [PERSON_N] name, and the [ADDR_N] handle. The result names the new [CONTACT_N].",
		schema:      schema(`"label":`+contactLabelArgument+`,"address":`+contactAddressArgument, `"label","address"`),
		extract:     s.extractSaveContactFields,
		execute:     s.saveContact,
	}
}

// saveContact saves a trusted address under a label after the user confirms the exact label,
// the full checksummed address and where the address came from in a native dialog. It keeps
// the rules of AddContact: label rules and the look-alike refusal. It also refuses a label
// that a saved contact already has. An external address never becomes a contact.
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
	if typed {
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
	ref, ok := s.privacy.LookupTrustedHandle(req.Address)
	if !ok {
		return nil, failAddressUntrusted
	}
	entry, err := s.privacy.ResolveTrusted(ref)
	if err != nil || entry.Kind != vault.KindAddress {
		return nil, failAddressUntrusted
	}
	addr, err := entry.Address()
	if err != nil {
		return nil, failAddressUntrusted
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
	origin, err := s.addressOrigin(ctx, addr)
	if err != nil {
		return nil, err
	}
	if s.api == nil || s.api.prompter == nil {
		return nil, failContactsUnavailable
	}
	warning, _ := turn.UntrustedApproval(ctx)
	approved, err := s.api.prompter.Confirm(ctx, ConfirmRequest{
		Title:   "Save contact?",
		Message: label + " will receive payments at " + addr.Checksum(),
		Detail: warning + "The assistant asks to save this contact. The address is " + origin + ". " +
			"Check every character of the address against a source you trust.",
		ConfirmLabel: "Save contact",
		CancelLabel:  "Cancel",
	})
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
