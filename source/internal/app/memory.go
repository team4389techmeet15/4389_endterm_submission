package app

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/privacy/screen"
	"accesslayer/internal/store"
)

// memoryPaymentRows is how many recent payments the Memory screen shows.
const memoryPaymentRows = 20

// MemoryPreferences are the preferences the user saved, as the Memory screen shows them.
type MemoryPreferences struct {
	DefaultAsset string `json:"defaultAsset"`
	ReplyLength  string `json:"replyLength"`
	Source       string `json:"source"`
}

// MemoryPayment is one payment the connected wallet sent, as the Memory screen shows it.
type MemoryPayment struct {
	TxHash    string `json:"txHash,omitempty"`
	CreatedMs int64  `json:"createdMs,omitempty"`
	To        string `json:"to"`
	Label     string `json:"label,omitempty"`
	Amount    string `json:"amount"`
	Asset     string `json:"asset"`
	Date      string `json:"date"`
	State     string `json:"state"`
}

// GetMemoryRequest has no fields.
type GetMemoryRequest struct{}

// GetMemoryResponse is what Verity remembers across chats: the user's preferences with the
// asset choices, the saved contacts, the wallet's recent payments and the user's notes. The
// agent reads the same records through memory_recall, as handles.
type GetMemoryResponse struct {
	Preferences  MemoryPreferences `json:"preferences"`
	AssetChoices []string          `json:"assetChoices"`
	Contacts     []ContactView     `json:"contacts"`
	// ContactAssets maps a contact's ID to the asset the user saved for paying it.
	ContactAssets map[string]string `json:"contactAssets"`
	// AddressAssets maps a checksummed address that is no saved contact to the asset the user
	// saved for paying it.
	AddressAssets  map[string]string `json:"addressAssets"`
	RecentPayments []MemoryPayment   `json:"recentPayments"`
	// Notes are what the user asked Verity to remember, as typed (DA-126, Proposed).
	Notes []MemoryNoteView `json:"notes"`
}

// MemoryNoteView is one saved note as the Memory screen shows it.
type MemoryNoteView struct {
	ID          int64  `json:"id"`
	Text        string `json:"text"`
	Source      string `json:"source"`
	CreatedAtMs int64  `json:"createdAtMs"`
}

// AddMemoryNoteRequest is a note the user types on the Memory screen.
type AddMemoryNoteRequest struct {
	Text string `json:"text"`
}

// DeleteMemoryNoteRequest names the note to delete.
type DeleteMemoryNoteRequest struct {
	ID int64 `json:"id"`
}

// AddMemoryNote saves a note the user typed on the Memory screen. The typing is the user's
// own, so no dialog asks again; this is how a chat that read outside text gets a note saved.
func (a *API) AddMemoryNote(ctx context.Context, req AddMemoryNoteRequest) (GetMemoryResponse, error) {
	if err := a.requireStore(); err != nil {
		return GetMemoryResponse{}, err
	}
	text := cleanNote(req.Text)
	// A secret never reaches the database, as a secret typed in a chat never does.
	if screen.ContainsSecret(text) {
		return GetMemoryResponse{}, NewError("input_blocked", "This note looks like it holds a secret, such as a recovery phrase or a key, so it was not saved.")
	}
	_, err := a.store.AddMemoryNote(ctx, text, store.PrefSourceSettings, a.clock().UnixMilli())
	switch {
	case errors.Is(err, store.ErrInvalidMemoryNote):
		return GetMemoryResponse{}, NewError("invalid_note", "Type a note of 1 to 280 characters.")
	case errors.Is(err, store.ErrMemoryNoteExists):
		return GetMemoryResponse{}, NewError("note_exists", "A saved note already says this.")
	case errors.Is(err, store.ErrMemoryNotesFull):
		return GetMemoryResponse{}, NewError("memory_notes_full", "Memory holds 20 notes. Delete one first.")
	case err != nil:
		return GetMemoryResponse{}, err
	}
	return a.GetMemory(ctx, GetMemoryRequest{})
}

// DeleteMemoryNote deletes one note from the Memory screen. The click and the screen's own
// confirm are the user's, so no dialog asks again. The next recall in any chat leaves it out.
func (a *API) DeleteMemoryNote(ctx context.Context, req DeleteMemoryNoteRequest) (GetMemoryResponse, error) {
	if err := a.requireStore(); err != nil {
		return GetMemoryResponse{}, err
	}
	if req.ID <= 0 {
		return GetMemoryResponse{}, NewError("invalid_params", "a note ID is required")
	}
	if _, err := a.store.DeleteMemoryNote(ctx, req.ID); err != nil {
		return GetMemoryResponse{}, err
	}
	return a.GetMemory(ctx, GetMemoryRequest{})
}

// SetPreferencesRequest sets the preferences it names. An empty string clears one.
// ContactAssets maps a contact's ID to its payment asset, and AddressAssets an address to
// its payment asset.
type SetPreferencesRequest struct {
	DefaultAsset  *string           `json:"defaultAsset,omitempty"`
	ReplyLength   *string           `json:"replyLength,omitempty"`
	ContactAssets map[string]string `json:"contactAssets,omitempty"`
	AddressAssets map[string]string `json:"addressAssets,omitempty"`
}

