package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
)

type realChainReaderAdapter struct {
	svc *read.Service
}

func (a realChainReaderAdapter) ProbeRPC(ctx context.Context, ep *egress.RPCEndpoint, expected core.ChainID) (RPCProbeResult, error) {
	return a.ProbeRPCWithOptions(ctx, ep, expected, false)
}

func (a realChainReaderAdapter) ProbeRPCWithOptions(ctx context.Context, ep *egress.RPCEndpoint, expected core.ChainID, lightClient bool) (RPCProbeResult, error) {
	res, err := a.svc.ProbeRPCWithOptions(ctx, ep, expected, lightClient)
	if err != nil {
		return RPCProbeResult{}, err
	}
	return RPCProbeResult{
		ChainID:             res.ChainID,
		BlockNumber:         res.BlockNumber,
		BlockHash:           res.BlockHash,
		BlockTimeUnix:       res.BlockTimeUnix,
		EIP1898OK:           res.EIP1898OK,
		LightClientFallback: res.LightClientFallback,
	}, nil
}

func (a realChainReaderAdapter) ReadBalance(ctx context.Context, ep *egress.RPCEndpoint, expected core.ChainID, addr core.Address) (BalanceResult, error) {
	return a.ReadBalanceWithOptions(ctx, ep, expected, addr, false)
}

func (a realChainReaderAdapter) ReadBalanceWithOptions(ctx context.Context, ep *egress.RPCEndpoint, expected core.ChainID, addr core.Address, lightClient bool) (BalanceResult, error) {
	obs, err := a.svc.ReadBalanceWithOptions(ctx, ep, expected, addr, lightClient)
	if err != nil {
		return BalanceResult{}, err
	}
	return BalanceResult{
		Address:       obs.Address.Checksum(),
		ChainID:       obs.ChainID,
		Wei:           obs.Wei.String(),
		FormattedETH:  obs.FormattedETH,
		BlockNumber:   obs.BlockNumber,
		BlockHash:     obs.BlockHash,
		BlockTimeUnix: obs.BlockTimeUnix,
		HeaderAgeSec:  obs.HeaderAgeSec,
		SourceLabel:   obs.SourceLabel,
	}, nil
}

