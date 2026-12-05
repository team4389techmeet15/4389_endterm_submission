package app

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"

	"accesslayer/internal/chain"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/record"
	"accesslayer/internal/store"
)

// anvilUSDC is the USDC entry of the 31337 token list.
const anvilUSDC = "0xa0b86991c6218b36c1d19d4a2e9eb0ce3606eb48"

func newPaylinkFixture(t *testing.T) (*testHarness, *fakeLlama, string) {
	t.Helper()
	h, llama := newGroundingFixture(t, replyWith(`{"tool":"reply","args":{"text":"Model response."}}`))
	return h, llama, newConversation(t, h)
}

func paylinkProposalModel(t *testing.T) func(http.ResponseWriter, *http.Request, string) {
	t.Helper()
	payRe := regexp.MustCompile(`(?:pay|a payment link for) (\S+) ([A-Z]+) to (\[(?:ADDR|CONTACT|NAME)_[1-9][0-9]*\])`)
	return func(w http.ResponseWriter, _ *http.Request, body string) {
		msgs := chatMessages(t, body)
		last := msgs[len(msgs)-1]
		if strings.HasPrefix(last, "user:[tool result from ") {
			writeSSE(w, `{"tool":"reply","args":{"text":"Done."}}`)
			return
		}
		if m := payRe.FindStringSubmatch(last); len(m) == 4 {
			args := oneTransfer(m[3], m[1], m[2], "")
			writeSSE(w, `{"tool":"`+draftTransferTool+`","args":`+string(args)+`}`)
			return
		}
		writeSSE(w, `{"tool":"reply","args":{"text":"Model response."}}`)
	}
}

func TestPaylinkBecomesTransferProposal(t *testing.T) {
	payee := core.Address{0xab, 0xcd, 0x01}
	for _, tc := range []struct {
		name, text, asset, amount, screened string
		warnings                            []string
	}{
		{"token transfer on the active chain", "ethereum:" + anvilUSDC + "@31337/transfer?address=" + strings.ToLower(payee.Hex()) + "&uint256=1500000",
			"USDC", "1.5", "pay 1.5 USDC to [ADDR_", nil},
		{"value transfer with no chain and a fee field", "Pay ethereum:pay-" + payee.Checksum() + "?value=2.014e18&gasPrice=1e9",
			"ETH", "2.014", "Pay a payment link for 2.014 ETH to [ADDR_", []string{paylinkChainAssumed, paylinkFeeIgnored}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, llama := newGroundingFixture(t, paylinkProposalModel(t))
			conv := newConversation(t, h)
			done := sendAndWait(t, h, conv, tc.text, "link")
			if done.State != "proposed" || len(llama.requests()) != 2 {
				t.Fatalf("turn = %+v, model calls = %d", done, len(llama.requests()))
			}
			_, action, err := h.api.reloadPayment(t.Context(), turnDraft(t, h, done.TurnID))
			if err != nil || action.Payment == nil || action.Proposal.Kind != "admit" {
				t.Fatalf("stored payment = %+v, %v", action, err)
			}
			p := action.Payment
			if p.ChainID != core.Anvil || p.To != payee || p.Asset != tc.asset || action.Proposal.Amount != tc.amount ||
				action.Proposal.Recipient != payee.Checksum() || !slices.Equal(action.Proposal.Warnings, tc.warnings) {
				t.Fatalf("proposal = %+v, payment = %+v", action.Proposal, p)
			}
			turns, err := h.store.ListTurns(t.Context(), conv)
			if err != nil || len(turns) != 1 || strings.Contains(turns[0].ScreenedUserText, "ethereum:") ||
				!strings.HasPrefix(turns[0].ScreenedUserText, tc.screened) || strings.Contains(strings.ToLower(turns[0].ScreenedUserText), strings.ToLower(payee.Hex()[2:])) {
				t.Fatalf("screened turn = %+v, %v", turns, err)
			}
		})
	}
}

