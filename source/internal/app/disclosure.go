package app

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/execution"
	"accesslayer/internal/store"
)

// GetActionRecordRequest names one unit of work: the id of the chat turn that started it,
// or the wallet operation id of a grant request. A payment carries the id of the turn
// that proposed it.
type GetActionRecordRequest struct {
	Scope string `json:"scope"`
}

// ActionRecord says, for one unit of work, what the model proposed, what the user asked,
// approved and signed, what reached each outside party, what became public and what this
// computer keeps. GetActionRecord builds it from stored rows only.
type ActionRecord struct {
	Scope    string         `json:"scope"`
	Proposed ProposedRecord `json:"proposed"`
	// Mandates link what the user asked, what the user approved and what was signed.
	// Handles resolves the handles they hold, for this local view only.
	Mandates        []MandateRecord `json:"mandates"`
	Handles         []HandleValue   `json:"handles"`
	ReachedExternal []PartyRecord   `json:"reachedExternal"`
	Public          []string        `json:"public"`
	StoredLocally   []string        `json:"storedLocally"`
}

// ProposedRecord holds what the model proposed: the turn's steps.
type ProposedRecord struct {
	Turn *TurnProposal `json:"turn,omitempty"`
}

// TurnProposal is a chat turn as the turn_steps table holds it.
type TurnProposal struct {
	ConversationID string           `json:"conversationId"`
	State          string           `json:"state"`
	OutcomeCode    string           `json:"outcomeCode,omitempty"`
	Steps          []TurnStepRecord `json:"steps"`
}

// TurnStepRecord is one step of a turn. ArgsJSON is the tool arguments exactly as stored,
// with handles in place of private values.
type TurnStepRecord struct {
	N        int    `json:"n"`
	Kind     string `json:"kind"`
	Tool     string `json:"tool,omitempty"`
	ArgsJSON string `json:"argsJson,omitempty"`
	Outcome  string `json:"outcome,omitempty"`
	Code     string `json:"code,omitempty"`
}

// PartyRecord is what one outside party received for this unit of work: one row per
// purpose, destination and stored class, added up from the egress journal.
type PartyRecord struct {
	Purpose      string                `json:"purpose"`
	Destination  string                `json:"destination"`
	Class        string                `json:"class"`
	Attempts     int                   `json:"attempts"`
	RequestBytes int64                 `json:"requestBytes"`
	Outcomes     map[string]int        `json:"outcomes"`
	Summary      egress.RequestSummary `json:"summary"`
	FirstAtMs    int64                 `json:"firstAtMs"`
	LastAtMs     int64                 `json:"lastAtMs"`
	Sees         string                `json:"sees"`
}

// Destination classes of a PartyRecord. The class is the one the journal stored with each
// row (egress.Party). A row written before migration 0011 has none and is unknown.
const (
	partyLocal      = string(store.EgressPartyLocal)
	partyRemote     = string(store.EgressPartyRemote)
	partyForwarding = string(store.EgressPartyForwarding)
	partyUnknown    = "unknown"
)

const userAgentText = " Each request carries Go's default User-Agent header, which names the HTTP library and not this app."

// nameLookupText is added, by destination class, for RPC reads that resolved an ENS name
// the user typed (egress.WithNameLookup).
var nameLookupText = map[string]string{
	partyRemote: " Some of these reads looked up an ENS name you typed: the name was in the call data, so the provider received it.",
	partyLocal:  " Some of these reads looked up an ENS name you typed: the name was in the call data, so the local node received it.",
}

// simulateV1Text is added for a simulation that ran on the RPC provider itself.
const simulateV1Text = " This simulation ran on the RPC provider with eth_simulateV1, so the provider also received the full unsigned transaction."

// hostedModelText is what a hosted or forwarding model receives (DA-38 and DA-39, Proposed).
const hostedModelText = "the system prompt, the tool list, your screened messages and the tool results of this turn. " +
	"Addresses, transaction hashes, links, saved contact labels, reference codes and detected names appear as handles. " +
	"Amounts you type with an asset, and amounts in chain results, appear as amount references with no balance digits. " +
	"Numbers without an asset and number words are sent as typed. " +
	"An older conversation can still send amounts that you typed before this change as digits."

