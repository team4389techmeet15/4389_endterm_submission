package app

import (
	"slices"
	"strings"

	"accesslayer/internal/privacy/screen"
	"accesslayer/internal/privacy/vault"
)

// extractRequestRecipients returns the unique recipient handles present in a turn's
// screened user text, plus any trusted contact handles bound to naming aliases in that
// turn. [MY_WALLET] is excluded because mentioning one's own wallet does not name a payee.
// [REDACTED_SHORT_ADDR] is included so pasting a shortened address prevents substituting a
// prior turn's trusted recipient.
func extractRequestRecipients(screenedText string, bindings map[string]aliasBinding) []string {
	var out []string
	add := func(h string) {
		if h != "" && h != vault.MyWalletHandle && !slices.Contains(out, h) {
			out = append(out, h)
		}
	}
	for _, h := range vault.TrustedAddressHandleRe.FindAllString(screenedText, -1) {
		add(h)
	}
	for _, h := range vault.NameHandleRe.FindAllString(screenedText, -1) {
		add(h)
	}
	for _, h := range vault.PersonHandleRe.FindAllString(screenedText, -1) {
		add(h)
		if b, ok := bindings[h]; ok && !b.Contact.IsZero() {
			add(b.Contact.Handle())
		}
	}
	if strings.Contains(screenedText, screen.RedactedShortAddrMarker) {
		add(screen.RedactedShortAddrMarker)
	}
	return out
}

// extractQuestionRecipients returns the unique trusted recipient handles explicitly named
// in a Go-screened ask_user confirmation question (revealed from the vault to the user on
// the question card). External handles ([EXT_ADDR_N]), unbound [PERSON_N] aliases, and
// [MY_WALLET] are excluded.
func extractQuestionRecipients(questionText string, bindings map[string]aliasBinding) []string {
	var out []string
	add := func(h string) {
		if h != "" && h != vault.MyWalletHandle && !slices.Contains(out, h) {
			out = append(out, h)
		}
	}
	for _, h := range vault.TrustedAddressHandleRe.FindAllString(questionText, -1) {
		add(h)
	}
	for _, h := range vault.NameHandleRe.FindAllString(questionText, -1) {
		add(h)
	}
	for _, h := range vault.PersonHandleRe.FindAllString(questionText, -1) {
		if b, ok := bindings[h]; ok && !b.Contact.IsZero() {
			add(b.Contact.Handle())
		}
	}
	return out
}

// isRecipientHandle reports whether token is a handle that names an account or recipient
// (excluding [MY_WALLET]), used when the user clicks a recipient option on ask_user.
func isRecipientHandle(token string) bool {
	token = strings.TrimSpace(token)
	if token == "" || token == vault.MyWalletHandle {
		return false
	}
	if vault.IsNameHandle(token) || isRecipientAlias(token) {
		return true
	}
	return vault.AddressHandleRe.FindString(token) == token
}
