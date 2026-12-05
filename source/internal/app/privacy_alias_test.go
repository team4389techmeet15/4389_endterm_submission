package app

import (
	"context"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/privacy/screen"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
)

// lexiconDetector stands in for the helper: it proposes fixed surfaces and records every
// text it receives. Detector quality is measured separately against the real model.
type lexiconDetector struct {
	mu       sync.Mutex
	surfaces map[string]vault.Kind
	seen     []string
}

func (d *lexiconDetector) Detect(_ context.Context, texts []string) ([][]screen.Detection, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.seen = append(d.seen, texts...)
	out := make([][]screen.Detection, len(texts))
	for i, t := range texts {
		for s, k := range d.surfaces {
			for _, m := range regexp.MustCompile(`\b`+regexp.QuoteMeta(s)+`\b`).FindAllStringIndex(t, -1) {
				out[i] = append(out[i], screen.Detection{Start: m[0], End: m[1], Kind: k, Confidence: 0.9})
			}
		}
	}
	return out, nil
}

func (d *lexiconDetector) inputs() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return strings.Join(d.seen, "\n")
}

var (
	aliceAddr = core.Address{0xa1, 0x1c, 0xe0}
	aikoAddr  = core.Address{0xa1, 0x0c, 0x01}
	anaisAddr = core.Address{0xa0, 0xa1, 0x5a}
	otherAddr = core.Address{0x0e, 0x0e, 0x0e}
)

// aliasFixture is a Sepolia wallet with a loopback planner whose reply is chosen per test.
type aliasFixture struct {
	h     *testHarness
	llama *fakeLlama
	det   *lexiconDetector
	conv  string
	mu    sync.Mutex
	to    func(userText string) string
}

