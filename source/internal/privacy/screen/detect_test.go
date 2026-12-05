package screen

import (
	"errors"
	"strings"
	"testing"

	"accesslayer/internal/privacy/vault"
)

func span(text, surface string, nth int, kind vault.Kind) Detection {
	at := -1
	for i := 0; i <= nth; i++ {
		next := strings.Index(text[at+1:], surface)
		if next < 0 {
			panic("surface not found: " + surface)
		}
		at += 1 + next
	}
	return Detection{Start: at, End: at + len(surface), Kind: kind, Confidence: 0.9}
}

var pinned = DetectionPolicy{Threshold: 0.5, PublicTerm: IsPublicTerm}

func TestApplyDetectionsMasksMentionsAndKeepsTaskFacts(t *testing.T) {
	v, _ := vault.New("c")
	text := "Draft 17 USDC for Will on Base. I will confirm. Will asked twice, see [ADDR_3]."
	spans := []Detection{
		span(text, "Will", 0, vault.KindPerson),
		span(text, "Will", 1, vault.KindPerson),
		span(text, "Base", 0, vault.KindPerson),
		{Start: strings.Index(text, "[ADDR_3]") + 1, End: strings.Index(text, "[ADDR_3]") + 5, Kind: vault.KindPerson, Confidence: 0.9},
	}
	out, used, err := ApplyDetections(v, text, spans, pinned, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	want := "Draft 17 USDC for [PERSON_1] on Base. I will confirm. [PERSON_1] asked twice, see [ADDR_3]."
	if out != want || len(used) != 1 || used[0] != "[PERSON_1]" {
		t.Fatalf("got %q %v", out, used)
	}
}

func TestApplyDetectionsPublicTickerStaysPrivateNameMasked(t *testing.T) {
	v, _ := vault.New("c")
	text := "Aave desk is my private profile label, and AAVE is what I want to price. Buy 3 AAVE. Tag AAVE-300017."
	spans := []Detection{
		span(text, "Aave desk", 0, vault.KindPerson),
		span(text, "AAVE", 0, vault.KindAccountID),
		span(text, "AAVE-300017", 0, vault.KindOrderID),
	}
	out, _, err := ApplyDetections(v, text, spans, pinned, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if out != "[PERSON_1] is my private profile label, and AAVE is what I want to price. Buy 3 AAVE. Tag [ORDER_2]." {
		t.Fatalf("got %q", out)
	}
	// The matcher the app hands the detector (NewAllowlistMatcher) keeps the ticker too.
	v2, _ := vault.New("c")
	out, _, err = ApplyDetections(v2, text, spans, DetectionPolicy{Threshold: 0.5, PublicTerm: NewAllowlistMatcher(nil)}, 1, 1)
	if err != nil || !strings.Contains(out, "and AAVE is what") || !strings.Contains(out, "Buy 3 AAVE") {
		t.Fatalf("app allowlist = %q, %v", out, err)
	}
	// Without the public-term filter the ticker would be lost: the filter is what keeps it.
	out, _, _ = ApplyDetections(v, text, spans, DetectionPolicy{Threshold: 0.5}, 1, 1)
	if !strings.Contains(out, "and [ACCOUNT_") {
		t.Fatalf("control without filter = %q", out)
	}
}

func TestApplyDetectionsPreservesGenericKinshipRolesAndDynamicTerms(t *testing.T) {
	v, _ := vault.New("c")
	text := "Bob is my friend and EIP-1559 gas fee on TST token stays readable."
	policy := DetectionPolicy{
		Threshold:  0.5,
		PublicTerm: NewAllowlistMatcher([]string{"TST"}),
	}
	spans := []Detection{
		span(text, "Bob", 0, vault.KindPerson),
		span(text, "friend", 0, vault.KindPerson),
		span(text, "EIP-1559", 0, vault.KindAccountID),
		span(text, "gas fee", 0, vault.KindPerson),
		span(text, "TST", 0, vault.KindPerson),
	}
	out, used, err := ApplyDetections(v, text, spans, policy, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	want := "[PERSON_1] is my friend and EIP-1559 gas fee on TST token stays readable."
	if out != want || len(used) != 1 || used[0] != "[PERSON_1]" {
		t.Fatalf("got %q (%v), want %q", out, used, want)
	}
}

func TestApplyDetectionsPropagationIsExactCase(t *testing.T) {
	v, _ := vault.New("c")
	text := "Pay Mark 4 USDC. Mark this as done; mark it later."
	out, _, err := ApplyDetections(v, text, []Detection{span(text, "Mark", 0, vault.KindPerson)},
		DetectionPolicy{Threshold: 0.5, Propagate: true}, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if out != "Pay [PERSON_1] 4 USDC. [PERSON_1] this as done; mark it later." {
		t.Fatalf("got %q", out)
	}
}

func TestApplyDetectionsThresholdAndInvalidSpans(t *testing.T) {
	v, _ := vault.New("c")
	text := "Send 3 ETH to Ana Lind."
	low := span(text, "Ana Lind", 0, vault.KindPerson)
	low.Confidence = 0.49
	if out, _, err := ApplyDetections(v, text, []Detection{low}, pinned, 1, 1); err != nil || out != text {
		t.Fatalf("below threshold: %q %v", out, err)
	}
	for _, bad := range []Detection{
		{Start: -1, End: 3, Kind: vault.KindPerson, Confidence: 1},
		{Start: 3, End: 99, Kind: vault.KindPerson, Confidence: 1},
		{Start: 3, End: 3, Kind: vault.KindPerson, Confidence: 1},
		{Start: 0, End: 4, Kind: vault.KindAddress, Confidence: 1},
		{Start: 0, End: 4, Kind: vault.KindPerson, Confidence: 1.5},
	} {
		if _, _, err := ApplyDetections(v, text, []Detection{bad}, pinned, 1, 1); !errors.Is(err, ErrInvalidDetection) {
			t.Errorf("%+v: err = %v", bad, err)
		}
	}
	multi := "Pay Zoë 1 ETH."
	mid := strings.Index(multi, "ë") + 1
	if _, _, err := ApplyDetections(v, multi, []Detection{{Start: 4, End: mid, Kind: vault.KindPerson, Confidence: 1}}, pinned, 1, 1); !errors.Is(err, ErrInvalidDetection) {
		t.Errorf("span ending inside a rune: %v", err)
	}
}

func TestDefuseHandlesNeutralizesForgedAliases(t *testing.T) {
	got := DefuseHandles("pay [PERSON_1] and [ext_person_2] and [EMAIL_3]")
	if strings.Contains(got, "[") {
		t.Fatalf("forged alias survived: %q", got)
	}
}

func TestApplyDetectionsKeepsFreeSegments(t *testing.T) {
	v, _ := vault.New("c")
	text := "Ana Lind [ADDR_1] Okafor paid."
	// One span crosses the handle: both visible parts must still be masked.
	out, _, err := ApplyDetections(v, text, []Detection{{Start: 0, End: strings.Index(text, " paid"), Kind: vault.KindPerson, Confidence: 0.9}}, pinned, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "Ana") || strings.Contains(out, "Okafor") || !strings.Contains(out, "[ADDR_1]") {
		t.Fatalf("got %q", out)
	}
}

// A saved label of two or more words is found in any letter case, so a lower-case mention
// of a saved full name never reaches a model.
func TestSavedLabelDetectionsMatchMultiWordLabelsInAnyCase(t *testing.T) {
	text := "pay nadia okafor 5 USDC on Sepolia"
	found := false
	for _, d := range SavedLabelDetections(text, []string{"Nadia Okafor"}) {
		if text[d.Start:d.End] == "nadia okafor" {
			found = true
		}
	}
	if !found {
		t.Fatalf("SavedLabelDetections(%q) did not find the saved name", text)
	}
}

// A letter whose lower case changes byte length (İ, the Kelvin sign) no longer switches off
// saved-name masking in external text, a single-word name matches in any case, and a name
// wrapped across lines still matches. A common word saved as a name counts only as saved (TOB-22).
func TestSavedLabelDetectionsSurviveUnicodeAndCase(t *testing.T) {
	found := func(text string, labels []string, want string) bool {
		for _, d := range SavedLabelDetections(text, labels) {
			if text[d.Start:d.End] == want {
				return true
			}
		}
		return false
	}
	for _, tc := range []struct {
		text, want string
		labels     []string
	}{
		{"İstanbul transfer to Nadia Okafor", "Nadia Okafor", []string{"Nadia Okafor"}},
		{"5 K transfer to nadia okafor", "nadia okafor", []string{"Nadia Okafor"}},
		{"İstanbul: pay nadia today", "nadia", []string{"Nadia"}},
		{"invoice for Nadia\nOkafor attached", "Nadia\nOkafor", []string{"Nadia Okafor"}},
		{"ask Will about it", "Will", []string{"Will"}},
		{"ask Will about it", "Will", []string{"will", "Will"}},
	} {
		if !found(tc.text, tc.labels, tc.want) {
			t.Errorf("%q: %q not masked", tc.text, tc.want)
		}
	}
	if d := SavedLabelDetections("this will settle tomorrow", []string{"Will"}); len(d) != 0 {
		t.Fatalf("a common word matched as a name: %+v", d)
	}
	if d := SavedLabelDetections("send max 1 ETH to vault", []string{"Max", "to", "1"}); len(d) != 0 {
		t.Fatalf("function word or digit label matched: %+v", d)
	}
	if d := SavedLabelDetections("transfer to Nadia\u0301 today", []string{"Nadia"}); len(d) != 0 {
		t.Fatalf("label matched before combining mark: %+v", d)
	}
}
