package openai

import (
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"
)

// RedactedSecretPlaceholder replaces configured credential or secret-URL echoes.
const RedactedSecretPlaceholder = "[REDACTED_SECRET]"

const (
	extraGuardHoldbackBytes = 384
	maxPEMHoldbackBytes     = 8 * 1024
	pemEndTailKeepBytes     = 96
)

// Redactor removes configured credential echoes (case-insensitively for ASCII) and applies
// optional external guard sanitization before provider-controlled text is published or persisted (DA-16).
type Redactor struct {
	needlesLower []string // ASCII-lowercased needles, sorted longest first
	extra        func(string) string
}

// NewRedactor constructs a Redactor from configured sensitive byte slices (API keys, secret URLs)
// and an optional external sanitizer callback (wired to internal/privacy/guard in Phase 3).
func NewRedactor(sensitive [][]byte, extra func(string) string) *Redactor {
	seen := make(map[string]struct{})
	add := func(s string) {
		if len(s) < 4 {
			return
		}
		low := asciiLower(s)
		if _, ok := seen[low]; !ok {
			seen[low] = struct{}{}
		}
	}

	for _, raw := range sensitive {
		if len(raw) == 0 {
			continue
		}
		s := string(raw)
		add(s)
		if qEsc := url.QueryEscape(s); qEsc != s {
			add(qEsc)
		}
		if pEsc := url.PathEscape(s); pEsc != s {
			add(pEsc)
		}
		if u, err := url.Parse(s); err == nil && (u.Scheme == "http" || u.Scheme == "https") {
			if u.RawQuery != "" {
				add(u.RawQuery)
				if vals, qErr := url.ParseQuery(u.RawQuery); qErr == nil {
					for _, vs := range vals {
						for _, v := range vs {
							if len(v) >= 8 {
								add(v)
							}
						}
					}
				}
			}
			trimmedPath := strings.TrimRight(u.Path, "/")
			if len(trimmedPath) >= 8 && !isGenericAPIPath(trimmedPath) {
				add(trimmedPath)
			}
			for _, seg := range strings.Split(trimmedPath, "/") {
				if len(seg) >= 8 && !isGenericPathSegment(seg) {
					add(seg)
				}
			}
		}
	}

	needles := make([]string, 0, len(seen))
	for n := range seen {
		needles = append(needles, n)
	}
	// Longest needles first so full tokens/URLs match before any shorter sub-segment.
	slices.SortFunc(needles, func(a, b string) int {
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return strings.Compare(a, b)
	})

	return &Redactor{
		needlesLower: needles,
		extra:        extra,
	}
}

func isGenericAPIPath(p string) bool {
	switch strings.ToLower(p) {
	case "/v1", "/api/v1", "/openai/v1", "/v1/models", "/v1/chat/completions", "/api/v1/chat/completions":
		return true
	}
	return false
}

func isGenericPathSegment(seg string) bool {
	switch strings.ToLower(seg) {
	case "openai", "completions", "chat", "models", "embeddings", "responses":
		return true
	}
	return false
}

// asciiLower performs strictly byte-length-preserving ASCII lowercasing so byte indices
// match the original string 1:1.
func asciiLower(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			if b.Len() == 0 {
				b.Grow(len(s))
				b.WriteString(s[:i])
			}
			b.WriteByte(c + ('a' - 'A'))
		} else if b.Len() > 0 {
			b.WriteByte(c)
		}
	}
	if b.Len() == 0 {
		return s
	}
	return b.String()
}

// RedactString redacts all configured credential needles (case-insensitively) and applies extra sanitization.
func (r *Redactor) RedactString(s string) string {
	if r == nil || s == "" {
		return s
	}
	out := r.replaceNeedles(s)
	if r.extra != nil {
		out = r.extra(out)
	}
	return out
}

func (r *Redactor) replaceNeedles(s string) string {
	if r == nil || len(r.needlesLower) == 0 || s == "" {
		return s
	}
	out := s
	for _, needle := range r.needlesLower {
		out = replaceASCIIFold(out, needle, RedactedSecretPlaceholder)
	}
	return out
}

