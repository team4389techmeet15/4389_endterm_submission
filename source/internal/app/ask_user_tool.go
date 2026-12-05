package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"accesslayer/internal/chain/paylink"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/model"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

// askUserTool asks the user one structured question and ends the turn until the user answers
// (spec 9). It reads nothing, sends nothing off the Mac, changes nothing and pays nothing.
const askUserTool = "ask_user"

var askUserSpec = turn.Spec{Interactive: true}

var askUserSchema = schema(
	`"question":{"type":"string","pattern":"\\S","maxLength":240},`+
		`"kind":{"type":"string","enum":["choice","confirm","value"]},`+
		`"choices":{"type":"array","minItems":2,"maxItems":6,"items":{"type":"string","pattern":"\\S","maxLength":80}},`+
		`"value_type":{"type":"string","enum":["address","name","amount","text"]}`,
	`"question","kind"`)

const askUserDescription = "Ask the user one short question when a detail is missing or ambiguous; the turn pauses for the answer. " +
	"kind choice: 2-6 choices, each either a single bare handle ([CONTACT_1], [EXT_ADDR_2], never add text next to a handle) or short plain text. " +
	"kind confirm: yes/no. kind value: user types value_type. Closing the question returns declined."

// choiceHandleRe matches the handles a choice can name besides [NAME_N]: a saved contact, a
// trusted or external address, and an amount.
var choiceHandleRe = regexp.MustCompile(`^\[(?:CONTACT|ADDR|EXT_ADDR|AMT)_[1-9][0-9]*\]$`)

// questionOption is one option of a question as Go stores it. Token is what the model reads
// back when the user clicks the option: a handle or the model's own screened text. Label is
// what the card shows: for a handle, Go builds it from the vault and sets FromVault.
type questionOption struct {
	Token     string `json:"token"`
	Label     string `json:"label"`
	External  bool   `json:"external,omitempty"`
	FromVault bool   `json:"fromVault,omitempty"`
}

// confirmOptions are the fixed options of a confirm question.
var confirmOptions = []questionOption{{Token: "yes", Label: "Yes"}, {Token: "no", Label: "No"}}

// questionAnswer is the answer_json of a closed question: the clicked option, or a typed answer.
type questionAnswer struct {
	Choice   *int   `json:"choice,omitempty"`
	Token    string `json:"token,omitempty"`
	Label    string `json:"label,omitempty"`
	External bool   `json:"external,omitempty"`
	Typed    bool   `json:"typed,omitempty"`
}

// The stored results of a question's call. Each holds a handle, the model's own text or fixed
// text, so none depends on the privacy mode.
var (
	questionTypedResult      = resultJSON(turn.OK(json.RawMessage(`{"answer_in":"next_user_message"}`)))
	questionDeclinedResult   = resultJSON(turn.Declined("The user closed the question without answering."))
	questionSupersededResult = resultJSON(turn.Fail("question_superseded", turn.RetryNever,
		"This question closed without an answer when a later turn started."))
)

