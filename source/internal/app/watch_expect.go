package app

import (
	"context"
	"fmt"
	"strings"
	"time"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/store"
	"accesslayer/internal/xchain"
)

// Expected payments (DA-102): the user says a payment is coming ("I'll receive
// 5 USDC from userB"). Each watcher pass, which the WebSocket wakes on every new block,
// saves the wallet's incoming transfers; SaveWatchPass counts each new one toward a
// matching open expectation and raises payment_arrived (or payment_partial) at once, and
// payment_overdue when a deadline passes first. A fake or lookalike-flagged transfer never
// counts. Nothing is signed or sent.

// WatchExpectRequest asks the watcher to expect a payment.
type WatchExpectRequest struct {
	ChainID     uint64 `json:"chainId,omitempty"` // Ethereum Sepolia when zero
	Token       string `json:"token"`             // ETH or a pinned token symbol, such as USDC
	Amount      string `json:"amount,omitempty"`  // a plain decimal; empty for any amount
	From        string `json:"from,omitempty"`    // the sender's address; empty for anyone
	Note        string `json:"note,omitempty"`
	WithinHours int    `json:"withinHours,omitempty"` // 0 for no deadline
}

// addWatchExpectation records an expected payment for the connected wallet. When confirm is
// true (chat calls), the user confirms in a native dialog before SQLite is mutated.
func (a *API) addWatchExpectation(ctx context.Context, req WatchExpectRequest, confirm bool) (store.WatchExpectation, error) {
	var empty store.WatchExpectation
	owner, err := a.watchOwner(ctx)
	if err != nil {
		return empty, err
	}
	chain := req.ChainID
	if chain == 0 {
		chain = uint64(core.Sepolia)
	}
	if chain != uint64(core.Sepolia) && chain != xchain.ArbitrumSepolia {
		return empty, NewError("invalid_chain", "The watcher reads Ethereum Sepolia and Arbitrum Sepolia.")
	}
	sym := strings.TrimSpace(req.Token)
	var token core.Address
	if !strings.EqualFold(sym, "ETH") {
		var found bool
		token, sym, found = watchTokenBySymbol(chain, sym)
		if !found {
			return empty, NewError("unknown_token", fmt.Sprintf("Name ETH or a token the app knows on %s, such as USDC or WETH.", watchChainNames[chain]))
		}
	} else {
		sym = "ETH"
	}
	amount := strings.TrimSpace(req.Amount)
	if amount != "" && (!plainDecimal.MatchString(amount) || isZeroDecimal(amount)) {
		return empty, NewError("invalid_amount", "Give the amount as a plain number above 0, or leave it out for any amount.")
	}
	var sender string
	if f := strings.TrimSpace(req.From); f != "" {
		addr, err := core.ParseAddress(f)
		if err != nil || addr.IsZero() {
			return empty, NewError("invalid_sender", "Give the sender's address, or leave it out for anyone.")
		}
		if addr.Checksum() == owner {
			return empty, NewError("invalid_sender", "The sender cannot be your own wallet.")
		}
		sender = addr.Checksum()
	}
	if req.WithinHours < 0 || req.WithinHours > 24*90 {
		return empty, NewError("invalid_deadline", "The deadline is from 1 hour to 90 days, or none.")
	}
	note := strings.TrimSpace(req.Note)
	if len(note) > 120 {
		note = note[:120]
	}
	if confirm {
		if a.prompter == nil {
			return empty, declinedError{message: "The expected payment was not confirmed."}
		}
		msg := "Any " + sym
		if amount != "" {
			msg = amount + " " + sym
		}
		msg += " on " + core.ChainID(chain).Name()
		var details []string
		if sender != "" {
			details = append(details, "From: "+sender)
		} else {
			details = append(details, "From: any sender")
		}
		if req.WithinHours > 0 {
			details = append(details, fmt.Sprintf("Deadline: within %d hour(s)", req.WithinHours))
		}
		if note != "" {
			details = append(details, "Note: "+note)
		}
		yes, err := a.prompter.Confirm(ctx, ConfirmRequest{
			Title:        "Watch for expected payment?",
			Message:      msg,
			Detail:       strings.Join(details, "\n"),
			ConfirmLabel: "Watch payment",
			CancelLabel:  "Cancel",
		})
		if err != nil {
			return empty, err
		}
		if !yes {
			return empty, declinedError{message: "The user declined to add the expected payment."}
		}
	}
	// Count only transfers from the block the watcher reads next, so an older payment
	// never meets a new expectation.
	var from uint64
	if c, ok, err := a.store.GetWatchCursor(ctx, chain, "activity_blocks", owner); err == nil && ok {
		from = c.NextBlock
	}
	now := a.clock()
	e := store.WatchExpectation{ChainID: chain, Owner: owner, Symbol: sym, Amount: amount, Sender: sender, Note: note, FromBlock: from, CreatedMs: now.UnixMilli()}
	if !token.IsZero() {
		e.Token = token.Checksum()
	}
	if req.WithinHours > 0 {
		e.DeadlineMs = now.Add(time.Duration(req.WithinHours) * time.Hour).UnixMilli()
	}
	id, err := a.store.AddWatchExpectation(ctx, e)
	if err != nil {
		return empty, err
	}
	e.ID, e.Status, e.Received = id, "open", "0"
	return e, nil
}

