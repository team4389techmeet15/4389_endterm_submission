package store

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
)

// draftTurn starts the running turn id in conv.
func draftTurn(t *testing.T, s *Store, conv, id string) {
	t.Helper()
	c, err := s.GetConversation(context.Background(), conv)
	if err != nil {
		t.Fatal(err)
	}
	start := TurnStart{
		ConversationID: conv,
		User:           Message{Role: RoleUser, TurnID: id, Text: "pay", Status: StatusComplete, CreatedAtMs: 10, UpdatedAtMs: 10},
		Assistant:      Message{Role: RoleAssistant, TurnID: id, Status: StatusStreaming, CreatedAtMs: 10, UpdatedAtMs: 10},
		Turn:           &NewTurn{ConfigHash: "cfg", ScreenedUserText: "pay [ADDR_1]"},
	}
	if c.DestinationFingerprint == "" {
		start.Bind = &ConversationBinding{ConnectionID: "m", Fingerprint: "fp", Label: "Local"}
	}
	if _, _, err := s.StartTurn(context.Background(), start); err != nil {
		t.Fatal(err)
	}
}

func finishDraftTurn(t *testing.T, s *Store, id string, state TurnState, tainted bool) {
	t.Helper()
	if err := s.FinishTurn(context.Background(), TurnFinish{TurnID: id, Status: StatusComplete, State: state, Tainted: tainted, NowMs: 20}); err != nil {
		t.Fatal(err)
	}
}

