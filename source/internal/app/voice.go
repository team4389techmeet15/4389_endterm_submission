package app

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"accesslayer/internal/core"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

// Voice input (DA-58). The native shell captures microphone audio and
// transcribes it on this Mac. Transcripts reach the page as "voice.event" notices and go into
// the composer, where the user reads and edits them before sending. Nothing is sent to the
// model until the user sends the message, and every check that applies to typed text applies.
// Spoken amounts also need a confirmation without voice (see spokenAmountsFor below).

// Voice engine identifiers. The native shell reports which of them this build and Mac support.
const (
	VoiceEngineAppleUS  = "apple-en-US"
	VoiceEngineAppleIN  = "apple-en-IN"
	VoiceEngineAppleNew = "apple-new-en-US"
)

var voiceEngineIDs = map[string]bool{
	VoiceEngineAppleUS:  true,
	VoiceEngineAppleIN:  true,
	VoiceEngineAppleNew: true,
}

// maxVoiceTextBytes caps one transcript notice. A dictated command is a few hundred bytes.
const maxVoiceTextBytes = 8 << 10

// VoiceEngineInfo describes one speech-to-text engine as the native shell sees it.
type VoiceEngineInfo struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	Available bool   `json:"available"`
	// Live is true when the engine shows text while the user speaks.
	Live bool `json:"live"`
	// Reason says why the engine is unavailable, for example a missing model file.
	Reason string `json:"reason,omitempty"`
}

// VoiceInput is the native speech-to-text port. All audio stays on this Mac.
type VoiceInput interface {
	// SetVoiceEventSink routes validated native events through the API, which records final
	// transcripts for the amount safeguard and forwards each event to the page.
	SetVoiceEventSink(sink func(VoiceEvent))
	VoiceEngines() []VoiceEngineInfo
	// StartVoice starts listening with one engine. Results arrive as voice.event notices.
	StartVoice(ctx context.Context, engine string) error
	// StopVoice ends listening; the final transcript follows as a notice.
	StopVoice(ctx context.Context) error
	// CancelVoice ends listening and drops the audio without a transcript.
	CancelVoice(ctx context.Context) error
}

// VoiceEvent is one native speech event, validated in Go before it reaches the page.
type VoiceEvent struct {
	// Type is "state", "partial", "final" or "error".
	Type    string `json:"type"`
	Engine  string `json:"engine"`
	Session uint64 `json:"session"`
	// State is "listening", "transcribing" or "idle" for Type "state".
	State   string `json:"state,omitempty"`
	Text    string `json:"text,omitempty"`
	Message string `json:"message,omitempty"`
	// ElapsedMs is the time from the end of speech to the final transcript.
	ElapsedMs int64 `json:"elapsedMs,omitempty"`
	// Changes lists the token fixes applied to a final transcript, so the page can show them.
	Changes []VoiceChange `json:"changes,omitempty"`
}

// VoiceChange is one word the voice path replaced in a transcript.
type VoiceChange struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// Token fixes for voice transcripts (DA-58). Recognisers often hear "ETH" as "F", "ADH" or
// "8th", and "DAI" as "die". Right after an amount only a token can follow, so these words are
// replaced there. ETH fixes also need a following clause word or the end of the sentence, which
// keeps hex addresses read aloud ("137F 27029...") unchanged. Proposal, not a repository fact:
// on 8,244 synthetic-voice test transcripts outside this repository, these rules made 230 ETH and
// 317 DAI replacements and none was wrong (2026-11-28). Real voices are not measured yet.
// Spoken "ether" needs no fix: the intent parser already reads it as ETH (nativeAliases).
var (
	voiceETHRe   = regexp.MustCompile(`(?i)\b(\d+(?:\.\d+)?)(\s*(?:F|ADH|EDH|ATH)|\s+(?:8th|eighth|E\.? ?T\.? ?H\.?))\b`)
	voiceAfterRe = regexp.MustCompile(`(?i)^(?:\s+(?:to|for|on|with|into|from|in|and|at|of|via|using)\b|\s*[.,!?]?\s*$)`)
	voiceDAIRe   = regexp.MustCompile(`(?i)\b(\d+(?:\.\d+)?)\s+(die|dye|dies)\b`)
)

