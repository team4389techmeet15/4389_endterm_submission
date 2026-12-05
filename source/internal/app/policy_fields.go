package app

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/turn"
)

// originAndAuthority maps a vault entry's provenance and trust class to the closed origin
// and authority class that turn.Decide and PolicyTrace read. Derived calc_eval amounts stay
// AuthUntrusted because calc_eval can ingest chain balances or model-chosen scalars.
func originAndAuthority(e vault.Entry) (turn.Origin, turn.AuthorityClass) {
	switch e.SourceOrigin {
	case vault.OriginUser:
		if e.TrustClass == vault.TrustTrusted {
			return turn.OriginUser, turn.AuthUser
		}
		return turn.OriginPage, turn.AuthUntrusted
	case vault.OriginContactBook, vault.OriginGlobalMemory:
		if e.TrustClass == vault.TrustTrusted {
			return turn.OriginSaved, turn.AuthUser
		}
		return turn.OriginPage, turn.AuthUntrusted
	case vault.OriginCalc:
		return turn.OriginDerived, turn.AuthUntrusted
	case vault.OriginChainRead:
		return turn.OriginChain, turn.AuthUntrusted
	case vault.OriginWeb:
		return turn.OriginPage, turn.AuthUntrusted
	default:
		if e.TrustClass == vault.TrustTrusted {
			return turn.OriginUser, turn.AuthUser
		}
		return turn.OriginPage, turn.AuthUntrusted
	}
}

func (s *toolScope) handleInRequest(handle string) bool {
	return handle != "" && strings.Contains(s.ingress.ScreenedText, handle)
}

func (s *toolScope) effectiveRequestRecipients() []string {
	if len(s.requestRecipients) > 0 {
		return s.requestRecipients
	}
	return extractRequestRecipients(s.ingress.ScreenedText, s.aliasBindings)
}

// trustedAccountAddress returns the normalized canonical address behind handle when handle
// refers to a trusted contact or user-typed address in the vault (directly or through a
// turn alias binding).
func (s *toolScope) trustedAccountAddress(handle string) (string, bool) {
	if s.privacy == nil || handle == "" {
		return "", false
	}
	if b, ok := s.aliasBindings[handle]; ok && !b.Contact.IsZero() {
		if e, err := s.privacy.ResolveTrusted(b.Contact); err == nil && e.CanonicalValue != "" {
			return strings.ToLower(e.CanonicalValue), true
		}
	}
	if e, ok := s.privacy.Entry(handle); ok && e.TrustClass == vault.TrustTrusted &&
		(e.Kind == vault.KindContact || e.Kind == vault.KindAddress) && e.CanonicalValue != "" {
		return strings.ToLower(e.CanonicalValue), true
	}
	return "", false
}

// recipientInRequest reports whether handle matches a recipient named in the current
// request scope and whether the current request names any recipient at all.
func (s *toolScope) recipientInRequest(handle string) (inRequest, requestHasRecipient bool) {
	recs := s.effectiveRequestRecipients()
	if len(recs) == 0 {
		return false, false
	}
	if handle == "" {
		return false, true
	}
	if slices.Contains(recs, handle) {
		return true, true
	}
	if b, ok := s.aliasBindings[handle]; ok && !b.Contact.IsZero() && slices.Contains(recs, b.Contact.Handle()) {
		return true, true
	}
	if wantAddr, ok := s.trustedAccountAddress(handle); ok {
		for _, rh := range recs {
			if reqAddr, rok := s.trustedAccountAddress(rh); rok && reqAddr == wantAddr {
				return true, true
			}
		}
	}
	return false, true
}

func (s *toolScope) fieldForURL(handle string) turn.Field {
	handle = strings.TrimSpace(handle)
	f := turn.Field{
		Name:      "url",
		Role:      turn.RoleURL,
		Origin:    turn.OriginModel,
		Authority: turn.AuthUntrusted,
		InRequest: s.handleInRequest(handle),
	}
	if s.privacy != nil {
		if e, ok := s.privacy.Entry(handle); ok && e.Kind == vault.KindURL {
			if e.TrustClass == vault.TrustTrusted {
				f.Origin, f.Authority = turn.OriginUser, turn.AuthUser
			} else {
				f.Origin, f.Authority = turn.OriginPage, turn.AuthUntrusted
			}
			return f
		}
	}
	if _, ok := s.discoveredURLs[handle]; ok {
		f.Origin, f.Authority = turn.OriginPage, turn.AuthUntrusted
	}
	return f
}

