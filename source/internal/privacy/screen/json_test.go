package screen

import (
	"strings"
	"testing"
)

func TestParseJSONStringsRoundTripKeepsKeysAndNumbers(t *testing.T) {
	in := `{"venue":"Uniswap","n":1.50,"legs":[{"tx":"a"},"b",null,true],"buyer_ref":"Q-2028-5125","e":{},"f":[]}`
	strs, rebuild, ok := ParseJSONStrings(in)
	if !ok {
		t.Fatal("parse failed")
	}
	var got []string
	for _, x := range strs {
		tag := x.Key + "=" + x.Value
		if x.IsKey {
			tag = "key:" + x.Value
		} else if x.KeyIndex >= 0 && strs[x.KeyIndex].Value != x.Key {
			t.Fatalf("value %q points at key %q, holds %q", x.Value, strs[x.KeyIndex].Value, x.Key)
		}
		got = append(got, tag)
	}
	want := "key:venue venue=Uniswap key:n key:legs key:tx tx=a =b key:buyer_ref buyer_ref=Q-2028-5125 key:e key:f"
	if strings.Join(got, " ") != want {
		t.Fatalf("strings = %v", got)
	}
	values := make([]string, len(strs))
	for i, x := range strs {
		values[i] = x.Value
	}
	same, err := rebuild(values)
	if err != nil || same != in {
		t.Fatalf("identity rebuild = %s, %v", same, err)
	}
	values[8] = "[ACCOUNT_3]"
	values[7] = "buyer ref"
	out, err := rebuild(values)
	if err != nil {
		t.Fatal(err)
	}
	if exp := `{"venue":"Uniswap","n":1.50,"legs":[{"tx":"a"},"b",null,true],"buyer ref":"[ACCOUNT_3]","e":{},"f":[]}`; out != exp {
		t.Fatalf("rebuild = %s", out)
	}
	if _, err := rebuild([]string{"x"}); err == nil {
		t.Fatal("rebuild accepted a changed value count")
	}
	for _, bad := range []string{`plain text`, `{"a":1`, `{"a":1} trailing`, `"x"`, `{"a":1}{"b":2}`} {
		if _, _, ok := ParseJSONStrings(bad); ok {
			t.Errorf("parsed %q", bad)
		}
	}
}

func TestDetectableJSONValueKeepsTaskFacts(t *testing.T) {
	for _, v := range []string{"12.5 USDC", "0.0051 WETH", "1,200 DAI", "2 stETH", "75 crvUSD", "2028-03-11T13:02:30Z", "2028-11-04", "40%", "[EXT_ADDR_4]", "3", "1500", "0.25", ""} {
		if DetectableJSONValue(v) {
			t.Errorf("%q should keep its exact form", v)
		}
	}
	for _, v := range []string{"Q-2028-5125", "Alice Finch", "Uniswap", "ops hot wallet", "004512398771", "742 Evergreen", "4155550119"} {
		if !DetectableJSONValue(v) {
			t.Errorf("%q should reach the detector", v)
		}
	}
}

func TestDetectableJSONKeySkipsSchemaKeys(t *testing.T) {
	for _, k := range []string{"buyer_ref", "minOutput", "chain", "a.b", "$id"} {
		if DetectableJSONKey(k) {
			t.Errorf("schema key %q should keep its form", k)
		}
	}
	for _, k := range []string{"Alice Smith", "Anaïs", "Q-2028-5125 note"} {
		if !DetectableJSONKey(k) {
			t.Errorf("free-text key %q should reach the detector", k)
		}
	}
}
