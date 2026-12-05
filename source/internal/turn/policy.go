package turn

// Flags are the facts of the running turn and conversation that the policy reads.
// Per-turn flags last one turn (with Carry propagating into an answer turn). ConvPrivate
// and ConvUntrusted are sticky across turns of the conversation.
type Flags struct {
	// PageText says page or document text entered the turn.
	PageText bool
	// WebCall says a tool that ingests outside text ran.
	WebCall bool
	// PrivateRead says a tool that reads private data ran.
	PrivateRead bool
	// Drafted says the turn currently holds at least one saved, undiscarded draft.
	Drafted bool
	// ActiveDrafts counts saved drafts of this turn not yet discarded in this turn.
	ActiveDrafts int
	// DraftsOff says a draft tool refused in a way that ends drafts for the turn.
	DraftsOff bool
	// Diagnose says a follow-up turn diagnoses a reverted transaction, so it may run tools
	// that only read; any other follow-up turn runs no tool. The engine sets it when the turn
	// starts, and only a TurnEvent turn reads it.
	Diagnose bool
	// ConvPrivate says private data was read anywhere in this conversation (sticky).
	ConvPrivate bool
	// ConvUntrusted says untrusted outside text entered this conversation (sticky).
	ConvUntrusted bool
}

// Carry is what an answer turn takes from the flags of the turn that asked its question, so one
// request cannot search the web after it read private data or called a web tool. A question
// never follows a draft or page text (Decide), so no other flag carries.
type Carry struct {
	PrivateRead bool
	WebCall     bool
}

// FieldRole is the action-agnostic semantic role of a resolved tool argument.
type FieldRole string

const (
	RoleRecipient FieldRole = "recipient"
	RoleSpender   FieldRole = "spender"
	RoleDelegate  FieldRole = "delegate"
	RoleAmount    FieldRole = "amount"
	RoleAsset     FieldRole = "asset"
	RoleTarget    FieldRole = "target"
	RoleURL       FieldRole = "url"
)

// ValueKind is the kind of value a draft field holds.
type ValueKind string

// Origin is the place that a value came from.
type Origin string

const (
	OriginUser           Origin = "user"
	OriginSaved          Origin = "saved"
	OriginChain          Origin = "chain"
	OriginPage           Origin = "page"
	OriginDerived        Origin = "derived"
	OriginModel          Origin = "model"
	OriginDocument       Origin = "document"
	OriginPublicContract Origin = "public_contract"
)

// AuthorityClass is the trust tier of a resolved tool argument value.
type AuthorityClass string

const (
	// AuthUser marks a value supplied directly by the user or a user-saved contact/handle.
	AuthUser AuthorityClass = "user"
	// AuthProtocol marks a value verified against a pinned local protocol or token registry.
	AuthProtocol AuthorityClass = "protocol"
	// AuthUntrusted marks a value originating from a web page, document, chain read, or model text.
	AuthUntrusted AuthorityClass = "untrusted"
)

// Field is one resolved argument of a call, as the policy reads it.
type Field struct {
	Name           string
	Role           FieldRole
	Kind           ValueKind
	Origin         Origin
	Authority      AuthorityClass
	Sensitive      bool
	InRequest      bool
	RequestHasKind bool
	// HasIndex and Index identify the zero-based item index for repeated array fields (such
	// as multi-leg transfer batches). They are internal to policy decisions and omitted from
	// FieldTrace.
	HasIndex bool
	Index    int
}

// Answer is what the policy says about one call.
type Answer uint8

const (
	Allow Answer = iota
	Ask
	Deny
)

// Decision is the policy's answer for one call. Code names the rule for Ask and Deny.
type Decision struct {
	Answer          Answer
	Code            string
	Acknowledge     []string
	Conflict        []string
	ConflictIndices []int
}

// TurnKind is what started a turn.
type TurnKind uint8

const (
	TurnUser TurnKind = iota
	TurnAnswer
	TurnEvent
)

// Codes of the rules that Decide applies.
const (
	CodePageTextInTurn        = "page_text_in_turn"
	CodeDraftsOffInTurn       = "drafts_off_in_turn"
	CodeSearchNotFirst        = "search_not_first"
	CodeDraftInTurn           = "draft_in_turn"
	CodeExplainOnly           = "explain_only"
	CodeQuestionDraft         = "question_after_draft"
	CodeQuestionPage          = "question_after_page_text"
	CodeEventTurn             = "event_turn"
	CodeTrifectaEgress        = "trifecta_egress"
	CodeUntrustedWrite        = "untrusted_write"
	CodeUntrustedPermission   = "untrusted_permission"
	CodeRecipientNotInRequest = "recipient_not_in_request"
)

