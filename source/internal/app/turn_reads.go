package app

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"regexp"
	"slices"
	"strings"
	"time"

	"accesslayer/internal/chain/observe"
	"accesslayer/internal/chain/query"
	"accesslayer/internal/core"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

// errAccountChanged refuses a read whose account binding changed during the turn.
var errAccountChanged = deniedError{code: "account_changed",
	message: "The wallet or a saved contact changed during this turn. Tell the user to send the message again."}

// readAccount resolves an account argument of a read. A [NAME_N] handle resolves when the
// tool runs (spec 10.3), and named then maps the address to the handle, so the result names
// the account by the handle the model passed and never by its address.
func (s *toolScope) readAccount(ctx context.Context, handle string, named map[core.Address]string) (core.Address, error) {
	if b, ok := s.aliasBindings[handle]; ok && !b.Contact.IsZero() {
		entry, err := s.privacy.ResolveTrusted(b.Contact)
		if err != nil {
			return core.Address{}, errAccountChanged
		}
		return entry.Address()
	}
	if vault.IsNameHandle(handle) {
		rec, err := s.resolveName(ctx, handle, s.rpcProfile)
		if err != nil {
			return core.Address{}, err
		}
		if named != nil {
			named[rec.address] = handle
		}
		return rec.address, nil
	}
	addr, err := s.resolver().ResolveReadAccount(ctx, handle)
	if err != nil {
		if errors.Is(err, thread.ErrUntrustedHandle) {
			return core.Address{}, turn.RecoverableError{
				Code: "untrusted_handle",
				Data: "Use a trusted account handle ([MY_WALLET], [CONTACT_N], [ADDR_N], or [NAME_N]) from the conversation.",
			}
		}
		if errors.Is(err, thread.ErrWalletChanged) || errors.Is(err, thread.ErrContactChanged) {
			return core.Address{}, errAccountChanged
		}
		return core.Address{}, err
	}
	return addr, nil
}

type chainToolArgs struct {
	Account      string   `json:"account"`
	Asset        string   `json:"asset"`
	Assets       []string `json:"assets"`
	Since        string   `json:"since"`
	Until        string   `json:"until"`
	Counterparty string   `json:"counterparty"`
	OutgoingOnly bool     `json:"outgoing_only"`
	Transaction  string   `json:"transaction"`
}

func (s *toolScope) chainRequest(ctx context.Context, kind string, args chainToolArgs) (query.Request, error) {
	req, _, err := s.prepareRead(ctx, kind, args)
	return req, err
}

// readFilters are the filters Go applied to a read. The tool result reports them so the
// model knows the exact assets, block window, and date/party filters executed.
type readFilters struct {
	Assets       []string `json:"assets,omitempty"`
	Window       string   `json:"window,omitempty"`
	Since        string   `json:"since,omitempty"`
	UntilBefore  string   `json:"until_before,omitempty"`
	Counterparty string   `json:"counterparty,omitempty"`
	OutgoingOnly bool     `json:"outgoing_only,omitempty"`
	// names maps the address of each [NAME_N] account argument to that handle.
	names map[core.Address]string
}

