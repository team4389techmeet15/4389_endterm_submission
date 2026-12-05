package model

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

const transferSchema = `{
  "type": "object",
  "properties": {
    "to": {"type": "string", "enum": ["[ADDR_1]", "[CONTACT_2]"]},
    "amount": {"type": "string", "pattern": "^[0-9]+(\\.[0-9]+)?$", "maxLength": 12},
    "token": {"const": "ETH"},
    "count": {"type": "integer"},
    "note": {"type": "object", "properties": {"text": {"type": "string", "maxLength": 3}}, "required": ["text"], "additionalProperties": false}
  },
  "required": ["to", "amount", "token"],
  "additionalProperties": false
}`

func TestValidateArgs(t *testing.T) {
	cases := []struct {
		name string
		args string
		ok   bool
	}{
		{"minimal", `{"to":"[ADDR_1]","amount":"0.1","token":"ETH"}`, true},
		{"all fields and whitespace", ` { "to" : "[CONTACT_2]", "amount": "12", "token": "ETH", "count": -3, "note": {"text": "héé"} } `, true},
		{"escaped value equals enum member", `{"to":"[ADDR_\u0031]","amount":"1","token":"ETH"}`, true},
		{"missing required", `{"to":"[ADDR_1]","amount":"1"}`, false},
		{"unknown property", `{"to":"[ADDR_1]","amount":"1","token":"ETH","memo":"x"}`, false},
		{"unknown property is case sensitive", `{"To":"[ADDR_1]","amount":"1","token":"ETH"}`, false},
		{"repeated key", `{"to":"[ADDR_1]","to":"[ADDR_9]","amount":"1","token":"ETH"}`, false},
		{"value outside enum", `{"to":"[ADDR_9]","amount":"1","token":"ETH"}`, false},
		{"pattern mismatch", `{"to":"[ADDR_1]","amount":"1e3","token":"ETH"}`, false},
		{"pattern is checked after decoding", `{"to":"[ADDR_1]","amount":"1\n","token":"ETH"}`, false},
		{"maxLength counts runes", `{"to":"[ADDR_1]","amount":"1","token":"ETH","note":{"text":"hééé"}}`, false},
		{"const mismatch", `{"to":"[ADDR_1]","amount":"1","token":"USDC"}`, false},
		{"wrong type for string", `{"to":"[ADDR_1]","amount":1,"token":"ETH"}`, false},
		{"integer with fraction", `{"to":"[ADDR_1]","amount":"1","token":"ETH","count":1.5}`, false},
		{"integer as string", `{"to":"[ADDR_1]","amount":"1","token":"ETH","count":"1"}`, false},
		{"null for object", `null`, false},
		{"array for object", `[]`, false},
		{"empty args", ``, false},
		{"trailing data", `{"to":"[ADDR_1]","amount":"1","token":"ETH"} {}`, false},
		{"nested unknown property", `{"to":"[ADDR_1]","amount":"1","token":"ETH","note":{"text":"a","x":"b"}}`, false},
		{"nested missing required", `{"to":"[ADDR_1]","amount":"1","token":"ETH","note":{}}`, false},
		{"truncated", `{"to":"[ADDR_1]","amount":"1","token":"ETH"`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateArgs(json.RawMessage(transferSchema), json.RawMessage(tc.args))
			if tc.ok && err != nil {
				t.Fatalf("ValidateArgs = %v, want nil", err)
			}
			if !tc.ok {
				if err == nil {
					t.Fatal("ValidateArgs = nil, want an args error")
				}
				if !errors.Is(err, ErrMalformedOutput) {
					t.Fatalf("args error %v does not wrap ErrMalformedOutput", err)
				}
			}
		})
	}
}

func TestValidateArgsErrorsNeverQuoteValues(t *testing.T) {
	err := ValidateArgs(json.RawMessage(transferSchema), json.RawMessage(`{"to":"[ADDR_1]","amount":"1","token":"ETH","sk-canary-value":"x"}`))
	if err == nil || strings.Contains(err.Error(), "canary") {
		t.Fatalf("err = %v", err)
	}
	err = ValidateArgs(json.RawMessage(transferSchema), json.RawMessage(`{"to":"sk-canary-value","amount":"1","token":"ETH"}`))
	if err == nil || strings.Contains(err.Error(), "canary") {
		t.Fatalf("err = %v", err)
	}
}

