package turntrace

import (
	"encoding/json"
	"errors"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"accesslayer/internal/model"
	"accesslayer/internal/turn"
)

func TestArgsShape(t *testing.T) {
	cat := newCatalog(testSnapshot(t), nil, nil)
	draft, balance := cat.schemaOf("draft_payment"), cat.schemaOf("get_balance")
	for _, tc := range []struct {
		name   string
		args   string
		schema *schema
		want   ArgsShape
	}{
		{"handles of each form", `{"to":"[contact_7]","amount":"[ AMT_2 ]","items":[]}`, draft,
			ArgsShape{Keys: map[string]string{"to": "handle:CONTACT", "amount": "handle:AMT", "items": "array(0)"}}},
		{"a handle's suffix never prints", `{"to":"[ADDR_ALICE_1]","amount":"[EXT_ZK_ADDR_x]"}`, draft,
			ArgsShape{Keys: map[string]string{"to": "handle:ADDR", "amount": "handle:EXT_ZK_ADDR"}}},
		{"my wallet and names", `{"account":"[MY_WALLET]","asset":"[NAME_2]"}`, balance,
			ArgsShape{Keys: map[string]string{"account": "handle:MY_WALLET", "asset": "handle:NAME"}}},
		{"text around a handle is a string", `{"account":"to [CONTACT_1]","asset":"USDC"}`, balance,
			ArgsShape{Keys: map[string]string{"account": "string(14)", "asset": "enum:USDC"}}},
		{"a value outside the enum is a string", `{"account":"x","asset":"BTC"}`, balance,
			ArgsShape{Keys: map[string]string{"account": "string(1)", "asset": "string(3)"}}},
		{"const and the JSON types", `{"chain":"sepolia","urgent":false,"count":1.5,"to":null,"items":[{"to":"a"},{"to":"b"}],"amount":{"v":1}}`, draft,
			ArgsShape{Keys: map[string]string{"chain": "enum:sepolia", "urgent": "bool", "count": "number", "to": "null", "items": "array(2)", "amount": "object"}}},
		{"a string length is its bytes", `{"to":"héllo"}`, draft, ArgsShape{Keys: map[string]string{"to": "string(6)"}}},
		{"keys outside the schema are counted, never named", `{"to":"[CONTACT_1]","0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed":1,"memo":"x"}`, draft,
			ArgsShape{Keys: map[string]string{"to": "handle:CONTACT"}, UnknownKeys: 2}},
		{"without a schema every key is unknown", `{"to":"[CONTACT_1]","amount":"1"}`, nil, ArgsShape{Keys: map[string]string{}, UnknownKeys: 2}},
		{"empty object", `{}`, draft, ArgsShape{Keys: map[string]string{}}},
		{"an array", `[{"to":"x"}]`, draft, ArgsShape{NotAnObject: true, Keys: map[string]string{}}},
		{"a string", `"{\"to\":1}"`, draft, ArgsShape{NotAnObject: true, Keys: map[string]string{}}},
		{"nothing", ``, draft, ArgsShape{NotAnObject: true, Keys: map[string]string{}}},
		{"not JSON", `{"to":`, draft, ArgsShape{NotAnObject: true, Keys: map[string]string{}}},
		{"data after the object", `{"to":"a"} {"to":"b"}`, draft, ArgsShape{NotAnObject: true, Keys: map[string]string{}}},
	} {
		if got := argsShape([]byte(tc.args), tc.schema); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: argsShape(%s) = %+v, want %+v", tc.name, tc.args, got, tc.want)
		}
	}
}

// Every kind in handleKinds is a handle that turn.HandlePattern accepts, and the list holds
// every kind that the pattern names, so a new kind cannot print as a handle's raw text.
func TestHandleKindsMatchTheHandlePattern(t *testing.T) {
	pattern := regexp.MustCompile(`^(?:` + turn.HandlePattern() + `)$`)
	for _, k := range handleKinds {
		if !pattern.MatchString("[" + k + "_1]") {
			t.Errorf("turn.HandlePattern rejects [%s_1]", k)
		}
		if got, ok := handleKind("[" + k + "_12]"); !ok || got != k {
			t.Errorf("handleKind([%s_12]) = %q, %v", k, got, ok)
		}
	}
	if got, ok := handleKind("[MY_WALLET]"); !ok || got != myWalletHandle {
		t.Errorf("handleKind([MY_WALLET]) = %q, %v", got, ok)
	}
	src := turn.HandlePattern()
	m := regexp.MustCompile(`\(\?:EXT_\)\?\(\?:([A-Z_|]+)\)`).FindStringSubmatch(src)
	if m == nil || !strings.Contains(src, myWalletHandle) || !strings.Contains(src, "|NAME_") {
		t.Fatalf("turn.HandlePattern changed shape: %s", src)
	}
	var want []string
	for _, k := range strings.Split(m[1], "|") {
		want = append(want, k, "EXT_"+k)
	}
	want = append(want, "NAME")
	got := slices.Clone(handleKinds)
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("handleKinds = %v, the pattern names %v", got, want)
	}
	for _, s := range []string{"[FOO_1]", "[CONTACT]", "CONTACT_1", "[CONTACT_1] ", "[MY_WALLET_1]"} {
		if _, ok := handleKind(s); ok {
			t.Errorf("handleKind(%q) accepted a value that is not one handle", s)
		}
	}
}

