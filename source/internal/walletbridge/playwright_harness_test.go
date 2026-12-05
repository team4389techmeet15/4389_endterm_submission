//go:build playwright

package walletbridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/decode"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
)

type harnessCommand struct {
	Cmd      string        `json:"cmd"`
	ChainID  uint64        `json:"chainId,omitempty"`
	Ms       int64         `json:"ms,omitempty"`
	From     string        `json:"from,omitempty"`
	To       string        `json:"to,omitempty"`
	Session  string        `json:"session,omitempty"`
	Token    string        `json:"token,omitempty"`
	Dest     string        `json:"dest,omitempty"`
	Gas      uint64        `json:"gas,omitempty"`
	X402     bool          `json:"x402,omitempty"`
	ValueWei string        `json:"valueWei,omitempty"`
	DataHex  string        `json:"dataHex,omitempty"`
	View     *CallView     `json:"view,omitempty"`
	Calls    []harnessCall `json:"calls,omitempty"`
	Step     SignCallStep  `json:"step,omitzero"`
	// LocalRPC is the local test network's address for a switch to 31337.
	LocalRPC string `json:"localRpc,omitempty"`
}

// harnessCall is one call of a start_send_calls command, as the Playwright test builds it.
type harnessCall struct {
	To       string   `json:"to"`
	ValueWei string   `json:"valueWei"`
	DataHex  string   `json:"dataHex"`
	View     CallView `json:"view"`
}

type harnessWalletState struct {
	Connected bool   `json:"connected"`
	Address   string `json:"address,omitempty"`
	ChainID   uint64 `json:"chainId,omitempty"`
}

type harnessResultEntry struct {
	OperationID   string        `json:"operationId"`
	Kind          OperationKind `json:"kind"`
	Status        ResultStatus  `json:"status"`
	Address       string        `json:"address,omitempty"`
	ChainID       uint64        `json:"chainId,omitempty"`
	TargetChainID uint64        `json:"targetChainId,omitempty"`
	ProviderName  string        `json:"providerName,omitempty"`
	ErrorCode     string        `json:"errorCode,omitempty"`
	ErrorMessage  string        `json:"errorMessage,omitempty"`
	TxHash        string        `json:"txHash,omitempty"`
	BatchCallID   string        `json:"batchCallId,omitempty"`
	RawGrantJSON  string        `json:"rawGrantJson,omitempty"`
}

type harnessResponse struct {
	OK              bool                 `json:"ok"`
	Error           string               `json:"error,omitempty"`
	URL             string               `json:"url,omitempty"`
	OperationID     string               `json:"operationId,omitempty"`
	MatchingCode    string               `json:"matchingCode,omitempty"`
	ActiveOperation *Operation           `json:"activeOperation,omitempty"`
	WalletState     *harnessWalletState  `json:"walletState,omitempty"`
	Results         []harnessResultEntry `json:"results,omitempty"`
	DataHex         string               `json:"dataHex,omitempty"`
	Vectors         []defiVector         `json:"vectors,omitempty"`
	MorphoVectors   []morphoVector       `json:"morphoVectors,omitempty"`
}

