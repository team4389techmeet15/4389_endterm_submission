package openai

import "strings"

// toolXMLFilter strips leaked raw XML tool-call markup (such as <tool_call>...</tool_call>,
// orphan <function=...>...</function> </tool_call>, <function_calls>...</function_calls>,
// <invoke ...>...</invoke>, and stray closing tags) from model display text while leaving
// normal prose and comparisons like "10000 ETH < 50 USD" untouched.
type toolXMLFilter struct {
	buf          string
	inBlock      bool
	closeTag     string // lowercased closing tag awaited while inBlock
	emittedAny   bool
	strippedHead bool // stripped a block before any display text; trim leading blank lines
}

type xmlBlockSpec struct {
	openPrefix string // lowercased prefix including '<'
	closeTag   string // lowercased closing tag
}

var xmlBlockSpecs = []xmlBlockSpec{
	{openPrefix: "<tool_call>", closeTag: "</tool_call>"},
	{openPrefix: "<tool_call ", closeTag: "</tool_call>"},
	{openPrefix: "<tool_call\n", closeTag: "</tool_call>"},
	{openPrefix: "<tool_call\t", closeTag: "</tool_call>"},
	{openPrefix: "<function=", closeTag: "</function>"},
	{openPrefix: "<function ", closeTag: "</function>"},
	{openPrefix: "<function_calls>", closeTag: "</function_calls>"},
	{openPrefix: "<function_calls ", closeTag: "</function_calls>"},
	{openPrefix: "<invoke ", closeTag: "</invoke>"},
	{openPrefix: "<invoke=", closeTag: "</invoke>"},
}

var xmlStrayClosers = []string{
	"</tool_call>",
	"</function>",
	"</parameter>",
	"</function_calls>",
	"</invoke>",
}

// stripLeakedToolXML filters a complete non-streamed assistant text string.
func stripLeakedToolXML(s string) string {
	if !strings.ContainsRune(s, '<') {
		return s
	}
	var f toolXMLFilter
	out := f.Write(s)
	out += f.Flush()
	return out
}

// Write consumes a streamed text delta and returns safe display text ready to emit.
func (f *toolXMLFilter) Write(chunk string) string {
	if chunk == "" {
		return ""
	}
	if !f.inBlock && f.buf == "" && !f.strippedHead && !strings.ContainsRune(chunk, '<') {
		f.emittedAny = true
		return chunk
	}
	f.buf += chunk
	return f.drain(false)
}

// Flush drains any buffered non-markup text at end of stream and discards incomplete
// leaked tool-call blocks.
func (f *toolXMLFilter) Flush() string {
	return f.drain(true)
}

func (f *toolXMLFilter) drain(eof bool) string {
	var out strings.Builder
	for len(f.buf) > 0 {
		if f.inBlock {
			lower := asciiLower(f.buf)
			if idx := strings.Index(lower, f.closeTag); idx >= 0 {
				f.buf = f.buf[idx+len(f.closeTag):]
				f.inBlock = false
				f.closeTag = ""
				if !f.emittedAny {
					f.strippedHead = true
				}
				continue
			}
			if eof {
				// Drop truncated/unclosed leaked tool-call block at EOF.
				f.buf = ""
				f.inBlock = false
				f.closeTag = ""
				break
			}
			// Keep only enough tail bytes to match a split closeTag across chunks.
			keep := len(f.closeTag) - 1
			if len(f.buf) > keep {
				f.buf = f.buf[len(f.buf)-keep:]
			}
			break
		}

		// After stripping leading XML tool-call tags before any visible prose, skip
		// whitespace separators so subsequent stray closers (e.g. "</function> </tool_call>")
		// and leading blank lines do not leave empty space at the top of the reply.
		if f.strippedHead && !f.emittedAny {
			trimmed := strings.TrimLeft(f.buf, " \t\r\n")
			if len(trimmed) == 0 {
				f.buf = ""
				break
			}
			f.buf = trimmed
		}

		lt := strings.IndexByte(f.buf, '<')
		if lt < 0 {
			out.WriteString(f.buf)
			f.emittedAny = true
			f.strippedHead = false
			f.buf = ""
			break
		}
		if lt > 0 {
			out.WriteString(f.buf[:lt])
			f.emittedAny = true
			f.strippedHead = false
			f.buf = f.buf[lt:]
		}

		// f.buf now starts with '<'. Check known block openers and stray closers.
		lower := asciiLower(f.buf)
		matched := false
		for _, spec := range xmlBlockSpecs {
			if strings.HasPrefix(lower, spec.openPrefix) {
				f.buf = f.buf[len(spec.openPrefix):]
				f.inBlock = true
				f.closeTag = spec.closeTag
				matched = true
				break
			}
		}
		if matched {
			continue
		}
		for _, closer := range xmlStrayClosers {
			if strings.HasPrefix(lower, closer) {
				f.buf = f.buf[len(closer):]
				if !f.emittedAny {
					f.strippedHead = true
				}
				matched = true
				break
			}
		}
		if matched {
			continue
		}

		// Could the current prefix still complete a known tag in a future chunk?
		if !eof && couldMatchToolXMLTag(lower) {
			break
		}

		// Not a leaked tool XML tag (e.g. "< 50", "<div>"): emit '<' and continue.
		out.WriteByte('<')
		f.emittedAny = true
		f.strippedHead = false
		f.buf = f.buf[1:]
	}
	return out.String()
}

func couldMatchToolXMLTag(lower string) bool {
	for _, spec := range xmlBlockSpecs {
		if strings.HasPrefix(spec.openPrefix, lower) {
			return true
		}
	}
	for _, closer := range xmlStrayClosers {
		if strings.HasPrefix(closer, lower) {
			return true
		}
	}
	return false
}
