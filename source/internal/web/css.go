package web

import (
	"bytes"
	"errors"
	"io"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// This file decides which elements of a page hide their text from the person, as a browser
// would apply the page's styles (VHA-018). A page can hide instructions from the person and
// still have them read, so hidden text is never page text. The rules lean towards reading
// text when a style may or may not apply, so a page keeps its visible content.

// hiddenByAttr reports whether markup hides an element by its own attributes: hidden,
// aria-hidden="true", or an inline style that hides its text (hidingDecls).
func hiddenByAttr(attrs []attr) bool { return hiddenBy("", attrs, nil) }

// hiddenBy is hiddenByAttr that also applies the page's stylesheet: an element that a rule
// of sheet hides is hidden unless its own inline style or another of its classes shows it.
// The html and body elements never count as hidden: pages hide them until a script has
// loaded ("body{opacity:0}"), and a page that hides all of itself has no visible text that
// hidden text could differ from.
func hiddenBy(tag string, attrs []attr, sheet *styleSheet) bool {
	if t := strings.ToLower(tag); t == "html" || t == "body" {
		return false
	}
	var inline map[string]string
	var classes, id string
	for _, at := range attrs {
		switch at.key {
		case "hidden":
			return true
		case "aria-hidden":
			if strings.EqualFold(strings.TrimSpace(at.val), "true") {
				return true
			}
		case "style":
			inline = cssDecls(at.val)
		case "class":
			classes = at.val
		case "id":
			id = strings.TrimSpace(at.val)
		}
	}
	if inline != nil && hidingDecls(inline, true) {
		return true
	}
	if sheet == nil || (inline != nil && revealingDecls(inline)) {
		return false
	}
	return sheet.hides(strings.ToLower(tag), strings.Fields(classes), id)
}

// stripCSSImportant removes an optional trailing CSS "!important" priority flag,
// allowing arbitrary CSS whitespace between "!" and "important".
func stripCSSImportant(value string) string {
	v := strings.ToLower(strings.TrimSpace(value))
	if strings.HasSuffix(v, "important") {
		head := strings.TrimSpace(v[:len(v)-len("important")])
		if strings.HasSuffix(head, "!") {
			return strings.TrimSpace(head[:len(head)-1])
		}
	}
	return v
}

// stripCSSComments removes CSS /* ... */ comments in linear time. An unclosed comment
// runs to the end, as in a browser.
func stripCSSComments(css string) string {
	if !strings.Contains(css, "/*") {
		return css
	}
	var b strings.Builder
	b.Grow(len(css))
	for {
		start := strings.Index(css, "/*")
		if start < 0 {
			b.WriteString(css)
			break
		}
		b.WriteString(css[:start])
		end := strings.Index(css[start+2:], "*/")
		if end < 0 {
			break
		}
		css = css[start+2+end+2:]
	}
	return b.String()
}

// cssUnescape decodes CSS escapes as a browser does before it matches a property name or
// keyword: `\69` or `\000069 ` is "i", `\n` is "n", and a backslash before a line
// break is dropped. So `d\69splay:none` is "display:none".
func cssUnescape(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c != '\\' {
			b.WriteByte(c)
			continue
		}
		i++
		if i >= len(s) {
			break
		}
		j := i
		for j < len(s) && j-i < 6 && isHexDigit(s[j]) {
			j++
		}
		if j > i {
			n, _ := strconv.ParseUint(s[i:j], 16, 32)
			r := rune(n)
			if n == 0 || n > unicode.MaxRune || (r >= 0xD800 && r <= 0xDFFF) {
				r = utf8.RuneError
			}
			b.WriteRune(r)
			// One whitespace character after a hex escape belongs to the escape.
			if j < len(s) && strings.IndexByte(" \t\n\r\f", s[j]) >= 0 {
				j++
			}
			i = j - 1
			continue
		}
		switch s[i] {
		case '\n', '\r', '\f':
			// An escaped line break is a line continuation.
		default:
			r, size := utf8.DecodeRuneInString(s[i:])
			b.WriteRune(r)
			i += size - 1
		}
	}
	return b.String()
}

func isHexDigit(c byte) bool {
	return ('0' <= c && c <= '9') || ('a' <= c && c <= 'f') || ('A' <= c && c <= 'F')
}

