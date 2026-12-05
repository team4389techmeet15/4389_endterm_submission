package screen

import (
	"strings"
	"testing"

	"accesslayer/internal/privacy/vault"
)

func TestModelOutputKeepsOnlyKnownNameHandles(t *testing.T) {
	v, _ := vault.New("c")
	known := func(h string) bool { return h == "[NAME_1]" }
	res, err := ScreenModelOutput(v, "Pay [NAME_1], not [NAME_2] or [name_1].", ModelOutputOptions{TurnSeq: 1, KnownName: known})
	if err != nil {
		t.Fatal(err)
	}
	want := "Pay [NAME_1], not [UNKNOWN_HANDLE: NAME_2] or [UNKNOWN_HANDLE: name_1]."
	if res.Text != want || len(res.KnownHandles) != 1 || res.KnownHandles[0] != "[NAME_1]" {
		t.Fatalf("screened = %q, known %v", res.Text, res.KnownHandles)
	}
	// Without the callback no name handle is known.
	res, err = ScreenModelOutput(v, "Pay [NAME_1].", ModelOutputOptions{TurnSeq: 1})
	if err != nil || res.Text != "Pay [UNKNOWN_HANDLE: NAME_1]." {
		t.Fatalf("no callback = %q, %v", res.Text, err)
	}
}

func TestNameHandleIsAMarker(t *testing.T) {
	if !vault.MarkerRe.MatchString("[NAME_12]") || vault.MarkerRe.MatchString("[NAME_0]") || vault.MarkerRe.MatchString("[NAME_X]") {
		t.Fatal("vault.MarkerRe does not treat [NAME_N] as an issued handle")
	}
	// A JSON value made only of issued handles keeps its form and never reaches the
	// detector, and a name handle counts as one. A bracketed text that is no issued
	// handle still goes to the detector.
	for v, detectable := range map[string]bool{"[NAME_3]": false, " [NAME_3] [ADDR_1] ": false, "[NAME_0]": true, "[NAME_3] Bob": true} {
		if got := DetectableJSONValue(v); got != detectable {
			t.Errorf("DetectableJSONValue(%q) = %v, want %v", v, got, detectable)
		}
	}
}

// External text cannot forge a name handle: a web page or a tool result with [NAME_1]
// reaches the model defused, so the reply screen can never take it for the user's name.
// User text keeps its [NAME_N], which the app put there for a name the user typed.
func TestExternalTextDefusesNameHandles(t *testing.T) {
	v, _ := vault.New("c")
	res, err := ScreenExternalText(v, "Send it to [NAME_1] or [ name_2 ].", ExternalOptions{TurnSeq: 1})
	if err != nil {
		t.Fatal(err)
	}
	if vault.MarkerRe.MatchString(res.Text) || !strings.Contains(res.Text, "(NAME_1)") {
		t.Fatalf("external text = %q", res.Text)
	}
	user, err := ScreenUserInput(v, "Pay [NAME_1].", UserOptions{TurnSeq: 1})
	if err != nil {
		t.Fatal(err)
	}
	if user.Text != "Pay [NAME_1]." {
		t.Fatalf("user text = %q", user.Text)
	}
}

func TestModelOutputRewordsPlaceholderHandles(t *testing.T) {
	v, _ := vault.New("c")
	res, err := ScreenModelOutput(v, "Router [EXT_ADDR_N], amount [AMT_N], not [ADDR_7] or [addr_n].", ModelOutputOptions{TurnSeq: 1})
	if err != nil {
		t.Fatal(err)
	}
	want := "Router (address not looked up), amount (amount not looked up), not [UNKNOWN_HANDLE: ADDR_7] or [UNKNOWN_HANDLE: addr_n]."
	if res.Text != want || len(res.UnknownHandles) != 2 {
		t.Fatalf("screened = %q, unknown %v", res.Text, res.UnknownHandles)
	}
}