func replaceASCIIFold(s, lowerNeedle, replacement string) string {
	if lowerNeedle == "" || len(s) < len(lowerNeedle) {
		return s
	}
	low := asciiLower(s)
	idx := strings.Index(low, lowerNeedle)
	if idx < 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	pos := 0
	nLen := len(lowerNeedle)
	for {
		b.WriteString(s[pos : pos+idx])
		b.WriteString(replacement)
		pos += idx + nLen
		if pos >= len(low) {
			break
		}
		next := strings.Index(low[pos:], lowerNeedle)
		if next < 0 {
			b.WriteString(s[pos:])
			break
		}
		idx = next
	}
	return b.String()
}

// NewStream creates a stateful sliding-window redactor that holds back trailing bytes
// needed to catch configured secrets (and external InputGuard patterns) split across SSE chunks.
func (r *Redactor) NewStream() *StreamRedactor {
	return &StreamRedactor{redactor: r}
}

// StreamRedactor buffers trailing suffixes needed for cross-chunk redaction and aligns
// emissions strictly on UTF-8 rune boundaries.
type StreamRedactor struct {
	redactor           *Redactor
	pending            string
	inUnclosedPEM      bool
	inUnclosedKeystore bool
	ksDepth            int
	ksInString         bool
	ksEscaped          bool
}