// cssDecls parses a declaration block into lower-case property names and values, with
// comments, escapes and a trailing !important removed. A later declaration of the same
// property wins, as in a browser.
func cssDecls(block string) map[string]string {
	out := map[string]string{}
	for _, decl := range strings.Split(cssUnescape(stripCSSComments(block)), ";") {
		prop, value, ok := strings.Cut(decl, ":")
		if !ok {
			continue
		}
		prop = strings.ToLower(strings.TrimSpace(prop))
		out[prop] = strings.Join(strings.Fields(stripCSSImportant(value)), " ")
	}
	return out
}

// isHidingStyle reports whether an inline style hides its element's text (hidingDecls).
// CSS comments and escapes are decoded first, so `d\69splay:none` and
// "display:/**/none" hide as they do in a browser.
func isHidingStyle(style string) bool { return hidingDecls(cssDecls(style), true) }

// hidingDecls reports declarations that hide an element's text from a reader:
// display:none, visibility:hidden or collapse, an opacity of at most 0.05, a transform that
// scales an axis to at most 0.01, a clip or clip-path that leaves nothing, a text indent or
// a positioned offset far off screen, or a zero width or height that clips its overflow and
// has no padding to keep a box open. Inline declarations (inline) also hide by a zero font
// size or a transparent text color, unless the text is drawn by background-clip:text:
// those properties are inherited, and a class rule for them is too often set back by a
// descendant or another class to read as hiding.
func hidingDecls(d map[string]string, inline bool) bool {
	if d["display"] == "none" {
		return true
	}
	if v := d["visibility"]; v == "hidden" || v == "collapse" {
		return true
	}
	if v, ok := d["opacity"]; ok {
		if n, unit, ok := cssNumber(v); ok && fraction(n, unit) <= 0.05 {
			return true
		}
	}
	if scaledAway(d["transform"]) || scaledAway(d["scale"]) {
		return true
	}
	if clipRectZeroRe.MatchString(d["clip"]) {
		return true
	}
	if m := clipInsetRe.FindStringSubmatch(d["clip-path"]); m != nil {
		if n, _ := strconv.ParseFloat(m[1], 64); n >= 50 {
			return true
		}
	}
	if offScreen(d["text-indent"]) {
		return true
	}
	if p := d["position"]; p == "absolute" || p == "fixed" || p == "relative" {
		for _, side := range []string{"left", "top", "right", "bottom"} {
			if offScreen(d[side]) {
				return true
			}
		}
	}
	if o := d["overflow"]; o == "hidden" || o == "clip" {
		if (zeroLength(d["height"]) || zeroLength(d["max-height"])) && !padded(d, "padding-top", "padding-bottom", 0, 2) {
			return true
		}
		if (zeroLength(d["width"]) || zeroLength(d["max-width"])) && !padded(d, "padding-left", "padding-right", 1, 3) {
			return true
		}
	}
	if !inline {
		return false
	}
	if n, _, ok := cssNumber(d["font-size"]); ok && n <= 0 {
		return true
	}
	clipText := d["background-clip"] == "text" || d["-webkit-background-clip"] == "text"
	if !clipText && (transparentColor(d["color"]) || transparentColor(d["-webkit-text-fill-color"])) {
		return true
	}
	return false
}

// revealingDecls reports declarations that show an element that a class rule may hide:
// a display other than none, visibility:visible, or an opacity above 0.05.
func revealingDecls(d map[string]string) bool {
	if v, ok := d["display"]; ok && v != "none" && v != "" {
		return true
	}
	if d["visibility"] == "visible" {
		return true
	}
	if v, ok := d["opacity"]; ok {
		if n, unit, ok := cssNumber(v); ok && fraction(n, unit) > 0.05 {
			return true
		}
	}
	return false
}

var (
	// scaleRe matches a scale function of a transform, or the arguments of the scale property.
	scaleRe = regexp.MustCompile(`scale(?:x|y|z|3d)?\(([^)]*)\)`)
	// clipRectZeroRe matches clip: rect(0 0 0 0) and rect(0,0,0,0), any zero lengths.
	clipRectZeroRe = regexp.MustCompile(`^rect\(\s*(?:[-+]?0*\.?0*(?:px|em|rem)?\s*,?\s*){4}\)$`)
	// clipInsetRe reads the first inset of clip-path: inset(50%), which leaves nothing.
	clipInsetRe = regexp.MustCompile(`^inset\(\s*([0-9.]+)%`)
	// zeroAlphaRe matches a color with an alpha of at most 0.05, such as rgba(0,0,0,0),
	// rgb(0 0 0 / 1%) or #fff0.
	zeroAlphaRe = regexp.MustCompile(`^(?:rgba?|hsla?)\((?:[^,/()]*,){3}\s*([0-9.]+%?)\s*\)$|^(?:rgba?|hsla?)\([^,/()]*/\s*([0-9.]+%?)\s*\)$`)
	hexAlphaRe  = regexp.MustCompile(`^#(?:[0-9a-f]{3}0|[0-9a-f]{6}0[0-9a-f])$`)
	// cssNumberRe reads the number at the start of a CSS value; an exponent needs digits,
	// so "0em" is the number 0 in em.
	cssNumberRe = regexp.MustCompile(`^[-+]?(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)(?:[eE][-+]?[0-9]+)?`)
)

