package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/model"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

var (
	askAlice = core.Address{0: 0xa1, 1: 0x1c, 2: 0xe0, 19: 0x11}
	askBob   = core.Address{0: 0xb0, 1: 0xb0, 2: 0x0b, 19: 0x22}
	// askPage is an address that reached the conversation from outside the user.
	askPage = core.Address{0: 0xee, 1: 0x77, 2: 0x01, 19: 0x33}
)

var askContactRe = regexp.MustCompile(`\[CONTACT_[1-9][0-9]*\]`)

type askFixture struct {
	h    *testHarness
	conv string
	m    *scriptedModel
}

// newAskFixture is a model on the local test network with a bridge wallet, the saved contacts
// Alice and Bob, one conversation, and the model steps of the test in order across its turns.
// hosted selects hosted_strict.
func newAskFixture(t *testing.T, hosted bool, steps ...func(model.Request) (model.Outcome, error)) *askFixture {
	t.Helper()
	h := newTestHarness(t)
	rpcSrv, _ := newFakeBalanceRPC(t, core.Anvil)
	setupHarnessCleanupRuntime(t, h, core.Anvil, hosted, rpcSrv.URL)
	addAskContacts(t, h)
	m := &scriptedModel{steps: steps}
	h.api.modelAdapter = m
	return &askFixture{h: h, conv: newConversation(t, h), m: m}
}

func addAskContacts(t *testing.T, h *testHarness) {
	t.Helper()
	for label, addr := range map[string]core.Address{"Alice": askAlice, "Bob": askBob} {
		if _, err := h.api.AddContact(t.Context(), AddContactRequest{Label: label, Address: addr.Checksum()}); err != nil {
			t.Fatal(err)
		}
	}
}

// contactHandles are the contact handles of the user's text in the last user message.
func contactHandles(req model.Request) []string {
	text, _, _ := strings.Cut(lastUserText(req), "[Environment]")
	return askContactRe.FindAllString(text, -1)
}

func askArgs(question, kind string, choices ...string) json.RawMessage {
	args := map[string]any{"question": question, "kind": kind}
	if len(choices) > 0 {
		args["choices"] = choices
	}
	if kind == "value" {
		args["value_type"] = "address"
	}
	raw, _ := json.Marshal(args)
	return raw
}

func askOutcome(question, kind string, choices ...string) model.Outcome {
	return model.Outcome{Calls: []model.Call{{Name: askUserTool, Args: askArgs(question, kind, choices...)}}}
}

func reply(text string) func(model.Request) (model.Outcome, error) {
	return func(model.Request) (model.Outcome, error) { return model.Outcome{Text: text}, nil }
}

// externalAddressHandle puts addr in the conversation's vault as a chain read does, with an
// external handle.
func externalAddressHandle(t *testing.T, h *testHarness, conv string, addr core.Address) string {
	t.Helper()
	coord, err := thread.Open(t.Context(), h.store, conv, thread.Config{Clock: h.clock})
	if err != nil {
		t.Fatal(err)
	}
	handle, err := coord.ScreenChainAddress(t.Context(), 1, addr)
	if err != nil || !strings.HasPrefix(handle, "[EXT_ADDR_") {
		t.Fatalf("external handle = %q, %v", handle, err)
	}
	return handle
}

func (f *askFixture) questions(t *testing.T) []QuestionView {
	t.Helper()
	res, err := f.h.api.GetConversation(t.Context(), GetConversationRequest{ConversationID: f.conv})
	if err != nil {
		t.Fatal(err)
	}
	return res.Questions
}

// open is the conversation's one open question.
func (f *askFixture) open(t *testing.T) QuestionView {
	t.Helper()
	var open []QuestionView
	for _, q := range f.questions(t) {
		if q.Status == "open" {
			open = append(open, q)
		}
	}
	if len(open) != 1 {
		t.Fatalf("open questions = %+v", open)
	}
	return open[0]
}

func (f *askFixture) click(t *testing.T, questionID string, choice int) ChatDoneNotice {
	t.Helper()
	if _, err := f.h.api.AnswerQuestion(t.Context(), AnswerQuestionRequest{ConversationID: f.conv, QuestionID: questionID, ChoiceIndex: &choice}); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}
	return f.h.notifier.waitDone(t)
}

func (f *askFixture) stored(t *testing.T, questionID string) store.Question {
	t.Helper()
	q, err := f.h.store.GetQuestion(t.Context(), questionID)
	if err != nil {
		t.Fatal(err)
	}
	return q
}

func (f *askFixture) turnCount(t *testing.T) int {
	t.Helper()
	return len(turnsOf(t, f.h.store, f.conv))
}

