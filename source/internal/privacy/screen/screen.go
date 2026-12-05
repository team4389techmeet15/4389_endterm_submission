// Package screen implements Layer 2A privacy screening, handle defusal,
// zero-network 64-hex private-key protection, hosted balance rounding, and
// pure-Go heuristic prompt-injection scanning on top of internal/privacy/secret
// and internal/privacy/vault.
package screen

import (
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"accesslayer/internal/core"
	"accesslayer/internal/privacy/secret"
	"accesslayer/internal/privacy/vault"
)

const (
	// RedactedSecretMarker replaces secret-like material in external or model text.
	RedactedSecretMarker = "[REDACTED_SECRET]"
	// RedactedShortAddrMarker replaces shortened Ethereum addresses (for example 0xf058...641d).
	RedactedShortAddrMarker = "[REDACTED_SHORT_ADDR]"

	// Internal Private-Use-Area shield delimiters stripped from untrusted inputs before use.
	shieldOpen  = '\uE000'
	shieldClose = '\uE001'
)

var (
	// ErrNilVault is returned when a screening call is made without a Vault.
	ErrNilVault = errors.New("screen: vault is required")
	// ErrInvalidText is returned when input fails UTF-8, size, or control-character checks.
	ErrInvalidText = errors.New("screen: invalid text")
	// ErrSecretBlocked is returned whenever user input contains a secret, possible phrase,
	// or unknown 64-hex value (zero-network possible private key policy).
	ErrSecretBlocked = errors.New("screen: blocked secret or possible private key")
	// ErrInvalidTxHash is returned by ParseUserDeclaredTxHash on malformed or non-64-hex input.
	ErrInvalidTxHash = errors.New("screen: invalid 64-hex transaction hash")
)

// SecretBlockedError wraps ErrSecretBlocked with a safe, non-echoing category and user message.
type SecretBlockedError struct {
	Category    string
	UserMessage string
}

func (e *SecretBlockedError) Error() string {
	return fmt.Sprintf("%s (%s)", ErrSecretBlocked.Error(), e.Category)
}

func (e *SecretBlockedError) Unwrap() error {
	return ErrSecretBlocked
}

// UserOptions configures ScreenUserInput.
type UserOptions struct {
	TurnSeq int
	NowMs   int64
	// KnownLocalTx checks with zero network calls whether a canonical lowercase 0x+64-hex
	// string matches a locally persisted transaction receipt. Nil treats all 64-hex as unknown.
	KnownLocalTx func(canonicalTxHash string) (bool, error)
	// KnownAddress optionally supplements vault.KnownAddresses() for private-key derivation checks.
	KnownAddress func(core.Address) bool
	// ContactByAddress optionally maps a user-typed 0x address to a saved contact in global_entities,
	// so Stage 1 emits [CONTACT_N] directly instead of [ADDR_N] when the address is saved.
	ContactByAddress func(core.Address) (SavedLabel, bool)
	// ExcludedAddresses supplements vault.IsRegistryContract() so token contracts stay out of the vault.
	ExcludedAddresses []core.Address
	// ExtraSecrets lists configured credential literals (such as the model API key). User
	// text containing one is blocked: see ContainsExtraSecret.
	ExtraSecrets []string
	// PastedAddress optionally reports whether an address came from text the user pasted,
	// not typed, and is not the saved address of a contact the user's own words name. Such an
	// address is masked as an external address ([EXT_ADDR_N], OriginWeb) that no draft may
	// pay (DA-135). The user's own wallet stays [MY_WALLET].
	PastedAddress func(core.Address) bool
	// PastedURL optionally reports whether a URL came only from text the user pasted, not
	// typed. Such a URL is masked as an external URL ([EXT_URL_N], OriginWeb) so it goes
	// through the untrusted link rules (DA-135, DA-136).
	PastedURL func(string) bool
}

// UserResult is the screened output for a user turn.
type UserResult struct {
	Text           string
	TrustedHandles []vault.TrustedRef
	RedactedShorts int
	// Aliases lists the alias handles, such as [PERSON_N], that the detector pass used.
	Aliases []string
	// Spans locates every handle and marker of Text in the raw input.
	Spans []ScreenedSpan
	// AmbiguousLabels are the mentions that the saved-label pass left unmasked because they
	// do not name one saved contact. They stay in Go.
	AmbiguousLabels []LabelAmbiguity
	// RememberedAmount is the [AMT_N] handle of the bare amount that took a remembered asset
	// (DA-125, Proposed), and RememberedAsset that asset, or both "" when there is none. The
	// pair holds for this turn only: the vault records the amount with no asset.
	RememberedAmount, RememberedAsset string
	// toRaw maps each byte offset of Text, and its end, to an offset in the raw input.
	toRaw []int
}

// ExternalOptions configures ScreenExternalText.
type ExternalOptions struct {
	TurnSeq           int
	NowMs             int64
	Origin            vault.SourceOrigin
	KnownAddress      func(core.Address) bool
	ExcludedAddresses []core.Address
	// ExtraSecrets lists configured credential literals (such as API keys) to scrub if echoed.
	ExtraSecrets []string
	// KnownTx reports whether a canonical lowercase 0x+64-hex value came from a typed
	// transaction field of a trusted local source, such as a chain read. Only such a value
	// becomes [EXT_TX_N]; every other 64-hex value is cut as a possible secret. Nil trusts none.
	KnownTx func(canonicalTxHash string) (bool, error)
	// PreserveScreenedTokens shields already-screened external/alias vault handles registered
	// in v (never trusted handles such as [MY_WALLET], [CONTACT_N], [ADDR_N], or [NAME_N])
	// and exact redaction markers across re-screening of stored pages and chunk seams.
	PreserveScreenedTokens bool
}

// ExternalResult is the screened output for untrusted external text (web, search, attachment, chain).
type ExternalResult struct {
	Text              string
	ExternalHandles   []vault.ExternalRef
	RedactedSecrets   int
	RedactedShorts    int
	InjectionFindings []InjectionFinding
	// Aliases lists the alias handles that the detector pass used.
	Aliases []string
}

// ModelOutputOptions configures ScreenModelOutput.
type ModelOutputOptions struct {
	TurnSeq           int
	NowMs             int64
	KnownAddress      func(core.Address) bool
	ExcludedAddresses []core.Address
	ExtraSecrets      []string
	// KnownName reports whether a [NAME_N] handle names an ENS name of this conversation.
	// Without it, every name handle is unknown.
	KnownName func(handle string) bool
	// SiteState reports, for a site the reply names, whether it is unverified (named in
	// outside text, not by the user, not trusted) or flagged by phishing lists. The reply
	// then carries UnverifiedSiteNote or FlaggedSiteNote after it. Nil adds no note.
	SiteState func(host string) (unverified, flagged bool)
}

// ModelOutputResult is the validated and sanitized output for model-generated text.
type ModelOutputResult struct {
	Text            string
	KnownHandles    []string
	UnknownHandles  []string
	ExternalHandles []vault.ExternalRef
	RedactedSecrets int
	RedactedShorts  int
}

