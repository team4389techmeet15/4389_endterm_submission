package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/egress"
	"accesslayer/internal/model/openai"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
)

// Connection checks of saved connections (design 4.2, Proposed DA-06 amendment in docs/decisions.md).
// A check only reads: the GET routes of the model list, or eth_chainId and the head block.
// It sends the saved credential only with its own saved URL, through egress, and shows no native
// dialog. It runs without a click only for a destination on this Mac, because an automatic check
// of a hosted provider would tell the provider each time the user opens Settings.

type CheckConnectionRequest struct {
	ID        string `json:"id"`
	Automatic bool   `json:"automatic"`
}

type CheckConnectionResponse struct {
	OK          bool   `json:"ok"`
	Message     string `json:"message"`
	CheckedAtMs int64  `json:"checkedAtMs"`
}

func errCheckNeedsClick() *APIError {
	return NewError("check_needs_click", "this connection leaves the Mac, so it is checked only when you ask")
}

// loopbackOrigin reports whether a saved safe origin names this Mac.
func loopbackOrigin(origin string) bool {
	dest, err := egress.ValidateModelBaseURL(origin)
	return err == nil && dest.Class == egress.ClassLoopbackHTTP
}

// CheckModelConnection asks a saved model server for its model list with the saved credential.
func (a *API) CheckModelConnection(ctx context.Context, req CheckConnectionRequest) (CheckConnectionResponse, error) {
	if err := a.requireStore(); err != nil {
		return CheckConnectionResponse{}, err
	}
	mc, err := a.store.GetModelConnection(ctx, strings.TrimSpace(req.ID))
	if errors.Is(err, store.ErrNotFound) {
		return CheckConnectionResponse{}, NewError("not_found", "model connection not found")
	}
	if err != nil {
		return CheckConnectionResponse{}, err
	}
	// The saved row decides before the Keychain is read, so an automatic check of a remote
	// connection touches neither the Keychain nor the network. A loopback server marked as
	// forwarding to a hosted provider gets the hosted rule (design 9.2).
	if req.Automatic && (mc.ForwardsRemote || !loopbackOrigin(mc.SafeOrigin)) {
		return CheckConnectionResponse{}, errCheckNeedsClick()
	}

	baseURL, apiKey, err := a.resolveConnectionSecrets(ctx, mc)
	if err != nil {
		return CheckConnectionResponse{}, err
	}
	defer func() { secrets.Wipe(apiKey) }()
	if openai.IsChatGPTPlan(mc.Preset) {
		// The stored credential is a ChatGPT sign-in JSON blob; extract only the current
		// access token so refresh/id tokens never leave on the Authorization header.
		bearer, bErr := a.chatGPTConnectionBearer(ctx, mc, baseURL, apiKey)
		secrets.Wipe(apiKey)
		if bErr != nil {
			return CheckConnectionResponse{}, bErr
		}
		apiKey = bearer
	}
	ep, err := a.newCheckModelEndpoint(ctx, mc, baseURL, apiKey)
	if err != nil {
		return CheckConnectionResponse{}, err
	}
	defer ep.Close()
	// The request goes to the URL kept in the Keychain, so the automatic rule follows it too.
	if req.Automatic && ep.Class() != egress.ClassLoopbackHTTP {
		return CheckConnectionResponse{}, errCheckNeedsClick()
	}

	checkCtx, cancel := context.WithTimeout(ctx, probeRequestTimeout)
	defer cancel()
	res, err := a.modelAdapter.Probe(checkCtx, ep, mc.Preset, baseURL, a.buildModelRedactor(apiKey, baseURL, mc.URLInKeychain))
	if err != nil {
		return CheckConnectionResponse{}, mapModelAPIError(err)
	}
	return CheckConnectionResponse{OK: res.OK, Message: res.SafeStatus, CheckedAtMs: a.clock().UnixMilli()}, nil
}

