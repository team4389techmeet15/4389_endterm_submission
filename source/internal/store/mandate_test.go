package store

import (
	"context"
	"crypto/sha256"
	"strings"
	"testing"
)

func mandateBody(kind, extra string) string {
	return `{"v":1,"kind":"` + kind + `"` + extra + `}`
}

func TestMandateEntriesAreHashedListedAndWrittenOnce(t *testing.T) {
	ctx := context.Background()
	s, _ := openTurnStore(t)
	startTestTurn(t, s, "turn_a", true)
	startTestTurn(t, s, "turn_b", false)
	asked := mandateBody("asked", `,"turn":"turn_a"`)
	approved := mandateBody("approved", `,"action":"rev-1"`)
	entries := []MandateEntry{
		{TurnID: "turn_a", Kind: MandateAsked, ActionID: "turn_a", Body: asked, CreatedAtMs: 10},
		{TurnID: "turn_a", Kind: MandateApproved, ActionID: "rev-1", Body: approved, CreatedAtMs: 11},
		// A batch files the same approval under each member turn.
		{TurnID: "turn_b", Kind: MandateApproved, ActionID: "rev-1", Body: approved, CreatedAtMs: 11},
	}
	if err := s.AppendMandateEntries(ctx, entries); err != nil {
		t.Fatal(err)
	}
	// Writing the same entry again under the same turn adds nothing.
	if err := s.AppendMandateEntries(ctx, entries[:1]); err != nil {
		t.Fatal(err)
	}
	got, err := s.ListMandateEntriesForTurn(ctx, "turn_a")
	if err != nil || len(got) != 2 {
		t.Fatalf("turn_a entries = %+v, %v", got, err)
	}
	if got[0].Kind != MandateAsked || got[0].Body != asked || got[0].Hash != MandateHash(asked) || got[0].ActionID != "turn_a" || got[0].CreatedAtMs != 10 ||
		got[1].Kind != MandateApproved || got[1].Hash != MandateHash(approved) || got[1].Seq <= got[0].Seq {
		t.Fatalf("turn_a entries = %+v", got)
	}
	// The hash is domain-separated: it is not the plain SHA-256 of the body.
	if MandateHash(asked) == sha256.Sum256([]byte(asked)) {
		t.Fatal("MandateHash is the plain SHA-256 of the body")
	}
	byAction, err := s.MandateEntriesForAction(ctx, "rev-1", MandateApproved)
	if err != nil || len(byAction) != 2 || byAction[0].TurnID != "turn_a" || byAction[1].TurnID != "turn_b" {
		t.Fatalf("entries for rev-1 = %+v, %v", byAction, err)
	}
	byHash, err := s.MandateEntriesByHash(ctx, [][32]byte{MandateHash(asked), {9}})
	if err != nil || len(byHash) != 1 || byHash[0].TurnID != "turn_a" || byHash[0].Kind != MandateAsked {
		t.Fatalf("entries by hash = %+v, %v", byHash, err)
	}
	if none, err := s.MandateEntriesByHash(ctx, nil); err != nil || len(none) != 0 {
		t.Fatalf("entries by no hash = %+v, %v", none, err)
	}

	// Deleting the conversation deletes its turns and their entries.
	if err := s.DeleteConversation(ctx, "conv-1"); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM mandate_entries`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d entries left after the conversation was deleted, %v", left, err)
	}
}

func TestMandateEntriesUnderAGrantRequest(t *testing.T) {
	ctx := context.Background()
	s, _ := openTurnStore(t)
	entry := MandateEntry{GrantOperationID: "op-1", Kind: MandateAsked, ActionID: "op-1", Body: mandateBody("asked", ""), CreatedAtMs: 1}
	// A grant entry needs its grant request row.
	if err := s.AppendMandateEntries(ctx, []MandateEntry{entry}); err == nil {
		t.Fatal("an entry was filed under a grant request that does not exist")
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO grant_requests (operation_id, chain_id, owner, rpc_profile_id, rpc_profile_updated_at_ms, expires_at_ms, snapshot, status)
		VALUES ('op-1', 31337, zeroblob(20), 'rpc', 1, 2, x'7b7d', 'waiting')`); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendMandateEntries(ctx, []MandateEntry{entry}); err != nil {
		t.Fatal(err)
	}
	got, err := s.ListMandateEntriesForGrant(ctx, "op-1")
	if err != nil || len(got) != 1 || got[0].GrantOperationID != "op-1" || got[0].TurnID != "" {
		t.Fatalf("grant entries = %+v, %v", got, err)
	}
	if turn, err := s.ListMandateEntriesForTurn(ctx, "op-1"); err != nil || len(turn) != 0 {
		t.Fatalf("grant entries listed as a turn's: %+v, %v", turn, err)
	}
}

