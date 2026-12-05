package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/store"
)

// WatchChainStatus is the watcher's state for one chain.
type WatchChainStatus struct {
	ChainID     uint64 `json:"chainId"`
	Name        string `json:"name"`
	State       string `json:"state"` // up to date, catching up, degraded
	Mode        string `json:"mode"`  // websocket while a newHeads subscription is up, else polling
	Socket      string `json:"socket,omitempty"`
	Head        uint64 `json:"head"`
	IntervalSec int    `json:"intervalSec"`
	CheckedMs   int64  `json:"checkedMs"`
	Error       string `json:"error,omitempty"`
}

// WatchStatusView is GetWatchStatus's answer.
type WatchStatusView struct {
	Running    bool               `json:"running"`
	LastPassMs int64              `json:"lastPassMs"`
	Chains     []WatchChainStatus `json:"chains"`
	OpenAlerts int                `json:"openAlerts"`
	// Badge counts open warning and critical alerts; info alerts never raise it.
	Badge      int      `json:"badge"`
	HeldVenues []string `json:"heldVenues"`
}

// WatchAlertView is one alert for the UI.
type WatchAlertView struct {
	ID        int64  `json:"id"`
	ChainID   uint64 `json:"chainId"`
	Kind      string `json:"kind"`
	Severity  string `json:"severity"`
	Subject   string `json:"subject"`
	Block     uint64 `json:"block"`
	TxHash    string `json:"txHash,omitempty"`
	Message   string `json:"message"`
	HoldVenue string `json:"holdVenue,omitempty"`
	CreatedMs int64  `json:"createdMs"`
	AckedMs   int64  `json:"ackedMs,omitempty"`
}

// ListWatchAlertsRequest selects open alerts only, or all recent ones.
type ListWatchAlertsRequest struct {
	OpenOnly bool `json:"openOnly"`
}

// WatchAlertsView is ListWatchAlerts's answer.
type WatchAlertsView struct {
	Alerts []WatchAlertView `json:"alerts"`
}

// AckWatchAlertRequest names the alert to acknowledge.
type AckWatchAlertRequest struct {
	ID int64 `json:"id"`
}

func watchAlertView(a store.WatchAlert) WatchAlertView {
	return WatchAlertView{ID: a.ID, ChainID: a.ChainID, Kind: a.Kind, Severity: a.Severity, Subject: a.Subject, Block: a.Block, TxHash: a.TxHash,
		Message: a.Message, HoldVenue: a.HoldVenue, CreatedMs: a.CreatedMs, AckedMs: a.AckedMs}
}

func (a *API) watchOwner(ctx context.Context) (string, error) {
	if err := a.requireStore(); err != nil {
		return "", err
	}
	ws, err := a.store.GetWalletState(ctx)
	if err != nil {
		return "", err
	}
	if ws == nil {
		return "", NewError("wallet_not_set", "Connect or watch a wallet to see its alerts.")
	}
	return ws.Address.Checksum(), nil
}

// ListWatchAlerts returns the current wallet's alerts, newest first.
func (a *API) ListWatchAlerts(ctx context.Context, req ListWatchAlertsRequest) (WatchAlertsView, error) {
	owner, err := a.watchOwner(ctx)
	if err != nil {
		return WatchAlertsView{}, err
	}
	alerts, err := a.store.ListWatchAlerts(ctx, owner, req.OpenOnly, 100)
	if err != nil {
		return WatchAlertsView{}, err
	}
	out := WatchAlertsView{Alerts: make([]WatchAlertView, 0, len(alerts))}
	for _, al := range alerts {
		out.Alerts = append(out.Alerts, watchAlertView(al))
	}
	return out, nil
}

// AckWatchAlert acknowledges an open alert. An alert that holds a venue asks in a native
// dialog first, because acknowledging it allows reviews on a contract that changed; a
// changed contract's new code and slots then become its baseline.
func (a *API) AckWatchAlert(ctx context.Context, req AckWatchAlertRequest) (WatchAlertsView, error) {
	if err := a.ackWatchAlert(ctx, req.ID, false); err != nil {
		return WatchAlertsView{}, err
	}
	return a.ListWatchAlerts(ctx, ListWatchAlertsRequest{OpenOnly: true})
}