// FixVoiceTokens replaces known mishearings of token symbols that directly follow an amount.
func FixVoiceTokens(text string) (string, []VoiceChange) {
	var changes []VoiceChange
	var b strings.Builder
	last := 0
	for _, m := range voiceETHRe.FindAllStringSubmatchIndex(text, -1) {
		heard := strings.TrimSpace(text[m[4]:m[5]])
		if strings.EqualFold(heard, "ETH") || !voiceAfterRe.MatchString(text[m[1]:]) {
			continue
		}
		b.WriteString(text[last:m[0]])
		b.WriteString(text[m[2]:m[3]] + " ETH")
		changes = append(changes, VoiceChange{From: heard, To: "ETH"})
		last = m[1]
	}
	b.WriteString(text[last:])
	out := voiceDAIRe.ReplaceAllStringFunc(b.String(), func(s string) string {
		sm := voiceDAIRe.FindStringSubmatch(s)
		changes = append(changes, VoiceChange{From: sm[2], To: "DAI"})
		return sm[1] + " DAI"
	})
	return out, changes
}

var voiceEventTypes = map[string]bool{"state": true, "partial": true, "final": true, "error": true}
var voiceStates = map[string]bool{"": true, "listening": true, "transcribing": true, "idle": true}

// ParseVoiceEvent validates raw native event JSON. It refuses unknown types, engines and
// states, invalid UTF-8 and oversized text.
func ParseVoiceEvent(raw []byte) (VoiceEvent, bool) {
	var ev VoiceEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		return VoiceEvent{}, false
	}
	if !voiceEventTypes[ev.Type] || !voiceEngineIDs[ev.Engine] || !voiceStates[ev.State] {
		return VoiceEvent{}, false
	}
	for _, s := range []string{ev.Text, ev.Message} {
		if len(s) > maxVoiceTextBytes || !utf8.ValidString(s) {
			return VoiceEvent{}, false
		}
	}
	ev.Text = strings.TrimSpace(ev.Text)
	// Native code never sets Changes; only Go's token fixes do, on final transcripts.
	ev.Changes = nil
	if ev.Type == "final" {
		ev.Text, ev.Changes = FixVoiceTokens(ev.Text)
	}
	return ev, true
}

// VoiceStatusRequest asks which engines this build and Mac support.
type VoiceStatusRequest struct{}

// VoiceStatusResponse lists the engines in display order.
type VoiceStatusResponse struct {
	Engines []VoiceEngineInfo `json:"engines"`
}

// StartVoiceRequest names the engine to listen with.
type StartVoiceRequest struct {
	Engine string `json:"engine"`
}

// VoiceControlRequest stops or cancels the current listening session.
type VoiceControlRequest struct{}

// VoiceAck acknowledges a voice command. Results follow as notices.
type VoiceAck struct {
	OK bool `json:"ok"`
}

func (a *API) requireVoice() error {
	if a.voice == nil {
		return NewError("unavailable", "voice input is not available in this build")
	}
	return nil
}

// GetVoiceStatus returns the speech-to-text engines and whether each one can run.
func (a *API) GetVoiceStatus(ctx context.Context, _ VoiceStatusRequest) (VoiceStatusResponse, error) {
	if err := ctx.Err(); err != nil {
		return VoiceStatusResponse{}, err
	}
	if a.voice == nil {
		return VoiceStatusResponse{Engines: []VoiceEngineInfo{}}, nil
	}
	engines := a.voice.VoiceEngines()
	out := make([]VoiceEngineInfo, 0, len(engines))
	for _, e := range engines {
		if voiceEngineIDs[e.ID] {
			out = append(out, e)
		}
	}
	return VoiceStatusResponse{Engines: out}, nil
}

// StartVoice starts listening with one engine.
func (a *API) StartVoice(ctx context.Context, req StartVoiceRequest) (VoiceAck, error) {
	if err := a.requireVoice(); err != nil {
		return VoiceAck{}, err
	}
	if !voiceEngineIDs[req.Engine] {
		return VoiceAck{}, NewError("invalid_params", "unknown voice engine")
	}
	if err := a.voice.StartVoice(ctx, req.Engine); err != nil {
		return VoiceAck{}, NewError("voice_unavailable", err.Error())
	}
	return VoiceAck{OK: true}, nil
}

// StopVoice ends listening. The final transcript arrives as a voice.event notice.
func (a *API) StopVoice(ctx context.Context, _ VoiceControlRequest) (VoiceAck, error) {
	if err := a.requireVoice(); err != nil {
		return VoiceAck{}, err
	}
	if err := a.voice.StopVoice(ctx); err != nil {
		return VoiceAck{}, NewError("voice_unavailable", err.Error())
	}
	return VoiceAck{OK: true}, nil
}