// listWatchExpectations lists the connected wallet's expected payments.
func (a *API) listWatchExpectations(ctx context.Context) ([]store.WatchExpectation, error) {
	owner, err := a.watchOwner(ctx)
	if err != nil {
		return nil, err
	}
	return a.store.ListWatchExpectations(ctx, owner, 50)
}

// cancelWatchExpectation stops waiting for an expected payment. When confirm is true (chat
// calls), the user confirms in a native dialog before SQLite is mutated.
func (a *API) cancelWatchExpectation(ctx context.Context, id int64, confirm bool) error {
	owner, err := a.watchOwner(ctx)
	if err != nil {
		return err
	}
	if confirm {
		if a.prompter == nil {
			return declinedError{message: "The cancellation was not confirmed."}
		}
		list, err := a.store.ListWatchExpectations(ctx, owner, 200)
		if err != nil {
			return err
		}
		var found *store.WatchExpectation
		for i := range list {
			if list[i].ID == id && list[i].Status == "open" {
				found = &list[i]
				break
			}
		}
		if found == nil {
			return NewError("unknown_expectation", fmt.Sprintf("Expected payment %d is not open. Say `expected payments` to list them.", id))
		}
		summary := found.Symbol
		if found.Amount != "" {
			summary = found.Amount + " " + found.Symbol
		}
		detail := fmt.Sprintf("Expected payment #%d on %s.", found.ID, core.ChainID(found.ChainID).Name())
		if found.Sender != "" {
			detail += "\nFrom: " + found.Sender
		}
		if found.Note != "" {
			detail += "\nNote: " + found.Note
		}
		yes, err := a.prompter.Confirm(ctx, ConfirmRequest{
			Title:        "Cancel expected payment?",
			Message:      fmt.Sprintf("Stop watching for %s", summary),
			Detail:       detail,
			ConfirmLabel: "Cancel expectation",
			CancelLabel:  "Keep waiting",
			Destructive:  true,
		})
		if err != nil {
			return err
		}
		if !yes {
			return declinedError{message: "The user declined to cancel the expected payment."}
		}
	}
	ok, err := a.store.CancelWatchExpectation(ctx, owner, id, a.clock().UnixMilli())
	if err != nil {
		return err
	}
	if !ok {
		return NewError("unknown_expectation", fmt.Sprintf("Expected payment %d is not open. Say `expected payments` to list them.", id))
	}
	return nil
}

// watchTokenBySymbol finds a pinned token on chain by its symbol, ignoring case. The
// app's token registry wins when two pinned tokens share a symbol (Circle USDC and Aave's
// test USDC on Sepolia).
func watchTokenBySymbol(chain uint64, symbol string) (core.Address, string, bool) {
	if reg, err := registry.Load(core.ChainID(chain)); err == nil {
		for _, t := range reg.Tokens() {
			if !t.Address.IsZero() && strings.EqualFold(t.Symbol, symbol) {
				return t.Address, t.Symbol, true
			}
		}
	}
	for addr, s := range watchKnownTokens(chain) {
		if strings.EqualFold(s, symbol) {
			return addr, s, true
		}
	}
	return core.Address{}, "", false
}

// watchArbitrumChain is Arbitrum Sepolia's chain ID for the chat tool.
const watchArbitrumChain = xchain.ArbitrumSepolia
