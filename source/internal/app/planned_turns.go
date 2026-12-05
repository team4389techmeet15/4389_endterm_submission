package app

import (
	"context"
	"strings"

	"accesslayer/internal/capflow"
	"accesslayer/internal/model"
	"accesslayer/internal/turn"
)

// Planned turns (DA-84, Proposed): a chat message sent with SendChatRequest.Planned runs
// through turn.Engine.RunPlanned instead of the tool loop. The model writes a plan from
// the user's words before it sees any data, tool results reach it only through the
// quarantined reader, and each call passes a policy that sees where every argument came
// from. A turn can then read a page and still draft a payment: the user confirms the
// draft only when an argument came from the page.

// plannedTools says how a planned turn treats each tool of the catalog. Trust is per
// tool, because a Spec cannot tell a user's own record from data that others wrote: the
// activity of an account lists addresses that anyone can send from (address poisoning),
// and a simulation reports token names that a contract chose. A tool not listed here is
// untrusted.
var plannedTools = map[string]turn.PlannedTool{
	// The user's own records and balances. The arguments only choose what is read.
	memoryRecallTool: {Trusted: true, ArgsOnlySelect: true},
	chainBalanceTool: {Trusted: true, ArgsOnlySelect: true},
	// The public head of the active network; the tool takes no arguments.
	chainGasTool:             {Trusted: true, ArgsOnlySelect: true},
	chainAllowancesTool:      {Trusted: true, ArgsOnlySelect: true},
	chainLendingPositionTool: {Trusted: true, ArgsOnlySelect: true},
	// The site list pinned in the repository (DA-61).
	protocolLookupTool: {Trusted: true, ArgsOnlySelect: true},
	// Data that others wrote.
	chainActivityTool:    {},
	chainExplainTxTool:   {},
	simulateTransferTool: {},
	simulateSwapTool:     {},
	// A payment: the recipient, the amount and the asset are checked by their sources.
	// draft_transfer takes a list of transfers; each one is checked by its sources.
	draftTransferTool: {Policy: capflow.TransfersPolicy("transfers", "recipient", "amount", "asset")},
	// The interpreter computes exactly, so the calculator is not offered.
	calcEvalTool: {Skip: true},
	// A memory note quotes the user's own message: a planned turn refuses a quote from an
	// untrusted tool result, and the handler checks every quote against the message
	// (DA-126, Proposed).
	memoryNoteTool: {Policy: capflow.DenyUntrusted()},
}

func describePlannedTool(name string, _ turn.Spec) turn.PlannedTool {
	return plannedTools[name]
}

// plannedConfirmer asks the user, in the app's own dialog, about a call that a planned
// turn's policy flagged. The dialog names each argument by the name the user saved and
// says where it came from.
func (a *API) plannedConfirmer(reveal *turnRevealer) capflow.Confirmer {
	return capflow.ConfirmerFunc(func(ctx context.Context, c capflow.Confirmation) (bool, error) {
		if a.prompter == nil {
			return false, nil
		}
		var detail strings.Builder
		for _, arg := range c.Args {
			detail.WriteString(arg.Name + ": " + reveal.static(arg.Display))
			if from := plannedSources(arg.Sources); from != "" {
				detail.WriteString("  (from " + from + ")")
			}
			detail.WriteString("\n")
		}
		if from := plannedSources(c.Control); from != "" {
			detail.WriteString("Decided from: " + from + "\n")
		}
		return a.prompter.Confirm(ctx, ConfirmRequest{
			Title:        "Check this action",
			Message:      "The assistant wants to run " + c.Tool + ". Check it because " + c.Reason + ".",
			Detail:       strings.TrimRight(detail.String(), "\n"),
			ConfirmLabel: "Continue",
			CancelLabel:  "Stop",
		})
	})
}

// plannedSources names the untrusted sources of a value for the dialog: the tools whose
// results it came from. Trusted sources and the user's own request are left out.
func plannedSources(ss []capflow.Source) string {
	seen := map[string]bool{}
	var names []string
	for _, s := range ss {
		if s.Trusted {
			continue
		}
		n := s.Name
		if s.Kind == capflow.SourceQLLM {
			n = "the assistant's reading"
		}
		if n == "" || seen[n] {
			continue
		}
		seen[n] = true
		names = append(names, n)
	}
	return strings.Join(names, ", ")
}

// static reveals handles in a whole text, such as a dialog line.
func (r *turnRevealer) static(text string) string {
	if r == nil {
		return revealText(text, revealSource{})
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return revealText(text, r.src)
}

// Sizes for a small local reader: about 1,500 tokens of text per request, so a model with
// a 4,096-token window holds the instruction, the schema and the answer, and at most 16
// fields per class.
const (
	plannedReaderMaxBytes  = 6000
	plannedReaderMaxFields = 16
)

// plannedOptions configures a planned turn. plannerLocal says the chat's model runs on
// this computer and forwards nowhere; reader is the separate reading model, or nil to
// read with the chat's model. A planned turn keeps the user's message on this computer:
// it refuses to run when either model is not local.
func (a *API) plannedOptions(reveal *turnRevealer, plannerLocal bool, reader *turn.PlannedModel) turn.Planned {
	return turn.Planned{
		Describe: describePlannedTool, Confirmer: a.plannedConfirmer(reveal),
		PromptStaysLocal: true, PlannerLocal: plannerLocal, Reader: reader,
		ReaderMaxBytes: plannedReaderMaxBytes, ReaderMaxFields: plannedReaderMaxFields,
		Templates: walletTemplates,
	}
}

// plannedReader builds a planned turn's reading model from a saved model connection,
// with the same egress journal and redaction as a chat model. It asks for one JSON object
// per answer, so a server that supports it constrains the answer to the reader's schema,
// and it reads at temperature 0. Close the returned endpoint when the turn ends.
func (a *API) plannedReader(ctx context.Context, connectionID string) (*turn.PlannedModel, func(), error) {
	mc, err := a.store.GetModelConnection(ctx, connectionID)
	if err != nil {
		return nil, nil, NewError("reader_model_not_found", "The reading model is not a saved model connection.")
	}
	baseURL, apiKey, err := a.resolveConnectionSecrets(ctx, mc)
	if err != nil {
		return nil, nil, err
	}
	ep, err := a.buildModelEndpoint(ctx, mc.Preset, baseURL, mc.SafeOrigin, apiKey, mc.ForwardsRemote)
	if err != nil {
		return nil, nil, err
	}
	redactor := a.buildModelRedactor(apiKey, baseURL, mc.URLInKeychain)
	profile := model.JSONFallback()
	zero := 0.0
	profile.Sampling.Temperature = &zero
	profile.Tokens.MaxOutputTokens = 1024
	return &turn.PlannedModel{
		ModelID:    mc.ModelID,
		LocalModel: localModelKey(baseURL),
		Local:      !modelIsRemote(mc.ForwardsRemote, baseURL),
		Step: func(ctx context.Context, req model.Request, onText func(string)) (model.Outcome, error) {
			return a.modelAdapter.Step(ctx, ep, mc.Preset, baseURL, profile, req, onText, redactor)
		},
	}, ep.Close, nil
}