var (
	// doubleBracketInner matches innermost [[...]] pairs for iterative defusal.
	doubleBracketInner = regexp.MustCompile(`\[\[([^\[\]]*)\]\]`)
	// zkAddrRe matches Railgun 0zk address candidates (DA-52); each is validated with
	// core.ParseZkAddress before it becomes a handle.
	zkAddrRe = regexp.MustCompile(`\b0zk1[qpzry9x8gf2tvdw0s3jn54khce6mua7l]{90,123}\b`)
	// urlRe matches http:// or https:// URLs.
	urlRe = regexp.MustCompile(`(?i)\bhttps?://[^\s<>"'` + "`" + `]+`)
	// shortenedAddrRe matches shortened Ethereum addresses shown in wallet chips (DT-37),
	// such as 0xf058…641d or 0xf058...641d.
	shortenedAddrRe = regexp.MustCompile(`(?i)\b0x[0-9a-f]{3,12}(?:\x{2026}|\.{2,3}|[\x{00b7}\x{2022}]{2,3})[0-9a-f]{3,12}\b`)
	// preservedScreenedTokenRe matches exact ASCII external/alias handles and redaction
	// markers that PreserveScreenedTokens may shield across re-screening.
	preservedScreenedTokenRe = regexp.MustCompile(`\[(?:EXT_(?:ZK_ADDR|ADDR|TX|URL)_[1-9][0-9]*|(?:AMT|PERSON|EMAIL|PHONE|STREET|ACCOUNT|ORDER)_[1-9][0-9]*|REDACTED_SECRET|REDACTED_SHORT_ADDR|REDACTED_AMOUNT)\]`)
)

// ParseUserDeclaredTxHash validates a transaction hash entered in a dedicated
// "Look up transaction" UI field where the user explicitly declares the input is a tx hash.
// It accepts strictly 64 ASCII hex characters (with optional 0x/0X prefix) and never accepts
// seed phrases, PEM keys, API keys, or obfuscated text.
func ParseUserDeclaredTxHash(raw string) (string, error) {
	return ParseUserDeclaredTxHashWithKnown(raw, nil)
}

// ParseUserDeclaredTxHashWithKnown behaves like ParseUserDeclaredTxHash and additionally
// refuses any 64-hex value whose derived ECDSA address matches knownAddr.
func ParseUserDeclaredTxHashWithKnown(raw string, knownAddr func(core.Address) bool) (string, error) {
	if !utf8.ValidString(raw) {
		return "", ErrInvalidTxHash
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", ErrInvalidTxHash
	}
	for _, r := range trimmed {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Mn, r) || r >= utf8.RuneSelf {
			return "", ErrInvalidTxHash
		}
	}
	digits := trimmed
	if strings.HasPrefix(digits, "0x") || strings.HasPrefix(digits, "0X") {
		digits = digits[2:]
	}
	if len(digits) != 64 {
		return "", ErrInvalidTxHash
	}
	allZero := true
	for i := 0; i < len(digits); i++ {
		c := digits[i]
		if !isASCIIHex(c) {
			return "", ErrInvalidTxHash
		}
		if c != '0' {
			allZero = false
		}
	}
	if allZero {
		return "", ErrInvalidTxHash
	}
	canonical := "0x" + strings.ToLower(digits)
	if knownAddr != nil {
		if rawBytes, err := hex.DecodeString(strings.ToLower(digits)); err == nil {
			if key, err := crypto.ToECDSA(rawBytes); err == nil {
				derived := core.Address(crypto.PubkeyToAddress(key.PublicKey))
				if knownAddr(derived) {
					return "", &SecretBlockedError{
						Category:    string(secret.PrivateKey),
						UserMessage: "Blocked: this 64-hex value is the private key for a known wallet or contact address.",
					}
				}
			}
		}
	}
	return canonical, nil
}

// DefuseHandles neutralizes handle-like bracket text ([ADDR_1], [EXT_ADDR_2],
// [MY_WALLET], [[...]], system redaction markers, and the reserved markers of
// vault.ReservedMarkerPattern) so user or external input cannot forge handles before
// screening issues real ones, nor a marker that only Go writes.
func DefuseHandles(text string) string {
	cur := text
	for range 8 {
		next := cur
		// Convert innermost [[...]] pairs to (...), then break any ASCII, fullwidth, or
		// Cf/Mn-bridged stray [[ or ]].
		for doubleBracketInner.MatchString(next) {
			next = doubleBracketInner.ReplaceAllString(next, "($1)")
		}
		next = defuseDoubleBracketsOnce(next)

		// Convert handle-like [TOKEN] and reserved markers (including homoglyph-obfuscated
		// variants) to (TOKEN).
		next = defuseHandleBracketsOnce(next, vault.DefuseHandleLikeRe)
		next = defuseHandleBracketsOnce(next, vault.ReservedMarkerRe)
		next = defuseHandleBracketsOnce(next, vault.ContextMarkerRe)
		if next == cur {
			break
		}
		cur = next
	}
	return cur
}

var doubleBracketPairRe = regexp.MustCompile(`\[\[|\]\]`)

// defuseDoubleBracketsOnce neutralizes ASCII, fullwidth, and Cf/Mn-bridged double
// brackets ("[[", "]]", "［［", "[\u200b[") by replacing bracket runes in each matched
// span with parentheses.
func defuseDoubleBracketsOnce(text string) string {
	view := newBracketView(text)
	matches := doubleBracketPairRe.FindAllStringIndex(view.det, -1)
	if len(matches) == 0 {
		return text
	}
	repl := strings.NewReplacer("[", "(", "]", ")", "\uff3b", "(", "\uff3d", ")")
	var b strings.Builder
	b.Grow(len(text))
	pos := 0
	for _, m := range matches {
		cs, ce := view.cleanSpan(m[0], m[1])
		if cs < pos || ce <= cs {
			continue
		}
		b.WriteString(text[pos:cs])
		b.WriteString(repl.Replace(text[cs:ce]))
		pos = ce
	}
	b.WriteString(text[pos:])
	return b.String()
}

// DefuseReservedMarkers neutralizes double-bracket syntax and reserved system/context
// frame markers ([DATA], [/DATA], [EVENT], [/EVENT], [Environment],
// [Conversation context...], [End of conversation context]) without altering valid vault
// handles such as [ADDR_1] or [NAME_1].
func DefuseReservedMarkers(text string) string {
	cur := text
	for range 8 {
		next := cur
		for doubleBracketInner.MatchString(next) {
			next = doubleBracketInner.ReplaceAllString(next, "($1)")
		}
		next = defuseDoubleBracketsOnce(next)
		next = defuseHandleBracketsOnce(next, vault.ReservedMarkerRe)
		next = defuseHandleBracketsOnce(next, vault.ContextMarkerRe)
		if next == cur {
			break
		}
		cur = next
	}
	return cur
}

// HasReservedMarker reports whether text contains a double-bracket token or a reserved
// system/context frame marker (including homoglyph or spaced variants).
func HasReservedMarker(text string) bool {
	view := newBracketView(text)
	if strings.Contains(view.det, "[[") || strings.Contains(view.det, "]]") {
		return true
	}
	return vault.ReservedMarkerRe.MatchString(view.det) || vault.ContextMarkerRe.MatchString(view.det)
}

// DefuseNameHandles neutralizes pasted name handles before ingress issues its own.
func DefuseNameHandles(text string) string {
	return defuseHandleBracketsOnce(text, vault.DefuseNameRe)
}

func defuseHandleBracketsOnce(text string, re *regexp.Regexp) string {
	view := newBracketView(text)
	matches := re.FindAllStringIndex(view.det, -1)
	if len(matches) == 0 {
		return text
	}
	var b strings.Builder
	b.Grow(len(text))
	pos := 0
	for _, m := range matches {
		cs, ce := view.cleanSpan(m[0], m[1])
		if cs < pos || ce <= cs {
			continue
		}
		b.WriteString(text[pos:cs])
		tok := text[cs:ce]
		if strings.HasPrefix(tok, "[") && strings.HasSuffix(tok, "]") {
			b.WriteByte('(')
			b.WriteString(tok[1 : len(tok)-1])
			b.WriteByte(')')
		} else {
			// Fallback for fullwidth brackets or combining marks trailing the closing bracket.
			replaced := strings.NewReplacer("[", "(", "]", ")", "\uff3b", "(", "\uff3d", ")").Replace(tok)
			b.WriteString(replaced)
		}
		pos = ce
	}
	b.WriteString(text[pos:])
	return b.String()
}

