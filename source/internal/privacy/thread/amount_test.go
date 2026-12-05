package thread_test

import (
	"context"
	"errors"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"accesslayer/internal/privacy/screen"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
)

func openAmountThread(t *testing.T) (*thread.Coordinator, *store.Store) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.CreateConversation(ctx, store.Conversation{ID: "conv-amt", Name: "c", CreatedAtMs: 1, UpdatedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	coord, err := thread.Open(ctx, st, "conv-amt", thread.Config{})
	if err != nil {
		t.Fatal(err)
	}
	return coord, st
}

func TestModelCannotMintAnAmountHandle(t *testing.T) {
	ctx := context.Background()
	coord, st := openAmountThread(t)

	handles, err := coord.RegisterAmounts(ctx, 1, []string{"250.12 USDC", "250.12 USDC"})
	if err != nil || len(handles) != 2 || handles[0] == handles[1] {
		t.Fatalf("equal amounts got handles %v, %v", handles, err)
	}
	before := coord.Snapshot()
	if _, err := coord.RegisterAmounts(ctx, 1, []string{"1 ETH", "<b>1</b> ETH"}); err == nil {
		t.Fatal("an amount that is not a plain decimal and symbol was stored")
	}
	if after := coord.Snapshot(); after.NextSeq != before.NextSeq || len(after.Entries) != len(before.Entries) {
		t.Fatalf("a refused batch kept part of itself: %+v, before %+v", after, before)
	}

	invented := "[AMT_99]"
	reply := "You have " + handles[0] + ", not " + invented + "."
	want := "You have " + handles[0] + ", not [UNKNOWN_HANDLE: AMT_99]."
	res, err := coord.ScreenModelReply(ctx, 1, reply)
	if err != nil || res.Text != want {
		t.Fatalf("screened reply = %q %v, want %q", res.Text, err, want)
	}

	reopened, err := thread.Open(ctx, st, "conv-amt", thread.Config{})
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range handles {
		ref, ok := reopened.LookupExternalHandle(h)
		if !ok {
			t.Fatalf("%s was not persisted", h)
		}
		if e, err := reopened.ResolveExternal(ref); err != nil || e.Kind != vault.KindAmount || e.CanonicalValue != "250.12 USDC" {
			t.Fatalf("persisted %s = %+v, %v", h, e, err)
		}
	}
	if res, err := reopened.ScreenModelReply(ctx, 2, reply); err != nil || res.Text != want {
		t.Fatalf("reply screened after reopen = %q %v, want %q", res.Text, err, want)
	}

	external, err := coord.ScreenExternalText(ctx, 1, "Page says "+handles[0]+" is yours", nil)
	if err != nil || external.Text != "Page says (AMT_1) is yours" {
		t.Fatalf("external text = %q %v, want the live handle defused", external.Text, err)
	}
	user, err := coord.ScreenNewUserTurn(ctx, 2, "is "+handles[0]+" mine?", thread.UserTurn{})
	if err != nil || user.Text != "is (AMT_1) mine?" {
		t.Fatalf("user text = %q %v, want the typed handle defused", user.Text, err)
	}
}

// Entry serves the reveal of every streamed segment, so it reads memory only.
func TestCoordinatorEntryReadsNoStore(t *testing.T) {
	ctx := context.Background()
	coord, st := openAmountThread(t)
	handles, err := coord.RegisterAmounts(ctx, 3, []string{"0.5 ETH"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	e, ok := coord.Entry(handles[0])
	if !ok || e.TrustClass != vault.TrustExternal || e.Kind != vault.KindAmount || e.CanonicalValue != "0.5 ETH" || e.TurnSeq != 3 {
		t.Fatalf("Entry(%s) = %+v %t", handles[0], e, ok)
	}
	if _, ok := coord.Entry("[AMT_99]"); ok {
		t.Fatal("Entry found a handle the vault never issued")
	}
	if _, err := coord.RegisterAmounts(ctx, 3, []string{"1 ETH"}); err == nil {
		t.Fatal("RegisterAmounts succeeded although its write failed")
	}
	if _, ok := coord.Entry("[AMT_2]"); ok {
		t.Fatal("an amount whose write failed stayed in memory")
	}
}

type spanDetector struct{ surface string }

func (d spanDetector) Detect(_ context.Context, texts []string) ([][]screen.Detection, error) {
	out := make([][]screen.Detection, len(texts))
	for i, t := range texts {
		if j := strings.Index(t, d.surface); j >= 0 {
			out[i] = []screen.Detection{{Start: j, End: j + len(d.surface), Kind: vault.KindPerson, Confidence: 0.99}}
		}
	}
	return out, nil
}

// typedDigits stands in for the intent amount grammar: a digit run before a symbol.
var typedDigitsRe = regexp.MustCompile(`[0-9][0-9.,]*[0-9]|[0-9]`)

func typedDigits(text string) []screen.TypedAmount {
	var out []screen.TypedAmount
	for _, m := range typedDigitsRe.FindAllStringIndex(text, -1) {
		for _, sym := range []string{"USDC", "ETH"} {
			if strings.HasPrefix(text[m[1]:], " "+sym) {
				out = append(out, screen.TypedAmount{Start: m[0], End: m[1], Asset: sym})
			}
		}
	}
	return out
}

func TestExactTextRestoresTypedBytes(t *testing.T) {
	ctx := context.Background()
	_, st := openAmountThread(t)
	cfg := thread.Config{TypedAmounts: typedDigits}
	coord, err := thread.Open(ctx, st, "conv-amt", cfg)
	if err != nil {
		t.Fatal(err)
	}
	addr := "0x52908400098527886E0F7030069857D2E4169EE7"
	raw := "send 1,000.50 USDC and 2 ETH to " + addr
	res, err := coord.ScreenNewUserTurn(ctx, 1, raw, thread.UserTurn{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(res.Text, "1,000.50") || strings.Count(res.Text, "[AMT_") != 2 {
		t.Fatalf("model text = %q, want both amounts as references", res.Text)
	}
	screened := "send 1,000.50 USDC and 2 ETH to [ADDR_1]"
	if got := coord.ExactText(res.Text); got != screened {
		t.Fatalf("exact text = %q, want %q", got, screened)
	}
	var amounts []string
	for _, s := range res.Spans {
		if s.Kind == string(vault.KindAmount) {
			if s.Trust != vault.TrustTrusted || res.Text[s.Start:s.End] != s.Handle {
				t.Fatalf("amount span = %+v", s)
			}
			amounts = append(amounts, raw[s.OrigStart:s.OrigEnd])
		}
	}
	if strings.Join(amounts, "|") != "1,000.50|2" {
		t.Fatalf("amount spans point at %q in the raw input", amounts)
	}

	// The references survive a reopen, and a chain amount stays a reference.
	chain, err := coord.RegisterAmounts(ctx, 1, []string{"250.12 USDC"})
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := thread.Open(ctx, st, "conv-amt", cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got := reopened.ExactText(res.Text + " " + chain[0]); got != screened+" "+chain[0] {
		t.Fatalf("exact text after reopen = %q", got)
	}

	// A local model gets no references.
	local, err := thread.Open(ctx, st, "conv-amt", thread.Config{})
	if err != nil {
		t.Fatal(err)
	}
	plain, err := local.ScreenNewUserTurn(ctx, 2, "send 3 USDC to "+addr, thread.UserTurn{})
	if err != nil || plain.Text != "send 3 USDC to [ADDR_1]" {
		t.Fatalf("local screened text = %q %v", plain.Text, err)
	}
}

func TestTypedAmountsMaskAfterTheDetector(t *testing.T) {
	ctx := context.Background()
	_, st := openAmountThread(t)
	coord, err := thread.Open(ctx, st, "conv-amt", thread.Config{
		TypedAmounts: typedDigits,
		Detector:     spanDetector{surface: "Nadia"},
		Policy:       screen.DetectionPolicy{Threshold: 0.5, PublicTerm: screen.IsPublicTerm},
	})
	if err != nil {
		t.Fatal(err)
	}
	raw := "pay Nadia 7 USDC"
	res, err := coord.ScreenNewUserTurn(ctx, 1, raw, thread.UserTurn{})
	if err != nil || res.Text != "pay [PERSON_1] [AMT_2] USDC" {
		t.Fatalf("screened = %q %v", res.Text, err)
	}
	for _, s := range res.Spans {
		if got := raw[s.OrigStart:s.OrigEnd]; (s.Handle == "[PERSON_1]" && got != "Nadia") || (s.Handle == "[AMT_2]" && got != "7") {
			t.Fatalf("span %s points at %q", s.Handle, got)
		}
	}
	if len(res.Spans) != 2 {
		t.Fatalf("spans = %+v", res.Spans)
	}
}

func TestTypedAmountFailureKeepsNothing(t *testing.T) {
	ctx := context.Background()
	_, st := openAmountThread(t)
	coord, err := thread.Open(ctx, st, "conv-amt", thread.Config{
		TypedAmounts: func(string) []screen.TypedAmount { return []screen.TypedAmount{{Start: 0, End: 4}} },
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := coord.ScreenNewUserTurn(ctx, 1, "send 5 USDC to 0x52908400098527886E0F7030069857D2E4169EE7", thread.UserTurn{}); err == nil {
		t.Fatal("a span over a word was masked as an amount")
	}
	if snap := coord.Snapshot(); len(snap.Entries) != 0 {
		t.Fatalf("a failed screen kept %+v", snap.Entries)
	}
}

// Go records each typed amount with its bindings in every mode, and only hosted_strict hides
// the digits. Equal digits keep one entry that gains bindings across turns, and the bindings
// persist.
func TestTypedAmountsRecordBindingsInEveryMode(t *testing.T) {
	ctx := context.Background()
	find := func(text string) []screen.TypedAmount { return screen.TypedAmounts(text, []string{"ETH", "USDC"}) }
	for _, mode := range []thread.PrivacyMode{thread.ModeLocalStandard, thread.ModeLocalStrict, thread.ModeHostedStrict} {
		t.Run(string(mode), func(t *testing.T) {
			_, st := openAmountThread(t)
			cfg := thread.Config{Mode: mode, TypedAmounts: find, Detector: spanDetector{surface: "Nadia"}, Policy: screen.DetectionPolicy{Threshold: 0.5, PublicTerm: screen.IsPublicTerm}}
			coord, err := thread.Open(ctx, st, "conv-amt", cfg)
			if err != nil {
				t.Fatal(err)
			}
			res, err := coord.ScreenNewUserTurn(ctx, 1, "send $50 of ETH to Nadia", thread.UserTurn{})
			if err != nil {
				t.Fatal(err)
			}
			if masked := mode.MasksAmounts(); masked == strings.Contains(res.Text, "$50") {
				t.Fatalf("screened = %q", res.Text)
			}
			if _, err := coord.ScreenNewUserTurn(ctx, 2, "also 50 $ETH and 50 USDC", thread.UserTurn{}); err != nil {
				t.Fatal(err)
			}
			reopened, err := thread.Open(ctx, st, "conv-amt", cfg)
			if err != nil {
				t.Fatal(err)
			}
			var typed []vault.Entry
			for _, e := range reopened.Snapshot().Entries {
				if e.Kind == vault.KindAmount {
					typed = append(typed, e)
				}
			}
			if len(typed) != 1 || typed[0].TrustClass != vault.TrustTrusted || typed[0].CanonicalValue != "50" {
				t.Fatalf("typed entries = %+v", typed)
			}
			meta, err := typed[0].ParsedAmountMeta()
			if err != nil || meta.Origin != "typed" || strings.Join(meta.TypedAssets, ",") != "ETH,USDC" || strings.Join(meta.TypedFiat, ",") != "USD" || meta.BindingsOnly != !mode.MasksAmounts() {
				t.Fatalf("bindings = %+v, %v", meta, err)
			}
		})
	}
}

// A draft amount registered on every turn keeps one handle, and the handle persists.
func TestRegisterTypedAmountIsReusedAndResolvable(t *testing.T) {
	ctx := context.Background()
	coord, st := openAmountThread(t)
	first, err := coord.RegisterTypedAmount(ctx, 4, "0.0137")
	if err != nil {
		t.Fatal(err)
	}
	second, err := coord.RegisterTypedAmount(ctx, 5, "0.0137")
	if err != nil || first != second {
		t.Fatalf("two registrations gave %s and %s, %v", first, second, err)
	}
	if other, err := coord.RegisterTypedAmount(ctx, 5, "0.0138"); err != nil || other == first {
		t.Fatalf("other digits gave %s, %v", other, err)
	}
	reopened, err := thread.Open(ctx, st, "conv-amt", thread.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if ref, ok := reopened.LookupTrustedHandle(second); !ok || ref.Kind() != vault.KindAmount {
		t.Fatalf("%s is not a persisted trusted amount", second)
	}
	if got := reopened.ExactText("draft " + first + " ETH"); got != "draft 0.0137 ETH" {
		t.Fatalf("exact text = %q", got)
	}
	if _, err := coord.RegisterTypedAmount(ctx, 4, "1e5"); err == nil {
		t.Fatal("a value that is not digits was registered")
	}
}

// A typed amount the vault cannot keep blocks the send only where the digits are hidden. In
// a local mode the record only carries bindings, so it is left out and the text goes on.
func TestUnrecordableAmountBlocksOnlyWhenMasked(t *testing.T) {
	ctx := context.Background()
	long := "1" + strings.Repeat(",000", 16) // 65 bytes
	raw := "send " + long + " USDC and 5 USDC to 0x52908400098527886E0F7030069857D2E4169EE7"
	find := func(text string) []screen.TypedAmount { return screen.TypedAmounts(text, []string{"ETH", "USDC"}) }
	for _, mode := range []thread.PrivacyMode{thread.ModeLocalStandard, thread.ModeLocalStrict, thread.ModeHostedStrict} {
		t.Run(string(mode), func(t *testing.T) {
			_, st := openAmountThread(t)
			coord, err := thread.Open(ctx, st, "conv-amt", thread.Config{Mode: mode, TypedAmounts: find})
			if err != nil {
				t.Fatal(err)
			}
			res, err := coord.ScreenNewUserTurn(ctx, 1, raw, thread.UserTurn{})
			if mode.MasksAmounts() {
				if !errors.Is(err, screen.ErrAmountTooLong) {
					t.Fatalf("masked screen = %q, %v; want ErrAmountTooLong", res.Text, err)
				}
				return
			}
			if err != nil || !strings.Contains(res.Text, long+" USDC and 5 USDC") {
				t.Fatalf("local screen = %q, %v", res.Text, err)
			}
			var amounts []string
			for _, e := range coord.Snapshot().Entries {
				if e.Kind == vault.KindAmount {
					amounts = append(amounts, e.CanonicalValue)
				}
			}
			if len(amounts) != 1 || amounts[0] != "5" {
				t.Fatalf("recorded amounts = %q, want only 5", amounts)
			}
		})
	}
}

// A currency sign right after the digits ("5$ worth of ETH") is a typed amount, so the
// screen masks it like "$5": no digit of it reaches the model.
func TestTrailingCurrencySignAmountIsMasked(t *testing.T) {
	ctx := context.Background()
	_, st := openAmountThread(t)
	coord, err := thread.Open(ctx, st, "conv-amt", thread.Config{
		TypedAmounts: func(text string) []screen.TypedAmount { return screen.TypedAmounts(text, []string{"ETH", "USDC"}) },
	})
	if err != nil {
		t.Fatal(err)
	}
	for i, tc := range []struct{ raw, want string }{
		{"send 5$ worth of ETH", "send [AMT_1]$ worth of ETH"},
		{"pay 20€ of USDC", "pay [AMT_2]€ of USDC"},
	} {
		res, err := coord.ScreenNewUserTurn(ctx, i+1, tc.raw, thread.UserTurn{})
		if err != nil || res.Text != tc.want {
			t.Fatalf("%q screened = %q %v, want %q", tc.raw, res.Text, err, tc.want)
		}
	}
}