// TestPlaywrightBridgeHarness runs a stdio JSON-line controller wrapping the real
// fixed-port walletbridge.Start(127.0.0.1:42871) server for Playwright browser tests.
// Activate only via AL_WALLETBRIDGE_PLAYWRIGHT_HARNESS=1.
func TestPlaywrightBridgeHarness(t *testing.T) {
	if os.Getenv("AL_WALLETBRIDGE_PLAYWRIGHT_HARNESS") != "1" {
		t.Skip("set AL_WALLETBRIDGE_PLAYWRIGHT_HARNESS=1 to run the Playwright bridge harness")
	}

	var mu sync.Mutex
	now := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	var lastURL string
	var results []harnessResultEntry
	var walletState harnessWalletState

	bridge := Start(Config{
		Clock: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		},
		TTL: 5 * time.Minute,
		OpenURL: func(_ context.Context, _ string, bridgeURL string) error {
			mu.Lock()
			lastURL = bridgeURL
			mu.Unlock()
			return nil
		},
		OnResult: func(_ context.Context, res Result) error {
			mu.Lock()
			defer mu.Unlock()
			entry := harnessResultEntry{
				OperationID:   res.OperationID,
				Kind:          res.Kind,
				Status:        res.Status,
				TargetChainID: uint64(res.TargetChainID),
				ProviderName:  res.ProviderName,
				ErrorCode:     res.ErrorCode,
				ErrorMessage:  res.ErrorMessage,
			}
			if res.HasAddress {
				entry.Address = res.Address.Checksum()
			}
			if res.HasChainID {
				entry.ChainID = uint64(res.ChainID)
			}
			if res.SignTx != nil {
				entry.TxHash = "0x" + hex.EncodeToString(res.SignTx.TxHash[:])
			}
			if res.SignCall != nil {
				entry.TxHash = "0x" + hex.EncodeToString(res.SignCall.TxHash[:])
			}
			if res.SendBatch != nil {
				entry.BatchCallID = res.SendBatch.BatchCallID
				entry.TxHash = "0x" + hex.EncodeToString(res.SendBatch.TxHash[:])
			}
			if res.SendCalls != nil {
				entry.BatchCallID = res.SendCalls.BatchCallID
				entry.TxHash = "0x" + hex.EncodeToString(res.SendCalls.TxHash[:])
			}
			if res.RequestGrant != nil {
				entry.RawGrantJSON = string(res.RequestGrant.RawGrantJSON)
			}
			if res.DisableGrant != nil {
				entry.TxHash = "0x" + hex.EncodeToString(res.DisableGrant.TxHash[:])
			}
			results = append(results, entry)
			if (res.Kind == KindConnect || res.Kind == KindSwitch) && res.Status == StatusOK && res.HasAddress && res.HasChainID {
				walletState = harnessWalletState{
					Connected: true,
					Address:   res.Address.Checksum(),
					ChainID:   uint64(res.ChainID),
				}
			}
			return nil
		},
	})
	if !bridge.Available() {
		t.Fatalf("failed to bind %s: %s", ListenAddr, bridge.UnavailableReason())
	}
	defer func() {
		_ = bridge.Close(context.Background())
	}()

	writeResp := func(resp harnessResponse) {
		raw, err := json.Marshal(resp)
		if err != nil {
			t.Fatalf("marshal response: %v", err)
		}
		_, _ = fmt.Fprintln(os.Stdout, string(raw))
	}

	// Signal readiness on stdout.
	writeResp(harnessResponse{OK: true})

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		var cmd harnessCommand
		if err := json.Unmarshal(scanner.Bytes(), &cmd); err != nil {
			writeResp(harnessResponse{OK: false, Error: "invalid command"})
			continue
		}

		switch cmd.Cmd {
		case "start_flash_deploy":
			// A reviewed CREATE2 receiver deployment (DA-87).
			req := flashDeployRequest(t)
			if cmd.ChainID != 0 {
				req.ChainID = core.ChainID(cmd.ChainID)
			}
			op, err := bridge.StartSignTx(context.Background(), "com.google.Chrome", req)
			if err != nil {
				writeResp(harnessResponse{OK: false, Error: err.Error()})
				continue
			}
			mu.Lock()
			u := lastURL
			mu.Unlock()
			writeResp(harnessResponse{OK: true, URL: u, OperationID: op.OperationID, MatchingCode: op.MatchingCode})

		case "start_flash_arb":
			// A reviewed Uniswap-funded flash arbitrage (DA-87).
			req := flashArbRequest(t)
			if cmd.ChainID != 0 {
				req.ChainID = core.ChainID(cmd.ChainID)
			}
			op, err := bridge.StartSignTx(context.Background(), "com.google.Chrome", req)
			if err != nil {
				writeResp(harnessResponse{OK: false, Error: err.Error()})
				continue
			}
			mu.Lock()
			u := lastURL
			mu.Unlock()
			writeResp(harnessResponse{OK: true, URL: u, OperationID: op.OperationID, MatchingCode: op.MatchingCode})

		case "start_bridge_deposit":
			// A reviewed canonical deposit to Base, OP, or Arbitrum Sepolia (DA-88, DA-90).
			op, err := bridge.StartSignTx(context.Background(), "com.google.Chrome", bridgeRequest(t, cmd.Dest))
			if err != nil {
				writeResp(harnessResponse{OK: false, Error: err.Error()})
				continue
			}
			mu.Lock()
			u := lastURL
			mu.Unlock()
			writeResp(harnessResponse{OK: true, URL: u, OperationID: op.OperationID, MatchingCode: op.MatchingCode})

		case "start_cctp_approve":
			op, err := bridge.StartSignTx(context.Background(), "com.google.Chrome", cctpApproveRequest(t))
			if err != nil {
				writeResp(harnessResponse{OK: false, Error: err.Error()})
				continue
			}
			mu.Lock()
			u := lastURL
			mu.Unlock()
			writeResp(harnessResponse{OK: true, URL: u, OperationID: op.OperationID, MatchingCode: op.MatchingCode})

		case "start_cctp_burn":
			// A reviewed Circle CCTP V2 burn with the forwarding hook (DA-89).
			op, err := bridge.StartSignTx(context.Background(), "com.google.Chrome", cctpBurnRequest(t))
			if err != nil {
				writeResp(harnessResponse{OK: false, Error: err.Error()})
				continue
			}
			mu.Lock()
			u := lastURL
			mu.Unlock()
			writeResp(harnessResponse{OK: true, URL: u, OperationID: op.OperationID, MatchingCode: op.MatchingCode})

		case "start_lp_collect":
			owner, _ := core.ParseAddress("0x90F79bf6EB2c4f870365E785982E1f101E93b906")
			req := lpCollectFixture(t, owner)
			op, err := bridge.StartSignTx(context.Background(), "com.google.Chrome", req)
			if err != nil {
				writeResp(harnessResponse{OK: false, Error: err.Error()})
				continue
			}
			mu.Lock()
			u := lastURL
			mu.Unlock()
			writeResp(harnessResponse{OK: true, URL: u, OperationID: op.OperationID, MatchingCode: op.MatchingCode})

		case "start_gmx_order":
			owner, _ := core.ParseAddress("0x90F79bf6EB2c4f870365E785982E1f101E93b906")
			op, err := bridge.StartSignTx(context.Background(), "com.google.Chrome", gmxRequestForOwner(t, owner))
			if err != nil {
				writeResp(harnessResponse{OK: false, Error: err.Error()})
				continue
			}
			mu.Lock()
			u := lastURL
			mu.Unlock()
			writeResp(harnessResponse{OK: true, URL: u, OperationID: op.OperationID, MatchingCode: op.MatchingCode})

		case "start_gmx_real_order":
			owner, _ := core.ParseAddress("0x3884d7c9bA39C00CE28b5F8bD26102Cd057fB9E4")
			op, err := bridge.StartSignTx(context.Background(), "com.google.Chrome", gmxRealRequestForOwner(t, owner))
			if err != nil {
				writeResp(harnessResponse{OK: false, Error: err.Error()})
				continue
			}
			mu.Lock()
			u := lastURL
			mu.Unlock()
			writeResp(harnessResponse{OK: true, URL: u, OperationID: op.OperationID, MatchingCode: op.MatchingCode})

		case "reset":
			_ = bridge.Cancel(context.Background())
			mu.Lock()
			lastURL = ""
			results = nil
			walletState = harnessWalletState{}
			mu.Unlock()
			writeResp(harnessResponse{OK: true})

		case "start_connect":
			op, err := bridge.StartConnect(context.Background(), "com.google.Chrome")
			if err != nil {
				writeResp(harnessResponse{OK: false, Error: err.Error()})
				continue
			}
			mu.Lock()
			u := lastURL
			mu.Unlock()
			writeResp(harnessResponse{
				OK:           true,
				URL:          u,
				OperationID:  op.OperationID,
				MatchingCode: op.MatchingCode,
			})

		case "start_switch":
			op, err := bridge.StartSwitch(context.Background(), "com.google.Chrome", core.ChainID(cmd.ChainID), cmd.LocalRPC)
			if err != nil {
				writeResp(harnessResponse{OK: false, Error: err.Error()})
				continue
			}
			mu.Lock()
			u := lastURL
			mu.Unlock()
			writeResp(harnessResponse{
				OK:           true,
				URL:          u,
				OperationID:  op.OperationID,
				MatchingCode: op.MatchingCode,
			})

		case "start_sign_erc20":
			amt := core.UnitsFromUint64(32500000)
			recAddr, _ := core.ParseAddress(cmd.To)
			data := make([]byte, 68)
			copy(data[:4], []byte{0xa9, 0x05, 0x9c, 0xbb})
			copy(data[16:36], recAddr[:])
			amt.BigInt().FillBytes(data[36:68])
			op, err := bridge.StartSignTx(context.Background(), "com.google.Chrome", SignTxRequest{
				From:    cmd.From,
				To:      cmd.Token,
				ChainID: core.ChainID(cmd.ChainID),
				Data:    data,
				Summary: CallSummary{
					Kind:      "erc20",
					Asset:     "USDC",
					Recipient: cmd.To,
					Token:     cmd.Token,
					Amount:    amt.String(),
					Decimals:  6,
				},
			})
			if err != nil {
				writeResp(harnessResponse{OK: false, Error: err.Error()})
				continue
			}
			mu.Lock()
			u := lastURL
			mu.Unlock()
			writeResp(harnessResponse{OK: true, URL: u, OperationID: op.OperationID, MatchingCode: op.MatchingCode})

		case "start_sign_call":
			// The Playwright test supplies the raw payload and view, so StartSignCall
			// validates exactly what the page later decodes on its own.
			value, valueErr := core.ParseWei(cmd.ValueWei)
			data, dataErr := hex.DecodeString(strings.TrimPrefix(cmd.DataHex, "0x"))
			if valueErr != nil || dataErr != nil || cmd.View == nil {
				writeResp(harnessResponse{OK: false, Error: "invalid start_sign_call command"})
				continue
			}
			chainID := core.ChainID(cmd.ChainID)
			reg, err := loadRegistries(chainID)
			if err != nil {
				writeResp(harnessResponse{OK: false, Error: err.Error()})
				continue
			}
			from, _ := core.ParseAddress(cmd.From)
			to, _ := core.ParseAddress(cmd.To)
			payload := chain.Payload{ChainID: chainID, From: from, To: to, Value: value, Data: data}
			gas := cmd.Gas
			if gas == 0 {
				gas = testGasLimit
			}
			// The registry check, the display lookup and the head decimals stand for what the
			// app passes, over the same pinned registries.
			op, err := bridge.StartSignCall(context.Background(), "com.google.Chrome", SignCallRequest{
				From:          cmd.From,
				To:            cmd.To,
				ChainID:       chainID,
				ValueWei:      value,
				Data:          data,
				Call:          *cmd.View,
				Targets:       reg.targets,
				GasLimit:      gas,
				TokenDecimals: reg.headDecimals(payload),
				CheckTargets: func(shown decode.DefiCall) error {
					verified, err := decode.VerifyCall(payload, from, reg.protocols, reg.tokens)
					if err == nil && verified != shown {
						err = decode.ErrForeignTarget
					}
					return err
				},
				Labels: reg.labels,
				Step:   cmd.Step,
			})
			if err != nil {
				writeResp(harnessResponse{OK: false, Error: err.Error()})
				continue
			}
			mu.Lock()
			u := lastURL
			mu.Unlock()
			writeResp(harnessResponse{OK: true, URL: u, OperationID: op.OperationID, MatchingCode: op.MatchingCode})

		case "start_send_calls":
			chainID := core.ChainID(cmd.ChainID)
			reg, err := loadRegistries(chainID)
			if err != nil {
				writeResp(harnessResponse{OK: false, Error: err.Error()})
				continue
			}
			from, _ := core.ParseAddress(cmd.From)
			req := SendCallsRequest{
				From:          cmd.From,
				ChainID:       chainID,
				Targets:       reg.targets,
				Labels:        reg.labels,
				TokenDecimals: map[core.Address]uint8{},
				CheckTargets: func(shown decode.DefiCall) error {
					return decode.CheckTargets(shown, reg.protocols, reg.tokens)
				},
			}
			bad := false
			for _, c := range cmd.Calls {
				value, valueErr := core.ParseWei(c.ValueWei)
				data, dataErr := hex.DecodeString(strings.TrimPrefix(c.DataHex, "0x"))
				to, toErr := core.ParseAddress(c.To)
				if valueErr != nil || dataErr != nil || toErr != nil {
					bad = true
					break
				}
				req.Calls = append(req.Calls, SignCallSpec{To: c.To, ValueWei: value, Data: data, Call: c.View})
				for a, d := range reg.headDecimals(chain.Payload{ChainID: chainID, From: from, To: to, Value: value, Data: data}) {
					req.TokenDecimals[a] = d
				}
			}
			if bad {
				writeResp(harnessResponse{OK: false, Error: "invalid start_send_calls command"})
				continue
			}
			op, err := bridge.StartSendCalls(context.Background(), "com.google.Chrome", req)
			if err != nil {
				writeResp(harnessResponse{OK: false, Error: err.Error()})
				continue
			}
			mu.Lock()
			u := lastURL
			mu.Unlock()
			writeResp(harnessResponse{OK: true, URL: u, OperationID: op.OperationID, MatchingCode: op.MatchingCode})

		case "defi_vectors":
			vectors, err := defiVectors(t, cmd.From)
			if err != nil {
				writeResp(harnessResponse{OK: false, Error: err.Error()})
				continue
			}
			writeResp(harnessResponse{OK: true, Vectors: vectors})

		case "morpho_vectors":
			vectors, err := morphoVectors(cmd.From)
			if err != nil {
				writeResp(harnessResponse{OK: false, Error: err.Error()})
				continue
			}
			writeResp(harnessResponse{OK: true, MorphoVectors: vectors})

		case "start_send_batch":
			ethAmt := core.UnitsFromUint64(100000000000000000)
			usdcAmt := core.UnitsFromUint64(15000000)
			recAddr, _ := core.ParseAddress(cmd.To)
			erc20Data := make([]byte, 68)
			copy(erc20Data[:4], []byte{0xa9, 0x05, 0x9c, 0xbb})
			copy(erc20Data[16:36], recAddr[:])
			usdcAmt.BigInt().FillBytes(erc20Data[36:68])
			op, err := bridge.StartSendBatch(context.Background(), "com.google.Chrome", SendBatchRequest{
				From:    cmd.From,
				ChainID: core.ChainID(cmd.ChainID),
				Calls: []BatchCallSpec{
					{
						To:       cmd.To,
						ValueWei: ethAmt,
						Summary:  CallSummary{Kind: "eth", Asset: "ETH", Recipient: cmd.To, Amount: ethAmt.String(), Decimals: 18},
					},
					{
						To:      cmd.Token,
						Data:    erc20Data,
						Summary: CallSummary{Kind: "erc20", Asset: "USDC", Recipient: cmd.To, Token: cmd.Token, Amount: usdcAmt.String(), Decimals: 6},
					},
				},
			})
			if err != nil {
				writeResp(harnessResponse{OK: false, Error: err.Error()})
				continue
			}
			mu.Lock()
			u := lastURL
			mu.Unlock()
			writeResp(harnessResponse{OK: true, URL: u, OperationID: op.OperationID, MatchingCode: op.MatchingCode})

		case "start_lend_supply":
			// A reviewed Aave supply.
			op, err := bridge.StartSignTx(context.Background(), "com.google.Chrome", lendingRequest(t, "USDC", "supply"))
			if err != nil {
				writeResp(harnessResponse{OK: false, Error: err.Error()})
				continue
			}
			mu.Lock()
			u := lastURL
			mu.Unlock()
			writeResp(harnessResponse{OK: true, URL: u, OperationID: op.OperationID, MatchingCode: op.MatchingCode})

		case "start_stake_batch":
			// A wrap with its exact approval as one atomic batch (DA-86).
			batchCall := func(action string) BatchCallSpec {
				r := stakingRequest(t, action)
				return BatchCallSpec{To: r.To, ValueWei: r.ValueWei, Data: r.Data, Summary: r.Summary}
			}
			op, err := bridge.StartSendBatch(context.Background(), "com.google.Chrome", SendBatchRequest{
				From: tradeUser, ChainID: core.Sepolia, Calls: []BatchCallSpec{batchCall("approve"), batchCall("wrap")},
			})
			if err != nil {
				writeResp(harnessResponse{OK: false, Error: err.Error()})
				continue
			}
			mu.Lock()
			u := lastURL
			mu.Unlock()
			writeResp(harnessResponse{OK: true, URL: u, OperationID: op.OperationID, MatchingCode: op.MatchingCode})

		case "start_stake_submit", "start_stake_approve", "start_stake_wrap", "start_stake_unwrap":
			// A reviewed Lido action on Ethereum Sepolia (DA-86).
			op, err := bridge.StartSignTx(context.Background(), "com.google.Chrome", stakingRequest(t, strings.TrimPrefix(cmd.Cmd, "start_stake_")))
			if err != nil {
				writeResp(harnessResponse{OK: false, Error: err.Error()})
				continue
			}
			mu.Lock()
			u := lastURL
			mu.Unlock()
			writeResp(harnessResponse{OK: true, URL: u, OperationID: op.OperationID, MatchingCode: op.MatchingCode})

		case "start_sign_trade":
			// A Uniswap V3 buy with ETH (DA-84), from trade_test.go fixtures.
			op, err := bridge.StartSignTx(context.Background(), "com.google.Chrome", buyRequest(t))
			if err != nil {
				writeResp(harnessResponse{OK: false, Error: err.Error()})
				continue
			}
			mu.Lock()
			u := lastURL
			mu.Unlock()
			writeResp(harnessResponse{OK: true, URL: u, OperationID: op.OperationID, MatchingCode: op.MatchingCode})

		case "start_batch_trade":
			// An exact approval plus a Uniswap V3 sell to ETH in one atomic batch.
			op, err := bridge.StartSendBatch(context.Background(), "com.google.Chrome", sellRequest(t))
			if err != nil {
				writeResp(harnessResponse{OK: false, Error: err.Error()})
				continue
			}
			mu.Lock()
			u := lastURL
			mu.Unlock()
			writeResp(harnessResponse{OK: true, URL: u, OperationID: op.OperationID, MatchingCode: op.MatchingCode})

		case "start_request_grant":
			op, err := bridge.StartRequestGrant(context.Background(), "com.google.Chrome", RequestGrantRequest{
				From:           cmd.From,
				SessionSigner:  cmd.Session,
				ChainID:        core.ChainID(cmd.ChainID),
				PermissionType: GrantERC20Periodic,
				Asset:          "USDC",
				Token:          cmd.Token,
				Decimals:       6,
				Recipients:     []string{testRecipientValid},
				PeriodAmount:   core.UnitsFromUint64(50_000_000),
				PeriodSeconds:  86400,
				StartTime:      1790000000,
				Expiry:         1792592000,
				Justification:  "Daily 50 USDC limit",
			})
			if err != nil {
				writeResp(harnessResponse{OK: false, Error: err.Error()})
				continue
			}
			mu.Lock()
			u := lastURL
			mu.Unlock()
			writeResp(harnessResponse{OK: true, URL: u, OperationID: op.OperationID, MatchingCode: op.MatchingCode})

		case "start_disable_grant":
			// The same delegation shape grants.BuildDisablePayload revokes, signed by cmd.From.
			req := validDisableGrantRequest(t)
			req.From = cmd.From
			req.ChainID = core.ChainID(cmd.ChainID)
			req.Data = testDisableData(t, cmd.From)
			if cmd.X402 {
				req = x402DisableGrantRequest(t, cmd.From, req.ChainID)
			}
			if cmd.Gas != 0 {
				req.GasLimit = cmd.Gas
			}
			op, err := bridge.StartDisableGrant(context.Background(), "com.google.Chrome", req)
			if err != nil {
				writeResp(harnessResponse{OK: false, Error: err.Error()})
				continue
			}
			mu.Lock()
			u := lastURL
			mu.Unlock()
			writeResp(harnessResponse{OK: true, URL: u, OperationID: op.OperationID, MatchingCode: op.MatchingCode, DataHex: "0x" + hex.EncodeToString(req.Data)})

		case "cancel":
			_ = bridge.Cancel(context.Background())
			writeResp(harnessResponse{OK: true})

		case "advance_ms":
			mu.Lock()
			now = now.Add(time.Duration(cmd.Ms) * time.Millisecond)
			mu.Unlock()
			writeResp(harnessResponse{OK: true})

		case "state":
			mu.Lock()
			wsCopy := walletState
			resCopy := append([]harnessResultEntry(nil), results...)
			mu.Unlock()
			writeResp(harnessResponse{
				OK:              true,
				ActiveOperation: bridge.ActiveOperation(),
				WalletState:     &wsCopy,
				Results:         resCopy,
			})

		case "quit":
			writeResp(harnessResponse{OK: true})
			return

		default:
			writeResp(harnessResponse{OK: false, Error: "unknown cmd"})
		}
	}
}