// CancelVoice ends listening and drops the audio.
func (a *API) CancelVoice(ctx context.Context, _ VoiceControlRequest) (VoiceAck, error) {
	if err := a.requireVoice(); err != nil {
		return VoiceAck{}, err
	}
	if err := a.voice.CancelVoice(ctx); err != nil {
		return VoiceAck{}, NewError("voice_unavailable", err.Error())
	}
	return VoiceAck{OK: true}, nil
}

// Amount safeguard for voice (DA-58).
//
// Go records every final transcript as it passes through, so the page cannot mark a spoken
// amount as typed. When a message is sent, a recent transcript counts as used when most of its
// words are in the message. Each amount in the message that equals a number of a used transcript
// is spoken: intent admission then asks the user to confirm its digits without voice
// (intent.CodeAmountSpoken). An amount the user changed by hand matches no transcript number and
// stays typed. A used transcript is consumed, so one transcript marks one message.

const (
	voiceTranscriptTTL  = 15 * time.Minute
	maxVoiceTranscripts = 16
	// voiceUsedShare is the share of a transcript's words that a message must contain.
	voiceUsedShare = 0.6
)

type voiceTranscript struct {
	at      time.Time
	words   map[string]bool
	numbers map[string]bool
}

var (
	voiceWordRe   = regexp.MustCompile(`[\p{L}\p{N}]+`)
	voiceNumberRe = regexp.MustCompile(`\d[\d,]*(?:\.\d+)?`)
)

func voiceWords(s string) map[string]bool {
	out := map[string]bool{}
	for _, w := range voiceWordRe.FindAllString(strings.ToLower(s), -1) {
		out[w] = true
	}
	return out
}

func voiceNumbers(s string) map[string]bool {
	out := map[string]bool{}
	for _, n := range voiceNumberRe.FindAllString(s, -1) {
		if c := strings.ReplaceAll(n, ",", ""); c != "" {
			out[c] = true
		}
	}
	return out
}

// handleVoiceEvent records final transcripts and forwards every event to the page.
func (a *API) handleVoiceEvent(ev VoiceEvent) {
	if ev.Type == "final" && ev.Text != "" {
		now := a.clock()
		a.voiceMu.Lock()
		a.pruneVoiceLocked(now)
		a.voiceRecent = append(a.voiceRecent, voiceTranscript{at: now, words: voiceWords(ev.Text), numbers: voiceNumbers(ev.Text)})
		if len(a.voiceRecent) > maxVoiceTranscripts {
			a.voiceRecent = a.voiceRecent[len(a.voiceRecent)-maxVoiceTranscripts:]
		}
		a.voiceMu.Unlock()
	}
	if a.notifier != nil {
		a.notifier.Notify(Notice{Kind: "voice.event", Payload: ev})
	}
}

func (a *API) pruneVoiceLocked(now time.Time) {
	kept := a.voiceRecent[:0]
	for _, t := range a.voiceRecent {
		if now.Sub(t.at) <= voiceTranscriptTTL {
			kept = append(kept, t)
		}
	}
	a.voiceRecent = kept
}

