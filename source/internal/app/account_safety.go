package app

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"accesslayer/internal/chain/query"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/turn"
	"accesslayer/internal/walletbridge"
)

// Warning codes of the account safety checks.
const (
	// warnFirstRecipient marks a payment to a recipient that has no ledger entry for this
	// sender and chain and is no saved contact.
	warnFirstRecipient = "first_recipient"
	// warnUnknownDelegate marks an EIP-7702 delegation to anything but the framework
	// delegator.
	warnUnknownDelegate = "unknown_delegate"
	// flagLookalikeSender marks an activity row whose sender resembles, without equalling,
	// the user's wallet, a saved contact or an earlier recipient.
	flagLookalikeSender = "lookalike_sender"
)

var safetyWarningText = map[string]string{
	warnFirstRecipient: "First payment to this address from this account. Check the address with the recipient before you approve.",
}

type GetAccountSafetyRequest struct{}

// AccountSafetyView shows what can act for the user's account. delegate is the account's
// EIP-7702 delegate, if any, and delegateKnown says that it is the framework delegator.
// contractCode says that the account has code that is no delegation designator.
type AccountSafetyView struct {
	ChainID        core.ChainID `json:"chainId"`
	Account        string       `json:"account"`
	Delegate       string       `json:"delegate,omitempty"`
	DelegateName   string       `json:"delegateName,omitempty"`
	DelegateKnown  bool         `json:"delegateKnown"`
	ContractCode   bool         `json:"contractCode"`
	CheckedAtBlock uint64       `json:"checkedAtBlock"`
	Warnings       []string     `json:"warnings"`
	// RecordID is the scope of this read's requests in the disclosure record.
	RecordID string `json:"recordId,omitempty"`
}

// GetAccountSafety reads the code of the user's account at one pinned block and reports
// its EIP-7702 delegation.
func (a *API) GetAccountSafety(ctx context.Context, _ GetAccountSafetyRequest) (AccountSafetyView, error) {
	if err := a.requireStore(); err != nil {
		return AccountSafetyView{}, err
	}
	wallet, err := a.store.GetWalletState(ctx)
	if err != nil {
		return AccountSafetyView{}, err
	}
	if wallet == nil {
		return AccountSafetyView{}, NewError("wallet_not_set", "Connect a wallet or set a watch-only address first.")
	}
	ctx, recordID, err := panelScope(ctx)
	if err != nil {
		return AccountSafetyView{}, err
	}
	view, err := a.accountSafety(ctx, wallet.Address)
	view.RecordID = recordID
	return view, err
}

// accountSafety reads the account's code at one pinned block in the scope of ctx: a panel
// scope for the Wallet view, the turn's scope for the chat tool.
func (a *API) accountSafety(ctx context.Context, account core.Address) (AccountSafetyView, error) {
	_, profile, err := a.activeChainProfile(ctx, 0)
	if err != nil {
		return AccountSafetyView{}, err
	}
	rt, err := a.openChainAtProfile(ctx, profile.ChainID, &profile)
	if err != nil {
		return AccountSafetyView{}, mapChainAPIError(err)
	}
	defer rt.close()
	var delegate core.Address
	var delegated, contract bool
	head, err := rt.reader.RunPass(ctx, func(ctx context.Context, pass *read.ReadPass) error {
		var err error
		if delegate, delegated, err = query.Delegation(ctx, pass, account); err != nil || delegated {
			return err
		}
		code, err := pass.Code(ctx, account)
		contract = len(code) > 0
		return err
	})
	if err != nil {
		return AccountSafetyView{}, mapChainAPIError(err)
	}
	return accountSafetyView(profile.ChainID, account, head.Number, delegate, delegated, contract), nil
}

func accountSafetyView(chainID core.ChainID, account core.Address, block uint64, delegate core.Address, delegated, contract bool) AccountSafetyView {
	view := AccountSafetyView{ChainID: chainID, Account: account.Checksum(), CheckedAtBlock: block, ContractCode: contract, Warnings: []string{}}
	if !delegated {
		return view
	}
	view.Delegate = delegate.Checksum()
	view.DelegateName, _ = registry.FrameworkName(delegate)
	view.DelegateKnown = delegate == registry.FrameworkAddress(registry.EIP7702StatelessDeleGator)
	if !view.DelegateKnown {
		view.Warnings = append(view.Warnings, warnUnknownDelegate)
	}
	return view
}