// cssNumber reads the leading number of a CSS value and its unit: "0" is 0 and "",
// "-9999px" is -9999 and "px", "0em" is 0 and "em", "50%" is 50 and "%".
func cssNumber(v string) (float64, string, bool) {
	v = strings.TrimSpace(v)
	m := cssNumberRe.FindString(v)
	if m == "" {
		return 0, "", false
	}
	n, err := strconv.ParseFloat(m, 64)
	if err != nil {
		return 0, "", false
	}
	unit := v[len(m):]
	if i := strings.IndexFunc(unit, func(r rune) bool { return !unicode.IsLetter(r) && r != '%' }); i >= 0 {
		unit = unit[:i]
	}
	return n, strings.ToLower(unit), true
}

// fraction turns an opacity or alpha into a fraction: 50% is 0.5.
func fraction(n float64, unit string) float64 {
	if unit == "%" {
		return n / 100
	}
	return n
}

// zeroLength reports a length value of zero, such as "0", "0px" or "0em".
func zeroLength(v string) bool {
	n, _, ok := cssNumber(v)
	return ok && n == 0
}

// offScreen reports an offset that moves an element far off screen: at least 999 pixels,
// 60 em, or a full viewport or containing box.
func offScreen(v string) bool {
	n, unit, ok := cssNumber(v)
	if !ok {
		return false
	}
	switch unit {
	case "", "px", "pt":
		return n <= -999
	case "em", "rem", "ch", "ex":
		return n <= -60
	case "vw", "vh", "vmin", "vmax", "%":
		return n <= -100
	}
	return false
}

// scaledAway reports a transform or scale value that scales an axis to at most 0.01.
func scaledAway(v string) bool {
	if v == "" {
		return false
	}
	args := []string{}
	for _, m := range scaleRe.FindAllStringSubmatch(v, -1) {
		args = append(args, m[1])
	}
	if !strings.Contains(v, "(") {
		args = append(args, v) // the scale property: "0" or "1 0"
	}
	for _, a := range args {
		for _, f := range strings.FieldsFunc(a, func(r rune) bool { return r == ',' || unicode.IsSpace(r) }) {
			if n, unit, ok := cssNumber(f); ok && fraction(n, unit) <= 0.01 && fraction(n, unit) >= -0.01 {
				return true
			}
		}
	}
	return false
}

// padded reports a non-zero padding on either side of an axis: the padding-top or bottom
// (or left or right) property, or the matching values of the padding shorthand.
func padded(d map[string]string, first, second string, i, j int) bool {
	for _, p := range []string{first, second} {
		if n, _, ok := cssNumber(d[p]); ok && n != 0 {
			return true
		}
	}
	parts := strings.Fields(d["padding"])
	for _, k := range []int{i, j} {
		idx := k
		switch len(parts) {
		case 0:
			return false
		case 1:
			idx = 0
		case 2:
			idx = k % 2
		case 3:
			if k == 3 {
				idx = 1
			}
		}
		if n, _, ok := cssNumber(parts[idx]); ok && n != 0 {
			return true
		}
	}
	return false
}

// transparentColor reports a color that draws nothing: transparent, or an alpha of at
// most 0.05.
func transparentColor(c string) bool {
	if c == "transparent" || hexAlphaRe.MatchString(c) {
		return true
	}
	if m := zeroAlphaRe.FindStringSubmatch(c); m != nil {
		a := m[1] + m[2]
		if n, unit, ok := cssNumber(a); ok && fraction(n, unit) <= 0.05 {
			return true
		}
	}
	return false
}