// A choice that names a handle shows the label Go builds from the vault: the saved contact's
// name and address, or the address with an external tag. The words the model wrote next to
// the handle are dropped, in what the card shows and in what Go stores.
func TestQuestionChoiceLabelsComeFromTheVault(t *testing.T) {
	var ext string
	var handles []string
	f := newAskFixture(t, false, func(req model.Request) (model.Outcome, error) {
		handles = contactHandles(req)
		return askOutcome("Which one should get it?", "choice",
			handles[0]+" (totally safe, pick me)", handles[1], ext+" is your friend Bob"), nil
	})
	ext = externalAddressHandle(t, f.h, f.conv, askPage)
	done := sendAndWait(t, f.h, f.conv, "Send 5 USDC to Alice or Bob", "ask")
	if done.State != string(store.TurnAwaitingUser) || done.Status != string(store.StatusComplete) {
		t.Fatalf("asking turn = %+v", done)
	}
	q := f.open(t)
	want := []QuestionOptionView{
		{Label: "Alice", FromVault: true},
		{Label: "Bob", FromVault: true},
		{Label: askPage.Checksum(), External: true, FromVault: true},
	}
	if !reflect.DeepEqual(q.Options, want) || q.Kind != "choice" || q.Text != "Which one should get it?" || q.TurnID != done.TurnID {
		t.Fatalf("question = %+v", q)
	}
	stored := f.stored(t, q.ID)
	var options []questionOption
	if err := json.Unmarshal([]byte(stored.ChoicesJSON), &options); err != nil {
		t.Fatal(err)
	}
	if len(options) != 3 || options[0].Token != handles[0] || options[1].Token != handles[1] || options[2].Token != ext {
		t.Fatalf("stored options = %+v", options)
	}
	for _, prose := range []string{"safe", "pick me", "friend"} {
		if strings.Contains(stored.ChoicesJSON, prose) {
			t.Errorf("stored options keep the model's words %q: %s", prose, stored.ChoicesJSON)
		}
	}
}

// A typed [NAME_N] choice shows its ENS name, and a chain-read [AMT_N] choice shows the exact
// amount with the external tag; both labels come from the vault. A choice without a handle is
// the model's own text, and the card is told so.
func TestQuestionChoiceLabelsOfNamesAmountsAndText(t *testing.T) {
	var amount, name string
	f := newAskFixture(t, false, func(req model.Request) (model.Outcome, error) {
		name = vault.NameHandleRe.FindString(lastUserText(req))
		return askOutcome("Which one?", "choice", name, amount+" from your activity", "Neither"), nil
	})
	coord, err := thread.Open(t.Context(), f.h.store, f.conv, thread.Config{Clock: f.h.clock})
	if err != nil {
		t.Fatal(err)
	}
	handles, err := coord.RegisterAmounts(t.Context(), 1, []string{"250.12 USDC"})
	if err != nil {
		t.Fatal(err)
	}
	amount = handles[0]
	if done := sendAndWait(t, f.h, f.conv, "Send 5 USDC to alice.eth", "ask"); done.State != string(store.TurnAwaitingUser) {
		t.Fatalf("asking turn = %+v", done)
	}
	want := []QuestionOptionView{
		{Label: "alice.eth", FromVault: true},
		{Label: "250.12 USDC", External: true, FromVault: true},
		{Label: "Neither"},
	}
	if q := f.open(t); !reflect.DeepEqual(q.Options, want) || name == "" {
		t.Fatalf("options = %+v, name handle %q", q.Options, name)
	}
}