// Write ingests one streaming delta and returns the safe UTF-8 prefix ready for publication.
func (sr *StreamRedactor) Write(chunk string) string {
	if chunk == "" {
		return ""
	}
	if sr == nil || sr.redactor == nil {
		return chunk
	}
	sr.pending += chunk

	// If an oversized unclosed PEM block was already suppressed, swallow bytes
	// until a single-line closing -----END ... PRIVATE KEY ...----- trailer arrives.
	if sr.inUnclosedPEM {
		if _, cutEnd, ok := findPrivatePEMEnd(asciiLower(sr.pending)); ok {
			sr.pending = sr.pending[cutEnd:]
			sr.inUnclosedPEM = false
		} else {
			if len(sr.pending) > pemEndTailKeepBytes {
				keep := len(sr.pending) - pemEndTailKeepBytes
				for keep < len(sr.pending) && !utf8.RuneStart(sr.pending[keep]) {
					keep++
				}
				sr.pending = sr.pending[keep:]
			}
			return ""
		}
		if sr.pending == "" {
			return ""
		}
	}

	// If an oversized unclosed keystore JSON object was already suppressed,
	// track JSON brace depth in O(1) memory until its closing '}' arrives.
	if sr.inUnclosedKeystore {
		closedAt, closed := advanceJSONBraceState(sr.pending, &sr.ksDepth, &sr.ksInString, &sr.ksEscaped)
		if !closed {
			sr.pending = ""
			return ""
		}
		sr.pending = sr.pending[closedAt:]
		sr.inUnclosedKeystore = false
		if sr.pending == "" {
			return ""
		}
	}

	// Replace configured credential needles strictly before any partial needle prefix at the tail.
	if len(sr.redactor.needlesLower) > 0 {
		needleHold := sr.maxPrefixHoldback(sr.pending)
		needleSafeEnd := len(sr.pending) - needleHold
		if needleSafeEnd > 0 {
			sr.pending = sr.redactor.replaceNeedles(sr.pending[:needleSafeEnd]) + sr.pending[needleSafeEnd:]
		}
	}

	holdback, unclosedPEMStart, unclosedJSONStart := sr.computeHoldback(sr.pending)

	// Guard memory against an adversarial unclosed PEM block exceeding maxPEMHoldbackBytes:
	// sanitize and emit everything before -----BEGIN, emit one [[redacted]] marker, and
	// suppress the remaining PEM body until -----END ... PRIVATE KEY ...----- or Flush.
	if sr.redactor.extra != nil && unclosedPEMStart >= 0 && len(sr.pending)-unclosedPEMStart >= maxPEMHoldbackBytes {
		prefix := sr.pending[:unclosedPEMStart]
		if prefix != "" {
			prefix = sr.redactor.RedactString(prefix)
		}
		tailKeep := len(sr.pending) - pemEndTailKeepBytes
		if tailKeep < unclosedPEMStart {
			tailKeep = unclosedPEMStart
		}
		for tailKeep < len(sr.pending) && !utf8.RuneStart(sr.pending[tailKeep]) {
			tailKeep++
		}
		sr.pending = sr.pending[tailKeep:]
		sr.inUnclosedPEM = true
		return prefix + "[[redacted]]"
	}

	// Guard memory against an oversized unclosed keystore JSON exceeding maxPEMHoldbackBytes:
	// sanitize and emit everything before '{', emit one [[redacted]] marker, and suppress
	// until the matching top-level '}' closes or Flush runs.
	if sr.redactor.extra != nil && unclosedJSONStart >= 0 && len(sr.pending)-unclosedJSONStart >= maxPEMHoldbackBytes {
		prefix := sr.pending[:unclosedJSONStart]
		if prefix != "" {
			prefix = sr.redactor.RedactString(prefix)
		}
		sr.ksDepth, sr.ksInString, sr.ksEscaped = 0, false, false
		closedAt, closed := advanceJSONBraceState(sr.pending[unclosedJSONStart:], &sr.ksDepth, &sr.ksInString, &sr.ksEscaped)
		if closed {
			sr.pending = sr.pending[unclosedJSONStart+closedAt:]
			sr.inUnclosedKeystore = false
		} else {
			sr.pending = ""
			sr.inUnclosedKeystore = true
		}
		return prefix + "[[redacted]]"
	}

	if len(sr.pending) <= holdback {
		return ""
	}

	var emitLen int
	if sr.redactor.extra != nil {
		// Run external InputGuard sanitization ONLY on the complete prefix ahead of any
		// unclosed PEM block, unclosed keystore JSON, or incomplete trailing line/token,
		// and NEVER emit bytes that have not been inspected by extra plus extraGuardHoldbackBytes
		// of lookbehind context (preventing label-severing or partial-token leaks).
		safeExtraEnd := sr.safeExtraScanEnd(sr.pending, unclosedPEMStart, unclosedJSONStart)
		if safeExtraEnd <= 0 {
			return ""
		}
		sanitized := sr.redactor.extra(sr.pending[:safeExtraEnd])
		scannedEnd := len(sanitized)
		sr.pending = sanitized + sr.pending[safeExtraEnd:]

		holdback, _, _ = sr.computeHoldback(sr.pending)
		extraLookbehind := extraGuardHoldbackBytes
		if nh := sr.maxPrefixHoldback(sr.pending); nh > extraLookbehind {
			extraLookbehind = nh
		}
		emitLen = min(scannedEnd-extraLookbehind, len(sr.pending)-holdback)
	} else {
		emitLen = len(sr.pending) - holdback
	}

	if emitLen <= 0 {
		return ""
	}
	// Never split a multi-byte UTF-8 rune across emitted deltas.
	if emitLen < len(sr.pending) {
		for emitLen > 0 && !utf8.RuneStart(sr.pending[emitLen]) {
			emitLen--
		}
	}
	if emitLen <= 0 {
		return ""
	}

	emit := sr.pending[:emitLen]
	sr.pending = sr.pending[emitLen:]
	return emit
}

// Flush drains and sanitizes any remaining buffered bytes at stream completion or cancellation.
func (sr *StreamRedactor) Flush() string {
	if sr == nil {
		return ""
	}
	if sr.inUnclosedPEM || sr.inUnclosedKeystore {
		sr.pending = ""
		sr.inUnclosedPEM = false
		sr.inUnclosedKeystore = false
		sr.ksDepth, sr.ksInString, sr.ksEscaped = 0, false, false
		return ""
	}
	if sr.pending == "" {
		return ""
	}
	out := sr.pending
	sr.pending = ""
	if sr.redactor != nil {
		out = sr.redactor.RedactString(out)
	}
	return out
}