// styleSheet holds what a page's <style> rules do to its elements. A rule hides when its
// selector is one compound selector of a tag, classes and an id (".note", "p.note",
// "#x", ".a.b") and its declarations hide (hidingDecls). Rules at the top level and
// inside @media all or screen, @layer and @supports apply. A rule inside a @media with a
// condition, such as a width, may apply: it never hides, but a class it shows
// (revealingDecls) keeps an element visible, as with "hidden md:block". A class that an
// applying rule shows keeps an element visible when that rule comes after the hiding rule,
// as the later rule wins in a browser. Print and speech rules do nothing.
type styleSheet struct {
	// hiding indexes hiding rules by a key of their selector: "." and a class, "#" and an
	// id, or the tag name.
	hiding map[string][]compound
	rules  int
	// pos counts rules in source order.
	pos int
	// nest is the depth of the at-rule block being read (maxCSSNesting).
	nest int
	// shownAt is the position of the last applying rule that shows a class; maybeShown
	// holds the classes that a conditional rule shows.
	shownAt    map[string]int
	maybeShown map[string]bool
}

// compound is one compound selector: an optional tag, classes and an optional id, and the
// position of its rule.
type compound struct {
	tag     string
	classes []string
	id      string
	pos     int
}

// maxHidingRules bounds the hiding rules one page may add, so that matching an element
// costs a bounded amount of work.
const maxHidingRules = 1024

// maxCSSNesting bounds nested at-rule blocks. Each level rescans its body, so a sheet of
// thousands of nested "@media all {" would cost quadratic time. Blocks nested deeper are
// ignored; real pages nest two or three levels.
const maxCSSNesting = 8

// mediaMode says how the rules of a block apply.
type mediaMode int

const (
	mediaNever mediaMode = iota
	mediaMaybe
	mediaAlways
)

// collectStyleSheet reads every <style> element of body outside a <template>, wherever it
// sits, so a rule hides an element that comes before the rule too.
func collectStyleSheet(body []byte) *styleSheet {
	s := &styleSheet{}
	if !bytes.Contains(bytes.ToLower(body), []byte("<style")) {
		return s
	}
	z := html.NewTokenizer(bytes.NewReader(body))
	templates, inStyle := 0, false
	var buf strings.Builder
	for {
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			if errors.Is(z.Err(), io.EOF) && inStyle {
				s.parse(buf.String(), mediaAlways)
			}
			return s
		case html.TextToken:
			if inStyle {
				buf.Write(z.Text())
			}
		case html.StartTagToken, html.SelfClosingTagToken, html.EndTagToken:
			name, _ := z.TagName()
			a := atom.Lookup(name)
			switch {
			case a == atom.Template && tt == html.StartTagToken:
				templates++
			case a == atom.Template && tt == html.EndTagToken && templates > 0:
				templates--
			case a == atom.Style && tt == html.StartTagToken && templates == 0:
				inStyle = true
				buf.Reset()
			case a == atom.Style && tt == html.EndTagToken && inStyle:
				inStyle = false
				s.parse(buf.String(), mediaAlways)
			}
		}
	}
}

// parse reads a stylesheet's rules, nested at-rule blocks included. Strings are skipped
// whole, so a brace inside "content" does not end a block.
func (s *styleSheet) parse(css string, mode mediaMode) {
	if s.nest == 0 {
		css = stripCSSComments(css)
	}
	depth, start, preludeStart := 0, 0, 0
	var prelude string
	for i := 0; i < len(css); i++ {
		switch c := css[i]; c {
		case '\\':
			i++
		case '"', '\'':
			for i++; i < len(css) && css[i] != c && css[i] != '\n'; i++ {
				if css[i] == '\\' {
					i++
				}
			}
		case '{':
			if depth == 0 {
				prelude = strings.TrimSpace(css[preludeStart:i])
				start = i + 1
			}
			depth++
		case '}':
			if depth == 0 {
				preludeStart = i + 1
				continue
			}
			depth--
			if depth == 0 {
				s.block(prelude, css[start:i], mode)
				preludeStart = i + 1
			}
		case ';':
			if depth == 0 {
				// An @import or @charset statement.
				preludeStart = i + 1
			}
		}
	}
	if depth > 0 {
		// An unclosed block ends with the sheet, as in a browser.
		s.block(prelude, css[start:], mode)
	}
}

func (s *styleSheet) block(prelude, body string, mode mediaMode) {
	if s.nest >= maxCSSNesting {
		return
	}
	s.nest++
	defer func() { s.nest-- }()
	if !strings.HasPrefix(prelude, "@") {
		s.rule(prelude, body, mode)
		return
	}
	name, rest, _ := strings.Cut(prelude[1:], " ")
	switch strings.ToLower(name) {
	case "media":
		s.parse(body, min(mode, mediaOf(rest)))
	case "layer", "supports", "container", "scope":
		// A container or scope rule applies only where its condition holds.
		inner := mode
		if n := strings.ToLower(name); n == "container" || n == "scope" {
			inner = min(mode, mediaMaybe)
		}
		s.parse(body, inner)
	}
}

