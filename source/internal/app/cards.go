package app

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"time"

	"accesslayer/internal/cards"
	"accesslayer/internal/store"
)

type CardsRequest struct {
	Action     string `json:"action"`
	ProfileID  string `json:"profileId,omitempty"`
	Provider   string `json:"provider,omitempty"`
	Nickname   string `json:"nickname,omitempty"`
	CSV        string `json:"csv,omitempty"`
	Digest     string `json:"digest,omitempty"`
	Period     string `json:"period,omitempty"`
	Offset     int    `json:"offset,omitempty"`
	DemoAction string `json:"demoAction,omitempty"`
	LimitMinor int64  `json:"limitMinor,omitempty"`
	ReviewID   string `json:"reviewId,omitempty"`
}

type CardReport struct {
	From   string           `json:"from"`
	To     string           `json:"to"`
	Rows   []cards.Activity `json:"rows"`
	Totals []cards.Total    `json:"totals"`
	Count  int              `json:"count"`
}

type CardsResponse struct {
	Providers []cards.Provider      `json:"providers,omitempty"`
	Profiles  []store.CardProfile   `json:"profiles,omitempty"`
	Imports   []store.CardImport    `json:"imports,omitempty"`
	Preview   *cards.Statement      `json:"preview,omitempty"`
	Report    *CardReport           `json:"report,omitempty"`
	Message   string                `json:"message,omitempty"`
	Demo      *store.CardDemo       `json:"demo,omitempty"`
	Review    *store.CardDemoReview `json:"review,omitempty"`
}

func (a *API) Cards(ctx context.Context, req CardsRequest) (CardsResponse, error) {
	if err := a.requireStore(); err != nil {
		return CardsResponse{}, err
	}
	if req.Action == "list" {
		profiles, err := a.store.CardProfiles(ctx)
		return CardsResponse{Providers: cards.Providers(), Profiles: profiles}, err
	}
	if req.Action == "add" {
		name := strings.TrimSpace(req.Nickname)
		if _, ok := cards.FindProvider(req.Provider); !ok || !cards.ValidNickname(name) {
			return CardsResponse{}, NewError("invalid_params", "Choose a provider and use a synthetic nickname with letters, spaces or hyphens.")
		}
		id, err := newOpaqueID("card_")
		if err != nil {
			return CardsResponse{}, err
		}
		added, err := a.store.AddCardProfile(ctx, store.CardProfile{ID: id, Provider: req.Provider, Nickname: name})
		if err != nil {
			return CardsResponse{}, err
		}
		if !added {
			return CardsResponse{}, NewError("duplicate_card", "A local profile already uses that nickname.")
		}
		return CardsResponse{Message: "The local card profile was created."}, nil
	}

	profiles, err := a.store.CardProfiles(ctx)
	if err != nil {
		return CardsResponse{}, err
	}
	for _, p := range profiles {
		if p.ID == req.ProfileID {
			return a.cardAction(ctx, p, req)
		}
	}
	return CardsResponse{}, NewError("not_found", "Choose an existing local card profile.")
}

func (a *API) cardAction(ctx context.Context, p store.CardProfile, req CardsRequest) (CardsResponse, error) {
	switch req.Action {
	case "demo_state", "demo_link", "demo_unlink", "demo_prepare", "demo_apply":
		return a.demoCardAction(ctx, p, req)
	case "preview", "save":
		statement, err := cards.Parse(req.CSV)
		if err != nil {
			return CardsResponse{}, NewError("invalid_csv", err.Error())
		}
		if req.Action == "preview" {
			return CardsResponse{Preview: &statement}, nil
		}
		if statement.Digest != req.Digest {
			return CardsResponse{}, NewError("preview_changed", "Preview the current CSV before saving.")
		}
		status, err := a.importCardStatement(ctx, p, statement)
		if errors.Is(err, store.ErrCardOverlap) {
			return CardsResponse{}, NewError("overlap", "Sample IDs overlap an existing import. Remove the old import or use distinct IDs.")
		}
		if err != nil {
			return CardsResponse{}, err
		}
		return CardsResponse{Message: map[string]string{
			cardImportCancelled: "The import was cancelled.",
			cardImportDuplicate: "This sample was already imported.",
			cardImportSaved:     "The sample activity was saved on this device.",
		}[status]}, nil
	case "report":
		report, err := a.readCardReport(ctx, p, req.Period, req.Offset)
		return CardsResponse{Report: &report}, err
	case "imports":
		imports, err := a.store.CardImports(ctx, p.ID)
		return CardsResponse{Imports: imports}, err
	case "delete", "delete_import":
		title := "Remove local card profile and its imports?"
		if req.Action == "delete_import" {
			title = "Remove this sample import?"
		}
		ok, err := a.confirmCard(ctx, title, p.Nickname)
		if err != nil {
			return CardsResponse{}, err
		}
		if !ok {
			return CardsResponse{Message: "The removal was cancelled."}, nil
		}
		if req.Action == "delete_import" {
			err = a.store.DeleteCardImport(ctx, p.ID, req.Digest)
		} else {
			err = a.store.DeleteCardProfile(ctx, p.ID)
		}
		return CardsResponse{Message: "The local data was removed."}, err
	default:
		return CardsResponse{}, NewError("invalid_params", "Choose a supported card action.")
	}
}