// ScreenUserInput inspects raw user text before persistence, logging, or model egress:
//   - Hard-blocks all real secrets (secret.Find, secret.Hold) with ErrSecretBlocked.
//   - Applies the zero-network 64-hex policy: allows a clean 64-hex value ONLY when
//     opts.KnownLocalTx confirms it locally; otherwise hard-blocks as a possible private key.
//   - Defuses incoming handle-like bracket text before issuing real handles.
//   - Replaces URLs with [URL_N], known tx hashes with [TX_N], non-registry 20-byte addresses
//     with [ADDR_N] (or [MY_WALLET]), and shortened addresses with [REDACTED_SHORT_ADDR].
//   - Keeps assets and user-typed amounts plain.
//
// On any error, the vault is rolled back to its pre-call snapshot.
func ScreenUserInput(v *vault.Vault, text string, opts UserOptions) (UserResult, error) {
	if v == nil {
		return UserResult{}, ErrNilVault
	}
	clean, cleanMap, err := sanitizeTextMap(text, MaxUserTextBytes, true)
	if err != nil {
		return UserResult{}, err
	}

	knownAddr := buildKnownAddrFn(v, opts.KnownAddress)

	// 1. Hard-block configured credentials, all real secrets and possible seed phrase
	// fragments on both raw and sanitized text.
	if ContainsExtraSecret(text, opts.ExtraSecrets) || ContainsExtraSecret(clean, opts.ExtraSecrets) {
		return UserResult{}, blockedForKind(secret.APIKey)
	}
	rawFindings := secret.Find(text, knownAddr)
	if blockErr := firstNonUnclearBlock(rawFindings); blockErr != nil {
		return UserResult{}, blockErr
	}
	if secret.Hold(text) {
		return UserResult{}, blockedForKind(secret.PossiblePhrase)
	}
	cleanFindings := secret.Find(clean, knownAddr)
	if blockErr := firstNonUnclearBlock(cleanFindings); blockErr != nil {
		return UserResult{}, blockErr
	}
	if secret.Hold(clean) {
		return UserResult{}, blockedForKind(secret.PossiblePhrase)
	}
	if len(splitDigests(clean)) > 0 {
		return UserResult{}, blockedForKind(secret.UnclearHex)
	}
	if escaped := escapeView(clean); escaped != clean {
		if blockErr := firstNonUnclearBlock(secret.Find(escaped, knownAddr)); blockErr != nil {
			return UserResult{}, blockErr
		}
		if secret.Hold(escaped) {
			return UserResult{}, blockedForKind(secret.PossiblePhrase)
		}
	}

	// 2. Zero-network 64-hex policy: every 64-hex value (and any UnclearHex finding) MUST be a
	// clean, unaltered, locally known receipt hash; otherwise hard-block with zero RPC calls.
	allowedTxHashes, err := enforceZeroNetwork64Hex(text, clean, rawFindings, cleanFindings, knownAddr, opts.KnownLocalTx)
	if err != nil {
		return UserResult{}, err
	}

	// Snapshot vault so any unexpected error below rolls back cleanly.
	snap := v.Snapshot()

	// 3. Defuse handle-like bracket text BEFORE issuing genuine vault handles.
	defused := DefuseHandles(clean)
	defuseMap, err := bracketMap(clean, defused)
	if err != nil {
		return UserResult{}, err
	}

	// 4. Collect non-overlapping masking spans: URLs -> known 64-hex tx -> 20-byte addresses -> shortened addresses.
	excluded := buildExcludedChecker(v, opts.ExcludedAddresses)
	res, err := maskUserSpans(v, defused, allowedTxHashes, excluded, opts.ContactByAddress, opts.PastedAddress, opts.PastedURL, opts.TurnSeq, opts.NowMs)
	if err != nil {
		_ = v.Restore(snap)
		return UserResult{}, err
	}
	res.toRaw = composeMaps(cleanMap, defuseMap, res.toRaw)
	res.Spans = Spans(v, res.Text, res.toRaw)
	return res, nil
}

// ScreenExternalText screens untrusted external text (fetched web pages, search results,
// attachments, chain metadata):
//   - Runs pure-Go advisory prompt-injection heuristics.
//   - Scrubs configured credentials and real secrets to [REDACTED_SECRET].
//   - Defuses handle-like bracket text before issuing isolated ExternalRef handles.
//   - Masks URLs -> [EXT_URL_N], 64-hex hashes -> [EXT_TX_N], non-registry addresses -> [EXT_ADDR_N],
//     and shortened addresses -> [REDACTED_SHORT_ADDR].
func ScreenExternalText(v *vault.Vault, text string, opts ExternalOptions) (ExternalResult, error) {
	if v == nil {
		return ExternalResult{}, ErrNilVault
	}
	clean, err := sanitizeText(text, MaxExternalTextBytes, false)
	if err != nil {
		return ExternalResult{}, err
	}
	clean = stripShieldRunes(clean)

	findings := ScanInjection(text, InjectionSourceExternal)
	knownAddr := buildKnownAddrFn(v, opts.KnownAddress)
	snap := v.Snapshot()

	shields := newShieldTable()
	cur, secretCuts := scrubExtraSecrets(clean, opts.ExtraSecrets, shields)

	// Scrub secrets, phrase fragments and every 64-hex value without typed provenance.
	var findCuts int
	cur, findCuts = scrubUntrustedCredentials(cur, secret.Redact, knownAddr, opts.KnownTx, shields)
	secretCuts += findCuts

	if opts.PreserveScreenedTokens {
		cur = shieldPreservedTokens(v, cur, shields)
	}

	// Defuse handle-like bracket text before issuing genuine external handles. External
	// text has no name handles of its own, so a [NAME_N] there is forged.
	cur = DefuseNameHandles(DefuseHandles(cur))

	excluded := buildExcludedChecker(v, opts.ExcludedAddresses)
	origin := opts.Origin
	if origin == "" {
		origin = vault.OriginWeb
	}
	masked, extHandles, shortCuts, err := maskExternalSpans(v, cur, excluded, origin, opts.TurnSeq, opts.NowMs)
	if err != nil {
		_ = v.Restore(snap)
		return ExternalResult{}, err
	}

	return ExternalResult{
		Text:              shields.restore(masked),
		ExternalHandles:   extHandles,
		RedactedSecrets:   secretCuts,
		RedactedShorts:    shortCuts,
		InjectionFindings: findings,
	}, nil
}

