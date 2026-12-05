package replay

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/model"
	ostore "accesslayer/internal/observe/store"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

// runCtxTurn runs one turn of conversation convID through the engine as the app does, from
// conversation context version ctxVersion (0 for none) and the compaction comp, and records
// what the app records for replay: the turn's start compaction, window and context version,
// and its end compaction.
func runCtxTurn(t *testing.T, st *store.Store, eng *turn.Engine, convID, turnID, userText string, cat turn.Catalog,
	comp turn.CompactionState, window int, ctxVersion int, script *replayScript, sent *[]model.Request) turn.Final {
	t.Helper()
	ctx := context.Background()
	catBytes, _ := cat.Bytes()
	specsBytes, _ := cat.SpecsJSON()
	sys := turn.SystemPrompt()
	cfgHash := turn.ConfigHashOf(sys, catBytes, string(model.WireNative), "fp-test")
	through, text := 0, ""
	if ctxVersion > 0 {
		m, err := st.ConversationContextVersion(ctx, convID, ctxVersion)
		if err != nil {
			t.Fatal(err)
		}
		through, text = m.ThroughTurnSeq, m.Text
	}
	turnsBefore, err := st.ListTurnsAfter(ctx, convID, through)
	if err != nil {
		t.Fatal(err)
	}
	prior, err := turn.PriorsAfter(turnsBefore, nil, func(id string) ([]store.TurnStep, error) { return st.ListTurnSteps(ctx, id) }, through)
	if err != nil {
		t.Fatal(err)
	}
	all, _ := st.ListTurns(ctx, convID)
	now := int64(1000 + len(all)*100)
	userMsg, assistantMsg, err := st.StartTurn(ctx, store.TurnStart{
		ConversationID: convID,
		User:           store.Message{Role: store.RoleUser, TurnID: turnID, Text: userText, Status: store.StatusComplete, CreatedAtMs: now, UpdatedAtMs: now},
		Assistant:      store.Message{Role: store.RoleAssistant, TurnID: turnID, Status: store.StatusStreaming, CreatedAtMs: now, UpdatedAtMs: now},
		Turn: &store.NewTurn{ConfigHash: cfgHash, ScreenedUserText: userText,
			Diagnostics: &store.NewTurnDiagnostics{
				Turn: store.TurnDiagnostics{TriggerKind: "user", PrivacyMode: "hosted_strict", ProfileName: "hosted_native",
					BuildRevision: "test", MaxModelSteps: 8, MaxToolCalls: 12, MaxCallsPerStep: 4},
				Snapshot: store.ConfigSnapshot{SystemPrompt: sys, CatalogJSON: string(catBytes), SpecsJSON: string(specsBytes),
					Wire: string(model.WireNative), DestinationFingerprint: "fp-test", ModelID: "test-model"},
			}},
	})
	if err != nil {
		t.Fatal(err)
	}
	compJSON := ""
	if !comp.IsZero() {
		b, _ := json.Marshal(comp)
		compJSON = string(b)
	}
	if err := st.SetTurnCompactionStart(ctx, turnID, compJSON, window); err != nil {
		t.Fatal(err)
	}
	if err := st.SetTurnContextVersion(ctx, turnID, ctxVersion); err != nil {
		t.Fatal(err)
	}
	fin := eng.Run(ctx, turn.Turn{ID: turnID, ConversationID: convID, AssistantMessageID: assistantMsg.ID, ModelID: "test-model",
		Catalog: cat, Prior: prior, UserText: userText, TurnSeq: userMsg.Seq, ContextWindow: window, Compaction: comp,
		ConversationContext: text,
		Step: func(c context.Context, req model.Request, f func(string)) (model.Outcome, error) {
			*sent = append(*sent, req)
			return script.step(c, req, f)
		},
		ScreenReply: func(_ context.Context, s string) (string, error) { return s, nil },
		Classify:    func(error) (string, string) { return "provider_error", "error" }})
	endJSON := ""
	if !fin.Compaction.IsZero() {
		b, _ := json.Marshal(fin.Compaction)
		endJSON = string(b)
	}
	if err := st.SetTurnCompactionEnd(ctx, turnID, endJSON); err != nil {
		t.Fatal(err)
	}
	return fin
}