func (a *API) confirmCard(ctx context.Context, title, detail string) (bool, error) {
	if err := a.requirePrompter(); err != nil {
		return false, err
	}
	return a.prompter.Confirm(ctx, ConfirmRequest{Title: title, Detail: detail, ConfirmLabel: "Confirm", CancelLabel: "Cancel"})
}

const cardPageSize = 10

func (a *API) readCardReport(ctx context.Context, p store.CardProfile, period string, offset int) (CardReport, error) {
	if offset < 0 {
		return CardReport{}, NewError("invalid_params", "Use a nonnegative activity offset.")
	}
	from, to := p.From, p.To
	now := a.clock().UTC()
	start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	switch period {
	case "this month":
		from, to = start.Format(time.DateOnly), now.Format(time.DateOnly)
	case "last month":
		from, to = start.AddDate(0, -1, 0).Format(time.DateOnly), start.AddDate(0, 0, -1).Format(time.DateOnly)
	case "", "all time":
	default:
		return CardReport{}, NewError("invalid_params", "Use this month, last month or all time.")
	}
	stored, err := a.store.CardActivity(ctx, p.ID, from, to)
	if err != nil {
		return CardReport{}, err
	}
	rows := cardRowsFromStore(stored)
	first := min(offset, len(rows))
	last := first + min(cardPageSize, len(rows)-first)
	return CardReport{From: from, To: to, Rows: rows[first:last], Totals: cards.Totals(rows), Count: len(rows)}, nil
}

// Outcomes of importCardStatement.
const (
	cardImportSaved     = "imported"
	cardImportDuplicate = "already_imported"
	cardImportCancelled = "cancelled"
)

// importCardStatement saves a parsed synthetic statement for profile p after the user
// confirms it in a native dialog. It returns store.ErrCardOverlap when sample IDs overlap an
// earlier import.
func (a *API) importCardStatement(ctx context.Context, p store.CardProfile, statement cards.Statement) (string, error) {
	detail := fmt.Sprintf("%s. %d synthetic rows covering %s through %s.", p.Nickname, len(statement.Rows), statement.From, statement.To)
	ok, err := a.confirmCard(ctx, "Import sample card activity?", detail)
	if err != nil {
		return "", err
	}
	if !ok {
		return cardImportCancelled, nil
	}
	added, err := a.store.SaveCardImport(ctx, p.ID, statement.Digest, cardRowsToStore(statement.Rows), a.clock().UnixMilli())
	if err != nil {
		return "", err
	}
	if !added {
		return cardImportDuplicate, nil
	}
	return cardImportSaved, nil
}

func (a *API) demoCardAction(ctx context.Context, p store.CardProfile, req CardsRequest) (CardsResponse, error) {
	demo, err := a.store.CardDemo(ctx, p.ID)
	if err != nil {
		return CardsResponse{}, err
	}
	switch req.Action {
	case "demo_state":
		return CardsResponse{Demo: &demo}, nil
	case "demo_link", "demo_unlink":
		linked := req.Action == "demo_link"
		if err := a.store.SetCardDemoLink(ctx, p.ID, linked); err != nil {
			return CardsResponse{}, err
		}
		demo, err = a.store.CardDemo(ctx, p.ID)
		return CardsResponse{Demo: &demo}, err
	case "demo_prepare":
		if !demo.Linked {
			return CardsResponse{}, NewError("demo_unlinked", "Connect the simulated issuer first.")
		}
		if req.DemoAction != "freeze" && req.DemoAction != "unfreeze" && req.DemoAction != "limit" {
			return CardsResponse{}, NewError("invalid_params", "Choose a supported simulation.")
		}
		if req.DemoAction == "limit" && (req.LimitMinor < 0 || req.LimitMinor > 9999999999) {
			return CardsResponse{}, NewError("invalid_params", "Enter a USD limit from 0 to 99999999.99.")
		}
		id, err := newOpaqueID("card_review_")
		if err != nil {
			return CardsResponse{}, err
		}
		r := store.CardDemoReview{ID: id, ProfileID: p.ID, Action: req.DemoAction, LimitMinor: req.LimitMinor, Version: demo.Version, ExpiresMs: a.clock().Add(2 * time.Minute).UnixMilli()}
		if err := a.store.SaveCardDemoReview(ctx, r); err != nil {
			return CardsResponse{}, err
		}
		return CardsResponse{Review: &r, Demo: &demo}, nil
	case "demo_apply":
		return a.applyCardDemoReview(ctx, p, demo, req.ReviewID)
	}
	return CardsResponse{}, NewError("invalid_params", "Choose a supported card action.")
}