// ScreenModelOutput validates and sanitizes outgoing model-generated text:
//   - Defuses double-bracket syntax, system-reserved markers, and the reserved markers of
//     vault.ReservedMarkerPattern.
//   - Checks every handle-like token against the vault: known handles stay intact, while
//     unknown or invented handles (for example [ADDR_2] when only [EXT_ADDR_2] exists) are
//     visibly marked as [UNKNOWN_HANDLE: ...] and listed in UnknownHandles.
//   - Redacts any secret-like output or configured credential echoes to [REDACTED_SECRET].
//   - Masks any raw addresses, URLs, or tx hashes invented by the model as ExternalRef handles
//     and redacts shortened addresses to [REDACTED_SHORT_ADDR].
func ScreenModelOutput(v *vault.Vault, text string, opts ModelOutputOptions) (ModelOutputResult, error) {
	if v == nil {
		return ModelOutputResult{}, ErrNilVault
	}
	clean, err := sanitizeText(text, MaxExternalTextBytes, false)
	if err != nil {
		return ModelOutputResult{}, err
	}
	clean = stripShieldRunes(clean)

	knownAddr := buildKnownAddrFn(v, opts.KnownAddress)
	snap := v.Snapshot()
	shields := newShieldTable()

	// 1. Defuse double-bracket [[...]] syntax and system-reserved markers so model cannot forge them.
	cur := clean
	for doubleBracketInner.MatchString(cur) {
		cur = doubleBracketInner.ReplaceAllString(cur, "($1)")
	}
	cur = strings.ReplaceAll(cur, "[[", "((")
	cur = strings.ReplaceAll(cur, "]]", "))")
	cur = defuseHandleBracketsOnce(cur, vault.SystemMarkerRe)
	cur = defuseHandleBracketsOnce(cur, vault.ReservedMarkerRe)
	cur = defuseHandleBracketsOnce(cur, vault.ContextMarkerRe)

	// 2. Validate every handle-like bracket token against the vault and shield it from later passes.
	cur, knownHandles, unknownHandles := validateAndShieldModelHandles(v, cur, shields, opts.KnownName)

	// 3. Scrub configured credential echoes and all detected secrets (including UnclearHex).
	// A short run of phrase words in a reply is prose, so the reply rule cuts only a full
	// phrase or the dense window of a split one (spec 10.4).
	cur, secretCuts := scrubExtraSecrets(cur, opts.ExtraSecrets, shields)
	var findCuts int
	cur, findCuts = scrubUntrustedCredentials(cur, secret.RedactReply, knownAddr, nil, shields)
	secretCuts += findCuts

	// 4. Mask any remaining raw URLs, tx hashes, addresses, and shortened addresses as external.
	excluded := buildExcludedChecker(v, opts.ExcludedAddresses)
	masked, extHandles, shortCuts, err := maskExternalSpans(v, cur, excluded, vault.OriginWeb, opts.TurnSeq, opts.NowMs)
	if err != nil {
		_ = v.Restore(snap)
		return ModelOutputResult{}, err
	}

	return ModelOutputResult{
		// 5. Note every site the reply names that outside text named and nothing verified.
		Text:            annotateSites(shields.restore(masked), opts.SiteState),
		KnownHandles:    knownHandles,
		UnknownHandles:  unknownHandles,
		ExternalHandles: extHandles,
		RedactedSecrets: secretCuts,
		RedactedShorts:  shortCuts,
	}, nil
}

func validateAndShieldModelHandles(v *vault.Vault, text string, shields *shieldTable, knownName func(string) bool) (string, []string, []string) {
	view := newBracketView(text)
	matches := vault.ModelHandleRe.FindAllStringIndex(view.det, -1)
	if len(matches) == 0 {
		return text, nil, nil
	}

	var b strings.Builder
	b.Grow(len(text))
	var knownList, unknownList []string
	seenKnown := make(map[string]bool)
	seenUnknown := make(map[string]bool)
	pos := 0

	for _, m := range matches {
		cs, ce := view.cleanSpan(m[0], m[1])
		if cs < pos || ce <= cs {
			continue
		}
		b.WriteString(text[pos:cs])

		rawTok := text[cs:ce]
		detTok := view.det[m[0]:m[1]]
		altered := view.spanAltered(m[0], m[1])
		inner := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(detTok, "["), "]"))
		canonical := "[" + strings.ToUpper(inner) + "]"

		isName := vault.NameHandleFullRe.MatchString(rawTok)
		if !altered && rawTok == canonical && (v.HasHandle(rawTok) || (isName && knownName != nil && knownName(rawTok))) {
			if !seenKnown[rawTok] {
				seenKnown[rawTok] = true
				knownList = append(knownList, rawTok)
			}
			b.WriteString(shields.add(rawTok))
		} else if !altered && placeholderHandleRe.MatchString(rawTok) {
			// The model copied a tool description's [KIND_N] pattern: no value stands behind it.
			b.WriteString(placeholderWords(inner))
		} else {
			reported := "[" + inner + "]"
			if !seenUnknown[reported] {
				seenUnknown[reported] = true
				unknownList = append(unknownList, reported)
			}
			b.WriteString(shields.add("[UNKNOWN_HANDLE: " + inner + "]"))
		}
		pos = ce
	}
	b.WriteString(text[pos:])
	return b.String(), knownList, unknownList
}

type hex64Match struct {
	detStart   int
	detEnd     int
	canonical  string
	prefixed   bool
	neverAllow bool // true for 63-hex keys or suffixed 0x<63|64-hex>z runs that can never be a valid 64-hex tx hash
}

func findHex64Matches(det string) []hex64Match {
	var out []hex64Match
	for i := 0; i < len(det); {
		if !isASCIIHex(det[i]) {
			i++
			continue
		}
		j := i
		for j < len(det) && isASCIIHex(det[j]) {
			j++
		}
		start := i
		digits := det[i:j]
		prefixed := false
		if i >= 2 && (det[i-1] == 'x' || det[i-1] == 'X') && det[i-2] == '0' {
			start = i - 2
			prefixed = true
		}

		// Catch both 64-hex hashes/keys and 63-hex secp256k1 keys (which are valid private keys
		// with a leading zero byte omitted). Also catch 0x-prefixed 63/64-hex runs followed by a
		// non-hex suffix (e.g. /tx/0x<64-hex>z) as non-allowable so suffixing cannot bypass checks.
		if len(digits) == 64 || len(digits) == 63 {
			if prefixed || containsASCIIHexLetter(digits) {
				adjBefore := hasLeadingAlphaNum(det, start)
				adjAfter := hasTrailingAlphaNum(det, j)
				if !adjBefore && (!adjAfter || prefixed) {
					canonDigits := digits
					if len(canonDigits) == 63 {
						canonDigits = "0" + canonDigits
					}
					neverAllow := len(digits) != 64 || adjAfter
					out = append(out, hex64Match{
						detStart:   start,
						detEnd:     j,
						canonical:  "0x" + strings.ToLower(canonDigits),
						prefixed:   prefixed,
						neverAllow: neverAllow,
					})
				}
			}
		}
		i = j
	}
	return out
}

func enforceZeroNetwork64Hex(
	rawText string,
	clean string,
	rawFindings []secret.Finding,
	cleanFindings []secret.Finding,
	knownAddr secret.Known,
	knownLocalTx func(string) (bool, error),
) (map[string]bool, error) {
	rawFolded := foldForRawCheck(rawText)
	rawView := newDetView(rawFolded)
	matches := findHex64Matches(rawView.det)
	allowed := make(map[string]bool)

	for _, m := range matches {
		// Never allow a 63/64-hex value that derives to a known wallet/contact address.
		if knownAddr != nil {
			if rawBytes, err := hex.DecodeString(strings.TrimPrefix(m.canonical, "0x")); err == nil {
				if key, err := crypto.ToECDSA(rawBytes); err == nil {
					if knownAddr(crypto.PubkeyToAddress(key.PublicKey)) {
						return nil, blockedForKind(secret.PrivateKey)
					}
				}
			}
		}
		// 63-hex keys, suffixed runs (/tx/0x<64-hex>z), and invisibly-obfuscated runs always hard-block.
		if m.neverAllow || rawView.spanAltered(m.detStart, m.detEnd) {
			return nil, blockedForKind(secret.UnclearHex)
		}
		if knownLocalTx == nil {
			return nil, blockedForKind(secret.UnclearHex)
		}
		ok, err := knownLocalTx(m.canonical)
		if err != nil {
			return nil, fmt.Errorf("screen: local receipt lookup failed: %w", err)
		}
		if !ok {
			return nil, blockedForKind(secret.UnclearHex)
		}
		allowed[m.canonical] = true
	}

	// Verify every 63/64-hex in clean is in allowed (guards against any clean-only formation).
	cleanView := newDetView(clean)
	for _, m := range findHex64Matches(cleanView.det) {
		if m.neverAllow || cleanView.spanAltered(m.detStart, m.detEnd) || !allowed[m.canonical] {
			return nil, blockedForKind(secret.UnclearHex)
		}
	}

	// Verify every UnclearHex finding from secret.Find (which also catches split, 63-hex,
	// and invisibly-bridged keys in rawText) corresponds to an explicitly clean allowed tx hash.
	for _, f := range rawFindings {
		if f.Kind != secret.UnclearHex {
			continue
		}
		if !spanMatchesAllowedCleanTx(rawFolded, f.Start, f.End, allowed) {
			return nil, blockedForKind(secret.UnclearHex)
		}
	}
	for _, f := range cleanFindings {
		if f.Kind != secret.UnclearHex {
			continue
		}
		if !spanMatchesAllowedCleanTx(clean, f.Start, f.End, allowed) {
			return nil, blockedForKind(secret.UnclearHex)
		}
	}

	return allowed, nil
}