func (sr *StreamRedactor) computeHoldback(buf string) (holdback int, unclosedPEMStart int, unclosedJSONStart int) {
	unclosedPEMStart = -1
	unclosedJSONStart = -1
	if sr.redactor == nil || len(buf) == 0 {
		return 0, -1, -1
	}
	holdback = sr.maxPrefixHoldback(buf)
	if sr.redactor.extra != nil {
		if holdback < extraGuardHoldbackBytes {
			holdback = extraGuardHoldbackBytes
		}
		low := asciiLower(buf)
		if idx := findUnclosedPrivatePEMStart(low); idx >= 0 {
			unclosedPEMStart = idx
			tailLen := len(buf) - idx
			if tailLen < maxPEMHoldbackBytes && tailLen > holdback {
				holdback = tailLen
			}
		}
		if idx := findUnclosedKeystoreStart(buf, low); idx >= 0 {
			unclosedJSONStart = idx
			tailLen := len(buf) - idx
			if tailLen < maxPEMHoldbackBytes && tailLen > holdback {
				holdback = tailLen
			}
		}
	}
	if holdback > len(buf) {
		holdback = len(buf)
	}
	return holdback, unclosedPEMStart, unclosedJSONStart
}

// safeExtraScanEnd computes the largest prefix end index of buf that does not end
// inside an unclosed PEM block, unclosed keystore JSON, or incomplete trailing token/line.
func (sr *StreamRedactor) safeExtraScanEnd(buf string, unclosedPEMStart, unclosedJSONStart int) int {
	limit := len(buf)
	if unclosedPEMStart >= 0 && unclosedPEMStart < limit {
		limit = unclosedPEMStart
	}
	if unclosedJSONStart >= 0 && unclosedJSONStart < limit {
		limit = unclosedJSONStart
	}
	if limit <= 0 {
		return 0
	}
	// If we are already capped strictly before an unclosed PEM/JSON block, the prefix
	// before that block is complete as-is.
	if limit < len(buf) {
		for limit > 0 && !utf8.RuneStart(buf[limit]) {
			limit--
		}
		return limit
	}
	// Prefer scanning only complete newline-terminated lines while the trailing
	// partial line stays below maxPEMHoldbackBytes, so labeled secrets such as
	// "password: <long-token>" stay intact until '\n' or Flush.
	if nl := strings.LastIndexByte(buf[:limit], '\n'); nl >= 0 && limit-(nl+1) < maxPEMHoldbackBytes {
		return nl + 1
	}
	// Otherwise stop right after the last ASCII whitespace so an in-progress token
	// (such as "sk-or-v1-..." or a long password value) is never split mid-token.
	if ws := strings.LastIndexAny(buf[:limit], " \t\r\n"); ws >= 0 && limit-(ws+1) < maxPEMHoldbackBytes {
		return ws + 1
	}
	// Single uninterrupted token with no whitespace at all: hold up to
	// maxPEMHoldbackBytes so normal tokens complete before extra inspects them.
	if limit < maxPEMHoldbackBytes {
		return 0
	}
	for limit > 0 && !utf8.RuneStart(buf[limit]) {
		limit--
	}
	return limit
}

// findPrivatePEMEnd finds the first single-line private-key PEM trailer
// ("-----end ... private key ...-----") in low, returning its [start, end) offsets.
func findPrivatePEMEnd(low string) (int, int, bool) {
	pos := 0
	for pos < len(low) {
		rel := strings.Index(low[pos:], "-----end")
		if rel < 0 {
			return -1, -1, false
		}
		start := pos + rel
		after := low[start+len("-----end"):]
		nl := strings.IndexByte(after, '\n')
		line := after
		if nl >= 0 {
			line = after[:nl]
		}
		if closeRel := strings.Index(line, "-----"); closeRel >= 0 {
			header := line[:closeRel]
			if strings.Contains(header, "private key") {
				end := start + len("-----end") + closeRel + len("-----")
				return start, end, true
			}
			pos = start + len("-----end") + closeRel + len("-----")
			continue
		}
		if nl < 0 {
			return -1, -1, false
		}
		pos = start + len("-----end") + nl + 1
	}
	return -1, -1, false
}

