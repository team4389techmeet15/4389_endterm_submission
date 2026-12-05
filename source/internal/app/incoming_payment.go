package app

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"accesslayer/internal/chain/paylink"
	"accesslayer/internal/core"
	"accesslayer/internal/secrets"
)

const incomingPaymentLimit = 4
const incomingPaymentLifetime = 2 * time.Minute
const incomingPaymentDedup = 10 * time.Second
const MaxPaymentLinkBytes = 2048

type IncomingPayment struct {
	ID          string `json:"id"`
	To          string `json:"to"`
	ChainID     uint64 `json:"chainId"`
	ValueWei    string `json:"valueWei"`
	Request     string `json:"request"`
	ExpiresAtMs int64  `json:"expiresAtMs"`
}

type TakePaymentLinkRequest struct{}

type TakePaymentLinkResponse struct {
	Found bool             `json:"found"`
	Link  *IncomingPayment `json:"link,omitempty"`
	Error *APIError        `json:"error,omitempty"`
}

type incomingPayments struct {
	sync.Mutex
	queue []TakePaymentLinkResponse
	last  map[string]time.Time
}

var errIncomingPayment = NewError("payment_link_invalid", "Use a positive Sepolia ETH payment link with a valid recipient.")

// parseIncomingPayment restricts the existing ERC-681 parser to the Shortcuts demo.
func parseIncomingPayment(raw string) (IncomingPayment, error) {
	if len(raw) > MaxPaymentLinkBytes || !utf8.ValidString(raw) {
		return IncomingPayment{}, errIncomingPayment
	}
	for _, c := range raw {
		if c <= ' ' || c == 0x7f {
			return IncomingPayment{}, errIncomingPayment
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "accesslayer" || u.Host != "pay" || u.Path != "/demo" || u.User != nil || u.Fragment != "" || strings.Contains(raw, "#") {
		return IncomingPayment{}, errIncomingPayment
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(q) != 1 || len(q["uri"]) != 1 {
		return IncomingPayment{}, errIncomingPayment
	}
	parsed, err := paylink.Parse(q.Get("uri"))
	if err != nil || !parsed.HasChain || parsed.ChainID != core.Sepolia || parsed.Function != "" || parsed.ENS != "" || len(parsed.IgnoredFields) != 0 {
		return IncomingPayment{}, errIncomingPayment
	}
	to, value := parsed.To.Checksum(), parsed.Amount.String()
	return IncomingPayment{To: to, ChainID: uint64(core.Sepolia), ValueWei: value,
		Request: fmt.Sprintf("ethereum:%s@11155111?value=%s", to, value)}, nil
}

// OpenPaymentLink queues a checked request or a safe refusal without preparing a payment.
func OpenPaymentLink(a *API, raw string) error {
	if a == nil {
		return NewError("payment_link_unavailable", "Verity is not ready for a payment request.")
	}
	link, parseErr := parseIncomingPayment(raw)
	now := a.clock()
	item := TakePaymentLinkResponse{Found: true}
	if parseErr != nil {
		item.Error = errIncomingPayment
	} else {
		id, err := secrets.NewID()
		if err != nil {
			return err
		}
		link.ID, link.ExpiresAtMs = id, now.Add(incomingPaymentLifetime).UnixMilli()
		item.Link = &link
	}
	a.incomingPayments.Lock()
	if a.incomingPayments.last == nil {
		a.incomingPayments.last = make(map[string]time.Time)
	}
	for key, at := range a.incomingPayments.last {
		if now.Sub(at) >= incomingPaymentDedup {
			delete(a.incomingPayments.last, key)
		}
	}
	if parseErr == nil {
		if _, duplicate := a.incomingPayments.last[link.Request]; duplicate {
			a.incomingPayments.Unlock()
			return nil
		}
	}
	if len(a.incomingPayments.queue) >= incomingPaymentLimit {
		a.incomingPayments.Unlock()
		return NewError("payment_link_busy", "Finish the pending card requests before tapping another card.")
	}
	a.incomingPayments.queue = append(a.incomingPayments.queue, item)
	if parseErr == nil {
		a.incomingPayments.last[link.Request] = now
	}
	a.incomingPayments.Unlock()
	logf("payment link", "queued a request; valid=%t", parseErr == nil)
	if a.notifier != nil {
		a.notifier.Notify(Notice{Kind: "payment.link"})
	}
	return parseErr
}

// TakePaymentLink consumes the oldest pending request and refuses expired requests.
func (a *API) TakePaymentLink(ctx context.Context, _ TakePaymentLinkRequest) (TakePaymentLinkResponse, error) {
	if err := ctx.Err(); err != nil {
		return TakePaymentLinkResponse{}, err
	}
	a.incomingPayments.Lock()
	defer a.incomingPayments.Unlock()
	if len(a.incomingPayments.queue) == 0 {
		return TakePaymentLinkResponse{}, nil
	}
	item := a.incomingPayments.queue[0]
	a.incomingPayments.queue = a.incomingPayments.queue[1:]
	logf("payment link", "consumed a pending request")
	if item.Link != nil && a.clock().UnixMilli() >= item.Link.ExpiresAtMs {
		return TakePaymentLinkResponse{Found: true, Error: NewError("payment_link_expired", "The card request expired. Tap the card again.")}, nil
	}
	return item, nil
}