func TestRealChainReaderRPCLifecycleAndBalanceSanitization(t *testing.T) {
	rawFixture, err := os.ReadFile(filepath.Join("..", "chain", "read", "testdata", "anvil-amsterdam-block.json"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	var env struct {
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(rawFixture, &env); err != nil {
		t.Fatalf("decode fixture: %v", err)
	}
	var blockObj struct {
		Hash string `json:"hash"`
	}
	_ = json.Unmarshal(env.Result, &blockObj)

	const secretPathKey = "rpc-super-secret-path-key-42"
	var failChain bool
	var failEIP1898 bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     uint64            `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		resp := map[string]any{"jsonrpc": "2.0", "id": req.ID}
		switch req.Method {
		case "eth_chainId":
			if failChain {
				resp["result"] = "0x1" // Mainnet
			} else {
				resp["result"] = "0x7a69" // Anvil
			}
		case "eth_getBlockByNumber":
			resp["result"] = json.RawMessage(env.Result)
		case "eth_getBalance":
			if failEIP1898 {
				resp["error"] = map[string]any{"code": -32004, "message": "method unsupported with " + secretPathKey}
			} else {
				resp["result"] = "0x1bc16d674ec80000" // 2 ETH
			}
		default:
			resp["error"] = map[string]any{"code": -32601, "message": "not allowed"}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	e := newTestHarness(t)
	e.api.chainReader = realChainReaderAdapter{
		svc: read.NewServiceWithClock(func() time.Time { return time.Unix(1700000025, 0) }),
	}

	ctx := context.Background()
	st, err := e.api.GetSettings(ctx, GetSettingsRequest{})
	if err != nil || !st.ChainReaderInstalled {
		t.Fatalf("GetSettings ChainReaderInstalled = %v, err = %v", st.ChainReaderInstalled, err)
	}

	// Capture keyed RPC URL via native secure prompt.
	e.prompter.secretOK = true
	e.prompter.secretBytes = []byte(srv.URL + "/v2/" + secretPathKey)
	capResp, err := e.api.CaptureSecret(ctx, CaptureSecretRequest{Kind: "rpc_url"})
	if err != nil || !capResp.Confirmed || strings.Contains(capResp.SafeOrigin, secretPathKey) {
		t.Fatalf("CaptureSecret(rpc_url) = %+v, err = %v", capResp, err)
	}

	// 1. Mainnet profile refused before network call.
	if _, err := e.api.TestRPCDraft(ctx, RPCDraftRequest{
		ChainID:             uint64(core.Mainnet),
		RPCURLSecretDraftID: capResp.SecretDraftID,
	}); err == nil || !strings.Contains(err.Error(), "mainnet_refused") {
		t.Fatalf("TestRPCDraft(Mainnet) = %v, want mainnet_refused", err)
	}

	// 2. RPC reporting Mainnet maps to mainnet_refused.
	failChain = true
	if _, err := e.api.TestRPCDraft(ctx, RPCDraftRequest{
		ChainID:             uint64(core.Anvil),
		RPCURLSecretDraftID: capResp.SecretDraftID,
	}); err == nil || !strings.Contains(err.Error(), "mainnet_refused") {
		t.Fatalf("TestRPCDraft(RPC reports Mainnet) = %v, want mainnet_refused", err)
	}
	failChain = false

	// 3. RPC lacking EIP-1898 maps cleanly to eip1898_unsupported and strips upstream message.
	failEIP1898 = true
	_, err = e.api.TestRPCDraft(ctx, RPCDraftRequest{
		ChainID:             uint64(core.Anvil),
		RPCURLSecretDraftID: capResp.SecretDraftID,
	})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != "eip1898_unsupported" || strings.Contains(err.Error(), secretPathKey) {
		t.Fatalf("TestRPCDraft(no EIP-1898) = %v, want eip1898_unsupported without secret", err)
	}
	failEIP1898 = false

	// 4. Verified probe -> activate -> set watch-only -> ReadBalance -> remove.
	probeResp, err := e.api.TestRPCDraft(ctx, RPCDraftRequest{
		ChainID:             uint64(core.Anvil),
		RPCURLSecretDraftID: capResp.SecretDraftID,
	})
	if err != nil || !probeResp.OK || !probeResp.Probe.EIP1898OK || probeResp.Probe.BlockHash != blockObj.Hash {
		t.Fatalf("TestRPCDraft(Anvil) = %+v, err = %v", probeResp, err)
	}

	actResp, err := e.api.ActivateRPC(ctx, RPCDraftRequest{
		DraftID:             probeResp.DraftID,
		Revision:            probeResp.Revision,
		Label:               "Local Anvil",
		ChainID:             uint64(core.Anvil),
		RPCURLSecretDraftID: capResp.SecretDraftID,
		SetActive:           true,
	})
	if err != nil || !actResp.Activated || actResp.Profile == nil {
		t.Fatalf("ActivateRPC = %+v, err = %v", actResp, err)
	}

	watchAddr := "0x52908400098527886E0F7030069857D2E4169EE7"
	if _, err := e.api.SetWatchAddress(ctx, SetWatchAddressRequest{Address: watchAddr}); err != nil {
		t.Fatalf("SetWatchAddress: %v", err)
	}

	balResp, err := e.api.ReadBalance(ctx, ReadBalanceRequest{})
	if err != nil {
		t.Fatalf("ReadBalance: %v", err)
	}
	if balResp.Balance.Address != watchAddr ||
		balResp.Balance.FormattedETH != "2" ||
		balResp.Balance.ProfileLabel != "Local Anvil" ||
		balResp.Balance.SafeOrigin != srv.URL ||
		balResp.Balance.SourceLabel != "RPC-reported" ||
		balResp.Balance.BlockNumber != 1 ||
		balResp.Balance.HeaderAgeSec != 25 {
		t.Fatalf("unexpected BalanceResult: %+v", balResp.Balance)
	}

	// Verify egress_attempts rows recorded sanitized safe origin and zero secret path keys.
	attempts, err := e.store.ListEgressAttempts(ctx, 100)
	if err != nil || len(attempts) == 0 {
		t.Fatalf("ListEgressAttempts = %d, %v", len(attempts), err)
	}
	for _, att := range attempts {
		if strings.Contains(att.DestinationLabel, secretPathKey) {
			t.Fatalf("egress_attempts leaked RPC secret key: %+v", att)
		}
		if att.Purpose != "rpc" || att.Outcome != "ok" {
			t.Errorf("unexpected egress attempt row: %+v", att)
		}
	}

	// Remove RPC cleans up Keychain entry cleanly.
	remResp, err := e.api.RemoveRPC(ctx, RemoveRPCRequest{ProfileID: actResp.Profile.ID})
	if err != nil || !remResp.Removed {
		t.Fatalf("RemoveRPC = %+v, err = %v", remResp, err)
	}
}