// isFirstRecipient reports a recipient that is neither among the sender's earlier
// recipients on this chain (ledger, as RecentCounterparties lists them) nor a saved contact.
func (a *API) isFirstRecipient(ctx context.Context, earlier []core.Address, to core.Address) (bool, error) {
	if slices.Contains(earlier, to) {
		return false, nil
	}
	contacts, err := a.store.ListContacts(ctx)
	if err != nil {
		return false, err
	}
	for _, c := range contacts {
		if addr, err := core.ParseAddress(c.Address); err == nil && addr == to {
			return false, nil
		}
	}
	return true, nil
}

// flagLookalikeSenders marks each activity row whose sender resembles, without equalling,
// the account, a saved contact or an earlier recipient of the account on this chain.
func (a *API) flagLookalikeSenders(ctx context.Context, chainID core.ChainID, account core.Address, result *query.Result) error {
	known, err := a.executionStore.RecentCounterparties(ctx, chainID, account)
	if err != nil {
		return err
	}
	known = append(known, account)
	contacts, err := a.store.ListContacts(ctx)
	if err != nil {
		return err
	}
	for _, c := range contacts {
		if addr, err := core.ParseAddress(c.Address); err == nil {
			known = append(known, addr)
		}
	}
	for i := range result.Transactions {
		tx := &result.Transactions[i]
		if tx.From == account || slices.Contains(tx.Flags, flagLookalikeSender) {
			continue
		}
		for _, k := range known {
			if tx.From != k && vault.IsLookalikeAddress(tx.From, k) {
				tx.Flags = append(tx.Flags, flagLookalikeSender)
				break
			}
		}
	}
	return nil
}

// accountDelegationTool lets the chat check or remove the account's EIP-7702 delegation
// (Proposal DA-141); account_upgrade sets one up. Only the wallet can sign a removal: the
// app holds no key, and wallets do not let an app ask for that signature. So the tool reads
// the chain, tells the user what to do in the wallet, and a later check confirms the change.
const accountDelegationTool = "account_delegation"

func (s *toolScope) delegationTool() turnTool {
	return turnTool{
		name: accountDelegationTool, spec: readSpec, api: s.api,
		description: "EIP-7702 delegation: check it, or get the wallet steps to remove it. To set one up, use account_upgrade.",
		schema:      schema(`"action":{"type":"string","enum":["check","remove"]}`, `"action"`),
		execute:     s.accountDelegation,
	}
}