func (s *toolScope) fieldForAccount(ctx context.Context, name string, role turn.FieldRole, handle string) turn.Field {
	handle = strings.TrimSpace(handle)
	inReq, reqHas := s.recipientInRequest(handle)
	f := turn.Field{
		Name:           name,
		Role:           role,
		Origin:         turn.OriginModel,
		Authority:      turn.AuthUntrusted,
		InRequest:      inReq,
		RequestHasKind: reqHas,
	}
	if handle == vault.MyWalletHandle {
		f.Origin, f.Authority = turn.OriginSaved, turn.AuthUser
		return f
	}
	if b, ok := s.aliasBindings[handle]; ok && !b.Contact.IsZero() && s.privacy != nil {
		if entry, err := s.privacy.ResolveTrusted(b.Contact); err == nil {
			f.Origin, f.Authority = originAndAuthority(entry)
			return f
		}
	}
	if vault.IsNameHandle(handle) {
		if _, ok := s.names[handle]; ok {
			f.Origin, f.Authority = turn.OriginUser, turn.AuthUser
		} else if s.privacy != nil {
			if name, err := s.resolver().ResolveENSName(ctx, handle); err == nil && name != "" {
				f.Origin, f.Authority = turn.OriginSaved, turn.AuthUser
			}
		}
		return f
	}
	if s.privacy != nil {
		if e, ok := s.privacy.Entry(handle); ok {
			f.Origin, f.Authority = originAndAuthority(e)
		}
	}
	return f
}

func (s *toolScope) fieldForAmount(name, raw string) turn.Field {
	raw = strings.TrimSpace(raw)
	f := turn.Field{
		Name:      name,
		Role:      turn.RoleAmount,
		Origin:    turn.OriginModel,
		Authority: turn.AuthUntrusted,
	}
	if raw == "" {
		return f
	}
	if vault.IsAmountHandle(raw) {
		f.InRequest = s.handleInRequest(raw)
		if s.privacy != nil {
			if e, ok := s.privacy.Entry(raw); ok {
				f.Origin, f.Authority = originAndAuthority(e)
			}
		}
		return f
	}
	if s.screened != "" && typedVisibly(s.screened, raw) {
		f.Origin, f.Authority, f.InRequest = turn.OriginUser, turn.AuthUser, true
	}
	return f
}

func (s *toolScope) fieldForAsset(name, symbol string) turn.Field {
	symbol = strings.TrimSpace(symbol)
	f := turn.Field{
		Name:      name,
		Role:      turn.RoleAsset,
		Origin:    turn.OriginModel,
		Authority: turn.AuthUntrusted,
	}
	if symbol != "" && slices.ContainsFunc(s.assets, func(a string) bool { return strings.EqualFold(a, symbol) }) {
		f.Origin, f.Authority = turn.OriginPublicContract, turn.AuthProtocol
	}
	return f
}

func (s *toolScope) extractFetchURL(_ context.Context, raw json.RawMessage) ([]turn.Field, error) {
	var args struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, nil
	}
	return []turn.Field{s.fieldForURL(args.URL)}, nil
}

// extractTransferFields resolves recipient, amount, and asset provenance for draft_transfer.
// It emits recipient and amount per transfer (capped at 10 transfers by schema) plus at most
// one summary field for listed assets and one for unlisted assets (max 22 fields) so
// unlisted assets are always flagged while keeping PolicyTrace under its 4096-byte limit.
func (s *toolScope) extractTransferFields(ctx context.Context, raw json.RawMessage) ([]turn.Field, error) {
	var req transferArgs
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, nil
	}
	fields := make([]turn.Field, 0, len(req.Transfers)*2+2)
	seenListed, seenUnlisted := false, false
	for i, item := range req.Transfers {
		recField := s.fieldForAccount(ctx, "transfers", turn.RoleRecipient, item.Recipient)
		recField.HasIndex, recField.Index = true, i
		fields = append(fields,
			recField,
			s.fieldForAmount("transfers", item.Amount),
		)
		key := strings.ToUpper(strings.TrimSpace(item.Asset))
		if key == "" {
			continue
		}
		af := s.fieldForAsset("transfers", item.Asset)
		if af.Authority == turn.AuthProtocol {
			if !seenListed {
				seenListed = true
				fields = append(fields, af)
			}
		} else if !seenUnlisted {
			seenUnlisted = true
			fields = append(fields, af)
		}
	}
	return fields, nil
}

