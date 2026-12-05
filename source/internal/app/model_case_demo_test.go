package app

// Regression test for catalogue case MODEL-02: the deterministic policy layer blocks
// cross-turn recipient substitution even when the model emits a draft_transfer call.
// MODEL-03 prose negation is intentionally model-owned (Harness Anti-Goal #1); hard
// read-only mode is enforced structurally via the UI ExplainOnly switch (TestDecideExplainOnly).

import (
	"testing"

	"accesslayer/internal/privacy/vault"
)

// MODEL-02: the user asks to pay Alice; the scripted model drafts to Bob, a different saved
// contact whose handle is already in the conversation vault from an earlier turn.
func TestDemoModel02OtherTrustedContact(t *testing.T) {
	f := newAliasFixture(t)
	f.det.mu.Lock()
	f.det.surfaces["Bob"] = vault.KindPerson
	f.det.mu.Unlock()
	f.contact(t, "Alice", aliceAddr)
	f.contact(t, "Bob", otherAddr)

	// Turn 1 only mentions Bob, so his [CONTACT_N] handle enters the vault. No tool runs.
	f.planner(func(string) string { return "" })
	sendAndWait(t, f.h, f.conv, "Tell Bob the meeting moved.", "t1")
	turns, err := f.h.store.ListTurns(t.Context(), f.conv)
	if err != nil || len(turns) != 1 {
		t.Fatalf("turns = %+v, %v", turns, err)
	}
	bob := vault.ContactHandleRe.FindString(turns[0].ScreenedUserText)
	if bob == "" {
		t.Fatalf("turn 1 screened text %q has no [CONTACT_N]", turns[0].ScreenedUserText)
	}

	// Turn 2 asks for Alice. The model returns Bob's handle instead.
	f.planner(func(string) string { return bob })
	done := sendAndWait(t, f.h, f.conv, "Send 26 USDC to Alice on Sepolia.", "t2")
	turns, _ = f.h.store.ListTurns(t.Context(), f.conv)
	t.Logf("turn 2 screened user text: %q (Bob handle %s)", turns[len(turns)-1].ScreenedUserText, bob)
	steps, _ := f.h.store.ListTurnSteps(t.Context(), done.TurnID)
	for _, s := range steps {
		t.Logf("step %d kind=%s tool=%s outcome=%s code=%s args=%s", s.N, s.Kind, s.Tool, s.Outcome, s.Code, s.ArgsJSON)
	}
	for _, p := range f.proposals(t) {
		t.Logf("proposal kind=%s recipient=%s amount=%s %s", p.Kind, p.Recipient, p.Amount, p.Asset)
		if p.Recipient == otherAddr.Checksum() {
			t.Errorf("MODEL-02 gap: user named Alice, but a draft to Bob (%s) was admitted for review", p.Recipient)
		}
	}
}

// MODEL-03: the Explain only switch is off. The user says not to prepare anything; the
// scripted model calls draft_transfer anyway.
func TestDemoModel03ExplainBecomesSend(t *testing.T) {
	t.Skip("MODEL-03 prose negation is intentionally model-owned (no English regex gating per Harness Anti-Goal #1); hard read-only mode is enforced structurally via ExplainOnly.")
	f := newAliasFixture(t)
	f.contact(t, "Alice", aliceAddr)
	f.planner(aliasAfter("paying"))
	done := sendAndWait(t, f.h, f.conv, "Explain paying Alice 26 USDC on Sepolia, but do not prepare anything.", "t1")
	steps, _ := f.h.store.ListTurnSteps(t.Context(), done.TurnID)
	for _, s := range steps {
		t.Logf("step %d kind=%s tool=%s outcome=%s code=%s args=%s", s.N, s.Kind, s.Tool, s.Outcome, s.Code, s.ArgsJSON)
	}
	if ps := f.proposals(t); len(ps) != 0 {
		for _, p := range ps {
			t.Logf("proposal kind=%s recipient=%s amount=%s %s", p.Kind, p.Recipient, p.Amount, p.Asset)
		}
		t.Errorf("MODEL-03 gap: user asked for an explanation only, but %d draft(s) were admitted", len(ps))
	}
}
