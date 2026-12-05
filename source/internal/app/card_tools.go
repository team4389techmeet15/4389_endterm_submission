package app

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"strings"
	"time"

	"accesslayer/internal/cards"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

// Card tools (step 15 of the lead's review of PR #22, Proposal DA-106). They read and change
// only local synthetic card data, so they send nothing off the computer. Each returns typed
// facts; card amounts pass the result builder, which hides them behind handles in the strict
// privacy modes.

var (
	// cardReadSpec reads local synthetic card data.
	cardReadSpec = turn.Spec{Reads: turn.ReadsPrivate}
	// cardWriteSpec changes local card data after a native dialog.
	cardWriteSpec = turn.Spec{Reads: turn.ReadsPrivate, Effect: turn.EffectLocalWrite}
)

const cardNameArgument = `{"type":"string","maxLength":64}`

type cardArgs struct {
	Action   string `json:"action"`
	Card     string `json:"card"`
	Period   string `json:"period"`
	LimitUSD string `json:"limit_usd"`
}

func (s *toolScope) cardTools() turn.Catalog {
	card := `"card":` + cardNameArgument
	tools := turn.Catalog{
		turnTool{
			name: "cards_list", spec: cardReadSpec, api: s.api,
			description: "List local sample card profiles with activity dates and simulated issuer state.",
			schema:      schema(``, ``), execute: s.cardsList,
		},
		turnTool{
			name: "cards_totals", spec: cardReadSpec, api: s.api,
			description: "Sum imported sample card activity per card and currency. Omit card or period for all.",
			schema:      schema(card+`,"period":{"type":"string","enum":["this month","last month"]}`, ``), execute: s.cardsTotals,
		},
	}
	if s.api == nil || s.api.prompter != nil {
		tools = append(tools,
			turnTool{
				name: "cards_import", spec: cardWriteSpec, api: s.api,
				description: "Import the bundled synthetic statement into a card after a native dialog.",
				schema:      schema(card, `"card"`), extract: s.extractCardsImportFields, execute: s.cardsImport,
			},
			turnTool{
				name: "cards_simulate", spec: cardWriteSpec, api: s.api,
				description: "Change a card's simulated issuer after a native dialog.",
				schema:      schema(`"action":{"type":"string","enum":["freeze","unfreeze","limit"]},`+card+`,"limit_usd":`+numberArgument, `"action"`),
				extract:     s.extractCardsSimulateFields,
				execute:     s.cardSimulationTool,
			},
		)
	}
	return tools
}

func parseCardArgs(raw json.RawMessage) (cardArgs, error) {
	var a cardArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return cardArgs{}, turn.RecoverableError{Code: "invalid_arguments"}
	}
	return a, nil
}

// cardProfiles lists the profiles that name matches: a nickname, a sample provider name or
// ID, or every profile for an empty name.
func (a *API) cardProfiles(ctx context.Context, name string) ([]store.CardProfile, error) {
	if err := a.requireStore(); err != nil {
		return nil, err
	}
	all, err := a.store.CardProfiles(ctx)
	if err != nil {
		return nil, err
	}
	name = strings.TrimSpace(name)
	provider := ""
	for _, p := range cards.Providers() {
		if strings.EqualFold(name, p.Name) || name == p.ID {
			provider = p.ID
		}
	}
	var out []store.CardProfile
	for _, p := range all {
		if name == "" || strings.EqualFold(p.Nickname, name) || p.Provider == provider {
			out = append(out, p)
		}
	}
	return out, nil
}

// oneCard is the single profile that name matches.
func (a *API) oneCard(ctx context.Context, name string) (store.CardProfile, error) {
	matches, err := a.cardProfiles(ctx, name)
	if err != nil {
		return store.CardProfile{}, err
	}
	switch len(matches) {
	case 0:
		return store.CardProfile{}, turn.RecoverableError{Code: "card_not_found"}
	case 1:
		return matches[0], nil
	}
	names := make([]string, len(matches))
	for i, p := range matches {
		names[i] = p.Nickname
	}
	return store.CardProfile{}, turn.RecoverableError{Code: "card_ambiguous", Data: map[string][]string{"cards": names}}
}

func (s *toolScope) cardsList(ctx context.Context, _ json.RawMessage) (json.RawMessage, error) {
	profiles, err := s.api.cardProfiles(ctx, "")
	if err != nil {
		return nil, err
	}
	type issuer struct {
		Frozen     bool   `json:"frozen"`
		DailyLimit string `json:"daily_limit"`
	}
	type row struct {
		Card         string  `json:"card"`
		Provider     string  `json:"provider"`
		ActivityFrom string  `json:"activity_from,omitempty"`
		ActivityTo   string  `json:"activity_to,omitempty"`
		ImportedAt   string  `json:"imported_at,omitempty"`
		Issuer       *issuer `json:"simulated_issuer,omitempty"`
	}
	out := struct {
		Cards []row  `json:"cards"`
		Note  string `json:"note,omitempty"`
	}{Cards: make([]row, len(profiles))}
	batch := s.out.amounts()
	for i, p := range profiles {
		provider, _ := cards.FindProvider(p.Provider)
		out.Cards[i] = row{Card: p.Nickname, Provider: provider.Name}
		if p.ImportedMs > 0 {
			out.Cards[i].ActivityFrom, out.Cards[i].ActivityTo = p.From, p.To
			out.Cards[i].ImportedAt = time.UnixMilli(p.ImportedMs).UTC().Format(time.DateOnly)
		}
		demo, err := s.api.store.CardDemo(ctx, p.ID)
		if err != nil {
			return nil, err
		}
		if demo.Linked {
			is := &issuer{Frozen: demo.Frozen}
			out.Cards[i].Issuer = is
			batch.balance(big.NewInt(demo.LimitMinor), 2, "USD", func(v string) { is.DailyLimit = v })
		}
	}
	if out.Note, err = batch.register(ctx); err != nil {
		return nil, err
	}
	return json.Marshal(out)
}