func newAliasFixture(t *testing.T) *aliasFixture {
	t.Helper()
	ctx := context.Background()
	f := &aliasFixture{h: newTestHarness(t), det: &lexiconDetector{surfaces: map[string]vault.Kind{
		"Alice": vault.KindPerson, "Aiko Castellanos": vault.KindPerson, "Aiko": vault.KindPerson,
		"Anaïs": vault.KindPerson, "Zed": vault.KindPerson, "Will": vault.KindPerson,
		"alice@mail.test": vault.KindEmail, "Q-2028-5125": vault.KindAccountID,
	}}}
	f.h.api.detectorOverride = f.det
	f.llama = newFakeLlama(t, func(w http.ResponseWriter, _ *http.Request, body string) {
		msgs := chatMessages(t, body)
		user := msgs[len(msgs)-1]
		if strings.HasPrefix(user, "user:[tool result from ") {
			writeSSE(w, `{"tool":"reply","args":{"text":"OK"}}`)
			return
		}
		f.mu.Lock()
		pick := f.to
		f.mu.Unlock()
		to := ""
		if pick != nil {
			to = pick(user)
		}
		if to == "" {
			writeSSE(w, `{"tool":"reply","args":{"text":"OK"}}`)
			return
		}
		args := oneTransfer(to, amountIn(user), "USDC", "")
		writeSSE(w, `{"tool":"`+draftTransferTool+`","args":`+string(args)+`}`)
	})
	activateLoopbackModel(t, f.h, f.llama.srv)
	if err := f.h.store.UpsertRPCProfile(ctx, store.RPCProfile{
		ID: "sepolia", Label: "Sepolia", ChainID: core.Sepolia, SafeOrigin: "http://127.0.0.1:8545",
		SecretRef: "00000000000000000000000000000001", CreatedAtMs: 100, UpdatedAtMs: 100,
	}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := f.h.api.SetWatchAddress(ctx, SetWatchAddressRequest{Address: (core.Address{0x12}).Checksum()}); err != nil {
		t.Fatal(err)
	}
	f.conv = newConversation(t, f.h)
	return f
}

func (f *aliasFixture) contact(t *testing.T, label string, addr core.Address) {
	t.Helper()
	if _, err := f.h.api.AddContact(context.Background(), AddContactRequest{Label: label, Address: addr.Checksum()}); err != nil {
		t.Fatal(err)
	}
}

func (f *aliasFixture) planner(pick func(userText string) string) {
	f.mu.Lock()
	f.to = pick
	f.mu.Unlock()
}

var amountRe = regexp.MustCompile(`\[AMT_[1-9][0-9]*\]|\b[0-9]+(?:\.[0-9]+)?\b`)

func amountIn(text string) string { return amountRe.FindString(strings.TrimPrefix(text, "user:")) }

var personRe = regexp.MustCompile(`\[(?:PERSON|CONTACT)_[0-9]+\]`)

// aliasAfter returns the alias or contact handle that directly follows word in the planner's view.
func aliasAfter(word string) func(string) string {
	return func(user string) string {
		return regexp.MustCompile(regexp.QuoteMeta(word) + ` (\[(?:PERSON|CONTACT)_[0-9]+\])`).FindStringSubmatch(user)[1]
	}
}

func (f *aliasFixture) proposals(t *testing.T) []paymentProposal {
	t.Helper()
	out, err := f.h.api.ListPayments(context.Background(), ListPaymentsRequest{ConversationID: f.conv})
	if err != nil {
		t.Fatal(err)
	}
	return out.Proposals
}

func (f *aliasFixture) proposal(t *testing.T, turnID string) paymentProposal {
	t.Helper()
	id := turnDraft(t, f.h, turnID)
	for _, p := range f.proposals(t) {
		if p.ID == id {
			return p
		}
	}
	t.Fatalf("no proposal for turn %s", turnID)
	return paymentProposal{}
}

// assertWireClean checks every request the planner received for private literals.
func (f *aliasFixture) assertWireClean(t *testing.T, literals ...string) {
	t.Helper()
	for _, body := range f.llama.requests() {
		for _, lit := range literals {
			if strings.Contains(strings.ToLower(body), strings.ToLower(lit)) {
				t.Errorf("planner wire carried %q", lit)
			}
		}
	}
}

func TestAliasRoundTripPlannerGetsHandleResolverGetsAddress(t *testing.T) {
	f := newAliasFixture(t)
	f.contact(t, "Alice", aliceAddr)
	f.planner(aliasAfter("to"))

	// The model JSON path: a send request is not drafted locally.
	done := sendAndWait(t, f.h, f.conv, "Send 10 USDC to Alice on Sepolia.", "model-path")
	if done.State != "proposed" || len(f.llama.requests()) != 2 {
		t.Fatalf("turn = %+v, planner calls = %d", done, len(f.llama.requests()))
	}
	body := f.llama.requests()[0]
	msgs := chatMessages(t, body)
	if user := msgs[len(msgs)-1]; !personRe.MatchString(user) || !regexp.MustCompile(`\[AMT_[1-9][0-9]*\] USDC`).MatchString(user) || strings.Contains(user, "10 USDC") || !strings.Contains(user, "Sepolia") {
		t.Fatalf("planner user message = %q", user)
	}
	if !strings.Contains(body, `PERSON`) || !strings.Contains(body, draftTransferTool) {
		t.Fatalf("planner request lacks the alias recipient schema: %s", body)
	}
	f.assertWireClean(t, "Alice", aliceAddr.Checksum()[2:])
	ps := f.proposals(t)
	if len(ps) != 1 || ps[0].Kind != "admit" || ps[0].Recipient != aliceAddr.Checksum() || ps[0].Amount != "10" || ps[0].Asset != "USDC" || ps[0].Tier != "reviewed" {
		t.Fatalf("proposal = %+v", ps)
	}

	if _, err := f.h.api.DiscardPayment(t.Context(), PaymentIDRequest{ID: turnDraft(t, f.h, done.TurnID)}); err != nil {
		t.Fatal(err)
	}
	done = sendAndWait(t, f.h, f.conv, "Draft 10 USDC to Alice on Sepolia", "named-draft")
	if done.State != "proposed" || len(f.llama.requests()) != 4 {
		t.Fatalf("named draft turn = %+v, planner calls = %d", done, len(f.llama.requests()))
	}
	if p := f.proposal(t, done.TurnID); p.Kind != "admit" || p.Recipient != aliceAddr.Checksum() || p.Tier != "reviewed" || p.Ref != "D2" {
		t.Fatalf("named draft = %+v", p)
	}
	if strings.Contains(f.det.inputs(), aliceAddr.Checksum()) {
		t.Fatal("the detector received the contact address")
	}
}

func TestAliasCannotBecomeRecipientWithoutUniqueConfirmedContact(t *testing.T) {
	t.Run("invented handle", func(t *testing.T) {
		f := newAliasFixture(t)
		f.contact(t, "Alice", aliceAddr)
		f.planner(func(string) string { return "[PERSON_99]" })
		done := sendAndWait(t, f.h, f.conv, "Send 10 USDC to Alice on Sepolia.", "r")
		if ps := f.proposals(t); len(ps) != 0 {
			t.Fatalf("invented handle produced %+v", ps)
		}
		steps, err := f.h.store.ListTurnSteps(t.Context(), done.TurnID)
		if err != nil || len(steps) < 2 || steps[1].Outcome != "error" || steps[1].Code != "recipient_untrusted" {
			t.Fatalf("invented handle was not rejected by Resolver: %+v, %v", steps, err)
		}
	})
	t.Run("invented handle next to a chosen contact", func(t *testing.T) {
		// The user's choice binds [PERSON_N] to one Alice. A handle the model invents must
		// still be refused, never resolved to the one contact that is bound.
		f := newAliasFixture(t)
		f.contact(t, "Alice", aliceAddr)
		f.contact(t, "alice", otherAddr)
		f.planner(func(string) string { return "[PERSON_99]" })
		if res, err := f.send(t, "Send 10 USDC to Alice on Sepolia.", "ask"); err != nil || res.ContactChoice == nil {
			t.Fatalf("SendChat = %+v, %v", res, err)
		}
		done := f.sendChosen(t, "Send 10 USDC to Alice on Sepolia.", "r", LabelChoice{Mention: "Alice", ContactID: contactID(t, f.h, "Alice")})
		if ps := f.proposals(t); len(ps) != 0 {
			t.Fatalf("invented handle beside a chosen contact produced %+v", ps)
		}
		steps, err := f.h.store.ListTurnSteps(t.Context(), done.TurnID)
		if err != nil || len(steps) < 2 || steps[1].Code != "recipient_untrusted" {
			t.Fatalf("invented handle beside a chosen contact: %+v, %v", steps, err)
		}
	})
	t.Run("ambiguous contact", func(t *testing.T) {
		f := newAliasFixture(t)
		f.contact(t, "Alice", aliceAddr)
		f.contact(t, "alice", otherAddr)
		f.planner(aliasAfter("to"))
		// Two contacts share the name, so Go asks before the model sees anything.
		res, err := f.send(t, "Send 10 USDC to Alice on Sepolia.", "ask")
		if err != nil || res.ContactChoice == nil || len(res.ContactChoice.Options) != 2 || len(f.llama.requests()) != 0 {
			t.Fatalf("SendChat = %+v, %v, planner calls %d", res, err, len(f.llama.requests()))
		}
		// "Someone else" leaves the name unverified, so the model cannot make it a recipient.
		done := f.sendChosen(t, "Send 10 USDC to Alice on Sepolia.", "r", LabelChoice{Mention: "Alice"})
		if ps := f.proposals(t); len(ps) != 0 || done.State != "answered" {
			t.Fatalf("ambiguous contact produced proposals=%+v turn=%+v", ps, done)
		}
		steps, err := f.h.store.ListTurnSteps(t.Context(), done.TurnID)
		if err != nil || len(steps) < 2 || steps[1].Code != "recipient_untrusted" {
			t.Fatalf("ambiguous contact steps = %+v, %v", steps, err)
		}
	})
	t.Run("unknown person", func(t *testing.T) {
		f := newAliasFixture(t)
		f.planner(aliasAfter("to"))
		done := sendAndWait(t, f.h, f.conv, "Send 5 USDC to Zed on Sepolia.", "r")
		if ps := f.proposals(t); len(ps) != 0 || done.State != "answered" {
			t.Fatalf("unknown person produced proposals=%+v turn=%+v", ps, done)
		}
		steps, err := f.h.store.ListTurnSteps(t.Context(), done.TurnID)
		if err != nil || len(steps) < 2 || steps[1].Code != "recipient_untrusted" {
			t.Fatalf("unknown person steps = %+v, %v", steps, err)
		}
	})
}

// Recorded turns replay their stored bytes: no screen and no detector runs on them again,
// even when one would now change them (spec 12.1). Legacy messages without a turns row hold
// unscreened text, so they never reach the model.
func TestRecordedHistoryReplaysAsStoredWithoutScreenOrDetector(t *testing.T) {
	ctx := context.Background()
	f := newAliasFixture(t)
	for i, m := range []store.Message{
		{Role: store.RoleUser, TurnID: "legacy", Text: "Alice uses " + otherAddr.Checksum() + ", email alice@mail.test"},
		{Role: store.RoleAssistant, TurnID: "legacy", Text: "Noted, Alice."},
	} {
		m.ConversationID, m.Status, m.CreatedAtMs, m.UpdatedAtMs = f.conv, store.StatusComplete, int64(100+i), int64(100+i)
		if _, err := f.h.store.AppendMessage(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	// A recorded turn whose stored text the detector ("Will"), the reply screen (the unknown
	// [ADDR_9]) and the removed ENS rewrite (old-user.eth) would each change today.
	st, _ := f.h.store.GetSettings(ctx)
	mc, _ := f.h.store.GetModelConnection(ctx, st.DefaultModelID)
	const storedUser, storedReply = "ask old-user.eth about [ADDR_9]", "Will knows old-user.eth."
	if _, _, err := f.h.store.StartTurn(ctx, store.TurnStart{
		ConversationID: f.conv,
		Bind:           &store.ConversationBinding{ConnectionID: mc.ID, Fingerprint: computeDestinationFingerprint(mc.Adapter, mc.BaseURL, mc.ModelID), Label: "Local"},
		User:           store.Message{Role: store.RoleUser, TurnID: "turn-old", Text: "raw", Status: store.StatusComplete, CreatedAtMs: 102, UpdatedAtMs: 102},
		Assistant:      store.Message{Role: store.RoleAssistant, TurnID: "turn-old", Status: store.StatusStreaming, CreatedAtMs: 102, UpdatedAtMs: 102},
		Turn:           &store.NewTurn{ConfigHash: "h", ScreenedUserText: storedUser, Environment: "[Environment]\nwallet: none"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.h.store.FinishTurn(ctx, store.TurnFinish{TurnID: "turn-old", Text: storedReply, Status: store.StatusComplete, State: store.TurnAnswered, NowMs: 103}); err != nil {
		t.Fatal(err)
	}
	f.det.mu.Lock()
	seenBefore := len(f.det.seen)
	f.det.mu.Unlock()

	if done := sendAndWait(t, f.h, f.conv, "What did we discuss?", "now"); done.State == "failed" {
		t.Fatalf("turn = %+v", done)
	}
	msgs := chatMessages(t, f.llama.requests()[0])
	if len(msgs) < 3 || msgs[1] != "user:"+storedUser+"\n\n[Environment]\nwallet: none" || msgs[2] != "assistant:"+storedReply {
		t.Fatalf("recorded turn did not replay as stored:\n%s", strings.Join(msgs, "\n"))
	}
	for _, lit := range []string{"Alice", "alice@mail.test", otherAddr.Checksum()[2:], "Noted"} {
		if strings.Contains(f.llama.requests()[0], lit) {
			t.Errorf("legacy history carried %q to the model", lit)
		}
	}
	// The detector saw only the new message: never the recorded turn or the legacy text.
	f.det.mu.Lock()
	seen := append([]string(nil), f.det.seen[seenBefore:]...)
	f.det.mu.Unlock()
	if len(seen) == 0 || !strings.Contains(strings.Join(seen, "\n"), "What did we discuss?") {
		t.Fatalf("the detector never saw the new message: %q", seen)
	}
	for _, in := range seen {
		if strings.Contains(in, "Will") || strings.Contains(in, "old-user") || strings.Contains(in, "Alice") {
			t.Fatalf("the detector ran on history: %q", in)
		}
	}
}

func TestDetectorRequiredBlocksBeforeAnyModelRequest(t *testing.T) {
	ctx := context.Background()
	f := newAliasFixture(t)
	f.h.api.detectorOverride = nil
	// A hosted model always requires detection.
	det, required, closeFn, err := f.h.api.privacyDetector(ctx, true)
	if err != nil || det != nil || !required {
		t.Fatalf("hosted without detector = %v %v %v", det, required, err)
	}
	closeFn()
	if _, _, err := f.h.api.screenUserTurn(ctx, f.conv, 1, "Send 1 ETH to Alice", nil, nil, true); apiCode(err) != "detector_unavailable" {
		t.Fatalf("required detection without detector = %v", err)
	}
	// An enabled detector that does not answer blocks the loopback chat too.
	if err := f.h.secrets.Put(ctx, "0000000000000000000000000000000d", secretOf(strings.Repeat("ab", 32))); err != nil {
		t.Fatal(err)
	}
	if err := f.h.store.SetDetectorConfig(ctx, store.DetectorConfig{Mode: store.ModeOwn, LocalChats: true, Port: closedLoopbackPort(t), SecretRef: "0000000000000000000000000000000d", PairedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.h.api.SendChat(ctx, SendChatRequest{ConversationID: f.conv, Text: "Send 1 ETH to Alice", RequestID: "x"}); apiCode(err) != "detector_failed" {
		t.Fatalf("unreachable detector = %v", err)
	}
	if n := len(f.llama.requests()); n != 0 {
		t.Fatalf("model received %d requests with the detector down", n)
	}
	view, err := f.h.api.GetPrivacyDetector(ctx, GetPrivacyDetectorRequest{})
	if err != nil || view.State != "unreachable" {
		t.Fatalf("readiness = %+v %v", view, err)
	}
}

func TestContactRequiresNativeConfirmationAndRejectsLookalikes(t *testing.T) {
	ctx := context.Background()
	f := newAliasFixture(t)
	f.h.prompter.confirmAllow = false
	if _, err := f.h.api.AddContact(ctx, AddContactRequest{Label: "Alice", Address: aliceAddr.Checksum()}); err == nil {
		t.Fatal("contact saved without confirmation")
	}
	if !strings.Contains(f.h.prompter.lastConfirm().Message, aliceAddr.Checksum()) {
		t.Fatalf("confirmation did not show the full address: %+v", f.h.prompter.lastConfirm())
	}
	f.h.prompter.confirmAllow = true
	f.contact(t, "Alice", aliceAddr)
	look := aliceAddr
	look[10] ^= 0xff
	if _, err := f.h.api.AddContact(ctx, AddContactRequest{Label: "Alicia", Address: look.Checksum()}); err == nil {
		t.Fatal("lookalike contact saved")
	}
	if ok, err := f.h.api.contactStillBound(ctx, "missing", aliceAddr); err != nil || ok {
		t.Fatalf("missing contact still bound = %v %v", ok, err)
	}
}

var _ thread.Detector = (*lexiconDetector)(nil)

func secretOf(s string) *secrets.Secret { return secrets.New([]byte(s)) }

// A name next to a typed address binds nothing and saves no contact: no English linking
// word decides a recipient. The model drafts to the typed address handle, and only the
// contact tool, behind its dialog, saves a contact.
func TestNameWithTypedAddressSavesNoContact(t *testing.T) {
	ctx := context.Background()
	payee := core.Address{0x5e, 0x11}
	f := newAliasFixture(t)
	f.planner(func(u string) string { return regexp.MustCompile(`\[ADDR_[0-9]+\]`).FindString(u) })
	done := sendAndWait(t, f.h, f.conv, "Send 10 USDC to Alice whose address is "+payee.Checksum()+" on Sepolia.", "first")
	if p := f.proposal(t, done.TurnID); p.Kind != "admit" || p.Recipient != payee.Checksum() {
		t.Fatalf("proposal = %+v", p)
	}
	if cs, err := f.h.api.ListContacts(ctx, ListContactsRequest{}); err != nil || len(cs.Contacts) != 0 {
		t.Fatalf("contacts = %+v, %v", cs, err)
	}
	for _, rec := range turnsOf(t, f.h.store, f.conv)[0].AliasBindings {
		if rec.Bound != "" {
			t.Fatalf("the name was bound to %s", rec.Bound)
		}
	}
	f.assertWireClean(t, "Alice", payee.Checksum()[2:])
}

func TestEntityInventoryIsReadOnlyAndAUniquePrefixMatchBinds(t *testing.T) {
	ctx := context.Background()
	f := newAliasFixture(t)
	f.det.surfaces["Mom"] = vault.KindPerson
	f.contact(t, "Alice Smith", aliceAddr)
	f.contact(t, "Mom", anaisAddr)
	look := anaisAddr
	look[10] ^= 0xff
	coord, screened, err := f.h.api.screenUserTurn(ctx, f.conv, 1, "Send 3 USDC to Alice and 2 USDC to Mom at "+anaisAddr.Checksum()+", not "+look.Checksum()+", ref Q-2028-5125", nil, f.det, true)
	if err != nil {
		t.Fatal(err)
	}
	before := coord.Snapshot()
	contactsBefore, _ := f.h.api.ListContacts(ctx, ListContactsRequest{})
	inv, err := f.h.api.buildInventory(ctx, coord, screened)
	if err != nil {
		t.Fatal(err)
	}
	if after := coord.Snapshot(); len(after.Entries) != len(before.Entries) || after.NextSeq != before.NextSeq {
		t.Fatal("building the inventory changed the vault")
	}
	if after, _ := f.h.api.ListContacts(ctx, ListContactsRequest{}); len(after.Contacts) != len(contactsBefore.Contacts) {
		t.Fatal("building the inventory changed contacts")
	}
	// "Alice" starts the label of only one saved contact, so it is that contact and never an
	// unbound alias.
	for _, e := range inv.Aliases {
		if e.Norm == "alice" {
			t.Fatalf("a unique prefix match stayed an alias: %+v", e)
		}
	}
	// Unique saved contact "Mom" is emitted directly as [CONTACT_N] in inv.Addresses.
	var momTyped, lookalike AddressEntity
	for _, e := range inv.Addresses {
		switch e.Address {
		case anaisAddr:
			momTyped = e
		case look:
			lookalike = e
		}
	}
	if !strings.HasPrefix(momTyped.Handle, "[CONTACT_") || len(momTyped.Contacts) != 1 || len(lookalike.Lookalikes) != 1 || len(inv.Identifiers) != 1 {
		t.Fatalf("addresses = %+v identifiers = %v", inv.Addresses, inv.Identifiers)
	}
	// "Alice" with only "Alice Smith" saved binds to Alice Smith without a contact choice.
	f.planner(aliasAfter("to"))
	done := f.sendChosen(t, "Send 3 USDC to Alice on Sepolia.", "prefix")
	if p := f.proposal(t, done.TurnID); p.Kind != "admit" || p.Recipient != aliceAddr.Checksum() {
		t.Fatalf("alice proposal = %+v", p)
	}
	// A saved one-word label such as "Mom" emits [CONTACT_N] directly and binds through the contact path.
	// The model text opens with the event about the Alice draft, so read the handle after it.
	f.planner(func(u string) string { return aliasAfter("to")(u[strings.Index(u, "[/EVENT]"):]) })
	done = sendAndWait(t, f.h, f.conv, "Send 2 USDC to Mom on Sepolia.", "mom")
	if p := f.proposal(t, done.TurnID); p.Kind != "admit" || p.Recipient != anaisAddr.Checksum() {
		t.Fatalf("mom proposal = %+v", p)
	}
	f.assertWireClean(t, "Mom", "Alice")
}

// A saved contact whose label equals a token symbol or name must not hide the asset in the
// user's text when the detector is on. A label that is not a token is still masked.
func TestSavedLabelEqualToTokenDoesNotMaskTheAsset(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	for label, addr := range map[string]core.Address{"DAI": aliceAddr, "Dai Stablecoin": aikoAddr, "Mom": anaisAddr} {
		if _, err := h.api.AddContact(ctx, AddContactRequest{Label: label, Address: addr.Checksum()}); err != nil {
			t.Fatal(err)
		}
	}
	// The filter holds with the detector and without it, since labels mask user text either way.
	for _, detector := range []thread.Detector{&lexiconDetector{surfaces: map[string]vault.Kind{}}, nil} {
		for _, tc := range []struct{ text, want string }{
			{
				"Send 5 DAI to 0x52908400098527886E0F7030069857D2E4169EE7 on Anvil",
				"Send 5 DAI to [ADDR_1] on Anvil",
			},
			{"How much Dai Stablecoin do I hold?", "How much Dai Stablecoin do I hold?"},
			{"Send 5 DAI to Mom on Anvil", "Send 5 DAI to [CONTACT_1] on Anvil"},
			{"Send 5 dai to mom on Anvil", "Send 5 dai to [CONTACT_1] on Anvil"},
		} {
			_, res, err := h.api.screenUserTurnResult(ctx, newConversation(t, h), 1, tc.text, nil, detector, detector != nil)
			if err != nil || res.Text != tc.want {
				t.Errorf("detector %t: screened %q = %q, %v; want %q", detector != nil, tc.text, res.Text, err, tc.want)
			}
		}
	}
}