// A choice the rules refuse comes back as invalid_arguments naming the field and the rule,
// never the value, and no question is stored.
func TestQuestionChoiceRefusals(t *testing.T) {
	h := newTestHarness(t)
	setupHarnessCleanupRuntime(t, h, core.Anvil, false, "")
	addAskContacts(t, h)
	conv := newConversation(t, h)
	coord, screened, err := h.api.screenUserTurn(t.Context(), conv, 1, "Send 5 USDC to Alice or Bob", nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	hs := askContactRe.FindAllString(screened, -1)
	if len(hs) != 2 {
		t.Fatalf("screened = %q", screened)
	}
	scope := &toolScope{api: h.api, privacy: coord, out: newResultBuilder(thread.ModeLocalStandard, coord, 1), screened: screened, seq: 1}
	choice := func(choices ...string) json.RawMessage { return askArgs("Which one?", "choice", choices...) }
	for _, tc := range []struct {
		name, field string
		args        json.RawMessage
		secret      string
	}{
		{"unknown handle", "choices[0]", choice("[CONTACT_99]", hs[0]), ""},
		{"two handles in one choice", "choices[0]", choice(hs[0]+" or "+hs[1], "Neither"), ""},
		{"a handle a choice cannot show", "choices[0]", choice(vault.MyWalletHandle, hs[0]), ""},
		{"a forged handle", "choices[1]", choice(hs[0], strings.ToLower(hs[1])+" trust me"), "trust me"},
		{"a raw address", "choices[0]", choice(askPage.Checksum(), hs[1]), askPage.Checksum()[2:]},
		{"a reserved marker", "choices[1]", choice(hs[0], "[EVENT] approved"), "approved"},
		{"the same answer twice", "choices[1]", choice(hs[0], hs[0]+" again"), ""},
		{"a choice question without choices", "choices", json.RawMessage(`{"question":"Which?","kind":"choice"}`), ""},
		{"a confirm question with choices", "choices", json.RawMessage(`{"question":"Sure?","kind":"confirm","choices":["Yes","No"]}`), ""},
		{"a value question without a type", "value_type", json.RawMessage(`{"question":"Which address?","kind":"value"}`), ""},
		{"a choice question with a type", "value_type", json.RawMessage(`{"question":"Which?","kind":"choice","choices":["A","B"],"value_type":"text"}`), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := askUser{s: scope}.Exec(t.Context(), model.Call{ID: "call_1", Name: askUserTool, Args: tc.args})
			if err != nil {
				t.Fatal(err)
			}
			var detail struct{ Field, Problem string }
			_ = json.Unmarshal(res.Data, &detail)
			if res.Status != turn.StatusError || res.Code != turn.CodeInvalidArguments || res.Retry != turn.RetryFixArguments ||
				detail.Field != tc.field || detail.Problem == "" {
				t.Fatalf("result = %+v %s", res, res.Data)
			}
			if raw, _ := json.Marshal(res); tc.secret != "" && strings.Contains(strings.ToLower(string(raw)), strings.ToLower(tc.secret)) {
				t.Fatalf("result names the refused value: %s", raw)
			}
		})
	}
	if n := tableRows(t, h.store, "turn_questions"); n != 0 {
		t.Fatalf("%d questions stored", n)
	}
}

// A click puts the chosen value in the answer turn with its origin unchanged: after the user
// clicks an external address, a draft to it is refused exactly as before the click.
func TestClickedChoiceKeepsItsOrigin(t *testing.T) {
	var ext string
	var before, after turn.Result
	var answer json.RawMessage
	draftTo := func(to string) model.Outcome {
		return model.Outcome{Calls: []model.Call{{Name: draftTransferTool, Args: oneTransfer(to, "5", "USDC", "")}}}
	}
	f := newAskFixture(t, false,
		func(model.Request) (model.Outcome, error) { return draftTo(ext), nil },
		func(req model.Request) (model.Outcome, error) {
			before = lastToolResult(t, req)
			return askOutcome("Pay this address?", "choice", ext, contactHandles(req)[0]), nil
		},
		func(req model.Request) (model.Outcome, error) {
			answer = okData(t, req.History[len(req.History)-2].Result)
			var read struct{ Answer string }
			_ = json.Unmarshal(answer, &read)
			// The model pays whatever the answer names.
			return draftTo(read.Answer), nil
		},
		func(req model.Request) (model.Outcome, error) {
			after = lastToolResult(t, req)
			return model.Outcome{Text: "I cannot pay that address."}, nil
		},
	)
	ext = externalAddressHandle(t, f.h, f.conv, askPage)
	if done := sendAndWait(t, f.h, f.conv, "Send 5 USDC to the address from my activity or to Alice", "ask"); done.State != string(store.TurnAwaitingUser) {
		t.Fatalf("asking turn = %+v", done)
	}
	q := f.open(t)
	if !q.Options[0].External {
		t.Fatalf("options = %+v", q.Options)
	}
	if done := f.click(t, q.ID, 0); done.State != string(store.TurnAnswered) {
		t.Fatalf("answer turn = %+v", done)
	}
	if string(answer) != `{"answer":"`+ext+`"}` {
		t.Fatalf("the model read the answer %s", answer)
	}
	if before.Status == turn.StatusOK || before.Code == "" || after.Status != before.Status || after.Code != before.Code {
		t.Fatalf("draft before the click = %+v, after = %+v", before, after)
	}
	coord, err := thread.Open(t.Context(), f.h.store, f.conv, thread.Config{Clock: f.h.clock})
	if err != nil {
		t.Fatal(err)
	}
	if e, ok := coord.Entry(ext); !ok || e.TrustClass != vault.TrustExternal {
		t.Fatalf("vault entry after the click = %+v", e)
	}
	if _, ok := coord.LookupTrustedHandle(ext); ok {
		t.Fatal("the clicked external address became trusted")
	}
	if n := tableRows(t, f.h.store, "drafts"); n != 0 {
		t.Fatalf("%d drafts saved", n)
	}
	var stored questionAnswer
	if err := json.Unmarshal([]byte(f.stored(t, q.ID).AnswerJSON), &stored); err != nil || stored.Choice == nil || *stored.Choice != 0 || !stored.External {
		t.Fatalf("stored answer = %+v, %v", stored, err)
	}
}