func draftStore(t *testing.T, convs ...string) *Store {
	t.Helper()
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.UpsertModelConnection(ctx, ModelConnection{ID: "m", Label: "Local", Adapter: "openai", Preset: "llama-server",
		SafeOrigin: "http://127.0.0.1:8080", BaseURL: "http://127.0.0.1:8080/v1", ModelID: "m", AuthKind: AuthNone, CreatedAtMs: 1, UpdatedAtMs: 1}, true); err != nil {
		t.Fatal(err)
	}
	for _, c := range convs {
		if err := s.CreateConversation(ctx, Conversation{ID: c, Name: c, CreatedAtMs: 1, UpdatedAtMs: 1}); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func openRefs(t *testing.T, s *Store, conv string) []string {
	t.Helper()
	open, err := s.ListOpenDrafts(context.Background(), conv)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, d := range open {
		out = append(out, fmt.Sprintf("%d:%s", d.Ref, d.ID))
	}
	return out
}

// A conversation holds several open drafts, each with its own id and reference, and a turn
// can save one after another turn's draft. Discarding one leaves the others open.
func TestSeveralOpenDraftsPerConversation(t *testing.T) {
	ctx := context.Background()
	s := draftStore(t, "c1", "c2")
	for i, id := range []string{"t1", "t2"} {
		draftTurn(t, s, "c1", id)
		ref, err := s.SaveDraft(ctx, fmt.Sprintf("draft_%d", i+1), id, []byte(fmt.Sprintf(`[{"n":%d}]`, i)), 30)
		if err != nil || ref != i+1 {
			t.Fatalf("SaveDraft %s = %d, %v", id, ref, err)
		}
		finishDraftTurn(t, s, id, TurnProposed, false)
	}
	draftTurn(t, s, "c2", "t3")
	if ref, err := s.SaveDraft(ctx, "draft_3", "t3", []byte(`[]`), 30); err != nil || ref != 1 {
		t.Fatalf("the first draft of another conversation = %d, %v", ref, err)
	}
	finishDraftTurn(t, s, "t3", TurnProposed, false)
	if got := openRefs(t, s, "c1"); !slices.Equal(got, []string{"1:draft_1", "2:draft_2"}) {
		t.Fatalf("open drafts = %v", got)
	}
	d, err := s.GetDraft(ctx, "draft_2")
	if err != nil || d.TurnID != "t2" || d.ConversationID != "c1" || d.Evidence != sha256.Sum256(d.Snapshot) || d.Closed {
		t.Fatalf("GetDraft = %+v, %v", d, err)
	}
	if err := s.ChangeDraft(ctx, d, d.Snapshot, true); err != nil {
		t.Fatal(err)
	}
	if err := s.ChangeDraft(ctx, d, d.Snapshot, true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a second change with the old evidence = %v", err)
	}
	if got := openRefs(t, s, "c1"); !slices.Equal(got, []string{"1:draft_1"}) {
		t.Fatalf("open drafts after a discard = %v", got)
	}
	if closed, err := s.GetDraft(ctx, "draft_2"); err != nil || !closed.Closed {
		t.Fatalf("a discarded draft = %+v, %v", closed, err)
	}
	// A discarded draft keeps its reference: the next one does not reuse it.
	draftTurn(t, s, "c1", "t4")
	if ref, err := s.SaveDraft(ctx, "draft_4", "t4", []byte(`[]`), 40); err != nil || ref != 3 {
		t.Fatalf("the draft after a discard = %d, %v", ref, err)
	}
	listed, err := s.ListDrafts(ctx, "c1")
	if err != nil || len(listed) != 2 {
		t.Fatalf("ListDrafts shows finished turns only = %+v, %v", listed, err)
	}
}

// A draft reaches readers only after its turn ended proposed, never from a tainted turn, and
// only a running untainted turn can save one.
func TestDraftVisibilityRules(t *testing.T) {
	ctx := context.Background()
	s := draftStore(t, "c")
	draftTurn(t, s, "c", "running")
	if _, err := s.SaveDraft(ctx, "draft_r", "running", []byte(`[]`), 1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetDraft(ctx, "draft_r"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a draft of a running turn = %v", err)
	}
	finishDraftTurn(t, s, "running", TurnProposed, true)
	if _, err := s.GetDraft(ctx, "draft_r"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a draft of a tainted turn = %v", err)
	}
	if got := openRefs(t, s, "c"); len(got) != 0 {
		t.Fatalf("open drafts of a tainted turn = %v", got)
	}
	draftTurn(t, s, "c", "done")
	finishDraftTurn(t, s, "done", TurnAnswered, false)
	if _, err := s.SaveDraft(ctx, "draft_late", "done", []byte(`[]`), 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a finished turn saved a draft: %v", err)
	}
}

// A call draft is closed once a typed call action holds its id: the dispatch of
// ApproveDraft began, so the draft leaves the open list and can no longer be discarded.
func TestCallActionClosesItsDraft(t *testing.T) {
	ctx := context.Background()
	s := draftStore(t, "c")
	draftTurn(t, s, "c", "t1")
	if _, err := s.SaveDraft(ctx, "draft_call", "t1", []byte(`{"call_draft":{}}`), 1); err != nil {
		t.Fatal(err)
	}
	finishDraftTurn(t, s, "t1", TurnProposed, false)
	if got := openRefs(t, s, "c"); len(got) != 1 {
		t.Fatalf("open drafts before the call action = %v", got)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO call_actions (id, chain_id, sender, nonce, kind, state, active, snapshot, created_at_ms, updated_at_ms)
		VALUES ('draft_call', 11155111, zeroblob(20), zeroblob(8), 'defi_call', 'dispatching', 1, x'7b7d', 1, 1)`); err != nil {
		t.Fatal(err)
	}
	d, err := s.GetDraft(ctx, "draft_call")
	if err != nil || !d.Closed {
		t.Fatalf("draft after its call action: %+v %v", d, err)
	}
	if got := openRefs(t, s, "c"); len(got) != 0 {
		t.Fatalf("open drafts after the call action = %v", got)
	}
	if err := s.ChangeDraft(ctx, d, nil, true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("discard of a dispatched call draft = %v", err)
	}
}

// ReplaceDraft closes an open draft and saves its replacement under a new id and the next
// reference, for the same turn, once: the old evidence cannot replace it again, and a
// closed or hidden draft is not replaced. DraftIDForTurn then finds the replacement.
func TestReplaceDraft(t *testing.T) {
	ctx := context.Background()
	s := draftStore(t, "c")
	draftTurn(t, s, "c", "t1")
	if _, err := s.SaveDraft(ctx, "draft_a", "t1", []byte(`[{"amount":"1"}]`), 10); err != nil {
		t.Fatal(err)
	}
	finishDraftTurn(t, s, "t1", TurnProposed, false)
	old, err := s.GetDraft(ctx, "draft_a")
	if err != nil {
		t.Fatal(err)
	}
	ref, err := s.ReplaceDraft(ctx, old, "draft_b", []byte(`[{"amount":"2"}]`), 20)
	if err != nil || ref != 2 {
		t.Fatalf("ReplaceDraft = %d, %v", ref, err)
	}
	next, err := s.GetDraft(ctx, "draft_b")
	if err != nil || next.TurnID != "t1" || next.ConversationID != "c" || next.Closed || string(next.Snapshot) != `[{"amount":"2"}]` {
		t.Fatalf("replacement = %+v, %v", next, err)
	}
	if closed, err := s.GetDraft(ctx, "draft_a"); err != nil || !closed.Closed {
		t.Fatalf("replaced draft = %+v, %v", closed, err)
	}
	if got := openRefs(t, s, "c"); !slices.Equal(got, []string{"2:draft_b"}) {
		t.Fatalf("open drafts = %v", got)
	}
	if id, err := s.DraftIDForTurn(ctx, "t1"); err != nil || id != "draft_b" {
		t.Fatalf("DraftIDForTurn = %q, %v", id, err)
	}
	if _, err := s.ReplaceDraft(ctx, old, "draft_c", []byte(`[]`), 30); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a second replacement with the old evidence = %v", err)
	}
	if _, err := s.GetDraft(ctx, "draft_c"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a refused replacement saved a draft: %v", err)
	}
}

// DraftIDForTurn follows the visibility rules of the list: the draft of a running or a
// tainted turn is not found.
func TestDraftIDForTurnHidesWhatTheListHides(t *testing.T) {
	ctx := context.Background()
	s := draftStore(t, "c")
	draftTurn(t, s, "c", "t1")
	if _, err := s.SaveDraft(ctx, "draft_r", "t1", []byte(`[]`), 1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DraftIDForTurn(ctx, "t1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the draft of a running turn = %v", err)
	}
	finishDraftTurn(t, s, "t1", TurnProposed, true)
	if _, err := s.DraftIDForTurn(ctx, "t1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the draft of a tainted turn = %v", err)
	}
}

// ListDrafts lists every open draft, the newest first, and only the newest 50 drafts when
// counting closed ones.
func TestListDraftsKeepsEveryOpenDraft(t *testing.T) {
	ctx := context.Background()
	s := draftStore(t, "c")
	for i := range 60 {
		id := fmt.Sprintf("t%02d", i)
		draftTurn(t, s, "c", id)
		if _, err := s.SaveDraft(ctx, "draft_"+id, id, []byte(fmt.Sprintf(`[{"n":%d}]`, i)), int64(100+i)); err != nil {
			t.Fatal(err)
		}
		finishDraftTurn(t, s, id, TurnProposed, false)
	}
	// Close the newest 20: the 40 older open drafts must all stay listed.
	for i := 40; i < 60; i++ {
		d, err := s.GetDraft(ctx, fmt.Sprintf("draft_t%02d", i))
		if err != nil {
			t.Fatal(err)
		}
		if err := s.ChangeDraft(ctx, d, d.Snapshot, true); err != nil {
			t.Fatal(err)
		}
	}
	listed, err := s.ListDrafts(ctx, "c")
	if err != nil {
		t.Fatal(err)
	}
	open, closed := 0, 0
	for i, d := range listed {
		if i > 0 && listed[i-1].Ref < d.Ref {
			t.Fatalf("not newest first at %d: %d before %d", i, listed[i-1].Ref, d.Ref)
		}
		if d.Closed {
			closed++
		} else {
			open++
		}
	}
	if open != 40 || closed != 20 {
		t.Fatalf("listed %d open and %d closed drafts, want 40 and 20", open, closed)
	}
	// With every draft closed, the list keeps the newest 50.
	for i := range 40 {
		d, err := s.GetDraft(ctx, fmt.Sprintf("draft_t%02d", i))
		if err != nil {
			t.Fatal(err)
		}
		if err := s.ChangeDraft(ctx, d, d.Snapshot, true); err != nil {
			t.Fatal(err)
		}
	}
	if listed, err := s.ListDrafts(ctx, "c"); err != nil || len(listed) != 50 || listed[0].ID != "draft_t59" {
		t.Fatalf("closed drafts listed = %d, %v", len(listed), err)
	}
}

// Migration 0024 copies every intent request into drafts with the turn's id as the draft's
// id, numbers them per conversation in turn order, keeps snapshot, evidence and the discard
// flag byte for byte, and leaves intent_requests as it was. A version that another branch
// recorded (23 here) does not stop the upgrade.
func TestMigration0024CopiesIntentRequests(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	rawDB, apply := rawMigratedDB(t, dataDir)
	for _, m := range schemaMigrations {
		if m.version > 22 {
			break
		}
		apply(shippedFile(t, m), m.version)
	}
	apply("SELECT 1", 23)
	snap := func(n int) []byte { return []byte(fmt.Sprintf(`{"Proposal":{"id":"t%d"}}`, n)) }
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO conversations (id, name, destination_fingerprint, destination_label, created_at_ms, updated_at_ms, next_handle_seq)
		VALUES ('c1', 'one', 'fp', 'Local', 1, 1, 1), ('c2', 'two', 'fp', 'Local', 1, 1, 1);
		INSERT INTO turns (id, conversation_id, user_message_id, assistant_message_id, turn_seq, state, config_hash, screened_user_text, created_at_ms, updated_at_ms)
		VALUES ('t3', 'c1', 5, 6, 3, 'proposed', 'cfg', 'pay', 30, 30),
		       ('t1', 'c1', 1, 2, 1, 'proposed', 'cfg', 'pay', 10, 10),
		       ('t2', 'c2', 1, 2, 1, 'proposed', 'cfg', 'pay', 20, 20);`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	for i, discarded := range []bool{false, false, true} {
		n := i + 1
		sum := sha256.Sum256(snap(n))
		if _, err := rawDB.ExecContext(ctx, `INSERT INTO intent_requests (turn_id, snapshot, evidence, discarded) VALUES (?, ?, ?, ?)`,
			fmt.Sprintf("t%d", n), snap(n), sum[:], discarded); err != nil {
			t.Fatal(err)
		}
	}
	closeRawDB(t, rawDB, dataDir)

	s, err := Open(ctx, dataDir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	for _, tc := range []struct {
		id, conv string
		ref      int
		closed   bool
	}{{"t1", "c1", 1, false}, {"t3", "c1", 2, true}, {"t2", "c2", 1, false}} {
		d, err := s.GetDraft(ctx, tc.id)
		n := int(tc.id[1] - '0')
		if err != nil || d.TurnID != tc.id || d.ConversationID != tc.conv || d.Ref != tc.ref || d.Closed != tc.closed ||
			string(d.Snapshot) != string(snap(n)) || d.Evidence != sha256.Sum256(snap(n)) {
			t.Fatalf("draft %s = %+v, %v", tc.id, d, err)
		}
	}
	if got := openRefs(t, s, "c1"); !slices.Equal(got, []string{"1:t1"}) {
		t.Fatalf("open drafts of c1 = %v", got)
	}
	var kept int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM intent_requests`).Scan(&kept); err != nil || kept != 3 {
		t.Fatalf("intent_requests rows after the upgrade = %d, %v", kept, err)
	}
	// The next draft of c1 continues the numbering.
	draftTurn(t, s, "c1", "t4")
	if ref, err := s.SaveDraft(ctx, "draft_new", "t4", []byte(`[]`), 40); err != nil || ref != 3 {
		t.Fatalf("SaveDraft after the upgrade = %d, %v", ref, err)
	}
	if c, err := s.GetConversation(ctx, "c1"); err != nil || c.ExplainOnly {
		t.Fatalf("explain only after the upgrade = %+v, %v", c, err)
	}
}

func TestExplainOnlyIsStoredPerConversation(t *testing.T) {
	ctx := context.Background()
	s := draftStore(t, "c1", "c2")
	if err := s.SetConversationExplainOnly(ctx, "c1", true); err != nil {
		t.Fatal(err)
	}
	one, err := s.GetConversation(ctx, "c1")
	if err != nil || !one.ExplainOnly || one.UpdatedAtMs != 1 {
		t.Fatalf("c1 = %+v, %v", one, err)
	}
	all, err := s.ListConversations(ctx)
	if err != nil || len(all) != 2 {
		t.Fatalf("ListConversations = %+v, %v", all, err)
	}
	for _, c := range all {
		if c.ExplainOnly != (c.ID == "c1") {
			t.Fatalf("conversation %s explain only = %v", c.ID, c.ExplainOnly)
		}
	}
	if err := s.SetConversationExplainOnly(ctx, "missing", true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("an unknown conversation = %v", err)
	}
}

func TestConversationFlagsAreMonotonicPerConversation(t *testing.T) {
	ctx := context.Background()
	s := draftStore(t, "c1", "c2")
	if err := s.MarkConversationFlags(ctx, "c1", true, false); err != nil {
		t.Fatal(err)
	}
	c1, err := s.GetConversation(ctx, "c1")
	if err != nil || !c1.PrivateRead || c1.UntrustedIngested || c1.UpdatedAtMs != 1 {
		t.Fatalf("c1 after private read = %+v, %v", c1, err)
	}
	// Passing false never clears a previously set flag.
	if err := s.MarkConversationFlags(ctx, "c1", false, true); err != nil {
		t.Fatal(err)
	}
	c1, err = s.GetConversation(ctx, "c1")
	if err != nil || !c1.PrivateRead || !c1.UntrustedIngested {
		t.Fatalf("c1 after untrusted = %+v, %v", c1, err)
	}
	all, err := s.ListConversations(ctx)
	if err != nil || len(all) != 2 {
		t.Fatalf("ListConversations = %+v, %v", all, err)
	}
	for _, c := range all {
		want := c.ID == "c1"
		if c.PrivateRead != want || c.UntrustedIngested != want {
			t.Fatalf("conversation %s flags = (%v, %v), want %v", c.ID, c.PrivateRead, c.UntrustedIngested, want)
		}
	}
	if err := s.MarkConversationFlags(ctx, "missing", true, false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown conversation = %v", err)
	}
}

func TestDiscardDraftForRunningTurn(t *testing.T) {
	ctx := context.Background()
	s := draftStore(t, "c1")
	draftTurn(t, s, "c1", "t1")
	ref, err := s.SaveDraft(ctx, "d1", "t1", []byte(`[{"call":1}]`), 10)
	if err != nil || ref != 1 {
		t.Fatalf("SaveDraft = %d, %v", ref, err)
	}
	// While t1 is running, GetDraftByRef hides it from the page, and another turn cannot see it.
	if _, err := s.GetDraftByRef(ctx, "c1", ref); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetDraftByRef during running turn = %v, want ErrNotFound", err)
	}
	if _, err := s.GetDraftByRefForTurn(ctx, "c1", "t_other", ref); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetDraftByRefForTurn from another turn = %v, want ErrNotFound", err)
	}
	// The owning running turn can read and discard its own draft.
	d, err := s.GetDraftByRefForTurn(ctx, "c1", "t1", ref)
	if err != nil || d.ID != "d1" || d.TurnID != "t1" || d.Closed {
		t.Fatalf("GetDraftByRefForTurn(t1) = %+v, %v", d, err)
	}
	if err := s.DiscardDraftForTurn(ctx, d, "t1"); err != nil {
		t.Fatalf("DiscardDraftForTurn = %v", err)
	}
	// Re-discarding fails with ErrNotFound because evidence/open check prevents double-discard.
	if err := s.DiscardDraftForTurn(ctx, d, "t1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second DiscardDraftForTurn = %v, want ErrNotFound", err)
	}
	d2, err := s.GetDraftByRefForTurn(ctx, "c1", "t1", ref)
	if err != nil || !d2.Closed {
		t.Fatalf("draft after discard = %+v, %v", d2, err)
	}

	// When a turn saves two drafts and discards the newer one, DraftIDForTurn returns the
	// remaining open draft rather than the discarded newer ref.
	draftTurn(t, s, "c1", "t2")
	refA, err := s.SaveDraft(ctx, "d_open", "t2", []byte(`[{"call":"a"}]`), 20)
	if err != nil {
		t.Fatal(err)
	}
	refB, err := s.SaveDraft(ctx, "d_disc", "t2", []byte(`[{"call":"b"}]`), 21)
	if err != nil {
		t.Fatal(err)
	}
	rowB, err := s.GetDraftByRefForTurn(ctx, "c1", "t2", refB)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DiscardDraftForTurn(ctx, rowB, "t2"); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishTurn(ctx, TurnFinish{TurnID: "t2", State: TurnProposed, Status: StatusComplete, NowMs: 25}); err != nil {
		t.Fatal(err)
	}
	if gotID, err := s.DraftIDForTurn(ctx, "t2"); err != nil || gotID != "d_open" || refA >= refB {
		t.Fatalf("DraftIDForTurn(t2) = %q, %v (refs %d, %d), want d_open", gotID, err, refA, refB)
	}
}
