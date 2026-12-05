package app

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"strings"
	"time"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
	"accesslayer/internal/walletbridge"
)

// Chat tools for Railgun private payments (Proposal DA-141). private_send starts the same
// shield or transfer as the Private wallet panel: Go shows its review dialog, and the user's
// wallet signs. The model sees a recipient only as a [ZK_ADDR_N] handle the user typed.
// They are offered when the chat mentions Railgun, so other turns keep the catalog budget.
const (
	privateBalanceTool = "private_balance"
	privateSendTool    = "private_send"
	privateSetupTool   = "private_wallet_setup"
)

// [MY_WALLET] passes so a shield "to my wallet" is not refused: a shield always lands in the
// user's own private wallet, and a transfer refuses it.
const zkHandleArgument = `{"type":"string","pattern":"^\\[(?:ZK_ADDR_[1-9][0-9]*|MY_WALLET)\\]$","maxLength":32}`

func (s *toolScope) railgunTools() turn.Catalog {
	return turn.Catalog{
		turnTool{
			name: privateBalanceTool, spec: readSpec, api: s.api,
			description: "Railgun private wallet state and private balances.",
			schema:      schema(``, ``), execute: s.privateBalance,
		},
		turnTool{
			name: privateSetupTool, spec: draftSpec, api: s.api,
			description: "Set up the Railgun private wallet: does the missing steps in order (turn on, create, first sync). Each shows the user a dialog.",
			schema:      schema(``, ``), extract: noFields, execute: s.privateWalletSetup,
		},
		turnTool{
			name: privateSendTool, spec: draftSpec, api: s.api,
			description: "Railgun: shield moves the user's public funds into their own private balance and takes no to; transfer sends private funds (ETH is WETH) to someone's [ZK_ADDR_N]. A dialog reviews, the wallet signs.",
			schema: schema(`"action":{"type":"string","enum":["shield","transfer"]},"to":`+zkHandleArgument+
				`,"asset":`+symbolArgument+`,"amount":{"type":"string","maxLength":64}`, `"action","asset","amount"`),
			extract: s.extractRailgunFields, execute: s.privateSend,
		},
	}
}

type railgunToolArgs struct {
	Action string `json:"action"`
	To     string `json:"to"`
	Asset  string `json:"asset"`
	Amount string `json:"amount"`
}

func (s *toolScope) extractRailgunFields(ctx context.Context, raw json.RawMessage) ([]turn.Field, error) {
	var args railgunToolArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, nil
	}
	fields := []turn.Field{s.fieldForAmount("amount", args.Amount), s.fieldForAsset("asset", args.Asset)}
	if args.Action == "transfer" {
		fields = append(fields, s.fieldForAccount(ctx, "to", turn.RoleRecipient, args.To))
	}
	return fields, nil
}

type privateBalanceRow struct {
	Asset     string `json:"asset"`
	Spendable string `json:"spendable"`
	Total     string `json:"total"`
	decimals  uint8
}

func (s *toolScope) privateBalance(ctx context.Context, _ json.RawMessage) (json.RawMessage, error) {
	view, err := s.api.GetRailgunWallet(ctx, RailgunWalletRequest{})
	if err != nil {
		return nil, railgunToolError(err)
	}
	out := struct {
		Enabled        bool                `json:"enabled"`
		Exists         bool                `json:"wallet_exists"`
		Synced         bool                `json:"synced"`
		BalancesKnown  bool                `json:"balances_known"`
		Balances       []privateBalanceRow `json:"balances,omitempty"`
		ShieldAssets   []string            `json:"shield_assets,omitempty"`
		TransferAssets []string            `json:"transfer_assets,omitempty"`
		Newest         string              `json:"newest_operation,omitempty"`
		Note           string              `json:"note,omitempty"`
		Next           string              `json:"next,omitempty"`
	}{Enabled: view.Enabled, Exists: view.Exists, Synced: view.Synced, BalancesKnown: view.ScanComplete,
		ShieldAssets: view.ShieldAssets, TransferAssets: view.TransferAssets}
	out.Next = privateBalanceNext(view)
	if out.Balances, err = s.privateBalanceRows(ctx); err != nil {
		return nil, err
	}
	// Private balances are amounts like any other: a masked mode gets [AMT_N] handles.
	batch := s.out.amounts()
	for i := range out.Balances {
		row := &out.Balances[i]
		sp, _ := new(big.Int).SetString(row.Spendable, 10)
		tt, _ := new(big.Int).SetString(row.Total, 10)
		batch.balance(sp, row.decimals, row.Asset, func(v string) { row.Spendable = v })
		batch.balance(tt, row.decimals, row.Asset, func(v string) { row.Total = v })
	}
	if out.Note, err = batch.register(ctx); err != nil {
		return nil, err
	}
	return json.Marshal(out)
}