// harnessRegistries are the pinned registries of one chain, with the targets, the
// display lookup and the head decimals built the way the app builds them.
type harnessRegistries struct {
	tokens    registry.Registry
	protocols registry.Protocols
	targets   decode.Targets
	labels    registryLabels
}

func loadRegistries(chainID core.ChainID) (harnessRegistries, error) {
	tokens, err := registry.Load(chainID)
	if err != nil {
		return harnessRegistries{}, err
	}
	protocols, err := registry.LoadProtocols(chainID)
	if err != nil {
		return harnessRegistries{}, err
	}
	return harnessRegistries{
		tokens:    tokens,
		protocols: protocols,
		targets:   decode.NewTargets(protocols, tokens),
		labels:    registryLabels{tokens: tokens, protocols: protocols},
	}, nil
}

// headDecimals stands for decimals() read at the review head: the registry decimals of
// every listed token of the decoded call.
func (r harnessRegistries) headDecimals(p chain.Payload) map[core.Address]uint8 {
	out := map[core.Address]uint8{}
	decoded, err := decode.DecodeCall(p, r.targets)
	if err != nil {
		return out
	}
	r.addDecimals(out, decoded)
	return out
}

func (r harnessRegistries) addDecimals(out map[core.Address]uint8, c decode.DefiCall) {
	for _, token := range callTokens(r.targets, c) {
		if label, ok := r.labels.Token(token); ok {
			out[token] = label.Decimals
		}
	}
}