func foldForRawCheck(text string) string {
	return strings.Map(foldFullwidthAndMath, text)
}

func spanMatchesAllowedCleanTx(text string, start, end int, allowed map[string]bool) bool {
	if start < 0 || end > len(text) || start >= end {
		return false
	}
	sub := text[start:end]
	if strings.HasPrefix(sub, "0x") || strings.HasPrefix(sub, "0X") {
		sub = sub[2:]
	}
	if len(sub) != 64 {
		return false
	}
	for i := 0; i < len(sub); i++ {
		if !isASCIIHex(sub[i]) {
			return false
		}
	}
	return allowed["0x"+strings.ToLower(sub)]
}

type replacementSpan struct {
	start       int
	end         int
	replacement string
}

type spanCollector struct {
	text  string
	taken []bool
	spans []replacementSpan
}

func newSpanCollector(text string) *spanCollector {
	return &spanCollector{
		text:  text,
		taken: make([]bool, len(text)),
	}
}

func (c *spanCollector) isFree(start, end int) bool {
	if start < 0 || end > len(c.text) || start >= end {
		return false
	}
	for i := start; i < end; i++ {
		if c.taken[i] {
			return false
		}
	}
	return true
}

// applyMap is apply that also returns, for every byte offset of the output and its end, the
// offset in the collector's text. Bytes of a replacement map to the start of what it replaced.
func (c *spanCollector) applyMap() (string, []int) {
	out := c.apply()
	return out, replacementMap(len(c.text), len(out), c.spans)
}

func (c *spanCollector) apply() string {
	if len(c.spans) == 0 {
		return c.text
	}
	sort.Slice(c.spans, func(i, j int) bool {
		return c.spans[i].start < c.spans[j].start
	})
	var b strings.Builder
	b.Grow(len(c.text))
	pos := 0
	for _, s := range c.spans {
		b.WriteString(c.text[pos:s.start])
		b.WriteString(s.replacement)
		pos = s.end
	}
	b.WriteString(c.text[pos:])
	return b.String()
}

type pendingKind uint8

const (
	pendingURL pendingKind = iota + 1
	pendingTx
	pendingAddr
	pendingShort
	pendingZk
)

type pendingSpan struct {
	start int
	end   int
	kind  pendingKind
	text  string
	addr  core.Address
	zk    core.ZkAddress
}

func maskUserSpans(
	v *vault.Vault,
	text string,
	allowedTxHashes map[string]bool,
	excluded excludedChecker,
	contactByAddr func(core.Address) (SavedLabel, bool),
	pastedAddr func(core.Address) bool,
	pastedURL func(string) bool,
	turnSeq int,
	nowMs int64,
) (UserResult, error) {
	col := newSpanCollector(text)
	view := newDetView(text)

	var pending []pendingSpan
	reserve := func(start, end int, p pendingSpan) {
		for i := start; i < end; i++ {
			col.taken[i] = true
		}
		p.start = start
		p.end = end
		pending = append(pending, p)
	}

	// 1. Reserve non-overlapping spans by precedence: URLs -> known 64-hex tx -> 20-byte addresses -> shortened addresses.
	for _, m := range urlRe.FindAllStringIndex(text, -1) {
		trimmed := trimURLSuffix(text[m[0]:m[1]])
		end := m[0] + len(trimmed)
		if !col.isFree(m[0], end) {
			continue
		}
		reserve(m[0], end, pendingSpan{kind: pendingURL, text: trimmed})
	}

	for _, m := range findHex64Matches(view.det) {
		if !allowedTxHashes[m.canonical] {
			continue
		}
		cs, ce := view.cleanSpan(m.detStart, m.detEnd)
		if !col.isFree(cs, ce) {
			continue
		}
		reserve(cs, ce, pendingSpan{kind: pendingTx, text: m.canonical})
	}

	for _, m := range zkAddrRe.FindAllStringIndex(text, -1) {
		zk, err := core.ParseZkAddress(text[m[0]:m[1]])
		if err != nil || !col.isFree(m[0], m[1]) {
			continue
		}
		reserve(m[0], m[1], pendingSpan{kind: pendingZk, zk: zk})
	}

	for _, f := range secret.FindAddresses(text) {
		if !col.isFree(f.Start, f.End) {
			continue
		}
		addr, ok := extractAddressFromSpan(text[f.Start:f.End])
		if !ok {
			continue
		}
		if err := userAddressChecksum(text[f.Start:f.End]); err != nil {
			return UserResult{}, err
		}
		if excluded.isExcluded(addr) {
			continue
		}
		reserve(f.Start, f.End, pendingSpan{kind: pendingAddr, addr: addr})
	}

	for _, m := range shortenedAddrRe.FindAllStringIndex(view.det, -1) {
		cs, ce := view.cleanSpan(m[0], m[1])
		if !col.isFree(cs, ce) {
			continue
		}
		reserve(cs, ce, pendingSpan{kind: pendingShort})
	}

	// 2. Register vault handles in natural left-to-right text order.
	sort.Slice(pending, func(i, j int) bool { return pending[i].start < pending[j].start })

	var handles []vault.TrustedRef
	seenHandles := make(map[string]bool)
	addHandle := func(ref vault.TrustedRef) {
		if !seenHandles[ref.Handle()] {
			seenHandles[ref.Handle()] = true
			handles = append(handles, ref)
		}
	}

	shortCuts := 0
	for _, p := range pending {
		switch p.kind {
		case pendingURL:
			if pastedURL != nil && pastedURL(p.text) {
				ext, err := v.RegisterExternalURLWithOrigin(p.text, vault.OriginWeb, turnSeq, nowMs)
				if err != nil {
					return UserResult{}, err
				}
				col.spans = append(col.spans, replacementSpan{start: p.start, end: p.end, replacement: ext.Handle()})
				continue
			}
			ref, err := v.RegisterTrustedURL(p.text, turnSeq, nowMs)
			if err != nil {
				return UserResult{}, err
			}
			col.spans = append(col.spans, replacementSpan{start: p.start, end: p.end, replacement: ref.Handle()})
			addHandle(ref)
		case pendingTx:
			ref, err := v.RegisterTrustedTx(p.text, turnSeq, nowMs)
			if err != nil {
				return UserResult{}, err
			}
			col.spans = append(col.spans, replacementSpan{start: p.start, end: p.end, replacement: ref.Handle()})
			addHandle(ref)
		case pendingAddr:
			var ref vault.TrustedRef
			var err error
			if wAddr, hasWallet := v.WalletAddress(); (!hasWallet || wAddr != p.addr) && pastedAddr != nil && pastedAddr(p.addr) {
				ext, err := v.RegisterExternalAddressWithOrigin(p.addr, vault.OriginWeb, turnSeq, nowMs)
				if err != nil {
					return UserResult{}, err
				}
				col.spans = append(col.spans, replacementSpan{start: p.start, end: p.end, replacement: ext.Handle()})
				continue
			}
			if wAddr, hasWallet := v.WalletAddress(); hasWallet && wAddr == p.addr {
				ref, err = v.RegisterTrustedAddress(p.addr, turnSeq, nowMs)
			} else if contactByAddr != nil {
				if c, ok := contactByAddr(p.addr); ok {
					ref, err = v.RegisterContactEntity(p.addr, c.ID, c.EntityID, c.Label, vault.OriginContactBook, turnSeq, nowMs)
				} else {
					ref, err = v.RegisterTrustedAddress(p.addr, turnSeq, nowMs)
				}
			} else {
				ref, err = v.RegisterTrustedAddress(p.addr, turnSeq, nowMs)
			}
			if err != nil {
				return UserResult{}, err
			}
			col.spans = append(col.spans, replacementSpan{start: p.start, end: p.end, replacement: ref.Handle()})
			addHandle(ref)
		case pendingZk:
			ref, err := v.RegisterTrustedZkAddress(p.zk, turnSeq, nowMs)
			if err != nil {
				return UserResult{}, err
			}
			col.spans = append(col.spans, replacementSpan{start: p.start, end: p.end, replacement: ref.Handle()})
			addHandle(ref)
		case pendingShort:
			col.spans = append(col.spans, replacementSpan{start: p.start, end: p.end, replacement: RedactedShortAddrMarker})
			shortCuts++
		}
	}

	out, toInput := col.applyMap()
	return UserResult{
		Text:           out,
		TrustedHandles: handles,
		RedactedShorts: shortCuts,
		toRaw:          toInput,
	}, nil
}

