package sim

import (
	"bytes"
	"context"
	"encoding/json"
	"math/big"
	"os"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/xchain"

	"github.com/ethereum/go-ethereum/common/hexutil"
)

// TestBridgeDepositsOnSepolia is the P5 live gate: eth_simulateV1 deposits of
// 0.001 ETH from the test wallet to Base Sepolia, OP Sepolia, and Arbitrum
// Sepolia, on live Sepolia. Nothing is sent. The Arbitrum ticket is decoded
// for the recipient and both refund addresses.
//
//	AL_TRADE_SEPOLIA_RPC=https://ethereum-sepolia-rpc.publicnode.com \
//	  go test -tags purego -run TestBridgeDepositsOnSepolia -v ./internal/chain/sim/
func TestBridgeDepositsOnSepolia(t *testing.T) {
	url := os.Getenv("AL_TRADE_SEPOLIA_RPC")
	if url == "" {
		t.Skip("set AL_TRADE_SEPOLIA_RPC")
	}
	rawOwner := os.Getenv("AL_BRIDGE_OWNER")
	if rawOwner == "" {
		rawOwner = "0x3884d7c9bA39C00CE28b5F8bD26102Cd057fB9E4"
	}
	owner, err := core.ParseAddress(rawOwner)
	if err != nil {
		t.Fatal(err)
	}
	amount := big.NewInt(1e15) // 0.001 ETH
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	readEP, _ := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{RawURL: url, Journal: nopTradeJournal{}}, egress.PurposeRPC)
	simEP, _ := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{RawURL: url, Journal: nopTradeJournal{}}, egress.PurposeSim)
	defer readEP.Close()
	defer simEP.Close()
	readClient, _ := rpc.New(readEP)
	simClient, _ := rpc.New(simEP)
	reader, err := read.NewReader(readClient, core.Sepolia, read.DefaultProfileOptions(core.Sepolia, false))
	if err != nil {
		t.Fatal(err)
	}
	head, err := reader.RunPass(ctx, func(context.Context, *read.ReadPass) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("block %d, owner %s, amount %s wei (0.001 ETH)", head.Number, owner.Checksum(), amount)

	for _, dest := range []uint64{xchain.BaseSepolia, xchain.OPSepolia} {
		d, _ := xchain.DestinationFor(dest)
		res, err := SimulateBridgeDeposit(ctx, simClient, head, owner, dest, amount)
		if err != nil {
			t.Fatalf("%s: %v", d.Name, err)
		}
		t.Logf("%s: depositETHTo accepted, both canonical events seen, gas %v, max fee %s wei",
			d.Name, res.GasUsed, res.Fees.MaxTotalFeeWei)
	}

	// Arbitrum: read the Inbox state on Sepolia, then build and simulate the
	// retryable ticket with the owner as recipient and both refund addresses.
	d, _ := xchain.DestinationFor(xchain.ArbitrumSepolia)
	var submission *big.Int
	var inboxPaused, inboxBridge string
	if _, err := reader.RunPass(ctx, func(ctx context.Context, p *read.ReadPass) error {
		paused, e := p.CallContract(ctx, d.Bridge, []byte{0x5c, 0x97, 0x5a, 0xbb})
		if e != nil {
			return e
		}
		bridge, e := p.CallContract(ctx, d.Bridge, []byte{0xe7, 0x8c, 0xea, 0x92})
		if e != nil {
			return e
		}
		feeData := append([]byte{0xa6, 0x6b, 0x32, 0x7d}, make([]byte, 32)...)
		feeData = append(feeData, p.Head.BaseFeeWei.BigInt().FillBytes(make([]byte, 32))...)
		fee, e := p.CallContract(ctx, d.Bridge, feeData)
		if e != nil || len(fee) != 32 {
			return e
		}
		submission = new(big.Int).Mul(new(big.Int).SetBytes(fee), big.NewInt(2))
		inboxPaused = hexutil.Encode(paused)
		inboxBridge = hexutil.Encode(bridge)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(mustHex(inboxPaused), make([]byte, 32)) {
		t.Fatalf("Arbitrum Inbox paused: %s", inboxPaused)
	}
	if !strings.HasSuffix(strings.ToLower(inboxBridge), strings.ToLower(strings.TrimPrefix(d.Portal.Checksum(), "0x"))) {
		t.Fatalf("Arbitrum Inbox bridge changed: %s", inboxBridge)
	}
	l2GasPrice := new(big.Int).SetUint64(100_000_000) // 0.1 gwei fallback, inside the 1 gwei cap
	if raw, err := destinationCall(ctx, "https://sepolia-rollup.arbitrum.io/rpc", "eth_gasPrice"); err == nil {
		var q string
		if json.Unmarshal(raw, &q) == nil {
			if n, ok := new(big.Int).SetString(strings.TrimPrefix(q, "0x"), 16); ok && n.Sign() > 0 {
				l2GasPrice = n
			}
		}
	}
	maxGas := new(big.Int).Mul(l2GasPrice, big.NewInt(3))
	ticket, err := xchain.BuildArbitrumDeposit(core.Sepolia, owner, amount, xchain.RetryableFees{
		MaxSubmissionCost: submission, MaxFeePerGas: maxGas, GasLimit: 100000,
	})
	if err != nil {
		t.Fatalf("Arbitrum ticket: %v", err)
	}
	if err := xchain.DecodeArbitrumDeposit(owner, amount, ticket); err != nil {
		t.Fatalf("Arbitrum ticket decode: %v", err)
	}
	w := func(i int) string {
		return strings.ToLower(strings.TrimPrefix(hexutil.Encode(ticket.Data[4+i*32:4+(i+1)*32]), "0x"))
	}
	ownerWord := strings.ToLower(strings.TrimPrefix(owner.Checksum(), "0x"))
	for i, name := range []string{"to", "l2CallValue", "maxSubmissionCost", "excessFeeRefund", "callValueRefund", "gasLimit", "maxFeePerGas", "dataOffset", "dataLength"} {
		t.Logf("Arbitrum word %d %s = %s", i, name, w(i))
	}
	if !strings.HasSuffix(w(0), ownerWord) || !strings.HasSuffix(w(3), ownerWord) || !strings.HasSuffix(w(4), ownerWord) {
		t.Fatalf("Arbitrum recipient or refunds are not the owner")
	}
	res, err := SimulateArbitrumDeposit(ctx, simClient, head, owner, amount, ticket)
	if err != nil {
		t.Fatalf("Arbitrum simulation: %v", err)
	}
	t.Logf("Arbitrum Sepolia: unsafeCreateRetryableTicket accepted, InboxMessageDelivered seen, value %s wei (0.001 ETH plus %s wei of fee buffer), gas %v, max fee %s wei",
		ticket.Value, new(big.Int).Sub(ticket.Value, amount), res.GasUsed, res.Fees.MaxTotalFeeWei)
}

func mustHex(s string) []byte {
	b, _ := hexutil.Decode(s)
	return b
}

// destinationCall reads one method from a read-only destination RPC.
func destinationCall(ctx context.Context, url, method string, args ...any) (json.RawMessage, error) {
	ep, err := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{RawURL: url, Journal: nopTradeJournal{}, DestinationLabel: "read only"}, egress.PurposeRPC)
	if err != nil {
		return nil, err
	}
	defer ep.Close()
	client, err := rpc.New(ep)
	if err != nil {
		return nil, err
	}
	return client.Call(ctx, method, args...)
}