// A pasted link in a hosted conversation proposes the same payment, but the amount reaches
// the model only as a reference: in the turn text, the proposal and the proposal note.
func TestPaylinkForAHostedModelNamesTheAmountByReference(t *testing.T) {
	f := newAmountFixture(t, true)
	f.model(func(user string, afterTool bool) string {
		if afterTool {
			// No words after the draft, so the turn keeps the app's note.
			return `{"tool":"reply","args":{"text":""}}`
		}
		to := vault.TrustedAddressHandleRe.FindString(user)
		amt := regexp.MustCompile(`\[AMT_[1-9][0-9]*\]`).FindString(user)
		args := oneTransfer(to, amt, "ETH", "")
		return `{"tool":"` + draftTransferTool + `","args":` + string(args) + `}`
	})
	h, llama, conv := f.h, f.llama, f.conv
	payee := core.Address{0xab, 0xcd, 0x01}
	done := sendAndWait(t, h, conv, "ethereum:"+payee.Checksum()+"?value=1e15", "link")
	if done.State != "proposed" || len(llama.requests()) != 2 {
		t.Fatalf("turn = %+v, model calls = %d", done, len(llama.requests()))
	}
	_, action, err := h.api.reloadPayment(t.Context(), turnDraft(t, h, done.TurnID))
	if err != nil || action.Payment == nil || action.Payment.To != payee || action.Proposal.Amount != "0.001" {
		t.Fatalf("proposal = %+v, %v", action.Proposal, err)
	}
	turns, err := h.store.ListTurns(t.Context(), conv)
	if err != nil || len(turns) != 1 {
		t.Fatalf("turns = %+v, %v", turns, err)
	}
	ref := regexp.MustCompile(`\[AMT_[1-9][0-9]*\]`)
	for _, text := range []string{turns[0].ScreenedUserText, turns[0].AssistantText} {
		if strings.Contains(text, "0.001") || !ref.MatchString(text) {
			t.Fatalf("hosted turn text %q names the amount", text)
		}
	}
	steps, err := h.store.ListTurnSteps(t.Context(), done.TurnID)
	if err != nil || len(steps) == 0 {
		t.Fatalf("steps = %+v, %v", steps, err)
	}
	for _, step := range steps {
		if strings.Contains(step.ArgsJSON, "0.001") || strings.Contains(step.ResultJSON, "0.001") {
			t.Fatalf("hosted step %+v names the amount", step)
		}
	}
}

func TestPaylinkWarningsReachTheReview(t *testing.T) {
	view := toReviewView(reviewWithMemberWarnings(paylinkChainAssumed, paylinkFeeIgnored, "thanks"))
	if !slices.Equal(view.WarningCodes, []string{paylinkChainAssumed, paylinkFeeIgnored}) ||
		len(view.Warnings) != 3 || view.Warnings[0] != paylinkWarningText[paylinkChainAssumed] || view.Warnings[2] != "thanks" {
		t.Fatalf("view warnings = %q, codes = %q", view.Warnings, view.WarningCodes)
	}
}

