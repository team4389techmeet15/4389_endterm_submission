package replay

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/model"
	ostore "accesslayer/internal/observe/store"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

type replayTestTool struct {
	name    string
	spec    turn.Spec
	params  json.RawMessage
	data    json.RawMessage
	extract func(context.Context, json.RawMessage) ([]turn.Field, error)
}

func (s replayTestTool) Name() string            { return s.name }
func (s replayTestTool) Description() string     { return s.name }
func (s replayTestTool) Params() json.RawMessage { return s.params }
func (s replayTestTool) Spec() turn.Spec         { return s.spec }
func (s replayTestTool) Exec(ctx context.Context, _ model.Call) (turn.Result, error) {
	if s.spec.Ingests {
		turn.MarkWebEvidence(ctx)
	}
	return turn.OK(s.data), nil
}
func (s replayTestTool) ExtractFields(ctx context.Context, args json.RawMessage) ([]turn.Field, error) {
	if s.extract == nil {
		return nil, nil
	}
	return s.extract(ctx, args)
}

type replayScript struct {
	steps []func(model.Request) (model.Outcome, error)
	i     int
}

func (s *replayScript) step(_ context.Context, req model.Request, _ func(string)) (model.Outcome, error) {
	fn := s.steps[s.i]
	s.i++
	return fn(req)
}

func openReplayDB(t *testing.T) (*store.Store, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, st.DBPath()
}