// spokenAmountsFor returns the amounts of a sent message that came from voice, as digits without
// grouping separators, and consumes the transcripts the message used.
func (a *API) spokenAmountsFor(text string) []string {
	msgWords, msgNumbers := voiceWords(text), voiceNumbers(text)
	a.voiceMu.Lock()
	defer a.voiceMu.Unlock()
	a.pruneVoiceLocked(a.clock())
	spoken := map[string]bool{}
	kept := a.voiceRecent[:0]
	for _, t := range a.voiceRecent {
		if len(t.words) == 0 {
			continue
		}
		hits := 0
		for w := range t.words {
			if msgWords[w] {
				hits++
			}
		}
		if float64(hits) < voiceUsedShare*float64(len(t.words)) {
			kept = append(kept, t)
			continue
		}
		for n := range t.numbers {
			if msgNumbers[n] {
				spoken[n] = true
			}
		}
	}
	a.voiceRecent = kept
	out := make([]string, 0, len(spoken))
	for n := range spoken {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// Spoken-amount check on the payment review (DA-58).
//
// A draft tool marks a call whose amount came from voice with the warning warnSpokenAmount. The
// review shows the warning on that leg, and ApprovePayment refuses to open the wallet until the
// user has typed that leg's amount (ApprovePaymentRequest.ConfirmSpokenAmounts). The check runs
// in Go, so the page cannot skip it.

const warnSpokenAmount = "spoken_amount"

// voiceWarningText is the review text of the voice warning codes (reviewWarning).
var voiceWarningText = map[string]string{
	warnSpokenAmount: "You spoke this amount, and speech recognition can mishear numbers. Type the amount to confirm it.",
}

// canonicalDecimal drops grouping commas, trailing decimal zeros and a trailing point:
// "1,200" -> "1200", "1.50" -> "1.5", "15.0" -> "15".
func canonicalDecimal(s string) string {
	s = strings.ReplaceAll(strings.TrimSpace(s), ",", "")
	if strings.Contains(s, ".") {
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	}
	return s
}

// isSpokenAmount reports whether a payment amount, in decimal units, is one of this turn's
// spoken amounts.
func (s *toolScope) isSpokenAmount(decimal string) bool {
	want := canonicalDecimal(decimal)
	for _, sp := range s.spokenAmounts {
		if canonicalDecimal(sp) == want {
			return true
		}
	}
	return false
}

// spokenAmountsConfirmed reports whether every spoken leg's amount is among the amounts the
// user typed on the review.
func spokenAmountsConfirmed(legs []reviewLegView, typed []string) bool {
	have := map[string]bool{}
	for _, t := range typed {
		have[canonicalDecimal(t)] = true
	}
	for _, leg := range legs {
		if leg.Spoken && !have[canonicalDecimal(leg.Amount)] {
			return false
		}
	}
	return true
}

// RevisePaymentAmountRequest changes a spoken payment to the amount the user typed on the
// review, when the typed amount differs from the spoken one (DA-58). ID is the review leg's id.
type RevisePaymentAmountRequest struct {
	ID     string `json:"id"`
	Amount string `json:"amount"`
}

// RevisePaymentAmountResponse is the draft that replaced the revised one.
type RevisePaymentAmountResponse struct {
	Proposal paymentProposal `json:"proposal"`
}

// RevisePaymentAmount replaces a draft whose call has a spoken amount with a new draft that
// holds the amount the user typed on the review (DA-58). Only a call that still carries
// warnSpokenAmount can change here, and only before any wallet attempt. A change of a draft
// is a discard plus a new draft (spec 11.2): the old draft closes, so its review and record
// rows stay as they were, and the new draft has its own id and reference. The typed amount
// is the user's own input, so the new call has no spoken warning and cannot change again.
// The page reviews the new draft, which simulates again. A swap's amount needs a new quote,
// so a swap takes only its own amount, which confirms it.
func (a *API) RevisePaymentAmount(ctx context.Context, req RevisePaymentAmountRequest) (RevisePaymentAmountResponse, error) {
	return a.revisePayment(ctx, req, "", true)
}

// revisePayment replaces an unattempted draft and preserves its other calls.
func (a *API) revisePayment(ctx context.Context, req RevisePaymentAmountRequest, contactID string, spokenOnly bool) (RevisePaymentAmountResponse, error) {
	if err := a.requireStore(); err != nil {
		return RevisePaymentAmountResponse{}, err
	}
	draftID, i, ok := draftCallOf(req.ID)
	if !ok {
		return RevisePaymentAmountResponse{}, NewError("review_changed", "This payment can no longer change. Send a new request.")
	}
	d, err := a.loadDraft(ctx, draftID)
	if err != nil {
		return RevisePaymentAmountResponse{}, paymentError(err)
	}
	if d.Closed || i >= len(d.Calls) || d.Calls[i].Payment == nil || d.Calls[i].Proposal.Kind != "admit" {
		return RevisePaymentAmountResponse{}, NewError("review_changed", "This payment can no longer change. Send a new request.")
	}
	action := d.Calls[i]
	if spokenOnly && !slices.Contains(action.Proposal.Warnings, warnSpokenAmount) && !slices.Contains(action.Proposal.Warnings, warnPastedAmount) {
		return RevisePaymentAmountResponse{}, NewError("amount_not_spoken", "Only a spoken or pasted amount can be changed here. Send a new request to change this payment.")
	}
	if !spokenOnly && action.Proposal.SwapFor != "" {
		return RevisePaymentAmountResponse{}, NewError("swap_amount_fixed", "Request a new swap quote to change this transaction.")
	}
	amountChanged := req.Amount != ""
	if !spokenOnly && !amountChanged {
		req.Amount = action.Payment.Amount.FormatDecimals(action.Payment.Decimals)
	}
	units, err := parsePositiveUnits(strings.TrimSpace(req.Amount), action.Payment.Decimals)
	if err != nil {
		msg := "Type an exact positive amount."
		var re turn.RecoverableError
		if errors.As(err, &re) {
			if d, ok := re.Data.(string); ok && d != "" {
				msg = d
			}
		}
		return RevisePaymentAmountResponse{}, NewError("invalid_amount", msg)
	}
	if action.Proposal.SwapFor != "" && units.Cmp(action.Payment.Amount) != 0 {
		return RevisePaymentAmountResponse{}, NewError("swap_amount_fixed", "A swap amount cannot change here, because the swap needs a new quote. Discard the draft and ask again with the amount you mean.")
	}
	id, err := newOpaqueID("draft_")
	if err != nil {
		return RevisePaymentAmountResponse{}, err
	}
	calls := slices.Clone(d.Calls)
	for j := range calls {
		calls[j].Proposal.ID = id
	}
	payment := *action.Payment
	payment.Amount = units
	if amountChanged && !spokenOnly {
		calls[i].AmountHandle = ""
	}
	if contactID != "" {
		contacts, err := a.store.ListContacts(ctx)
		if err != nil {
			return RevisePaymentAmountResponse{}, err
		}
		index := slices.IndexFunc(contacts, func(c store.Contact) bool { return c.ID == contactID })
		if index < 0 {
			return RevisePaymentAmountResponse{}, NewError("invalid_params", "Choose a saved contact.")
		}
		contact := contacts[index]
		address, err := core.ParseAddress(contact.Address)
		if err != nil {
			return RevisePaymentAmountResponse{}, err
		}
		privacy, err := thread.Open(ctx, a.store, d.ConversationID, thread.Config{Clock: a.clock})
		if err != nil {
			return RevisePaymentAmountResponse{}, err
		}
		turns, err := a.store.ListTurns(ctx, d.ConversationID)
		if err != nil {
			return RevisePaymentAmountResponse{}, err
		}
		seq := 0
		for _, turn := range turns {
			if turn.ID == d.TurnID {
				seq = turn.TurnSeq
				break
			}
		}
		ref, err := privacy.RegisterTrustedContact(ctx, address, contact.ID, seq)
		if err != nil {
			return RevisePaymentAmountResponse{}, err
		}
		payment.To = address
		calls[i].Recipient, calls[i].ContactID = ref.Handle(), contact.ID
		calls[i].Proposal.Recipient, calls[i].Proposal.Name = address.Checksum(), ""
		calls[i].ENSName, calls[i].NameHandle, calls[i].NameAddress = "", "", ""
		calls[i].NamePointsBack = false
	}
	calls[i].Payment, calls[i].Conversion = &payment, nil
	calls[i].Proposal.Amount = units.FormatDecimals(payment.Decimals)
	calls[i].Proposal.Warnings = slices.DeleteFunc(slices.Clone(action.Proposal.Warnings), func(w string) bool {
		return (amountChanged || spokenOnly) && (w == warnSpokenAmount || w == warnPastedAmount)
	})
	snapshot, err := encodeDraftCalls(calls)
	if err != nil {
		return RevisePaymentAmountResponse{}, err
	}
	if _, err := a.store.ReplaceDraft(ctx, d.Draft, id, snapshot, a.clock().UnixMilli()); err != nil {
		return RevisePaymentAmountResponse{}, paymentError(err)
	}
	a.recordDraftEvent(ctx, store.EventDraftDiscarded, d.Draft, "")
	next, err := a.loadDraft(ctx, id)
	if err != nil {
		return RevisePaymentAmountResponse{}, paymentError(err)
	}
	a.recordDraftEvent(ctx, store.EventDraftCreated, next.Draft, "")
	return RevisePaymentAmountResponse{Proposal: next.view()}, nil
}

// RevisePaymentTransferRequest edits one transfer using a typed amount or a saved contact.
type RevisePaymentTransferRequest struct {
	ID        string `json:"id"`
	Amount    string `json:"amount,omitempty"`
	ContactID string `json:"contactId,omitempty"`
}

// RevisePaymentTransfer replaces a transfer before signing; the replacement requires a fresh review.
func (a *API) RevisePaymentTransfer(ctx context.Context, req RevisePaymentTransferRequest) (RevisePaymentAmountResponse, error) {
	if req.Amount == "" && req.ContactID == "" {
		return RevisePaymentAmountResponse{}, NewError("invalid_params", "Change an amount or choose a saved contact.")
	}
	return a.revisePayment(ctx, RevisePaymentAmountRequest{ID: req.ID, Amount: req.Amount}, req.ContactID, false)
}