func TestValidateArgsRejectsSchemasOutsideTheSubset(t *testing.T) {
	cases := map[string]string{
		"unknown keyword":                  `{"type":"string","format":"email"}`,
		"description is not in the subset": `{"type":"string","description":"x"}`,
		"number type":                      `{"type":"number"}`,
		"null type":                        `{"type":"null"}`,
		"type list":                        `{"type":["string","null"]}`,
		"empty schema accepts anything":    `{}`,
		"object without additionalProps":   `{"type":"object","properties":{}}`,
		"additionalProperties true":        `{"type":"object","additionalProperties":true}`,
		"additionalProperties schema":      `{"type":"object","additionalProperties":{"type":"string"}}`,
		"properties without object type":   `{"properties":{},"additionalProperties":false,"enum":["a"]}`,
		"pattern without string type":      `{"type":"integer","pattern":"^1$"}`,
		"maxLength without string type":    `{"enum":["a"],"maxLength":1}`,
		"negative maxLength":               `{"type":"string","maxLength":-1}`,
		"fractional maxLength":             `{"type":"string","maxLength":1.5}`,
		"bad pattern":                      `{"type":"string","pattern":"(?=x)"}`,
		"null pattern":                     `{"type":"string","pattern":null}`,
		"empty enum":                       `{"enum":[]}`,
		"null enum":                        `{"enum":null}`,
		"object enum member":               `{"enum":[{"a":1}]}`,
		"fractional enum member":           `{"enum":[1.5]}`,
		"required not in properties":       `{"type":"object","properties":{},"required":["a"],"additionalProperties":false}`,
		"repeated required":                `{"type":"object","properties":{"a":{"const":"x"}},"required":["a","a"],"additionalProperties":false}`,
		"null required":                    `{"type":"object","properties":{},"required":null,"additionalProperties":false}`,
		"enum on object":                   `{"type":"object","additionalProperties":false,"enum":["a"]}`,
		"repeated keyword":                 `{"type":"string","type":"integer"}`,
		"nested schema error":              `{"type":"object","properties":{"a":{"type":"array"}},"additionalProperties":false}`,
		"not an object":                    `"string"`,
	}
	for name, schema := range cases {
		t.Run(name, func(t *testing.T) {
			err := ValidateArgs(json.RawMessage(schema), json.RawMessage(`{}`))
			if err == nil {
				t.Fatal("ValidateArgs = nil, want a schema error")
			}
			if errors.Is(err, ErrMalformedOutput) {
				t.Fatalf("schema error %v must not wrap ErrMalformedOutput", err)
			}
		})
	}
}

func TestValidateArgsEnumAndConstWithoutType(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","properties":{"n":{"enum":["1",2]},"k":{"const":7}},"additionalProperties":false}`)
	for args, ok := range map[string]bool{
		`{"n":"1"}`:  true,
		`{"n":2}`:    true,
		`{"n":1}`:    false,
		`{"n":"2"}`:  false,
		`{"n":true}`: false,
		`{"k":7}`:    true,
		`{"k":"7"}`:  false,
		`{}`:         true,
	} {
		err := ValidateArgs(schema, json.RawMessage(args))
		if (err == nil) != ok {
			t.Errorf("ValidateArgs(%s) = %v, want ok=%v", args, err, ok)
		}
	}
}

func TestCheckSchema(t *testing.T) {
	if err := CheckSchema(json.RawMessage(transferSchema)); err != nil {
		t.Fatalf("CheckSchema(transferSchema) = %v", err)
	}
	err := CheckSchema(json.RawMessage(`{"type":"string","minLength":1}`))
	if err == nil || errors.Is(err, ErrMalformedOutput) {
		t.Fatalf("CheckSchema(minLength) = %v, want a schema error", err)
	}
}

func TestBoundedArraySchema(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","properties":{"assets":{"type":"array","items":{"type":"string","enum":["ETH","USDC"]},"maxItems":2}},"required":["assets"],"additionalProperties":false}`)
	for _, tc := range []struct {
		args string
		ok   bool
	}{
		{`{"assets":[]}`, true},
		{`{"assets":["ETH","USDC"]}`, true},
		{`{"assets":["ETH","USDC","ETH"]}`, false},
		{`{"assets":["unlisted"]}`, false},
		{`{"assets":[{"asset":"ETH"}]}`, false},
		{`{"assets":null}`, false},
		{`{"assets":"ETH"}`, false},
	} {
		err := ValidateArgs(schema, json.RawMessage(tc.args))
		if tc.ok && err != nil || !tc.ok && !errors.Is(err, ErrMalformedOutput) {
			t.Errorf("ValidateArgs(%s) = %v, want valid=%v", tc.args, err, tc.ok)
		}
	}
}

