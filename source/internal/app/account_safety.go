package app

import (
	"context"
	"slices"

	"accesslayer/internal/chain/query"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/privacy/vault"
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
	_, profile, err := a.activeChainProfile(ctx, 0)
	if err != nil {
		return AccountSafetyView{}, err
	}
	ctx, recordID, err := panelScope(ctx)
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
		if delegate, delegated, err = query.Delegation(ctx, pass, wallet.Address); err != nil || delegated {
			return err
		}
		code, err := pass.Code(ctx, wallet.Address)
		contract = len(code) > 0
		return err
	})
	if err != nil {
		return AccountSafetyView{}, mapChainAPIError(err)
	}
	view := accountSafetyView(profile.ChainID, wallet.Address, head.Number, delegate, delegated, contract)
	view.RecordID = recordID
	return view, nil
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
