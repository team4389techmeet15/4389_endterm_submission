package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"strings"

	"accesslayer/internal/core"
	"accesslayer/internal/store"
)

// Mandate records link, for one action, what the user asked, what the user approved and
// what was signed. Each entry is stored locally as JSON (store.MandateEntry). The approval
// names the hash of each request entry it covers, and the signed entry names the hash of
// the approval, so a changed or missing entry breaks a link that GetActionRecord checks.
//
// An entry holds no raw address and no secret. A payment entry writes each address as the
// handle the payment's conversation vault already holds for it, such as [ADDR_1] or
// [MY_WALLET]; the line or call names the turn whose conversation resolves it. A grant
// request has no conversation, so its entries write [OWNER] and [RECIPIENT_n] for the
// addresses that its grant request row already stores. The text of a request entry is the
// screened text of the user's own message, never text from a web page.

const mandateVersion = 1

// Subjects of a mandate.
const (
	mandatePayment = "payment"
	mandateGrant   = "grant"
)

// Decisions on an approval dialog.
const (
	decisionApproved = "approved"
	decisionDeclined = "declined"
)

// mandateAsked is what the user asked for.
type mandateAsked struct {
	V       int    `json:"v"`
	Kind    string `json:"kind"`
	Subject string `json:"subject"`
	// Turn, Message and Text name a payment request: the turn, the id of the user's
	// message and its screened text with handles.
	Turn    string `json:"turn,omitempty"`
	Message int64  `json:"message,omitempty"`
	Text    string `json:"text,omitempty"`
	// Intent is the hex SHA-256 of the stored intent snapshot the review was built from.
	Intent string `json:"intent,omitempty"`
	// Operation is the wallet operation id of a grant request.
	Operation   string             `json:"operation,omitempty"`
	Constraints mandateConstraints `json:"constraints"`
	AtMs        int64              `json:"atMs"`
}

// mandateConstraints are the values Go parsed from the request.
type mandateConstraints struct {
	Recipients []string     `json:"recipients"`
	Amount     string       `json:"amount"`
	Asset      string       `json:"asset"`
	Chain      core.ChainID `json:"chain"`
	Mode       string       `json:"mode,omitempty"`
	FeeCapWei  string       `json:"feeCapWei,omitempty"`
	Choice     string       `json:"choice,omitempty"`
	// PeriodSeconds, ExpiresAt and Terms describe a grant. Terms is the hex SHA-256 of
	// the approved grant terms, the risk hash its grant request row stores.
	PeriodSeconds uint64 `json:"periodSeconds,omitempty"`
	ExpiresAt     uint64 `json:"expiresAt,omitempty"`
	Terms         string `json:"terms,omitempty"`
}

// mandateApproved is the native dialog the user answered and the answer.
type mandateApproved struct {
	V       int    `json:"v"`
	Kind    string `json:"kind"`
	Subject string `json:"subject"`
	// Action is the review id of a payment or the wallet operation id of a grant request.
	Action string `json:"action"`
	// Binds holds the hex hash of each request entry the dialog covers, in order.
	Binds    []string      `json:"binds"`
	RiskHash string        `json:"riskHash,omitempty"`
	Dialog   mandateDialog `json:"dialog"`
	Decision string        `json:"decision"`
	AtMs     int64         `json:"atMs"`
}

// mandateDialog is a ConfirmRequest with every address written as a handle.
type mandateDialog struct {
	Title   string        `json:"title"`
	Message []mandateLine `json:"message"`
	Detail  []mandateLine `json:"detail"`
	Confirm string        `json:"confirm"`
	Cancel  string        `json:"cancel"`
}

// mandateLine is one line of a dialog. Turn names the turn whose conversation resolves the
// handles of Text; it is empty for a line without a payment handle.
type mandateLine struct {
	Text string `json:"text"`
	Turn string `json:"turn,omitempty"`
}

// mandateSigned is what went to the wallet and what the wallet answered.
type mandateSigned struct {
	V       int    `json:"v"`
	Kind    string `json:"kind"`
	Subject string `json:"subject"`
	Action  string `json:"action"`
	// Binds holds the hex hash of the approval entry.
	Binds       []string      `json:"binds"`
	PayloadHash string        `json:"payloadHash,omitempty"`
	Calls       []mandateCall `json:"calls,omitempty"`
	Wallet      mandateWallet `json:"wallet"`
	AtMs        int64         `json:"atMs"`
}

// mandateCall is one call the wallet was asked to sign, decoded independently of the review.
type mandateCall struct {
	Turn string `json:"turn,omitempty"`
	// Target is a handle, or "token:<symbol>" for a token contract of the registry.
	Target   string         `json:"target"`
	ValueWei string         `json:"valueWei"`
	DataHash string         `json:"dataHash,omitempty"`
	Decoded  mandateDecoded `json:"decoded"`
}

// mandateDecoded is what a call does.
type mandateDecoded struct {
	Kind      string `json:"kind"`
	Recipient string `json:"recipient,omitempty"`
	Amount    string `json:"amount,omitempty"`
	Asset     string `json:"asset,omitempty"`
}