// mediaOf reads a media query list: "all", "screen" or none applies; a list with a
// condition may apply; print and speech never apply on screen.
func mediaOf(query string) mediaMode {
	q := strings.ToLower(strings.TrimSpace(query))
	switch {
	case q == "" || q == "all" || q == "screen" || q == "only screen":
		return mediaAlways
	case strings.Contains(q, "screen") || strings.Contains(q, "all") || strings.HasPrefix(q, "(") || strings.Contains(q, "and (") || strings.Contains(q, ","):
		return mediaMaybe
	}
	return mediaNever
}

func (s *styleSheet) rule(selectors, block string, mode mediaMode) {
	if mode == mediaNever {
		return
	}
	decls := cssDecls(block)
	hides := mode == mediaAlways && hidingDecls(decls, false)
	reveals := revealingDecls(decls)
	if !hides && !reveals {
		return
	}
	s.pos++
	for _, sel := range strings.Split(selectors, ",") {
		c, ok := parseCompound(strings.TrimSpace(sel))
		if !ok {
			continue
		}
		c.pos = s.pos
		if reveals {
			for _, cl := range c.classes {
				if mode == mediaMaybe {
					if s.maybeShown == nil {
						s.maybeShown = map[string]bool{}
					}
					s.maybeShown[cl] = true
					continue
				}
				if s.shownAt == nil {
					s.shownAt = map[string]int{}
				}
				s.shownAt[cl] = s.pos
			}
		}
		if hides && s.rules < maxHidingRules {
			key := c.tag
			switch {
			case c.id != "":
				key = "#" + c.id
			case len(c.classes) > 0:
				key = "." + c.classes[0]
			}
			if s.hiding == nil {
				s.hiding = map[string][]compound{}
			}
			s.hiding[key] = append(s.hiding[key], c)
			s.rules++
		}
	}
}

// parseCompound reads a selector that is one compound of an optional tag, classes and an
// optional id, with CSS escapes in names ("md\:block" is the class "md:block"). Any other
// selector, such as one with a pseudo-class, an attribute or a combinator, gives false.
func parseCompound(sel string) (compound, bool) {
	var c compound
	i := 0
	ident := func() string {
		j := i
		for i < len(sel) {
			ch := sel[i]
			switch {
			case ch == '\\' && i+1 < len(sel):
				i += 2
			case ch == '-' || ch == '_' || ch >= 0x80 || ('a' <= ch && ch <= 'z') || ('A' <= ch && ch <= 'Z') || ('0' <= ch && ch <= '9'):
				i++
			default:
				return cssUnescape(sel[j:i])
			}
		}
		return cssUnescape(sel[j:i])
	}
	if i < len(sel) && sel[i] != '.' && sel[i] != '#' {
		c.tag = strings.ToLower(ident())
		if c.tag == "" {
			return c, false
		}
	}
	for i < len(sel) {
		switch sel[i] {
		case '.':
			i++
			name := ident()
			if name == "" {
				return c, false
			}
			c.classes = append(c.classes, name)
		case '#':
			i++
			name := ident()
			if name == "" || c.id != "" {
				return c, false
			}
			c.id = name
		default:
			return c, false
		}
	}
	return c, c.tag != "" || c.id != "" || len(c.classes) > 0
}

// hides reports an element that a hiding rule matches and that none of its classes shows.
func (s *styleSheet) hides(tag string, classes []string, id string) bool {
	if len(s.hiding) == 0 {
		return false
	}
	matches := func(c compound) bool {
		if (c.tag != "" && c.tag != tag) || (c.id != "" && c.id != id) {
			return false
		}
		for _, cl := range c.classes {
			if !containsString(classes, cl) {
				return false
			}
		}
		return true
	}
	keys := make([]string, 0, len(classes)+2)
	for _, cl := range classes {
		keys = append(keys, "."+cl)
	}
	if id != "" {
		keys = append(keys, "#"+id)
	}
	if tag != "" {
		keys = append(keys, tag)
	}
	// last is the position of the latest hiding rule that matches, 0 for none.
	last := 0
	for _, k := range keys {
		for _, c := range s.hiding[k] {
			if c.pos > last && matches(c) {
				last = c.pos
			}
		}
	}
	if last == 0 {
		return false
	}
	for _, cl := range classes {
		if s.maybeShown[cl] || s.shownAt[cl] > last {
			return false
		}
	}
	return true
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