// partySentences say what each kind of party can see, by purpose and destination class.
// They restate what the egress paths of this branch send. Only a model endpoint is filed
// as forwarding.
var partySentences = map[string]map[string]string{
	string(egress.PurposeModel): {
		partyRemote: "The hosted model provider receives " + hostedModelText + " The provider also sees the API key of this connection if it has one, the time of each request and your IP address unless Tor is on." + userAgentText,
		partyForwarding: "A model server on this computer receives this request, and you marked it as forwarding to a remote provider, so these messages left this Mac. It receives " + hostedModelText +
			" It also receives the API key of this connection if it has one. The app cannot see the remote provider, and the app's Tor setting does not cover the server's own requests.",
		partyLocal: "The local model process on this computer receives the system prompt, the tool list, your screened messages and the tool results of this turn. " +
			"Addresses, transaction hashes, links, saved contact labels and detected names appear as handles. Amounts you type, balances and other chain amounts are exact. " +
			"The app cannot see whether that process forwards the request.",
	},
	string(egress.PurposeDocread): {
		partyLocal: "The document reader on this computer receives the file you attached and returns its text. It runs in its own sandbox with no network and no access to your data. The channel is authenticated but not encrypted.",
	},
	string(egress.PurposeDetect): {
		partyLocal: "The local privacy detector on this computer receives the screened text of your messages, tool results, search results and fetched pages, after addresses, links, hashes and secrets were replaced. The channel is authenticated but not encrypted.",
	},
	string(egress.PurposeRPC): {
		partyRemote: "The RPC provider sees the accounts, blocks and transactions these reads name. Balance reads name your account. Activity reads request whole blocks, logs and receipts. Reviews also read the code of a recipient. The provider sees your IP address unless Tor is on." + userAgentText,
		partyLocal:  "The local node on this computer receives these reads. A node that forks a public network fetches the state it lacks from its own upstream provider.",
	},
	string(egress.PurposeSim): {
		partyRemote: "The RPC provider receives the state reads the simulator makes through the app's relay: the accounts and contracts the transactions touch, which can include a recipient. A review makes these reads before you approve. The provider sees your IP address unless Tor is on." + userAgentText,
		partyLocal:  "The local simulator on this computer receives the full unsigned transactions and fetches the state it needs through the app's relay.",
	},
	string(egress.PurposeBroadcast): {
		partyRemote: "The RPC provider receives the signed transaction. Once it is mined, anyone can read it on the public chain." + userAgentText,
		partyLocal:  "The local node on this computer receives the signed transaction.",
	},
	string(egress.PurposeWalletRelay): {
		partyRemote: "The RPC provider sees the reads your browser wallet sent through the app: your accounts, balances and the transactions the wallet looks up. The provider sees your IP address unless Tor is on." + userAgentText,
		partyLocal:  "The local node on this computer receives the reads your browser wallet sent through the app.",
	},
	string(egress.PurposeWalletRelayBroadcast): {
		partyRemote: "The RPC provider receives the transaction your browser wallet signed and sent through the app. Once it is mined, anyone can read it on the public chain." + userAgentText,
		partyLocal:  "The local node on this computer receives the transaction your browser wallet signed.",
	},
	string(egress.PurposeSearch): {
		partyRemote: "The search service receives the query you approved, and your IP address unless Tor is on. The search engines it asks also see the query." + userAgentText,
		partyLocal:  "The local search service receives the query you approved. The search engines it asks see the query.",
	},
	string(egress.PurposeFetch): {
		partyRemote: "The website receives a request for the page address you approved, without cookies or a referrer, and your IP address unless Tor is on." + userAgentText,
		partyLocal:  "The local web server receives a request for the page address you approved.",
	}, string(egress.PurposeLighter): {
		partyRemote: "Lighter's testnet API receives these public reads: the market list, its contract list, and your wallet address when the app looks up your Lighter account. Lighter's balances, positions and orders are public per account. Lighter sees your IP address unless Tor is on." + userAgentText,
	},
	string(egress.PurposeParse): {
		partyRemote: "LlamaParse receives the whole document you approved, under a neutral file name, and reads all of its text. The app asks it not to cache the file. LlamaParse sees your IP address unless Tor is on." + userAgentText,
	},
	string(egress.PurposeWalletConnect): {
		partyRemote: "The WalletConnect relay passes encrypted messages between the app and your wallet app. It cannot read the transactions or your address, but it sees the app's project ID, when and how much you send, and your IP address unless Tor is on." + userAgentText,
	},
}