// ForgetMemoryRequest has no fields.
type ForgetMemoryRequest struct{}

// GetMemory returns what Verity remembers across chats.
func (a *API) GetMemory(ctx context.Context, _ GetMemoryRequest) (GetMemoryResponse, error) {
	if err := a.requireStore(); err != nil {
		return GetMemoryResponse{}, err
	}
	prefs, err := a.store.GetPreferences(ctx)
	if err != nil {
		return GetMemoryResponse{}, err
	}
	assets, err := memoryAssets()
	if err != nil {
		return GetMemoryResponse{}, err
	}
	contacts, err := a.ListContacts(ctx, ListContactsRequest{})
	if err != nil {
		return GetMemoryResponse{}, err
	}
	out := GetMemoryResponse{
		Preferences:    MemoryPreferences{DefaultAsset: prefs.DefaultAsset, ReplyLength: prefs.ReplyLength, Source: prefs.Source},
		AssetChoices:   assets,
		Contacts:       contacts.Contacts,
		ContactAssets:  map[string]string{},
		AddressAssets:  map[string]string{},
		RecentPayments: []MemoryPayment{},
		Notes:          []MemoryNoteView{},
	}
	notes, err := a.store.ListMemoryNotes(ctx)
	if err != nil {
		return GetMemoryResponse{}, err
	}
	for _, n := range notes {
		out.Notes = append(out.Notes, MemoryNoteView{ID: n.ID, Text: n.Text, Source: n.Source, CreatedAtMs: n.CreatedAtMs})
	}
	if out.Contacts == nil {
		out.Contacts = []ContactView{}
	}
	saved, err := a.store.ContactAssets(ctx)
	if err != nil {
		return GetMemoryResponse{}, err
	}
	for _, c := range out.Contacts {
		if id, ok, err := a.contactEntityID(ctx, c); err != nil {
			return GetMemoryResponse{}, err
		} else if ok && saved[id].Asset != "" {
			out.ContactAssets[c.ID] = saved[id].Asset
		}
	}
	byAddress, err := a.store.AddressAssets(ctx)
	if err != nil {
		return GetMemoryResponse{}, err
	}
	for _, v := range byAddress {
		out.AddressAssets[v.Address] = v.Asset
	}
	wallet, err := a.store.GetWalletState(ctx)
	if err != nil || wallet == nil {
		return out, nil
	}
	// History is the active network's, as memory_recall reads it.
	settings, err := a.store.GetSettings(ctx)
	if err != nil {
		return GetMemoryResponse{}, err
	}
	if settings.ActiveRPCID == "" {
		return out, nil
	}
	profile, err := a.store.GetRPCProfile(ctx, settings.ActiveRPCID)
	if err != nil {
		return GetMemoryResponse{}, err
	}
	labels := make(map[string]string, len(out.Contacts))
	for _, c := range out.Contacts {
		labels[strings.ToLower(c.Address)] = c.Label
	}
	since := a.clock().Add(-recallMaxDays * 24 * time.Hour).UnixMilli()
	payments, err := a.executionStore.PaymentHistory(ctx, profile.ChainID, wallet.Address, since, memoryPaymentRows)
	if err != nil {
		return GetMemoryResponse{}, err
	}
	for i, p := range payments {
		if i == memoryPaymentRows {
			break
		}
		to := p.Payment.To.Checksum()
		hash := ""
		if p.TxHash != ([32]byte{}) {
			hash = fmt.Sprintf("0x%x", p.TxHash)
		}
		out.RecentPayments = append(out.RecentPayments, MemoryPayment{
			To: to, Label: labels[strings.ToLower(to)], Amount: p.Payment.Amount.FormatDecimals(p.Payment.Decimals),
			Asset: p.Payment.Asset, Date: day(p.ConfirmedMs), State: paymentState(p.Status), TxHash: hash, CreatedMs: p.ConfirmedMs,
		})
	}
	return out, nil
}

