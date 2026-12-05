package app

import (
	"context"
	"regexp"
	"strings"
	"testing"

	"accesslayer/internal/capflow"
	"accesslayer/internal/turn"
)

// Every tool of the catalog is described for planned turns, and the data that others
// write is never trusted.
func TestPlannedToolTrust(t *testing.T) {
	for _, name := range []string{chainActivityTool, chainExplainTxTool, simulateTransferTool, simulateSwapTool, webSearchTool, webFetchTool, webReadTool, contractLookupTool, contractReadTool, readDocumentTool} {
		if describePlannedTool(name, turn.Spec{}).Trusted {
			t.Errorf("%s must not be trusted", name)
		}
	}
	for _, name := range []string{memoryRecallTool, chainBalanceTool, protocolLookupTool} {
		d := describePlannedTool(name, turn.Spec{})
		if !d.Trusted || !d.ArgsOnlySelect {
			t.Errorf("%s should be a trusted lookup", name)
		}
	}
	if describePlannedTool(draftTransferTool, turn.Spec{}).Policy == nil {
		t.Error("draft_transfer needs the transfer policy")
	}
	if !describePlannedTool(calcEvalTool, turn.Spec{}).Skip {
		t.Error("the calculator is not offered to planned turns")
	}
	if describePlannedTool("unknown_tool", turn.Spec{}).Trusted {
		t.Error("an unlisted tool must be untrusted")
	}
}

func TestPlannedConfirmerDialog(t *testing.T) {
	p := &mockPrompter{confirmAllow: true}
	a := &API{prompter: p}
	ok, err := a.plannedConfirmer(nil).Confirm(context.Background(), capflow.Confirmation{
		Tool:   draftTransferTool,
		Reason: "the recipient address comes from the result of web_read_page",
		Args: []capflow.ConfirmArg{
			{Name: "recipient", Display: "'[EXT_ADDR_1]'", Sources: []capflow.Source{{Kind: capflow.SourceTool, Name: webReadTool}, {Kind: capflow.SourceQLLM}}},
			{Name: "amount", Display: "'5'", Sources: []capflow.Source{{Kind: capflow.SourceCode, Trusted: true}}},
		},
		Control: []capflow.Source{{Kind: capflow.SourceTool, Name: webReadTool, Control: true}},
	})
	if err != nil || !ok || len(p.confirmReqs) != 1 {
		t.Fatalf("ok=%v err=%v reqs=%d", ok, err, len(p.confirmReqs))
	}
	req := p.confirmReqs[0]
	for _, want := range []string{"recipient: '", "(from web_read_page, the assistant's reading)", "amount: '5'", "Decided from: web_read_page"} {
		if !strings.Contains(req.Detail, want) {
			t.Errorf("detail lacks %q:\n%s", want, req.Detail)
		}
	}
	if strings.Contains(req.Detail, "amount: '5'  (from") {
		t.Error("a trusted value needs no source note")
	}
	if !strings.Contains(req.Message, draftTransferTool) || req.ConfirmLabel != "Continue" {
		t.Fatalf("dialog %+v", req)
	}
	// Without a prompter the call is refused.
	if ok, _ := (&API{}).plannedConfirmer(nil).Confirm(context.Background(), capflow.Confirmation{Tool: "x"}); ok {
		t.Fatal("no prompter must mean no")
	}
}

// A planned turn always keeps the user's message on this computer and sizes the reader
// for a small local model.
func TestPlannedOptionsKeepThePromptLocal(t *testing.T) {
	a := &API{}
	reader := &turn.PlannedModel{ModelID: "small", Local: true}
	opts := a.plannedOptions(nil, false, reader)
	if !opts.PromptStaysLocal || opts.PlannerLocal || opts.Reader != reader {
		t.Fatalf("options %+v", opts)
	}
	if opts.ReaderMaxBytes != plannedReaderMaxBytes || opts.ReaderMaxFields != plannedReaderMaxFields || opts.Describe == nil || opts.Confirmer == nil {
		t.Fatalf("options %+v", opts)
	}
}

// Every wallet template parses, its slot patterns compile, and it calls only tools of the
// catalog.
func TestWalletTemplates(t *testing.T) {
	tools := []string{draftTransferTool, draftSwapTool, webFetchTool, webReadTool}
	// A call is a lowercase identifier that does not continue a longer word; class names
	// such as Payment(BaseModel) are capitalized and not calls.
	callRe := regexp.MustCompile(`(?:^|[^A-Za-z0-9_.])([a-z_][a-z0-9_]*)\(`)
	builtins := map[string]bool{"print": true, "query_ai_assistant": true, "BaseModel": true}
	for _, tmpl := range walletTemplates {
		if _, err := capflow.Parse(tmpl.Program); err != nil {
			t.Errorf("%s: %v", tmpl.Name, err)
		}
		for _, s := range tmpl.Slots {
			if _, err := regexp.Compile("^(?:" + s.Pattern + ")$"); err != nil {
				t.Errorf("%s.%s: %v", tmpl.Name, s.Name, err)
			}
		}
		for _, m := range callRe.FindAllStringSubmatch(tmpl.Program, -1) {
			name := m[1]
			known := builtins[name]
			for _, tool := range tools {
				known = known || tool == name
			}
			if !known {
				t.Errorf("%s calls %s, which is not a catalog tool", tmpl.Name, name)
			}
		}
	}
	if describePlannedTool(draftTransferTool, turn.Spec{}).Policy == nil {
		t.Fatal("draft_transfer needs its list policy")
	}
}
