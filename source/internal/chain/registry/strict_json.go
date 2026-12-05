package registry

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
)

// decodeStrict decodes one JSON document into the struct that v points to.
// It first reads the document token by token and refuses three things that
// encoding/json accepts silently: a repeated key in any object (the last value
// would win), a key that is not the exact case-sensitive JSON name of a field
// (a key that differs only in case would match), and data after the document.
func decodeStrict(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := checkKeys(dec, reflect.TypeOf(v)); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("data after the document")
	}
	return json.Unmarshal(data, v)
}

// checkKeys reads one JSON value from dec. Every object in it must map to a
// struct in t, and every key must be the JSON name of one field, used once.
func checkKeys(dec *json.Decoder, t reflect.Type) error {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	switch tok {
	case json.Delim('{'):
		if t.Kind() != reflect.Struct {
			return errors.New("unexpected object")
		}
		fields := make(map[string]reflect.Type, t.NumField())
		for i := range t.NumField() {
			name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
			if name == "" {
				return fmt.Errorf("field %s.%s has no JSON name", t.Name(), t.Field(i).Name)
			}
			fields[name] = t.Field(i).Type
		}
		seen := make(map[string]bool, len(fields))
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return err
			}
			key, _ := keyTok.(string)
			field, ok := fields[key]
			if !ok {
				return fmt.Errorf("unknown field %q", key)
			}
			if seen[key] {
				return fmt.Errorf("repeated field %q", key)
			}
			seen[key] = true
			if err := checkKeys(dec, field); err != nil {
				return err
			}
		}
	case json.Delim('['):
		if t.Kind() != reflect.Slice {
			return errors.New("unexpected array")
		}
		for dec.More() {
			if err := checkKeys(dec, t.Elem()); err != nil {
				return err
			}
		}
	default:
		// A scalar. json.Unmarshal checks its type.
		return nil
	}
	_, err = dec.Token() // the closing delimiter
	return err
}
