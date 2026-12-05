package screen_test

import (
	"slices"
	"strconv"
	"strings"
	"testing"

	"accesslayer/internal/privacy/screen"
)

// saved gives each label its own contact ID, in order.
func saved(labels ...string) []screen.SavedLabel {
	out := make([]screen.SavedLabel, len(labels))
	for i, l := range labels {
		out[i] = screen.SavedLabel{ID: "c" + strconv.Itoa(i+1), Label: l}
	}
	return out
}

func matched(text string, labels []screen.SavedLabel) []string {
	var got []string
	for _, d := range screen.UserLabelDetections(text, labels) {
		got = append(got, text[d.Start:d.End])
	}
	return got
}

func TestUserLabelDetectionsMatchWholeWordsInAnyCase(t *testing.T) {
	labels := saved("Alice", "Mary Alice", "Bob", "USDC", "dai", "to", "Will", "Priya Raman", "ADDR")
	for _, tc := range []struct {
		text string
		want []string
	}{
		{"send 25 usdc to alice", []string{"alice"}},
		{"SEND 25 USDC TO ALICE", []string{"ALICE"}},
		{"bob ko 0.01 eth bhejna hai", []string{"bob"}},
		{"Alice को 25 USDC भेजो", []string{"Alice"}},
		{"alicent and alice_2 and alicé and alicé stay", nil},
		{"pay mary alice 5 usdc, then alice 3", []string{"mary alice", "alice"}},
		{"pay Priya   Raman 5 USDC", []string{"Priya   Raman"}},
		{"send 5 dai to [ADDR_1] and [CONTACT_2]", nil},
		{"I will pay Will", []string{"Will"}},
	} {
		if got := matched(tc.text, labels); !slices.Equal(got, tc.want) {
			t.Errorf("%q: matched %q, want %q", tc.text, got, tc.want)
		}
	}
}

func TestUserLabelDetectionsLeaveAmbiguousMentions(t *testing.T) {
	landlords := saved("Landlord", "Landlord (old flat)")
	type amb struct {
		mention string
		labels  []string
	}
	for _, tc := range []struct {
		labels    []screen.SavedLabel
		text      string
		matched   []string
		ambiguous []amb
	}{
		{landlords, "send 20 usdc to my landlord", nil, []amb{{"landlord", []string{"Landlord", "Landlord (old flat)"}}}},
		{landlords, "send 20 usdc to my LANDLORD (Old Flat)", []string{"LANDLORD (Old Flat)"}, nil},
		{saved("Bob", "Bob Smith"), "pay bob 5 usdc", nil, []amb{{"bob", []string{"Bob", "Bob Smith"}}}},
		{saved("Bob Smith", "Bob"), "pay Bob Smith 5 usdc, not Bob", []string{"Bob Smith"}, []amb{{"Bob", []string{"Bob Smith", "Bob"}}}},
		{saved("Landlord (old flat)", "Landlord (new flat)"), "pay the landlord", nil, []amb{{"landlord", []string{"Landlord (old flat)", "Landlord (new flat)"}}}},
		{saved("Landlord"), "send 20 usdc to my landlord", []string{"landlord"}, nil},
		{saved("Landlord (old flat)"), "send 20 usdc to my landlord", []string{"landlord"}, nil},
		{saved("Bob (sister)"), "pay sister 5 usdc", []string{"sister"}, nil},
		{saved("Bob (sister)"), "pay bob 5 usdc", []string{"bob"}, nil},
		{saved("Bob (sister)"), "pay Bob 5 usdc", []string{"Bob"}, nil},
		{saved("Bob Smith (sister)"), "pay bob smith 5 usdc", []string{"bob smith"}, nil},
		{saved("Bob Smith (sister)"), "pay bob 5 usdc", nil, nil},
		{saved("Bob (sister)"), "pay bob (sister) 5 usdc", []string{"bob (sister)"}, nil},
		{saved("Bob (sister)", "Ann (sister)"), "pay sister 5 usdc", nil, []amb{{"sister", []string{"Bob (sister)", "Ann (sister)"}}}},
		{saved("Bob (sister)", "Bob"), "pay bob 5 usdc", []string(nil), []amb{{"bob", []string{"Bob (sister)", "Bob"}}}},
		{saved("Alice (work)"), "check my work wallet", nil, nil},
		{saved("Alice (work)"), "pay alice 5 usdc", []string{"alice"}, nil},
		{saved("Will (uncle)"), "I will pay my uncle", []string{"uncle"}, nil},
		{saved("Bob Smith"), "pay Bob 5 usdc", []string{"Bob"}, nil},
		{saved("My landlord", "My dentist"), "send 20 usdc to my landlord", []string{"my landlord"}, nil},
	} {
		got := matched(tc.text, tc.labels)
		var ambiguous []amb
		for _, a := range screen.AmbiguousLabelMentions(tc.text, tc.labels) {
			var ls []string
			for _, c := range a.Candidates {
				ls = append(ls, c.Label)
			}
			ambiguous = append(ambiguous, amb{a.Mention, ls})
		}
		if !slices.Equal(got, tc.matched) || !slices.EqualFunc(ambiguous, tc.ambiguous, func(a, b amb) bool {
			return a.mention == b.mention && slices.Equal(a.labels, b.labels)
		}) {
			t.Errorf("%q with %v: matched %q, ambiguous %v, want %q and %v", tc.text, tc.labels, got, ambiguous, tc.matched, tc.ambiguous)
		}
	}
}