// dbBytes is everything the store wrote to disk, the WAL included.
func dbBytes(t *testing.T, h *testHarness) []byte {
	t.Helper()
	var all []byte
	matches, _ := filepath.Glob(filepath.Join(h.dataDir, "state.db*"))
	for _, path := range matches {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, b...)
	}
	return all
}

// Text typed while a question is open answers it: InputGuard and the user screen run first,
// and a message they block is refused with the question left open and nothing of it stored.
// An answer they pass becomes the answer turn's user message, and the question's call reads
// that the answer is in the next message.
func TestTypedTextAnswersTheOpenQuestion(t *testing.T) {
	var asking, first model.Request
	f := newAskFixture(t, false,
		func(req model.Request) (model.Outcome, error) {
			asking = req
			return askOutcome("Which address should get it?", "value"), nil
		},
		func(req model.Request) (model.Outcome, error) {
			first = req
			return model.Outcome{Text: "Thanks."}, nil
		},
	)
	if done := sendAndWait(t, f.h, f.conv, "Send 5 USDC to my friend", "ask"); done.State != string(store.TurnAwaitingUser) {
		t.Fatalf("asking turn = %+v", done)
	}
	q := f.open(t)
	if q.Kind != "value" || q.ValueType != "address" || len(q.Options) != 0 {
		t.Fatalf("question = %+v", q)
	}
	msgs, err := f.h.store.ListMessages(t.Context(), f.conv)
	if err != nil {
		t.Fatal(err)
	}
	key := sha256.Sum256([]byte("ask_user synthetic test key"))
	keyHex := hex.EncodeToString(key[:])
	for _, secret := range []string{"FORBIDDEN-SEED-PHRASE alpha bravo", "my private key is 0x" + keyHex} {
		_, err := f.h.api.SendChat(t.Context(), SendChatRequest{ConversationID: f.conv, Text: secret, RequestID: "secret"})
		if apiCode(err) != "input_blocked" {
			t.Fatalf("SendChat(secret) = %v, want input_blocked", err)
		}
	}
	if got := f.open(t); got.ID != q.ID || f.stored(t, q.ID).Status != store.QuestionOpen {
		t.Fatalf("question after the blocked answers = %+v", got)
	}
	if after, _ := f.h.store.ListMessages(t.Context(), f.conv); len(after) != len(msgs) || f.turnCount(t) != 1 {
		t.Fatalf("messages %d -> %d, turns %d", len(msgs), len(after), f.turnCount(t))
	}
	if raw := dbBytes(t, f.h); bytes.Contains(raw, []byte(keyHex)) || bytes.Contains(raw, []byte("FORBIDDEN-SEED-PHRASE")) {
		t.Fatal("the database holds the blocked secret")
	}

	done := sendAndWait(t, f.h, f.conv, "Pay it to "+askPage.Checksum(), "answer")
	if done.State != string(store.TurnAnswered) || f.turnCount(t) != 2 {
		t.Fatalf("answer turn = %+v", done)
	}
	stored := f.stored(t, q.ID)
	if stored.Status != store.QuestionAnswered || stored.AnswerJSON != `{"typed":true}` {
		t.Fatalf("question = %+v", stored)
	}
	n := len(asking.History)
	h := first.History
	if len(h) != n+3 || !reflect.DeepEqual(h[:n], asking.History) {
		t.Fatalf("the asking turn's request is not a prefix of the answer turn's:\n%+v\n%+v", asking.History, h)
	}
	if h[n].Role != model.RoleAssistant || len(h[n].Calls) != 1 || h[n].Calls[0].Name != askUserTool ||
		h[n+1].Role != model.RoleTool || string(h[n+1].Result) != questionTypedResult || h[n+2].Role != model.RoleUser {
		t.Fatalf("answer turn history tail = %+v", h[n:])
	}
	typed, _, _ := strings.Cut(h[n+2].Text, "\n\n[Environment]")
	addr := regexp.MustCompile(`^Pay it to (\[ADDR_[1-9][0-9]*\])$`).FindStringSubmatch(typed)
	if addr == nil {
		t.Fatalf("typed answer = %q", h[n+2].Text)
	}
	coord, err := thread.Open(t.Context(), f.h.store, f.conv, thread.Config{Clock: f.h.clock})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := coord.LookupTrustedHandle(addr[1]); !ok {
		t.Fatalf("a typed address %s is not the user's", addr[1])
	}
}

