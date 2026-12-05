package capflow

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

type tokKind int

const (
	tEOF tokKind = iota
	tNewline
	tIndent
	tDedent
	tName
	tNumber
	tString
	tOp
)

type token struct {
	kind tokKind
	val  string // name, number text, decoded string body, or operator
	// fstr marks an f-string; val then holds the raw body with escapes decoded but
	// braces kept.
	fstr bool
	line int
}

func (t token) String() string {
	switch t.kind {
	case tEOF:
		return "end of input"
	case tNewline:
		return "newline"
	case tIndent:
		return "indent"
	case tDedent:
		return "dedent"
	case tString:
		return "string"
	}
	return fmt.Sprintf("%q", t.val)
}

// Limits on program text, so a model cannot make the interpreter do unbounded work
// before running.
const (
	maxProgramBytes = 64 << 10
	maxTokens       = 20000
	maxNesting      = 64
)

var threeCharOps = []string{"**=", "//=", "..."}
var twoCharOps = []string{"**", "//", "==", "!=", "<=", ">=", "+=", "-=", "*=", "/=", "%=", "->", ":="}

const oneCharOps = "+-*/%<>=()[]{},:.;@|&^~!"

func lex(src string) ([]token, error) {
	if len(src) > maxProgramBytes {
		return nil, &Error{Type: "SyntaxError", Msg: "program is too long"}
	}
	if !utf8.ValidString(src) {
		return nil, &Error{Type: "SyntaxError", Msg: "program is not valid UTF-8"}
	}
	src = strings.ReplaceAll(src, "\r\n", "\n")
	var toks []token
	indents := []int{0}
	depth := 0 // bracket depth
	line := 1
	i := 0
	atLineStart := true
	emit := func(t token) error {
		toks = append(toks, t)
		if len(toks) > maxTokens {
			return &Error{Type: "SyntaxError", Msg: "program has too many tokens", Line: line}
		}
		return nil
	}
	for i < len(src) {
		if atLineStart && depth == 0 {
			// Measure indentation; skip blank and comment-only lines.
			col := 0
			j := i
			for j < len(src) && (src[j] == ' ' || src[j] == '\t') {
				if src[j] == '\t' {
					col = col/8*8 + 8 // a tab moves to the next multiple of 8, as in Python
				} else {
					col++
				}
				j++
			}
			if j >= len(src) {
				i = j
				break
			}
			if src[j] == '\n' || src[j] == '#' {
				for j < len(src) && src[j] != '\n' {
					j++
				}
				if j < len(src) {
					j++
					line++
				}
				i = j
				continue
			}
			i = j
			atLineStart = false
			top := indents[len(indents)-1]
			switch {
			case col > top:
				indents = append(indents, col)
				if len(indents) > maxNesting {
					return nil, &Error{Type: "SyntaxError", Msg: "too deeply nested", Line: line}
				}
				if err := emit(token{kind: tIndent, line: line}); err != nil {
					return nil, err
				}
			case col < top:
				for col < indents[len(indents)-1] {
					indents = indents[:len(indents)-1]
					if err := emit(token{kind: tDedent, line: line}); err != nil {
						return nil, err
					}
				}
				if col != indents[len(indents)-1] {
					return nil, &Error{Type: "IndentationError", Msg: "unindent does not match any outer indentation level", Line: line}
				}
			}
			continue
		}
		c := src[i]
		switch {
		case c == '\n':
			if depth == 0 {
				if err := emit(token{kind: tNewline, line: line}); err != nil {
					return nil, err
				}
				atLineStart = true
			}
			line++
			i++
		case c == ' ' || c == '\t' || c == '\f':
			i++
		case c == '#':
			for i < len(src) && src[i] != '\n' {
				i++
			}
		case c == '\\' && i+1 < len(src) && src[i+1] == '\n':
			i += 2
			line++
		case isNameStart(src, i):
			j := i
			for j < len(src) {
				r, n := utf8.DecodeRuneInString(src[j:])
				if r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) {
					j += n
					continue
				}
				break
			}
			word := src[i:j]
			// String prefixes.
			if j < len(src) && (src[j] == '"' || src[j] == '\'') && isStringPrefix(word) {
				t, next, nl, err := lexString(src, j, strings.ToLower(word), line)
				if err != nil {
					return nil, err
				}
				if err := emit(t); err != nil {
					return nil, err
				}
				line += nl
				i = next
				continue
			}
			if err := emit(token{kind: tName, val: word, line: line}); err != nil {
				return nil, err
			}
			i = j
		case c >= '0' && c <= '9' || c == '.' && i+1 < len(src) && src[i+1] >= '0' && src[i+1] <= '9':
			j := i
			if c == '0' && i+1 < len(src) && (src[i+1] == 'x' || src[i+1] == 'X') {
				j = i + 2
				for j < len(src) && (isHex(src[j]) || src[j] == '_') {
					j++
				}
			} else {
				for j < len(src) && (src[j] >= '0' && src[j] <= '9' || src[j] == '_' || src[j] == '.') {
					j++
				}
				if j < len(src) && (src[j] == 'e' || src[j] == 'E') {
					k := j + 1
					if k < len(src) && (src[k] == '+' || src[k] == '-') {
						k++
					}
					if k < len(src) && src[k] >= '0' && src[k] <= '9' {
						j = k
						for j < len(src) && src[j] >= '0' && src[j] <= '9' {
							j++
						}
					}
				}
			}
			if err := emit(token{kind: tNumber, val: src[i:j], line: line}); err != nil {
				return nil, err
			}
			i = j
		case c == '"' || c == '\'':
			t, next, nl, err := lexString(src, i, "", line)
			if err != nil {
				return nil, err
			}
			if err := emit(t); err != nil {
				return nil, err
			}
			line += nl
			i = next
		default:
			op := ""
			for _, o := range threeCharOps {
				if strings.HasPrefix(src[i:], o) {
					op = o
					break
				}
			}
			if op == "" {
				for _, o := range twoCharOps {
					if strings.HasPrefix(src[i:], o) {
						op = o
						break
					}
				}
			}
			if op == "" && strings.IndexByte(oneCharOps, c) >= 0 {
				op = string(c)
			}
			if op == "" {
				return nil, &Error{Type: "SyntaxError", Msg: fmt.Sprintf("invalid character %q", c), Line: line}
			}
			switch op {
			case "(", "[", "{":
				depth++
				if depth > maxNesting {
					return nil, &Error{Type: "SyntaxError", Msg: "too deeply nested", Line: line}
				}
			case ")", "]", "}":
				if depth > 0 {
					depth--
				}
			}
			if err := emit(token{kind: tOp, val: op, line: line}); err != nil {
				return nil, err
			}
			i += len(op)
		}
	}
	if len(toks) > 0 && toks[len(toks)-1].kind != tNewline {
		toks = append(toks, token{kind: tNewline, line: line})
	}
	for len(indents) > 1 {
		indents = indents[:len(indents)-1]
		toks = append(toks, token{kind: tDedent, line: line})
	}
	toks = append(toks, token{kind: tEOF, line: line})
	return toks, nil
}