func TestUserLabelDetectionsKeepNumbersWhole(t *testing.T) {
	labels := saved("1", "Bob", "B2")
	for text, want := range map[string][]string{
		"send 10.1 eth to bob": {"bob"},
		"send 1 eth to bob":    {"bob"},
		"send 0.1 eth to bob":  {"bob"},
		"pay 1,5 eth to B2":    {"B2"},
	} {
		if got := matched(text, labels); !slices.Equal(got, want) {
			t.Errorf("%q: matched %q, want %q", text, got, want)
		}
	}
}

func TestUserLabelDetectionsFoldWidthAndCase(t *testing.T) {
	for _, tc := range []struct{ label, text, want string }{
		{"Kim", "send 5 usdc to KELVINim", "KELVINim"},
		{"Ilker", "send 5 usdc to DOTLESSlker", "DOTLESSlker"},
		{"ilker", "send 5 usdc to DOTTEDLKER", "DOTTEDLKER"},
		{"alice", "send 5 usdc to WIDEALICE", "WIDEALICE"},
		{"José", "send 5 usdc to JoseACUTE", "JoseACUTE"},
		{"Alice B", "thanks, alice" + "BREAK" + "B, send 5 usdc", ""},
	} {
		text := strings.NewReplacer("KELVIN", "K", "DOTLESS", "ı", "DOTTED", "İ",
			"WIDEALICE", "ａｌｉｃｅ", "ACUTE", "́", "BREAK", "\n").Replace(tc.text)
		want := strings.NewReplacer("KELVIN", "K", "DOTLESS", "ı", "DOTTED", "İ",
			"WIDEALICE", "ａｌｉｃｅ", "ACUTE", "́").Replace(tc.want)
		got := strings.Join(matched(text, saved(tc.label)), "")
		if got != want {
			t.Errorf("label %q in %q: matched %q, want %q", tc.label, text, got, want)
		}
	}
}

func TestCommonWordLabelNeedsSavedCase(t *testing.T) {
	for _, tc := range []struct {
		label, text string
		want        []string
	}{
		{"Will", "I will pay 5 USDC", nil},
		{"Will", "pay Will 5 USDC", []string{"Will"}},
		{"Will", "pay WILL 5 USDC", nil},
		{"Mom", "send 5 USDC to mom", []string{"mom"}},
		{"May", "may I send 5 USDC to May?", []string{"May"}},
	} {
		if got := matched(tc.text, saved(tc.label)); !slices.Equal(got, tc.want) {
			t.Errorf("label %q in %q: matched %q, want %q", tc.label, tc.text, got, tc.want)
		}
	}
	// A lowercase common word is no mention at all, so it is not ambiguous either.
	if a := screen.AmbiguousLabelMentions("I will pay", saved("Will", "Will Smith")); len(a) != 0 {
		t.Fatalf("ambiguous = %+v", a)
	}
	// Wallet and finance nouns require saved capitalization for both exact and prefix matches.
	if a := screen.AmbiguousLabelMentions("What is my main balance?", saved("Main Account", "Main Vault")); len(a) != 0 {
		t.Fatalf("lowercase main triggered ambiguity: %+v", a)
	}
	if a := screen.AmbiguousLabelMentions("Send 5 USDC to Main", saved("Main Account", "Main Vault")); len(a) != 1 || len(a[0].Candidates) != 2 {
		t.Fatalf("capitalized Main ambiguity = %+v, want 2 candidates", a)
	}
	if got := matched("What is my grant limit?", saved("Grant")); len(got) != 0 {
		t.Fatalf("lowercase grant falsely matched: %q", got)
	}
	if got := matched("Send 5 USDC to Grant", saved("Grant")); !slices.Equal(got, []string{"Grant"}) {
		t.Fatalf("capitalized Grant matched %q, want [Grant]", got)
	}
}

func TestAmbiguousMentionsCountContacts(t *testing.T) {
	for _, tc := range []struct {
		name   string
		labels []screen.SavedLabel
		text   string
		want   []string // candidate IDs, or nil for no ambiguity
	}{
		{"two contacts saved as Bob", []screen.SavedLabel{{ID: "a", Label: "Bob"}, {ID: "b", Label: "Bob"}}, "pay Bob 5 USDC", []string{"a", "b"}},
		{"Bob and Bob Smith", saved("Bob", "Bob Smith"), "pay Bob 5 USDC", []string{"c1", "c2"}},
		{"only Bob Smith", saved("Bob Smith"), "pay Bob 5 USDC", nil},
		{"lowercase with only Bob Smith", saved("Bob Smith"), "pay bob 5 USDC", nil},
		{"a word that starts a label", saved("Big Bank"), "a big wallet", nil},
		{"one contact listed twice", []screen.SavedLabel{{ID: "a", Label: "Bob"}, {ID: "a", Label: "Bob"}}, "pay Bob 5 USDC", nil},
	} {
		amb := screen.AmbiguousLabelMentions(tc.text, tc.labels)
		var got []string
		if len(amb) > 0 {
			if len(amb) != 1 || amb[0].Norm != strings.ToLower(amb[0].Mention) {
				t.Fatalf("%s: ambiguous = %+v", tc.name, amb)
			}
			for _, c := range amb[0].Candidates {
				got = append(got, c.ID)
			}
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: candidates %q, want %q", tc.name, got, tc.want)
		}
		if tc.want != nil && len(screen.UserLabelDetections(tc.text, tc.labels)) != 0 {
			t.Errorf("%s: an ambiguous mention was masked", tc.name)
		}
	}
}