const partyUnknownText = "This destination received the requests that the summary counts."

func partySentence(purpose, class string) string {
	if s := partySentences[purpose][class]; s != "" {
		return s
	}
	return partyUnknownText
}

// Fixed lines of ActionRecord.StoredLocally.
const (
	storedTurnText    = "Your message as you typed it and its screened form, and the assistant reply."
	storedStepsText   = "Each model step and tool call of this turn, with the arguments and results the model saw."
	storedPaymentText = "The payment review, your confirmation, the wallet request and the receipt."
	storedNoteText    = "Your private note for this payment."
	storedEgressText  = "This record of outbound requests: purpose, destination, request size and a content-free summary of each."
	storedPlainText   = "The app stores these rows unencrypted in its own data folder."
)

func storedVaultText(n int) string {
	values := " handle values"
	if n == 1 {
		values = " handle value"
	}
	return strconv.Itoa(n) + values + " first seen in this turn: the addresses, links, transaction hashes, amounts and names behind its handles."
}

// paymentScope files the requests of a payment under the turn that saved the draft of its
// first member. A batch of drafts from several turns is filed under the first one.
func paymentScope(ctx context.Context, members []execution.Member) context.Context {
	if len(members) == 0 {
		return ctx
	}
	return core.WithScope(ctx, members[0].Record.TurnID)
}