func (s *toolScope) cardsTotals(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	a, err := parseCardArgs(raw)
	if err != nil {
		return nil, err
	}
	profiles, err := s.api.cardProfiles(ctx, a.Card)
	if err != nil {
		return nil, err
	}
	if len(profiles) == 0 && a.Card != "" {
		return nil, turn.RecoverableError{Code: "card_not_found"}
	}
	type total struct {
		Currency  string `json:"currency"`
		Purchases string `json:"purchases"`
		Refunds   string `json:"refunds"`
		Holds     string `json:"holds"`
	}
	type row struct {
		Card   string  `json:"card"`
		From   string  `json:"from"`
		To     string  `json:"to"`
		Rows   int     `json:"activity_rows"`
		Totals []total `json:"totals"`
	}
	out := struct {
		Cards []row  `json:"cards"`
		Note  string `json:"note,omitempty"`
	}{Cards: make([]row, len(profiles))}
	batch := s.out.amounts()
	for i, p := range profiles {
		report, err := s.api.readCardReport(ctx, p, a.Period, 0)
		if err != nil {
			return nil, err
		}
		r := &out.Cards[i]
		*r = row{Card: p.Nickname, From: report.From, To: report.To, Rows: report.Count, Totals: make([]total, len(report.Totals))}
		for j, t := range report.Totals {
			tt := &r.Totals[j]
			tt.Currency = t.Currency
			batch.balance(big.NewInt(t.Purchases), 2, t.Currency, func(v string) { tt.Purchases = v })
			batch.balance(big.NewInt(t.Refunds), 2, t.Currency, func(v string) { tt.Refunds = v })
			batch.balance(big.NewInt(t.Holds), 2, t.Currency, func(v string) { tt.Holds = v })
		}
	}
	if out.Note, err = batch.register(ctx); err != nil {
		return nil, err
	}
	return json.Marshal(out)
}

func (s *toolScope) cardsImport(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	a, err := parseCardArgs(raw)
	if err != nil {
		return nil, err
	}
	p, err := s.api.oneCard(ctx, a.Card)
	if err != nil {
		return nil, err
	}
	statement, err := cards.Parse(cards.Sample(s.api.clock().UTC().Format(time.DateOnly)))
	if err != nil {
		return nil, err
	}
	status, err := s.api.importCardStatement(ctx, p, statement)
	if errors.Is(err, store.ErrCardOverlap) {
		return nil, turn.RecoverableError{Code: "card_import_overlap", Retry: turn.RetryNever}
	}
	if err != nil {
		return nil, err
	}
	if status == cardImportCancelled {
		return nil, declinedError{message: "The user declined to import the sample card statement."}
	}
	return json.Marshal(struct {
		Card   string `json:"card"`
		Status string `json:"status"`
		Rows   int    `json:"activity_rows"`
		From   string `json:"from"`
		To     string `json:"to"`
	}{p.Nickname, status, len(statement.Rows), statement.From, statement.To})
}

func (s *toolScope) cardSimulationTool(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	a, err := parseCardArgs(raw)
	if err != nil {
		return nil, err
	}
	p, err := s.api.oneCard(ctx, a.Card)
	if err != nil {
		return nil, err
	}
	action := a.Action
	if action != "freeze" && action != "unfreeze" && action != "limit" {
		return nil, turn.RecoverableError{Code: "invalid_arguments"}
	}
	var limit int64
	if action == "limit" {
		usd, err := s.needNumber(ctx, a.LimitUSD, "limit_usd")
		if err != nil {
			return nil, err
		}
		var ok bool
		if limit, ok = cards.ParseMinor(usd); !ok || limit > 9999999999 {
			return nil, turn.RecoverableError{Code: "invalid_amount"}
		}
	}
	status, demo, err := s.api.cardChatDemo(ctx, p, action, limit, cardChatReviewID(s.turnID, action, p.ID, limit))
	if err != nil {
		return nil, err
	}
	if status == "cancelled" {
		return nil, declinedError{message: "The user declined the simulated card change."}
	}
	out := struct {
		Card       string `json:"card"`
		Status     string `json:"status"`
		Frozen     bool   `json:"frozen"`
		DailyLimit string `json:"daily_limit"`
		Note       string `json:"note,omitempty"`
	}{Card: p.Nickname, Status: status, Frozen: demo.Frozen}
	batch := s.out.amounts()
	batch.balance(big.NewInt(demo.LimitMinor), 2, "USD", func(v string) { out.DailyLimit = v })
	if out.Note, err = batch.register(ctx); err != nil {
		return nil, err
	}
	return json.Marshal(out)
}