// An array of objects with minItems and maxItems takes 1 to 3 ordered items, each of which
// meets the item schema.
func TestArrayOfObjectsWithMinItems(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","properties":{"legs":{"type":"array","minItems":1,"maxItems":3,` +
		`"items":{"type":"object","properties":{"to":{"type":"string","pattern":"^\\[ADDR_[1-9]\\]$"},"amount":{"type":"string"}},"required":["to","amount"],"additionalProperties":false}}},` +
		`"required":["legs"],"additionalProperties":false}`)
	if err := CheckSchema(schema); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args, path string
	}{
		{`{"legs":[{"to":"[ADDR_1]","amount":"1"}]}`, ""},
		{`{"legs":[{"to":"[ADDR_1]","amount":"1"},{"to":"[ADDR_2]","amount":"2"},{"to":"[ADDR_3]","amount":"3"}]}`, ""},
		{`{"legs":[]}`, "args.legs"},
		{`{"legs":[{"to":"[ADDR_1]","amount":"1"},{"to":"[ADDR_2]","amount":"2"},{"to":"[ADDR_3]","amount":"3"},{"to":"[ADDR_4]","amount":"4"}]}`, "args.legs"},
		{`{"legs":[{"to":"[ADDR_1]","amount":"1"},{"to":"0xabc","amount":"2"}]}`, "args.legs[1].to"},
		{`{"legs":[{"to":"[ADDR_1]"}]}`, "args.legs[0]"},
	} {
		err := ValidateArgs(schema, json.RawMessage(tc.args))
		var argErr *ArgsError
		switch {
		case tc.path == "" && err != nil:
			t.Errorf("ValidateArgs(%s) = %v", tc.args, err)
		case tc.path != "" && (!errors.As(err, &argErr) || argErr.Path != tc.path):
			t.Errorf("ValidateArgs(%s) = %v, want an error at %s", tc.args, err, tc.path)
		}
	}
}

func TestBoundedArrayRejectsUnsupportedForms(t *testing.T) {
	for _, schema := range []string{
		`{"type":"array","items":{"type":"string"}}`,
		`{"type":"array","maxItems":2}`,
		`{"type":"array","items":[{"type":"string"}],"maxItems":2}`,
		`{"type":"array","items":{"type":"string"},"maxItems":-1}`,
		`{"type":"array","items":{"type":"string"},"maxItems":1.5}`,
		`{"type":"array","items":{"type":"string"},"maxItems":null}`,
		`{"type":"array","items":{"type":"string"},"maxItems":2,"const":1}`,
		`{"type":"string","items":{"type":"string"}}`,
		`{"type":"string","maxItems":2}`,
		`{"type":"string","minItems":1}`,
		`{"type":"array","items":{"type":"string"},"minItems":3,"maxItems":2}`,
		`{"type":"array","items":{"type":"string"},"minItems":-1,"maxItems":2}`,
	} {
		if err := CheckSchema(json.RawMessage(schema)); err == nil {
			t.Errorf("CheckSchema(%s) accepted an unsupported schema", schema)
		}
	}
}

func TestCompileSchemaReusable(t *testing.T) {
	raw := json.RawMessage(`{"type":"object","properties":{"id":{"type":"string","pattern":"^[0-9]+$","maxLength":4}},"required":["id"],"additionalProperties":false}`)
	compiled, err := CompileSchema(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := compiled.Validate(json.RawMessage(`{"id":"42"}`)); err != nil {
		t.Fatalf("valid args failed: %v", err)
	}
	var argErr *ArgsError
	if err := compiled.Validate(json.RawMessage(`{"id":"abc"}`)); !errors.As(err, &argErr) || argErr.Path != "args.id" {
		t.Fatalf("invalid pattern = %v, want ArgsError at args.id", err)
	}
	var nilSchema *CompiledSchema
	if err := nilSchema.Validate(json.RawMessage(`{}`)); err == nil {
		t.Fatal("nil CompiledSchema accepted args")
	}
}