// privateBalanceNext tells the model what the balances leave out: a missing setup, a sync
// that has not finished, or a newest shield or transfer that failed or that the balances do
// not include yet. A card under the reply shows the same live state to the user.
func privateBalanceNext(view RailgunWalletView) string {
	if !view.Enabled || !view.Exists || !view.Synced {
		return "Not set up yet. Offer to set it up; the user can also use the Private wallet card in Settings."
	}
	var notes []string
	if !view.ScanComplete {
		notes = append(notes, "BALANCES UNKNOWN: the first sync has not finished. Tell the user; a card under this reply shows its progress.")
	}
	if op := view.Operation; op != nil {
		what := op.Kind
		if op.Amount != "" {
			what += " of " + op.Amount + " " + op.Asset
		}
		switch op.State {
		case railgunStateFailed, railgunStateReverted, railgunStateUnknown:
			notes = append(notes, "The latest "+what+" did not complete ("+op.State+"): "+op.Message+" Tell the user it is not in the balance.")
		case railgunStateDone:
			if op.EndedAtMs > view.SyncedAtMs {
				notes = append(notes, "The latest "+what+" finished after the last sync, so these balances do not include it yet. Tell the user it appears after the next sync.")
			}
		default:
			notes = append(notes, "The latest "+what+" is still in progress ("+op.State+"), so the balances do not include it yet. Tell the user.")
		}
	}
	return strings.Join(notes, " ")
}

// privateBalanceRows returns the stored private balances in base units, one row per listed
// token. A wallet that is off, missing or never scanned has none.
func (s *toolScope) privateBalanceRows(ctx context.Context) ([]privateBalanceRow, error) {
	scope, err := s.api.grantScope(ctx)
	if err != nil {
		return nil, nil
	}
	w, err := s.api.store.GetRailgunWallet(ctx, uint64(scope.profile.ChainID), scope.owner.Checksum())
	if err != nil || w.BalancesJSON == "" {
		return nil, nil
	}
	reg, err := registry.Load(scope.profile.ChainID)
	if err != nil {
		return nil, nil
	}
	var raw []railgunBalanceView
	if json.Unmarshal([]byte(w.BalancesJSON), &raw) != nil {
		return nil, nil
	}
	var rows []privateBalanceRow
	for _, b := range raw {
		for _, t := range railgunTokens(reg) {
			if t.Address.Checksum() == b.Token && validUnits(b.Spendable) && validUnits(b.Total) {
				rows = append(rows, privateBalanceRow{Asset: t.Symbol, Spendable: b.Spendable, Total: b.Total, decimals: t.Decimals})
			}
		}
	}
	return rows, nil
}

func validUnits(s string) bool {
	v, ok := new(big.Int).SetString(s, 10)
	return ok && v.Sign() >= 0
}

// privateWalletSetup runs the setup steps the Private wallet card in Settings runs, in order,
// with the same dialogs: turn private payments on, create the wallet (its recovery phrase
// shows in a native dialog, never in the chat), then open the first sync. It stops at the
// first step the user declines or that fails.
func (s *toolScope) privateWalletSetup(ctx context.Context, _ json.RawMessage) (json.RawMessage, error) {
	view, err := s.api.GetRailgunWallet(ctx, RailgunWalletRequest{})
	if err != nil {
		return nil, railgunToolError(err)
	}
	var done []string
	if !view.Enabled {
		if view, err = s.api.SetRailgunEnabled(ctx, RailgunEnabledRequest{Enabled: true}); err != nil {
			return nil, railgunToolError(err)
		}
		done = append(done, "turned_on")
	}
	if !view.Exists {
		if view, err = s.api.CreateRailgunWallet(ctx, RailgunWalletRequest{}); err != nil {
			return nil, railgunToolError(err)
		}
		done = append(done, "created")
	}
	out := map[string]any{"done": done, "ready": view.Synced}
	if view.Synced {
		out["next"] = "The private wallet is set up and synced. Shield or check the private balance next."
		return json.Marshal(out)
	}
	resp, err := s.api.RailgunSync(ctx, RailgunWalletRequest{})
	if err != nil {
		return nil, railgunToolError(err)
	}
	out["status"], out["matching_code"] = "sync_opened", resp.Operation.MatchingCode
	out["next"] = "NOT READY YET: the first sync runs in the browser page that opened, and a card under this reply shows its progress. Tell the user to keep the page open until the card says synced; the first scan can take long, and the Railgun indexer in Settings, Private wallet, makes it faster. Never name tools to the user."
	return json.Marshal(out)
}

