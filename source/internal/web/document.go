package web

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// Block limits. A block is one paragraph, list item, table cell or heading of a page.
const (
	// softBlockBytes is the size after which a block ends at the next sentence end.
	softBlockBytes = 1200
	// maxBlockBytes is the size after which a block ends at the next space.
	maxBlockBytes = 2400
	// hardBlockBytes is the size at which a block with no space ends mid-word.
	hardBlockBytes = 4000
	// maxTitleTextBytes caps the page title from <title>.
	maxTitleTextBytes = 300
)

// Block is one readable unit of a page. Level is 1 to 6 for a heading and 0 for any other
// block. Text holds no newline: the extractor folds all whitespace to single spaces.
type Block struct {
	Level int    `json:"h,omitempty"`
	Text  string `json:"t"`
}

// Document is the visible text of a page split into blocks. The blocks joined with one
// newline each are at most MaxTextBytes bytes; Truncated says text was cut at that size.
type Document struct {
	Title     string
	Blocks    []Block
	Truncated bool
}

// Bytes is the size of the blocks joined with one newline each.
func (d Document) Bytes() int { return blocksBytes(d.Blocks) }

func blocksBytes(blocks []Block) int {
	n := 0
	for i, b := range blocks {
		if i > 0 {
			n++
		}
		n += len(b.Text)
	}
	return n
}

// Lines returns the block texts joined with one newline each, the form one privacy screen
// pass reads. A block holds no newline, so line i is block i.
func (d Document) Lines() string {
	parts := make([]string, len(d.Blocks))
	for i, b := range d.Blocks {
		parts[i] = b.Text
	}
	return strings.Join(parts, "\n")
}

// EncodeLines returns the blocks as one text for one privacy screen pass: one line per
// block, and a heading line starts with a tab, its level digit and a tab. Block text holds
// no tab or newline (the extractor folds whitespace to spaces), so a page cannot forge a
// heading line, and the digit ends any run of words that a screen rule reads across lines.
func (d Document) EncodeLines() string {
	var b strings.Builder
	for i, blk := range d.Blocks {
		if i > 0 {
			b.WriteByte('\n')
		}
		if blk.Level > 0 {
			b.WriteByte('\t')
			b.WriteByte(byte('0' + blk.Level))
			b.WriteByte('\t')
		}
		b.WriteString(blk.Text)
	}
	return b.String()
}

// DecodeLines reads blocks back from screened EncodeLines text. Each line is read on its
// own, so a screen that replaced text across lines leaves one merged block, never text
// moved into another block.
func DecodeLines(screened string) []Block {
	var out []Block
	for _, line := range strings.Split(screened, "\n") {
		level := 0
		if len(line) >= 3 && line[0] == '\t' && line[1] >= '1' && line[1] <= '6' && line[2] == '\t' {
			level, line = int(line[1]-'0'), line[3:]
		}
		line = strings.Join(strings.Fields(line), " ")
		if line != "" {
			out = append(out, Block{Level: level, Text: line})
		}
	}
	return out
}

// maxShellText is the most visible text, in bytes, that a page may show and still count
// as an app shell whose embedded data (data.go) is read.
const maxShellText = 512

// ReadableTypes are the media types a fetch reads. Many docs sites serve Markdown.
var ReadableTypes = map[string]bool{"text/html": true, "text/plain": true, "text/markdown": true, "text/x-markdown": true}

// ExtractDocument is ExtractDocumentAt with no base URL, so relative links are dropped.
func ExtractDocument(body []byte, contentType string) (Document, error) {
	return ExtractDocumentAt(body, contentType, nil)
}

// ExtractDocumentAt extracts the visible text of a text/html, text/plain or Markdown body
// as blocks, with the hidden-content rules of ExtractText. Headings h1 to h6 become heading
// blocks; every other tag that separates words in ExtractText ends a block. The <title>
// text goes to Title and is not a block. A link keeps its http or https address, made
// absolute against base, as "text (URL)", so the page screen gives it an [EXT_URL_N]
// handle (DA-67). On a page that shows at most maxShellText bytes of text, an app shell,
// the page's embedded data (JSON blocks and a Next.js payload, never its program code)
// follows as blocks under a "Page data" heading (data.go). A text/plain body
// splits into blocks at blank lines; a Markdown body also at each heading line.
func ExtractDocumentAt(body []byte, contentType string, base *url.URL) (Document, error) {
	mt, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return Document{}, fmt.Errorf("web: bad content type %q: %w", contentType, err)
	}
	w := docWriter{limit: MaxTextBytes, base: base}
	switch mt {
	case "text/plain":
		text := strings.ReplaceAll(strings.ToValidUTF8(string(body), ""), "\r\n", "\n")
		for _, para := range strings.Split(text, "\n\n") {
			if w.truncated {
				break
			}
			w.text([]byte(para))
			w.endBlock()
		}
	case "text/markdown", "text/x-markdown":
		// Markdown may hold raw HTML, which a rendered page hides when it is a comment or a
		// hidden element; those are dropped as on an HTML page, and other tags are removed.
		visible, err := visibleMarkdown(body)
		if err != nil {
			return Document{}, err
		}
		w.markdown(strings.ReplaceAll(visible, "\r\n", "\n"))
	case "text/html":
		w.data.base = base
		if err := walkHTML(body, &w); err != nil {
			return Document{}, err
		}
		w.endBlock()
		// Embedded data is read only from a page that shows almost no text of its own: an
		// app shell that draws its content in the browser. A page that already shows its
		// content keeps its data scripts out of the reading, since a person never sees
		// them and a page could hide instructions there.
		if blocksBytes(w.blocks) <= maxShellText {
			w.pageData(w.data.lines(MaxTextBytes))
		}
	default:
		return Document{}, fmt.Errorf("web: unsupported content type %q", mt)
	}
	return Document{Title: strings.TrimSpace(w.title.String()), Blocks: w.blocks, Truncated: w.truncated}, nil
}