// findUnclosedPrivatePEMStart returns the offset of the last unclosed private-key
// PEM header ("-----begin ... private key-----" or an incomplete "-----begin" header
// line) that does not yet have a complete closing "-----end ... private key ...-----" trailer.
func findUnclosedPrivatePEMStart(low string) int {
	searchEnd := len(low)
	for searchEnd > 0 {
		idx := strings.LastIndex(low[:searchEnd], "-----begin")
		if idx < 0 {
			return -1
		}
		tail := low[idx:]
		// Check whether the BEGIN header line is complete and non-private (e.g. CERTIFICATE).
		if nl := strings.IndexByte(tail, '\n'); nl >= 0 {
			headerLine := tail[:nl]
			if !strings.Contains(headerLine, "private key") {
				searchEnd = idx
				continue
			}
		} else if closeHdr := strings.Index(tail[len("-----begin"):], "-----"); closeHdr >= 0 {
			headerLine := tail[:len("-----begin")+closeHdr+len("-----")]
			if !strings.Contains(headerLine, "private key") {
				searchEnd = idx
				continue
			}
		}
		if _, _, ok := findPrivatePEMEnd(tail); ok {
			return -1
		}
		return idx
	}
	return -1
}

// advanceJSONBraceState advances top-level JSON object brace depth across s.
// If depth reaches 0 after entering an object, it returns (indexAfterClosingBrace, true).
func advanceJSONBraceState(s string, depth *int, inString, escaped *bool) (int, bool) {
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case *inString && *escaped:
			*escaped = false
		case *inString && c == '\\':
			*escaped = true
		case c == '"' && *depth > 0:
			*inString = !*inString
		case *inString:
		case c == '{':
			*depth++
		case c == '}' && *depth > 0:
			*depth--
			if *depth == 0 {
				return i + 1, true
			}
		}
	}
	return len(s), false
}

// findUnclosedKeystoreStart returns the byte offset of an unclosed top-level JSON object
// near the tail of buf that mentions keystore keys ("ciphertext", "kdf", or "crypto").
func findUnclosedKeystoreStart(buf, low string) int {
	if !strings.Contains(low, `"ciphertext"`) && !strings.Contains(low, `"kdf"`) && !strings.Contains(low, `"crypto"`) {
		return -1
	}
	depth, start, inString, escaped := 0, -1, false, false
	for i := 0; i < len(buf); i++ {
		c := buf[i]
		switch {
		case inString && escaped:
			escaped = false
		case inString && c == '\\':
			escaped = true
		case c == '"' && depth > 0:
			inString = !inString
		case inString:
		case c == '{':
			if depth == 0 {
				start = i
			}
			depth++
		case c == '}' && depth > 0:
			depth--
			if depth == 0 {
				start = -1
			}
		}
	}
	if depth > 0 && start >= 0 {
		tail := low[start:]
		if strings.Contains(tail, `"ciphertext"`) || strings.Contains(tail, `"kdf"`) || strings.Contains(tail, `"crypto"`) {
			return start
		}
	}
	return -1
}

func (sr *StreamRedactor) maxPrefixHoldback(buf string) int {
	if sr.redactor == nil || len(sr.redactor.needlesLower) == 0 || len(buf) == 0 {
		return 0
	}
	lowBuf := asciiLower(buf)
	maxHold := 0
	for _, needle := range sr.redactor.needlesLower {
		limit := len(needle) - 1
		if limit > len(lowBuf) {
			limit = len(lowBuf)
		}
		for k := limit; k > maxHold; k-- {
			if strings.HasSuffix(lowBuf, needle[:k]) {
				maxHold = k
				break
			}
		}
	}
	return maxHold
}
