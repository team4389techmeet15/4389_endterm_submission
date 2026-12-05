package app

import (
	"context"
	"strconv"
)

// ChatHints are the values the chat command menu fills into its templates, read from
// the local store only (no chain read), so the menu fills at once.
type ChatHints struct {
	OpenAlert        string   `json:"openAlert,omitempty"` // the newest open alert's number
	OwnVaults        []string `json:"ownVaults"`           // the user's confirmed Morpho vault keys
	OpenExpectations []string `json:"openExpectations"`    // open expected payment IDs, newest first
	Destination      string   `json:"destination"`         // the default cross-chain destination
}

// GetChatHints returns the chat menu's fill values for the connected wallet. Without a
// wallet it returns empty lists, and the menu leaves its fields for the user.
func (a *API) GetChatHints(ctx context.Context, _ struct{}) (ChatHints, error) {
	out := ChatHints{OwnVaults: []string{}, OpenExpectations: []string{}, Destination: "Arbitrum Sepolia"}
	owner, err := a.watchOwner(ctx)
	if err != nil {
		return out, nil
	}
	if alerts, err := a.store.ListWatchAlerts(ctx, owner, true, 1); err == nil && len(alerts) > 0 {
		out.OpenAlert = strconv.FormatInt(alerts[0].ID, 10)
	}
	if vaults, err := a.store.MorphoVaults(ctx, owner); err == nil {
		for _, v := range vaults {
			if v.Status == "confirmed" {
				out.OwnVaults = append(out.OwnVaults, v.Key)
			}
		}
	}
	if list, err := a.store.ListWatchExpectations(ctx, owner, 20); err == nil {
		for _, e := range list {
			if e.Status == "open" {
				out.OpenExpectations = append(out.OpenExpectations, strconv.FormatInt(e.ID, 10))
			}
		}
	}
	return out, nil
}
