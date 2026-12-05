package fork

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"accesslayer/internal/model"
	ostore "accesslayer/internal/observe/store"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

type publicTestTool struct {
	name   string
	spec   turn.Spec
	params json.RawMessage
	exec   func(context.Context, model.Call) (turn.Result, error)
}

func (t publicTestTool) Name() string            { return t.name }
func (t publicTestTool) Description() string     { return t.name }
func (t publicTestTool) Params() json.RawMessage { return t.params }
func (t publicTestTool) Spec() turn.Spec         { return t.spec }
func (t publicTestTool) Exec(ctx context.Context, c model.Call) (turn.Result, error) {
	return t.exec(ctx, c)
}

// Forking a turn whose source ran a private read before a MarkPublicRead call preserves
// PublicRead via PolicyTrace.PublicRead, so a forked branch calling the public read first
// keeps PrivateRead and ConvPrivate false and allows a follow-up web_search.
func TestForkPreservesPublicReadAfterPriorPrivateRead(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	now := time.Unix(1700000000, 0)
	tick := func() time.Time { now = now.Add(5 * time.Millisecond); return now }
	convID := "conv_fork_pub"
	if err := st.CreateConversation(ctx, store.Conversation{
		ID: convID, Name: "fork pub", DestinationFingerprint: "fp-fork-pub", DestinationLabel: "test", CreatedAtMs: now.UnixMilli(), UpdatedAtMs: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkConversationFlags(ctx, convID, false, true); err != nil {
		t.Fatal(err)
	}
	readParams := json.RawMessage(`{"type":"object","properties":{"kind":{"type":"string"}},"required":["kind"],"additionalProperties":false}`)
	searchParams := json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`)
	cat := turn.Catalog{
		publicTestTool{
			name:   "market_read",
			spec:   turn.Spec{Reads: turn.ReadsPrivate, Egress: turn.EgressResolved},
			params: readParams,
			exec: func(ctx context.Context, call model.Call) (turn.Result, error) {
				var args struct{ Kind string }
				_ = json.Unmarshal(call.Args, &args)
				if args.Kind == "public" {
					turn.MarkPublicRead(ctx)
				}
				return turn.OK(json.RawMessage(`{"kind":"` + args.Kind + `"}`)), nil
			},
		},
		publicTestTool{
			name:   "web_search",
			spec:   turn.Spec{Ingests: true, Egress: turn.EgressFreeText},
			params: searchParams,
			exec: func(context.Context, model.Call) (turn.Result, error) {
				return turn.OK(json.RawMessage(`{"hits":1}`)), nil
			},
		},
	}
	catBytes, err := cat.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	specsBytes, err := cat.SpecsJSON()
	if err != nil {
		t.Fatal(err)
	}
	sys := turn.SystemPrompt()
	cfgHash := turn.ConfigHashOf(sys, catBytes, string(model.WireNative), "fp-fork-pub")
	turnID := "turn_src_pub"
	userMsg, assistantMsg, err := st.StartTurn(ctx, store.TurnStart{
		ConversationID: convID,
		User:           store.Message{Role: store.RoleUser, TurnID: turnID, Text: "Check pools.", Status: store.StatusComplete, CreatedAtMs: now.UnixMilli(), UpdatedAtMs: now.UnixMilli()},
		Assistant:      store.Message{Role: store.RoleAssistant, TurnID: turnID, Status: store.StatusStreaming, CreatedAtMs: now.UnixMilli(), UpdatedAtMs: now.UnixMilli()},
		Turn: &store.NewTurn{
			ConfigHash:       cfgHash,
			ScreenedUserText: "Check pools.",
			Diagnostics: &store.NewTurnDiagnostics{
				Turn: store.TurnDiagnostics{
					TriggerKind: "user", PrivacyMode: "local_standard", ProfileName: "local",
					BuildRevision: "test", Stream: false, MaxModelSteps: 8, MaxToolCalls: 12, MaxCallsPerStep: 4,
				},
				Snapshot: store.ConfigSnapshot{
					SystemPrompt: sys, CatalogJSON: string(catBytes), SpecsJSON: string(specsBytes),
					Wire: string(model.WireNative), DestinationFingerprint: "fp-fork-pub", ModelID: "test-model",
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Source turn calls private read first, then public read (so before.PrivateRead=true on
	// the public read step, exercising PolicyTrace.PublicRead).
	srcStep := 0
	fin := turn.NewEngine(st, tick).Run(ctx, turn.Turn{
		ID: turnID, ConversationID: convID, AssistantMessageID: assistantMsg.ID,
		TurnSeq: userMsg.Seq, UserText: "Check pools.",
		SystemPrompt: sys, Catalog: cat, ModelID: "test-model",
		ConvUntrusted: true,
		Step: func(_ context.Context, _ model.Request, _ func(string)) (model.Outcome, error) {
			srcStep++
			switch srcStep {
			case 1:
				return model.Outcome{Calls: []model.Call{{ID: "c1", Name: "market_read", Args: json.RawMessage(`{"kind":"private"}`)}}}, nil
			case 2:
				return model.Outcome{Calls: []model.Call{{ID: "c2", Name: "market_read", Args: json.RawMessage(`{"kind":"public"}`)}}}, nil
			default:
				return model.Outcome{Text: "Done."}, nil
			}
		},
		ScreenReply: func(_ context.Context, s string) (string, error) { return s, nil },
		Classify:    func(error) (string, string) { return "provider_error", "error" },
	})
	if fin.State != store.TurnAnswered {
		t.Fatalf("source turn = %+v", fin)
	}

	// Fork from step 1: the forked model skips the private read, calls market_read(public),
	// then calls web_search (which must be ALLOWED rather than denied with trifecta_egress).
	forkCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		forkCalls++
		w.Header().Set("Content-Type", "application/json")
		var resp string
		switch forkCalls {
		case 1:
			resp = `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"f1","type":"function","function":{"name":"market_read","arguments":"{\"kind\":\"public\"}"}}]}}]}`
		case 2:
			resp = `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"f2","type":"function","function":{"name":"web_search","arguments":"{\"query\":\"uniswap pools\"}"}}]}}]}`
		default:
			resp = `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"Found pools."}}]}`
		}
		_, _ = w.Write([]byte(resp))
	}))
	defer srv.Close()

	reader, err := ostore.Open(ctx, st.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	res, err := Run(ctx, reader, Options{
		TurnID:   turnID,
		FromStep: 1,
		Endpoint: srv.URL + "/v1",
		Mocks: map[string]turn.Result{
			callKey("web_search", []byte(`{"query":"uniswap pools"}`)): turn.OK(json.RawMessage(`{"hits":1}`)),
		},
	})
	if err != nil {
		t.Fatalf("fork.Run: %v", err)
	}
	var pubFound, searchOK bool
	for _, s := range res.Trace.Steps {
		if s.ToolStep == nil || s.ToolStep.Policy == nil {
			continue
		}
		if s.ToolStep.Tool == "market_read" && s.ToolStep.Policy.PublicRead && !s.ToolStep.Policy.FlagsAfter.PrivateRead && !s.ToolStep.Policy.FlagsAfter.ConvPrivate {
			pubFound = true
		}
		if s.ToolStep.Tool == "web_search" && s.Outcome == "ok" {
			searchOK = true
		}
	}
	if !pubFound || !searchOK {
		t.Fatalf("fork did not preserve PublicRead (pubFound=%t, searchOK=%t): %+v", pubFound, searchOK, res.Trace.Steps)
	}
}

// When the source turn's first tool call stops before GatePolicy (for example at GateSchema
// with tr.Policy == nil), fork must keep scanning to the first step with tr.Policy != nil
// so starting sticky flags (ConvPrivate, ConvUntrusted) are recovered and enforced during replay.
func TestForkRecoversStickyFlagsAfterPrePolicyToolFailure(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Unix(1700001000, 0)
	tick := func() time.Time { now = now.Add(5 * time.Millisecond); return now }

	const convID, turnID = "conv-fork-sticky", "turn-fork-sticky"
	if err := st.CreateConversation(ctx, store.Conversation{
		ID: convID, Name: "fork-sticky", DestinationFingerprint: "fp-fork-sticky", DestinationLabel: "test",
		CreatedAtMs: 1, UpdatedAtMs: 1,
	}); err != nil {
		t.Fatal(err)
	}
	searchTool := publicTestTool{
		name:   "web_search",
		spec:   turn.Spec{Ingests: true, Egress: turn.EgressFreeText, Spends: turn.SpendX402Budget},
		params: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`),
		exec: func(context.Context, model.Call) (turn.Result, error) {
			return turn.OK(json.RawMessage(`{"results":[]}`)), nil
		},
	}
	cat := turn.Catalog{searchTool}
	catBytes, _ := cat.Bytes()
	specsBytes, _ := cat.SpecsJSON()
	sys := "System prompt."
	userMsg, assistantMsg, err := st.StartTurn(ctx, store.TurnStart{
		ConversationID: convID,
		User:           store.Message{Role: store.RoleUser, TurnID: turnID, RequestID: "r1", Text: "Search gas prices", Status: store.StatusComplete, CreatedAtMs: 1, UpdatedAtMs: 1},
		Assistant:      store.Message{Role: store.RoleAssistant, TurnID: turnID, Status: store.StatusStreaming, CreatedAtMs: 1, UpdatedAtMs: 1},
		Turn: &store.NewTurn{
			ConfigHash:       turn.ConfigHashOf(sys, catBytes, string(model.WireNative), "fp-fork-sticky"),
			ScreenedUserText: "Search gas prices",
			Diagnostics: &store.NewTurnDiagnostics{
				Turn: store.TurnDiagnostics{
					TriggerKind: "user", PrivacyMode: "hosted_strict", ProfileName: "hosted_native",
					BuildRevision: "test", Stream: false, MaxModelSteps: 8, MaxToolCalls: 12, MaxCallsPerStep: 4,
				},
				Snapshot: store.ConfigSnapshot{
					SystemPrompt: sys, CatalogJSON: string(catBytes), SpecsJSON: string(specsBytes),
					Wire: string(model.WireNative), DestinationFingerprint: "fp-fork-sticky", ModelID: "test-model",
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Step 1 fails at GateSchema (missing required "query" -> tr.Policy == nil).
	// Step 2 reaches GatePolicy and is denied with CodeTrifectaEgress (ConvPrivate && ConvUntrusted).
	srcStep := 0
	fin := turn.NewEngine(st, tick).Run(ctx, turn.Turn{
		ID: turnID, ConversationID: convID, AssistantMessageID: assistantMsg.ID,
		TurnSeq: userMsg.Seq, UserText: "Search gas prices",
		SystemPrompt: sys, Catalog: cat, ModelID: "test-model",
		ConvPrivate: true, ConvUntrusted: true,
		Step: func(_ context.Context, _ model.Request, _ func(string)) (model.Outcome, error) {
			srcStep++
			switch srcStep {
			case 1:
				return model.Outcome{Calls: []model.Call{{ID: "c1", Name: "web_search", Args: json.RawMessage(`{}`)}}}, nil
			case 2:
				return model.Outcome{Calls: []model.Call{{ID: "c2", Name: "web_search", Args: json.RawMessage(`{"query":"sepolia gas"}`)}}}, nil
			default:
				return model.Outcome{Text: "Cannot search under trifecta."}, nil
			}
		},
		ScreenReply: func(_ context.Context, s string) (string, error) { return s, nil },
		Classify:    func(error) (string, string) { return "provider_error", "error" },
	})
	if fin.State != store.TurnAnswered {
		t.Fatalf("source turn = %+v", fin)
	}

	// Fork from step 1: the forked model tries a schema-valid web_search directly and
	// MUST still be denied with CodeTrifectaEgress.
	forkCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		forkCalls++
		w.Header().Set("Content-Type", "application/json")
		var resp string
		switch forkCalls {
		case 1:
			resp = `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"f1","type":"function","function":{"name":"web_search","arguments":"{\"query\":\"sepolia gas\"}"}}]}}]}`
		default:
			resp = `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"Search blocked under trifecta."}}]}`
		}
		_, _ = w.Write([]byte(resp))
	}))
	defer srv.Close()

	reader, err := ostore.Open(ctx, st.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	res, err := Run(ctx, reader, Options{
		TurnID:   turnID,
		FromStep: 1,
		Endpoint: srv.URL + "/v1",
		Mocks: map[string]turn.Result{
			callKey("web_search", []byte(`{"query":"sepolia gas"}`)): turn.OK(json.RawMessage(`{"results":[]}`)),
		},
	})
	if err != nil {
		t.Fatalf("fork.Run: %v", err)
	}
	deniedTrifecta := false
	for _, s := range res.Trace.Steps {
		if s.ToolStep != nil && s.ToolStep.Tool == "web_search" &&
			s.Outcome == "denied" && s.Code == turn.CodeTrifectaEgress &&
			s.ToolStep.Policy != nil && s.ToolStep.Policy.Policy != nil &&
			s.ToolStep.Policy.Policy.FlagsBefore.ConvPrivate && s.ToolStep.Policy.Policy.FlagsBefore.ConvUntrusted {
			deniedTrifecta = true
		}
	}
	if !deniedTrifecta {
		t.Fatalf("fork failed to preserve ConvPrivate/ConvUntrusted after pre-policy failure: %+v", res.Trace.Steps)
	}
}
