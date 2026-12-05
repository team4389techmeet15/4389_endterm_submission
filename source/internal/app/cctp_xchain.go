package app

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"net/url"
	"strings"

	"accesslayer/internal/cctp"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/store"
	"accesslayer/internal/walletbridge"
	"accesslayer/internal/xchain"
	"github.com/ethereum/go-ethereum/common/hexutil"
)

type CCTPTransferRequest struct {
	Destination string `json:"destination"`
	Amount      string `json:"amount"`
}

type irisFeeResponse struct {
	Fast, Standard struct{ MinimumFee, ForwardingFee string }
}

func (a *API) cctpMessageStatus(ctx context.Context, txHash string) (string, error) {
	// The Tor address comes from the Tor route at the time of use (tor_route.go).
	tor, err := a.torFor(ctx, a.snapshotAtUse(ctx), egress.ClassPublicHTTPS)
	if err != nil {
		return "", err
	}
	ep, err := egress.NewAttestEndpoint(egress.FetchEndpointConfig{Journal: a.journal, MaxResponseBytes: 65536, TorSOCKS: tor})
	if err != nil {
		return "", err
	}
	defer ep.Close()
	u := "https://iris-api-sandbox.circle.com/v2/messages/0?transactionHash=" + url.QueryEscape(txHash)
	r, err := ep.Get(ctx, u)
	if err != nil || r.StatusCode != 200 {
		return "", fmt.Errorf("iris message unavailable")
	}
	var body struct {
		Messages []struct {
			Status           string `json:"status"`
			ForwardingStatus string `json:"forwardingStatus"`
			Attestation      string `json:"attestation"`
		} `json:"messages"`
	}
	if json.Unmarshal(r.Body, &body) != nil || len(body.Messages) == 0 {
		return "", nil
	}
	m := body.Messages[0]
	f := strings.ToLower(m.ForwardingStatus)
	s := strings.ToLower(m.Status)
	if f == "complete" || f == "completed" || f == "forwarded" {
		return "forwarded", nil
	}
	if s == "complete" || s == "completed" || s == "attested" || m.Attestation != "" {
		return "attested", nil
	}
	return "in_flight", nil
}

func cctpDestination(name string) (uint64, uint32, string, bool) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "base", "base sepolia":
		return xchain.BaseSepolia, cctp.BaseDomain, "Base Sepolia", true
	case "op", "optimism", "op sepolia":
		return xchain.OPSepolia, cctp.OPDomain, "OP Sepolia", true
	case "arbitrum", "arbitrum sepolia":
		return xchain.ArbitrumSepolia, cctp.ArbitrumDomain, "Arbitrum Sepolia", true
	default:
		return 0, 0, "", false
	}
}

// irisOrigin is Circle's Iris sandbox API, the only host of the attest egress purpose.
const irisOrigin = "https://iris-api-sandbox.circle.com"

// readIris sends one GET of path to Circle's Iris sandbox API, over Tor when Tor is on.
func (a *API) readIris(ctx context.Context, path string) (*egress.FetchResponse, error) {
	// The Tor address comes from the Tor route at the time of use (tor_route.go).
	tor, err := a.torFor(ctx, a.snapshotAtUse(ctx), egress.ClassPublicHTTPS)
	if err != nil {
		return nil, err
	}
	ep, err := egress.NewAttestEndpoint(egress.FetchEndpointConfig{Journal: a.journal, MaxResponseBytes: 32768, TorSOCKS: tor})
	if err != nil {
		return nil, err
	}
	defer ep.Close()
	return ep.Get(ctx, irisOrigin+path)
}

func (a *API) cctpFee(ctx context.Context, domain uint32, amount *big.Int) (*big.Int, error) {
	r, err := a.irisFeeRead(ctx, "/v2/burn/USDC/fees/0/"+fmt.Sprint(domain)+"?forward=true")
	if err != nil || r.StatusCode != 200 {
		return nil, fmt.Errorf("iris fee unavailable")
	}
	// Iris returns an array of finality tiers. Fast finality is 1000, the
	// same value the burn pins, and the worst forwarding quote is the high one.
	var rows []struct {
		FinalityThreshold uint32      `json:"finalityThreshold"`
		MinimumFee        json.Number `json:"minimumFee"`
		ForwardFee        struct {
			Low  json.Number `json:"low"`
			Med  json.Number `json:"med"`
			High json.Number `json:"high"`
		} `json:"forwardFee"`
	}
	if json.Unmarshal(r.Body, &rows) != nil || len(rows) == 0 {
		return nil, fmt.Errorf("iris fee response")
	}
	row := rows[0]
	for _, x := range rows {
		if x.FinalityThreshold == cctp.FastFinality {
			row = x
			break
		}
	}
	minBPS, okMin := new(big.Int).SetString(row.MinimumFee.String(), 10)
	forward, okFwd := new(big.Int).SetString(row.ForwardFee.High.String(), 10)
	if !okMin || !okFwd {
		return nil, fmt.Errorf("iris fee response")
	}
	protocol := new(big.Int).Mul(amount, minBPS)
	protocol.Add(protocol, big.NewInt(9_999)).Div(protocol, big.NewInt(10_000))
	return new(big.Int).Add(forward, protocol), nil
}