func runRecordedTurn(
	t *testing.T,
	st *store.Store,
	eng *turn.Engine,
	convID, turnID, userText string,
	cat turn.Catalog,
	comp turn.CompactionState,
	window int,
	convPrivate, convUntrusted bool,
	script *replayScript,
) turn.Final {
	t.Helper()
	ctx := context.Background()
	catBytes, err := cat.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	specsBytes, err := cat.SpecsJSON()
	if err != nil {
		t.Fatal(err)
	}
	sys := turn.SystemPrompt()
	cfgHash := turn.ConfigHashOf(sys, catBytes, string(model.WireNative), "fp-test")
	turnsBefore, err := st.ListTurns(ctx, convID)
	if err != nil {
		t.Fatal(err)
	}
	prior, err := turn.Priors(turnsBefore, nil, func(id string) ([]store.TurnStep, error) {
		return st.ListTurnSteps(ctx, id)
	})
	if err != nil {
		t.Fatal(err)
	}
	now := int64(1000 + len(turnsBefore)*100)
	userMsg, assistantMsg, err := st.StartTurn(ctx, store.TurnStart{
		ConversationID: convID,
		User:           store.Message{Role: store.RoleUser, TurnID: turnID, Text: userText, Status: store.StatusComplete, CreatedAtMs: now, UpdatedAtMs: now},
		Assistant:      store.Message{Role: store.RoleAssistant, TurnID: turnID, Status: store.StatusStreaming, CreatedAtMs: now, UpdatedAtMs: now},
		Turn: &store.NewTurn{
			ConfigHash:       cfgHash,
			ScreenedUserText: userText,
			Diagnostics: &store.NewTurnDiagnostics{
				Turn: store.TurnDiagnostics{
					TriggerKind: "user", PrivacyMode: "hosted_strict", ProfileName: "hosted_native",
					BuildRevision: "test", Stream: false, MaxModelSteps: 8, MaxToolCalls: 12, MaxCallsPerStep: 4,
				},
				Snapshot: store.ConfigSnapshot{
					SystemPrompt: sys, CatalogJSON: string(catBytes), SpecsJSON: string(specsBytes),
					Wire: string(model.WireNative), DestinationFingerprint: "fp-test", ModelID: "test-model",
				},
			},
		},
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
	fin := eng.Run(ctx, turn.Turn{
		ID:                 turnID,
		ConversationID:     convID,
		AssistantMessageID: assistantMsg.ID,
		ModelID:            "test-model",
		Catalog:            cat,
		Prior:              prior,
		UserText:           userText,
		TurnSeq:            userMsg.Seq,
		ContextWindow:      window,
		Compaction:         comp,
		ConvPrivate:        convPrivate,
		ConvUntrusted:      convUntrusted,
		Step:               script.step,
		ScreenReply:        func(_ context.Context, s string) (string, error) { return s, nil },
		Classify:           func(error) (string, string) { return "provider_error", "error" },
	})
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

// Replay reproduces compacted turns byte-for-byte: near-window compaction mid-turn, carried
// compaction on the next turn, context-length refusal retries, and policy traces with sticky
// flags and extracted URL fields.
func TestReplayMatchesCompactedTurnsAndStickyPolicy(t *testing.T) {
	ctx := context.Background()
	st, dbPath := openReplayDB(t)
	now := time.Unix(1700000000, 0)
	tick := func() time.Time { now = now.Add(5 * time.Millisecond); return now }
	eng := turn.NewEngine(st, tick)

	if err := st.CreateConversation(ctx, store.Conversation{ID: "conv-comp", Name: "comp", DestinationFingerprint: "fp-test", DestinationLabel: "test", CreatedAtMs: 1, UpdatedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	readPage := replayTestTool{
		name:   "read_page",
		spec:   turn.Spec{Ingests: true},
		params: json.RawMessage(`{"type":"object","properties":{"page":{"type":"string"},"offset":{"type":"integer"}},"required":["page"],"additionalProperties":false}`),
		data:   json.RawMessage(`{"page":"[PAGE_1]","offset":0,"next_offset":14,"text":"` + strings.Repeat("Long page text. ", 30) + `"}`),
	}
	fetchURL := replayTestTool{
		name:   "fetch_url",
		spec:   turn.Spec{Ingests: true, Egress: turn.EgressURL},
		params: json.RawMessage(`{"type":"object","properties":{"url":{"type":"string"}},"required":["url"],"additionalProperties":false}`),
		data:   json.RawMessage(`{"page":"[PAGE_2]","text":"short"}`),
		extract: func(_ context.Context, raw json.RawMessage) ([]turn.Field, error) {
			var args struct{ URL string }
			_ = json.Unmarshal(raw, &args)
			if args.URL == "[URL_1]" {
				return []turn.Field{{Name: "url", Role: turn.RoleURL, Origin: turn.OriginUser, Authority: turn.AuthUser, InRequest: true}}, nil
			}
			return []turn.Field{{Name: "url", Role: turn.RoleURL, Origin: turn.OriginPage, Authority: turn.AuthUntrusted}}, nil
		},
	}
	cat := turn.Catalog{readPage, fetchURL}

	// Turns 1..3: build prior history.
	for i := 1; i <= 3; i++ {
		runRecordedTurn(t, st, eng, "conv-comp", "t"+string(rune('0'+i)), "hello", cat, turn.CompactionState{}, 1000, false, false, &replayScript{
			steps: []func(model.Request) (model.Outcome, error){
				func(model.Request) (model.Outcome, error) { return model.Outcome{Text: "reply"}, nil },
			},
		})
	}

	// Turn 4: triggers near-window compaction (>=85% of 1000 tokens) between step 1 and step 2.
	fin4 := runRecordedTurn(t, st, eng, "conv-comp", "t4", "read it", cat, turn.CompactionState{}, 1000, false, false, &replayScript{
		steps: []func(model.Request) (model.Outcome, error){
			func(model.Request) (model.Outcome, error) {
				return model.Outcome{
					Calls: []model.Call{{Name: "read_page", Args: json.RawMessage(`{"page":"[PAGE_1]"}`)}},
					Usage: model.Usage{PromptTokens: 900, OutputTokens: 10},
				}, nil
			},
			func(model.Request) (model.Outcome, error) {
				return model.Outcome{
					Calls: []model.Call{{Name: "read_page", Args: json.RawMessage(`{"page":"[PAGE_1]","offset":14}`)}},
					Usage: model.Usage{PromptTokens: 600, OutputTokens: 10},
				}, nil
			},
			func(model.Request) (model.Outcome, error) {
				return model.Outcome{Text: "Done reading.", Usage: model.Usage{PromptTokens: 650, OutputTokens: 8}}, nil
			},
		},
	})
	if fin4.Compaction.IsZero() {
		t.Fatalf("turn 4 did not compact: %+v", fin4)
	}

	// Turn 5: starts from turn 4's carried compaction, hits a context-length refusal retry,
	// and exercises sticky-flag Trifecta policy with extracted URL fields.
	fin5 := runRecordedTurn(t, st, eng, "conv-comp", "t5", "check [URL_1]", cat, fin4.Compaction, 1000, true, true, &replayScript{
		steps: []func(model.Request) (model.Outcome, error){
			func(model.Request) (model.Outcome, error) {
				return model.Outcome{Calls: []model.Call{{Name: "fetch_url", Args: json.RawMessage(`{"url":"[EXT_URL_1]"}`)}}}, nil
			},
			func(model.Request) (model.Outcome, error) {
				return model.Outcome{}, &model.ContextLengthError{Window: 1000, PromptTokens: 1100, Err: errors.New("too long")}
			},
			func(model.Request) (model.Outcome, error) {
				return model.Outcome{Calls: []model.Call{{Name: "fetch_url", Args: json.RawMessage(`{"url":"[URL_1]"}`)}}}, nil
			},
			func(model.Request) (model.Outcome, error) {
				return model.Outcome{Text: "Fetched user link only."}, nil
			},
		},
	})
	if fin5.State != store.TurnAnswered {
		t.Fatalf("turn 5 = %+v", fin5)
	}

	r, err := ostore.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	rep, err := Conversation(ctx, r, "conv-comp")
	if err != nil {
		t.Fatal(err)
	}
	if rep.Summary.Differ != 0 || rep.Summary.Passed != 5 {
		t.Fatalf("replay summary = %+v; turns = %+v", rep.Summary, rep.Turns)
	}
	for _, tr := range rep.Turns {
		if tr.Result != ResultPass || len(tr.Differences) != 0 {
			t.Fatalf("turn %s replay = %+v", tr.TurnID, tr)
		}
	}
}

// Replay reproduces a turn that starts with unknown window (0), discovers window=1000 via a
// mid-turn ContextLengthError refusal, and later triggers near-window compaction (>=85% of
// 1000) in the same turn.
func TestReplayMatchesMidTurnDiscoveredWindowCompaction(t *testing.T) {
	ctx := context.Background()
	st, dbPath := openReplayDB(t)
	now := time.Unix(1700001000, 0)
	tick := func() time.Time { now = now.Add(5 * time.Millisecond); return now }
	eng := turn.NewEngine(st, tick)

	if err := st.CreateConversation(ctx, store.Conversation{ID: "conv-win", Name: "win", DestinationFingerprint: "fp-test", DestinationLabel: "test", CreatedAtMs: 1, UpdatedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	readPage := replayTestTool{
		name:   "read_page",
		spec:   turn.Spec{Ingests: true},
		params: json.RawMessage(`{"type":"object","properties":{"page":{"type":"string"},"offset":{"type":"integer"}},"required":["page"],"additionalProperties":false}`),
		data:   json.RawMessage(`{"page":"[PAGE_1]","offset":0,"next_offset":14,"text":"` + strings.Repeat("Long page text. ", 30) + `"}`),
	}
	cat := turn.Catalog{readPage}
	for i := 1; i <= 3; i++ {
		runRecordedTurn(t, st, eng, "conv-win", "w"+string(rune('0'+i)), "hello", cat, turn.CompactionState{}, 0, false, false, &replayScript{
			steps: []func(model.Request) (model.Outcome, error){
				func(model.Request) (model.Outcome, error) { return model.Outcome{Text: "reply"}, nil },
			},
		})
	}
	// Turn 4 starts with window=0: step 1 succeeds (PromptTokens=900, ignored because window==0),
	// step 2 hits ContextLengthError{Window:1000} (discovers window=1000 and retries compacted),
	// step 3 succeeds with PromptTokens=900 (>=85% of newly discovered 1000 -> triggers near-window
	// compaction before step 4!), step 4 replies.
	fin := runRecordedTurn(t, st, eng, "conv-win", "w4", "read pages", cat, turn.CompactionState{}, 0, false, false, &replayScript{
		steps: []func(model.Request) (model.Outcome, error){
			func(model.Request) (model.Outcome, error) {
				return model.Outcome{
					Calls: []model.Call{{Name: "read_page", Args: json.RawMessage(`{"page":"[PAGE_1]","offset":0}`)}},
					Usage: model.Usage{PromptTokens: 900, OutputTokens: 10},
				}, nil
			},
			func(model.Request) (model.Outcome, error) {
				return model.Outcome{}, &model.ContextLengthError{Window: 1000, PromptTokens: 1100, Err: errors.New("too long")}
			},
			func(model.Request) (model.Outcome, error) {
				return model.Outcome{
					Calls: []model.Call{{Name: "read_page", Args: json.RawMessage(`{"page":"[PAGE_1]","offset":14}`)}},
					Usage: model.Usage{PromptTokens: 900, OutputTokens: 10},
				}, nil
			},
			func(model.Request) (model.Outcome, error) {
				return model.Outcome{
					Calls: []model.Call{{Name: "read_page", Args: json.RawMessage(`{"page":"[PAGE_1]","offset":28}`)}},
					Usage: model.Usage{PromptTokens: 600, OutputTokens: 10},
				}, nil
			},
			func(model.Request) (model.Outcome, error) {
				return model.Outcome{Text: "Finished.", Usage: model.Usage{PromptTokens: 650, OutputTokens: 8}}, nil
			},
		},
	})
	if fin.State != store.TurnAnswered || fin.ContextWindow != 1000 {
		t.Fatalf("turn w4 = %+v", fin)
	}
	r, err := ostore.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	rep, err := OneTurn(ctx, r, "w4")
	if err != nil {
		t.Fatal(err)
	}
	if rep.Summary.Differ != 0 || rep.Summary.Passed != 1 {
		t.Fatalf("replay w4 = %+v", rep)
	}
}

// Replay reproduces Decide answers for recipient grounding conflicts (recipient_not_in_request)
// with zero policy differences.
func TestReplayRecipientConflictPolicy(t *testing.T) {
	ctx := context.Background()
	st, dbPath := openReplayDB(t)
	now := time.Unix(1700002000, 0)
	tick := func() time.Time { now = now.Add(5 * time.Millisecond); return now }
	eng := turn.NewEngine(st, tick)

	draftTool := replayTestTool{
		name:   "draft_transfer",
		spec:   turn.Spec{Reads: turn.ReadsPrivate, Egress: turn.EgressResolved, Effect: turn.EffectDraft},
		params: json.RawMessage(`{"type":"object","properties":{"to":{"type":"string"}},"required":["to"],"additionalProperties":false}`),
		data:   json.RawMessage(`{"draft":"D1"}`),
		extract: func(_ context.Context, raw json.RawMessage) ([]turn.Field, error) {
			var args struct{ To string }
			_ = json.Unmarshal(raw, &args)
			return []turn.Field{{
				Name: "to", Role: turn.RoleRecipient, Origin: turn.OriginSaved, Authority: turn.AuthUser,
				InRequest: args.To == "[CONTACT_2]", RequestHasKind: true,
			}}, nil
		},
	}
	cat := turn.Catalog{draftTool}
	catBytes, _ := cat.Bytes()
	specsBytes, _ := cat.SpecsJSON()
	sys := turn.SystemPrompt()

	const convID, turnID = "conv-s2b-rc", "t-recip"
	const text = "Send 5 USDC to [CONTACT_2]."
	if err := st.CreateConversation(ctx, store.Conversation{
		ID: convID, Name: convID, DestinationFingerprint: "fp-test", DestinationLabel: "test", CreatedAtMs: 1, UpdatedAtMs: 1,
	}); err != nil {
		t.Fatal(err)
	}
	userMsg, assistantMsg, err := st.StartTurn(ctx, store.TurnStart{
		ConversationID: convID,
		User:           store.Message{Role: store.RoleUser, TurnID: turnID, RequestID: "req-" + turnID, Text: text, Status: store.StatusComplete, CreatedAtMs: 1, UpdatedAtMs: 1},
		Assistant:      store.Message{Role: store.RoleAssistant, TurnID: turnID, Status: store.StatusStreaming, CreatedAtMs: 1, UpdatedAtMs: 1},
		Turn: &store.NewTurn{
			ConfigHash:       turn.ConfigHashOf(sys, catBytes, string(model.WireNative), "fp-test"),
			ScreenedUserText: text,
			Diagnostics: &store.NewTurnDiagnostics{
				Turn: store.TurnDiagnostics{
					TriggerKind: "user", PrivacyMode: "hosted_strict", ProfileName: "hosted_native",
					BuildRevision: "test", Stream: false, MaxModelSteps: 8, MaxToolCalls: 12, MaxCallsPerStep: 4,
				},
				Snapshot: store.ConfigSnapshot{
					SystemPrompt: sys, CatalogJSON: string(catBytes), SpecsJSON: string(specsBytes),
					Wire: string(model.WireNative), DestinationFingerprint: "fp-test", ModelID: "test-model",
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	script := &replayScript{steps: []func(model.Request) (model.Outcome, error){
		func(model.Request) (model.Outcome, error) {
			return model.Outcome{Calls: []model.Call{{Name: "draft_transfer", Args: json.RawMessage(`{"to":"[CONTACT_1]"}`)}}}, nil
		},
		func(model.Request) (model.Outcome, error) { return model.Outcome{Text: "Done."}, nil },
	}}
	fin := eng.Run(ctx, turn.Turn{
		ID: turnID, ConversationID: convID, AssistantMessageID: assistantMsg.ID,
		ModelID: "test-model", Catalog: cat, UserText: text, TurnSeq: userMsg.Seq,
		Step:        script.step,
		ScreenReply: func(_ context.Context, s string) (string, error) { return s, nil },
		Classify:    func(error) (string, string) { return "provider_error", "error" },
	})
	if fin.State != store.TurnAnswered {
		t.Fatalf("turn %s = %+v", turnID, fin)
	}

	r, err := ostore.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	rep, err := OneTurn(ctx, r, turnID)
	if err != nil {
		t.Fatalf("OneTurn(%s): %v", turnID, err)
	}
	if rep.Summary.Differ != 0 || rep.Summary.Passed != 1 || rep.Turns[0].Checks.Policy != 1 {
		t.Fatalf("replay %s = %+v", turnID, rep)
	}
}