func maskExternalSpans(
	v *vault.Vault,
	text string,
	excluded excludedChecker,
	origin vault.SourceOrigin,
	turnSeq int,
	nowMs int64,
) (string, []vault.ExternalRef, int, error) {
	col := newSpanCollector(text)
	view := newDetView(text)

	// Mark shield spans as taken so no masking rule can alter them.
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		if r == shieldOpen {
			end := i + size
			for end < len(text) {
				r2, s2 := utf8.DecodeRuneInString(text[end:])
				end += s2
				if r2 == shieldClose {
					break
				}
			}
			for k := i; k < end; k++ {
				col.taken[k] = true
			}
			i = end
			continue
		}
		i += size
	}

	var pending []pendingSpan
	reserve := func(start, end int, p pendingSpan) {
		for i := start; i < end; i++ {
			col.taken[i] = true
		}
		p.start = start
		p.end = end
		pending = append(pending, p)
	}

	// 1. Reserve non-overlapping spans by precedence: URLs -> 64-hex -> 20-byte addresses -> shortened addresses.
	for _, m := range urlRe.FindAllStringIndex(text, -1) {
		trimmed := trimURLSuffix(text[m[0]:m[1]])
		end := m[0] + len(trimmed)
		if !col.isFree(m[0], end) {
			continue
		}
		reserve(m[0], end, pendingSpan{kind: pendingURL, text: trimmed})
	}

	for _, m := range findHex64Matches(view.det) {
		cs, ce := view.cleanSpan(m.detStart, m.detEnd)
		if !col.isFree(cs, ce) {
			continue
		}
		reserve(cs, ce, pendingSpan{kind: pendingTx, text: m.canonical})
	}

	for _, m := range zkAddrRe.FindAllStringIndex(text, -1) {
		zk, err := core.ParseZkAddress(text[m[0]:m[1]])
		if err != nil || !col.isFree(m[0], m[1]) {
			continue
		}
		reserve(m[0], m[1], pendingSpan{kind: pendingZk, zk: zk})
	}

	for _, f := range secret.FindAddresses(text) {
		if !col.isFree(f.Start, f.End) {
			continue
		}
		addr, ok := extractAddressFromSpan(text[f.Start:f.End])
		if !ok {
			continue
		}
		if excluded.isExcluded(addr) {
			continue
		}
		reserve(f.Start, f.End, pendingSpan{kind: pendingAddr, addr: addr})
	}

	for _, m := range shortenedAddrRe.FindAllStringIndex(view.det, -1) {
		cs, ce := view.cleanSpan(m[0], m[1])
		if !col.isFree(cs, ce) {
			continue
		}
		reserve(cs, ce, pendingSpan{kind: pendingShort})
	}

	// 2. Register vault handles in natural left-to-right text order.
	sort.Slice(pending, func(i, j int) bool { return pending[i].start < pending[j].start })

	var handles []vault.ExternalRef
	seenHandles := make(map[string]bool)
	addHandle := func(ref vault.ExternalRef) {
		if !seenHandles[ref.Handle()] {
			seenHandles[ref.Handle()] = true
			handles = append(handles, ref)
		}
	}

	shortCuts := 0
	for _, p := range pending {
		switch p.kind {
		case pendingURL:
			ref, err := v.RegisterExternalURLWithOrigin(p.text, origin, turnSeq, nowMs)
			if err != nil {
				return "", nil, 0, err
			}
			col.spans = append(col.spans, replacementSpan{start: p.start, end: p.end, replacement: ref.Handle()})
			addHandle(ref)
		case pendingTx:
			ref, err := v.RegisterExternalTxWithOrigin(p.text, origin, turnSeq, nowMs)
			if err != nil {
				return "", nil, 0, err
			}
			col.spans = append(col.spans, replacementSpan{start: p.start, end: p.end, replacement: ref.Handle()})
			addHandle(ref)
		case pendingAddr:
			ref, err := v.RegisterExternalAddressWithOrigin(p.addr, origin, turnSeq, nowMs)
			if err != nil {
				return "", nil, 0, err
			}
			col.spans = append(col.spans, replacementSpan{start: p.start, end: p.end, replacement: ref.Handle()})
			addHandle(ref)
		case pendingZk:
			ref, err := v.RegisterExternalZkAddress(p.zk, turnSeq, nowMs)
			if err != nil {
				return "", nil, 0, err
			}
			col.spans = append(col.spans, replacementSpan{start: p.start, end: p.end, replacement: ref.Handle()})
			addHandle(ref)
		case pendingShort:
			col.spans = append(col.spans, replacementSpan{start: p.start, end: p.end, replacement: RedactedShortAddrMarker})
			shortCuts++
		}
	}

	return col.apply(), handles, shortCuts, nil
}

// minExtraSecretLen is the shortest configured credential that is matched; a shorter one
// would match ordinary words.
const minExtraSecretLen = 8

// ContainsSecret checks egress text for credentials, payment cards, and wallet secrets without changing it.
func ContainsSecret(text string) bool {
	return len(secret.Find(text, nil)) != 0 || secret.Hold(text) || secret.ContainsCardCredential(text)
}

// ContainsExtraSecret reports whether text contains any configured credential of at least
// minExtraSecretLen bytes, ignoring case.
func ContainsExtraSecret(text string, extra []string) bool {
	low := strings.ToLower(text)
	for _, sec := range extra {
		if len(sec) >= minExtraSecretLen && strings.Contains(low, strings.ToLower(sec)) {
			return true
		}
	}
	return false
}

func scrubExtraSecrets(text string, extra []string, shields *shieldTable) (string, int) {
	if len(extra) == 0 || text == "" {
		return text, 0
	}
	// Scrub longest secrets first so shorter substrings do not leave partial leaks.
	sorted := make([]string, 0, len(extra))
	for _, s := range extra {
		if len(s) >= minExtraSecretLen {
			sorted = append(sorted, s)
		}
	}
	sort.Slice(sorted, func(i, j int) bool { return len(sorted[i]) > len(sorted[j]) })

	cur := text
	cuts := 0
	for _, sec := range sorted {
		// Case-insensitive, as ContainsExtraSecret is, so an echo in other case is cut too (TOB-32).
		re := regexp.MustCompile("(?i)" + regexp.QuoteMeta(sec))
		cur = re.ReplaceAllStringFunc(cur, func(string) string {
			cuts++
			return shields.add(RedactedSecretMarker)
		})
	}
	return cur, cuts
}