// ackWatchAlert acknowledges alert id of the current wallet. With alwaysConfirm, as from
// chat, every alert asks natively, so text in a conversation cannot dismiss an alert.
func (a *API) ackWatchAlert(ctx context.Context, id int64, alwaysConfirm bool) error {
	owner, err := a.watchOwner(ctx)
	if err != nil {
		return err
	}
	al, err := a.store.GetWatchAlert(ctx, owner, id)
	if errors.Is(err, store.ErrNotFound) || (err == nil && al.AckedMs != 0) {
		return NewError("alert_not_found", "There is no open alert with that number.")
	}
	if err != nil {
		return err
	}
	if al.HoldVenue != "" || alwaysConfirm {
		detail := al.Message
		label := "Acknowledge"
		if al.HoldVenue != "" {
			detail += "\n\nAcknowledging allows new reviews for " + venueNames[al.HoldVenue] + " again and accepts the contract's current code as its baseline."
			label = "Acknowledge and allow"
		}
		if a.prompter == nil {
			return NewError("canceled", "The alert was not acknowledged.")
		}
		yes, err := a.prompter.Confirm(ctx, ConfirmRequest{Title: "Acknowledge watcher alert?", Message: fmt.Sprintf("Alert %d (%s)", al.ID, al.Severity), Detail: detail,
			ConfirmLabel: label, CancelLabel: "Keep alert", Destructive: al.HoldVenue != ""})
		if err != nil || !yes {
			return NewError("canceled", "The alert was not acknowledged.")
		}
	}
	var baseline *store.WatchBaseline
	if al.Kind == "contract_changed" && al.Detail != "" {
		var b store.WatchBaseline
		if json.Unmarshal([]byte(al.Detail), &b) == nil && b.Address != "" {
			baseline = &b
		}
	}
	if err := a.store.AckWatchAlert(ctx, owner, id, a.clock().UnixMilli(), baseline); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return NewError("alert_not_found", "There is no open alert with that number.")
		}
		return err
	}
	// A contract that served several venues raised one alert per venue with the same new
	// state. Accepting the state for one venue leaves the others held until acknowledged.
	return nil
}

// GetWatchStatus reports each chain's watcher state, the open alerts and the held venues.
func (a *API) GetWatchStatus(ctx context.Context, _ struct{}) (WatchStatusView, error) {
	owner, err := a.watchOwner(ctx)
	if err != nil {
		return WatchStatusView{}, err
	}
	w := a.watchRT
	view := WatchStatusView{Running: a.watchCancel != nil, Chains: []WatchChainStatus{}, HeldVenues: []string{}}
	w.mu.Lock()
	view.LastPassMs = w.lastPassMs
	for _, st := range w.status {
		// The socket's state is read live, so a dropped socket shows at once rather than
		// after the next pass.
		if sock, ok := w.socket[st.ChainID]; ok {
			switch {
			case sock.Connected:
				st.Mode, st.Socket = "websocket", ""
			case sock.Err != nil:
				st.Mode, st.Socket = "polling", "WebSocket unavailable, polling instead: "+watchErrorText(sock.Err)
			default:
				st.Mode = "polling"
			}
		}
		view.Chains = append(view.Chains, st)
	}
	w.mu.Unlock()
	sort.Slice(view.Chains, func(i, j int) bool { return view.Chains[i].ChainID < view.Chains[j].ChainID })
	open, err := a.store.ListWatchAlerts(ctx, owner, true, 500)
	if err != nil {
		return view, err
	}
	view.OpenAlerts = len(open)
	for _, al := range open {
		if al.Severity != "info" {
			view.Badge++
		}
	}
	held, err := a.store.HeldVenues(ctx, owner)
	if err != nil {
		return view, err
	}
	for v := range held {
		view.HeldVenues = append(view.HeldVenues, v)
	}
	sort.Strings(view.HeldVenues)
	return view, nil
}

