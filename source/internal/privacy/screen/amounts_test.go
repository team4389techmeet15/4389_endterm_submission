package screen_test

import (
	"errors"
	"strings"
	"testing"

	"accesslayer/internal/privacy/screen"
	"accesslayer/internal/privacy/vault"
)

func amountsAt(spans ...[2]int) []screen.TypedAmount {
	out := make([]screen.TypedAmount, len(spans))
	for i, s := range spans {
		out[i] = screen.TypedAmount{Start: s[0], End: s[1]}
	}
	return out
}

// Each typed amount becomes a trusted handle, and equal digits share one handle.
func TestMaskTypedAmountsMintsTrustedHandles(t *testing.T) {
	v, _ := vault.New("c")
	text := "send 5 USDC and 5 ETH to [ADDR_1]"
	masked, toInput, refs, err := screen.MaskTypedAmounts(v, text, amountsAt([2]int{5, 6}, [2]int{16, 17}), 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if masked != "send [AMT_1] USDC and [AMT_1] ETH to [ADDR_1]" || len(refs) != 2 {
		t.Fatalf("masked = %q, refs %v", masked, refs)
	}
	for _, ref := range refs {
		e, err := v.ResolveTrusted(ref)
		if err != nil || e.Kind != vault.KindAmount || e.CanonicalValue != "5" {
			t.Fatalf("entry = %+v, %v", e, err)
		}
	}
	if len(toInput) != len(masked)+1 || toInput[strings.Index(masked, " USDC")] != 6 || toInput[len(masked)] != len(text) {
		t.Fatalf("offset map = %v", toInput)
	}
}

func TestMaskTypedAmountsRefusesBadSpans(t *testing.T) {
	text := "send 5 USDC to [ADDR_1]"
	for name, spans := range map[string][][2]int{
		"out of order":    {{5, 6}, {0, 4}},
		"empty":           {{5, 5}},
		"past the end":    {{20, 40}},
		"over a handle":   {{15, 23}},
		"inside a handle": {{21, 22}},
		"not digits":      {{0, 4}},
		"overlapping":     {{5, 6}, {5, 6}},
		"starts negated":  {{-1, 6}},
	} {
		v, _ := vault.New("c")
		if _, _, _, err := screen.MaskTypedAmounts(v, text, amountsAt(spans...), 1, 1); err == nil {
			t.Errorf("%s: spans %v were accepted", name, spans)
		}
	}
	v, _ := vault.New("c")
	long := "send " + strings.Repeat("1", 65) + " USDC"
	if _, _, _, err := screen.MaskTypedAmounts(v, long, amountsAt([2]int{5, 70}), 1, 1); !errors.Is(err, screen.ErrAmountTooLong) {
		t.Fatalf("a 65-digit amount = %v, want ErrAmountTooLong", err)
	}
}

// Recording keeps the text and adds what the user typed around the digits to their entry:
// the asset symbol right after them and the tag of a sign right before them. A match of the
// scanner's word path ("5 USD worth of ETH") is recorded with no binding.
func TestRecordTypedAmountsKeepsBindings(t *testing.T) {
	text := "pay $5 of ETH, 5 USDC, 5 $ETH and 5 USD worth of ETH"
	amounts := screen.TypedAmounts(text, []string{"ETH", "USDC"})
	if len(amounts) != 4 {
		t.Fatalf("typed amounts = %+v", amounts)
	}
	for _, bindingsOnly := range []bool{false, true} {
		v, _ := vault.New("c")
		refs, err := screen.RecordTypedAmounts(v, text, amounts, bindingsOnly, 1, 1)
		if err != nil || len(refs) != 4 || refs[0] != refs[3] {
			t.Fatalf("refs = %v, %v", refs, err)
		}
		e, err := v.ResolveTrusted(refs[0])
		if err != nil {
			t.Fatal(err)
		}
		meta, err := e.ParsedAmountMeta()
		if err != nil || strings.Join(meta.TypedAssets, ",") != "ETH,USDC" || strings.Join(meta.TypedFiat, ",") != "USD" || meta.BindingsOnly != bindingsOnly {
			t.Fatalf("bindings = %+v, %v", meta, err)
		}
		// Trailing ISO fiat code sets the fiat tag with no crypto asset binding.
		refs, err = screen.RecordTypedAmounts(v, "7 USD worth of ETH", screen.TypedAmounts("7 USD worth of ETH", []string{"ETH"}), bindingsOnly, 1, 1)
		if err != nil || len(refs) != 1 {
			t.Fatalf("word path refs = %v, %v", refs, err)
		}
		e, _ = v.ResolveTrusted(refs[0])
		if meta, _ := e.ParsedAmountMeta(); len(meta.TypedAssets) != 0 || strings.Join(meta.TypedFiat, ",") != "USD" {
			t.Fatalf("word path bindings = %+v", meta)
		}
	}
	// A record a model sees as a handle drops the mark; a later bindings-only record of the
	// same digits does not bring it back.
	v, _ := vault.New("c")
	refs, _ := screen.RecordTypedAmounts(v, "pay 9 USDC", screen.TypedAmounts("pay 9 USDC", []string{"USDC"}), true, 1, 1)
	if _, err := screen.RecordTypedAmounts(v, "pay 9 USDC", screen.TypedAmounts("pay 9 USDC", []string{"USDC"}), false, 2, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := screen.RecordTypedAmounts(v, "pay 9 USDC", screen.TypedAmounts("pay 9 USDC", []string{"USDC"}), true, 3, 3); err != nil {
		t.Fatal(err)
	}
	e, _ := v.ResolveTrusted(refs[0])
	if meta, _ := e.ParsedAmountMeta(); meta.BindingsOnly {
		t.Fatalf("a masked record kept the bindings-only mark: %+v", meta)
	}
}
