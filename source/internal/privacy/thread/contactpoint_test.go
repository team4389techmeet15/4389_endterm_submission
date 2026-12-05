package thread

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"accesslayer/internal/privacy/screen"
	"accesslayer/internal/store"
)

func openModeThread(t *testing.T, mode PrivacyMode, d Detector) *Coordinator {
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
	cfg := Config{Mode: mode, Policy: screen.DetectionPolicy{Threshold: 0.5, PublicTerm: screen.IsPublicTerm}}
	if d != nil {
		cfg.Detector = d
	}
	c, err := Open(ctx, st, "conv", cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// A scanned receipt breaks the email at the @. In a mode that masks personal data, Go masks
// both pieces as one email and the phone, with or without the detector helper.
func TestPrivateDocumentMasksEmailAndPhoneWithoutDetector(t *testing.T) {
	doc := "[page 1]\nReceipt 77\nContact: pat.a1\n@example.com\nPhone: +1 415 555 0100\nTotal 12 USDC"
	for _, d := range []Detector{nil, &lexiconDetector{}} {
		c := openModeThread(t, ModeLocalStrict, d)
		res, err := c.ScreenPrivateExternalText(context.Background(), 1, doc, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, leak := range []string{"pat.a1", "@example.com", "415", "555 0100"} {
			if strings.Contains(res.Text, leak) {
				t.Fatalf("detector %v: %q still in %q", d != nil, leak, res.Text)
			}
		}
		if strings.Count(res.Text, "[EMAIL_") != 1 || strings.Count(res.Text, "[PHONE_") != 1 || !strings.Contains(res.Text, "Total 12 USDC") {
			t.Fatalf("detector %v: screened = %q", d != nil, res.Text)
		}
		// The split address is normalized without spaces before hashing (F4), so it stores no
		// raw PII and matches the same address written on one line.
		email := res.Text[strings.Index(res.Text, "[EMAIL_"):]
		email = email[:strings.Index(email, "]")+1]
		if e, ok := c.Entry(email); !ok || !strings.HasPrefix(e.CanonicalValue, "h:") {
			t.Fatalf("entry %s = %+v", email, e)
		}
		again, err := c.ScreenPrivateExternalText(context.Background(), 1, "Write to Pat.A1@Example.com", nil)
		if err != nil {
			t.Fatal(err)
		}
		if again.Text != "Write to "+email {
			t.Fatalf("one-line address = %q, want the same handle %s", again.Text, email)
		}
	}
}

func TestUserTurnMasksTypedEmailInStrictModeOnly(t *testing.T) {
	text := "Draft a note to Bob that my email is pat.a1@example.com and my phone is (415) 555-0100."
	strict := openModeThread(t, ModeLocalStrict, nil)
	res, err := strict.ScreenNewUserTurn(context.Background(), 1, text, UserTurn{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(res.Text, "pat.a1") || strings.Contains(res.Text, "555-0100") ||
		!strings.Contains(res.Text, "[EMAIL_") || !strings.Contains(res.Text, "[PHONE_") {
		t.Fatalf("strict mode screened = %q", res.Text)
	}
	standard := openModeThread(t, ModeLocalStandard, nil)
	res, err = standard.ScreenNewUserTurn(context.Background(), 1, text, UserTurn{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Text, "pat.a1@example.com") || !strings.Contains(res.Text, "(415) 555-0100") {
		t.Fatalf("local_standard screened = %q, want the text unchanged", res.Text)
	}
}

// Public web pages are screened without the detector and keep contact points visible.
func TestWebTextKeepsContactPoints(t *testing.T) {
	c := openModeThread(t, ModeLocalStrict, nil)
	res, err := c.ScreenWebText(context.Background(), 1, "Support: help@example.com, +1 415 555 0100")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Text, "help@example.com") || !strings.Contains(res.Text, "+1 415 555 0100") {
		t.Fatalf("web text = %q", res.Text)
	}
}

// An invoice carries a bank account and a card number. In a mode that masks personal data, Go
// masks each as one account handle, with or without the detector helper, and the same
// number written the same way again reuses that handle (DA-138).
func TestPrivateDocumentMasksIBANAndCardWithoutDetector(t *testing.T) {
	doc := "[page 1]\nINVOICE 2207\nRefund account IBAN: DE89 3704 0044 0532 0130 00\nCard on file: 4111 1111 1111 1111\nAmount due: 26 USDC"
	for _, d := range []Detector{nil, &lexiconDetector{}} {
		c := openModeThread(t, ModeLocalStrict, d)
		res, err := c.ScreenPrivateExternalText(context.Background(), 1, doc, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, leak := range []string{"3704", "0532", "4111", "1111 1111"} {
			if strings.Contains(res.Text, leak) {
				t.Fatalf("detector %v: %q still in %q", d != nil, leak, res.Text)
			}
		}
		if strings.Count(res.Text, "[ACCOUNT_") != 2 || !strings.Contains(res.Text, "Amount due: 26 USDC") || !strings.Contains(res.Text, "INVOICE 2207") {
			t.Fatalf("detector %v: screened = %q", d != nil, res.Text)
		}
		first := res.Text[strings.Index(res.Text, "[ACCOUNT_"):]
		first = first[:strings.Index(first, "]")+1]
		again, err := c.ScreenPrivateExternalText(context.Background(), 1, "Use DE89 3704 0044 0532 0130 00 for the refund", nil)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(again.Text, first) {
			t.Fatalf("detector %v: the same IBAN got another handle: %q (first %s)", d != nil, again.Text, first)
		}
	}
}