// registryLabels is the display lookup over the pinned registries, built the way the
// app builds it.
type registryLabels struct {
	tokens    registry.Registry
	protocols registry.Protocols
}

func (l registryLabels) Token(a core.Address) (TokenLabel, bool) {
	tok, ok := l.tokens.ByAddress(a)
	return TokenLabel{Symbol: tok.Symbol, Decimals: tok.Decimals}, ok
}

func (l registryLabels) Protocol(a core.Address) (string, bool) {
	return l.protocols.Spender(a)
}

// defiVector is one payload with Go's verdict on it, for the page decoder to match.
type defiVector struct {
	Name     string            `json:"name"`
	To       string            `json:"to"`
	ValueHex string            `json:"valueHex"`
	DataHex  string            `json:"dataHex"`
	Roles    map[string]string `json:"roles"`
	Tokens   map[string]uint8  `json:"tokens"`
	// Go is "malformed" when DecodeCall refuses, "foreign_proceeds" when a beneficiary
	// is not the sender, "unlabeled" when the Anvil registry cannot label a contract,
	// and "ok" otherwise.
	Go string `json:"go"`
	// View is Go's view of a decoded call: labelled when Go is "ok", typed only otherwise.
	View *CallView `json:"view,omitempty"`
}

// defiVectors replaces each argument word of every canonical call with values at every
// bound the decoders check, sends each call to every pinned contract, and changes its
// envelope. Go decodes every result the way StartSignCall does. The role and token
// tables are the ones Go would send for the decoded call, or for the canonical call when
// the decode fails.
func defiVectors(t *testing.T, from string) ([]defiVector, error) {
	owner, err := parseStrictEIP55(from)
	if err != nil {
		return nil, err
	}
	reg, err := loadRegistries(core.Anvil)
	if err != nil {
		return nil, err
	}

	pow2 := func(n uint) *big.Int { return new(big.Int).Lsh(big.NewInt(1), n) }
	minus1 := func(n *big.Int) *big.Int { return new(big.Int).Sub(n, big.NewInt(1)) }
	words := map[string][]byte{}
	for name, n := range map[string]*big.Int{
		"0": big.NewInt(0), "1": big.NewInt(1), "2": big.NewInt(2), "3": big.NewInt(3), "32": big.NewInt(32),
		"64": big.NewInt(64), "128": big.NewInt(128), "160": big.NewInt(160), "228": big.NewInt(228), "500": big.NewInt(500),
		"2^24-1": minus1(pow2(24)), "2^24": pow2(24), "2^64-1": minus1(pow2(64)), "2^64": pow2(64),
		"2^128-1": minus1(pow2(128)), "2^128": pow2(128), "2^160-1": minus1(pow2(160)), "2^160": pow2(160),
		"2^255": pow2(255), "max-1": minus1(minus1(pow2(256))), "max": minus1(pow2(256)),
	} {
		words[name] = n.FillBytes(make([]byte, 32))
	}
	pinned := map[string]string{
		"owner": from, "other": testRecipientValid, "usdc": testUSDC, "dai": testDAI, "weth": testWETH, "steth": testStETH,
		"wsteth": testWstETH, "router": testSwapRouter, "v2router": testV2Router, "pool": testAavePool, "depositpool": testDepositPool,
	}
	for name, addr := range pinned {
		words["addr_"+name] = addrWord(t, addr)
	}
	dirtyHigh := addrWord(t, testUSDC)
	dirtyHigh[0] = 0x01
	dirtyLow := addrWord(t, testUSDC)
	dirtyLow[11] = 0x01
	words["addr_dirty_high"], words["addr_dirty_low"] = dirtyHigh, dirtyLow

	selectors := []string{
		selApprove, selWETHDeposit, selWETHWithdraw, selMulticall, selV2ETHForTokens, selV2TokensForETH,
		selAaveSupply, selAaveWithdraw, selAaveBorrow, selAaveRepay, selLidoSubmit, selWstETHWrap,
	}
	var out []defiVector
	add := func(name, to string, value core.Wei, data []byte, canonical decode.DefiCall) {
		v := defiVector{Name: name, To: to, ValueHex: unitsToHex(value), DataHex: "0x" + hex.EncodeToString(data)}
		toAddr, _ := core.ParseAddress(to)
		decoded, err := decode.DecodeCall(chain.Payload{ChainID: core.Anvil, From: owner, To: toAddr, Value: value, Data: data}, reg.targets)
		tables := canonical
		if err == nil {
			tables = decoded
		}
		decimals := map[core.Address]uint8{}
		reg.addDecimals(decimals, tables)
		v.Roles, v.Tokens = map[string]string{}, map[string]uint8{}
		addRoles(v.Roles, tables, reg.targets)
		for a, d := range decimals {
			v.Tokens[a.Checksum()] = d
		}
		switch {
		case err != nil:
			v.Go = "malformed"
		case decode.CheckOwnProceeds(decoded, owner) != nil:
			v.Go, v.View = "foreign_proceeds", ptr(TypedCallView(decoded))
		default:
			view := TypedCallView(decoded)
			if labelCall(&view, decoded, reg.labels, reg.targets) != nil {
				v.Go, v.View = "unlabeled", ptr(TypedCallView(decoded))
			} else {
				v.Go, v.View = "ok", &view
			}
		}
		out = append(out, v)
	}
	for _, c := range signCallCases(t, from) {
		canonical, err := decode.DecodeCall(chain.Payload{ChainID: core.Anvil, From: owner, To: mustParse(t, c.to), Value: c.value, Data: c.data}, reg.targets)
		if err != nil {
			return nil, fmt.Errorf("%s does not decode: %w", c.name, err)
		}
		vary := func(name string, value core.Wei, data []byte) { add(c.name+"/"+name, c.to, value, data, canonical) }
		vary("canonical", c.value, c.data)
		offsets := []int{}
		for i := 0; i < (len(c.data)-4)/32; i++ {
			offsets = append(offsets, 4+i*32)
		}
		multicall := len(c.data) >= 4 && hex.EncodeToString(c.data[:4]) == selMulticall
		if multicall {
			// The inner call's selector sits after the five heads, so its words are not
			// on the outer word grid.
			for j := 0; j < 7; j++ {
				offsets = append(offsets, 4+5*32+4+j*32)
			}
			for _, inner := range []string{selExactIn, selExactOut, selApprove} {
				raw, _ := hex.DecodeString(inner)
				data := bytes.Clone(c.data)
				copy(data[4+5*32:], raw)
				vary("inner_selector="+inner, c.value, data)
			}
		}
		for _, at := range offsets {
			for name, w := range words {
				data := bytes.Clone(c.data)
				copy(data[at:], w)
				vary(fmt.Sprintf("byte%d=%s", at, name), c.value, data)
			}
		}
		args := []byte{}
		if len(c.data) >= 4 {
			args = c.data[4:]
		}
		for _, sel := range selectors {
			raw, _ := hex.DecodeString(sel)
			vary("selector="+sel, c.value, append(raw, args...))
		}
		for name, addr := range pinned {
			add(c.name+"/to="+name, addr, c.value, c.data, canonical)
		}
		vary("value=1", core.UnitsFromUint64(1), c.data)
		vary("value=0", core.ZeroUnits(), c.data)
		vary("empty_data", c.value, nil)
		if len(c.data) > 0 {
			vary("short", c.value, c.data[:len(c.data)-1])
		}
		vary("long_byte", c.value, append(bytes.Clone(c.data), 0))
		vary("long_word", c.value, append(bytes.Clone(c.data), make([]byte, 32)...))
		add(c.name+"/zero_target", "0x0000000000000000000000000000000000000000", c.value, c.data, canonical)
	}
	return out, nil
}

func ptr[T any](v T) *T { return &v }