func TestAppendMandateEntriesRefusesBadEntriesAtomically(t *testing.T) {
	ctx := context.Background()
	s, _ := openTurnStore(t)
	startTestTurn(t, s, "turn_a", true)
	good := MandateEntry{TurnID: "turn_a", Kind: MandateAsked, ActionID: "turn_a", Body: mandateBody("asked", ""), CreatedAtMs: 1}
	for name, bad := range map[string]MandateEntry{
		"no owner":       {Kind: MandateAsked, ActionID: "a", Body: `{}`},
		"two owners":     {TurnID: "turn_a", GrantOperationID: "op", Kind: MandateAsked, ActionID: "a", Body: `{}`},
		"unknown kind":   {TurnID: "turn_a", Kind: "rewritten", ActionID: "a", Body: `{}`},
		"no action":      {TurnID: "turn_a", Kind: MandateAsked, Body: `{}`},
		"unsafe action":  {TurnID: "turn_a", Kind: MandateAsked, ActionID: "a b", Body: `{}`},
		"not json":       {TurnID: "turn_a", Kind: MandateAsked, ActionID: "a", Body: `asked`},
		"not an object":  {TurnID: "turn_a", Kind: MandateAsked, ActionID: "a", Body: `["asked"]`},
		"too long":       {TurnID: "turn_a", Kind: MandateAsked, ActionID: "a", Body: `{"x":"` + strings.Repeat("a", maxMandateBodyBytes) + `"}`},
		"unknown turn":   {TurnID: "turn_none", Kind: MandateAsked, ActionID: "a", Body: `{}`},
		"empty body":     {TurnID: "turn_a", Kind: MandateAsked, ActionID: "a"},
		"wrong-kind tag": {TurnID: "turn_a", Kind: MandateSigned, ActionID: "a", Body: mandateBody("asked", "")},
	} {
		// The good entry goes first, so a refusal must roll it back.
		if err := s.AppendMandateEntries(ctx, []MandateEntry{good, bad}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if got, err := s.ListMandateEntriesForTurn(ctx, "turn_a"); err != nil || len(got) != 0 {
		t.Fatalf("a refused batch left entries: %+v, %v", got, err)
	}
	// The table refuses a hash of the wrong size from any writer.
	if _, err := s.db.ExecContext(ctx, `INSERT INTO mandate_entries (turn_id, kind, action_id, hash, body, created_at_ms)
		VALUES ('turn_a', 'asked', 'a', x'00', '{}', 1)`); err == nil {
		t.Fatal("table accepted a short hash")
	}
}

// A call action owns the entries of a revoke, a grant disable or calls sent one at a time.
// They live in their own table, link by hash as the others do, and need no call action row:
// the click and the dialog come before the call action exists.
func TestMandateEntriesUnderACallAction(t *testing.T) {
	ctx := context.Background()
	s, _ := openTurnStore(t)
	asked := mandateBody("asked", `,"subject":"revoke_allowance"`)
	approved := mandateBody("approved", `,"action":"call-1"`)
	signed := mandateBody("signed", `,"action":"call-1"`)
	entries := []MandateEntry{
		{CallActionID: "call-1", Kind: MandateAsked, ActionID: "call-1", Body: asked, CreatedAtMs: 10},
		{CallActionID: "call-1", Kind: MandateApproved, ActionID: "call-1", Body: approved, CreatedAtMs: 11},
		{CallActionID: "call-1", Kind: MandateSigned, ActionID: "call-1", Body: signed, CreatedAtMs: 12},
	}
	if err := s.AppendMandateEntries(ctx, entries); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendMandateEntries(ctx, entries[:1]); err != nil {
		t.Fatal(err)
	}
	got, err := s.ListMandateEntriesForCall(ctx, "call-1")
	if err != nil || len(got) != 3 || got[0].CallActionID != "call-1" || got[0].Kind != MandateAsked || got[0].Hash != MandateHash(asked) ||
		got[2].Kind != MandateSigned || got[1].Seq <= got[0].Seq {
		t.Fatalf("call-1 entries = %+v, %v", got, err)
	}
	if byAction, err := s.MandateEntriesForAction(ctx, "call-1", MandateApproved); err != nil || len(byAction) != 1 || byAction[0].Body != approved {
		t.Fatalf("approvals of call-1 = %+v, %v", byAction, err)
	}
	if byHash, err := s.MandateEntriesByHash(ctx, [][32]byte{MandateHash(asked)}); err != nil || len(byHash) != 1 || byHash[0].CallActionID != "call-1" {
		t.Fatalf("entries by hash = %+v, %v", byHash, err)
	}
	if turn, err := s.ListMandateEntriesForTurn(ctx, "call-1"); err != nil || len(turn) != 0 {
		t.Fatalf("a call action's entries listed under a turn: %+v, %v", turn, err)
	}
	// An entry names exactly one owner.
	two := MandateEntry{CallActionID: "call-1", GrantOperationID: "op", Kind: MandateAsked, ActionID: "call-1", Body: asked, CreatedAtMs: 13}
	if err := s.AppendMandateEntries(ctx, []MandateEntry{two}); err == nil {
		t.Fatal("an entry with two owners was stored")
	}
}
