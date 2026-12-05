package turn

import (
	"context"
	"encoding/json"
	"testing"

	"accesslayer/internal/model"
	"accesslayer/internal/store"
)

var testTemplates = []PlanTemplate{{
	Name:        "pay",
	Description: "Pay a handle an amount.",
	Slots: []TemplateSlot{
		{Name: "to", Desc: "handle", Pattern: `\[ADDR_[1-9][0-9]*\]`},
		{Name: "amount", Desc: "amount", Pattern: `[0-9]+(?:\.[0-9]+)?`},
	},
	Program: "propose_transfer(to=to, amount=amount)\nprint(\"Drafted from the template.\")",
}, {
	Name:        "check",
	Description: "Check the wallet.",
	Slots:       []TemplateSlot{{Name: "who", Desc: "account", Pattern: `\[MY_WALLET\]`}},
	Program:     "w = wallet_overview()\nprint(\"Checked.\")",
}}

func chooseStep(args string) scriptStep {
	return scriptStep{out: model.Outcome{Calls: []model.Call{{Name: "choose", Args: json.RawMessage(args)}}}}
}

func runTemplated(t *testing.T, choose scriptStep, plannerSteps ...scriptStep) (Final, *scripted, *scripted, *fakeTool) {
	t.Helper()
	f := newTurnFixture(t)
	propose := proposeTool()
	planner := newScripted(plannerSteps...)
	reader := newScripted(choose)
	tr := f.start(t, "conv-a", planner, newRecordingSink())
	tr.UserText = "Send [ADDR_1] 0.1 ETH"
	tr.Catalog = Catalog{readTool(), propose}
	opts := plannedFor(&confirmLog{answer: false})
	opts.Templates = testTemplates
	opts.PromptStaysLocal, opts.PlannerLocal = true, true
	opts.Reader = &PlannedModel{ModelID: "small", Step: reader.step, LocalModel: "127.0.0.1:8081", Local: true}
	final := NewEngine(f.st, f.clock.Now).RunPlanned(context.Background(), tr, opts)
	return final, planner, reader, propose
}

// A message that fits a template runs the reviewed program; the planner is never asked.
func TestPlannedTemplateRunsWithoutThePlanner(t *testing.T) {
	final, planner, reader, propose := runTemplated(t, chooseStep(`{"template":"pay","to":"[ADDR_1]","amount":"0.1"}`))
	if final.State != store.TurnProposed || propose.runs() != 1 || len(planner.requests()) != 0 || len(reader.requests()) != 1 {
		t.Fatalf("final %+v, propose %d, planner %d, reader %d", final, propose.runs(), len(planner.requests()), len(reader.requests()))
	}
	var args map[string]string
	if err := json.Unmarshal(propose.execs[0], &args); err != nil || args["to"] != "[ADDR_1]" || args["amount"] != "0.1" {
		t.Fatalf("args %s", propose.execs[0])
	}
	req := reader.requests()[0]
	if req.ModelID != "small" || len(req.Catalog) != 1 || req.Catalog[0].Name != "choose" || req.History[0].Text != "Send [ADDR_1] 0.1 ETH" {
		t.Fatalf("choose request %+v", req)
	}
}

// A slot the message does not hold, a slot of another template, or "none" falls back to
// the planner; the template program does not run.
func TestPlannedTemplateFallsBackToThePlanner(t *testing.T) {
	for name, choice := range map[string]string{
		"invented recipient": `{"template":"pay","to":"[ADDR_9]","amount":"0.1"}`,
		"changed amount":     `{"template":"pay","to":"[ADDR_1]","amount":"1"}`,
		"missing slot":       `{"template":"pay","to":"[ADDR_1]"}`,
		"foreign slot":       `{"template":"pay","to":"[ADDR_1]","amount":"0.1","who":"[MY_WALLET]"}`,
		"none":               `{"template":"none"}`,
	} {
		final, planner, _, propose := runTemplated(t, chooseStep(choice), planStep(`print("planned")`))
		if final.State != store.TurnAnswered || final.Text != "planned" || propose.runs() != 0 || len(planner.requests()) != 1 {
			t.Fatalf("%s: final %+v, propose %d, planner %d", name, final, propose.runs(), len(planner.requests()))
		}
	}
}

func TestPlannedTemplatesMustAgree(t *testing.T) {
	f := newTurnFixture(t)
	planner := newScripted()
	tr := f.start(t, "conv-a", planner, newRecordingSink())
	tr.Catalog = Catalog{readTool()}
	opts := plannedFor(nil)
	opts.Templates = []PlanTemplate{
		{Name: "a", Slots: []TemplateSlot{{Name: "x", Pattern: `[0-9]+`}}, Program: "pass"},
		{Name: "b", Slots: []TemplateSlot{{Name: "x", Pattern: `[a-z]+`}}, Program: "pass"},
	}
	final := NewEngine(f.st, f.clock.Now).RunPlanned(context.Background(), tr, opts)
	if final.State != store.TurnFailed || final.Code != CodeTemplateConfig || len(planner.requests()) != 0 {
		t.Fatalf("final %+v", final)
	}
}

func TestSlotValueInMessage(t *testing.T) {
	for _, tc := range []struct {
		msg, v string
		fold   bool
		want   bool
	}{
		{"Send [ADDR_1] 0.1 ETH.", "ETH", false, true},
		{"Send [ADDR_1] 0.1 ETH.", "0.1", false, true},
		{"Send 10.15 ETH", "0.1", false, false},
		{"Send 0.15 ETH", "0.1", false, false},
		{"send 2 eth", "ETH", true, true},
		{"send 2 eth", "ETH", false, false},
		{"pay [ADDR_12]", "[ADDR_1]", false, false},
		{"pay ETH2", "ETH", false, false},
	} {
		if got := inMessage(tc.msg, tc.v, tc.fold); got != tc.want {
			t.Errorf("inMessage(%q, %q) = %v", tc.msg, tc.v, got)
		}
	}
}