// splitHexChunkRe matches one hex chunk of 8..56 digits (optionally 0x-prefixed) at a word boundary.
var splitHexChunkRe = regexp.MustCompile(`(?i)\b(0x)?([0-9a-f]{8,56})\b`)

// splitHexSepRe matches whitespace separators between chunks (escaped \n/\r/\t are expanded first).
var splitHexSepRe = regexp.MustCompile(`^\s+$`)

// splitDigests returns spans where two or more hex runs separated only by whitespace or escaped
// separators together hold exactly 64 hex digits (with at least one hex letter or leading 0x),
// catching 2-, 3-, 4-, and 8-chunk split private keys without matching dashed UUIDs or decimals (TOB-32).
func splitDigests(text string) [][2]int {
	// escapeView preserves exact byte offsets while turning \n, \r, \t into spaces so \b matches around them.
	base := escapeView(text)
	matches := splitHexChunkRe.FindAllStringSubmatchIndex(base, -1)
	if len(matches) < 2 {
		return nil
	}
	var out [][2]int
	for i := 0; i < len(matches); i++ {
		total := matches[i][5] - matches[i][4]
		hasHex := matches[i][2] >= 0 || strings.ContainsAny(base[matches[i][4]:matches[i][5]], "abcdefABCDEF")
		for j := i + 1; j < len(matches) && total < 64; j++ {
			// A new 0x prefix or non-whitespace separator ends the chain.
			if matches[j][2] >= 0 || !splitHexSepRe.MatchString(base[matches[j-1][1]:matches[j][0]]) {
				break
			}
			total += matches[j][5] - matches[j][4]
			if !hasHex {
				hasHex = strings.ContainsAny(base[matches[j][4]:matches[j][5]], "abcdefABCDEF")
			}
			if total == 64 && hasHex {
				out = append(out, [2]int{matches[i][0], matches[j][1]})
				i = j
				break
			}
		}
	}
	return out
}

// escapeView replaces the two-character escapes \n, \r and \t with two spaces, so a phrase
// or digest split by escaped separators is found at the same byte offsets.
func escapeView(text string) string {
	if !strings.Contains(text, "\\") {
		return text
	}
	return strings.NewReplacer(`\n`, "  ", `\r`, "  ", `\t`, "  ").Replace(text)
}

// scrubUntrustedCredentials cuts every finding of redact (secret.Redact or secret.RedactReply),
// which includes possible phrase fragments, and every 64-hex value unless knownTx vouches for
// its clean form.
func scrubUntrustedCredentials(text string, redact func(string, secret.Known) (string, []secret.Finding), knownAddr secret.Known, knownTx func(string) (bool, error), shields *shieldTable) (string, int) {
	if text == "" {
		return text, 0
	}
	typed := func(candidate string) bool {
		if knownTx == nil {
			return false
		}
		ok, err := knownTx(strings.ToLower(candidate))
		return err == nil && ok
	}
	_, findings := redact(text, knownAddr)
	if escaped := escapeView(text); escaped != text {
		_, more := redact(escaped, knownAddr)
		findings = append(findings, more...)
	}
	var cuts []secret.Finding
	for _, f := range findings {
		if f.Kind == secret.UnclearHex {
			candidate, clean := secret.FoldedSpanRaw(text, f.Start, f.End)
			if clean && len(candidate) == 66 && strings.EqualFold(candidate[:2], "0x") && typed(candidate) {
				continue
			}
		}
		cuts = append(cuts, f)
	}
	views := []string{text}
	if escaped := escapeView(text); escaped != text {
		views = append(views, escaped)
	}
	for i, base := range views {
		view := newDetView(base)
		for _, m := range findHex64Matches(view.det) {
			start, end := view.cleanSpan(m.detStart, m.detEnd)
			// Only the unescaped text can carry a digest that a typed source vouches for.
			if i == 0 && !view.spanAltered(m.detStart, m.detEnd) && typed(m.canonical) {
				continue
			}
			cuts = append(cuts, secret.Finding{Start: start, End: end, Kind: secret.UnclearHex})
		}
	}
	for _, s := range splitDigests(text) {
		cuts = append(cuts, secret.Finding{Start: s[0], End: s[1], Kind: secret.UnclearHex})
	}
	if len(cuts) == 0 {
		return text, 0
	}
	sort.SliceStable(cuts, func(i, j int) bool { return cuts[i].Start < cuts[j].Start })
	var b strings.Builder
	b.Grow(len(text))
	pos, count := 0, 0
	for _, f := range cuts {
		if f.End <= pos || f.Start < 0 || f.End > len(text) {
			continue
		}
		if f.Start >= pos {
			b.WriteString(text[pos:f.Start])
			b.WriteString(shields.add(RedactedSecretMarker))
			count++
		}
		pos = f.End
	}
	b.WriteString(text[pos:])
	return b.String(), count
}

type shieldTable struct {
	values []string
}

func newShieldTable() *shieldTable {
	return &shieldTable{}
}

func (s *shieldTable) add(val string) string {
	idx := len(s.values)
	s.values = append(s.values, val)
	return string(shieldOpen) + strconv.Itoa(idx) + string(shieldClose)
}

func (s *shieldTable) restore(text string) string {
	if len(s.values) == 0 {
		return text
	}
	var b strings.Builder
	b.Grow(len(text))
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		if r == shieldOpen {
			j := i + size
			closeIdx := -1
			for j < len(text) {
				r2, s2 := utf8.DecodeRuneInString(text[j:])
				if r2 == shieldClose {
					closeIdx = j
					j += s2
					break
				}
				j += s2
			}
			if closeIdx > i+size {
				if id, err := strconv.Atoi(text[i+size : closeIdx]); err == nil && id >= 0 && id < len(s.values) {
					b.WriteString(s.values[id])
					i = j
					continue
				}
			}
		}
		b.WriteString(text[i : i+size])
		i += size
	}
	return b.String()
}

func stripShieldRunes(text string) string {
	if !strings.ContainsRune(text, shieldOpen) && !strings.ContainsRune(text, shieldClose) {
		return text
	}
	return strings.Map(func(r rune) rune {
		if r == shieldOpen || r == shieldClose {
			return -1
		}
		return r
	}, text)
}

func shieldPreservedTokens(v *vault.Vault, text string, shields *shieldTable) string {
	matches := preservedScreenedTokenRe.FindAllStringIndex(text, -1)
	if len(matches) == 0 {
		return text
	}
	var b strings.Builder
	b.Grow(len(text))
	pos := 0
	for _, m := range matches {
		s, e := m[0], m[1]
		if (s > 0 && text[s-1] == '[') || (e < len(text) && text[e] == ']') {
			continue
		}
		tok := text[s:e]
		keep := false
		switch tok {
		case RedactedSecretMarker, RedactedShortAddrMarker, "[REDACTED_AMOUNT]":
			keep = true
		default:
			if entry, ok := v.Entry(tok); ok {
				if strings.HasPrefix(tok, "[EXT_") {
					keep = entry.TrustClass == vault.TrustExternal
				} else {
					keep = entry.TrustClass == vault.TrustExternal || entry.TrustClass == vault.TrustAlias
				}
			}
		}
		if !keep {
			continue
		}
		b.WriteString(text[pos:s])
		b.WriteString(shields.add(tok))
		pos = e
	}
	b.WriteString(text[pos:])
	return b.String()
}

