package app

import (
	"context"

	"accesslayer/internal/privacy/screen"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
)

// maxBindingBytes, maxBindingRecords and maxNameBindingRecords are the store's limits for
// one turn's records: the bytes of a naming alias's surface and label, the naming alias
// records, and the [NAME_N] records.
const (
	maxBindingBytes       = 128
	maxBindingRecords     = 32
	maxNameBindingRecords = 32
)

// aliasBinding records how a person alias in one turn resolved to a saved contact.
type aliasBinding struct {
	Matches int
	Contact vault.TrustedRef
}

// bindTurnAliases binds the turn's naming aliases once, at turn start, with the contact
// choices the user made in Go, and returns the records the turn stores for reveal. Every
// later step of the turn uses these bindings. raw is the user's text, for the names as typed.
func (s *toolScope) bindTurnAliases(ctx context.Context, raw string, choices map[string]string) ([]store.AliasBinding, error) {
	bound, err := s.api.bindAliases(ctx, s.privacy, s.screened, s.ingress.Inventory, s.seq, choices)
	if err != nil {
		return nil, err
	}
	s.aliasBindings = bound
	surfaces := map[string]string{}
	for _, span := range s.ingress.Spans {
		if _, seen := surfaces[span.Handle]; !seen && span.OrigStart >= 0 && span.OrigStart <= span.OrigEnd && span.OrigEnd <= len(raw) {
			surfaces[span.Handle] = raw[span.OrigStart:span.OrigEnd]
		}
	}
	var withBound, without []store.AliasBinding
	seen := map[string]bool{}
	for _, h := range screen.AliasHandles(s.screened) {
		if seen[h] || !namingAlias(h) {
			continue
		}
		seen[h] = true
		rec := store.AliasBinding{Alias: h, Surface: surfaces[h]}
		if len(rec.Surface) > maxBindingBytes {
			rec.Surface = ""
		}
		if b := bound[h]; !b.Contact.IsZero() {
			rec.Bound = b.Contact.Handle()
			if rec.Label, err = s.boundLabel(h, b); err != nil {
				return nil, err
			}
			withBound = append(withBound, rec)
			continue
		}
		if rec.Surface != "" {
			without = append(without, rec)
		}
	}
	recs := append(withBound, without...)
	if len(recs) > maxBindingRecords {
		// An alias with no record shows its vault value, so the cap loses only display.
		recs = recs[:maxBindingRecords]
	}
	return recs, nil
}

// boundLabel is the saved label of the contact that a binding names, as the entity
// inventory read it when the turn started.
func (s *toolScope) boundLabel(alias string, b aliasBinding) (string, error) {
	e, err := s.privacy.ResolveTrusted(b.Contact)
	if err != nil {
		return "", err
	}
	for _, c := range s.ingress.Inventory.Aliases[alias].candidates() {
		if c.ID == e.ContactID && len(c.Label) <= maxBindingBytes {
			return c.Label, nil
		}
	}
	return "", nil
}

// namingAlias reports whether a handle is an unbound person mention ([PERSON_N]).
func namingAlias(h string) bool {
	return isRecipientAlias(h)
}