// markdown splits a Markdown body into blocks: a heading line (# to ######) is a heading
// block, and other lines join into paragraphs that end at a blank line. A # inside a fenced
// code block is text.
func (w *docWriter) markdown(text string) {
	fenced := false
	for _, line := range strings.Split(text, "\n") {
		if w.truncated {
			return
		}
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			fenced = !fenced
		}
		if !fenced {
			if level, title, ok := markdownHeading(trimmed); ok {
				w.endBlock()
				w.level = level
				w.text([]byte(title))
				w.endBlock()
				continue
			}
		}
		if trimmed == "" {
			w.endBlock()
			continue
		}
		w.space = true
		w.text([]byte(line))
	}
	w.endBlock()
}

// visibleMarkdown returns the text of a Markdown body without its HTML comments, hidden
// elements, scripts and other raw-text elements, without the tags of raw HTML, and
// without link reference definitions. Code keeps its text: fenced code blocks and code
// spans are escaped, so HTML inside them is shown, not run. The whole body is then read as
// one HTML stream, so code inside an open hidden element, comment or script stays hidden,
// as it does on the rendered page. Line breaks stay, so the Markdown structure survives.
func visibleMarkdown(body []byte) (string, error) {
	text := strings.ReplaceAll(strings.ToValidUTF8(string(body), ""), "\r\n", "\n")
	var page strings.Builder
	var prose []string
	inOpenTag := false
	openTagName := ""
	var openTagQuote byte
	fence, inComment, rawTag := "", false, ""
	flush := func() {
		if len(prose) == 0 {
			return
		}
		chunk := escapeCodeSpans(strings.Join(prose, "\n"))
		inComment, rawTag = updateHTMLState(chunk, inComment, rawTag)
		page.WriteString(chunk)
		page.WriteByte('\n')
		prose = prose[:0]
	}
	for _, line := range strings.Split(text, "\n") {
		if fence != "" {
			page.WriteString(html.EscapeString(line))
			page.WriteByte('\n')
			if fenceCloses(line, fence) {
				fence = ""
			}
			continue
		}
		if inOpenTag {
			page.WriteString(line)
			page.WriteByte('\n')
			if rest, closed := scanMultilineTagClose(line, &openTagQuote); closed {
				if openTagName != "" && rawHidden[atom.Lookup([]byte(openTagName))] {
					rawTag = openTagName
				}
				inOpenTag, openTagName, openTagQuote = false, "", 0
				inComment, rawTag = updateHTMLState(rest, inComment, rawTag)
			}
			continue
		}
		if inComment || rawTag != "" {
			// Per CommonMark §4.6 types 1-2, every line through the closing delimiter of a
			// comment or raw-text HTML block is verbatim HTML (never parsed as inline code).
			page.WriteString(line)
			page.WriteByte('\n')
			inComment, rawTag = updateHTMLState(line, inComment, rawTag)
			continue
		}
		inner, interrupted := stripBlockContainers(line)
		if f := fenceOpens(inner); f != "" && !interrupted {
			flush()
			if !inComment && rawTag == "" {
				fence = f
				page.WriteString(html.EscapeString(line))
				page.WriteByte('\n')
				continue
			}
			page.WriteString(line)
			page.WriteByte('\n')
			inComment, rawTag = updateHTMLState(line, inComment, rawTag)
			continue
		}
		if strings.TrimSpace(inner) == "" {
			flush()
			page.WriteString(line)
			page.WriteByte('\n')
			continue
		}
		if startsHTMLBlock(inner) || isSingleLineBlock(inner) {
			flush()
			if inComment || rawTag != "" {
				page.WriteString(line)
				page.WriteByte('\n')
				inComment, rawTag = updateHTMLState(line, inComment, rawTag)
				continue
			}
			if trimmed := strings.TrimLeft(inner, " "); len(inner)-len(trimmed) <= 3 {
				if name, q, ok := startsMultilineTag(trimmed); ok {
					page.WriteString(line)
					page.WriteByte('\n')
					inOpenTag, openTagName, openTagQuote = true, name, q
					continue
				}
			}
			prose = append(prose, line)
			flush()
			continue
		}
		if interrupted {
			flush()
			if inComment || rawTag != "" {
				page.WriteString(line)
				page.WriteByte('\n')
				inComment, rawTag = updateHTMLState(line, inComment, rawTag)
				continue
			}
		}
		prose = append(prose, line)
	}
	flush()
	var v markdownText
	if err := walkHTML([]byte(page.String()), &v); err != nil {
		return "", err
	}
	return dropLinkDefinitions(strings.TrimSuffix(v.b.String(), "\n")), nil
}

// fenceOpens returns the fence of a line that opens a fenced code block, such as "```"
// or "~~~~", indented at most three spaces, or "".
func fenceOpens(line string) string {
	t := strings.TrimLeft(line, " ")
	if len(line)-len(t) > 3 || len(t) < 3 || (t[0] != '`' && t[0] != '~') {
		return ""
	}
	n := 0
	for n < len(t) && t[n] == t[0] {
		n++
	}
	if n < 3 || (t[0] == '`' && strings.Contains(t[n:], "`")) {
		return ""
	}
	return t[:n]
}

// fenceCloses reports a line that closes a block opened by fence: the same character at
// least as many times, with only spaces after it.
func fenceCloses(line, fence string) bool {
	t := strings.TrimLeft(line, " ")
	if len(line)-len(t) > 3 {
		return false
	}
	n := 0
	for n < len(t) && t[n] == fence[0] {
		n++
	}
	return n >= len(fence) && strings.TrimSpace(t[n:]) == ""
}