func buildKnownAddrFn(v *vault.Vault, extra func(core.Address) bool) secret.Known {
	knownSet := make(map[common.Address]struct{})
	if v != nil {
		for _, a := range v.KnownAddresses() {
			knownSet[common.Address(a)] = struct{}{}
		}
	}
	if len(knownSet) == 0 && extra == nil {
		return nil
	}
	return func(addr common.Address) bool {
		if _, ok := knownSet[addr]; ok {
			return true
		}
		if extra != nil {
			return extra(core.Address(addr))
		}
		return false
	}
}

type excludedChecker struct {
	v     *vault.Vault
	extra map[core.Address]struct{}
}

func buildExcludedChecker(v *vault.Vault, extra []core.Address) excludedChecker {
	set := make(map[core.Address]struct{}, len(extra))
	for _, a := range extra {
		set[a] = struct{}{}
	}
	return excludedChecker{v: v, extra: set}
}

func (e excludedChecker) isExcluded(addr core.Address) bool {
	if _, ok := e.extra[addr]; ok {
		return true
	}
	return e.v != nil && e.v.IsRegistryContract(addr)
}

// URLsIn lists the URLs of text as the user-text screen finds them (trimmed of trailing
// sentence punctuation), so pasted URLs follow the exact same matching as maskUserSpans.
func URLsIn(text string) []string {
	var out []string
	for _, m := range urlRe.FindAllStringIndex(text, -1) {
		if u := trimURLSuffix(text[m[0]:m[1]]); u != "" {
			out = append(out, u)
		}
	}
	return out
}

// AddressesIn lists the addresses of text as the user-text screen finds them: plain, without
// 0x, in groups, or with invisible characters.
func AddressesIn(text string) []core.Address {
	var out []core.Address
	for _, f := range secret.FindAddresses(text) {
		if a, ok := extractAddressFromSpan(text[f.Start:f.End]); ok {
			out = append(out, a)
		}
	}
	return out
}

func extractAddressFromSpan(raw string) (core.Address, bool) {
	s, ok := normalizedAddressHex(raw)
	if !ok {
		return core.Address{}, false
	}
	var addr core.Address
	if _, err := hex.Decode(addr[:], []byte(s)); err != nil {
		return core.Address{}, false
	}
	return addr, true
}

// normalizedAddressHex is the 40 hex digits of an address span, after
// removing invisible characters, separators and lookalike forms, with case
// kept so the EIP-55 checksum can still be checked.
func normalizedAddressHex(raw string) (string, bool) {
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		if unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Mn, r) {
			continue
		}
		if c, ok := confusables[r]; ok {
			r = c
		}
		r = foldFullwidthAndMath(r)
		if r == ' ' || r == '\t' || r == '\r' || r == '\n' || r == '-' || r == ':' || r == ',' {
			continue
		}
		b.WriteRune(r)
	}
	s := b.String()
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		s = s[2:]
	}
	return s, len(s) == 40
}

// userAddressChecksum fails with core.ErrInvalidChecksum when the user typed
// a mixed-case address whose EIP-55 checksum does not hold: a mistyped or
// altered address must stop the message, not be silently corrected. All
// lowercase or all uppercase carries no checksum and is accepted.
func userAddressChecksum(raw string) error {
	s, ok := normalizedAddressHex(raw)
	if !ok {
		return nil
	}
	if _, err := core.ParseAddress("0x" + s); errors.Is(err, core.ErrInvalidChecksum) {
		return err
	}
	return nil
}

func trimURLSuffix(raw string) string {
	s := raw
	for len(s) > 0 {
		last := s[len(s)-1]
		switch last {
		case '.', ',', ';', ':', '!', '?', '\'', '"', ']', '}':
			s = s[:len(s)-1]
		case ')':
			if strings.Count(s, ")") > strings.Count(s, "(") {
				s = s[:len(s)-1]
			} else {
				return s
			}
		default:
			return s
		}
	}
	return s
}

func isASCIIHex(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func containsASCIIHexLetter(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') {
			return true
		}
	}
	return false
}

func hasLeadingAlphaNum(s string, start int) bool {
	if start > 0 {
		r, _ := utf8.DecodeLastRuneInString(s[:start])
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

func hasTrailingAlphaNum(s string, end int) bool {
	if end < len(s) {
		r, _ := utf8.DecodeRuneInString(s[end:])
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

func hasAdjacentAlphaNum(s string, start, end int) bool {
	return hasLeadingAlphaNum(s, start) || hasTrailingAlphaNum(s, end)
}

func firstNonUnclearBlock(fs []secret.Finding) *SecretBlockedError {
	var best secret.SecretKind
	bestRank := 999
	for _, f := range fs {
		if f.Kind == secret.UnclearHex {
			continue
		}
		if r := kindPriority(f.Kind); r < bestRank {
			best = f.Kind
			bestRank = r
		}
	}
	if best == "" {
		return nil
	}
	return blockedForKind(best)
}

func kindPriority(k secret.SecretKind) int {
	switch k {
	case secret.SeedPhrase:
		return 1
	case secret.SLIP39Share:
		return 2
	case secret.PrivateKey:
		return 3
	case secret.Keystore:
		return 4
	case secret.ExtendedPrivate:
		return 5
	case secret.WIF:
		return 6
	case secret.APIKey:
		return 7
	case secret.LabeledSecret:
		return 8
	case secret.ExtendedPublic:
		return 9
	case secret.UnclearHex:
		return 10
	default:
		return 99
	}
}

func blockedForKind(kind secret.SecretKind) *SecretBlockedError {
	switch kind {
	case secret.SeedPhrase, secret.SLIP39Share:
		return &SecretBlockedError{
			Category:    string(kind),
			UserMessage: "Blocked before sending: message appears to contain a recovery phrase. Remove it and retry.",
		}
	case secret.PossiblePhrase:
		return &SecretBlockedError{
			Category:    string(kind),
			UserMessage: "Blocked before sending: message looks like part of a recovery phrase. Rephrase or remove recovery words and retry.",
		}
	case secret.PrivateKey, secret.Keystore, secret.ExtendedPrivate, secret.WIF:
		return &SecretBlockedError{
			Category:    string(kind),
			UserMessage: "Blocked before sending: message appears to contain a private key or wallet secret. Remove it and retry.",
		}
	case secret.ExtendedPublic:
		return &SecretBlockedError{
			Category:    string(kind),
			UserMessage: "Blocked before sending: message appears to contain an extended public key (xpub). Remove it and retry.",
		}
	case secret.UnclearHex:
		return &SecretBlockedError{
			Category:    "possible_private_key",
			UserMessage: "Blocked before sending: unknown 64-hex value could be a private key. Use the Look up transaction field to query an unrecognized transaction hash.",
		}
	case secret.APIKey, secret.LabeledSecret:
		return &SecretBlockedError{
			Category:    string(kind),
			UserMessage: "Blocked before sending: message appears to contain an API key, password, or credential. Remove it and retry.",
		}
	default:
		return &SecretBlockedError{
			Category:    string(kind),
			UserMessage: "Blocked before sending: message triggered the privacy screen. Remove sensitive material and retry.",
		}
	}
}

// placeholderHandleRe matches the [KIND_N] pattern that tool descriptions use. A real
// handle is numbered, so this text never names a value.
var placeholderHandleRe = regexp.MustCompile(`^\[(?:[A-Z]+_)+N\]$`)

// placeholderWords replaces a [KIND_N] placeholder with plain words for the user.
func placeholderWords(inner string) string {
	switch {
	case strings.Contains(inner, "ADDR"), strings.Contains(inner, "WALLET"):
		return "(address not looked up)"
	case strings.Contains(inner, "URL"):
		return "(link not looked up)"
	case strings.Contains(inner, "AMT"):
		return "(amount not looked up)"
	case strings.Contains(inner, "TX"):
		return "(transaction not looked up)"
	}
	return "(not looked up)"
}