// checkVenueHold refuses a new review on a venue with an open holding alert. It is the
// first check of every Request* action for that venue (plan section 4.1).
func (a *API) checkVenueHold(ctx context.Context, venues ...string) error {
	if a.store == nil {
		return nil
	}
	ws, err := a.store.GetWalletState(ctx)
	if err != nil || ws == nil {
		return nil
	}
	held, err := a.store.HeldVenues(ctx, ws.Address.Checksum())
	if err != nil {
		return err
	}
	for _, v := range venues {
		if al, ok := held[v]; ok {
			return NewError("venue_changed", fmt.Sprintf("A contract this action uses changed on chain, so new %s reviews are blocked. Review watcher alert %d, then acknowledge it in Wallet > Alerts if you accept the change. Nothing was sent.", venueNames[v], al.ID))
		}
	}
	return nil
}

// recheckWalletAction verifies after a blocking native confirmation dialog that the
// review has not expired, no watcher venue became held, the connected browser wallet
// account (and chain, when chainID != 0) did not change, and the active RPC profile
// (when profile != nil) is still unchanged.
func (a *API) recheckWalletAction(ctx context.Context, reviewedAt time.Time, ttl time.Duration, owner core.Address, chainID core.ChainID, profile *store.RPCProfile, venues ...string) error {
	if ttl > 0 && a.clock().Sub(reviewedAt) >= ttl {
		return NewError("review_expired", "The review expired while the dialog was open. Prepare the action again.")
	}
	if len(venues) > 0 {
		if err := a.checkVenueHold(ctx, venues...); err != nil {
			return err
		}
	}
	ws, err := a.store.GetWalletState(ctx)
	if err != nil {
		return err
	}
	if ws == nil || ws.Source != store.WalletSourceBridge {
		return NewError("wallet_required", "Connect a browser wallet before signing.")
	}
	if ws.Address != owner {
		return NewError("signer_mismatch", "The connected wallet account changed while the dialog was open. Prepare the action again.")
	}
	if chainID != 0 {
		if ws.ReportedChainID == nil || core.ChainID(*ws.ReportedChainID) != chainID {
			return NewError("wallet_wrong_chain", "Your browser wallet switched networks while the dialog was open. Prepare the action again.")
		}
	}
	if profile != nil {
		_, current, err := a.activeChainProfile(ctx, 0)
		if err != nil || current != *profile {
			return NewError("wallet_changed", "The active RPC network changed while the dialog was open. Prepare the action again.")
		}
	}
	return nil
}

// WatchActivityView is the wallet's recent activity the watcher read.
type WatchActivityView struct {
	Activity []WatchActivityRow `json:"activity"`
	USDQuote *ActivityUSDQuote  `json:"usdQuote,omitempty"`
}

type WatchActivityRow struct {
	store.WatchActivity
	PriceAsset string `json:"priceAsset,omitempty"`
}

type ListWatchActivityRequest struct {
	Limit      int  `json:"limit"`
	WithPrices bool `json:"withPrices,omitempty"`
}

// ListWatchActivity lists the wallet's recent transactions, token movements, and
// approvals, newest first, on Ethereum Sepolia and Arbitrum Sepolia.
func (a *API) ListWatchActivity(ctx context.Context, req ListWatchActivityRequest) (WatchActivityView, error) {
	var view WatchActivityView
	owner, err := a.watchOwner(ctx)
	if err != nil {
		return view, err
	}
	activity, err := a.store.ListWatchActivity(ctx, owner, req.Limit)
	if err != nil {
		return view, err
	}
	view.Activity = make([]WatchActivityRow, 0, len(activity))
	for _, row := range activity {
		view.Activity = append(view.Activity, activityAsset(row))
	}
	if req.WithPrices {
		view.USDQuote = a.activityUSDQuote(ctx)
	}
	return view, nil
}

var watchChainNames = map[uint64]string{11155111: "Ethereum Sepolia", 421614: "Arbitrum Sepolia"}