var denyMessages = map[string]string{
	CodePageTextInTurn:        "Outside text entered this turn, so no draft, permission, or saved change can be made in it. Tell the user to ask again in a new message.",
	CodeDraftsOffInTurn:       "A draft call in this turn was refused for safety, so no draft can be made in it.",
	CodeSearchNotFirst:        "A web search runs only before any web call or private read in a turn. Answer with what you have, or tell the user to ask for the search in a new message.",
	CodeDraftInTurn:           "This turn made a draft, so it reads no web page or search result.",
	CodeExplainOnly:           "Explain-only mode is on for this conversation, so tools with effects cannot run.",
	CodeQuestionDraft:         "This turn made a draft, so it cannot pause for a question. Tell the user about the draft and ask in your reply.",
	CodeQuestionPage:          "Page text entered this turn, so it cannot pause for a question. Answer in words, and ask in your reply.",
	CodeEventTurn:             "This turn follows an app event, so this tool cannot run in it. Tell the user in words what the event means.",
	CodeTrifectaEgress:        "This conversation already read private data and outside text, so web search and fetching untrusted links are blocked to prevent data exfiltration. Answer with what you have, or ask the user to start a new chat.",
	CodeUntrustedWrite:        "Outside text entered this conversation, so saved local changes are blocked. Tell the user they can make this change in a new chat or directly in the app.",
	CodeUntrustedPermission:   "This permission request uses a value from an untrusted source, so it is refused. Ask the user to supply the target and amount directly.",
	CodeRecipientNotInRequest: "This draft uses a recipient from an earlier message while another contact or address appears in this message. Do not switch recipients on your own; ask the user with ask_user to confirm the intended recipient.",
}

// Decide is the policy for one call. It is pure: it reads only the tool's Spec, the
// resolved fields, the flags of the turn and conversation, the kind of turn and explainOnly.
// Rules enforced:
//   - A follow-up turn (TurnEvent, spec 8.2) never pays from the x402 budget. One that
//     diagnoses a revert runs only tools that read; any other follow-up turn runs no tool.
//   - No question for the user after a draft or after page text.
//   - No tool with an effect while explainOnly is enabled.
//   - No tool with an effect (draft, permission, or local write) after outside text entered
//     the turn, unless the tool confirms its exact change in a native dialog (Spec.Confirms):
//     then the answer is Ask, and the tool's dialog is the user's approval.
//   - No draft after a draft tool refused in a way that ends drafts for the turn.
//   - No local write once outside text has entered the conversation (sticky across turns),
//     with the same Ask for a tool that confirms.
//   - No permission request unless every permission-bearing field (recipient, spender,
//     delegate, amount or target) is present and explicitly trusted (fail-closed).
//   - No draft or permission call that substitutes a trusted recipient from an earlier turn
//     when the current request explicitly names a recipient (RequestHasKind && !InRequest).
//   - Once a conversation holds both private data and outside text (Lethal Trifecta), free-text
//     egress (web search) and untrusted URL fetches are denied; only user-supplied URLs
//     remain fetchable.
//   - A web search runs only before any web call or private read in a turn.
//   - No outside text ingestion after a draft in the same turn.
func Decide(spec Spec, fields []Field, flags Flags, turn TurnKind, explainOnly bool) Decision {
	switch {
	case turn == TurnEvent && spec.Spends == SpendX402Budget:
		return Decision{Answer: Deny, Code: CodeEventTurn}
	case turn == TurnEvent && !(flags.Diagnose && readsOnly(spec)):
		return Decision{Answer: Deny, Code: CodeEventTurn}
	case spec.Interactive && flags.Drafted:
		return Decision{Answer: Deny, Code: CodeQuestionDraft}
	case spec.Interactive && flags.PageText:
		return Decision{Answer: Deny, Code: CodeQuestionPage}
	case spec.Effect != EffectNone && explainOnly:
		return Decision{Answer: Deny, Code: CodeExplainOnly}
	case spec.Effect != EffectNone && flags.PageText && !spec.Confirms:
		return Decision{Answer: Deny, Code: CodePageTextInTurn}
	case spec.Effect == EffectDraft && flags.DraftsOff:
		return Decision{Answer: Deny, Code: CodeDraftsOffInTurn}
	case spec.Effect == EffectLocalWrite && flags.ConvUntrusted && !spec.Confirms:
		return Decision{Answer: Deny, Code: CodeUntrustedWrite}
	case spec.Effect == EffectPermission && !allPermissionFieldsTrusted(fields):
		return Decision{Answer: Deny, Code: CodeUntrustedPermission}
	case (spec.Effect == EffectDraft || spec.Effect == EffectPermission) && hasRecipientConflict(fields):
		return Decision{
			Answer:          Deny,
			Code:            CodeRecipientNotInRequest,
			Conflict:        conflictingFields(fields),
			ConflictIndices: conflictingIndices(fields),
		}
	case spec.Egress == EgressFreeText && flags.ConvPrivate && flags.ConvUntrusted:
		return Decision{Answer: Deny, Code: CodeTrifectaEgress}
	case spec.Egress == EgressFreeText && (flags.PageText || flags.WebCall || flags.PrivateRead):
		return Decision{Answer: Deny, Code: CodeSearchNotFirst}
	case spec.Egress == EgressURL && flags.ConvPrivate && flags.ConvUntrusted && !allURLFieldsTrusted(fields):
		return Decision{Answer: Deny, Code: CodeTrifectaEgress}
	case spec.Egress == EgressService && flags.ConvPrivate && flags.ConvUntrusted && !allServiceFieldsPublic(fields):
		return Decision{Answer: Deny, Code: CodeTrifectaEgress}
	case spec.Ingests && flags.Drafted:
		return Decision{Answer: Deny, Code: CodeDraftInTurn}
	}
	// Every refusal above has run, so an Ask never lets through a call that a Deny rule
	// refuses. A tool that confirms its exact change with the user may run after untrusted
	// text only with the user's yes in that dialog.
	switch {
	case spec.Confirms && spec.Effect != EffectNone && flags.PageText:
		return Decision{Answer: Ask, Code: CodePageTextInTurn}
	case spec.Confirms && spec.Effect == EffectLocalWrite && flags.ConvUntrusted:
		return Decision{Answer: Ask, Code: CodeUntrustedWrite}
	}
	return Decision{Answer: Allow}
}