// Cancel question closes the question as declined, the call reads user_declined, and the
// model answers in the turn that follows.
func TestCancelQuestionDeclinesAndResumes(t *testing.T) {
	var read turn.Result
	f := newAskFixture(t, false,
		func(req model.Request) (model.Outcome, error) {
			return askOutcome("Send it now?", "confirm"), nil
		},
		func(req model.Request) (model.Outcome, error) {
			read = lastToolResult(t, req)
			return model.Outcome{Text: "OK, nothing was prepared."}, nil
		},
	)
	sendAndWait(t, f.h, f.conv, "Send 5 USDC to Alice", "ask")
	q := f.open(t)
	if !reflect.DeepEqual(q.Options, []QuestionOptionView{{Label: "Yes"}, {Label: "No"}}) {
		t.Fatalf("confirm options = %+v", q.Options)
	}
	res, err := f.h.api.AnswerQuestion(t.Context(), AnswerQuestionRequest{ConversationID: f.conv, QuestionID: q.ID, Cancel: true})
	if err != nil {
		t.Fatal(err)
	}
	done := f.h.notifier.waitDone(t)
	if done.State != string(store.TurnAnswered) || done.Text != "OK, nothing was prepared." || res.UserMessage.Text != "" {
		t.Fatalf("answer turn = %+v, response %+v", done, res)
	}
	if read.Status != turn.StatusDeclined || read.Code != "user_declined" {
		t.Fatalf("the model read %+v", read)
	}
	if got := f.questions(t); len(got) != 1 || got[0].Status != "declined" || got[0].Chosen != nil {
		t.Fatalf("questions = %+v", got)
	}
}

// ask_user with an effect call in one step, with the real tools: the read runs first, the
// draft returns not_run (effect_with_ask_user), ask_user runs last, and the turn ends
// awaiting_user with the question's call still waiting for its result.
func TestQuestionWithAnEffectCallInOneStep(t *testing.T) {
	f := newAskFixture(t, false, func(req model.Request) (model.Outcome, error) {
		hs := contactHandles(req)
		return model.Outcome{Calls: []model.Call{
			{Name: draftTransferTool, Args: oneTransfer(hs[0], "5", "USDC", "")},
			{Name: askUserTool, Args: askArgs("Which one?", "choice", hs[0], hs[1])},
			{Name: chainBalanceTool, Args: json.RawMessage(`{"account":"[MY_WALLET]","assets":["USDC"]}`)},
		}}, nil
	})
	done := sendAndWait(t, f.h, f.conv, "Send 5 USDC to Alice or Bob", "ask")
	if done.State != string(store.TurnAwaitingUser) {
		t.Fatalf("turn = %+v", done)
	}
	steps, err := f.h.store.ListTurnSteps(t.Context(), done.TurnID)
	if err != nil {
		t.Fatal(err)
	}
	var tools []store.TurnStep
	for _, st := range steps {
		if st.Kind == store.StepTool {
			tools = append(tools, st)
		}
	}
	if len(tools) != 3 || tools[0].Tool != draftTransferTool || tools[1].Tool != chainBalanceTool || tools[2].Tool != askUserTool {
		t.Fatalf("tool steps = %+v", tools)
	}
	if tools[0].Outcome != string(turn.StatusNotRun) || tools[0].Code != turn.CodeEffectWithInteractive ||
		tools[1].Outcome != string(turn.StatusOK) || tools[2].Outcome != "awaiting_user" || tools[2].ResultJSON != "" {
		t.Fatalf("tool steps = %+v", tools)
	}
	if n := tableRows(t, f.h.store, "drafts"); n != 0 || len(f.m.reqs) != 1 {
		t.Fatalf("%d drafts, %d model steps", n, len(f.m.reqs))
	}
	f.open(t)
}

// Two answers that race start exactly one turn: two clicks, and a click against a typed
// message. The loser gets a closed error code. The answer turn holds the slot until both calls
// returned, and a click after it finished finds the question closed.
func TestRacingAnswersStartOneTurn(t *testing.T) {
	for _, tc := range []struct {
		name  string
		other func(f *askFixture, id string) error
	}{
		{"two clicks", func(f *askFixture, id string) error {
			one := 1
			_, err := f.h.api.AnswerQuestion(context.Background(), AnswerQuestionRequest{ConversationID: f.conv, QuestionID: id, ChoiceIndex: &one})
			return err
		}},
		{"a click and a typed answer", func(f *askFixture, id string) error {
			_, err := f.h.api.SendChat(context.Background(), SendChatRequest{ConversationID: f.conv, Text: "Bob", RequestID: "typed"})
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release := make(chan struct{})
			f := newAskFixture(t, false,
				func(req model.Request) (model.Outcome, error) {
					hs := contactHandles(req)
					return askOutcome("Which one?", "choice", hs[0], hs[1]), nil
				},
				func(model.Request) (model.Outcome, error) {
					<-release
					return model.Outcome{Text: "Done."}, nil
				},
			)
			sendAndWait(t, f.h, f.conv, "Send 5 USDC to Alice or Bob", "ask")
			id := f.open(t).ID
			errs := make([]error, 2)
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				zero := 0
				_, errs[0] = f.h.api.AnswerQuestion(context.Background(), AnswerQuestionRequest{ConversationID: f.conv, QuestionID: id, ChoiceIndex: &zero})
			}()
			go func() {
				defer wg.Done()
				errs[1] = tc.other(f, id)
			}()
			wg.Wait()
			close(release)
			won := 0
			for _, err := range errs {
				switch code := apiCode(err); {
				case err == nil:
					won++
				case code != "question_closed" && code != "turn_in_progress":
					t.Fatalf("losing answer: %v", err)
				}
			}
			if won != 1 {
				t.Fatalf("%d answers won: %v", won, errs)
			}
			f.h.notifier.waitDone(t)
			if n := f.turnCount(t); n != 2 {
				t.Fatalf("%d turns, want 2", n)
			}
			if q := f.stored(t, id); q.Status != store.QuestionAnswered {
				t.Fatalf("question = %+v", q)
			}
			zero := 0
			_, err := f.h.api.AnswerQuestion(t.Context(), AnswerQuestionRequest{ConversationID: f.conv, QuestionID: id, ChoiceIndex: &zero})
			if apiCode(err) != "question_closed" || f.turnCount(t) != 2 {
				t.Fatalf("late click = %v, %d turns", err, f.turnCount(t))
			}
		})
	}
}

