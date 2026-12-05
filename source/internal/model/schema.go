package model

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"unicode/utf8"
)

// CompiledSchema is a pre-parsed JSON schema that validates tool arguments without
// re-parsing JSON or recompiling regular expressions on every call.
type CompiledSchema struct {
	root *schemaNode
}

// CompileSchema parses schema in the small JSON-schema subset supported by ValidateArgs.
func CompileSchema(schema json.RawMessage) (*CompiledSchema, error) {
	s, err := parseSchema(schema, "schema")
	if err != nil {
		return nil, err
	}
	return &CompiledSchema{root: s}, nil
}

// Validate checks args against the compiled schema.
func (c *CompiledSchema) Validate(args json.RawMessage) error {
	if c == nil || c.root == nil {
		return errors.New("schema: nil compiled schema")
	}
	return c.root.check(args, "args")
}

// ValidateArgs checks args against a schema written in a small JSON-schema subset:
// type (object, array, string, integer or boolean), properties, required, additionalProperties false,
// items, minItems, maxItems, enum, const, pattern and maxLength. Arrays require items and maxItems. Enum and const members are strings or integers.
// A pattern uses Go regexp syntax and, as in JSON schema, is not anchored implicitly.
//
// Any other keyword or form is a schema error, so a schema cannot accept more than it
// shows. Every object schema must set additionalProperties to false, and a schema with
// no type must have enum or const. Args must not repeat a key.
//
// An args violation is an *ArgsError, which wraps ErrMalformedOutput. A schema error does
// not. Error text names schema paths only and never quotes argument values.
func ValidateArgs(schema, args json.RawMessage) error {
	c, err := CompileSchema(schema)
	if err != nil {
		return err
	}
	return c.Validate(args)
}

// CheckSchema reports whether schema stays inside the subset ValidateArgs accepts.
func CheckSchema(schema json.RawMessage) error {
	_, err := CompileSchema(schema)
	return err
}

type schemaNode struct {
	typ       string
	props     map[string]*schemaNode
	required  []string
	enum      []any
	hasConst  bool
	constVal  any
	pattern   *regexp.Regexp
	maxLength int
	items     *schemaNode
	minItems  int
	maxItems  int
}

type member struct {
	key string
	val json.RawMessage
}

var errNotObject = errors.New("not a JSON object")

// objectMembers decodes one JSON object and nothing after it, rejecting repeated keys.
func objectMembers(raw []byte) ([]member, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, errNotObject
	}
	var out []member
	seen := make(map[string]bool)
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := kt.(string)
		if !ok {
			return nil, errNotObject
		}
		if seen[key] {
			return nil, errors.New("repeated key")
		}
		seen[key] = true
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		out = append(out, member{key: key, val: v})
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("data after the object")
	}
	return out, nil
}

var integerLiteral = regexp.MustCompile(`^-?(0|[1-9][0-9]*)$`)

func decodeString(raw []byte) (string, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '"' {
		return "", errors.New("not a string")
	}
	var s string
	err := json.Unmarshal(raw, &s)
	return s, err
}

// scalar decodes a string to string and an integer literal to json.Number.
func scalar(raw []byte) (any, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) > 0 && raw[0] == '"' {
		return decodeString(raw)
	}
	if integerLiteral.Match(raw) {
		return json.Number(raw), nil
	}
	return nil, errors.New("not a string or integer")
}

func schemaErr(path, detail string) error {
	return fmt.Errorf("model: invalid schema at %s: %s", path, detail)
}

// ArgsError is an args violation. Path is the schema path of the value, such as args.to,
// and Detail a fixed phrase. Pattern is the schema's pattern when the value failed it.
type ArgsError struct {
	Path, Detail, Pattern string
}

func (e *ArgsError) Error() string {
	return fmt.Sprintf("%v: %s: %s", ErrMalformedOutput, e.Path, e.Detail)
}

func (e *ArgsError) Unwrap() error { return ErrMalformedOutput }

func argErr(path, detail string) error {
	return &ArgsError{Path: path, Detail: detail}
}