func TestFieldSchema(t *testing.T) {
	draft := newCatalog(testSnapshot(t), nil, nil).schemaOf("draft_payment")
	for _, tc := range []struct {
		field string
		ok    bool
	}{
		{"", true},
		{"to", true},
		{"items", true},
		{"items[0]", true},
		{"items[12].to", true},
		{"nope", false},
		{"to.sub", false},
		{"items.to", false},
		{"items[x]", false},
		{"items[]", false},
		{"items[0]x", false},
		{"items[0][1]", false},
		{"items[0].to.x", false},
		{"[0]", false},
		{"0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed", false},
		{".to", false},
	} {
		if _, ok := fieldSchema(draft, tc.field); ok != tc.ok {
			t.Errorf("fieldSchema(%q) ok = %v, want %v", tc.field, ok, tc.ok)
		}
	}
	if _, ok := fieldSchema(nil, "to"); ok {
		t.Error("a field passed without a schema")
	}
}

// problemSchema reaches every phrase of model.ValidateArgs.
const problemSchema = `{"type":"object","properties":{
	"s":{"type":"string","maxLength":2},"p":{"type":"string","pattern":"^a$"},"i":{"type":"integer"},"b":{"type":"boolean"},
	"e":{"enum":["x"]},"c":{"const":"k"},"n":{"type":"object","properties":{"r":{"type":"string"}},"required":["r"],"additionalProperties":false},
	"a":{"type":"array","items":{"type":"string"},"minItems":1,"maxItems":1}
},"required":["s"],"additionalProperties":false}`

// argProblems holds exactly the fixed phrases that model.ValidateArgs writes, and the phrase
// that names a missing property passes only for a property of the field's schema.
func TestProblemPhrasesMatchValidateArgs(t *testing.T) {
	if err := model.CheckSchema(json.RawMessage(problemSchema)); err != nil {
		t.Fatal(err)
	}
	var root *schema
	if err := json.Unmarshal([]byte(problemSchema), &root); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, args := range []string{
		`[1]`, `{"s":"a","zz":1}`, `{}`, `{"s":"abc"}`, `{"s":5}`, `{"s":"a","p":"b"}`, `{"s":"a","i":"1"}`, `{"s":"a","b":1}`,
		`{"s":"a","e":true}`, `{"s":"a","e":"y"}`, `{"s":"a","c":"j"}`, `{"s":"a","n":{}}`, `{"s":"a","a":5}`, `{"s":"a","a":[]}`,
		`{"s":"a","a":["x","y"]}`,
	} {
		err := model.ValidateArgs(json.RawMessage(problemSchema), json.RawMessage(args))
		var argErr *model.ArgsError
		if !errors.As(err, &argErr) {
			t.Fatalf("ValidateArgs(%s) = %v, want an ArgsError", args, err)
		}
		res := resultView(result(t, turn.InvalidArguments(err)), root)
		if res.Field == Other || res.Problem != argErr.Detail {
			t.Errorf("ValidateArgs(%s): field %q problem %q, want the phrase %q", args, res.Field, res.Problem, argErr.Detail)
		}
		seen[argErr.Detail] = true
	}
	for p := range argProblems {
		if !seen[p] {
			t.Errorf("argProblems holds %q, which no case of ValidateArgs wrote", p)
		}
	}
	for _, tc := range []struct {
		problem string
		node    *schema
		want    string
	}{
		{`missing required property "s"`, root, `missing required property "s"`},
		{`missing required property "zz"`, root, Other},
		{`missing required property "s"`, nil, Other},
		{`missing required property s`, root, Other},
		{"not a string, value 0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed", root, Other},
		{"", root, ""},
	} {
		if got := problemClass(tc.problem, tc.node, true); got != tc.want {
			t.Errorf("problemClass(%q) = %q, want %q", tc.problem, got, tc.want)
		}
	}
}

func TestResultView(t *testing.T) {
	draft := newCatalog(testSnapshot(t), nil, nil).schemaOf("draft_payment")
	for _, tc := range []struct {
		name, raw string
		want      *Result
	}{
		{"none", "", nil},
		{"not JSON", "{", &Result{Status: Other}},
		{"ok with data", `{"status":"ok","data":{"a":1}}`, &Result{Status: "ok", DataBytes: 7}},
		{"closed lists and the token rule", `{"status":"maybe","code":"code with space","retry":"soon"}`, &Result{Status: Other, Code: Other, Retry: Other}},
		{"a tool code passes the token rule", `{"status":"error","code":"rpc_unavailable","retry":"later"}`, &Result{Status: "error", Code: "rpc_unavailable", Retry: "later"}},
		{"a field outside the schema", `{"status":"error","code":"invalid_arguments","data":{"field":"secret_key","problem":"unknown property"}}`,
			&Result{Status: "error", Code: "invalid_arguments", DataBytes: len(`{"field":"secret_key","problem":"unknown property"}`), Field: Other, Problem: "unknown property"}},
		{"field and problem only for invalid_arguments", `{"status":"error","code":"other_code","data":{"field":"to","problem":"not a string"}}`,
			&Result{Status: "error", Code: "other_code", DataBytes: len(`{"field":"to","problem":"not a string"}`)}},
		{"invalid_arguments data of another shape", `{"status":"error","code":"invalid_arguments","data":"text"}`,
			&Result{Status: "error", Code: "invalid_arguments", DataBytes: 6}},
	} {
		if got := resultView(tc.raw, draft); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: resultView = %+v, want %+v", tc.name, got, tc.want)
		}
	}
}
