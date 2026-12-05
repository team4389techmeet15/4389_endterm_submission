package web

import (
	"encoding/json"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

// Many sites ship their content as data inside the page and draw it in the browser: JSON
// blocks (<script type="application/json"> or "application/ld+json") and the payload a
// Next.js page pushes with self.__next_f.push. A fetch reads that data, never the page's
// program code, and writes it as blocks under a "Page data" heading, one value per block
// with the names of the objects it is in, such as
//
//	Ethereum Sepolia › Contracts › Pool › address: 0x6Ae4…
//
// The data is page text like any other: the caller screens what it passes on.

const (
	pageDataTitle = "Page data"
	// dataCrumbSep joins the names of the objects a data value is in.
	dataCrumbSep = " › "
	// maxDataValue skips longer strings, which are markup or encoded blobs, not content.
	maxDataValue = 2000
	maxDataDepth = 64
	maxLabel     = 80
	flightPrefix = "self.__next_f.push("
	// maxDataLines bounds the values one page's data may emit, written or not, and
	// maxCrumbs the names a line keeps, its innermost ones, so a page cannot make the walk
	// build millions of long lines.
	maxDataLines = 20000
	maxCrumbs    = 8
)

// dataSkipKeys are keys of presentation and plumbing, not content.
var dataSkipKeys = map[string]bool{
	"className": true, "class": true, "style": true, "src": true, "srcSet": true, "sizes": true,
	"fill": true, "viewBox": true, "d": true, "xmlns": true, "stroke": true, "strokeWidth": true,
	"strokeLinecap": true, "strokeLinejoin": true, "width": true, "height": true, "aria-hidden": true,
	"role": true, "tabIndex": true, "key": true, "ref": true, "icon": true, "@context": true,
}

// labelKeys name the object they are in; their value becomes a crumb of the lines below it.
var labelKeys = []string{"name", "title", "label"}

// pageData collects a page's data blocks.
type pageData struct {
	blocks []string
	flight strings.Builder
	// base makes relative links in the data absolute.
	base *url.URL
}

// script takes the text of one <script>. A JSON block is kept whole; a Next.js push adds its
// string to the payload; any other script is program code and is dropped.
func (d *pageData) script(kind string, text string) {
	switch kind {
	case "json":
		d.blocks = append(d.blocks, text)
	case "code":
		t := strings.TrimSpace(text)
		if !strings.HasPrefix(t, flightPrefix) {
			return
		}
		t = strings.TrimSuffix(strings.TrimSuffix(strings.TrimPrefix(t, flightPrefix), ";"), ")")
		var push []json.RawMessage
		if json.Unmarshal([]byte(t), &push) != nil || len(push) < 2 {
			return
		}
		var chunk string
		if json.Unmarshal(push[1], &chunk) == nil {
			d.flight.WriteString(chunk)
		}
	}
}

// lines writes the collected data as lines, each once, in page order, until the lines hold
// limit bytes: the walk stops there, so its work is bounded by what a page may keep.
func (d *pageData) lines(limit int) []string {
	w := dataWriter{seen: map[string]bool{}, base: d.base, limit: limit}
	for _, b := range d.blocks {
		var v any
		if !w.full() && json.Unmarshal([]byte(b), &v) == nil {
			w.walk(v, nil, "", 0)
		}
	}
	// A Next.js payload is one record per line, "<hex id>:<value>"; values that are not JSON
	// (module references, text chunks) are skipped.
	for _, rec := range strings.Split(d.flight.String(), "\n") {
		id, rest, ok := strings.Cut(rec, ":")
		if !ok || id == "" || strings.Trim(id, "0123456789abcdef") != "" || rest == "" || !strings.ContainsRune("[{\"", rune(rest[0])) {
			continue
		}
		if w.full() {
			break
		}
		var v any
		if json.Unmarshal([]byte(rest), &v) == nil {
			w.walk(v, nil, "", 0)
		}
	}
	return w.out
}

type dataWriter struct {
	out  []string
	seen map[string]bool
	base *url.URL
	// limit bounds the bytes of out; emitted counts every value the walk reached.
	limit, bytes, emitted int
}

// full reports that the walk has written its limit or reached maxDataLines values.
func (w *dataWriter) full() bool { return w.bytes >= w.limit || w.emitted >= maxDataLines }

func (w *dataWriter) walk(v any, crumbs []string, key string, depth int) {
	if depth > maxDataDepth || w.full() {
		return
	}
	switch x := v.(type) {
	case map[string]any:
		label := ""
		for _, k := range labelKeys {
			if s, ok := x[k].(string); ok && s != "" && len(s) <= maxLabel && !strings.HasPrefix(s, "$") {
				label = s
				break
			}
		}
		if label != "" {
			crumbs = append(crumbs[:len(crumbs):len(crumbs)], label)
		}
		for _, k := range sortedKeys(x) {
			if dataSkipKeys[k] || (label != "" && x[k] == label) {
				continue
			}
			w.walk(x[k], crumbs, k, depth+1)
		}
	case []any:
		// A React element is ["$", type, key, props]. A lowercase type is an HTML element,
		// whose text the page already shows, so only its children are searched for
		// components; a component's props are data.
		if len(x) == 4 && x[0] == "$" {
			typ, _ := x[1].(string)
			props, _ := x[3].(map[string]any)
			// An element the page hides, and everything inside it, is not read, as hidden
			// HTML is not.
			if hiddenProps(props) {
				return
			}
			if typ != "" && typ[0] >= 'a' && typ[0] <= 'z' {
				if _, text := props["children"].(string); !text {
					w.walk(props["children"], crumbs, "", depth+1)
				}
				return
			}
			w.walk(props, crumbs, "", depth+1)
			return
		}
		for _, item := range x {
			w.walk(item, crumbs, key, depth+1)
		}
	case string:
		if x == "" || len(x) > maxDataValue || strings.HasPrefix(x, "$") || plumbing(x) {
			return
		}
		// A link in the data is written whole, so the reader can follow it.
		if key == "href" || key == "url" {
			if abs := absoluteURL(x, w.base); abs != "" {
				x = abs
			}
		}
		w.emit(crumbs, key, oneLine(x))
	case float64:
		w.emit(crumbs, key, strconv.FormatFloat(x, 'f', -1, 64))
	case bool:
		w.emit(crumbs, key, strconv.FormatBool(x))
	}
}

func (w *dataWriter) emit(crumbs []string, key, value string) {
	w.emitted++
	// A value with no name around it and a one-letter key is plumbing.
	if len(key) < 2 && len(crumbs) == 0 {
		return
	}
	path := strings.Join(crumbs[max(0, len(crumbs)-maxCrumbs):], dataCrumbSep)
	if key != "" && len(key) >= 2 {
		if path != "" {
			path += dataCrumbSep
		}
		path += key
	}
	line := path + ": " + value
	if path == "" {
		line = value
	}
	if !w.seen[line] {
		w.seen[line] = true
		w.out = append(w.out, line)
		w.bytes += len(line) + 1
	}
}

// hiddenProps reports React props that hide their element: hidden, aria-hidden="true", or
// an inline style that hides text by the rules of isHidingStyle.
func hiddenProps(props map[string]any) bool {
	switch v := props["hidden"].(type) {
	case bool:
		if v {
			return true
		}
	case string:
		return true
	}
	switch v := props["aria-hidden"].(type) {
	case bool:
		if v {
			return true
		}
	case string:
		if strings.EqualFold(strings.TrimSpace(v), "true") {
			return true
		}
	}
	style, _ := props["style"].(map[string]any)
	if len(style) == 0 {
		return false
	}
	// React names CSS properties in camelCase ("fontSize") and may give numbers.
	decls := make(map[string]string, len(style))
	for k, v := range style {
		var value string
		switch x := v.(type) {
		case string:
			value = x
		case float64:
			value = strconv.FormatFloat(x, 'f', -1, 64)
		default:
			continue
		}
		decls[kebabCase(k)] = strings.Join(strings.Fields(stripCSSImportant(cssUnescape(value))), " ")
	}
	return hidingDecls(decls, true)
}

// kebabCase turns a React style key such as "fontSize" into the CSS name "font-size".
func kebabCase(k string) string {
	var b strings.Builder
	for _, r := range k {
		if r >= 'A' && r <= 'Z' {
			b.WriteByte('-')
			r += 'a' - 'A'
		}
		b.WriteRune(r)
	}
	return strings.ToLower(b.String())
}

// plumbing reports a string that names a file of the site, not content.
func plumbing(s string) bool {
	return strings.Contains(s, "/_next/") ||
		strings.HasSuffix(s, ".js") || strings.HasSuffix(s, ".css") || strings.HasSuffix(s, ".woff2")
}

// oneLine turns line breaks and runs of space into single spaces, so a value is one line.
func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// sortedKeys orders an object's keys, so its lines come out the same on every read.
func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
