package vault

import (
	"regexp"
	"strings"
)

// Unified handle grammar: single source of truth for every bracketed handle and
// system marker across vault, screen, thread, turn, intent, and reveal.
//
// Supported handles:
//   - [MY_WALLET]
//   - [CONTACT_N], [ADDR_N], [ZK_ADDR_N], [NAME_N], [TX_N], [URL_N], [AMT_N]
//   - [PERSON_N], [PHONE_N], [EMAIL_N], [STREET_N], [ACCOUNT_N], [ORDER_N]
//   - [EXT_ADDR_N], [EXT_ZK_ADDR_N], [EXT_TX_N], [EXT_URL_N]
const (
	// ExactHandlePattern matches any valid handle exactly as issued by the vault or ENS table.
	ExactHandlePattern = `\[(?:MY_WALLET|(?:CONTACT|ZK_ADDR|ADDR|NAME|TX|URL|AMT|PERSON|EMAIL|PHONE|STREET|ACCOUNT|ORDER)_[1-9][0-9]*|EXT_(?:ZK_ADDR|ADDR|TX|URL)_[1-9][0-9]*)\]`

	// MarkerPattern matches any valid issued handle or system redaction/unknown marker.
	MarkerPattern = `\[(?:MY_WALLET|(?:CONTACT|ZK_ADDR|ADDR|NAME|TX|URL|AMT|PERSON|EMAIL|PHONE|STREET|ACCOUNT|ORDER)_[1-9][0-9]*|EXT_(?:ZK_ADDR|ADDR|TX|URL)_[1-9][0-9]*|REDACTED(?:_[A-Z0-9]+)*|UNKNOWN_HANDLE(?::[^\]]*)?)\]`

	// DefuseHandleLikePattern matches handle-shaped bracketed tokens (excluding [NAME_N],
	// which user ingress issues prior to ScreenUserInput) and system markers in any case
	// with optional inner whitespace, for handle defusal before minting real handles.
	DefuseHandleLikePattern = `(?i)\[\s*(?:MY_WALLET|(?:EXT_)?(?:ZK_ADDR|ADDR|CONTACT|TX|URL|AMT|WALLET|PERSON|EMAIL|PHONE|STREET|ACCOUNT|ORDER)_[A-Z0-9_]+|REDACTED(?:_[A-Z0-9]+)*|UNKNOWN_HANDLE(?::[^\]]*)?)\s*\]`

	// DefuseNamePattern matches pasted [NAME_...] tokens in any case with optional inner spaces.
	DefuseNamePattern = `(?i)\[\s*NAME_[A-Z0-9_]+\s*\]`

	// ModelHandlePattern matches every handle-shaped token in model output or replay text,
	// including [NAME_...], in any case with optional inner whitespace.
	ModelHandlePattern = `(?i)\[\s*(?:MY_WALLET|(?:EXT_)?(?:ZK_ADDR|ADDR|CONTACT|TX|URL|AMT|WALLET|PERSON|EMAIL|PHONE|STREET|ACCOUNT|ORDER)_[A-Z0-9_]+|NAME_[A-Z0-9_]+)\s*\]`

	// SystemMarkerPattern matches system-reserved markers that untrusted or model text must not forge.
	SystemMarkerPattern = `(?i)\[\s*(?:REDACTED(?:_[A-Z0-9]+)*|UNKNOWN_HANDLE(?::[^\]]*)?)\s*\]`

	// AliasHandlePattern matches every redaction alias handle issued by the vault.
	AliasHandlePattern = `\[(?:PERSON|EMAIL|PHONE|STREET|ACCOUNT|ORDER)_[1-9][0-9]*\]`

	// AddressHandlePattern matches wallet, contact, trusted address, and external address handles.
	AddressHandlePattern = `\[(?:MY_WALLET|(?:EXT_)?ADDR_[1-9][0-9]*|CONTACT_[1-9][0-9]*)\]`

	// TrustedAddressHandlePattern matches [ADDR_N] and [CONTACT_N].
	TrustedAddressHandlePattern = `\[(?:ADDR|CONTACT)_[1-9][0-9]*\]`

	// NameHandlePattern matches [NAME_N].
	NameHandlePattern = `\[NAME_[1-9][0-9]*\]`

	// AmountHandlePattern matches [AMT_N].
	AmountHandlePattern = `\[AMT_[1-9][0-9]*\]`

	// PersonHandlePattern matches [PERSON_N].
	PersonHandlePattern = `\[PERSON_[1-9][0-9]*\]`

	// ContactHandlePattern matches [CONTACT_N].
	ContactHandlePattern = `\[CONTACT_[1-9][0-9]*\]`

	// ExternalHandlePattern matches [EXT_ADDR_N], [EXT_ZK_ADDR_N], [EXT_TX_N], and [EXT_URL_N].
	ExternalHandlePattern = `\[EXT_(?:ZK_ADDR|ADDR|TX|URL)_[1-9][0-9]*\]`
)

