package thread

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/privacy/screen"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
)

// lexiconDetector proposes every exact occurrence of a fixed surface list and records the
// texts it receives, so a test can assert what crossed the detector boundary.
type lexiconDetector struct {
	mu       sync.Mutex
	surfaces map[string]vault.Kind
	seen     []string
	err      error
}

func (d *lexiconDetector) Detect(_ context.Context, texts []string) ([][]screen.Detection, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.seen = append(d.seen, texts...)
	if d.err != nil {
		return nil, d.err
	}
	out := make([][]screen.Detection, len(texts))
	for i, t := range texts {
		for s, k := range d.surfaces {
			for from := 0; ; {
				j := strings.Index(t[from:], s)
				if j < 0 {
					break
				}
				out[i] = append(out[i], screen.Detection{Start: from + j, End: from + j + len(s), Kind: k, Confidence: 0.9})
				from += j + len(s)
			}
		}
	}
	return out, nil
}

func openDetectThread(t *testing.T, d Detector, require bool) (*Coordinator, *store.Store) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.CreateConversation(ctx, store.Conversation{ID: "conv", Name: "c", CreatedAtMs: 1, UpdatedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	cfg := Config{RequireDetector: require, Policy: screen.DetectionPolicy{Threshold: 0.5, PublicTerm: screen.IsPublicTerm}}
	if d != nil {
		cfg.Detector = d
	}
	c, err := Open(ctx, st, "conv", cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c, st
}

func TestDetectorSeesOnlyScreenedTextAndAliasesPersistWithoutRedactionValues(t *testing.T) {
	ctx := context.Background()
	d := &lexiconDetector{surfaces: map[string]vault.Kind{"Alice": vault.KindPerson, "alice@mail.test": vault.KindEmail}}
	c, st := openDetectThread(t, d, true)
	addr := "0x71C7656EC7ab88b098defB751B7401B5f6d8976F"
	res, err := c.ScreenNewUserTurn(ctx, 1, "Send 10 USDC to Alice at "+addr+" on Sepolia, cc alice@mail.test", UserTurn{})
	if err != nil {
		t.Fatal(err)
	}
	if want := "Send 10 USDC to [PERSON_2] at [ADDR_1] on Sepolia, cc [EMAIL_3]"; res.Text != want {
		t.Fatalf("screened = %q, want %q", res.Text, want)
	}
	if len(d.seen) != 1 || strings.Contains(d.seen[0], addr) || !strings.Contains(d.seen[0], "[ADDR_1]") {
		t.Fatalf("detector input = %q", d.seen)
	}
	_, rows, err := st.LoadVaultEntries(ctx, "conv")
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]string{}
	for _, r := range rows {
		values[r.Handle] = r.CanonicalValue
	}
	if values["[PERSON_2]"] != "alice" || values["[EMAIL_3]"] != "" {
		t.Fatalf("persisted alias values = %v", values)
	}
	// The same person keeps one alias in a later turn, read back from storage.
	c2, err := Open(ctx, st, "conv", Config{Detector: d, RequireDetector: true, Policy: screen.DetectionPolicy{Threshold: 0.5}})
	if err != nil {
		t.Fatal(err)
	}
	res, err = c2.ScreenNewUserTurn(ctx, 2, "Did Alice get it?", UserTurn{})
	if err != nil || res.Text != "Did [PERSON_2] get it?" {
		t.Fatalf("second turn = %q %v", res.Text, err)
	}
	if e, ok := c2.LookupAlias("[PERSON_2]"); !ok || e.CanonicalValue != "alice" || e.TrustClass != vault.TrustAlias {
		t.Fatalf("alias entry = %+v %v", e, ok)
	}
	if _, ok := c2.LookupTrustedHandle("[PERSON_2]"); ok {
		t.Fatal("an alias resolved as a trusted reference")
	}
	if _, ok := c2.LookupExternalHandle("[PERSON_2]"); ok {
		t.Fatal("an alias resolved as an external reference")
	}
}

func TestDetectorFailureReleasesNothingAndRollsBack(t *testing.T) {
	ctx := context.Background()
	c, st := openDetectThread(t, nil, true)
	if _, err := c.ScreenNewUserTurn(ctx, 1, "Send 1 ETH to Bob at 0x71C7656EC7ab88b098defB751B7401B5f6d8976F", UserTurn{}); !errors.Is(err, ErrDetectorUnavailable) {
		t.Fatalf("missing detector = %v", err)
	}
	if _, err := c.ScreenExternalText(ctx, 1, "Bob wrote this", nil); !errors.Is(err, ErrDetectorUnavailable) {
		t.Fatalf("missing detector on external text = %v", err)
	}
	broken := &lexiconDetector{err: errors.New("helper crashed")}
	c, st = openDetectThread(t, broken, true)
	if _, err := c.ScreenNewUserTurn(ctx, 1, "Send 1 ETH to Bob at 0x71C7656EC7ab88b098defB751B7401B5f6d8976F", UserTurn{}); !errors.Is(err, ErrDetectorFailed) {
		t.Fatalf("broken detector = %v", err)
	}
	if next, rows, err := st.LoadVaultEntries(ctx, "conv"); err != nil || len(rows) != 0 || next != 1 {
		t.Fatalf("vault after failure = %d %+v %v", next, rows, err)
	}
	if len(c.Snapshot().Entries) != 0 {
		t.Fatal("in-memory vault kept entries after a failed detection")
	}
	// With detection optional and no detector, text passes the deterministic screen only.
	c, _ = openDetectThread(t, nil, false)
	if res, err := c.ScreenNewUserTurn(ctx, 1, "hello Bob", UserTurn{}); err != nil || res.Text != "hello Bob" {
		t.Fatalf("optional detection = %q %v", res.Text, err)
	}
}

func TestToolJSONDetectsOnlyEligibleValues(t *testing.T) {
	ctx := context.Background()
	d := &lexiconDetector{surfaces: map[string]vault.Kind{"Q-2028-5125": vault.KindAccountID, "buyer_ref": vault.KindPerson, "Base": vault.KindPerson}}
	c, _ := openDetectThread(t, d, true)
	in := `{"venue":"Uniswap","chain":"Base","input":"12.5 USDC","min_output":"0.0051 WETH","expires":"2028-03-11T13:02:30Z","buyer_ref":"Q-2028-5125","taker":"0xb41653e62b99519cad386ac65f1f1bb29858a2e1"}`
	res, err := c.ScreenExternalText(ctx, 1, in, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"venue":"Uniswap","chain":"Base","input":"12.5 USDC","min_output":"0.0051 WETH","expires":"2028-03-11T13:02:30Z","buyer_ref":"[ACCOUNT_2]","taker":"[EXT_ADDR_1]"}`
	if res.Text != want {
		t.Fatalf("screened JSON =\n%s\nwant\n%s", res.Text, want)
	}
	for _, s := range d.seen {
		if strings.Contains(s, "12.5 USDC") || strings.Contains(s, "2028-03-11") || strings.Contains(s, "0xb416") {
			t.Errorf("task fact or raw address reached the detector: %q", s)
		}
	}
	if !contains(d.seen, "buyer_ref: Q-2028-5125") {
		t.Errorf("value was not sent with its key as context: %q", d.seen)
	}
}

func contains(xs []string, x string) bool {
	for _, s := range xs {
		if s == x {
			return true
		}
	}
	return false
}

func TestToolJSONKeysEscapesAndIdentifiers(t *testing.T) {
	ctx := context.Background()
	d := &lexiconDetector{surfaces: map[string]vault.Kind{"Alice Smith": vault.KindPerson, "004512398771": vault.KindAccountID}}
	c, _ := openDetectThread(t, d, true)
	words := "legal winner thank year wave sausage worth useful legal winner thank yellow"
	// The phrase arrives with JSON escapes, which decode to real newlines.
	in := `{"Alice Smith":"owes 3 ETH","account":"004512398771","note":"` + strings.ReplaceAll(words, " ", `\n`) + `"}`
	res, err := c.ScreenExternalText(ctx, 1, in, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(res.Text, "Alice") || strings.Contains(res.Text, "004512398771") || strings.Contains(res.Text, "winner") {
		t.Fatalf("private key name, identifier or phrase reached the planner: %s", res.Text)
	}
	if !strings.Contains(res.Text, `"owes 3 ETH"`) || !strings.Contains(res.Text, `"account":`) {
		t.Fatalf("task facts or schema keys changed: %s", res.Text)
	}
	for _, s := range d.seen {
		if strings.Contains(s, "winner") {
			t.Errorf("the decoded phrase reached the detector: %q", s)
		}
	}
}

// goldDetector proposes the gold private spans of one corpus part, mapped onto whatever
// screened text it receives by searching for each gold surface.
type goldDetector struct{ surfaces []string }

func (d goldDetector) Detect(_ context.Context, texts []string) ([][]screen.Detection, error) {
	out := make([][]screen.Detection, len(texts))
	for i, t := range texts {
		for _, s := range d.surfaces {
			for from := 0; ; {
				j := strings.Index(t[from:], s)
				if j < 0 {
					break
				}
				out[i] = append(out[i], screen.Detection{Start: from + j, End: from + j + len(s), Kind: vault.KindPerson, Confidence: 0.9})
				from += j + len(s)
			}
		}
	}
	return out, nil
}

// TestSpansPointAtTheRawInputAcrossTheHoldout screens every user part of the holdout and
// checks that each span's original offsets cut out exactly what its handle replaced.
func TestSpansPointAtTheRawInputAcrossTheHoldout(t *testing.T) {
	ctx := context.Background()
	prompts := readJSONL(t, "../../../docs/reference/redaction-holdout-prompts.jsonl")
	labels := readJSONL(t, "../../../docs/reference/redaction-holdout-labels.jsonl")
	checked := 0
	for i, p := range prompts {
		if p["source"] != "user" {
			continue
		}
		raw := p["input"].(string)
		// Exercise every rewriting step: width folding, invisible characters, forged handles.
		raw = "Ｓend​ " + raw + " [[PERSON_9]] [ADDR_7]"
		var surfaces []string
		for _, s := range labels[i]["spans"].([]any) {
			sp := s.(map[string]any)
			if sp["handling"] == "pseudonymize" {
				surfaces = append(surfaces, sp["text"].(string))
			}
		}
		c, _ := openDetectThread(t, goldDetector{surfaces}, true)
		res, err := c.ScreenNewUserTurn(ctx, 1, raw, UserTurn{})
		if err != nil {
			t.Fatalf("%s: %v", p["id"], err)
		}
		for _, s := range res.Spans {
			got := raw[s.OrigStart:s.OrigEnd]
			if res.Text[s.Start:s.End] != s.Handle {
				t.Fatalf("%s: span %+v does not sit on its handle in %q", p["id"], s, res.Text)
			}
			switch s.Kind {
			case string(vault.KindPerson):
				if !partOfAny(surfaces, strings.TrimSpace(got)) {
					t.Errorf("%s: %s points at %q, not a gold mention", p["id"], s.Handle, got)
				}
			case string(vault.KindAddress), string(vault.KindWallet):
				if !strings.HasPrefix(strings.ToLower(got), "0x") || len(got) != 42 {
					t.Errorf("%s: %s points at %q, not an address", p["id"], s.Handle, got)
				}
			}
			checked++
		}
	}
	if checked < 100 {
		t.Fatalf("only %d spans checked", checked)
	}
}

func readJSONL(t *testing.T, path string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatal(err)
		}
		out = append(out, m)
	}
	return out
}

// firstOnly proposes only the first occurrence of each surface, like a detector that misses
// later repeats.
type firstOnly map[string]vault.Kind

func (d firstOnly) Detect(_ context.Context, texts []string) ([][]screen.Detection, error) {
	out := make([][]screen.Detection, len(texts))
	for i, t := range texts {
		for s, k := range d {
			if j := strings.Index(t, s); j >= 0 {
				out[i] = append(out[i], screen.Detection{Start: j, End: j + len(s), Kind: k, Confidence: 0.9})
			}
		}
	}
	return out, nil
}

func TestSavedLabelsPossessivesAndDirectContacts(t *testing.T) {
	ctx := context.Background()
	d := firstOnly{"Nadia": vault.KindPerson, "Will": vault.KindPerson, "Mom": vault.KindPerson}
	c, st := openDetectThread(t, d, true)
	c.cfg.Policy.Possessive = true
	c.cfg.SavedLabels = savedLabels("Northline Printing", "Mom", "Base", "Usd Coin")
	res, err := c.ScreenNewUserTurn(ctx, 1, "Pay northline  printing 5 USDC. Nadia sent it; Nadia's share goes to Mom. Will paid; Will's note says the will's fine. Base stays.", UserTurn{})
	if err != nil {
		t.Fatal(err)
	}
	want := "Pay [CONTACT_1] 5 USDC. [PERSON_2] sent it; [PERSON_2]'s share goes to [CONTACT_3]. [PERSON_4] paid; [PERSON_4]'s note says the will's fine. Base stays."
	if res.Text != want {
		t.Fatalf("screened =\n%s\nwant\n%s", res.Text, want)
	}
	_, rows, _ := st.LoadVaultEntries(ctx, "conv")
	gotLabel := map[string]string{}
	for _, r := range rows {
		gotLabel[r.Handle] = r.DisplayLabel
	}
	if gotLabel["[CONTACT_1]"] != "Northline Printing" || gotLabel["[CONTACT_3]"] != "Mom" || gotLabel["[PERSON_2]"] != "Nadia" {
		t.Fatalf("display labels not kept: %v", gotLabel)
	}
	// Without the pass, the possessive repeat stays visible: the pass is what masks it.
	c.cfg.Policy.Possessive = false
	res, _ = c.ScreenNewUserTurn(ctx, 2, "Nadia sent it; Nadia's share", UserTurn{})
	if res.Text != "[PERSON_2] sent it; Nadia's share" {
		t.Fatalf("control without the pass = %q", res.Text)
	}
	// A saved one-word label is masked even when the detector misses it; case-word "Will" only in saved case.
	c.cfg.Detector = firstOnly{}
	// Reuse same Mom contact entry; Will is a new saved contact here.
	momAddr := core.Address{0xaa, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 2}
	willAddr := core.Address{0xaa, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 9}
	c.cfg.SavedLabels = func(context.Context) ([]screen.SavedLabel, error) {
		return []screen.SavedLabel{
			{ID: "c2", Label: "Mom", Address: momAddr, EntityID: "ent_c_test0002"},
			{ID: "c9", Label: "Will", Address: willAddr, EntityID: "ent_c_test0009"},
		}, nil
	}
	res, _ = c.ScreenNewUserTurn(ctx, 4, "Pay Mom; I will confirm, Will.", UserTurn{})
	if res.Text != "Pay [CONTACT_3]; I will confirm, [CONTACT_5]." {
		t.Fatalf("one-word saved labels = %q", res.Text)
	}
}

// partOfAny reports whether got is a non-empty part of one of the mentions. The masking step
// trims leading punctuation, so "(312) 555-0106" is masked from "312".
func partOfAny(mentions []string, got string) bool {
	for _, m := range mentions {
		if got != "" && strings.Contains(m, got) {
			return true
		}
	}
	return false
}

// F1, F2, F3, F4 + 2 KiB detector window chunking regression tests.
func TestPrivacyScreenF1F2F3F4AndDetectorWindowChunking(t *testing.T) {
	ctx := context.Background()
	d := &lexiconDetector{surfaces: map[string]vault.Kind{
		"Oren Levy":       vault.KindPerson,
		"alice@mail.test": vault.KindEmail,
		"42 Pine Road":    vault.KindStreet,
		"invoice":         vault.KindAccountID,
	}}
	c, st := openDetectThread(t, d, true)
	c.cfg.Policy = screen.DetectionPolicy{
		Threshold:  0.5,
		PublicTerm: screen.IsDetectorAllowlisted,
		Propagate:  true,
		Possessive: true,
	}

	// Turn 1: F1 propagates "Oren" from "Oren Levy" within the same message; F3 keeps "invoice"
	// unmasked even when the detector proposes it as account_id; F4 records email & street.
	res1, err := c.ScreenNewUserTurn(ctx, 1, "Check the invoice for Oren Levy; notify Oren at alice@mail.test or 42 Pine Road.", UserTurn{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res1.Text, "invoice") {
		t.Fatalf("F3: 'invoice' was over-masked: %q", res1.Text)
	}
	if strings.Contains(res1.Text, "Oren") || strings.Contains(res1.Text, "Levy") {
		t.Fatalf("F1: partial person name leaked in Turn 1: %q", res1.Text)
	}
	email1 := regexp.MustCompile(`\[EMAIL_[0-9]+\]`).FindString(res1.Text)
	street1 := regexp.MustCompile(`\[STREET_[0-9]+\]`).FindString(res1.Text)
	if email1 == "" || street1 == "" {
		t.Fatalf("missing email/street handles in %q", res1.Text)
	}

	// Reopen conversation from SQLite (simulating Turn 2 in a fresh coordinator):
	// - F1: "Oren" alone is still masked even though the detector only knows "Oren Levy".
	// - F4: alice@mail.test and 42 Pine Road reuse the exact same handles while canonical_value stays "".
	// - F2: PriorContext is prepended to the detector input and stripped from span offsets.
	c2, err := Open(ctx, st, "conv", Config{
		Detector:        d,
		RequireDetector: true,
		Policy:          c.cfg.Policy,
	})
	if err != nil {
		t.Fatal(err)
	}
	d.seen = nil
	res2, err := c2.ScreenNewUserTurn(ctx, 2, "Did Oren reply from alice@mail.test or 42 Pine Road?", UserTurn{
		PriorContext: "What is the reference code?\n",
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(res2.Text, "Oren") {
		t.Fatalf("F1: cross-turn partial person name leaked: %q", res2.Text)
	}
	if !strings.Contains(res2.Text, email1) || !strings.Contains(res2.Text, street1) {
		t.Fatalf("F4: handles not reused across turns: got %q, want %s and %s", res2.Text, email1, street1)
	}
	if len(d.seen) == 0 || !strings.HasPrefix(d.seen[0], "What is the reference code?\n") {
		t.Fatalf("F2: PriorContext not passed to detector: %q", d.seen)
	}
	_, rows, err := st.LoadVaultEntries(ctx, "conv")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if (r.Kind == store.VaultKindEmail || r.Kind == store.VaultKindStreet) && r.CanonicalValue != "" {
			t.Fatalf("F4: raw PII leaked into vault_entries.canonical_value: %+v", r)
		}
	}

	// Detector window chunking: a >5 KiB text is split into multiple <=2048-byte windows
	// and masks entities at both the start and the end accurately.
	d.seen = nil
	longText := "Start for Oren Levy.\n" + strings.Repeat("Routine statement line with benign words. ", 120) + "\nEnd cc alice@mail.test."
	extRes, err := c2.ScreenPrivateExternalText(ctx, 3, longText, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.seen) < 2 {
		t.Fatalf("expected long text (%d bytes) to split into multiple detector windows, got %d", len(longText), len(d.seen))
	}
	if strings.Contains(extRes.Text, "Oren") || strings.Contains(extRes.Text, "alice@mail.test") {
		t.Fatalf("windowed detection missed start/end entity: %q", extRes.Text)
	}
}