// prepareRead validates the model's read arguments through thread.Resolver and the active
// chain's registered assets, enforcing a bounded activity window.
func (s *toolScope) prepareRead(ctx context.Context, kind string, args chainToolArgs) (query.Request, readFilters, error) {
	req := query.Request{Kind: kind}
	var applied readFilters
	if kind == query.KindExplainTx {
		hash, _, err := s.resolver().ResolveTxHash(ctx, strings.TrimSpace(args.Transaction))
		if err != nil {
			if errors.Is(err, thread.ErrUntrustedHandle) || errors.Is(err, vault.ErrUnknownHandle) {
				return req, applied, turn.RecoverableError{
					Code: "unknown_tx",
					Data: "Use a valid transaction handle ([TX_N] or [EXT_TX_N]) from the conversation.",
				}
			}
			return req, applied, err
		}
		req.Hash = hash
		return req, applied, nil
	}

	applied.names = make(map[core.Address]string)
	account, err := s.readAccount(ctx, strings.TrimSpace(args.Account), applied.names)
	if err != nil {
		return req, applied, err
	}
	req.Account = account

	if kind == query.KindBalance {
		assets, err := s.resolveRequestedAssets(args.Assets)
		if err != nil {
			return req, applied, err
		}
		if len(assets) == 0 {
			if len(s.assets) > 0 {
				assets = slices.Clone(s.assets)
			} else {
				assets = []string{"ETH"}
			}
		}
		req.Assets = assets
		applied.Assets = assets
		return req, applied, nil
	}

	if rawAsset := strings.TrimSpace(args.Asset); rawAsset != "" {
		asset, ok := s.canonicalAsset(rawAsset)
		if !ok {
			return req, applied, turn.RecoverableError{
				Code: "unsupported_asset",
				Data: map[string]any{"asset": rawAsset, "supported_assets": s.assets},
			}
		}
		req.Asset = asset
		applied.Assets = []string{asset}
	} else {
		applied.Assets = slices.Clone(s.assets)
	}

	now := time.Now()
	if s.api != nil {
		now = s.api.clock()
	}
	loc := now.In(time.Local)
	if strings.TrimSpace(args.Since) != "" {
		t, ok := parseActivityBound(args.Since, loc, false)
		if !ok {
			return req, applied, turn.RecoverableError{
				Code: "invalid_date_range",
				Data: "Use YYYY-MM-DD dates, YYYY-MM-DD HH:MM times, or today/yesterday for since and until.",
			}
		}
		req.Since = t
	}
	if strings.TrimSpace(args.Until) != "" {
		t, ok := parseActivityBound(args.Until, loc, true)
		if !ok {
			return req, applied, turn.RecoverableError{
				Code: "invalid_date_range",
				Data: "Use YYYY-MM-DD dates, YYYY-MM-DD HH:MM times, or today/yesterday for since and until.",
			}
		}
		req.Until = t
	}
	if req.Since.IsZero() {
		// No since: the last 30 days, read by the range path plus the recent-block scan.
		from := now
		if !req.Until.IsZero() {
			from = req.Until
		}
		req.Since = from.Add(-defaultActivityWindow)
	}
	if !req.Until.IsZero() && !req.Since.Before(req.Until) {
		return req, applied, turn.RecoverableError{
			Code: "invalid_date_range",
			Data: "since must be earlier than until.",
		}
	}

	req.OutgoingOnly = args.OutgoingOnly
	applied.Window = "the requested time range"
	if strings.TrimSpace(args.Since) == "" {
		applied.Window = "the last 30 days"
	} else {
		applied.Since = req.Since.Format(time.DateOnly)
	}
	if until := req.Until; !until.IsZero() && until.Equal(time.Date(until.Year(), until.Month(), until.Day(), 0, 0, 0, 0, until.Location())) {
		applied.UntilBefore = until.Format(time.DateOnly)
	}
	applied.OutgoingOnly = req.OutgoingOnly

	if cp := strings.TrimSpace(args.Counterparty); cp != "" {
		cpAddr, err := s.readAccount(ctx, cp, applied.names)
		if err != nil {
			return req, applied, err
		}
		req.Counterparty = cpAddr
		applied.Counterparty = cp
	}
	req.ReceiptHashes, err = s.localReceiptHashes(ctx, req)
	return req, applied, err
}

func (s *toolScope) canonicalAsset(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	if len(s.assets) == 0 {
		return strings.ToUpper(trimmed), true
	}
	for _, a := range s.assets {
		if strings.EqualFold(a, trimmed) {
			return a, true
		}
	}
	return "", false
}

func (s *toolScope) resolveRequestedAssets(requested []string) ([]string, error) {
	if len(requested) == 0 {
		return nil, nil
	}
	var out []string
	for _, raw := range requested {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		asset, ok := s.canonicalAsset(trimmed)
		if !ok {
			return nil, turn.RecoverableError{
				Code: "unsupported_asset",
				Data: map[string]any{"asset": raw, "supported_assets": s.assets},
			}
		}
		if !slices.Contains(out, asset) {
			out = append(out, asset)
		}
	}
	return out, nil
}

func parseActivityBound(raw string, now time.Time, isUntil bool) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	year, month, day := now.Date()
	midnight := time.Date(year, month, day, 0, 0, 0, 0, now.Location())
	switch strings.ToLower(s) {
	case "today":
		if isUntil {
			return now, true
		}
		return midnight, true
	case "yesterday":
		if isUntil {
			return midnight, true
		}
		return midnight.AddDate(0, 0, -1), true
	}
	if t, err := time.ParseInLocation(time.DateOnly, s, now.Location()); err == nil {
		return t, true
	}
	// A date with a time of day, in the user's local time ("2026-11-29 14:30").
	for _, layout := range []string{"2006-01-02 15:04", "2006-01-02T15:04", "2006-01-02 15:04:05", "2006-01-02T15:04:05"} {
		if t, err := time.ParseInLocation(layout, s, now.Location()); err == nil {
			return t, true
		}
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, true
	}
	return time.Time{}, false
}

func (s *toolScope) localReceiptHashes(ctx context.Context, req query.Request) ([][32]byte, error) {
	if s.api == nil || s.api.executionStore == nil {
		return nil, nil
	}
	receipts, err := s.api.executionStore.ListExecutionReceipts(ctx)
	if err != nil {
		return nil, err
	}
	var hashes [][32]byte
	for _, entry := range receipts {
		observation := entry.Receipt.Observation
		if entry.Receipt.ChainID != s.rpcProfile.ChainID || observation.Status != observe.Succeeded ||
			observation.TxHash == ([32]byte{}) || slices.Contains(hashes, observation.TxHash) ||
			(req.OutgoingOnly && observation.Sender != req.Account) {
			continue
		}
		for _, payment := range entry.Payments {
			if payment.ChainID != s.rpcProfile.ChainID || (req.Asset != "" && payment.Asset != req.Asset) {
				continue
			}
			outgoing := payment.From == req.Account && (req.Counterparty.IsZero() || payment.To == req.Counterparty)
			incoming := !req.OutgoingOnly && payment.To == req.Account && (req.Counterparty.IsZero() || payment.From == req.Counterparty)
			if outgoing || incoming {
				hashes = append(hashes, observation.TxHash)
				break
			}
		}
		if len(hashes) == query.MaxActivityReceiptHashes {
			break
		}
	}
	return hashes, nil
}