// stripBlockContainers strips leading CommonMark blockquote (">") and list-item markers
// ("-", "+", "*", "1.", "1)") so paragraph breaks and HTML blocks inside containers flush
// cleanly instead of letting backticks pair across block boundaries.
func stripBlockContainers(line string) (string, bool) {
	s := line
	interrupted := false
	for {
		t := strings.TrimLeft(s, " ")
		if len(s)-len(t) > 3 {
			break
		}
		if strings.HasPrefix(t, ">") {
			interrupted = true
			s = t[1:]
			if strings.HasPrefix(s, " ") || strings.HasPrefix(s, "\t") {
				s = s[1:]
			}
			continue
		}
		if rest, ok := stripListMarker(t); ok {
			interrupted = true
			s = rest
			continue
		}
		break
	}
	return s, interrupted
}

func stripListMarker(t string) (string, bool) {
	if len(t) == 0 {
		return "", false
	}
	if t[0] == '-' || t[0] == '+' || t[0] == '*' {
		if len(t) == 1 {
			return "", true
		}
		if t[1] == ' ' || t[1] == '\t' {
			return t[2:], true
		}
		return "", false
	}
	d := 0
	for d < len(t) && d < 9 && t[d] >= '0' && t[d] <= '9' {
		d++
	}
	if d == 0 || d >= len(t) || (t[d] != '.' && t[d] != ')') {
		return "", false
	}
	if d+1 == len(t) {
		return "", true
	}
	if t[d+1] == ' ' || t[d+1] == '\t' {
		return t[d+2:], true
	}
	return "", false
}

// isSingleLineBlock reports an ATX heading or thematic break line, which interrupts a
// paragraph and cannot carry an unclosed code span onto the next line.
func isSingleLineBlock(line string) bool {
	t := strings.TrimLeft(line, " ")
	if len(line)-len(t) > 3 || len(t) == 0 {
		return false
	}
	if t[0] == '#' {
		n := 0
		for n < len(t) && t[n] == '#' {
			n++
		}
		return n <= 6 && (n == len(t) || t[n] == ' ' || t[n] == '\t')
	}
	if t[0] == '-' || t[0] == '*' || t[0] == '_' {
		ch := t[0]
		count := 0
		for i := 0; i < len(t); i++ {
			switch t[i] {
			case ch:
				count++
			case ' ', '\t':
			default:
				return false
			}
		}
		return count >= 3
	}
	return false
}

// startsHTMLBlock reports a line (indented at most three spaces) that opens or closes an
// HTML comment or HTML tag (including a multiline start tag whose '>' is on a later line),
// so code spans from an earlier paragraph line cannot pair across it.
func startsHTMLBlock(line string) bool {
	t := strings.TrimLeft(line, " ")
	if len(line)-len(t) > 3 || len(t) < 2 || t[0] != '<' {
		return false
	}
	if strings.HasPrefix(t, "<!--") || strings.HasPrefix(t, "<!") || strings.HasPrefix(t, "<?") {
		return true
	}
	if _, _, ok := scanHTMLTag(t, 0); ok {
		return true
	}
	_, _, ok := startsMultilineTag(t)
	return ok
}

// startsMultilineTag reports an HTML start/end tag prefix whose closing '>' is on a later
// line, e.g. "<div\n  hidden>" (CommonMark §4.6 Type 6). It returns the lower-case tag
// name (empty for a closing tag), any open attribute quote state at EOL, and true.
func startsMultilineTag(t string) (string, byte, bool) {
	if len(t) < 2 || t[0] != '<' {
		return "", 0, false
	}
	j := 1
	closing := false
	if t[j] == '/' {
		closing = true
		j++
	}
	if j >= len(t) || !isASCIIAlpha(t[j]) {
		return "", 0, false
	}
	nameStart := j
	j++
	for j < len(t) && (isASCIIAlpha(t[j]) || (t[j] >= '0' && t[j] <= '9') || t[j] == '-') {
		j++
	}
	nameEnd := j
	if j < len(t) && t[j] != ' ' && t[j] != '\t' {
		return "", 0, false
	}
	var quote byte
	if closing {
		for ; j < len(t); j++ {
			if t[j] == '>' {
				return "", 0, false
			}
			if t[j] != ' ' && t[j] != '\t' {
				return "", 0, false
			}
		}
		return "", 0, true
	}
	for ; j < len(t); j++ {
		c := t[j]
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			continue
		}
		if c == '>' {
			return "", 0, false
		}
	}
	return strings.ToLower(t[nameStart:nameEnd]), quote, true
}