// SetPreferences saves the preferences the request names, from the Memory screen. It checks
// every named value before it writes, and writes them in one transaction.
func (a *API) SetPreferences(ctx context.Context, req SetPreferencesRequest) (GetMemoryResponse, error) {
	if err := a.requireStore(); err != nil {
		return GetMemoryResponse{}, err
	}
	var changes []store.PreferenceChange
	if req.DefaultAsset != nil {
		value := strings.TrimSpace(*req.DefaultAsset)
		if value != "" {
			assets, err := memoryAssets()
			if err != nil {
				return GetMemoryResponse{}, err
			}
			i := slices.IndexFunc(assets, func(s string) bool { return strings.EqualFold(s, value) })
			if i < 0 {
				return GetMemoryResponse{}, NewError("invalid_preference", "Choose a default asset from the list.")
			}
			value = assets[i]
		}
		changes = append(changes, store.PreferenceChange{Key: store.PrefDefaultAsset, Value: value})
	}
	if req.ReplyLength != nil {
		value := strings.ToLower(strings.TrimSpace(*req.ReplyLength))
		if value != "" && value != replyLengthShort && value != replyLengthNormal {
			return GetMemoryResponse{}, NewError("invalid_preference", "Choose short or normal replies.")
		}
		changes = append(changes, store.PreferenceChange{Key: store.PrefReplyLength, Value: value})
	}
	if len(req.ContactAssets) > 0 {
		contacts, err := a.ListContacts(ctx, ListContactsRequest{})
		if err != nil {
			return GetMemoryResponse{}, err
		}
		assets, err := memoryAssets()
		if err != nil {
			return GetMemoryResponse{}, err
		}
		ids := make([]string, 0, len(req.ContactAssets))
		for id := range req.ContactAssets {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		for _, id := range ids {
			i := slices.IndexFunc(contacts.Contacts, func(c ContactView) bool { return c.ID == id })
			if i < 0 {
				return GetMemoryResponse{}, NewError("contact_not_found", "That contact is no longer saved.")
			}
			entity, ok, err := a.contactEntityID(ctx, contacts.Contacts[i])
			if err != nil {
				return GetMemoryResponse{}, err
			}
			if !ok {
				return GetMemoryResponse{}, NewError("contact_not_found", "That contact is no longer saved.")
			}
			value := strings.TrimSpace(req.ContactAssets[id])
			if value != "" {
				j := slices.IndexFunc(assets, func(s string) bool { return strings.EqualFold(s, value) })
				if j < 0 {
					return GetMemoryResponse{}, NewError("invalid_preference", "Choose the contact's asset from the list.")
				}
				value = assets[j]
			}
			changes = append(changes, store.PreferenceChange{Key: store.PrefContactAsset, ContactID: entity, Value: value})
		}
	}
	if len(req.AddressAssets) > 0 {
		assets, err := memoryAssets()
		if err != nil {
			return GetMemoryResponse{}, err
		}
		for _, raw := range slices.Sorted(maps.Keys(req.AddressAssets)) {
			addr, err := core.ParseAddress(strings.TrimSpace(raw))
			if err != nil {
				return GetMemoryResponse{}, NewError("invalid_address", "That address is not valid.")
			}
			value := strings.TrimSpace(req.AddressAssets[raw])
			if value != "" {
				j := slices.IndexFunc(assets, func(s string) bool { return strings.EqualFold(s, value) })
				if j < 0 {
					return GetMemoryResponse{}, NewError("invalid_preference", "Choose the address's asset from the list.")
				}
				value = assets[j]
			}
			changes = append(changes, store.PreferenceChange{Key: store.PrefAddressAsset, Address: addr.Checksum(), Value: value})
		}
	}
	if len(changes) > 0 {
		if err := a.store.SetPreferences(ctx, changes, store.PrefSourceSettings, a.clock().UnixMilli()); err != nil {
			return GetMemoryResponse{}, err
		}
	}
	return a.GetMemory(ctx, GetMemoryRequest{})
}

// ForgetMemory clears every saved preference after the user confirms in a native dialog.
// Saved contacts and payment history stay: they have their own screens.
func (a *API) ForgetMemory(ctx context.Context, _ ForgetMemoryRequest) (GetMemoryResponse, error) {
	if err := a.requireStore(); err != nil {
		return GetMemoryResponse{}, err
	}
	if a.prompter == nil {
		return GetMemoryResponse{}, NewError("prompt_failed", "native confirmation failed")
	}
	ok, err := a.prompter.Confirm(ctx, ConfirmRequest{
		Title: "Forget saved preferences?", Message: "Verity will stop using your default asset, reply length and the payment assets of contacts and addresses in chats.",
		Detail: "Saved contacts and payment history are not affected.", ConfirmLabel: "Forget", CancelLabel: "Cancel", Destructive: true,
	})
	if err != nil {
		return GetMemoryResponse{}, NewError("prompt_failed", "native confirmation failed")
	}
	if !ok {
		return GetMemoryResponse{}, NewError("canceled", "Nothing was forgotten.")
	}
	if err := a.store.ClearPreferences(ctx); err != nil {
		return GetMemoryResponse{}, err
	}
	return a.GetMemory(ctx, GetMemoryRequest{})
}

// contactEntityID returns the global entity of a saved contact, which its payment asset is
// stored under. A contact whose address a wallet entity owns has none.
func (a *API) contactEntityID(ctx context.Context, c ContactView) (string, bool, error) {
	ge, err := a.store.GetGlobalEntityByAddress(ctx, c.Address)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return "", false, nil
	case err != nil:
		return "", false, err
	}
	return ge.ID, ge.Kind == store.GlobalKindContact, nil
}

// memoryAssets are the asset symbols a default asset may name: ETH and every registered
// token of the allowed networks.
func memoryAssets() ([]string, error) {
	tokens, err := allowedAssets()
	if err != nil {
		return nil, err
	}
	out := []string{"ETH"}
	for _, t := range tokens {
		if !slices.Contains(out, t) {
			out = append(out, t)
		}
	}
	return out, nil
}