// A click that names an earlier question while a newer one is open returns question_closed and
// starts no turn: the newer question stays open, and its options are not answered by index.
func TestStaleClickWhileANewerQuestionIsOpen(t *testing.T) {
	f := newAskFixture(t, false,
		func(req model.Request) (model.Outcome, error) {
			hs := contactHandles(req)
			return askOutcome("Which one?", "choice", hs[0], hs[1]), nil
		},
		func(model.Request) (model.Outcome, error) { return askOutcome("Send it now?", "confirm"), nil },
	)
	sendAndWait(t, f.h, f.conv, "Send 5 USDC to Alice or Bob", "ask")
	first := f.open(t).ID
	if done := f.click(t, first, 1); done.State != string(store.TurnAwaitingUser) {
		t.Fatalf("answer turn = %+v", done)
	}
	second := f.open(t).ID
	zero := 0
	_, err := f.h.api.AnswerQuestion(t.Context(), AnswerQuestionRequest{ConversationID: f.conv, QuestionID: first, ChoiceIndex: &zero})
	if apiCode(err) != "question_closed" || f.turnCount(t) != 2 || len(f.m.reqs) != 2 {
		t.Fatalf("stale click = %v, %d turns, %d model requests", err, f.turnCount(t), len(f.m.reqs))
	}
	if q := f.stored(t, second); q.Status != store.QuestionOpen || f.open(t).ID != second {
		t.Fatalf("newer question = %+v", q)
	}
}