// Replay rebuilds the exact requests of turns that started from a conversation context: one
// that compacted near the window mid-turn, and the next one, which carries that compaction.
func TestReplayRebuildsTurnsAfterAConversationContext(t *testing.T) {
	ctx := context.Background()
	st, dbPath := openReplayDB(t)
	now := time.Unix(1700000000, 0)
	tick := func() time.Time { now = now.Add(5 * time.Millisecond); return now }
	eng := turn.NewEngine(st, tick)
	if err := st.CreateConversation(ctx, store.Conversation{ID: "c", Name: "c", DestinationFingerprint: "fp-test", DestinationLabel: "test", CreatedAtMs: 1, UpdatedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	readPage := replayTestTool{name: "read_page", spec: turn.Spec{},
		params: json.RawMessage(`{"type":"object","properties":{"page":{"type":"string"},"offset":{"type":"integer"}},"required":["page"],"additionalProperties":false}`),
		data:   json.RawMessage(`{"page":"[PAGE_1]","offset":0,"next_offset":14,"text":"` + strings.Repeat("Long text. ", 30) + `"}`)}
	cat := turn.Catalog{readPage}
	var sent []model.Request
	reply := func(s string) *replayScript {
		return &replayScript{steps: []func(model.Request) (model.Outcome, error){func(model.Request) (model.Outcome, error) { return model.Outcome{Text: s}, nil }}}
	}
	for i := 1; i <= 4; i++ {
		runCtxTurn(t, st, eng, "c", "t"+strconv.Itoa(i), "hello", cat, turn.CompactionState{}, 1000, 0, reply("r"), &sent)
	}
	turns, _ := st.ListTurns(ctx, "c")
	m, err := st.SaveConversationContext(ctx, store.ConversationContext{ConversationID: "c", ThroughTurnSeq: turns[1].TurnSeq,
		Text: "[Conversation context: two turns]\n[End of conversation context]", TurnsCovered: 2, ModelID: "test-model", CreatedAtMs: 5})
	if err != nil {
		t.Fatal(err)
	}
	fin5 := runCtxTurn(t, st, eng, "c", "t5", "read it", cat, turn.CompactionState{}, 1000, m.Version, &replayScript{steps: []func(model.Request) (model.Outcome, error){
		func(model.Request) (model.Outcome, error) {
			return model.Outcome{Calls: []model.Call{{Name: "read_page", Args: json.RawMessage(`{"page":"[PAGE_1]"}`)}}, Usage: model.Usage{PromptTokens: 900}}, nil
		},
		func(model.Request) (model.Outcome, error) {
			return model.Outcome{Calls: []model.Call{{Name: "read_page", Args: json.RawMessage(`{"page":"[PAGE_1]","offset":14}`)}}, Usage: model.Usage{PromptTokens: 600}}, nil
		},
		func(model.Request) (model.Outcome, error) {
			return model.Outcome{Text: "Done.", Usage: model.Usage{PromptTokens: 650}}, nil
		},
	}}, &sent)
	if fin5.Compaction.IsZero() {
		t.Fatal("turn 5 did not compact near the window")
	}
	runCtxTurn(t, st, eng, "c", "t6", "again", cat, fin5.Compaction, 1000, m.Version, reply("ok"), &sent)
	if !strings.HasPrefix(sent[len(sent)-1].History[0].Text, "[Conversation context") {
		t.Fatalf("context not sent: %q", sent[len(sent)-1].History[0].Text)
	}
	r, err := ostore.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	rep, err := Conversation(ctx, r, "c")
	if err != nil {
		t.Fatal(err)
	}
	if rep.Summary.Turns != 6 || rep.Summary.Passed != 6 || rep.Summary.Differ != 0 {
		for _, tr := range rep.Turns {
			t.Logf("turn %s result=%s skip=%s diffs=%+v", tr.TurnID, tr.Result, tr.SkipReason, tr.Differences)
		}
		t.Fatalf("summary = %+v", rep.Summary)
	}
}