func parseSchema(raw json.RawMessage, path string) (*schemaNode, error) {
	members, err := objectMembers(raw)
	if err != nil {
		return nil, schemaErr(path, "not a JSON object without repeated keys")
	}
	s := &schemaNode{maxLength: -1, maxItems: -1}
	var rawProps, rawItems json.RawMessage
	var hasProps, hasRequired, hasAdditional, hasEnum, hasPattern, hasMinItems bool
	for _, m := range members {
		switch m.key {
		case "type":
			t, err := decodeString(m.val)
			if err != nil || (t != "object" && t != "array" && t != "string" && t != "integer" && t != "boolean") {
				return nil, schemaErr(path, "type must be object, array, string, integer or boolean")
			}
			s.typ = t
		case "properties":
			hasProps, rawProps = true, m.val
		case "required":
			hasRequired = true
			var items []json.RawMessage
			if err := json.Unmarshal(m.val, &items); err != nil || bytes.Equal(bytes.TrimSpace(m.val), []byte("null")) {
				return nil, schemaErr(path, "required must be an array of strings")
			}
			for _, it := range items {
				name, err := decodeString(it)
				if err != nil || slices.Contains(s.required, name) {
					return nil, schemaErr(path, "required must be an array of distinct strings")
				}
				s.required = append(s.required, name)
			}
		case "additionalProperties":
			hasAdditional = true
			if !bytes.Equal(bytes.TrimSpace(m.val), []byte("false")) {
				return nil, schemaErr(path, "additionalProperties must be false")
			}
		case "enum":
			hasEnum = true
			var items []json.RawMessage
			if err := json.Unmarshal(m.val, &items); err != nil || len(items) == 0 {
				return nil, schemaErr(path, "enum must be a non-empty array")
			}
			for _, it := range items {
				v, err := scalar(it)
				if err != nil {
					return nil, schemaErr(path, "enum members must be strings or integers")
				}
				s.enum = append(s.enum, v)
			}
		case "const":
			v, err := scalar(m.val)
			if err != nil {
				return nil, schemaErr(path, "const must be a string or an integer")
			}
			s.hasConst, s.constVal = true, v
		case "pattern":
			hasPattern = true
			p, err := decodeString(m.val)
			if err != nil {
				return nil, schemaErr(path, "pattern must be a string")
			}
			re, err := regexp.Compile(p)
			if err != nil {
				return nil, schemaErr(path, "pattern does not compile")
			}
			s.pattern = re
		case "items":
			rawItems = m.val
		case "maxLength", "maxItems", "minItems":
			lit := string(bytes.TrimSpace(m.val))
			n, err := strconv.Atoi(lit)
			if err != nil || n < 0 || !integerLiteral.MatchString(lit) {
				return nil, schemaErr(path, m.key+" must be a non-negative integer")
			}
			switch m.key {
			case "maxLength":
				s.maxLength = n
			case "maxItems":
				s.maxItems = n
			default:
				hasMinItems, s.minItems = true, n
			}
		default:
			return nil, schemaErr(path, fmt.Sprintf("unsupported keyword %q", m.key))
		}
	}

	if (hasProps || hasRequired || hasAdditional) && s.typ != "object" {
		return nil, schemaErr(path, "properties, required and additionalProperties need type object")
	}
	if (hasPattern || s.maxLength >= 0) && s.typ != "string" {
		return nil, schemaErr(path, "pattern and maxLength need type string")
	}
	if (rawItems != nil || s.maxItems >= 0 || hasMinItems) && s.typ != "array" {
		return nil, schemaErr(path, "items, minItems and maxItems need type array")
	}
	if s.typ == "array" {
		if rawItems == nil || s.maxItems < 0 {
			return nil, schemaErr(path, "an array schema must set items and maxItems")
		}
		if s.minItems > s.maxItems {
			return nil, schemaErr(path, "minItems must not exceed maxItems")
		}
		if hasEnum || s.hasConst {
			return nil, schemaErr(path, "enum and const do not apply to arrays")
		}
		items, err := parseSchema(rawItems, path+".items")
		if err != nil {
			return nil, err
		}
		s.items = items
	}
	if s.typ == "" && !hasEnum && !s.hasConst {
		return nil, schemaErr(path, "a schema without type needs enum or const")
	}
	if s.typ == "object" {
		if !hasAdditional {
			return nil, schemaErr(path, "an object schema must set additionalProperties to false")
		}
		if hasEnum || s.hasConst {
			return nil, schemaErr(path, "enum and const do not apply to objects")
		}
		s.props = make(map[string]*schemaNode)
		if hasProps {
			props, err := objectMembers(rawProps)
			if err != nil {
				return nil, schemaErr(path, "properties must be a JSON object without repeated keys")
			}
			for _, p := range props {
				child, err := parseSchema(p.val, path+"."+p.key)
				if err != nil {
					return nil, err
				}
				s.props[p.key] = child
			}
		}
		for _, r := range s.required {
			if _, ok := s.props[r]; !ok {
				return nil, schemaErr(path, fmt.Sprintf("required property %q is not in properties", r))
			}
		}
	}
	return s, nil
}

func (s *schemaNode) check(v json.RawMessage, path string) error {
	switch s.typ {
	case "object":
		members, err := objectMembers(v)
		if err != nil {
			return argErr(path, "not a JSON object without repeated keys")
		}
		seen := make(map[string]bool, len(members))
		for _, m := range members {
			child, ok := s.props[m.key]
			if !ok {
				return argErr(path, "unknown property")
			}
			if err := child.check(m.val, path+"."+m.key); err != nil {
				return err
			}
			seen[m.key] = true
		}
		for _, r := range s.required {
			if !seen[r] {
				return argErr(path, fmt.Sprintf("missing required property %q", r))
			}
		}
	case "array":
		raw := bytes.TrimSpace(v)
		var items []json.RawMessage
		if len(raw) == 0 || raw[0] != '[' || json.Unmarshal(raw, &items) != nil {
			return argErr(path, "not an array")
		}
		if len(items) > s.maxItems {
			return argErr(path, "more than maxItems")
		}
		if len(items) < s.minItems {
			return argErr(path, "fewer than minItems")
		}
		for i, item := range items {
			if err := s.items.check(item, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	case "string":
		str, err := decodeString(v)
		if err != nil {
			return argErr(path, "not a string")
		}
		if s.maxLength >= 0 && utf8.RuneCountInString(str) > s.maxLength {
			return argErr(path, "longer than maxLength")
		}
		if s.pattern != nil && !s.pattern.MatchString(str) {
			return &ArgsError{Path: path, Detail: "does not match pattern", Pattern: s.pattern.String()}
		}
	case "integer":
		if !integerLiteral.Match(bytes.TrimSpace(v)) {
			return argErr(path, "not an integer")
		}
	case "boolean":
		raw := bytes.TrimSpace(v)
		if !bytes.Equal(raw, []byte("true")) && !bytes.Equal(raw, []byte("false")) {
			return argErr(path, "not a boolean")
		}
	}
	if s.enum != nil || s.hasConst {
		val, err := scalar(v)
		if err != nil {
			return argErr(path, "not a string or integer")
		}
		if s.hasConst && val != s.constVal {
			return argErr(path, "does not equal const")
		}
		if s.enum != nil && !slices.Contains(s.enum, val) {
			return argErr(path, "not in enum")
		}
	}
	return nil
}
