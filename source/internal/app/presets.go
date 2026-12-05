package app

import (
	"context"

	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/store"
)

// Network presets let the user pick a network without typing an address (design 4.3).
// Nothing is picked for the user: DA-13 requires a network the user selects.

type NetworkPreset string

const (
	PresetSepoliaPublic NetworkPreset = "sepolia-public"
	PresetLocalnet      NetworkPreset = "localnet"
)

// sepoliaPublicNotice is what the public endpoint learns. The native dialog repeats it, so the page
// cannot leave it out.
const sepoliaPublicNotice = "publicnode.com sees your IP address and every balance and payment the app reads. Turn on Tor to hide your IP address."

type networkPreset struct {
	url     string
	chainID core.ChainID
	label   string
	notice  string
}

// networkPresets holds each preset with a fixed address. The public Sepolia endpoint is open
// question 3 of the design. The local test network has no fixed address: its port comes from the
// service.
var networkPresets = map[NetworkPreset]networkPreset{
	PresetSepoliaPublic: {
		url:     "https://ethereum-sepolia-rpc.publicnode.com",
		chainID: core.Sepolia,
		label:   "Public Sepolia endpoint",
		notice:  sepoliaPublicNotice,
	},
}

type ActivateNetworkPresetRequest struct {
	Preset NetworkPreset `json:"preset"`
}

// ActivateNetworkPreset saves a preset network and makes it active. The native dialog comes first,
// so a declined preset sends nothing. The preset then passes the same RPC test as a typed address,
// and its URL goes to the Keychain like any other.
func (a *API) ActivateNetworkPreset(ctx context.Context, req ActivateNetworkPresetRequest) (ActivateRPCResponse, error) {
	if err := a.requireStore(); err != nil {
		return ActivateRPCResponse{}, err
	}
	if err := a.requirePrompter(); err != nil {
		return ActivateRPCResponse{}, err
	}
	if req.Preset == PresetLocalnet {
		return a.activateLocalnet(ctx)
	}
	preset, ok := networkPresets[req.Preset]
	if !ok {
		return ActivateRPCResponse{}, NewError("unknown_preset", "unknown network preset")
	}
	return a.activateRPCPreset(ctx, preset, true)
}

// activateRPCPreset saves preset as a network and makes it active. With ask, the native
// dialog comes first. ApplySetup passes ask false because its own dialog already named the
// network (setup_import.go).
func (a *API) activateRPCPreset(ctx context.Context, preset networkPreset, ask bool) (ActivateRPCResponse, error) {
	dest, err := egress.ValidateRPCURL(preset.url)
	if err != nil {
		return ActivateRPCResponse{}, mapEgressAPIError(err)
	}

	a.activateMu.Lock()
	defer a.activateMu.Unlock()

	stBefore, err := a.store.GetSettings(ctx)
	if err != nil {
		return ActivateRPCResponse{}, err
	}
	// A preset keeps one profile: picking it again updates that profile and adds no second row.
	profile := store.RPCProfile{Label: preset.label, ChainID: preset.chainID, SafeOrigin: dest.SafeOrigin}
	profiles, err := a.store.ListRPCProfiles(ctx)
	if err != nil {
		return ActivateRPCResponse{}, err
	}
	for _, p := range profiles {
		if p.ChainID == preset.chainID && p.SafeOrigin == dest.SafeOrigin {
			profile.ID, profile.Label, profile.CreatedAtMs = p.ID, p.Label, p.CreatedAtMs
			break
		}
	}

	if ask {
		confirmed, err := a.prompter.Confirm(ctx, rpcActivationConfirm(preset.chainID, dest.SafeOrigin, stBefore, profile.ID, true, preset.notice))
		if err != nil {
			return ActivateRPCResponse{}, NewError("prompt_failed", "confirmation dialog failed")
		}
		if !confirmed {
			return ActivateRPCResponse{Activated: false}, nil
		}
	}

	rawURL := []byte(preset.url)
	if _, err := a.probeRPCURL(ctx, rawURL, dest.SafeOrigin, preset.chainID); err != nil {
		return ActivateRPCResponse{}, err
	}

	now := a.clock().UnixMilli()
	if profile.ID == "" {
		if profile.ID, err = newOpaqueID("rpc_"); err != nil {
			return ActivateRPCResponse{}, err
		}
		profile.CreatedAtMs = now
	}
	profile.UpdatedAtMs = now
	saved, err := a.saveRPCProfile(ctx, profile, rawURL, true)
	if err != nil {
		return ActivateRPCResponse{}, err
	}
	// The simulator forks the active network.
	a.kickServices()
	stAfter, err := a.store.GetSettings(ctx)
	if err != nil {
		return ActivateRPCResponse{}, err
	}
	view := toRPCProfileView(saved, stAfter.ActiveRPCID)
	return ActivateRPCResponse{Activated: true, Profile: &view}, nil
}
