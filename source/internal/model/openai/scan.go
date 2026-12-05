package openai

import (
	"unicode/utf16"
	"unicode/utf8"
)

type scanState uint8

const (
	scanValue      scanState = iota // a value is next
	scanValueOrEnd                  // after '[': a value or ']'
	scanKeyOrEnd                    // after '{': a key or '}'
	scanKey                         // after ',' in an object: a key
	scanColon                       // after a key: ':'
	scanCommaOrEnd                  // after a value inside a container
	scanString                      // inside a string
	scanLiteral                     // inside a number, true, false or null
	scanEnd                         // after the top-level value
	scanBroken                      // not JSON the scanner follows; it emits nothing more
)

type stringRole uint8

const (
	roleSkip stringRole = iota
	roleKey
	roleTool
	roleText
)

const (
	maxScanKeyBytes  = 16
	maxScanToolBytes = 128
	maxScanDepth     = 32
)

type scanFrame struct {
	object bool
	key    string
}

// replyScanner reads a grammar-wire object as it streams and emits the decoded args.text
// of a reply. It emits only the first text string of an object whose tool, read before
// args, is reply. Its decoding matches encoding/json, including replacement runes for
// unpaired surrogates, so the emitted text equals what the strict decode returns.
// The strict decode at the end of the stream stays authoritative.
type replyScanner struct {
	state  scanState
	frames []scanFrame
	role   stringRole
	buf    []byte
	full   bool // buf hit its cap; the key or tool name matches nothing

	tool        string
	toolSeen    bool
	toolDone    bool
	textStarted bool

	esc  bool // after a backslash
	hexN int  // \u hex digits still to read
	hex  rune
	high rune // pending high surrogate

	out []byte
}

// feed consumes one content delta and returns the reply text it completed.
func (s *replyScanner) feed(chunk string) string {
	for i := 0; i < len(chunk) && s.state != scanBroken; i++ {
		s.step(chunk[i])
	}
	out := string(s.out)
	s.out = s.out[:0]
	return out
}

func (s *replyScanner) step(c byte) {
	switch s.state {
	case scanString:
		s.stringByte(c)
	case scanLiteral:
		if isLiteralByte(c) {
			return
		}
		s.afterValue()
		s.step(c)
	case scanEnd:
		if !isJSONSpace(c) {
			s.state = scanBroken
		}
	default:
		if !isJSONSpace(c) {
			s.structural(c)
		}
	}
}

func (s *replyScanner) structural(c byte) {
	switch s.state {
	case scanValueOrEnd:
		if c == ']' {
			s.pop()
			return
		}
		s.beginValue(c)
	case scanValue:
		s.beginValue(c)
	case scanKeyOrEnd, scanKey:
		switch {
		case c == '}' && s.state == scanKeyOrEnd:
			s.pop()
		case c == '"':
			s.beginString(roleKey)
		default:
			s.state = scanBroken
		}
	case scanColon:
		if c != ':' {
			s.state = scanBroken
			return
		}
		s.state = scanValue
	case scanCommaOrEnd:
		object := s.frames[len(s.frames)-1].object
		switch {
		case c == ',' && object:
			s.state = scanKey
		case c == ',':
			s.state = scanValue
		case (c == '}' && object) || (c == ']' && !object):
			s.pop()
		default:
			s.state = scanBroken
		}
	}
}

func (s *replyScanner) beginValue(c byte) {
	atTool := len(s.frames) == 1 && s.frames[0].object && s.frames[0].key == "tool"
	firstTool := atTool && !s.toolSeen
	if atTool {
		s.toolSeen = true
	}
	switch {
	case c == '{' || c == '[':
		if len(s.frames) == maxScanDepth {
			s.state = scanBroken
			return
		}
		s.frames = append(s.frames, scanFrame{object: c == '{'})
		if c == '{' {
			s.state = scanKeyOrEnd
		} else {
			s.state = scanValueOrEnd
		}
	case c == '"':
		role := roleSkip
		switch {
		case firstTool:
			role = roleTool
		case s.atReplyText():
			role = roleText
			s.textStarted = true
		}
		s.beginString(role)
	case c == '-' || (c >= '0' && c <= '9') || c == 't' || c == 'f' || c == 'n':
		s.state = scanLiteral
	default:
		s.state = scanBroken
	}
}