func resultJSON(r turn.Result) string {
	b, err := json.Marshal(r)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// questionAnswerResult is the stored result of a clicked option: its token.
func questionAnswerResult(token string) (string, error) {
	data, err := json.Marshal(map[string]string{"answer": token})
	if err != nil {
		return "", err
	}
	return resultJSON(turn.OK(data)), nil
}

type askUser struct{ s *toolScope }

func (askUser) Name() string            { return askUserTool }
func (askUser) Description() string     { return askUserDescription }
func (askUser) Params() json.RawMessage { return askUserSchema }
func (askUser) Spec() turn.Spec         { return askUserSpec }

type askUserArgs struct {
	Question  string   `json:"question"`
	Kind      string   `json:"kind"`
	Choices   []string `json:"choices"`
	ValueType string   `json:"value_type"`
}

// Exec checks the rules the schema cannot state, screens the model's text, builds the options
// and stores the open question. Its ok result is not stored: the answer writes the call's result.
func (t askUser) Exec(ctx context.Context, call model.Call) (turn.Result, error) {
	if !turn.ValidatedInContext(ctx) {
		if err := model.ValidateArgs(askUserSchema, call.Args); err != nil {
			return turn.InvalidArguments(err), nil
		}
	}
	var args askUserArgs
	if err := json.Unmarshal(call.Args, &args); err != nil {
		return turn.InvalidArguments(err), nil
	}
	kind := store.QuestionKind(args.Kind)
	switch {
	case kind == store.QuestionChoice && len(args.Choices) == 0:
		return askInvalid("choices", "a choice question needs choices"), nil
	case kind != store.QuestionChoice && len(args.Choices) > 0:
		return askInvalid("choices", "only a choice question takes choices"), nil
	case kind == store.QuestionValue && args.ValueType == "":
		return askInvalid("value_type", "a value question needs value_type"), nil
	case kind != store.QuestionValue && args.ValueType != "":
		return askInvalid("value_type", "only a value question takes value_type"), nil
	}
	s := t.s
	question, err := screenReply(ctx, s.privacy, s.seq, strings.TrimSpace(args.Question))
	if err != nil {
		return toolResult(ctx, s.api, askUserTool, screenError{err})
	}
	if strings.TrimSpace(question) == "" {
		return askInvalid("question", "the question is empty"), nil
	}
	options := []questionOption{}
	switch kind {
	case store.QuestionConfirm:
		options = confirmOptions
	case store.QuestionChoice:
		src, err := s.api.loadRevealSource(ctx, s.privacy)
		if err != nil {
			return toolResult(ctx, s.api, askUserTool, err)
		}
		for i, raw := range args.Choices {
			opt, problem, err := s.questionOption(ctx, src, raw)
			if err != nil {
				return toolResult(ctx, s.api, askUserTool, err)
			}
			if problem == "" && slices.ContainsFunc(options, func(o questionOption) bool { return o.Token == opt.Token }) {
				problem = "two choices give the same answer"
			}
			if problem != "" {
				return askInvalid(fmt.Sprintf("choices[%d]", i), problem), nil
			}
			options = append(options, opt)
		}
		s.tellApartSameNames(options)
	}
	id, err := newOpaqueID("q_")
	if err != nil {
		return toolResult(ctx, s.api, askUserTool, err)
	}
	choices, err := json.Marshal(options)
	if err != nil {
		return toolResult(ctx, s.api, askUserTool, err)
	}
	req := s.request()
	carry := turn.CarryOf(ctx)
	req.PrivateRead, req.WebCall = carry.PrivateRead, carry.WebCall
	switch kind {
	case store.QuestionChoice:
		for _, opt := range options {
			if opt.FromVault && !opt.External && isRecipientHandle(opt.Token) && !slices.Contains(req.OfferedRecipients, opt.Token) {
				req.OfferedRecipients = append(req.OfferedRecipients, opt.Token)
			}
		}
	case store.QuestionConfirm:
		for _, h := range extractQuestionRecipients(question, s.aliasBindings) {
			if s.isKnownTrustedRecipient(ctx, h) && !slices.Contains(req.OfferedRecipients, h) {
				req.OfferedRecipients = append(req.OfferedRecipients, h)
			}
		}
	}
	scope, err := json.Marshal(req)
	if err != nil {
		return toolResult(ctx, s.api, askUserTool, err)
	}
	q := store.Question{
		ID: id, ConversationID: s.privacy.ConversationID(), TurnID: s.turnID, CallID: call.ID,
		Kind: kind, ValueType: args.ValueType, Text: question, ChoicesJSON: string(choices), ScopeJSON: string(scope),
		CreatedAtMs: s.api.clock().UnixMilli(),
	}
	if err := s.api.store.InsertQuestion(ctx, q, questionSupersededResult); err != nil {
		return toolResult(ctx, s.api, askUserTool, err)
	}
	return turn.OK(nil), nil
}

// isKnownTrustedRecipient reports whether h is a real trusted contact, user-typed
// address, or known ENS name handle in this conversation, so hallucinated handles in a
// confirm question never enter OfferedRecipients.
func (s *toolScope) isKnownTrustedRecipient(ctx context.Context, h string) bool {
	if h == "" || h == vault.MyWalletHandle {
		return false
	}
	if vault.IsNameHandle(h) {
		if _, ok := s.names[h]; ok {
			return true
		}
		if s.privacy != nil {
			if name, err := s.resolver().ResolveENSName(ctx, h); err == nil && name != "" {
				return true
			}
		}
		return false
	}
	if s.privacy == nil {
		return false
	}
	e, ok := s.privacy.Entry(h)
	return ok && e.TrustClass == vault.TrustTrusted && (e.Kind == vault.KindContact || e.Kind == vault.KindAddress)
}

// tellApartSameNames adds a short address fragment to each address choice whose label another
// choice also shows, ignoring case, such as two saved contacts named Ram. A contact choice
// otherwise shows its name only, and a lookalike name still cannot pass for another contact.
func (s *toolScope) tellApartSameNames(options []questionOption) {
	// Decide from the labels as Go built them, before any fragment changes one.
	same := make([]bool, len(options))
	for i, o := range options {
		same[i] = slices.ContainsFunc(options, func(p questionOption) bool {
			return p.Token != o.Token && strings.EqualFold(p.Label, o.Label)
		})
	}
	for i := range options {
		o := &options[i]
		if !same[i] || !o.FromVault || o.External {
			continue
		}
		e, found := s.privacy.Entry(o.Token)
		if !found || (e.Kind != vault.KindContact && e.Kind != vault.KindAddress) {
			continue
		}
		if addr, err := e.Address(); err == nil {
			o.Label += " (" + shortAddress(addr) + ")"
		}
	}
}

// askInvalid is invalid_arguments for a rule that the schema subset cannot state. It names the
// field and the rule, never the value.
func askInvalid(field, problem string) turn.Result {
	r := turn.Fail(turn.CodeInvalidArguments, turn.RetryFixArguments, "The arguments break a rule of this tool.")
	r.Data, _ = json.Marshal(map[string]string{"field": field, "problem": problem})
	return r
}

// questionOption builds one choice. A choice that names a handle becomes that handle with the
// label Go builds from the vault, and any text the model wrote around it is dropped, so the
// model cannot bind words of its choosing to a value. A choice without a handle is plain text
// that the reply screen leaves unchanged. problem names a refused choice.
func (s *toolScope) questionOption(ctx context.Context, src revealSource, raw string) (_ questionOption, problem string, _ error) {
	raw = strings.TrimSpace(raw)
	handles := vault.ModelHandleRe.FindAllString(raw, -1)
	switch {
	case len(handles) > 1:
		return questionOption{}, "a choice names at most one handle", nil
	case len(handles) == 1:
		label, external, ok, err := s.handleLabel(ctx, src, handles[0])
		if err != nil || !ok {
			return questionOption{}, "a choice names a contact, address, name or amount handle that this conversation holds", err
		}
		return questionOption{Token: handles[0], Label: label, External: external, FromVault: true}, "", nil
	}
	screened, err := screenReply(ctx, s.privacy, s.seq, raw)
	if err != nil {
		return questionOption{}, "", screenError{err}
	}
	if screened != raw {
		return questionOption{}, "a choice without a handle is plain text with no address, link, marker or secret", nil
	}
	return questionOption{Token: raw, Label: raw}, "", nil
}

// handleLabel is the card label of a handle, from the vault and the saved contacts: a contact's
// saved name and address, an address, an ENS name, or an amount's exact value. A value from
// outside the user, an [EXT_ADDR_N] or a chain amount, is marked external. ok is false for a
// handle the conversation does not hold or a choice cannot show.
func (s *toolScope) handleLabel(ctx context.Context, src revealSource, handle string) (label string, external, ok bool, err error) {
	if vault.NameHandleFullRe.MatchString(handle) {
		name, err := s.resolver().ResolveENSName(ctx, handle)
		if err != nil {
			return "", false, false, nil
		}
		return name, false, name != "", nil
	}
	if !choiceHandleRe.MatchString(handle) {
		return "", false, false, nil
	}
	e, found := s.privacy.Entry(handle)
	if !found {
		return "", false, false, nil
	}
	switch {
	case e.Kind == vault.KindAmount:
		return e.CanonicalValue, e.TrustClass == vault.TrustExternal, e.CanonicalValue != "", nil
	case e.Kind == vault.KindAddress && e.TrustClass == vault.TrustExternal:
		addr, err := e.Address()
		if err != nil {
			return "", false, false, nil
		}
		return addr.Checksum(), true, true, nil
	case e.TrustClass == vault.TrustTrusted && (e.Kind == vault.KindContact || e.Kind == vault.KindAddress):
		label, shown := src.value(e)
		return label, false, shown, nil
	}
	return "", false, false, nil
}

var errQuestionClosed = NewError("question_closed", "This question is already closed.")

// questionStart is how a new turn meets the conversation's open question: the turn's kind,
// the close that StartTurn writes, and, for an answer turn, the request scope it continues.
type questionStart struct {
	kind        turn.TurnKind
	question    *store.Question
	close       *store.QuestionClose
	scope       requestScope
	chosenToken string
}

func (q questionStart) inherits() bool { return q.kind == turn.TurnAnswer }

func (q questionStart) questionKind() store.QuestionKind {
	if q.question == nil {
		return ""
	}
	return q.question.Kind
}

// carry is what an answer turn takes from the flags of the turn that asked.
func (q questionStart) carry() turn.Carry {
	if !q.inherits() {
		return turn.Carry{}
	}
	return turn.Carry{PrivateRead: q.scope.PrivateRead, WebCall: q.scope.WebCall}
}

// closed is the stored result that the start writes for the question's call.
func (q questionStart) closed() *closedCall {
	if q.close == nil || q.close.ResultJSON == "" {
		return nil
	}
	return &closedCall{turnID: q.question.TurnID, callID: q.question.CallID, result: q.close.ResultJSON}
}

// closedCall is the result that a turn start writes for the call of the question it closes.
type closedCall struct{ turnID, callID, result string }

// questionTurn reads the open question of a conversation under the turn slot and decides the
// turn: typed text answers an answerable question, a click must name it, and with no open
// question typed text starts a user turn.
func (a *API) questionTurn(ctx context.Context, convID string, click *questionClick) (questionStart, error) {
	open, err := a.store.OpenQuestion(ctx, convID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		if click != nil {
			return questionStart{}, errQuestionClosed
		}
		return questionStart{kind: turn.TurnUser}, nil
	case err != nil:
		return questionStart{}, err
	}
	qs := questionStart{kind: turn.TurnUser, question: &open}
	switch {
	case click != nil && (click.questionID != open.ID || !open.Answerable()):
		return questionStart{}, errQuestionClosed
	case !open.Answerable():
		// A question is superseded in two cases only, each in the transaction that makes it
		// moot: a new question opens while it is open (store.InsertQuestion), or, here, a turn
		// starts while the turn that asked is not awaiting_user because it stopped, failed or
		// was interrupted after storing the question. Its call then replays with
		// questionSupersededResult, and the new turn is a user turn.
		qs.close = &store.QuestionClose{ID: open.ID, Status: store.QuestionSuperseded, ResultJSON: questionSupersededResult}
		return qs, nil
	case click == nil:
		qs.close = &store.QuestionClose{ID: open.ID, Status: store.QuestionAnswered, AnswerJSON: `{"typed":true}`, ResultJSON: questionTypedResult}
	default:
		if qs.close, qs.chosenToken, err = clickClose(open, *click); err != nil {
			return questionStart{}, err
		}
	}
	qs.kind = turn.TurnAnswer
	if err := json.Unmarshal([]byte(open.ScopeJSON), &qs.scope); err != nil {
		return questionStart{}, err
	}
	return qs, nil
}

// clickClose is the close of a clicked question: the token of the chosen option as Go stored
// it, with its origin unchanged, or a decline for Cancel question. A value question takes a
// typed answer only.
func clickClose(q store.Question, c questionClick) (*store.QuestionClose, string, error) {
	if c.cancel {
		return &store.QuestionClose{ID: q.ID, Status: store.QuestionDeclined, ResultJSON: questionDeclinedResult}, "", nil
	}
	if q.Kind == store.QuestionValue {
		return nil, "", NewError("invalid_params", "This question takes a typed answer.")
	}
	var options []questionOption
	if err := json.Unmarshal([]byte(q.ChoicesJSON), &options); err != nil {
		return nil, "", err
	}
	if c.choice < 0 || c.choice >= len(options) {
		return nil, "", NewError("invalid_params", "choiceIndex does not name an option of this question.")
	}
	opt := options[c.choice]
	result, err := questionAnswerResult(opt.Token)
	if err != nil {
		return nil, "", err
	}
	answer, err := json.Marshal(questionAnswer{Choice: &c.choice, Token: opt.Token, Label: opt.Label, External: opt.External})
	if err != nil {
		return nil, "", err
	}
	return &store.QuestionClose{ID: q.ID, Status: store.QuestionAnswered, AnswerJSON: string(answer), ResultJSON: result}, opt.Token, nil
}

// questionViews lists the questions of a conversation for their cards. A question's text is
// revealed for this screen as an assistant reply is.
func (a *API) questionViews(ctx context.Context, convID string) ([]QuestionView, error) {
	questions, err := a.store.ListQuestions(ctx, convID)
	if err != nil {
		return nil, err
	}
	out := make([]QuestionView, 0, len(questions))
	var reveal func(turnID, text string) string
	for _, q := range questions {
		// A question whose options cannot be read shows none, so the conversation still loads.
		var options []questionOption
		if json.Unmarshal([]byte(q.ChoicesJSON), &options) != nil {
			options = nil
		}
		v := QuestionView{ID: q.ID, TurnID: q.TurnID, Kind: string(q.Kind), ValueType: q.ValueType, Text: q.Text,
			Options: make([]QuestionOptionView, 0, len(options)), Status: string(q.Status)}
		if q.Status == store.QuestionOpen && !q.Answerable() {
			v.Status = "closed"
		}
		for _, o := range options {
			v.Options = append(v.Options, QuestionOptionView{Label: o.Label, External: o.External, FromVault: o.FromVault})
		}
		var ans questionAnswer
		if q.AnswerJSON != "" && json.Unmarshal([]byte(q.AnswerJSON), &ans) == nil {
			v.Chosen, v.Typed = ans.Choice, ans.Typed
		}
		if vault.ExactHandleRe.MatchString(v.Text) {
			if reveal == nil {
				reveal = a.conversationRevealer(ctx, convID)
			}
			v.Text = reveal(q.TurnID, v.Text)
		}
		out = append(out, v)
	}
	return out, nil
}

// conversationRevealer reveals text of one of the conversation's turns for this screen. When
// the vault or the contacts cannot load, the text keeps its handles.
func (a *API) conversationRevealer(ctx context.Context, convID string) func(turnID, text string) string {
	src, bindings, err := a.loadConversationReveal(ctx, convID)
	if err != nil {
		return func(_, text string) string { return text }
	}
	return func(turnID, text string) string {
		src.bindings = bindingsByAlias(bindings[turnID])
		return revealText(text, src)
	}
}

// requestScope is what the typed text of a request gives its turns (spec 3): the user message
// that started the request and each typed answer to its questions. A question keeps the scope
// of the turn that asked it and the answer turn continues it, so a value the user typed before
// the question is still in the request after the answer. The question also keeps the asking
// turn's turn.Carry, which the answer turn starts with.
type requestScope struct {
	PrivateRead bool `json:"privateRead,omitempty"`
	WebCall     bool `json:"webCall,omitempty"`
	// Amounts are the typed amounts that a hosted model sees as references.
	Amounts []typedAmount `json:"amounts,omitempty"`
	// Spoken are the amounts that came from voice input (DA-58).
	Spoken []string `json:"spoken,omitempty"`
	// Bindings maps each naming alias to the trusted contact handle it was bound to.
	Bindings map[string]string `json:"bindings,omitempty"`
	// Names maps each [NAME_N] handle to its ENS name.
	Names map[string]string `json:"names,omitempty"`
	// Link is the payment link that the request pasted.
	Link *linkScope `json:"link,omitempty"`
	// Recipients holds the recipient handles named in the asking request.
	Recipients []string `json:"recipients,omitempty"`
	// OfferedRecipients holds trusted recipient handles explicitly offered to the user on
	// the ask_user card (vault-rendered choice options or revealed confirm question text).
	OfferedRecipients []string `json:"offeredRecipients,omitempty"`
	// Note is the typed message of the asking turn, which a note in the answer turn may quote
	// (DA-150).
	Note *noteSource `json:"note,omitempty"`
}

// linkScope is what the review needs of a payment link: what it pays, and its warnings.
type linkScope struct {
	Chain    core.ChainID `json:"chain"`
	Asset    string       `json:"asset"`
	Amount   core.Units   `json:"amount"`
	To       core.Address `json:"to"`
	ENS      string       `json:"ens,omitempty"`
	Warnings []string     `json:"warnings,omitempty"`
}

// request is the request scope of the running turn.
func (s *toolScope) request() requestScope {
	r := requestScope{
		Amounts:    s.typedAmounts,
		Spoken:     s.spokenAmounts,
		Names:      s.names,
		Recipients: slices.Clone(s.effectiveRequestRecipients()),
	}
	// The asset memory gave an amount holds for the turn that typed it only (DA-125,
	// Proposed): an answer may name a payee with another saved asset, or the saved asset may
	// change before the answer, so the question keeps the amount without it.
	if slices.ContainsFunc(r.Amounts, func(t typedAmount) bool { return t.Remembered }) {
		r.Amounts = slices.Clone(r.Amounts)
		for i := range r.Amounts {
			if r.Amounts[i].Remembered {
				r.Amounts[i].Asset, r.Amounts[i].Remembered = "", false
			}
		}
	}
	for alias, b := range s.aliasBindings {
		if b.Contact.IsZero() {
			continue
		}
		if r.Bindings == nil {
			r.Bindings = map[string]string{}
		}
		r.Bindings[alias] = b.Contact.Handle()
	}
	if l := s.link; l != nil && l.refusal == "" {
		r.Link = &linkScope{Chain: l.chain, Asset: l.token.Symbol, Amount: l.amount, To: l.link.To, ENS: l.link.ENS, Warnings: l.warnings}
	}
	if src, ok := s.typedSource(); ok {
		r.Note = &src
	} else {
		r.Note = s.askedNote // a question asked in an answer turn keeps the first message
	}
	return r
}

// continueRequest adds the scope of the question this turn answers to what the turn's own text
// gave it; the turn's own text wins where both name the same handle. A binding holds only a
// handle that the vault still trusts.
func (s *toolScope) continueRequest(r requestScope, qKind store.QuestionKind, chosenToken string, typed bool) {
	for _, a := range r.Amounts {
		if !slices.ContainsFunc(s.typedAmounts, func(t typedAmount) bool { return t.Handle == a.Handle }) {
			s.typedAmounts = append(s.typedAmounts, a)
		}
	}
	for _, sp := range r.Spoken {
		if !slices.Contains(s.spokenAmounts, sp) {
			s.spokenAmounts = append(s.spokenAmounts, sp)
		}
	}
	for alias, handle := range r.Bindings {
		if _, own := s.aliasBindings[alias]; own {
			continue
		}
		ref, ok := s.privacy.LookupTrustedHandle(handle)
		if !ok {
			continue
		}
		if s.aliasBindings == nil {
			s.aliasBindings = map[string]aliasBinding{}
		}
		s.aliasBindings[alias] = aliasBinding{Matches: 1, Contact: ref}
	}
	for handle, name := range r.Names {
		if _, own := s.names[handle]; own {
			continue
		}
		if s.names == nil {
			s.names = map[string]string{}
		}
		s.names[handle] = name
		s.protected = append(s.protected, name)
	}
	if s.link == nil && r.Link != nil {
		s.link = r.Link.paymentLink()
	}
	if s.askedNote == nil {
		s.askedNote = r.Note
	}
	switch {
	case !typed && isRecipientHandle(chosenToken):
		recs := []string{strings.TrimSpace(chosenToken)}
		if b, ok := s.aliasBindings[recs[0]]; ok && !b.Contact.IsZero() {
			if ch := b.Contact.Handle(); ch != "" && !slices.Contains(recs, ch) {
				recs = append(recs, ch)
			}
		}
		s.requestRecipients = recs
	case !typed && qKind == store.QuestionConfirm && strings.EqualFold(strings.TrimSpace(chosenToken), "yes") && len(r.OfferedRecipients) > 0:
		s.requestRecipients = slices.Clone(r.OfferedRecipients)
	case typed && len(s.requestRecipients) > 0:
		// The user's typed answer explicitly named recipient(s); keep them as the request scope.
	case typed:
		// Typed handle-free replies include OfferedRecipients so typed confirmations ("yes,
		// make it 3 USDC") and ordinal picks ("the first one") do not deadlock while prose
		// negation stays model-owned.
		recs := slices.Clone(r.Recipients)
		for _, h := range r.OfferedRecipients {
			if !slices.Contains(recs, h) {
				recs = append(recs, h)
			}
		}
		s.requestRecipients = recs
	default:
		if len(s.requestRecipients) == 0 && len(r.Recipients) > 0 {
			s.requestRecipients = slices.Clone(r.Recipients)
		}
	}
}

// paymentLink rebuilds the link for applyLinkWarnings, or nil when its token is no longer
// listed.
func (l *linkScope) paymentLink() *paymentLink {
	reg, err := registry.Load(l.Chain)
	if err != nil {
		return nil
	}
	tok, ok := reg.BySymbol(l.Asset)
	if !ok {
		return nil
	}
	return &paymentLink{link: paylink.Link{To: l.To, ENS: l.ENS}, chain: l.Chain, token: tok, amount: l.Amount, warnings: l.Warnings}
}