func (s *toolScope) accountDelegation(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	var args struct {
		Action string `json:"action"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	view, err := s.api.accountSafety(ctx, s.wallet)
	if err != nil {
		return nil, err
	}
	out := struct {
		// Account is the account read: [MY_WALLET], the wallet connected in this turn.
		Account    string `json:"account"`
		Switched   bool   `json:"account_switched_since_last_message,omitempty"`
		Delegation string `json:"delegation"` // none, app_delegator or unknown_contract
		Delegate   string `json:"delegate_address,omitempty"`
		Name       string `json:"delegate_name,omitempty"`
		Contract   bool   `json:"account_is_contract,omitempty"`
		Block      uint64 `json:"checked_at_block"`
		// Changed is always false: this tool reads the chain and changes nothing.
		Changed bool   `json:"app_changed_anything"`
		Next    string `json:"next,omitempty"`
	}{Account: vault.MyWalletHandle, Delegation: "none", Name: view.DelegateName, Contract: view.ContractCode, Block: view.CheckedAtBlock}
	if s.privacy != nil {
		out.Switched = s.privacy.WalletChanged()
	}
	if view.Delegate != "" {
		// The delegate's address as a handle: the user's screen shows the full address.
		delegate, err := core.ParseAddress(view.Delegate)
		if err != nil {
			return nil, err
		}
		if out.Delegate, err = s.out.address(ctx, delegate, nil); err != nil {
			return nil, err
		}
	}
	switch {
	case view.Delegate == "":
	case view.DelegateKnown:
		out.Delegation = "app_delegator"
	default:
		out.Delegation = "unknown_contract"
	}
	out.Next = delegationNext(args.Action, out.Delegation)
	return json.Marshal(out)
}

// delegationNext is the fixed instruction for an action in a delegation state.
func delegationNext(action, state string) string {
	const walletOnly = "Only the user's wallet can sign this change: the app holds no key, and wallets do not let an app ask for that signature. "
	switch {
	case action == "remove" && state == "none":
		return "The account has no delegation. Nothing to remove."
	case action == "remove":
		note := ""
		if state == "app_delegator" {
			note = "Grants stop working once the delegation is gone. "
		}
		return "NOT REMOVED: the delegation is still active, and the app started nothing. Tell the user it is not removed yet; never say the removal was started or initiated. " + walletOnly + note +
			"In the wallet, open this account's settings and switch it back to a standard account. Then call check again to confirm."
	case state == "unknown_contract":
		return "An unknown contract can act for this account. If the user did not set it, offer to remove it."
	}
	return ""
}

// accountUpgradeTool asks the wallet to switch the account to a smart account, with no
// grant or payment (Proposal DA-141). The app cannot sign a delegation, so it sends the
// wallet an EIP-5792 atomic batch of two calls that move nothing: a wallet that can
// upgrade the account (capability status "ready") asks the user to switch it first. The
// wallet picks the delegate; a later check reads which one it set.
const accountUpgradeTool = "account_upgrade"

func (s *toolScope) upgradeTool() turnTool {
	return turnTool{
		name: accountUpgradeTool, spec: draftSpec, api: s.api,
		description: "Enable or set up EIP-7702 delegation (smart account) with no grant or payment. Call it directly: it checks the account first. A dialog reviews, then the wallet asks.",
		schema:      schema(``, ``), extract: noFields, execute: s.accountUpgrade,
	}
}

func (s *toolScope) accountUpgrade(ctx context.Context, _ json.RawMessage) (json.RawMessage, error) {
	op, err := s.api.startAccountUpgrade(ctx)
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr != nil && apiErr.Code == "already_delegated" {
			return nil, turn.RecoverableError{Code: apiErr.Code, Data: apiErr.Message, Retry: turn.RetryNever}
		}
		return nil, err
	}
	return json.Marshal(map[string]string{
		"status": "awaiting_wallet_approval", "matching_code": op.MatchingCode,
		"next": "NOT SET UP YET: the wallet is open. Tell the user to accept the switch to a smart account, then confirm the batch, which sends nothing. Then call account_delegation with check to confirm.",
	})
}

// startAccountUpgrade reviews and opens the upgrade batch for the connected wallet.
func (a *API) startAccountUpgrade(ctx context.Context) (WalletOperationInfo, error) {
	scope, err := a.grantScope(ctx)
	if err != nil {
		return WalletOperationInfo{}, err
	}
	view, err := a.accountSafety(ctx, scope.owner)
	if err != nil {
		return WalletOperationInfo{}, err
	}
	if view.Delegate != "" {
		return WalletOperationInfo{}, NewError("already_delegated", "The account already has a delegation. Call account_delegation with check to see it.")
	}
	if a.prompter == nil || a.actionBridge == nil {
		return WalletOperationInfo{}, NewError("wallet_open_failed", "The browser wallet could not be opened.")
	}
	yes, err := a.prompter.Confirm(ctx, ConfirmRequest{
		Title:   "Switch to a smart account?",
		Message: "Your wallet will offer to switch " + scope.owner.Checksum() + " to a smart account (EIP-7702).",
		Detail: "The wallet chooses and shows the smart account contract. To carry the request, the app sends two calls to your own account with no ETH and no data, so nothing moves. " +
			"You can switch back in the wallet's account settings.",
		ConfirmLabel: "Open wallet", CancelLabel: "Cancel",
	})
	if err != nil || !yes {
		return WalletOperationInfo{}, NewError("approval_declined", "The account upgrade was cancelled.")
	}
	browser, err := a.resolveWalletBrowser(ctx)
	if err != nil {
		return WalletOperationInfo{}, err
	}
	op, err := a.actionBridge.StartSendBatch(ctx, browser, walletbridge.SendBatchRequest{
		From: scope.owner.Checksum(), ChainID: scope.profile.ChainID, Calls: walletbridge.UpgradeCalls(scope.owner),
	})
	if err != nil {
		return WalletOperationInfo{}, NewError("wallet_open_failed", "The browser wallet could not be opened.")
	}
	// The answer only needs a notice: no payment or order follows it.
	budgetOperations.Store(op.OperationID, accountUpgradeTool)
	return WalletOperationInfo{OperationID: op.OperationID, Kind: string(op.Kind), MatchingCode: op.MatchingCode, TargetChainID: uint64(op.TargetChainID), ExpiresAtMs: op.ExpiresAt.UnixMilli()}, nil
}
