package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/urlgate"
)

func webHopScope(t *testing.T, h *testHarness) *toolScope {
	t.Helper()
	coord, screened, err := h.api.screenUserTurn(t.Context(), newConversation(t, h), 1, "read the docs", nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	return &toolScope{api: h.api, privacy: coord, out: newResultBuilder(thread.ModeLocalStandard, coord, 1), screened: screened, seq: 1}
}

// A host the phishing feeds in the data folder flag is refused before any dialog (DA-123).
func TestURLGateLoadsTheFeedsInTheDataFolder(t *testing.T) {
	h := newTestHarness(t)
	data, err := h.api.host.DataDir()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(data, urlGateFeedsDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "flag_feed.txt"), []byte("# test feed\nairdrop-claim-portal.org\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gate, err := h.api.urlGate()
	if err != nil {
		t.Fatal(err)
	}
	const target = "https://app.airdrop-claim-portal.org/claim"
	v, err := gate.Check(t.Context(), target)
	if err != nil || v.Reason != urlgate.ReasonFlagged {
		t.Fatalf("verdict = %+v, %v", v, err)
	}
	before := len(h.prompter.confirmReqs)
	if ok, err := webHopScope(t, h).approveWebHop(t.Context(), target, v); ok || !errors.Is(err, errURLBlocked) {
		t.Fatalf("flagged hop = %v, %v", ok, err)
	}
	if len(h.prompter.confirmReqs) != before {
		t.Fatal("a flagged hop opened a dialog")
	}
}

// Without a feeds folder the gate holds the embedded checks only, and an unknown host is
// asked about like any other.
func TestURLGateWithoutFeedsUsesTheEmbeddedChecks(t *testing.T) {
	h := newTestHarness(t)
	gate, err := h.api.urlGate()
	if err != nil {
		t.Fatal(err)
	}
	v, err := gate.Check(t.Context(), "https://app.airdrop-claim-portal.org/claim")
	if err != nil || v.Reason != urlgate.ReasonUnknown {
		t.Fatalf("verdict = %+v, %v", v, err)
	}
}

// A host one edit or one top-level domain away from a known site is asked about with a
// warning that names the known site (DA-123).
func TestWebHopWarnsAboutATypoOrTLDSwap(t *testing.T) {
	h := newTestHarness(t)
	gate, err := h.api.urlGate()
	if err != nil {
		t.Fatal(err)
	}
	h.prompter.mu.Lock()
	h.prompter.confirmAllow = false
	h.prompter.mu.Unlock()
	scope := webHopScope(t, h)
	for target, want := range map[string]string{
		"https://uniswop.org/swap": "Warning: uniswop.org looks like uniswap.org but is a different site.",
		"https://uniswap.com/swap": "Warning: uniswap.com looks like uniswap.org but is a different site.",
	} {
		v, err := gate.Check(t.Context(), target)
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := scope.approveWebHop(t.Context(), target, v); ok || err != nil {
			t.Fatalf("%s: %v, %v", target, ok, err)
		}
		if got := h.prompter.lastConfirm().Detail; !strings.HasPrefix(got, want) || !strings.HasSuffix(got, "Send a request to "+target) {
			t.Fatalf("%s: detail = %q", target, got)
		}
	}
	// A host that is not close to a known site gets no warning.
	v, err := gate.Check(t.Context(), "https://docs.example-vendor.org/guide")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := scope.approveWebHop(t.Context(), "https://docs.example-vendor.org/guide", v); err != nil {
		t.Fatal(err)
	}
	if got := h.prompter.lastConfirm().Detail; strings.Contains(got, "Warning") {
		t.Fatalf("plain host detail = %q", got)
	}
}

// fakeURLDecisions is the person's own verdict history for the URL gate.
type fakeURLDecisions struct{ flagged, safe map[string]bool }

func (d fakeURLDecisions) IsSafe(_ context.Context, domain string) (bool, error) {
	return d.safe[domain], nil
}

func (d fakeURLDecisions) IsFlagged(_ context.Context, host string) (bool, error) {
	return d.flagged[host], nil
}

// The app's URL gate consults the person's own decisions when it has them; it no longer
// loads the gate with no decisions at all (VHA-048).
func TestURLGatePassesTheUserDecisions(t *testing.T) {
	h := newTestHarness(t)
	h.api.urlDecisions = fakeURLDecisions{
		flagged: map[string]bool{"app.uniswap.org": true},
		safe:    map[string]bool{"some-new-dapp.xyz": true},
	}
	gate, err := h.api.urlGate()
	if err != nil {
		t.Fatal(err)
	}
	if v, err := gate.Check(t.Context(), "https://app.uniswap.org/"); err != nil || v.Reason != urlgate.ReasonUserFlagged {
		t.Fatalf("user-flagged host = %+v, %v", v, err)
	}
	if v, err := gate.Check(t.Context(), "https://some-new-dapp.xyz/"); err != nil || v.Reason != urlgate.ReasonUserSafe || !v.Trusted {
		t.Fatalf("user-safe domain = %+v, %v", v, err)
	}
}