func (a *API) applyCardDemoReview(ctx context.Context, p store.CardProfile, demo store.CardDemo, id string) (CardsResponse, error) {
	r, err := a.store.CardDemoReview(ctx, p.ID, id)
	if errors.Is(err, store.ErrNotFound) {
		return CardsResponse{}, NewError("not_found", "Prepare a simulated change first.")
	}
	if err != nil {
		return CardsResponse{}, err
	}
	status := r.Status
	if status == "awaiting_review" {
		approved := false
		// Skip the dialog for a review whose bound state or expiry already changed.
		if a.clock().UnixMilli() < r.ExpiresMs && demo.Linked && demo.Version == r.Version {
			detail := fmt.Sprintf("Simulated issuer only. %s profile. Requested action is %s.", p.Nickname, r.Action)
			if r.Action == "limit" {
				detail = fmt.Sprintf("Simulated issuer only. %s profile. Change the daily card limit from USD %s to USD %s.", p.Nickname, cards.Format(demo.LimitMinor), cards.Format(r.LimitMinor))
			}
			approved, err = a.confirmCard(ctx, "Apply simulated card change?", detail)
			if err != nil {
				return CardsResponse{}, err
			}
		} else {
			// Let the store record the existing state or expiry failure without dispatch.
			approved = true
		}
		status, err = a.store.FinishCardDemoReview(ctx, r, a.clock().UnixMilli(), approved)
		if err != nil {
			return CardsResponse{}, err
		}
	}
	message := map[string]string{
		"applied":   "The simulated issuer applied the reviewed change.",
		"cancelled": "The simulated change was cancelled.",
		"expired":   "The simulated review expired. Prepare the change again.",
		"stale":     "The simulated card changed or was disconnected. Prepare a new review.",
	}[status]
	demo, err = a.store.CardDemo(ctx, p.ID)
	return CardsResponse{Demo: &demo, Message: message}, err
}

// cardChatReviewID names the simulated review of one card tool call: the same call in the
// same turn finds its earlier review instead of opening a second one.
func cardChatReviewID(turnID, action, profileID string, limit int64) string {
	return fmt.Sprintf("card_chat_%x", sha256.Sum256(fmt.Appendf(nil, "%s\x00%s\x00%s\x00%d", turnID, action, profileID, limit)))
}

// cardChatDemo applies one simulated issuer change from chat through the same review and
// native dialog as Wallet > Cards. It returns the review status (applied, cancelled,
// expired, stale), or card_unlinked when no simulated issuer is connected.
func (a *API) cardChatDemo(ctx context.Context, p store.CardProfile, action string, limit int64, reviewID string) (string, store.CardDemo, error) {
	demo, err := a.store.CardDemo(ctx, p.ID)
	if err != nil {
		return "", store.CardDemo{}, err
	}
	if !demo.Linked {
		return "card_unlinked", demo, nil
	}
	review := store.CardDemoReview{ID: reviewID, ProfileID: p.ID, Action: action, LimitMinor: limit, Version: demo.Version, ExpiresMs: a.clock().Add(2 * time.Minute).UnixMilli()}
	if err := a.store.SaveCardDemoReview(ctx, review); err != nil {
		return "", store.CardDemo{}, err
	}
	saved, err := a.store.CardDemoReview(ctx, p.ID, reviewID)
	if err != nil {
		return "", store.CardDemo{}, err
	}
	if saved.Action != action || saved.LimitMinor != limit {
		return "stale", demo, nil
	}
	if _, err := a.applyCardDemoReview(ctx, p, demo, reviewID); err != nil {
		return "", store.CardDemo{}, err
	}
	final, err := a.store.CardDemoReview(ctx, p.ID, reviewID)
	if err != nil {
		return "", store.CardDemo{}, err
	}
	demo, err = a.store.CardDemo(ctx, p.ID)
	return final.Status, demo, err
}

// cardRowsToStore and cardRowsFromStore convert between the domain rows and the store rows,
// so internal/store does not import internal/cards.
func cardRowsToStore(rows []cards.Activity) []store.CardActivityRow {
	out := make([]store.CardActivityRow, len(rows))
	for i, r := range rows {
		out[i] = store.CardActivityRow(r)
	}
	return out
}

func cardRowsFromStore(rows []store.CardActivityRow) []cards.Activity {
	out := make([]cards.Activity, len(rows))
	for i, r := range rows {
		out[i] = cards.Activity(r)
	}
	return out
}