func (s *toolScope) extractSwapFields(_ context.Context, raw json.RawMessage) ([]turn.Field, error) {
	var req swapArgs
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, nil
	}
	// A swap sized from the amount to receive takes its amount from receive.
	amount := s.fieldForAmount("amount", req.Amount)
	if req.Receive != "" {
		amount = s.fieldForAmount("receive", req.Receive)
	}
	return []turn.Field{
		s.fieldForAsset("sell_asset", req.SellAsset),
		s.fieldForAsset("buy_asset", req.BuyAsset),
		amount,
	}, nil
}

func (s *toolScope) extractActionFields(_ context.Context, raw json.RawMessage) ([]turn.Field, error) {
	var req actionArgs
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, nil
	}
	fields := []turn.Field{{Name: "action", Role: turn.RoleTarget, Origin: turn.OriginPublicContract, Authority: turn.AuthProtocol}}
	if req.Amount != "" {
		fields = append(fields, s.fieldForAmount("amount", req.Amount))
	}
	if req.Asset != "" {
		fields = append(fields, s.fieldForAsset("asset", req.Asset))
	}
	return fields, nil
}

func (s *toolScope) extractMorphoFields(_ context.Context, raw json.RawMessage) ([]turn.Field, error) {
	var req struct {
		Action string `json:"action"`
		Target string `json:"target"`
		Amount string `json:"amount"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, nil
	}
	fields := []turn.Field{
		{Name: "action", Role: turn.RoleTarget, Origin: turn.OriginPublicContract, Authority: turn.AuthProtocol},
		{Name: "target", Role: turn.RoleTarget, Origin: turn.OriginModel, Authority: turn.AuthUntrusted},
	}
	if req.Amount != "" {
		fields = append(fields, s.fieldForAmount("amount", req.Amount))
	}
	return fields, nil
}

func (s *toolScope) extractDiscardDraftFields(_ context.Context, raw json.RawMessage) ([]turn.Field, error) {
	var req struct {
		Draft string `json:"draft"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, nil
	}
	return []turn.Field{{Name: "draft", Role: turn.RoleTarget, Origin: turn.OriginSaved, Authority: turn.AuthUser}}, nil
}

func (s *toolScope) extractSaveContactFields(ctx context.Context, raw json.RawMessage) ([]turn.Field, error) {
	var req struct {
		Address string `json:"address"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, nil
	}
	return []turn.Field{s.fieldForAccount(ctx, "address", turn.RoleRecipient, req.Address)}, nil
}

func (s *toolScope) extractSaveOrderFields(_ context.Context, raw json.RawMessage) ([]turn.Field, error) {
	var req savedOrderArgs
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, nil
	}
	fields := []turn.Field{{Name: "action", Role: turn.RoleTarget, Origin: turn.OriginPublicContract, Authority: turn.AuthProtocol}}
	if req.Amount != "" {
		fields = append(fields, s.fieldForAmount("amount", req.Amount))
	}
	if req.Asset != "" {
		fields = append(fields, s.fieldForAsset("asset", req.Asset))
	}
	if req.AssetOut != "" {
		fields = append(fields, s.fieldForAsset("asset_out", req.AssetOut))
	}
	if req.Price != "" {
		fields = append(fields, s.fieldForAmount("price", req.Price))
	}
	return fields, nil
}

func (s *toolScope) extractCancelOrderFields(_ context.Context, raw json.RawMessage) ([]turn.Field, error) {
	var req struct {
		Order string `json:"order"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, nil
	}
	return []turn.Field{{Name: "order", Role: turn.RoleTarget, Origin: turn.OriginSaved, Authority: turn.AuthUser}}, nil
}

func (s *toolScope) extractMemorySaveFields(ctx context.Context, raw json.RawMessage) ([]turn.Field, error) {
	var req struct {
		Key     string `json:"key"`
		Contact string `json:"contact"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, nil
	}
	fields := []turn.Field{{Name: "key", Role: turn.RoleTarget, Origin: turn.OriginModel, Authority: turn.AuthUntrusted}}
	if req.Contact != "" {
		fields = append(fields, s.fieldForAccount(ctx, "contact", turn.RoleRecipient, req.Contact))
	}
	return fields, nil
}

// extractMemoryNoteFields describes a memory_note call: the text of a save is the model's
// quote, which Go checks against the user's message before the dialog; the note of a forget
// names a saved note, which the dialog shows.
func (s *toolScope) extractMemoryNoteFields(_ context.Context, raw json.RawMessage) ([]turn.Field, error) {
	var req struct {
		Action string `json:"action"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, nil
	}
	if req.Action == "forget" {
		return []turn.Field{{Name: "note", Role: turn.RoleTarget, Origin: turn.OriginSaved, Authority: turn.AuthUser}}, nil
	}
	return []turn.Field{{Name: "text", Role: turn.RoleTarget, Origin: turn.OriginModel, Authority: turn.AuthUntrusted}}, nil
}