func hasRecipientConflict(fields []Field) bool {
	for _, f := range fields {
		if f.Role == RoleRecipient && isTrustedField(f) && f.RequestHasKind && !f.InRequest {
			return true
		}
	}
	return false
}

func conflictingFields(fields []Field) []string {
	var out []string
	for _, f := range fields {
		if f.Role == RoleRecipient && isTrustedField(f) && f.RequestHasKind && !f.InRequest && f.Name != "" {
			seen := false
			for _, existing := range out {
				if existing == f.Name {
					seen = true
					break
				}
			}
			if !seen {
				out = append(out, f.Name)
			}
		}
	}
	return out
}

func conflictingIndices(fields []Field) []int {
	var out []int
	for _, f := range fields {
		if f.Role == RoleRecipient && isTrustedField(f) && f.RequestHasKind && !f.InRequest && f.HasIndex {
			seen := false
			for _, existing := range out {
				if existing == f.Index {
					seen = true
					break
				}
			}
			if !seen {
				out = append(out, f.Index)
			}
		}
	}
	return out
}

// isTrustedField enforces an explicit trust allowlist: AuthUser/AuthProtocol (or, when
// Authority is omitted, OriginUser/OriginSaved/OriginPublicContract). Empty values,
// OriginDerived, OriginPage, OriginDocument, OriginChain, OriginModel, and unknown strings
// all fail closed.
func isTrustedField(f Field) bool {
	if f.Authority != "" {
		return f.Authority == AuthUser || f.Authority == AuthProtocol
	}
	switch f.Origin {
	case OriginUser, OriginSaved, OriginPublicContract:
		return true
	}
	return false
}

func allPermissionFieldsTrusted(fields []Field) bool {
	sawPerm := false
	for _, f := range fields {
		switch f.Role {
		case RoleRecipient, RoleSpender, RoleDelegate, RoleAmount, RoleTarget:
			sawPerm = true
			if !isTrustedField(f) {
				return false
			}
		}
	}
	return sawPerm
}

func allURLFieldsTrusted(fields []Field) bool {
	sawURL := false
	for _, f := range fields {
		if f.Role != RoleURL {
			continue
		}
		sawURL = true
		if !isTrustedField(f) {
			return false
		}
	}
	return sawURL
}

// allServiceFieldsPublic reports whether an EgressService call targets only pinned public
// protocol/token contracts and carries no unpinned or model-supplied arguments that could
// exfiltrate private chat data under ConvPrivate && ConvUntrusted (VHA-007).
func allServiceFieldsPublic(fields []Field) bool {
	sawTarget := false
	for _, f := range fields {
		if f.Origin != OriginPublicContract || f.Authority != AuthProtocol {
			return false
		}
		if f.Role == RoleTarget {
			sawTarget = true
		}
	}
	return sawTarget
}

// readsOnly reports whether a tool only reads: it changes nothing, takes in no page text,
// asks the user nothing, and sends nothing off the Mac but values Go resolved.
func readsOnly(spec Spec) bool {
	return spec.Effect == EffectNone && !spec.Ingests && !spec.Interactive &&
		(spec.Egress == EgressNone || spec.Egress == EgressResolved)
}