func isNameStart(src string, i int) bool {
	r, _ := utf8.DecodeRuneInString(src[i:])
	return r == '_' || unicode.IsLetter(r)
}

func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

func isStringPrefix(w string) bool {
	switch strings.ToLower(w) {
	case "r", "f", "b", "u", "rf", "fr":
		return true
	}
	return false
}

// lexString reads a string literal at src[i], which is a quote. It returns the token, the
// index after the literal and the number of newlines consumed.
func lexString(src string, i int, prefix string, line int) (token, int, int, error) {
	if strings.Contains(prefix, "b") {
		return token{}, 0, 0, &Error{Type: "SyntaxError", Msg: "bytes literals are not supported", Line: line}
	}
	raw := strings.Contains(prefix, "r")
	fstr := strings.Contains(prefix, "f")
	q := src[i]
	triple := strings.HasPrefix(src[i:], strings.Repeat(string(q), 3))
	j := i + 1
	if triple {
		j = i + 3
	}
	var b strings.Builder
	nl := 0
	for {
		if j >= len(src) {
			return token{}, 0, 0, &Error{Type: "SyntaxError", Msg: "unterminated string literal", Line: line}
		}
		c := src[j]
		if triple && strings.HasPrefix(src[j:], strings.Repeat(string(q), 3)) {
			j += 3
			break
		}
		if !triple && c == q {
			j++
			break
		}
		if c == '\n' {
			if !triple {
				return token{}, 0, 0, &Error{Type: "SyntaxError", Msg: "unterminated string literal", Line: line}
			}
			nl++
		}
		if c == '\\' && j+1 < len(src) {
			if raw {
				b.WriteByte(c)
				b.WriteByte(src[j+1])
				if src[j+1] == '\n' {
					nl++
				}
				j += 2
				continue
			}
			e := src[j+1]
			j += 2
			switch e {
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			case 'r':
				b.WriteByte('\r')
			case '0':
				b.WriteByte(0)
			case '\\', '\'', '"':
				b.WriteByte(e)
			case '\n':
				nl++
			case 'x':
				if j+2 > len(src) || !isHex(src[j]) || !isHex(src[j+1]) {
					return token{}, 0, 0, &Error{Type: "SyntaxError", Msg: "invalid \\x escape", Line: line}
				}
				var v int
				fmt.Sscanf(src[j:j+2], "%x", &v)
				b.WriteRune(rune(v))
				j += 2
			case 'u':
				if j+4 > len(src) {
					return token{}, 0, 0, &Error{Type: "SyntaxError", Msg: "invalid \\u escape", Line: line}
				}
				var v int
				if _, err := fmt.Sscanf(src[j:j+4], "%04x", &v); err != nil {
					return token{}, 0, 0, &Error{Type: "SyntaxError", Msg: "invalid \\u escape", Line: line}
				}
				b.WriteRune(rune(v))
				j += 4
			default:
				b.WriteByte('\\')
				b.WriteByte(e)
			}
			continue
		}
		b.WriteByte(c)
		j++
	}
	return token{kind: tString, val: b.String(), fstr: fstr, line: line}, j, nl, nil
}
