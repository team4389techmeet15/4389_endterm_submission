package store

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

const (
	answerResult     = `{"status":"ok","data":{"answer":"[CONTACT_2]"}}`
	supersededResult = `{"status":"error","code":"question_superseded"}`
)

// askingTurn starts turn id in conv, records its ask_user call step with no result, stores
// the open question q_<id>, and finishes the turn in state.
func askingTurn(t *testing.T, s *Store, conv, id string, state TurnState) Question {
	t.Helper()
	ctx := context.Background()
	draftTurn(t, s, conv, id)
	step := TurnStep{N: 1, Kind: StepTool, Tool: "ask_user", CallID: "call_1", ArgsJSON: `{}`, StartedMs: 11}
	if err := s.AppendStep(ctx, id, step); err != nil {
		t.Fatal(err)
	}
	q := Question{ID: "q_" + id, ConversationID: conv, TurnID: id, CallID: "call_1", Kind: QuestionChoice,
		Text: "Which one?", ChoicesJSON: `[{"token":"[CONTACT_1]","label":"Alice"}]`, CreatedAtMs: 12}
	if err := s.InsertQuestion(ctx, q, supersededResult); err != nil {
		t.Fatal(err)
	}
	step.Outcome, step.EndedMs = "awaiting_user", 13
	if err := s.FinishStep(ctx, id, step); err != nil {
		t.Fatal(err)
	}
	finishDraftTurn(t, s, id, state, false)
	got, err := s.GetQuestion(ctx, q.ID)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// answerStart is the start of turn id that closes question with c.
func answerStart(conv, id string, c QuestionClose) TurnStart {
	return TurnStart{
		ConversationID: conv,
		User:           Message{Role: RoleUser, TurnID: id, Status: StatusComplete, CreatedAtMs: 30, UpdatedAtMs: 30},
		Assistant:      Message{Role: RoleAssistant, TurnID: id, Status: StatusStreaming, CreatedAtMs: 30, UpdatedAtMs: 30},
		Turn:           &NewTurn{ConfigHash: "cfg"},
		Close:          &c,
	}
}

func callResult(t *testing.T, s *Store, turnID string) string {
	t.Helper()
	steps, err := s.ListTurnSteps(context.Background(), turnID)
	if err != nil || len(steps) != 1 {
		t.Fatalf("steps = %+v, %v", steps, err)
	}
	return steps[0].ResultJSON
}

func turnCount(t *testing.T, s *Store, conv string) int {
	t.Helper()
	turns, err := s.ListTurns(context.Background(), conv)
	if err != nil {
		t.Fatal(err)
	}
	return len(turns)
}

// An open question waits with no result on its call. The answer closes it and writes the
// call's one result in the transaction that starts the answer turn.
func TestAnswerClosesTheQuestionWithTheTurnStart(t *testing.T) {
	ctx := context.Background()
	s := draftStore(t, "c")
	q := askingTurn(t, s, "c", "t1", TurnAwaitingUser)
	if !q.Answerable() || q.Status != QuestionOpen || q.ResolvedAtMs != 0 || callResult(t, s, "t1") != "" {
		t.Fatalf("question = %+v, result %q", q, callResult(t, s, "t1"))
	}
	if open, err := s.OpenQuestion(ctx, "c"); err != nil || open.ID != q.ID {
		t.Fatalf("open question = %+v, %v", open, err)
	}
	close := QuestionClose{ID: q.ID, Status: QuestionAnswered, AnswerJSON: `{"choice":1}`, ResultJSON: answerResult}
	if _, _, err := s.StartTurn(ctx, answerStart("c", "t2", close)); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetQuestion(ctx, q.ID)
	if err != nil || got.Status != QuestionAnswered || got.AnswerJSON != `{"choice":1}` || got.ResolvedAtMs != 30 || got.Answerable() {
		t.Fatalf("answered question = %+v, %v", got, err)
	}
	if r := callResult(t, s, "t1"); r != answerResult {
		t.Fatalf("call result = %q", r)
	}
	if _, err := s.OpenQuestion(ctx, "c"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("open question after the answer: %v", err)
	}
	// A second answer finds the question closed and starts no turn.
	if _, _, err := s.StartTurn(ctx, answerStart("c", "t3", close)); !errors.Is(err, ErrQuestionClosed) {
		t.Fatalf("second answer: %v", err)
	}
	if n := turnCount(t, s, "c"); n != 2 {
		t.Fatalf("%d turns, want 2", n)
	}
}

// Only a question whose turn waits for the user can be answered or declined. A turn that
// stopped after it stored its question leaves a question that a later turn supersedes, with
// the superseded result on its call.
func TestOnlyAWaitingQuestionCanBeAnswered(t *testing.T) {
	ctx := context.Background()
	s := draftStore(t, "c")
	q := askingTurn(t, s, "c", "t1", TurnStopped)
	if q.Answerable() {
		t.Fatalf("question of a stopped turn = %+v", q)
	}
	for _, status := range []QuestionStatus{QuestionAnswered, QuestionDeclined} {
		if _, _, err := s.StartTurn(ctx, answerStart("c", "t2", QuestionClose{ID: q.ID, Status: status, ResultJSON: answerResult})); !errors.Is(err, ErrQuestionClosed) {
			t.Fatalf("%s on a stopped turn: %v", status, err)
		}
	}
	if _, _, err := s.StartTurn(ctx, answerStart("c", "t2", QuestionClose{ID: q.ID, Status: QuestionSuperseded, ResultJSON: supersededResult})); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetQuestion(ctx, q.ID); got.Status != QuestionSuperseded || callResult(t, s, "t1") != supersededResult {
		t.Fatalf("superseded question = %+v, result %q", got, callResult(t, s, "t1"))
	}
}

// A new question supersedes the open one of its conversation in the same transaction, so a
// conversation never has two open questions.
func TestNewQuestionSupersedesTheOpenOne(t *testing.T) {
	ctx := context.Background()
	s := draftStore(t, "c", "other")
	first := askingTurn(t, s, "c", "t1", TurnStopped)
	other := askingTurn(t, s, "other", "o1", TurnAwaitingUser)
	second := askingTurn(t, s, "c", "t2", TurnAwaitingUser)
	if got, _ := s.GetQuestion(ctx, first.ID); got.Status != QuestionSuperseded || callResult(t, s, "t1") != supersededResult {
		t.Fatalf("first question = %+v, result %q", got, callResult(t, s, "t1"))
	}
	if open, err := s.OpenQuestion(ctx, "c"); err != nil || open.ID != second.ID {
		t.Fatalf("open question = %+v, %v", open, err)
	}
	if got, _ := s.GetQuestion(ctx, other.ID); got.Status != QuestionOpen {
		t.Fatalf("question of another conversation = %+v", got)
	}
	list, err := s.ListQuestions(ctx, "c")
	if err != nil || len(list) != 2 || list[0].ID != first.ID || list[1].ID != second.ID {
		t.Fatalf("questions = %+v, %v", list, err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE turn_questions SET status = 'open', resolved_at_ms = NULL WHERE id = ?`, first.ID); err == nil {
		t.Fatal("a closed question was reopened")
	}
}

// The stored result of a call is written once: SQL refuses to change it, and refuses to change
// a closed question.
func TestCallResultAndQuestionCloseAreWriteOnce(t *testing.T) {
	ctx := context.Background()
	s := draftStore(t, "c")
	q := askingTurn(t, s, "c", "t1", TurnAwaitingUser)
	if _, _, err := s.StartTurn(ctx, answerStart("c", "t2", QuestionClose{ID: q.ID, Status: QuestionDeclined, ResultJSON: answerResult})); err != nil {
		t.Fatal(err)
	}
	for _, change := range []string{`'{"status":"ok","data":{"answer":"[CONTACT_1]"}}'`, `NULL`} {
		_, err := s.db.ExecContext(ctx, `UPDATE turn_steps SET result_json = `+change+` WHERE turn_id = 't1' AND call_id = 'call_1'`)
		if err == nil || !strings.Contains(err.Error(), "turn step result already written") {
			t.Fatalf("rewrite of the result to %s: %v", change, err)
		}
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE turn_questions SET answer_json = '{"choice":0}' WHERE id = ?`, q.ID); err == nil ||
		!strings.Contains(err.Error(), "turn question already closed") {
		t.Fatalf("rewrite of a closed question: %v", err)
	}
	if r := callResult(t, s, "t1"); r != answerResult {
		t.Fatalf("call result = %q", r)
	}
}

// Two starts that answer one question at the same time: one guarded UPDATE finds the row
// open and starts its turn, and the other gets ErrQuestionClosed and starts none.
func TestConcurrentAnswersStartOneTurn(t *testing.T) {
	ctx := context.Background()
	s := draftStore(t, "c")
	q := askingTurn(t, s, "c", "t1", TurnAwaitingUser)
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id := "a" + string(rune('0'+i))
			_, _, errs[i] = s.StartTurn(ctx, answerStart("c", id, QuestionClose{ID: q.ID, Status: QuestionAnswered, ResultJSON: answerResult}))
		}()
	}
	wg.Wait()
	won := 0
	for _, err := range errs {
		switch {
		case err == nil:
			won++
		case !errors.Is(err, ErrQuestionClosed):
			t.Fatalf("losing start: %v", err)
		}
	}
	if won != 1 || turnCount(t, s, "c") != 2 || callResult(t, s, "t1") != answerResult {
		t.Fatalf("%d starts won, %d turns", won, turnCount(t, s, "c"))
	}
}

// An open question survives a restart: the startup sweep leaves a turn that waits for the
// user as it is, and the question can still be answered.
func TestOpenQuestionSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "data")
	s, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertModelConnection(ctx, ModelConnection{ID: "m", Label: "Local", Adapter: "openai", Preset: "llama-server",
		SafeOrigin: "http://127.0.0.1:8080", BaseURL: "http://127.0.0.1:8080/v1", ModelID: "m", AuthKind: AuthNone, CreatedAtMs: 1, UpdatedAtMs: 1}, true); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateConversation(ctx, Conversation{ID: "c", Name: "c", CreatedAtMs: 1, UpdatedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	q := askingTurn(t, s, "c", "t1", TurnAwaitingUser)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	open, err := s.OpenQuestion(ctx, "c")
	if err != nil || open.ID != q.ID || !open.Answerable() {
		t.Fatalf("open question after restart = %+v, %v", open, err)
	}
	if _, _, err := s.StartTurn(ctx, answerStart("c", "t2", QuestionClose{ID: q.ID, Status: QuestionAnswered, ResultJSON: answerResult})); err != nil {
		t.Fatal(err)
	}
}