// GetActionRecord returns the record of one unit of work. It reads stored rows only and
// changes nothing.
func (a *API) GetActionRecord(ctx context.Context, req GetActionRecordRequest) (ActionRecord, error) {
	if err := a.requireStore(); err != nil {
		return ActionRecord{}, err
	}
	scope := strings.TrimSpace(req.Scope)
	if !core.ValidScope(scope) {
		return ActionRecord{}, NewError("invalid_params", "scope must be the id of a turn, payment or grant request")
	}
	rec := ActionRecord{Scope: scope, Mandates: []MandateRecord{}, Handles: []HandleValue{}, ReachedExternal: []PartyRecord{}, Public: []string{}, StoredLocally: []string{}}
	found := false
	// A read error is reported without its text, which can name stored values.
	fail := func(error) (ActionRecord, error) {
		return ActionRecord{}, NewError("record_read_failed", "The record could not be read.")
	}

	turnScope := false
	if t, err := a.store.TurnRecordByID(ctx, scope); err == nil {
		found, turnScope = true, true
		if err := a.addTurn(ctx, &rec, t); err != nil {
			return fail(err)
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		return fail(err)
	}

	var mandates []store.MandateEntry
	var err error
	owner := mandateOwnerGrant
	if turnScope {
		owner = mandateOwnerTurn
		mandates, err = a.store.ListMandateEntriesForTurn(ctx, scope)
	} else {
		mandates, err = a.store.ListMandateEntriesForGrant(ctx, scope)
		if err == nil && len(mandates) == 0 {
			owner = mandateOwnerCall
			mandates, err = a.store.ListMandateEntriesForCall(ctx, scope)
		}
	}
	if err != nil {
		return fail(err)
	}
	if len(mandates) > 0 {
		found = true
		if err := a.addMandates(ctx, &rec, mandates, scope, owner); err != nil {
			return fail(err)
		}
	}

	// A turn's payment is the record of its draft's first call, whose id is the draft's.
	recordID := scope
	if turnScope {
		if id, err := a.store.DraftIDForTurn(ctx, scope); err == nil {
			recordID = id
		} else if !errors.Is(err, store.ErrNotFound) {
			return fail(err)
		}
	}
	if link, err := a.store.PaymentLinkForRecord(ctx, recordID); err == nil {
		found = true
		if err := a.addPayment(ctx, &rec, recordID, link); err != nil {
			return fail(err)
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		return fail(err)
	}

	rows, err := a.store.ListEgressByScope(ctx, scope)
	if err != nil {
		return fail(err)
	}
	if len(rows) > 0 {
		found = true
		rec.StoredLocally = append(rec.StoredLocally, storedEgressText)
	}
	for _, g := range store.GroupEgressAttempts(rows) {
		rec.ReachedExternal = append(rec.ReachedExternal, partyRecord(g))
	}
	if !found {
		return ActionRecord{}, NewError("not_found", "Nothing is recorded under this id.")
	}
	rec.StoredLocally = append(rec.StoredLocally, storedPlainText)
	return rec, nil
}

func (a *API) addTurn(ctx context.Context, rec *ActionRecord, t store.TurnRecord) error {
	steps, err := a.store.ListTurnSteps(ctx, t.ID)
	if err != nil {
		return err
	}
	turn := &TurnProposal{ConversationID: t.ConversationID, State: string(t.State), OutcomeCode: t.OutcomeCode, Steps: []TurnStepRecord{}}
	for _, st := range steps {
		turn.Steps = append(turn.Steps, TurnStepRecord{N: st.N, Kind: string(st.Kind), Tool: st.Tool, ArgsJSON: st.ArgsJSON, Outcome: st.Outcome, Code: st.Code})
	}
	rec.Proposed.Turn = turn
	rec.StoredLocally = append(rec.StoredLocally, storedTurnText, storedStepsText)
	_, entries, err := a.store.LoadVaultEntries(ctx, t.ConversationID)
	if err != nil {
		return err
	}
	// An alias of an email, phone number or other identifier keeps no value, only its handle.
	minted := 0
	for _, e := range entries {
		if e.TurnSeq == t.TurnSeq && e.CanonicalValue != "" {
			minted++
		}
	}
	if minted > 0 {
		rec.StoredLocally = append(rec.StoredLocally, storedVaultText(minted))
	}
	return nil
}

// addPayment adds what the execution tables keep for a payment and, once its transaction
// went to the wallet, what the chain makes public.
func (a *API) addPayment(ctx context.Context, rec *ActionRecord, scope string, link store.PaymentLink) error {
	rec.StoredLocally = append(rec.StoredLocally, storedPaymentText)
	if note, err := a.executionStore.PrivateExecutionNote(ctx, scope); err == nil && note != "" {
		rec.StoredLocally = append(rec.StoredLocally, storedNoteText)
	}
	d, err := a.executionStore.GetExecution(ctx, link.ReviewID)
	if errors.Is(err, store.ErrNotFound) {
		// Prepared but never sent to the wallet.
		return nil
	}
	if err != nil {
		return err
	}
	for _, f := range d.Review.Public {
		rec.Public = append(rec.Public, string(f))
	}
	return nil
}

func partyRecord(g store.EgressGroup) PartyRecord {
	var merged egress.RequestSummary
	for _, text := range g.Summaries {
		// A stored summary is valid JSON by the table's CHECK; one that does not parse
		// adds nothing.
		if s, err := egress.ParseSummary(text); err == nil {
			merged.Merge(s)
		}
	}
	class := string(g.Party)
	if class == "" {
		class = partyUnknown
	}
	sees := partySentence(string(g.Purpose), class)
	if g.Purpose == store.EgressPurposeSim && class == partyRemote && merged.Methods["eth_simulateV1"] > 0 {
		sees += simulateV1Text
	}
	if g.Purpose == store.EgressPurposeRPC && merged.NameLookups > 0 {
		sees += nameLookupText[class]
	}
	out := PartyRecord{
		Purpose: string(g.Purpose), Destination: g.DestinationLabel, Class: class, Attempts: g.Attempts,
		RequestBytes: g.RequestBytes, Outcomes: map[string]int{}, Summary: merged,
		FirstAtMs: g.FirstAtMs, LastAtMs: g.LastAtMs, Sees: sees,
	}
	for outcome, n := range g.Outcomes {
		out.Outcomes[string(outcome)] = n
	}
	return out
}