func TestPaylinkLookalikeRefused(t *testing.T) {
	contact := core.Address{0x5e, 0x11, 0x22, 0x33, 19: 0x44}
	look := contact
	look[10] ^= 0xff
	h, _ := newGroundingFixture(t, paylinkProposalModel(t))
	conv := newConversation(t, h)
	if err := h.store.AddContact(t.Context(), store.Contact{ID: "c1", Label: "Alice", LabelKey: "alice", Address: contact.Checksum(), ConfirmedAtMs: 1, CreatedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	done := sendAndWait(t, h, conv, "ethereum:"+look.Checksum()+"@31337?value=1e15", "look")
	if done.State != "answered" {
		t.Fatalf("lookalike turn = %+v, want answered after refusal", done)
	}
	if out, err := h.api.ListPayments(t.Context(), ListPaymentsRequest{ConversationID: conv}); err != nil || len(out.Proposals) != 0 {
		t.Fatalf("proposals = %+v, %v", out, err)
	}
	// The saved contact itself is no lookalike.
	done = sendAndWait(t, h, conv, "ethereum:"+contact.Checksum()+"@31337?value=1e15", "exact")
	if done.State != "proposed" {
		t.Fatalf("contact link = %+v", done)
	}
}

func TestPaylinkLookalikeOfPastCounterpartyRefused(t *testing.T) {
	past := core.Address{0x77, 0x01, 0x22, 0x33, 19: 0x99}
	look := past
	look[9] ^= 0x0f
	h, _ := newGroundingFixture(t, paylinkProposalModel(t))
	conv := newConversation(t, h)
	insertLedgerPayment(t, h, core.Anvil, core.Address{0x12}, past)
	done := sendAndWait(t, h, conv, "ethereum:"+look.Checksum()+"?value=1e15", "look")
	if done.State != "answered" {
		t.Fatalf("lookalike turn = %+v, want answered after refusal", done)
	}
	if out, err := h.api.ListPayments(t.Context(), ListPaymentsRequest{ConversationID: conv}); err != nil || len(out.Proposals) != 0 {
		t.Fatalf("proposals = %+v, %v", out, err)
	}
}

func TestPaylinkUnlistedTokenRefused(t *testing.T) {
	h, llama, conv := newPaylinkFixture(t)
	payee := core.Address{0xab, 0xcd, 0x01}
	_, err := h.api.SendChat(t.Context(), SendChatRequest{
		ConversationID: conv,
		Text:           "ethereum:0x89205a3a3b2a69de6dbf7f01ed13b2108b2c43e7/transfer?address=" + payee.Checksum() + "&uint256=1",
		RequestID:      "unlisted",
	})
	if apiCode(err) != "invalid_payment_link" || !strings.Contains(err.Error(), "not on the token list for Anvil") || len(llama.requests()) != 0 {
		t.Fatalf("unlisted token err = %v, model calls = %d", err, len(llama.requests()))
	}
}

func TestPaylinkRefusals(t *testing.T) {
	payee := core.Address{0xab, 0xcd, 0x01}.Checksum()
	for _, tc := range []struct{ name, text, reply string }{
		{"other chain", "ethereum:" + payee + "@11155111?value=1", "This payment link is for Sepolia, but the active network is Anvil. Switch networks first."},
		{"unknown chain", "ethereum:" + payee + "@137?value=1", "This payment link is for Chain 137, but the active network is Anvil. Switch networks first."},
		{"mainnet", "ethereum:" + payee + "@1?value=1", paylinkMainnetReply},
		{"approve", "ethereum:" + anvilUSDC + "/approve?address=" + payee + "&uint256=1", paylinkFunctionReply},
		{"fraction", "ethereum:" + payee + "?value=1.5e0", paylinkAmountReply},
		{"unknown field", "ethereum:" + payee + "?value=1&data=0x00", paylinkFieldReply},
		{"two links", "ethereum:" + payee + "?value=1 ethereum:" + payee + "?value=2", paylinkOneReply},
		{"punycode name target", "ethereum:xn--abc.eth?value=1", paylinkNameReply},
		{"name on another chain", "ethereum:alicezed.eth@11155111?value=1", "This payment link is for Sepolia, but the active network is Anvil. Switch networks first."},
		{"name on mainnet", "Pay ethereum:alicezed.eth@1?value=1 now", paylinkMainnetReply},
		{"name with an unknown field", "ethereum:alicezed.eth?value=1&data=0x00", paylinkFieldReply},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, llama, conv := newPaylinkFixture(t)
			_, err := h.api.SendChat(t.Context(), SendChatRequest{ConversationID: conv, Text: tc.text, RequestID: "refuse"})
			if apiCode(err) != "invalid_payment_link" || !strings.Contains(err.Error(), tc.reply) || len(llama.requests()) != 0 {
				t.Fatalf("err = %v, want %q; model calls = %d", err, tc.reply, len(llama.requests()))
			}
			out, err := h.api.ListPayments(t.Context(), ListPaymentsRequest{ConversationID: conv})
			if err != nil || len(out.Proposals) != 0 {
				t.Fatalf("proposals = %+v, %v", out, err)
			}
			// Nothing from the refused link was stored, so a later turn never leaks it.
			sendAndWait(t, h, conv, "thanks", "after")
			leaks := func(text string) bool {
				lower := strings.ToLower(text)
				return strings.Contains(lower, "ethereum:") || strings.Contains(lower, "alicezed") || strings.Contains(lower, "xn--abc") ||
					strings.Contains(lower, strings.ToLower(payee[2:]))
			}
			if reqs := llama.requests(); len(reqs) != 1 || leaks(reqs[0]) {
				t.Fatalf("the next model request = %v", reqs)
			}
		})
	}
}