func (a *API) RequestCCTPTransfer(ctx context.Context, req CCTPTransferRequest) (WalletOperationInfo, error) {
	// DA-99: a pinned contract that changed on chain holds the venue until the user
	// acknowledges the watcher alert.
	if err := a.checkVenueHold(ctx, venueCCTP); err != nil {
		return WalletOperationInfo{}, err
	}
	var empty WalletOperationInfo
	if a.actionBridge == nil || a.prompter == nil {
		return empty, NewError("bridge_unavailable", "Connect a browser wallet.")
	}
	if err := a.requireStore(); err != nil {
		return empty, err
	}
	ws, err := a.store.GetWalletState(ctx)
	if err != nil {
		return empty, err
	}
	if ws == nil || ws.Source != store.WalletSourceBridge || ws.ReportedChainID == nil || core.ChainID(*ws.ReportedChainID) != core.Sepolia {
		return empty, NewError("wallet_required", "Connect your browser wallet on Ethereum Sepolia.")
	}
	dest, domain, name, ok := cctpDestination(req.Destination)
	if !ok {
		return empty, NewError("unsupported_destination", "Choose Base Sepolia, OP Sepolia, or Arbitrum Sepolia.")
	}
	amount, ok := new(big.Int).SetString(req.Amount, 10)
	if !ok || amount.Sign() <= 0 || amount.BitLen() > 255 {
		return empty, NewError("invalid_amount", "Enter a positive amount of USDC.")
	}
	before, err := a.destinationTokenBalance(ctx, dest, ws.Address)
	if err != nil {
		return empty, NewError("destination_rpc_unavailable", "The destination USDC balance is unavailable.")
	}
	fee, err := a.cctpFee(ctx, domain, amount)
	if err != nil {
		return empty, NewError("cctp_fee_unavailable", "Circle's forwarding fee is unavailable.")
	}
	// The Iris fee is already denominated in USDC base units. Add a bounded 10 percent buffer.
	maxFee := new(big.Int).Add(fee, new(big.Int).Div(new(big.Int).Set(fee), big.NewInt(10)))
	if maxFee.Sign() == 0 {
		maxFee.SetInt64(1)
	}
	if maxFee.Cmp(amount) >= 0 {
		return empty, NewError("cctp_fee_too_high", "Circle's maximum fee is not below the transfer amount.")
	}
	burn := cctp.Burn{Amount: amount, DestinationDomain: domain, Owner: ws.Address, MaxFee: maxFee, Finality: cctp.FastFinality}
	call, _ := cctp.BuildBurn(core.Sepolia, burn)
	rt, err := a.openChain(ctx, core.Sepolia)
	if err != nil {
		return empty, paymentError(err)
	}
	defer rt.close()
	var allowance *big.Int
	head, err := rt.reader.RunPass(ctx, func(ctx context.Context, p *read.ReadPass) error {
		balData := append([]byte{0x70, 0xa0, 0x82, 0x31}, append(make([]byte, 12), ws.Address[:]...)...)
		bal, e := p.CallContract(ctx, cctp.USDC, balData)
		if e != nil {
			return e
		}
		if new(big.Int).SetBytes(bal).Cmp(amount) < 0 {
			return NewError("insufficient_funds", "The wallet does not have enough Circle USDC.")
		}
		allowData := append([]byte{0xdd, 0x62, 0xed, 0x3e}, append(make([]byte, 12), ws.Address[:]...)...)
		allowData = append(allowData, append(make([]byte, 12), cctp.Messenger[:]...)...)
		raw, e := p.CallContract(ctx, cctp.USDC, allowData)
		if e != nil {
			return e
		}
		allowance = new(big.Int).SetBytes(raw)
		return nil
	})
	if err != nil {
		return empty, mapChainAPIError(err)
	}
	browser, err := a.resolveWalletBrowser(ctx)
	if err != nil {
		return empty, err
	}
	// A missing exact approval goes to the wallet with the burn as one atomic batch.
	batch := allowance.Cmp(amount) != 0
	client, simNote, err := a.tradeSimClient(ctx, rt, head)
	if err != nil {
		return empty, err
	}
	result, err := sim.SimulateCCTPBurn(ctx, client, head, ws.Address, burn, batch)
	if err != nil {
		return empty, simulationFailure(err, "The Circle burn could not be verified in simulation.")
	}
	minimum := new(big.Int).Sub(amount, maxFee)
	batchNote := ""
	if batch {
		batchNote = fmt.Sprintf("One atomic wallet batch: approve exactly %s USDC for Circle, then send it. ", formatBaseString(amount.String(), 6))
	}
	reviewed := a.clock()
	profile := rt.profile
	rt.close()
	yes, err := a.prompter.Confirm(ctx, ConfirmRequest{Title: "Review Circle USDC transfer", Message: fmt.Sprintf("Send %s USDC from Ethereum Sepolia to %s, to your same address, by Circle CCTP.", formatBaseString(amount.String(), 6), name), Detail: batchNote + fmt.Sprintf("Circle keeps up to %s USDC, so you receive at least %s USDC. This depends on Circle attestation and forwarding. %s at block %d. Maximum network fee %s ETH.", formatBaseString(maxFee.String(), 6), formatBaseString(minimum.String(), 6), simNote, head.Number, formatBaseString(result.Fees.MaxTotalFeeWei.String(), 18)), ConfirmLabel: "Open wallet", CancelLabel: "Cancel"})
	if err != nil || !yes {
		return empty, NewError("approval_declined", "CCTP transfer cancelled.")
	}
	if err := a.recheckWalletAction(ctx, reviewed, tradeReviewTTL, ws.Address, core.Sepolia, &profile, venueCCTP); err != nil {
		return empty, err
	}
	operation := ""
	burnSummary := walletbridge.CallSummary{Kind: "cctp_burn", Asset: "USDC", Token: cctp.USDC.Checksum(), Amount: amount.String(), Decimals: 6, Recipient: ws.Address.Checksum(), Destination: name, Domain: domain, MaxFee: maxFee.String(), Finality: cctp.FastFinality}
	beforeOpen := func(ctx context.Context, op walletbridge.Operation) error {
		operation = op.OperationID
		return a.store.BeginBridge(ctx, ws.Address.Checksum(), store.BridgeTransfer{Operation: operation, DestChain: dest, Amount: amount.String(), BalanceBefore: before.String(), Status: "awaiting_wallet", Calldata: hexutil.Encode(call.Data), Value: "0", Asset: "USDC", MinReceive: minimum.String()})
	}
	var op walletbridge.Operation
	if batch {
		approve, _ := cctp.BuildApprove(core.Sepolia, amount)
		op, err = a.actionBridge.StartSendBatch(ctx, browser, walletbridge.SendBatchRequest{From: ws.Address.Checksum(), ChainID: core.Sepolia, BeforeOpen: beforeOpen, Calls: []walletbridge.BatchCallSpec{
			{To: approve.To.Checksum(), Data: approve.Data, Summary: walletbridge.CallSummary{Kind: "cctp_approve", Asset: "USDC", Token: cctp.USDC.Checksum(), Spender: cctp.Messenger.Checksum(), Amount: amount.String(), Decimals: 6, Recipient: ws.Address.Checksum()}},
			{To: call.To.Checksum(), Data: call.Data, Summary: burnSummary},
		}})
	} else {
		op, err = a.actionBridge.StartSignTx(ctx, browser, walletbridge.SignTxRequest{From: ws.Address.Checksum(), To: call.To.Checksum(), ChainID: core.Sepolia, Data: call.Data, Summary: burnSummary, BeforeOpen: beforeOpen})
	}
	if err != nil {
		if operation != "" {
			_, _ = a.store.UpdateBridge(ctx, operation, "awaiting_wallet", "open_failed", "", 0)
		}
		return empty, NewError("wallet_open_failed", "The browser wallet could not be opened.")
	}
	return WalletOperationInfo{OperationID: op.OperationID, Kind: string(op.Kind), MatchingCode: op.MatchingCode, TargetChainID: uint64(op.TargetChainID), ExpiresAtMs: op.ExpiresAt.UnixMilli()}, nil
}