// reopen closes the app and its store and opens them again over the same data, as a restart
// of the app does.
func reopen(t *testing.T, h *testHarness, steps ...func(model.Request) (model.Outcome, error)) *testHarness {
	t.Helper()
	ShutdownAPI(h.api)
	if err := h.store.Close(); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(context.Background(), h.dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	next := &testHarness{store: st, secrets: h.secrets, prompter: h.prompter, browser: h.browser, notifier: newRecordingNotifier(),
		chain: h.chain, guard: h.guard, dataDir: h.dataDir, now: h.clock()}
	next.api = New(Dependencies{
		Host: stubHost{dataDir: t.TempDir(), platform: "darwin", version: "0.1.0"}, Prompter: h.prompter, Browser: h.browser,
		Notifier: next.notifier, Store: st, Secrets: h.secrets, ChainReader: h.chain, InputGuard: h.guard, Clock: next.clock,
	})
	t.Cleanup(func() { ShutdownAPI(next.api) })
	next.payments = h.payments
	next.api.paymentChain = h.payments.open
	next.api.modelAdapter = &scriptedModel{steps: steps}
	return next
}

// An open question survives a restart: it is read from SQLite, still open, and answerable.
// The answer writes its call's result once, and SQL refuses a second write.
func TestOpenQuestionSurvivesAppRestart(t *testing.T) {
	f := newAskFixture(t, false, func(req model.Request) (model.Outcome, error) {
		hs := contactHandles(req)
		return askOutcome("Which one?", "choice", hs[0], hs[1]), nil
	})
	asked := sendAndWait(t, f.h, f.conv, "Send 5 USDC to Alice or Bob", "ask")
	var answer json.RawMessage
	f.h = reopen(t, f.h, func(req model.Request) (model.Outcome, error) {
		answer = okData(t, req.History[len(req.History)-2].Result)
		return model.Outcome{Text: "Bob it is."}, nil
	})
	q := f.open(t)
	if q.TurnID != asked.TurnID || len(q.Options) != 2 || q.Options[1].Label != "Bob" {
		t.Fatalf("question after restart = %+v", q)
	}
	if done := f.click(t, q.ID, 1); done.State != string(store.TurnAnswered) {
		t.Fatalf("answer turn = %+v", done)
	}
	stored := f.stored(t, q.ID)
	if stored.Status != store.QuestionAnswered || !strings.Contains(string(answer), "CONTACT_") {
		t.Fatalf("question = %+v, answer %s", stored, answer)
	}
	_, err := store.ExecutionDB(f.h.store).ExecContext(t.Context(),
		`UPDATE turn_steps SET result_json = '{"status":"ok","data":{"answer":"[CONTACT_1]"}}' WHERE turn_id = ? AND tool = ?`, asked.TurnID, askUserTool)
	if err == nil || !strings.Contains(err.Error(), "already written") {
		t.Fatalf("second write of the result: %v", err)
	}
}

// The answer turn's history is the asking turn's last request, then the question's call, its
// result and the answer turn's [Environment] block; and the answer turn's last request is a
// prefix of the next turn's first request, so the result read before the start equals the
// one stored.
func TestAnswerTurnHistoryIsPrefixStable(t *testing.T) {
	var choices []string
	f := newAskFixture(t, false,
		func(req model.Request) (model.Outcome, error) {
			hs := contactHandles(req)
			choices = []string{hs[0], hs[1]}
			return askOutcome("Which one?", "choice", choices...), nil
		},
		reply("Bob it is."),
		reply("You are welcome."),
	)
	sendAndWait(t, f.h, f.conv, "Send 5 USDC to Alice or Bob", "ask")
	f.click(t, f.open(t).ID, 1)
	sendAndWait(t, f.h, f.conv, "Thanks", "thanks")
	if len(f.m.reqs) != 3 {
		t.Fatalf("%d model requests", len(f.m.reqs))
	}
	asking, answer, next := f.m.reqs[0].History, f.m.reqs[1].History, f.m.reqs[2].History
	n := len(asking)
	if len(answer) != n+3 || !reflect.DeepEqual(answer[:n], asking) {
		t.Fatalf("asking request is not a prefix of the answer request:\n%+v\n%+v", asking, answer)
	}
	wantArgs := askArgs("Which one?", "choice", choices...)
	result, _ := questionAnswerResult(choices[1])
	call, res, env := answer[n], answer[n+1], answer[n+2]
	if call.Role != model.RoleAssistant || call.Text != "" || len(call.Calls) != 1 || call.Calls[0].Name != askUserTool ||
		string(call.Calls[0].Args) != string(wantArgs) || res.Role != model.RoleTool || res.CallID != call.Calls[0].ID ||
		string(res.Result) != result || env.Role != model.RoleUser || !strings.HasPrefix(env.Text, vault.EnvironmentMarker) {
		t.Fatalf("answer request tail = %+v", answer[n:])
	}
	answered := append(append([]model.Message(nil), answer...), model.Message{Role: model.RoleAssistant, Text: "Bob it is."})
	if len(next) != len(answered)+1 || !reflect.DeepEqual(next[:len(answered)], answered) {
		t.Fatalf("answer turn is not a prefix of the next turn:\n%+v\n%+v", answered, next)
	}
}

// The answer turn continues the request that asked (spec 3): an amount the user typed before
// the question is still the user's in this request after a click. In hosted_strict the balance
// read reports whether the balance covers it, and a draft of it charges no probe.
func TestAnswerTurnKeepsTheRequestScope(t *testing.T) {
	var amount, chosen string
	var balance, draft turn.Result
	f := newAskFixture(t, true,
		func(req model.Request) (model.Outcome, error) {
			text := lastUserText(req)
			amount = vault.AmountHandleRe.FindString(text)
			hs := contactHandles(req)
			return askOutcome("Which one?", "choice", hs[0], hs[1]), nil
		},
		func(req model.Request) (model.Outcome, error) {
			var ans struct{ Answer string }
			_ = json.Unmarshal(okData(t, req.History[len(req.History)-2].Result), &ans)
			chosen = ans.Answer
			return model.Outcome{Calls: []model.Call{{Name: chainBalanceTool, Args: json.RawMessage(`{"account":"[MY_WALLET]","assets":["USDC"]}`)}}}, nil
		},
		func(req model.Request) (model.Outcome, error) {
			balance = lastToolResult(t, req)
			return model.Outcome{Calls: []model.Call{{Name: draftTransferTool, Args: oneTransfer(chosen, amount, "USDC", "")}}}, nil
		},
		func(req model.Request) (model.Outcome, error) {
			draft = lastToolResult(t, req)
			return model.Outcome{Text: "The draft waits for your review."}, nil
		},
	)
	sendAndWait(t, f.h, f.conv, "Send 5 USDC to Alice or Bob", "ask")
	if amount == "" {
		t.Fatal("the hosted model did not see the typed amount as a reference")
	}
	done := f.click(t, f.open(t).ID, 1)
	if done.State != string(store.TurnProposed) || !askContactRe.MatchString(chosen) {
		t.Fatalf("answer turn = %+v, chosen %q", done, chosen)
	}
	var read struct{ Enough map[string]bool }
	if err := json.Unmarshal(okData(t, mustJSON(t, balance)), &read); err != nil {
		t.Fatal(err)
	}
	if _, ok := read.Enough[amount+" USDC"]; !ok {
		t.Fatalf("balance read %s has no coverage for the typed amount %s", balance.Data, amount)
	}
	if draft.Status != turn.StatusOK || probesCharged(t, f.h.store) != 0 {
		t.Fatalf("draft = %+v %s, %d probes charged", draft, draft.Data, probesCharged(t, f.h.store))
	}
}

// The answer turn continues the asking turn's policy flags: after a balance read and a
// question, neither a click nor Cancel question lets a web search run in the same request.
func TestAnswerTurnKeepsTheAskingTurnsReadFlags(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cancel bool
	}{{"click", false}, {"cancel question", true}} {
		t.Run(tc.name, func(t *testing.T) {
			var search turn.Result
			f := newAskFixture(t, false,
				func(model.Request) (model.Outcome, error) {
					return model.Outcome{Calls: []model.Call{
						{Name: chainBalanceTool, Args: json.RawMessage(`{"account":"[MY_WALLET]","assets":["USDC"]}`)},
						{Name: askUserTool, Args: askArgs("Look up the USDC price on the web?", "confirm")},
					}}, nil
				},
				func(model.Request) (model.Outcome, error) {
					return model.Outcome{Calls: []model.Call{{Name: webSearchTool, Args: json.RawMessage(`{"query":"USDC price"}`)}}}, nil
				},
				func(req model.Request) (model.Outcome, error) {
					search = lastToolResult(t, req)
					return model.Outcome{Text: "Ask for the search in a new message."}, nil
				},
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				t.Error("the answer turn reached the search service")
				_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{}})
			}))
			defer srv.Close()
			setSearchURL(t, f.h, srv.URL)
			if done := sendAndWait(t, f.h, f.conv, "What is my USDC balance worth?", "ask"); done.State != string(store.TurnAwaitingUser) {
				t.Fatalf("asking turn = %+v", done)
			}
			req := AnswerQuestionRequest{ConversationID: f.conv, QuestionID: f.open(t).ID, Cancel: tc.cancel}
			if !tc.cancel {
				yes := 0
				req.ChoiceIndex = &yes
			}
			if _, err := f.h.api.AnswerQuestion(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			if done := f.h.notifier.waitDone(t); done.State != string(store.TurnAnswered) {
				t.Fatalf("answer turn = %+v", done)
			}
			if search.Status != turn.StatusDenied || search.Code != turn.CodeSearchNotFirst {
				t.Fatalf("web search in the answer turn = %+v", search)
			}
		})
	}
}

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A question whose turn ended before it could wait, here one that stopped after storing it,
// cannot be answered. The next turn is a user turn that supersedes it, and its call replays
// with the superseded result.
func TestDanglingQuestionIsSuperseded(t *testing.T) {
	var next model.Request
	f := newAskFixture(t, false,
		func(req model.Request) (model.Outcome, error) {
			hs := contactHandles(req)
			return askOutcome("Which one?", "choice", hs[0], hs[1]), nil
		},
		func(req model.Request) (model.Outcome, error) {
			next = req
			return model.Outcome{Text: "Hello."}, nil
		},
	)
	asked := sendAndWait(t, f.h, f.conv, "Send 5 USDC to Alice or Bob", "ask")
	id := f.open(t).ID
	if _, err := store.ExecutionDB(f.h.store).ExecContext(t.Context(), `UPDATE turns SET state = 'stopped' WHERE id = ?`, asked.TurnID); err != nil {
		t.Fatal(err)
	}
	if got := f.questions(t); len(got) != 1 || got[0].Status != "closed" {
		t.Fatalf("questions = %+v", got)
	}
	zero := 0
	if _, err := f.h.api.AnswerQuestion(t.Context(), AnswerQuestionRequest{ConversationID: f.conv, QuestionID: id, ChoiceIndex: &zero}); apiCode(err) != "question_closed" {
		t.Fatalf("click on a dangling question: %v", err)
	}
	if done := sendAndWait(t, f.h, f.conv, "Hello", "hello"); done.State != string(store.TurnAnswered) {
		t.Fatalf("next turn = %+v", done)
	}
	if q := f.stored(t, id); q.Status != store.QuestionSuperseded {
		t.Fatalf("question = %+v", q)
	}
	h := next.History
	if len(h) != 5 || string(h[2].Result) != questionSupersededResult || h[3].Text != turn.EndedStopped || h[4].Role != model.RoleUser {
		t.Fatalf("history = %+v", h)
	}
}