func (s *toolScope) readQuery(kind string) func(context.Context, json.RawMessage) (json.RawMessage, error) {
	return func(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
		var args chainToolArgs
		if err := json.Unmarshal(raw, &args); err != nil {
			return nil, err
		}
		req, applied, err := s.prepareRead(ctx, kind, args)
		if err != nil {
			return nil, err
		}
		rt, err := s.api.openChainAtProfile(ctx, s.rpcProfile.ChainID, &s.rpcProfile)
		if err != nil {
			return nil, err
		}
		defer rt.close()
		var r query.Result
		if s.useRangeActivity(req) {
			// An older time range: blocks found by timestamp, the watcher's record, and
			// token logs (activity_range.go), instead of the recent-block scan.
			var recent []query.Transaction
			if strings.TrimSpace(args.Since) == "" {
				// The default window also scans the latest blocks: pending and not yet
				// recorded transactions, and plain ETH transfers of any account.
				scan := req
				scan.Since = time.Time{}
				rr, err := (&query.Service{Reader: rt.reader, RPC: rt.rpc, Registry: rt.registry}).Execute(ctx, scan)
				if err != nil {
					return nil, err
				}
				recent = rr.Transactions
			}
			r, err = s.rangeActivity(ctx, rt, req, recent)
		} else {
			r, err = (&query.Service{Reader: rt.reader, RPC: rt.rpc, Registry: rt.registry}).Execute(ctx, req)
		}
		if errors.Is(err, query.ErrNotFound) {
			return nil, turn.RecoverableError{Code: "tx_not_found", Retry: turn.RetryNever}
		}
		if err != nil {
			return nil, err
		}
		if req.Kind == query.KindActivity {
			if err := s.api.flagLookalikeSenders(ctx, s.rpcProfile.ChainID, req.Account, &r); err != nil {
				return nil, err
			}
		}
		s.counterparties = append(s.counterparties, r.Counterparties...)
		return s.screenRead(ctx, req, applied, r)
	}
}

// screenChainResult is the model's view of a chain read (resultBuilder.chainRead).
func (s *toolScope) screenChainResult(ctx context.Context, req query.Request, result query.Result) (json.RawMessage, error) {
	return s.screenRead(ctx, req, readFilters{}, result)
}

// screenRead is screenChainResult that also states the filters the read applied, and
// records the external transaction handles that an activity read discovered.
func (s *toolScope) screenRead(ctx context.Context, req query.Request, applied readFilters, result query.Result) (json.RawMessage, error) {
	data, discovered, err := s.out.chainRead(ctx, req, applied, result, s.typedAmounts)
	if err != nil {
		return nil, err
	}
	chainLabel := "on-chain activity"
	if req.Kind == query.KindBalance {
		chainLabel = "wallet balance"
	} else if req.Kind == query.KindExplainTx {
		chainLabel = "transaction details"
	}
	s.recordExternalHandles(ctx, string(data), store.ExternalSourceChainRead, req.Kind, chainLabel)
	for _, h := range discovered {
		if s.discoveredTX == nil {
			s.discoveredTX = make(map[string]bool)
		}
		s.discoveredTX[h] = true
	}
	return data, nil
}

var (
	typedPlainRe     = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)?$`)
	typedDotGroupRe  = regexp.MustCompile(`^[1-9][0-9]{0,2}\.[0-9]{3}$`)
	typedGroupedRe   = regexp.MustCompile(`^[0-9]{1,3}(?:,[0-9]{3})+(?:\.[0-9]+)?$`)
	canonicalTxHashR = regexp.MustCompile(`^0[xX][0-9a-fA-F]{64}$`)
)

func isCanonicalTxHash(hash string) bool {
	return canonicalTxHashR.MatchString(hash)
}

// coversTypedAmount reports whether a balance of units, in base units with decimals, is at
// least digits, an amount the user typed. ok is false when digits are locale-ambiguous
// (such as "1,250" or "1.250").
func coversTypedAmount(units *big.Int, decimals uint8, digits string) (enough, ok bool) {
	switch {
	case typedDotGroupRe.MatchString(digits):
		return false, false
	case typedGroupedRe.MatchString(digits) && (strings.Contains(digits, ".") || strings.Count(digits, ",") > 1):
		digits = strings.ReplaceAll(digits, ",", "")
	case !typedPlainRe.MatchString(digits):
		return false, false
	}
	whole, frac, _ := strings.Cut(digits, ".")
	amount, _ := new(big.Int).SetString(whole+frac, 10)
	ten := big.NewInt(10)
	have := new(big.Int).Mul(units, new(big.Int).Exp(ten, big.NewInt(int64(len(frac))), nil))
	need := amount.Mul(amount, new(big.Int).Exp(ten, big.NewInt(int64(decimals)), nil))
	return have.Cmp(need) >= 0, true
}