func (s *toolScope) extractCardsImportFields(_ context.Context, raw json.RawMessage) ([]turn.Field, error) {
	var req struct {
		Card string `json:"card"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, nil
	}
	return []turn.Field{{Name: "card", Role: turn.RoleTarget, Origin: turn.OriginSaved, Authority: turn.AuthUser}}, nil
}

func (s *toolScope) extractCardsSimulateFields(_ context.Context, raw json.RawMessage) ([]turn.Field, error) {
	var req cardArgs
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, nil
	}
	fields := []turn.Field{{Name: "action", Role: turn.RoleTarget, Origin: turn.OriginSaved, Authority: turn.AuthUser}}
	if req.LimitUSD != "" {
		fields = append(fields, s.fieldForAmount("limit_usd", req.LimitUSD))
	}
	return fields, nil
}

func (s *toolScope) extractWatchAckFields(_ context.Context, raw json.RawMessage) ([]turn.Field, error) {
	var req struct {
		AlertID string `json:"alert_id"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, nil
	}
	return []turn.Field{{Name: "alert_id", Role: turn.RoleTarget, Origin: turn.OriginSaved, Authority: turn.AuthUser}}, nil
}

func (s *toolScope) extractWatchExpectFields(ctx context.Context, raw json.RawMessage) ([]turn.Field, error) {
	var req struct {
		Action string `json:"action"`
		Token  string `json:"token"`
		Amount string `json:"amount"`
		From   string `json:"from"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, nil
	}
	fields := []turn.Field{{Name: "action", Role: turn.RoleTarget, Origin: turn.OriginSaved, Authority: turn.AuthUser}}
	if req.Token != "" {
		fields = append(fields, s.fieldForAsset("token", req.Token))
	}
	if req.Amount != "" {
		fields = append(fields, s.fieldForAmount("amount", req.Amount))
	}
	if req.From != "" {
		fields = append(fields, s.fieldForAccount(ctx, "from", turn.RoleRecipient, req.From))
	}
	return fields, nil
}

// extractContractLookupFields tags pinned public contracts with OriginPublicContract/AuthProtocol
// so read-only lookups of pinned protocols stay allowed under ConvPrivate && ConvUntrusted,
// while unpinned/external addresses remain guarded by VHA-007.
func (s *toolScope) extractContractLookupFields(_ context.Context, raw json.RawMessage) ([]turn.Field, error) {
	var req struct {
		Contract string `json:"contract"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, nil
	}
	target := strings.TrimSpace(req.Contract)
	if _, ok := lookupPinned(s.pinnedContracts(), target); ok {
		return []turn.Field{{Name: "contract", Role: turn.RoleTarget, Origin: turn.OriginPublicContract, Authority: turn.AuthProtocol}}, nil
	}
	return []turn.Field{{Name: "contract", Role: turn.RoleTarget, Origin: turn.OriginPage, Authority: turn.AuthUntrusted}}, nil
}

// extractContractReadFields tags pinned public targets and pinned-only arguments as
// OriginPublicContract/AuthProtocol; any unpinned target or free-form model argument (such as
// uint256/bytes32 exfil bytes) is tagged untrusted so VHA-007 denies it under trifecta.
func (s *toolScope) extractContractReadFields(_ context.Context, raw json.RawMessage) ([]turn.Field, error) {
	var req struct {
		Contract string   `json:"contract"`
		Args     []string `json:"args"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, nil
	}
	pinned := s.pinnedContracts()
	fields := make([]turn.Field, 0, 1+len(req.Args))
	if _, ok := lookupPinned(pinned, strings.TrimSpace(req.Contract)); ok {
		fields = append(fields, turn.Field{Name: "contract", Role: turn.RoleTarget, Origin: turn.OriginPublicContract, Authority: turn.AuthProtocol})
	} else {
		fields = append(fields, turn.Field{Name: "contract", Role: turn.RoleTarget, Origin: turn.OriginPage, Authority: turn.AuthUntrusted})
	}
	for i, arg := range req.Args {
		name := fmt.Sprintf("args[%d]", i)
		if _, ok := lookupPinned(pinned, strings.TrimSpace(arg)); ok {
			fields = append(fields, turn.Field{Name: name, Role: turn.RoleTarget, Origin: turn.OriginPublicContract, Authority: turn.AuthProtocol})
		} else {
			fields = append(fields, turn.Field{Name: name, Role: turn.RoleAmount, Origin: turn.OriginModel, Authority: turn.AuthUntrusted})
		}
	}
	return fields, nil
}