func (s *toolScope) privateSend(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	var args railgunToolArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	action := walletbridge.RailgunShield
	if args.Action == "transfer" {
		action = walletbridge.RailgunTransfer
	}
	amount, err := s.defiNumber(ctx, args.Amount)
	if err != nil {
		return nil, err
	}
	req := RailgunAmountRequest{Asset: args.Asset, Amount: amount}
	if action == walletbridge.RailgunTransfer {
		if req.Recipient, err = s.typedZkAddress(args.To); err != nil {
			return nil, err
		}
	}
	resp, err := s.api.trackRailgun(ctx, action, req)
	if err != nil {
		return nil, railgunToolError(err)
	}
	// Remember the chat, so it hears when Railgun's check passes or the operation fails.
	if s.convID != "" {
		walletOp := resp.Operation.OperationID
		s.api.changeRailgun(ctx, func() (store.RailgunOperation, error) {
			return s.api.store.RailgunOperationByWalletRequest(ctx, walletOp)
		}, func(op *store.RailgunOperation) bool {
			op.ConversationID = s.convID
			return true
		})
	}
	// Wait for the wallet's answer so the reply states what happened, not a guess.
	op, settled := s.api.waitRailgunWallet(ctx, resp.Operation.OperationID, railgunWaitLimit)
	switch {
	case !settled:
		return json.Marshal(map[string]string{"status": "awaiting_wallet_approval",
			"next": "The wallet has not answered yet. Say only that the user approves it in the browser wallet and that the card below follows it. Do not say it was sent, and do not ask whether they approved."})
	case op.State == railgunStateFailed || op.State == railgunStateReverted || op.State == railgunStateUnknown:
		return json.Marshal(map[string]string{"status": op.State, "reason": op.Message,
			"next": "It did not go through. Tell the user the reason in plain words."})
	}
	return json.Marshal(map[string]string{"status": op.State,
		"next": "The wallet sent it. The card below follows it, and this chat says when Railgun's check passes and it is in the private balance."})
}

// railgunWaitLimit bounds how long a chat shield or transfer waits for the wallet; the turn
// keeps time for the model to answer after it.
var railgunWaitLimit = 3 * time.Minute

// waitRailgunWallet polls the tracked operation of a wallet request until the wallet answers,
// limit passes or ctx ends. It reports whether the wallet answered.
func (a *API) waitRailgunWallet(ctx context.Context, walletOpID string, limit time.Duration) (store.RailgunOperation, bool) {
	end := time.Now().Add(limit)
	if d, ok := ctx.Deadline(); ok && d.Add(-time.Minute).Before(end) {
		end = d.Add(-time.Minute)
	}
	for {
		op, err := a.store.RailgunOperationByWalletRequest(ctx, walletOpID)
		if err == nil && op.State != railgunStateRunning && op.State != railgunStateWaitingWallet {
			return op, true
		}
		if !time.Now().Before(end) {
			return op, false
		}
		select {
		case <-ctx.Done():
			return op, false
		case <-time.After(time.Second):
		}
	}
}

// typedZkAddress resolves a [ZK_ADDR_N] handle to the 0zk address the user typed in this
// chat. An address from a page or document ([EXT_ZK_ADDR_N]) never reaches a transfer.
func (s *toolScope) typedZkAddress(handle string) (string, error) {
	if strings.TrimSpace(handle) == "[MY_WALLET]" {
		return "", turn.RecoverableError{Code: "recipient_is_self", Data: "A private transfer goes to another person's 0zk address. To move the user's own public funds into their private balance, shield instead: it needs no address."}
	}
	refuse := turn.RecoverableError{Code: "recipient_untrusted", Data: "Use a [ZK_ADDR_N] 0zk address the user typed in this chat."}
	if s.privacy == nil {
		return "", refuse
	}
	ref, ok := s.privacy.LookupTrustedHandle(strings.TrimSpace(handle))
	if !ok {
		return "", refuse
	}
	entry, err := s.privacy.ResolveTrusted(ref)
	if err != nil || !strings.HasPrefix(entry.CanonicalValue, "0zk") {
		return "", refuse
	}
	return entry.CanonicalValue, nil
}

// railgunErrorCodes are the fixed refusals of the Railgun operations that the model can
// explain to the user. Their messages hold no address or amount.
var railgunErrorCodes = map[string]bool{
	"railgun_disabled": true, "railgun_no_wallet": true, "railgun_sync_first": true,
	"railgun_settings_required": true, "railgun_unsupported_network": true,
	"railgun_operation_running": true, "invalid_zk_address": true, "invalid_amount": true,
	"bridge_unavailable": true, "railgun_wallet_exists": true, "insufficient_funds": true,
}

func railgunToolError(err error) error {
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr != nil && railgunErrorCodes[apiErr.Code] {
		return turn.RecoverableError{Code: apiErr.Code, Data: apiErr.Message, Retry: turn.RetryNever}
	}
	return err
}