// mandateWallet is the wallet's answer. Returned is the hex SHA-256 of a returned grant.
type mandateWallet struct {
	Status    string       `json:"status"`
	ErrorCode string       `json:"errorCode,omitempty"`
	TxHash    string       `json:"txHash,omitempty"`
	Chain     core.ChainID `json:"chain,omitempty"`
	Returned  string       `json:"returned,omitempty"`
}

func mandateBody(v any) (string, error) {
	raw, err := json.Marshal(v)
	return string(raw), err
}

func mandateHashHex(body string) string {
	h := store.MandateHash(body)
	return hex.EncodeToString(h[:])
}

func sha256Hex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// handleBook maps the addresses of one conversation's vault to their handles.
type handleBook struct {
	turn    string
	handles map[core.Address][]string
}

// bookForTurn reads the vault of the conversation of turnID.
func (a *API) bookForTurn(ctx context.Context, turnID string) (handleBook, error) {
	t, err := a.store.TurnRecordByID(ctx, turnID)
	if err != nil {
		return handleBook{}, err
	}
	_, entries, err := a.store.LoadVaultEntries(ctx, t.ConversationID)
	if err != nil {
		return handleBook{}, err
	}
	book := handleBook{turn: turnID, handles: map[core.Address][]string{}}
	for _, e := range entries {
		if e.TrustClass != store.VaultTrustTrusted ||
			(e.Kind != store.VaultKindWallet && e.Kind != store.VaultKindAddress && e.Kind != store.VaultKindContact) {
			continue
		}
		addr, err := core.ParseAddress(e.CanonicalValue)
		if err != nil {
			return handleBook{}, err
		}
		book.handles[addr] = append(book.handles[addr], e.Handle)
	}
	return book, nil
}

// handleFor returns prefer when it is one of addr's handles, else addr's first handle.
func (b handleBook) handleFor(addr core.Address, prefer string) (string, bool) {
	hs := b.handles[addr]
	for _, h := range hs {
		if h == prefer {
			return h, true
		}
	}
	if len(hs) == 0 {
		return "", false
	}
	return hs[0], true
}

var mandateHandleRe = regexp.MustCompile(`\[[A-Z][A-Z_]*[A-Z0-9]\]`)

// addressResolver returns the handle of an address in a dialog and the turn whose
// conversation holds it.
type addressResolver func(core.Address) (handle, turn string, ok bool)

var errUnrecordedAddress = errors.New("app: a dialog address has no handle")

// rawAddressRe finds 0x and 40 hex digits. recordLine checks that the match is not part
// of a longer word.
var rawAddressRe = regexp.MustCompile(`0[xX][0-9a-fA-F]{40}`)

// recordDialog returns the dialog with every address written as a handle. It fails when
// an address has none, so a dialog that cannot be recorded is never shown.
func recordDialog(req ConfirmRequest, resolve addressResolver) (mandateDialog, error) {
	out := mandateDialog{Title: req.Title, Confirm: req.ConfirmLabel, Cancel: req.CancelLabel, Message: []mandateLine{}, Detail: []mandateLine{}}
	for _, part := range []struct {
		text string
		into *[]mandateLine
	}{{req.Message, &out.Message}, {req.Detail, &out.Detail}} {
		if part.text == "" {
			continue
		}
		for _, line := range strings.Split(part.text, "\n") {
			recorded, err := recordLine(line, resolve)
			if err != nil {
				return mandateDialog{}, err
			}
			*part.into = append(*part.into, recorded)
		}
	}
	if rawAddressRe.MatchString(out.Title) {
		return mandateDialog{}, errUnrecordedAddress
	}
	return out, nil
}

func recordLine(line string, resolve addressResolver) (mandateLine, error) {
	var b strings.Builder
	out := mandateLine{}
	rest := line
	for {
		loc := rawAddressRe.FindStringIndex(rest)
		if loc == nil {
			b.WriteString(rest)
			break
		}
		start, end := loc[0], loc[1]
		if (start > 0 && isHexWordByte(rest[start-1])) || (end < len(rest) && isHexWordByte(rest[end])) {
			// Part of a longer word, such as calldata: not an address.
			b.WriteString(rest[:end])
			rest = rest[end:]
			continue
		}
		addr, err := core.ParseAddress(rest[start:end])
		if err != nil {
			return mandateLine{}, errUnrecordedAddress
		}
		handle, turn, ok := resolve(addr)
		if !ok {
			return mandateLine{}, errUnrecordedAddress
		}
		if out.Turn != "" && turn != "" && turn != out.Turn {
			// Two conversations in one line could not be told apart when read back.
			return mandateLine{}, errUnrecordedAddress
		}
		if turn != "" {
			out.Turn = turn
		}
		b.WriteString(rest[:start])
		b.WriteString(handle)
		rest = rest[end:]
	}
	out.Text = b.String()
	return out, nil
}

func isHexWordByte(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}