// Reserved markers that only Go writes into model input: the event marker wraps app events,
// the data marker wraps external web content, and the environment marker opens the block
// that the system prompt calls authoritative.
const (
	EventOpenMarker   = "[EVENT]"
	EventCloseMarker  = "[/EVENT]"
	DataOpenMarker    = "[DATA]"
	DataCloseMarker   = "[/DATA]"
	EnvironmentMarker = "[Environment]"

	// ReservedMarkerPattern matches every reserved marker, open or close, in any case and
	// with spaces inside the brackets, around the slash and between the letters of the word.
	// Screens defuse each match in user, page, and model text, so that text cannot forge one.
	ReservedMarkerPattern = `(?i)\[\s*/?\s*(?:E\s*V\s*E\s*N\s*T|D\s*A\s*T\s*A|E\s*N\s*V\s*I\s*R\s*O\s*N\s*M\s*E\s*N\s*T)\s*\]`

	// ContextMarkerPattern matches the conversation-context frame markers written by
	// renderContext (open or close, with optional inner spaces or trailing colon payload).
	ContextMarkerPattern = `(?i)\[\s*/?\s*(?:(?:E\s*N\s*D\s*O\s*F\s*)?C\s*O\s*N\s*V\s*E\s*R\s*S\s*A\s*T\s*I\s*O\s*N\s*C\s*O\s*N\s*T\s*E\s*X\s*T(?:\s*:[^\]]*)?)\s*\]`
)

var (
	ExactHandleRe          = regexp.MustCompile(ExactHandlePattern)
	ExactHandleFullRe      = regexp.MustCompile(`^` + ExactHandlePattern + `$`)
	MarkerRe               = regexp.MustCompile(MarkerPattern)
	DefuseHandleLikeRe     = regexp.MustCompile(DefuseHandleLikePattern)
	DefuseNameRe           = regexp.MustCompile(DefuseNamePattern)
	ModelHandleRe          = regexp.MustCompile(ModelHandlePattern)
	SystemMarkerRe         = regexp.MustCompile(SystemMarkerPattern)
	AliasHandleRe          = regexp.MustCompile(AliasHandlePattern)
	AddressHandleRe        = regexp.MustCompile(AddressHandlePattern)
	TrustedAddressHandleRe = regexp.MustCompile(TrustedAddressHandlePattern)
	NameHandleRe           = regexp.MustCompile(NameHandlePattern)
	NameHandleFullRe       = regexp.MustCompile(`^` + NameHandlePattern + `$`)
	AmountHandleRe         = regexp.MustCompile(AmountHandlePattern)
	AmountHandleFullRe     = regexp.MustCompile(`^` + AmountHandlePattern + `$`)
	PersonHandleRe         = regexp.MustCompile(PersonHandlePattern)
	PersonHandleFullRe     = regexp.MustCompile(`^` + PersonHandlePattern + `$`)
	ContactHandleRe        = regexp.MustCompile(ContactHandlePattern)
	ContactHandleFullRe    = regexp.MustCompile(`^` + ContactHandlePattern + `$`)
	ExternalHandleRe       = regexp.MustCompile(ExternalHandlePattern)
	ReservedMarkerRe       = regexp.MustCompile(ReservedMarkerPattern)
	ContextMarkerRe        = regexp.MustCompile(ContextMarkerPattern)
)

// IsExternalHandle reports whether handle has the [EXT_*] prefix.
func IsExternalHandle(handle string) bool {
	return strings.HasPrefix(handle, "[EXT_")
}

// IsPersonHandle reports whether handle is a valid [PERSON_N] handle.
func IsPersonHandle(handle string) bool {
	return PersonHandleFullRe.MatchString(handle)
}

// IsNameHandle reports whether handle is a valid [NAME_N] handle.
func IsNameHandle(handle string) bool {
	return NameHandleFullRe.MatchString(handle)
}

// IsAmountHandle reports whether handle is a valid [AMT_N] handle.
func IsAmountHandle(handle string) bool {
	return AmountHandleFullRe.MatchString(handle)
}

// ContainsHandleLike reports whether text contains any handle-shaped token or system marker.
func ContainsHandleLike(text string) bool {
	return ModelHandleRe.MatchString(text) || SystemMarkerRe.MatchString(text)
}
