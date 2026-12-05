package app

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/model"
	"accesslayer/internal/model/openai"
	"accesslayer/internal/store"
)

type terminalModel struct {
	openai.Adapter
	calls  int
	amount string
}

func (m *terminalModel) Step(_ context.Context, _ *egress.ModelEndpoint, _, _ string, _ model.Profile, req model.Request, _ func(string), _ *openai.Redactor) (model.Outcome, error) {
	m.calls++
	if m.calls > 1 {
		// The draft result comes back to the model, which ends the turn in words.
		last := req.History[len(req.History)-1]
		if last.Role != model.RoleTool || !strings.Contains(string(last.Result), `"status":"ok"`) {
			return model.Outcome{}, errors.New("the draft result did not return to the model")
		}
		return model.Outcome{Text: "The draft waits for your review."}, nil
	}
	if !slices.ContainsFunc(req.Catalog, func(t model.Tool) bool { return t.Name == draftTransferTool }) {
		return model.Outcome{}, errors.New("no proposal tool")
	}
	handle := regexp.MustCompile(`\[ADDR_[1-9][0-9]*\]`).FindString(req.History[len(req.History)-1].Text)
	if handle == "" {
		return model.Outcome{}, errors.New("the proposal request did not carry the screened recipient")
	}
	args := oneTransfer(handle, m.amount, "ETH", "")
	return model.Outcome{Calls: []model.Call{{Name: draftTransferTool, Args: args}}}, nil
}

// A draft returns its result to the model, the model ends the turn, and the card flow runs:
// the turn ends proposed and the draft is listed with its own id and reference.
func TestChatProposalReturnsToTheModelAtReviewedTier(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	m := &terminalModel{amount: "1"}
	h.api.modelAdapter = m
	if err := h.store.UpsertModelConnection(ctx, store.ModelConnection{
		ID: "model", Label: "Local", Adapter: "openai", Preset: "llama-server", SafeOrigin: "http://127.0.0.1:8080",
		BaseURL: "http://127.0.0.1:8080/v1", ModelID: "qwen", AuthKind: store.AuthNone, CreatedAtMs: 100, UpdatedAtMs: 100,
	}, true); err != nil {
		t.Fatal(err)
	}
	if err := h.store.UpsertRPCProfile(ctx, store.RPCProfile{
		ID: "local", Label: "Anvil", ChainID: core.Anvil, SafeOrigin: "http://127.0.0.1:8545",
		SecretRef: "00000000000000000000000000000001", CreatedAtMs: 100, UpdatedAtMs: 100,
	}, true); err != nil {
		t.Fatal(err)
	}
	reported := uint64(core.Anvil)
	if err := h.store.SetWalletState(ctx, store.WalletState{
		Source: store.WalletSourceBridge, Address: core.Address{0x12}, ReportedChainID: &reported, UpdatedAtMs: 100,
	}); err != nil {
		t.Fatal(err)
	}
	conv := newConversation(t, h)
	recipient := core.Address{0xab, 0xcd}
	done := sendAndWait(t, h, conv, "Move 1 ETH to "+recipient.Checksum(), "request")
	if done.State != "proposed" || done.Status != "complete" || done.Text != "The draft waits for your review." || m.calls != 2 {
		t.Fatalf("draft turn %+v, model calls %d", done, m.calls)
	}
	out, err := h.api.ListPayments(ctx, ListPaymentsRequest{ConversationID: conv})
	if err != nil || len(out.Proposals) != 1 {
		t.Fatalf("list proposals = %+v, %v", out, err)
	}
	p := out.Proposals[0]
	if p.Kind != "admit" || p.Amount != "1" || p.Tier != "reviewed" || p.Recipient != recipient.Checksum() ||
		p.ID == done.TurnID || p.ID != turnDraft(t, h, done.TurnID) || p.Ref != "D1" || len(p.Calls) != 1 || p.Calls[0].Amount != "1" {
		t.Fatalf("proposal = %+v", p)
	}
}
