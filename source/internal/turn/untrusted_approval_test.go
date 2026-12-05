package turn

import (
	"context"
	"encoding/json"
	"testing"

	"accesslayer/internal/model"
	"accesslayer/internal/store"
)

// untrustedReadTool reads private data and declares no page text, as a watcher read does.
// Its result holds a token symbol that no pinned list verifies, so it marks untrusted data.
type untrustedReadTool struct{}

func (untrustedReadTool) Name() string        { return "watch_read" }
func (untrustedReadTool) Description() string { return "read" }
func (untrustedReadTool) Params() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)
}
func (untrustedReadTool) Spec() Spec { return Spec{Reads: ReadsPrivate, Egress: EgressResolved} }
func (untrustedReadTool) Exec(ctx context.Context, _ model.Call) (Result, error) {
	MarkUntrustedData(ctx)
	return OK(json.RawMessage(`{"token":"TOKEN","unverified_token":true}`)), nil
}

// confirmingWriteTool records whether it ran under an Ask and the warning it would show.
type confirmingWriteTool struct {
	name     string
	confirms bool
	ran      int
	asked    bool
	warning  string
}

func (w *confirmingWriteTool) Name() string        { return w.name }
func (w *confirmingWriteTool) Description() string { return "write" }
func (w *confirmingWriteTool) Params() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)
}
func (w *confirmingWriteTool) Spec() Spec {
	return Spec{Effect: EffectLocalWrite, Confirms: w.confirms}
}
func (w *confirmingWriteTool) Exec(ctx context.Context, _ model.Call) (Result, error) {
	w.ran++
	w.warning, w.asked = UntrustedApproval(ctx)
	return OK(json.RawMessage(`{"saved":true}`)), nil
}

// Data a tool marks untrusted taints the turn and the conversation whatever the tool's Spec
// says. After it, a tool that confirms with the user runs under Ask and sees the warning for
// its dialog; a tool that does not confirm is refused.
func TestEngineUntrustedDataAsksAConfirmingWrite(t *testing.T) {
	f := newTurnFixture(t)
	confirming := &confirmingWriteTool{name: "save_pref", confirms: true}
	plain := &confirmingWriteTool{name: "save_plain"}
	p := newScripted(
		toolDecision("watch_read", `{}`),
		toolDecision("save_plain", `{}`),
		toolDecision("save_pref", `{}`),
		scriptStep{out: model.Outcome{Text: "Saved after your approval."}},
	)
	tr := f.start(t, "conv-a", p, nil)
	tr.Catalog = Catalog{untrustedReadTool{}, plain, confirming}
	final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
	if final.State != store.TurnAnswered || !final.ConvUntrusted || !final.ConvPrivate {
		t.Fatalf("final = %+v", final)
	}
	reqs := p.requests()
	if denied := lastResult(t, reqs[2]); denied.Status != StatusDenied || denied.Code != CodePageTextInTurn || plain.ran != 0 {
		t.Fatalf("plain write = %+v, runs %d", denied, plain.ran)
	}
	if ok := lastResult(t, reqs[3]); ok.Status != StatusOK || confirming.ran != 1 || !confirming.asked || confirming.warning == "" {
		t.Fatalf("confirming write = %+v, runs %d, asked %v", ok, confirming.ran, confirming.asked)
	}
	diags, err := f.st.ListStepDiagnostics(context.Background(), tr.ID)
	if err != nil {
		t.Fatal(err)
	}
	var asked bool
	for _, d := range diags {
		if d.PolicyTraceJSON == "" {
			continue
		}
		checkClosedTrace(t, d.PolicyTraceJSON)
		tr := decodeTrace(t, d.PolicyTraceJSON)
		if tr.Policy != nil && tr.Policy.Answer == "ask" && tr.Policy.Code == CodePageTextInTurn && tr.Ran && tr.Spec != nil && tr.Spec.Confirms {
			asked = true
		}
	}
	if !asked {
		t.Fatal("no trace records the asked call")
	}
}

// In a clean conversation the confirming tool runs under Allow, with no warning.
func TestEngineConfirmingWriteInACleanChatHasNoWarning(t *testing.T) {
	f := newTurnFixture(t)
	confirming := &confirmingWriteTool{name: "save_pref", confirms: true}
	p := newScripted(toolDecision("save_pref", `{}`), scriptStep{out: model.Outcome{Text: "Saved."}})
	tr := f.start(t, "conv-a", p, nil)
	tr.Catalog = Catalog{confirming}
	final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
	if final.State != store.TurnAnswered || final.ConvUntrusted || confirming.ran != 1 || confirming.asked {
		t.Fatalf("final = %+v, runs %d, asked %v", final, confirming.ran, confirming.asked)
	}
}