// newCheckModelEndpoint declares only the GET routes of Probe, so the handle cannot send a completion.
func (a *API) newCheckModelEndpoint(ctx context.Context, mc store.ModelConnection, baseURL string, apiKey []byte) (*egress.ModelEndpoint, error) {
	dest, err := egress.ValidateModelBaseURL(baseURL)
	if err != nil {
		return nil, mapEgressAPIError(err)
	}
	torSOCKS, err := a.checkTorSOCKS(ctx, dest.Class)
	if err != nil {
		return nil, err
	}
	var getOnly []egress.Route
	for _, r := range openai.ResolveRoutes(mc.Preset, baseURL).AllowedRoutes() {
		if r.Method == http.MethodGet {
			getOnly = append(getOnly, r)
		}
	}
	ep, err := egress.NewModelEndpoint(egress.ModelEndpointConfig{
		BaseURL:          baseURL,
		DestinationLabel: mc.SafeOrigin,
		BearerToken:      apiKey,
		AllowedRoutes:    getOnly,
		Journal:          a.journal,
		TorSOCKS:         torSOCKS,
		ForwardsRemote:   mc.ForwardsRemote,
	})
	if err != nil {
		return nil, mapEgressAPIError(err)
	}
	return ep, nil
}

// CheckRPCProfile reads eth_chainId and the latest block header from a saved network.
// The header is hashed here and must match the hash the node reports.
func (a *API) CheckRPCProfile(ctx context.Context, req CheckConnectionRequest) (CheckConnectionResponse, error) {
	if err := a.requireStore(); err != nil {
		return CheckConnectionResponse{}, err
	}
	profile, err := a.store.GetRPCProfile(ctx, strings.TrimSpace(req.ID))
	if errors.Is(err, store.ErrNotFound) {
		return CheckConnectionResponse{}, NewError("not_found", "RPC profile not found")
	}
	if err != nil {
		return CheckConnectionResponse{}, err
	}
	if req.Automatic && !loopbackOrigin(profile.SafeOrigin) {
		return CheckConnectionResponse{}, errCheckNeedsClick()
	}

	rawURL, err := a.loadChainURL(ctx, profile)
	if err != nil {
		return CheckConnectionResponse{}, err
	}
	defer secrets.Wipe(rawURL)
	dest, err := egress.ValidateRPCURL(string(rawURL))
	if err != nil {
		return CheckConnectionResponse{}, mapEgressAPIError(err)
	}
	torSOCKS, err := a.checkTorSOCKS(ctx, dest.Class)
	if err != nil {
		return CheckConnectionResponse{}, err
	}
	ep, err := egress.NewRPCEndpoint(egress.RPCEndpointConfig{
		RawURL:           string(rawURL),
		DestinationLabel: profile.SafeOrigin,
		Journal:          a.journal,
		TorSOCKS:         torSOCKS,
	})
	if err != nil {
		return CheckConnectionResponse{}, mapEgressAPIError(err)
	}
	defer ep.Close()
	if req.Automatic && ep.Class() != egress.ClassLoopbackHTTP {
		return CheckConnectionResponse{}, errCheckNeedsClick()
	}

	client, err := rpc.New(ep)
	if err != nil {
		return CheckConnectionResponse{}, mapChainAPIError(err)
	}
	opts := read.DefaultProfileOptions(profile.ChainID, false)
	opts.Clock = a.clock
	reader, err := read.NewReader(client, profile.ChainID, opts)
	if err != nil {
		return CheckConnectionResponse{}, mapChainAPIError(err)
	}
	checkCtx, cancel := context.WithTimeout(ctx, rpcRequestTimeout)
	defer cancel()
	// BeginPass is the start of every chain read: eth_chainId and eth_getBlockByNumber("latest"),
	// the chain ID compared, the header hashed locally, and the head age checked on Sepolia.
	pass, err := reader.BeginPass(checkCtx)
	if err != nil {
		return CheckConnectionResponse{}, mapChainAPIError(err)
	}
	return CheckConnectionResponse{
		OK:          true,
		Message:     fmt.Sprintf("Block %d verified", pass.Head.Number),
		CheckedAtMs: a.clock().UnixMilli(),
	}, nil
}

// checkTorSOCKS is the only place a check reads the Tor address. Tor applies to a check exactly
// as it does to the other requests the app sends: a destination on this Mac never routes through
// Tor (DA-12), and a public one fails with tor_down while bundled Tor starts (design 3.3).
func (a *API) checkTorSOCKS(ctx context.Context, c egress.DestinationClass) (string, error) {
	return a.torFor(ctx, a.snapshotAtUse(ctx), c)
}