// scanMultilineTagClose scans one line of an unclosed HTML opening tag, updating quote.
// If an unquoted '>' closes the tag on this line, it returns the trailing remainder and true.
func scanMultilineTagClose(line string, quote *byte) (string, bool) {
	q := *quote
	for i := 0; i < len(line); i++ {
		c := line[i]
		if q != 0 {
			if c == q {
				q = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			q = c
			continue
		}
		if c == '>' {
			*quote = 0
			return line[i+1:], true
		}
	}
	*quote = q
	return "", false
}

// endOfHTMLComment returns the byte index after the HTML comment starting at s[i:] ("<!--"),
// handling HTML5 abruptly closed empty comments ("<!-->", "<!--->"), or len(s) if unclosed.
func endOfHTMLComment(s string, i int) (int, bool) {
	rest := s[i+4:]
	if strings.HasPrefix(rest, ">") {
		return i + 5, true
	}
	if strings.HasPrefix(rest, "->") {
		return i + 6, true
	}
	if j := strings.Index(rest, "-->"); j >= 0 {
		return i + 4 + j + 3, true
	}
	return len(s), false
}

// findRawEndTag finds the closing tag </rawTag...> in s[i:] (ASCII case-insensitive),
// returning the byte index immediately after its closing '>' and true, or (len(s), false).
func findRawEndTag(s string, i int, rawTag string) (int, bool) {
	for pos := i; pos < len(s); {
		rel := strings.Index(s[pos:], "</")
		if rel < 0 {
			return len(s), false
		}
		k := pos + rel + 2
		if k+len(rawTag) <= len(s) && strings.EqualFold(s[k:k+len(rawTag)], rawTag) {
			after := k + len(rawTag)
			if after < len(s) && (s[after] == '>' || s[after] == '/' || s[after] == ' ' || s[after] == '\t' || s[after] == '\n' || s[after] == '\r' || s[after] == '\f') {
				if gt := strings.IndexByte(s[after:], '>'); gt >= 0 {
					return after + gt + 1, true
				}
			}
		}
		pos = k
	}
	return len(s), false
}

// scanHTMLTag scans an HTML start or end tag starting at s[i] == '<', honoring quoted
// attribute values. On success it returns the byte index after '>', the lower-case name
// if it opens a raw-text hidden element (script, style, noscript, iframe, noembed,
// noframes), and true.
func scanHTMLTag(s string, i int) (int, string, bool) {
	return scanHTMLTagMemo(s, i, nil)
}

func quoteBit(q byte) uint8 {
	switch q {
	case '"':
		return 1 << 1
	case '\'':
		return 1 << 2
	default:
		return 1 << 0
	}
}

// scanHTMLTagMemo is scanHTMLTag with lazy per-byte/per-quote memoization of failed scans
// (allocated only when a scan reaches EOF without an unquoted '>'), keeping callers
// strictly O(len(s)) even on repeated unclosed "<a " or "<a \"" sequences.
func scanHTMLTagMemo(s string, i int, dead *[]uint8) (int, string, bool) {
	if i >= len(s) || s[i] != '<' || i+1 >= len(s) {
		return 0, "", false
	}
	j := i + 1
	closing := false
	if s[j] == '/' {
		closing = true
		j++
	}
	if j >= len(s) || !isASCIIAlpha(s[j]) {
		return 0, "", false
	}
	nameStart := j
	j++
	for j < len(s) && (isASCIIAlpha(s[j]) || (s[j] >= '0' && s[j] <= '9') || s[j] == '-') {
		j++
	}
	tag := strings.ToLower(s[nameStart:j])
	if j >= len(s) {
		return 0, "", false
	}
	if closing {
		for j < len(s) && (s[j] == ' ' || s[j] == '\t' || s[j] == '\n' || s[j] == '\r' || s[j] == '\f') {
			j++
		}
		if j < len(s) && s[j] == '>' {
			return j + 1, "", true
		}
		return 0, "", false
	}
	if s[j] != '>' && s[j] != '/' && s[j] != ' ' && s[j] != '\t' && s[j] != '\n' && s[j] != '\r' && s[j] != '\f' {
		return 0, "", false
	}
	attrStart := j
	var quote byte
	for j < len(s) {
		if dead != nil && *dead != nil && (*dead)[j]&quoteBit(quote) != 0 {
			break
		}
		c := s[j]
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			j++
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			j++
			continue
		}
		if c == '>' {
			rt := ""
			if rawHidden[atom.Lookup([]byte(tag))] {
				rt = tag
			}
			return j + 1, rt, true
		}
		j++
	}
	if dead != nil {
		if *dead == nil {
			*dead = make([]uint8, len(s))
		}
		q := byte(0)
		for p := attrStart; p < len(s); p++ {
			bit := quoteBit(q)
			if (*dead)[p]&bit != 0 {
				break
			}
			(*dead)[p] |= bit
			c := s[p]
			if q != 0 {
				if c == q {
					q = 0
				}
			} else if c == '"' || c == '\'' {
				q = c
			}
		}
	}
	return 0, "", false
}

