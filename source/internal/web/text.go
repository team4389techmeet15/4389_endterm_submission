package web

import (
	"fmt"
	"mime"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// MaxTextBytes caps extracted visible page text in UTF-8 bytes.
const MaxTextBytes = maxText

// rawHidden are elements whose raw text a browser never displays.
var rawHidden = map[atom.Atom]bool{
	atom.Script:   true,
	atom.Style:    true,
	atom.Noscript: true,
	atom.Iframe:   true,
	atom.Noembed:  true,
	atom.Noframes: true,
}

// voidElements never have content or an end tag, so their attributes cannot
// hide following siblings.
var voidElements = map[atom.Atom]bool{
	atom.Area: true, atom.Base: true, atom.Basefont: true, atom.Bgsound: true, atom.Br: true,
	atom.Col: true, atom.Embed: true, atom.Frame: true, atom.Hr: true, atom.Img: true,
	atom.Input: true, atom.Keygen: true, atom.Link: true, atom.Meta: true, atom.Param: true,
	atom.Source: true, atom.Track: true, atom.Wbr: true,
}

// inline elements do not separate words; every other visible tag does.
var inline = map[string]bool{
	"a": true, "abbr": true, "b": true, "bdi": true, "bdo": true, "cite": true, "code": true, "data": true,
	"dfn": true, "em": true, "font": true, "i": true, "kbd": true, "mark": true, "q": true, "s": true,
	"samp": true, "small": true, "span": true, "strong": true, "sub": true, "sup": true, "time": true,
	"u": true, "var": true, "wbr": true,
}

// Text extracts readable text from a text/html or text/plain body, capped at
// MaxTextBytes UTF-8 bytes.
func Text(body []byte, contentType string) (string, error) {
	text, _, err := ExtractText(body, contentType)
	return text, err
}

// ExtractText extracts readable text from a text/html or text/plain body and
// reports whether visible text was truncated at MaxTextBytes UTF-8 bytes.
//
// HTML is processed in linear time using golang.org/x/net/html's tokenizer
// without building a DOM tree. It drops script, style, noscript, template, svg,
// iframe, noembed, and noframes content, comments, attributes, and elements
// hidden via the hidden attribute, aria-hidden="true", an inline style that hides
// text (isHidingStyle, CSS escapes decoded), or a rule of the page's <style> elements
// (css.go). A Markdown body loses its HTML comments, hidden raw HTML and link reference
// definitions, which a rendered page does not show; its code keeps its text.
func ExtractText(body []byte, contentType string) (string, bool, error) {
	mt, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return "", false, fmt.Errorf("web: bad content type %q: %w", contentType, err)
	}
	switch mt {
	case "text/plain":
		cleaned := strings.TrimSpace(strings.ToValidUTF8(string(body), ""))
		text, truncated := capText(cleaned)
		return text, truncated, nil
	case "text/markdown", "text/x-markdown":
		// A Markdown page is read as it renders: HTML comments, hidden raw HTML and
		// link reference definitions such as "[//]: # (note)" show nothing on screen.
		visible, err := visibleMarkdown(body)
		if err != nil {
			return "", false, err
		}
		text, truncated := capText(strings.TrimSpace(visible))
		return text, truncated, nil
	case "text/html":
		return htmlText(body, MaxTextBytes)
	}
	return "", false, fmt.Errorf("web: unsupported content type %q", mt)
}

func htmlText(body []byte, limit int) (string, bool, error) {
	w := textWriter{limit: limit}
	if err := walkHTML(body, &w); err != nil {
		return "", false, err
	}
	return w.b.String(), w.truncated, nil
}

type textWriter struct {
	b         strings.Builder
	limit     int
	space     bool
	truncated bool
}

func (w *textWriter) text(p []byte) { w.write(p) }

// tag separates words at every tag that is not inline.
func (w *textWriter) script(string, []byte) {}

func (w *textWriter) tag(_ atom.Atom, name []byte, _ html.TokenType, _ []attr) {
	if !inline[string(name)] {
		w.space = true
	}
}

func (w *textWriter) done() bool { return w.truncated }

func (w *textWriter) write(p []byte) {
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

func (w *textWriter) put(r rune) {
	sep := 0
	if w.b.Len() > 0 && w.space {
		sep = 1
	}
	if w.b.Len()+sep+utf8.RuneLen(r) > w.limit {
		w.truncated = true
		return
	}
	if sep == 1 {
		w.b.WriteByte(' ')
	}
	w.b.WriteRune(r)
	w.space = false
}
