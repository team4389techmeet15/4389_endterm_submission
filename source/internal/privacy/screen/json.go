package screen

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
	"unicode"

	"accesslayer/internal/privacy/vault"
)

// JSONString is one string in a parsed JSON document: an object key, or a value with the
// key that holds it ("" inside an array). KeyIndex points at that key's entry, or is -1.
type JSONString struct {
	Key      string
	Value    string
	IsKey    bool
	KeyIndex int
}

type jsonToken struct {
	tok   json.Token
	isKey bool
	index int // position in the string list, or -1
}

// ParseJSONStrings parses text as exactly one JSON object or array. It returns every
// string value in document order and a function that writes the document again, compact,
// with the keys, numbers and structure unchanged and each string value replaced.
func ParseJSONStrings(text string) ([]JSONString, func(values []string) (string, error), bool) {
	trimmed := strings.TrimSpace(text)
	if !strings.HasPrefix(trimmed, "{") && !strings.HasPrefix(trimmed, "[") {
		return nil, nil, false
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	type frame struct{ object, wantKey bool }
	var stack []frame
	var toks []jsonToken
	var strs []JSONString
	lastKey, lastKeyIndex := "", -1
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil || (len(toks) > 0 && len(stack) == 0) {
			return nil, nil, false
		}
		t := jsonToken{tok: tok, index: -1}
		keyIndex := -1
		switch v := tok.(type) {
		case json.Delim:
			switch v {
			case '{':
				stack = append(stack, frame{object: true, wantKey: true})
			case '[':
				stack = append(stack, frame{})
			default:
				stack = stack[:len(stack)-1]
				if n := len(stack); n > 0 && stack[n-1].object {
					stack[n-1].wantKey = true
				}
			}
			toks = append(toks, t)
			continue
		case string:
			if n := len(stack); n > 0 && stack[n-1].object && stack[n-1].wantKey {
				t.isKey = true
				lastKey = v
				lastKeyIndex = len(strs)
				t.index = len(strs)
				strs = append(strs, JSONString{Value: v, IsKey: true, KeyIndex: -1})
				stack[n-1].wantKey = false
				toks = append(toks, t)
				continue
			}
			key := ""
			if n := len(stack); n > 0 && stack[n-1].object {
				key, keyIndex = lastKey, lastKeyIndex
			}
			t.index = len(strs)
			strs = append(strs, JSONString{Key: key, Value: v, KeyIndex: keyIndex})
		}
		if n := len(stack); n > 0 && stack[n-1].object {
			stack[n-1].wantKey = true
		}
		toks = append(toks, t)
	}
	if len(stack) != 0 || len(toks) == 0 {
		return nil, nil, false
	}
	rebuild := func(values []string) (string, error) {
		if len(values) != len(strs) {
			return "", errors.New("screen: JSON value count changed")
		}
		var b bytes.Buffer
		var items []int // items written in each open container
		afterKey := false
		separate := func() {
			if afterKey {
				afterKey = false
				return
			}
			if n := len(items); n > 0 {
				if items[n-1] > 0 {
					b.WriteByte(',')
				}
				items[n-1]++
			}
		}
		for _, t := range toks {
			if d, ok := t.tok.(json.Delim); ok {
				if d == '{' || d == '[' {
					separate()
					items = append(items, 0)
				} else {
					items = items[:len(items)-1]
				}
				b.WriteByte(byte(d))
				continue
			}
			separate()
			var raw []byte
			var err error
			switch v := t.tok.(type) {
			case string:
				if t.index >= 0 {
					v = values[t.index]
				}
				raw, err = marshalString(v)
			case json.Number:
				raw = []byte(v.String())
			default:
				raw, err = json.Marshal(v)
			}
			if err != nil {
				return "", err
			}
			b.Write(raw)
			if t.isKey {
				b.WriteByte(':')
				afterKey = true
			}
		}
		return b.String(), nil
	}
	return strs, rebuild, true
}

func marshalString(s string) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		return nil, err
	}
	return bytes.TrimRight(b.Bytes(), "\n"), nil
}

var (
	// An amount keeps its form only with a ticker-like unit or a percent sign; bare digit
	// strings can be account, order or phone identifiers and go to the detector.
	amountWithUnitRe = regexp.MustCompile(`^[-+]?(?:0|[1-9][0-9]{0,2}(?:,[0-9]{3})*|[1-9][0-9]*)(?:\.[0-9]+)?(?:\s?%|\s?[a-z]{0,3}[A-Z][A-Z0-9]{1,10})$`)
	shortNumberRe    = regexp.MustCompile(`^(?:0|[1-9][0-9]{0,4})(?:\.[0-9]+)?$`)
	isoTimeRe        = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}(?:[T ][0-9]{2}:[0-9]{2}(?::[0-9]{2}(?:\.[0-9]+)?)?(?:Z|[+-][0-9]{2}:?[0-9]{2})?)?$`)
	onlyMarkersRe    = regexp.MustCompile(`^(?:\s*` + vault.MarkerRe.String() + `\s*)+$`)
)

var identifierKeyRe = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_.$-]{0,63}$`)

// DetectableJSONKey reports whether an object key reads as free text that can name a person
// or other private value. Identifier-style schema keys keep their exact form.
func DetectableJSONKey(k string) bool {
	return !identifierKeyRe.MatchString(k) && DetectableJSONValue(k)
}

// DetectableJSONValue reports whether a JSON string value can hold a private mention.
// Amounts with units, timestamps, and values made only of issued handles keep their
// exact form and never reach the detector.
func DetectableJSONValue(v string) bool {
	v = strings.TrimSpace(v)
	if v == "" || amountWithUnitRe.MatchString(v) || shortNumberRe.MatchString(v) || isoTimeRe.MatchString(v) || onlyMarkersRe.MatchString(v) {
		return false
	}
	return strings.IndexFunc(v, unicode.IsLetter) >= 0 || strings.IndexFunc(v, unicode.IsDigit) >= 0
}