func TestPaylinkInsideOtherWordsGoesThroughTheModel(t *testing.T) {
	h, llama, conv := newPaylinkFixture(t)
	payee := core.Address{0xab, 0xcd, 0x01}
	done := sendAndWait(t, h, conv, "Do not pay this one: ethereum:"+payee.Checksum()+"?value=1e15", "words")
	if done.State != "answered" || len(llama.requests()) != 1 {
		t.Fatalf("turn = %+v, model calls = %d", done, len(llama.requests()))
	}
	body := llama.requests()[0]
	if strings.Contains(body, "ethereum:") || strings.Contains(strings.ToLower(body), strings.ToLower(payee.Hex()[2:])) ||
		!strings.Contains(body, "Do not pay this one: a payment link for 0.001 ETH to [ADDR_") {
		t.Fatalf("model request = %s", body)
	}
	if out, err := h.api.ListPayments(context.Background(), ListPaymentsRequest{ConversationID: conv}); err != nil || len(out.Proposals) != 0 {
		t.Fatalf("proposals = %+v, %v", out, err)
	}
}

func TestNonERC681EthereumProseReachesModel(t *testing.T) {
	for _, text := range []string{
		"What does ethereum:sepolia mean?",
		"Explain ethereum:1 vs ethereum:11155111 in CAIP-2.",
	} {
		h, llama, conv := newPaylinkFixture(t)
		done := sendAndWait(t, h, conv, text, "prose")
		if done.State != "answered" || len(llama.requests()) != 1 {
			t.Fatalf("%q: turn = %+v, model calls = %d", text, done, len(llama.requests()))
		}
	}
}

func reviewWithMemberWarnings(warnings ...string) execution.Review {
	return execution.Review{Members: []execution.Member{{Warnings: warnings, Record: record.Snapshot{Payment: chain.Payment{Asset: "ETH", Decimals: 18}}}}}
}

// insertLedgerPayment records a settled payment from sender to recipient in the ledger,
// the source of the sender's earlier recipients.
func insertLedgerPayment(t *testing.T, h *testHarness, chainID core.ChainID, sender, recipient core.Address) {
	t.Helper()
	u := url.URL{Scheme: "file", Path: h.store.DBPath(), RawQuery: "_pragma=busy_timeout(5000)"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	amount, _ := core.UnitsFromBigInt(big.NewInt(1))
	payment, err := json.Marshal(chain.Payment{ChainID: chainID, From: sender, To: recipient, Asset: "ETH", Amount: amount, Decimals: 18})
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256(append(sender[:], recipient[:]...))
	if _, err := db.ExecContext(t.Context(), `INSERT INTO ledger(chain_id, tx_hash, record_id, payment) VALUES (?, ?, ?, ?)`,
		uint64(chainID), hash[:], "record_"+recipient.Hex(), payment); err != nil {
		t.Fatal(err)
	}
}