func isASCIIAlpha(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// updateHTMLState tracks whether an HTML comment or raw-text element remains open after s.
func updateHTMLState(s string, inComment bool, rawTag string) (bool, string) {
	var dead []uint8
	for i := 0; i < len(s); {
		if inComment {
			j := strings.Index(s[i:], "-->")
			if j < 0 {
				return true, ""
			}
			i += j + 3
			inComment = false
			continue
		}
		if rawTag != "" {
			end, ok := findRawEndTag(s, i, rawTag)
			if !ok {
				return false, rawTag
			}
			i = end
			rawTag = ""
			continue
		}
		rel := strings.IndexByte(s[i:], '<')
		if rel < 0 {
			return false, ""
		}
		i += rel
		if strings.HasPrefix(s[i:], "<!--") {
			end, closed := endOfHTMLComment(s, i)
			if !closed {
				return true, ""
			}
			i = end
			continue
		}
		if end, rt, ok := scanHTMLTagMemo(s, i, &dead); ok {
			i = end
			rawTag = rt
			continue
		}
		i++
	}
	return inComment, rawTag
}

// escapeCodeSpans escapes the HTML of each code span within a single Markdown block,
// skipping HTML comments, raw-text elements, and HTML tags (including backticks inside
// quoted attributes) so markup cannot be escaped by pairing backticks into or out of it.
// It runs in linear time.
func escapeCodeSpans(s string) string {
	if !strings.Contains(s, "`") {
		return s
	}
	type run struct{ start, end int }
	var runs []run
	byLen := map[int][]int{}
	runAt := map[int]int{}
	for i := 0; i < len(s); {
		if s[i] != '`' {
			i++
			continue
		}
		j := i
		for j < len(s) && s[j] == '`' {
			j++
		}
		idx := len(runs)
		runAt[i] = idx
		byLen[j-i] = append(byLen[j-i], idx)
		runs = append(runs, run{i, j})
		i = j
	}
	next := map[int]int{}
	var dead []uint8
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if strings.HasPrefix(s[i:], "<!--") {
			end, _ := endOfHTMLComment(s, i)
			b.WriteString(s[i:end])
			i = end
			continue
		}
		if s[i] == '<' {
			if end, rt, ok := scanHTMLTagMemo(s, i, &dead); ok {
				if rt != "" {
					end, _ = findRawEndTag(s, end, rt)
				}
				b.WriteString(s[i:end])
				i = end
				continue
			}
		}
		if s[i] == '`' {
			k := runAt[i]
			r := runs[k]
			n := r.end - r.start
			same := byLen[n]
			for next[n] < len(same) && same[next[n]] <= k {
				next[n]++
			}
			if next[n] < len(same) {
				closing := runs[same[next[n]]]
				next[n]++
				b.WriteString(html.EscapeString(s[r.start:closing.end]))
				i = closing.end
				continue
			}
			b.WriteString(s[r.start:r.end])
			i = r.end
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

var (
	// linkDefinitionRe matches a Markdown link reference definition, such as
	// "[docs]: https://example.org" or the comment idiom "[//]: # (note)". A rendered page
	// shows nothing for it, so its text is not page text.
	linkDefinitionRe = regexp.MustCompile(`^ {0,3}\[[^\]]+\]:[ \t]*(?:<[^>]*>|\S+)(?:[ \t]+(?:"[^"]*"|'[^']*'|\([^)]*\)))?[ \t]*$`)
	// linkTitleRe matches a definition's title on the line after it.
	linkTitleRe = regexp.MustCompile(`^[ \t]*(?:"[^"]*"|'[^']*'|\([^)]*\))[ \t]*$`)
)

// dropLinkDefinitions removes link reference definitions outside fenced code blocks, with
// a title on the next line. A definition cannot interrupt a paragraph: right under a
// paragraph line it is paragraph text, which the page shows.
func dropLinkDefinitions(text string) string {
	lines := strings.Split(text, "\n")
	out := lines[:0]
	fence := ""
	paragraph, dropped := false, false
	for _, line := range lines {
		switch {
		case fence != "":
			if fenceCloses(line, fence) {
				fence = ""
			}
		case fenceOpens(line) != "":
			fence, paragraph = fenceOpens(line), false
		case !paragraph && linkDefinitionRe.MatchString(line):
			dropped = true
			continue
		case dropped && linkTitleRe.MatchString(line):
			dropped = false
			continue
		default:
			t := strings.TrimSpace(line)
			paragraph = t != "" && !strings.HasPrefix(t, "#")
		}
		dropped = false
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// markdownText collects the visible text tokens of a Markdown body as they are.
type markdownText struct{ b strings.Builder }

func (m *markdownText) text(p []byte)                                 { m.b.Write(p) }
func (m *markdownText) tag(atom.Atom, []byte, html.TokenType, []attr) {}
func (m *markdownText) script(string, []byte)                         {}
func (m *markdownText) done() bool                                    { return m.b.Len() > maxBody }

// markdownHeading reads an ATX heading line.
func markdownHeading(line string) (int, string, bool) {
	level := 0
	for level < len(line) && line[level] == '#' {
		level++
	}
	if level == 0 || level > 6 || level >= len(line) || line[level] != ' ' {
		return 0, "", false
	}
	title := strings.TrimSpace(strings.TrimRight(strings.TrimSpace(line[level+1:]), "#"))
	return level, title, title != ""
}

// pageData writes the page's data lines under a "Page data" heading, one block each. Lines
// are grouped by the outermost name they are in ("Ethereum Sepolia › Contracts › Pool ›
// address: …" is in "Ethereum Sepolia"), each group under a heading of its own in the order
// the groups first appear, so the outline lists them and a section read reaches one. Lines
// in no named object come first.
func (w *docWriter) pageData(lines []string) {
	if len(lines) == 0 {
		return
	}
	var order []string
	groups := map[string][]string{}
	for _, line := range lines {
		group, _, ok := strings.Cut(line, dataCrumbSep)
		if !ok {
			group = ""
		}
		if _, seen := groups[group]; !seen {
			order = append(order, group)
		}
		groups[group] = append(groups[group], line)
	}
	w.endBlock()
	w.level = 1
	w.text([]byte(pageDataTitle))
	w.endBlock()
	write := func(lines []string) {
		for _, line := range lines {
			if w.truncated {
				return
			}
			w.text([]byte(line))
			w.endBlock()
		}
	}
	write(groups[""])
	for _, g := range order {
		if g == "" || w.truncated {
			continue
		}
		w.level = 2
		w.text([]byte(g))
		w.endBlock()
		write(groups[g])
	}
}

// htmlVisitor receives the visible content of an HTML body from walkHTML.
type htmlVisitor interface {
	// text is a text token outside every hidden element.
	text(p []byte)
	// tag is a start, self-closing or end tag outside every hidden element, with its
	// attributes.
	tag(a atom.Atom, name []byte, tt html.TokenType, attrs []attr)
	// script is the text of an inline <script> outside every hidden element: kind is
	// "json" for a JSON data block and "code" for any other inline script.
	script(kind string, text []byte)
	// done stops the walk.
	done() bool
}

// walkHTML tokenizes body in linear time and passes every visible text token and tag to v.
// It drops script, style, noscript, template, svg, iframe, noembed and noframes content,
// comments, attributes, and elements hidden by the hidden attribute, aria-hidden="true",
// an inline style that hides text (isHidingStyle), or a rule of the page's <style>
// elements that hides it (styleSheet in css.go).
func walkHTML(body []byte, v htmlVisitor) error {
	z := html.NewTokenizer(bytes.NewReader(body))

	// rawTag tracks an open raw-text hidden tag (script, style, noscript, iframe,
	// noembed, noframes) until its matching end tag. templates and svgs count
	// nested template/svg elements. off/hiddenDepth track an element hidden by
	// markup attributes (hidden, aria-hidden="true", or hiding inline style)
	// until its matching end tag or EOF.
	var rawTag atom.Atom
	// sheet holds what the page's <style> rules do, read in a first pass so a rule after
	// an element applies to it too.
	sheet := collectStyleSheet(body)
	templates, svgs := 0, 0
	off, hiddenDepth := "", 0
	// outer and outerPos track open ancestor elements and their stack indices outside the
	// hidden element so stray end tags cannot close a hidden element early (in O(1) time).
	var outer []string
	outerPos := map[string][]int{}
	// inner counts the elements open inside the hidden element, by tag name, so that an
	// end tag that HTML leaves out can be told from one inside it (endsHidden).
	var inner map[string]int
	// scriptKind says what the open <script> holds: "json" data, "code" (which may be a
	// Next.js data push), or "" for an external script or another script type.
	scriptKind := ""

	for !v.done() {
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			if err := z.Err(); !errors.Is(err, io.EOF) {
				return err
			}
			return nil
		case html.TextToken:
			visible := templates == 0 && svgs == 0 && hiddenDepth == 0
			switch {
			case rawTag == 0 && visible:
				v.text(z.Text())
			case rawTag == atom.Script && scriptKind != "" && visible:
				v.script(scriptKind, z.Text())
			}
			continue
		case html.StartTagToken, html.SelfClosingTagToken, html.EndTagToken:
		default:
			continue
		}

		name, hasAttrs := z.TagName()
		a := atom.Lookup(name)
		var attrs []attr
		if hasAttrs {
			attrs = readAttrs(z)
		}
		tagName := string(name)
		// HTML browsers ignore the trailing slash on non-void HTML elements
		// such as "<div/>" or "<script/>". Foreign <svg/> is self-closing.
		opens := tt != html.EndTagToken && !voidElements[a]

		// A hidden <li>, <p>, <td> or other element whose end tag HTML may leave out ends at
		// a sibling or at an actually open parent's end, as in a browser; that tag is then
		// read as usual.
		if hiddenDepth > 0 && rawTag == 0 && templates == 0 && svgs == 0 && endsHidden(off, tagName, tt, inner, outerPos) {
			off, hiddenDepth, inner = "", 0, nil
		}

		switch {
		case rawTag != 0:
			if tt == html.EndTagToken && a == rawTag {
				rawTag = 0
			}
		case a == atom.Template && tt == html.EndTagToken:
			if templates > 0 {
				templates--
			}
		case a == atom.Template && tt != html.EndTagToken:
			templates++
		case a == atom.Svg && tt == html.EndTagToken:
			if svgs > 0 {
				svgs--
			}
		case a == atom.Svg && tt == html.StartTagToken:
			svgs++
		case a == atom.Svg && tt == html.SelfClosingTagToken:
			// Self-closing <svg/> has no inner text.
		case rawHidden[a] && tt != html.EndTagToken:
			rawTag = a
			if a == atom.Script {
				scriptKind = scriptKindOf(attrs)
				// A script the markup hides is not read as page data either.
				if hiddenBy(tagName, attrs, sheet) {
					scriptKind = ""
				}
			}
		case templates > 0 || svgs > 0:
		case hiddenDepth > 0:
			inScope := false
			if e, ok := impliedEnds[off]; ok {
				inScope = hasOpenScope(e, inner)
			}
			switch {
			case tagName == off && opens && !inScope:
				hiddenDepth++
			case tagName == off && tt == html.EndTagToken && !inScope:
				hiddenDepth--
				if hiddenDepth == 0 {
					off, inner = "", nil
				}
			case opens:
				inner[tagName]++
			case tt == html.EndTagToken && inner[tagName] > 0:
				inner[tagName]--
			}
		case opens && hiddenBy(tagName, attrs, sheet):
			outer = closeImpliedOuter(outer, outerPos, tagName)
			off, hiddenDepth, inner = tagName, 1, map[string]int{}
		default:
			if tt == html.EndTagToken {
				outer = popOuterTag(outer, outerPos, tagName)
			} else {
				outer = closeImpliedOuter(outer, outerPos, tagName)
				if opens && trackedOuterTag[tagName] {
					outerPos[tagName] = append(outerPos[tagName], len(outer))
					outer = append(outer, tagName)
				}
			}
			v.tag(a, name, tt, attrs)
		}
	}
	return nil
}

// impliedEnd says what ends an element whose end tag HTML may leave out: the start tag of
// a sibling, unless a container in scopes is open inside the element, or the end tag of
// an open ancestor in parents that was not opened inside it and lies inside endScopes
// (defaulting to scopes when endScopes is empty).
type impliedEnd struct{ siblings, scopes, endScopes, parents []string }

var impliedEnds = func() map[string]impliedEnd {
	list := []string{"ul", "ol", "menu"}
	table := []string{"table"}
	sections := []string{"tbody", "thead", "tfoot"}
	cells := []string{"td", "th"}
	cat := func(lists ...[]string) []string { return slices.Concat(lists...) }
	blocks := []string{"address", "article", "aside", "blockquote", "details", "dialog", "div", "dl", "fieldset",
		"figcaption", "figure", "footer", "form", "h1", "h2", "h3", "h4", "h5", "h6", "header", "hgroup", "hr",
		"main", "menu", "nav", "ol", "p", "pre", "section", "table", "ul"}
	return map[string]impliedEnd{
		"li":       {siblings: []string{"li"}, scopes: list, parents: list},
		"dt":       {siblings: []string{"dt", "dd"}, scopes: []string{"dl"}, parents: []string{"dl"}},
		"dd":       {siblings: []string{"dt", "dd"}, scopes: []string{"dl"}, parents: []string{"dl"}},
		"option":   {siblings: []string{"option", "optgroup"}, parents: []string{"select", "datalist", "optgroup"}},
		"optgroup": {siblings: []string{"optgroup"}, parents: []string{"select"}},
		"tr":       {siblings: cat([]string{"tr"}, sections), scopes: table, parents: cat(table, sections)},
		"td":       {siblings: cat(cells, []string{"tr"}, sections), scopes: table, parents: cat([]string{"tr"}, table, sections)},
		"th":       {siblings: cat(cells, []string{"tr"}, sections), scopes: table, parents: cat([]string{"tr"}, table, sections)},
		"tbody":    {siblings: sections, scopes: table, parents: table},
		"thead":    {siblings: sections, scopes: table, parents: table},
		"tfoot":    {siblings: sections, scopes: table, parents: table},
		"p": {
			siblings:  blocks,
			endScopes: []string{"table", "td", "th", "caption", "object", "marquee", "applet"},
			parents:   cat(blocks, []string{"li", "dd", "td", "th", "main", "body", "html"}),
		},
	}
}()

// trackedOuterTag lists the elements tracked on walkHTML's outer ancestor stack: every
// implied-end element, parent, or scope barrier in impliedEnds.
var trackedOuterTag = func() map[string]bool {
	m := map[string]bool{}
	for tag, e := range impliedEnds {
		m[tag] = true
		for _, p := range e.parents {
			m[p] = true
		}
		for _, s := range e.scopes {
			m[s] = true
		}
		for _, s := range e.endScopes {
			m[s] = true
		}
	}
	return m
}()

func hasOpenScope(e impliedEnd, inner map[string]int) bool {
	for _, s := range e.scopes {
		if inner[s] > 0 {
			return true
		}
	}
	return false
}

func topPos(outerPos map[string][]int, tag string) int {
	if s := outerPos[tag]; len(s) > 0 {
		return s[len(s)-1]
	}
	return -1
}

// outerHasParent reports in O(1) time whether name is an open ancestor on outer within
// off's enclosing HTML5 scope, or an HTML5 implicit <tbody> created by <tr> directly
// inside <table>.
func outerHasParent(e impliedEnd, name string, outerPos map[string][]int) bool {
	barriers := e.endScopes
	if len(barriers) == 0 {
		barriers = e.scopes
	}
	maxBarrier := -1
	for _, b := range barriers {
		if p := topPos(outerPos, b); p > maxBarrier {
			maxBarrier = p
		}
	}
	if p := topPos(outerPos, name); p >= 0 && p >= maxBarrier {
		return true
	}
	if name == "tbody" {
		tbl := topPos(outerPos, "table")
		return tbl >= 0 && tbl >= maxBarrier && topPos(outerPos, "tr") > tbl && topPos(outerPos, "thead") < tbl && topPos(outerPos, "tfoot") < tbl
	}
	return false
}

// closeImpliedOuter pops top-of-stack elements whose omitted end tag is closed by startTag.
func closeImpliedOuter(outer []string, outerPos map[string][]int, startTag string) []string {
	for len(outer) > 0 {
		top := outer[len(outer)-1]
		e, ok := impliedEnds[top]
		if !ok || !slices.Contains(e.siblings, startTag) {
			break
		}
		s := outerPos[top]
		outerPos[top] = s[:len(s)-1]
		outer = outer[:len(outer)-1]
	}
	return outer
}

// popOuterTag closes the nearest matching open element on outer (and any unclosed children
// above it), ignoring stray end tags that match nothing on the stack in O(1).
func popOuterTag(outer []string, outerPos map[string][]int, endTag string) []string {
	if len(outerPos[endTag]) == 0 {
		return outer
	}
	for i := len(outer) - 1; i >= 0; i-- {
		t := outer[i]
		s := outerPos[t]
		outerPos[t] = s[:len(s)-1]
		if t == endTag {
			return outer[:i]
		}
	}
	return outer[:0]
}

// endsHidden reports a tag that ends the hidden element off without off's own end tag
// (impliedEnd). inner counts the elements open inside off; outerPos indexes the open
// ancestor stack.
func endsHidden(off, name string, tt html.TokenType, inner map[string]int, outerPos map[string][]int) bool {
	e, ok := impliedEnds[off]
	if !ok || hasOpenScope(e, inner) {
		return false
	}
	if tt == html.EndTagToken {
		return name != off && slices.Contains(e.parents, name) && inner[name] == 0 && outerHasParent(e, name, outerPos)
	}
	return slices.Contains(e.siblings, name)
}

// headingLevel returns 1 to 6 for h1 to h6 and 0 for any other tag.
func headingLevel(a atom.Atom) int {
	switch a {
	case atom.H1:
		return 1
	case atom.H2:
		return 2
	case atom.H3:
		return 3
	case atom.H4:
		return 4
	case atom.H5:
		return 5
	case atom.H6:
		return 6
	}
	return 0
}

// docWriter builds blocks under a byte limit that counts one newline between blocks.
type docWriter struct {
	base *url.URL
	// link is the address of the open <a>, written after its text when it closes.
	link      string
	data      pageData
	blocks    []Block
	cur       strings.Builder
	level     int
	space     bool
	total     int
	limit     int
	truncated bool
	inTitle   bool
	title     strings.Builder
}

func (w *docWriter) done() bool { return w.truncated }

func (w *docWriter) tag(a atom.Atom, name []byte, tt html.TokenType, attrs []attr) {
	if a == atom.Title {
		w.inTitle = tt == html.StartTagToken
		return
	}
	if a == atom.A {
		switch {
		case tt == html.StartTagToken:
			w.link = linkAddress(attrs, w.base)
		case tt == html.EndTagToken && w.link != "":
			w.space = true
			w.text([]byte("(" + w.link + ")"))
			w.link = ""
		}
	}
	if inline[string(name)] {
		return
	}
	w.endBlock()
	if lv := headingLevel(a); lv > 0 && tt == html.StartTagToken {
		w.level = lv
	}
}

func (w *docWriter) script(kind string, text []byte) { w.data.script(kind, string(text)) }

func (w *docWriter) text(p []byte) {
	if w.inTitle {
		w.titleText(p)
		return
	}
	for len(p) > 0 && !w.truncated {
		r, size := utf8.DecodeRune(p)
		p = p[size:]
		if r == utf8.RuneError && size == 1 {
			continue
		}
		switch {
		case unicode.IsSpace(r):
			w.space = true
		case unicode.IsControl(r):
		default:
			w.put(r)
		}
	}
}

func (w *docWriter) titleText(p []byte) {
	for _, r := range string(bytes.ToValidUTF8(p, nil)) {
		if unicode.IsControl(r) {
			r = ' '
		}
		if unicode.IsSpace(r) {
			if w.title.Len() > 0 && !strings.HasSuffix(w.title.String(), " ") {
				w.title.WriteByte(' ')
			}
			continue
		}
		if w.title.Len()+utf8.RuneLen(r) > maxTitleTextBytes {
			return
		}
		w.title.WriteRune(r)
	}
}

// put adds one visible rune. A long block ends at a sentence end past softBlockBytes, at a
// space past maxBlockBytes, or mid-word at hardBlockBytes, so every block stays readable in
// one chunk.
func (w *docWriter) put(r rune) {
	n := w.cur.Len()
	if n > 0 && w.space {
		last := w.cur.String()[n-1]
		if n >= maxBlockBytes || (n >= softBlockBytes && (last == '.' || last == '!' || last == '?')) {
			w.flush()
			n = 0
		}
	}
	if n >= hardBlockBytes {
		w.flush()
		n = 0
	}
	sep := 0
	switch {
	case n == 0 && len(w.blocks) > 0:
		sep = 1 // the newline before this block
	case n > 0 && w.space:
		sep = 1
	}
	if w.total+sep+utf8.RuneLen(r) > w.limit {
		w.truncated = true
		return
	}
	if n > 0 && w.space {
		w.cur.WriteByte(' ')
	}
	w.cur.WriteRune(r)
	w.total += sep + utf8.RuneLen(r)
	w.space = false
}

// flush closes the open block, if it holds text, and keeps its level, so a heading that
// the size rule splits stays a heading in every part.
func (w *docWriter) flush() {
	if w.cur.Len() > 0 {
		w.blocks = append(w.blocks, Block{Level: w.level, Text: w.cur.String()})
		w.cur.Reset()
	}
	w.space = false
}

// endBlock closes the open block at a tag that separates blocks. Text after it is a
// paragraph until the next heading starts.
func (w *docWriter) endBlock() {
	w.flush()
	w.level = 0
}

// attr is one attribute of a tag.
type attr struct{ key, val string }

// readAttrs reads the current tag's attributes once, for every check that needs them.
func readAttrs(z *html.Tokenizer) []attr {
	var out []attr
	for more := true; more; {
		var key, val []byte
		key, val, more = z.TagAttr()
		out = append(out, attr{string(key), string(val)})
	}
	return out
}

// linkAddress returns an <a>'s href made absolute against base, or "" for a link that is
// not http or https, or that is relative with no base.
func linkAddress(attrs []attr, base *url.URL) string {
	for _, at := range attrs {
		if at.key == "href" {
			return absoluteURL(strings.TrimSpace(at.val), base)
		}
	}
	return ""
}

// absoluteURL resolves ref against base and keeps it only when it is http or https and
// short enough to be a link, without its fragment.
func absoluteURL(ref string, base *url.URL) string {
	if ref == "" || len(ref) > 2048 || strings.HasPrefix(ref, "#") {
		return ""
	}
	u, err := url.Parse(ref)
	if err != nil {
		return ""
	}
	if !u.IsAbs() {
		if base == nil {
			return ""
		}
		u = base.ResolveReference(u)
	}
	if u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
		return ""
	}
	u.Fragment, u.RawFragment = "", ""
	return u.String()
}

// scriptKindOf reads a <script> tag: "json" for a JSON data block, "code" for an inline
// script, and "" for one that loads a file or holds another type.
func scriptKindOf(attrs []attr) string {
	kind := "code"
	for _, at := range attrs {
		switch at.key {
		case "src":
			return ""
		case "type":
			switch strings.ToLower(strings.TrimSpace(at.val)) {
			case "application/json", "application/ld+json":
				kind = "json"
			case "", "text/javascript", "module":
			default:
				return ""
			}
		}
	}
	return kind
}

// Batches splits blocks into runs of whole blocks whose EncodeLines text is at most maxBytes
// each, so a page longer than one pass of the privacy screen is screened in several passes.
// A block longer than maxBytes is a batch of its own.
func Batches(blocks []Block, maxBytes int) [][]Block {
	var out [][]Block
	start, size := 0, 0
	for i, b := range blocks {
		n := len(b.Text)
		if b.Level > 0 {
			n += 3
		}
		if i > start {
			n++ // the newline before this block
		}
		if i > start && size+n > maxBytes {
			out = append(out, blocks[start:i])
			start, size = i, 0
			n = len(b.Text)
			if b.Level > 0 {
				n += 3
			}
		}
		size += n
	}
	if start < len(blocks) {
		out = append(out, blocks[start:])
	}
	return out
}
