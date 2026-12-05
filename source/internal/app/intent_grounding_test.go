package app

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/model"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

func newGroundingFixture(t *testing.T, reply func(http.ResponseWriter, *http.Request, string)) (*testHarness, *fakeLlama) {
	t.Helper()
	h := newTestHarness(t)
	llama := newFakeLlama(t, reply)
	activateLoopbackModel(t, h, llama.srv)
	if err := h.store.UpsertRPCProfile(t.Context(), store.RPCProfile{
		ID: "grounding", Label: "Anvil", ChainID: core.Anvil, SafeOrigin: "http://127.0.0.1:8545",
		SecretRef: "00000000000000000000000000000001", CreatedAtMs: 100, UpdatedAtMs: 100,
	}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := h.api.SetWatchAddress(t.Context(), SetWatchAddressRequest{Address: (core.Address{0x12}).Checksum()}); err != nil {
		t.Fatal(err)
	}
	return h, llama
}

func TestGroundingModelSelectionIsPersistedAtReviewedTier(t *testing.T) {
	h, llama := newGroundingFixture(t, func(w http.ResponseWriter, _ *http.Request, body string) {
		history := chatMessages(t, body)
		user := history[len(history)-1]
		if strings.HasPrefix(user, toolResultPrefix) {
			writeSSE(w, `{"tool":"reply","args":{"text":"The payment waits for your review."}}`)
			return
		}
		handle := vault.TrustedAddressHandleRe.FindString(user)
		if handle == "" {
			t.Errorf("model request carried no screened recipient: %s", user)
			return
		}
		args := oneTransfer(handle, "1", "ETH", "")
		writeSSE(w, `{"tool":"`+draftTransferTool+`","args":`+string(args)+`}`)
	})
	conv := newConversation(t, h)
	addr := (core.Address{0xab, 0xcd}).Checksum()
	done := sendAndWait(t, h, conv, "Send a payment of 1 ETH to "+addr, "send")
	if done.State != "proposed" || done.Text != "The payment waits for your review." || len(llama.requests()) != 2 {
		t.Fatalf("model-selected payment = %+v, model calls = %d", done, len(llama.requests()))
	}
	_, action, err := h.api.reloadPayment(t.Context(), turnDraft(t, h, done.TurnID))
	if err != nil || action.Proposal.Kind != "admit" || action.Proposal.Mode != "send" || action.Proposal.Tier != "reviewed" || action.LocalExact {
		t.Fatalf("stored model-selected payment = %+v, %v", action, err)
	}
}

// An explanation is a simulation: it returns to the chat with no draft and no contact.
func TestGroundingExplainReturnsToChatWithoutDraftOrContact(t *testing.T) {
	addr := (core.Address{0xab, 0xcd}).Checksum()
	const explanation = "The transfer would require approval in your wallet."
	h, llama := newGroundingFixture(t, func(w http.ResponseWriter, _ *http.Request, body string) {
		history := chatMessages(t, body)
		last := history[len(history)-1]
		if strings.HasPrefix(last, toolResultPrefix) {
			writeSSE(w, `{"tool":"reply","args":{"text":"`+explanation+`"}}`)
			return
		}
		blob := oneTransfer(vault.TrustedAddressHandleRe.FindString(last), "1", "ETH", "")
		writeSSE(w, `{"tool":"`+simulateTransferTool+`","args":`+string(blob)+`}`)
	})
	h.api.detectorOverride = &lexiconDetector{surfaces: map[string]vault.Kind{"Alice": vault.KindPerson}}
	conv := newConversation(t, h)
	done := sendAndWait(t, h, conv, "Send 1 ETH to Alice whose address is "+addr+" on Anvil.", "explain")
	if done.State != "answered" || done.Text != explanation || len(llama.requests()) != 2 {
		t.Errorf("turn = %+v, model calls = %d", done, len(llama.requests()))
	}
	out, err := h.api.ListPayments(t.Context(), ListPaymentsRequest{ConversationID: conv})
	if err != nil || len(out.Proposals) != 0 {
		t.Errorf("payment proposals = %+v, %v", out.Proposals, err)
	}
	contacts, err := h.store.ListContacts(t.Context())
	if err != nil || len(contacts) != 0 {
		t.Errorf("contacts = %+v, %v", contacts, err)
	}
}

func TestGroundingLegacyExactSnapshotRemainsAvailableForReview(t *testing.T) {
	snapshot := []byte(`{"Proposal":{"id":"legacy","kind":"admit","mode":"send","tier":"exact"}}`)
	d, err := decodeDraft(store.Draft{ID: "legacy", Snapshot: snapshot})
	if err != nil || len(d.Calls) != 1 || d.Calls[0].Proposal.Kind != "admit" || d.Calls[0].Proposal.Tier != "reviewed" {
		t.Fatalf("legacy proposal = %+v, %v", d.Calls, err)
	}
}

func TestGroundingAdmissionRefusesTaintedToolContext(t *testing.T) {
	h, _ := newGroundingFixture(t, replyWith("Unused"))
	ctx := t.Context()
	conv := newConversation(t, h)
	settings, err := h.store.GetSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	userText := "Send 1 ETH to " + (core.Address{0xab, 0xcd}).Checksum()
	coord, screened, err := h.api.screenUserTurn(ctx, conv, 1, userText, nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	const turnID = "grounding-taint"
	_, assistant, err := h.store.StartTurn(ctx, store.TurnStart{
		ConversationID: conv,
		Bind:           &store.ConversationBinding{ConnectionID: settings.DefaultModelID, Fingerprint: "grounding", Label: "Local"},
		User:           store.Message{Role: store.RoleUser, TurnID: turnID, Text: userText, Status: store.StatusComplete},
		Assistant:      store.Message{Role: store.RoleAssistant, TurnID: turnID, Status: store.StatusStreaming},
		Turn:           &store.NewTurn{ConfigHash: "grounding", ScreenedUserText: screened},
	})
	if err != nil {
		t.Fatal(err)
	}
	scope := toolScope{api: h.api, privacy: coord, out: newResultBuilder(thread.ModeLocalStandard, coord, 1), turnID: turnID, screened: screened, seq: 1}
	cat, err := scope.catalog(ctx)
	if err != nil {
		t.Fatal(err)
	}
	propose, ok := cat.Lookup(draftTransferTool)
	if !ok {
		t.Fatal("no draft tool")
	}
	drafts := 0
	inner := propose.(turnTool)
	execute := inner.execute
	inner.execute = func(ctx context.Context, args json.RawMessage) (json.RawMessage, error) {
		drafts++
		return execute(ctx, args)
	}
	handle := vault.TrustedAddressHandleRe.FindString(screened)
	proposalArgs := oneTransfer(handle, "1", "ETH", "")
	cat = turn.Catalog{
		turnTool{name: "external_text", spec: fetchSpec, schema: schema("", ""), execute: func(ctx context.Context, _ json.RawMessage) (json.RawMessage, error) {
			turn.MarkWebEvidence(ctx)
			return json.RawMessage(`{"text":"External result"}`), nil
		}},
		inner,
	}
	var results []model.Message
	calls := 0
	final := turn.NewEngine(h.store, h.clock).Run(ctx, turn.Turn{
		ID: turnID, AssistantMessageID: assistant.ID, UserText: screened, Catalog: cat,
		Step: func(_ context.Context, req model.Request, _ func(string)) (model.Outcome, error) {
			calls++
			results = req.History
			switch calls {
			case 1:
				return model.Outcome{Calls: []model.Call{{Name: "external_text", Args: json.RawMessage(`{}`)}}}, nil
			case 2:
				return model.Outcome{Calls: []model.Call{{Name: draftTransferTool, Args: proposalArgs}}}, nil
			default:
				return model.Outcome{Text: "Ask again in a new message to pay."}, nil
			}
		},
		ScreenReply: func(_ context.Context, text string) (string, error) { return text, nil },
		Classify:    classifyModelError,
	})
	if final.State != store.TurnAnswered || !final.Tainted || calls != 3 || drafts != 0 {
		t.Fatalf("draft after page text: final = %+v, model calls = %d, draft runs = %d", final, calls, drafts)
	}
	last := results[len(results)-1]
	if last.Role != model.RoleTool || !strings.Contains(string(last.Result), `"status":"denied","code":"page_text_in_turn"`) {
		t.Fatalf("draft result = %+v", last)
	}
	if _, err := h.store.DraftIDForTurn(ctx, turnID); err == nil {
		t.Fatal("a draft after page text saved a draft")
	}
}