func (s *replyScanner) atReplyText() bool {
	return len(s.frames) == 2 &&
		s.frames[0].object && s.frames[0].key == "args" &&
		s.frames[1].object && s.frames[1].key == "text" &&
		s.toolDone && s.tool == "reply" && !s.textStarted
}

func (s *replyScanner) pop() {
	s.frames = s.frames[:len(s.frames)-1]
	s.afterValue()
}

func (s *replyScanner) afterValue() {
	if len(s.frames) == 0 {
		s.state = scanEnd
		return
	}
	s.state = scanCommaOrEnd
}

func (s *replyScanner) beginString(role stringRole) {
	s.role = role
	s.buf = s.buf[:0]
	s.full = false
	s.esc, s.hexN, s.hex, s.high = false, 0, 0, 0
	s.state = scanString
}

func (s *replyScanner) stringByte(c byte) {
	switch {
	case s.hexN > 0:
		v, ok := hexDigit(c)
		if !ok {
			s.state = scanBroken
			return
		}
		s.hex = s.hex<<4 | v
		s.hexN--
		if s.hexN == 0 {
			s.codeUnit(s.hex)
		}
	case s.esc:
		s.esc = false
		if c == 'u' {
			s.hexN, s.hex = 4, 0
			return
		}
		s.flushHigh()
		switch c {
		case '"', '\\', '/':
			s.putByte(c)
		case 'b':
			s.putByte('\b')
		case 'f':
			s.putByte('\f')
		case 'n':
			s.putByte('\n')
		case 'r':
			s.putByte('\r')
		case 't':
			s.putByte('\t')
		default:
			s.state = scanBroken
		}
	case c == '\\':
		s.esc = true
	case c == '"':
		s.flushHigh()
		s.endString()
	case c < 0x20:
		s.state = scanBroken
	default:
		s.flushHigh()
		s.putByte(c)
	}
}

// codeUnit decodes one \u escape the way encoding/json does: a high surrogate pairs only
// with an immediately following \u low surrogate, and any other surrogate becomes U+FFFD.
func (s *replyScanner) codeUnit(u rune) {
	if s.high != 0 {
		if u >= 0xDC00 && u < 0xE000 {
			s.putRune(utf16.DecodeRune(s.high, u))
			s.high = 0
			return
		}
		s.flushHigh()
	}
	switch {
	case u >= 0xD800 && u < 0xDC00:
		s.high = u
	case u >= 0xDC00 && u < 0xE000:
		s.putRune(utf8.RuneError)
	default:
		s.putRune(u)
	}
}

func (s *replyScanner) flushHigh() {
	if s.high != 0 {
		s.high = 0
		s.putRune(utf8.RuneError)
	}
}

func (s *replyScanner) endString() {
	switch s.role {
	case roleKey:
		key := ""
		if !s.full {
			key = string(s.buf)
		}
		s.frames[len(s.frames)-1].key = key
		s.state = scanColon
		return
	case roleTool:
		if !s.full {
			s.tool = string(s.buf)
		}
		s.toolDone = true
	}
	s.afterValue()
}

func (s *replyScanner) putRune(r rune) {
	var b [utf8.UTFMax]byte
	n := utf8.EncodeRune(b[:], r)
	for _, c := range b[:n] {
		s.putByte(c)
	}
}

func (s *replyScanner) putByte(c byte) {
	switch s.role {
	case roleText:
		s.out = append(s.out, c)
	case roleKey, roleTool:
		limit := maxScanKeyBytes
		if s.role == roleTool {
			limit = maxScanToolBytes
		}
		if len(s.buf) >= limit {
			s.full = true
			return
		}
		s.buf = append(s.buf, c)
	}
}

func hexDigit(c byte) (rune, bool) {
	switch {
	case c >= '0' && c <= '9':
		return rune(c - '0'), true
	case c >= 'a' && c <= 'f':
		return rune(c-'a') + 10, true
	case c >= 'A' && c <= 'F':
		return rune(c-'A') + 10, true
	}
	return 0, false
}

func isJSONSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

func isLiteralByte(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '.' || c == '+' || c == '-'
}
