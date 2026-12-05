package app

import (
	"context"
	"slices"
	"unicode/utf8"

	"accesslayer/internal/core"
	"accesslayer/internal/privacy/screen"
	"accesslayer/internal/privacy/vault"
)

const (
	maxLabelChoices       = 8
	maxChoiceMentionBytes = 128
	choiceMismatch        = "The contact choice does not match this message."
	tooManyChoices        = "Too many names match saved contacts. Write the address or the full contact name for some of them."
)

// labelChoices checks the shape of the user's contact choices and keys them by the
// normalized mention, as the label pass and bindAliases read them.
func labelChoices(choices []LabelChoice) (map[string]string, error) {
	if len(choices) == 0 {
		return nil, nil
	}
	if len(choices) > maxLabelChoices {
		return nil, NewError("invalid_params", "A message can carry at most 8 contact choices.")
	}
	out := make(map[string]string, len(choices))
	for _, c := range choices {
		norm := vault.NormalizeAlias(c.Mention)
		if norm == "" || len(c.Mention) > maxChoiceMentionBytes || !utf8.ValidString(c.Mention) || len(c.ContactID) > maxChoiceMentionBytes {
			return nil, NewError("invalid_params", choiceMismatch)
		}
		if prev, seen := out[norm]; seen && prev != c.ContactID {
			return nil, NewError("invalid_params", choiceMismatch)
		}
		out[norm] = c.ContactID
	}
	return out, nil
}

// contactChoice checks the user's choices against the ambiguous mentions of this screened
// text and returns the question for the first mention that has no answer yet. A choice must
// name a mention that is ambiguous here, and either one of that mention's candidates or ""
// for someone else; anything else is refused, so the WebView cannot pick a contact for Go.
// With every mention answered, it returns the choices keyed by normalized mention. A text
// with more ambiguous mentions than one request can answer is refused at once.
func (a *API) contactChoice(ctx context.Context, res screen.UserResult, choices []LabelChoice) (*ContactChoiceView, map[string]string, error) {
	mentions := map[string]bool{}
	for _, amb := range res.AmbiguousLabels {
		mentions[amb.Norm] = true
	}
	if len(mentions) > maxLabelChoices {
		return nil, nil, NewError("input_blocked", tooManyChoices)
	}
	chosen, err := labelChoices(choices)
	if err != nil {
		return nil, nil, err
	}
	for norm, id := range chosen {
		i := slices.IndexFunc(res.AmbiguousLabels, func(amb screen.LabelAmbiguity) bool { return amb.Norm == norm })
		if i < 0 || id != "" && !slices.ContainsFunc(res.AmbiguousLabels[i].Candidates, func(c screen.SavedLabel) bool { return c.ID == id }) {
			return nil, nil, NewError("invalid_params", choiceMismatch)
		}
	}
	for _, amb := range res.AmbiguousLabels {
		if _, answered := chosen[amb.Norm]; answered {
			continue
		}
		view, err := a.choiceView(ctx, amb)
		return view, nil, err
	}
	return nil, chosen, nil
}

// choiceView lists each candidate's saved label and checksummed address, as the contacts
// table holds them now.
func (a *API) choiceView(ctx context.Context, amb screen.LabelAmbiguity) (*ContactChoiceView, error) {
	saved, err := a.store.ListContacts(ctx)
	if err != nil {
		return nil, err
	}
	view := &ContactChoiceView{Mention: amb.Mention, Options: []ContactOptionView{}}
	for _, c := range amb.Candidates {
		for _, s := range saved {
			if s.ID != c.ID {
				continue
			}
			if addr, err := core.ParseAddress(s.Address); err == nil {
				view.Options = append(view.Options, ContactOptionView{ContactID: s.ID, Label: s.Label, Address: addr.Checksum()})
			}
		}
	}
	return view, nil
}
