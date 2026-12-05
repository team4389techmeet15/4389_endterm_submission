package app

import (
	"bytes"
	"context"
	"encoding/json"
	"math/big"
	"strings"

	"accesslayer/internal/cctp"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/core"
	"accesslayer/internal/flash"
	"accesslayer/internal/store"
	"accesslayer/internal/xchain"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
)

type confirmedTx struct {
	tx      *types.Transaction
	receipt *types.Receipt
	// fromOwner says the owner's own key sent the transaction. A batch of a smart account
	// (ERC-4337) reaches the chain from a bundler, so a caller that accepts one checks the
	// owner's own events in the receipt instead.
	fromOwner bool
}

func (a *API) confirmedNetworkTx(ctx context.Context, rt *chainRuntime, hash string, head uint64, owner core.Address) (*confirmedTx, string, error) {
	raw, err := rt.rpc.Call(ctx, "eth_getTransactionReceipt", hash)
	if err != nil {
		return nil, "", err
	}
	var rc *types.Receipt
	if json.Unmarshal(raw, &rc) != nil || rc == nil {
		return nil, "", nil
	}
	if rc.BlockNumber == nil || !rc.BlockNumber.IsUint64() || head < rc.BlockNumber.Uint64() || head-rc.BlockNumber.Uint64() < 2 {
		return nil, "", nil
	}
	raw, err = rt.rpc.Call(ctx, "eth_getBlockByNumber", hexutil.EncodeBig(rc.BlockNumber), false)
	if err != nil {
		return nil, "", err
	}
	var h types.Header
	if json.Unmarshal(raw, &h) != nil || h.Hash() != rc.BlockHash {
		return nil, "receipt_mismatch", nil
	}
	raw, err = rt.rpc.Call(ctx, "eth_getTransactionByHash", hash)
	if err != nil {
		return nil, "", err
	}
	var tx types.Transaction
	if json.Unmarshal(raw, &tx) != nil {
		return nil, "transaction_mismatch", nil
	}
	sender, e := types.Sender(types.LatestSignerForChainID(tx.ChainId()), &tx)
	if e != nil || tx.ChainId().Cmp(big.NewInt(int64(rt.profile.ChainID))) != 0 || tx.Hash() != rc.TxHash {
		return nil, "transaction_mismatch", nil
	}
	if rc.Status != 1 {
		return nil, "reverted", nil
	}
	return &confirmedTx{&tx, rc, bytes.Equal(sender.Bytes(), owner[:])}, "", nil
}

func (a *API) reconcilePendingFlashBridge(ctx context.Context, owner core.Address) error {
	profile, err := a.flashProfile(ctx)
	if err != nil {
		return err
	}
	flashRows, err := a.store.FlashHistory(ctx, owner.Checksum(), profile.ChainID)
	if err != nil {
		return err
	}
	var bridgeRows []store.BridgeTransfer
	if profile.ChainID == core.Sepolia {
		bridgeRows, err = a.store.BridgeHistory(ctx, owner.Checksum())
	}
	if err != nil {
		return err
	}
	pending := false
	for _, r := range flashRows {
		pending = pending || r.Status == "submitted"
	}
	for _, r := range bridgeRows {
		pending = pending || r.Status == "submitted"
	}
	if !pending {
		return nil
	}
	rt, err := a.openFlash(ctx, profile.ChainID)
	if err != nil {
		return err
	}
	defer rt.close()
	head, err := rt.reader.RunPass(ctx, func(context.Context, *read.ReadPass) error { return nil })
	if err != nil {
		return err
	}
	for _, r := range flashRows {
		if r.Status != "submitted" {
			continue
		}
		status, realized, e := a.reconcileFlash(ctx, rt, owner, r, head.Number)
		if e != nil {
			continue
		}
		if status != "" && status != r.Status {
			_, _ = a.store.UpdateFlash(ctx, r.Operation, r.Status, status, r.Hash, realized)
		}
	}
	for _, r := range bridgeRows {
		if r.Status != "submitted" {
			continue
		}
		status, destHash, e := a.reconcileBridge(ctx, rt, owner, r, head.Number)
		if e != nil {
			continue
		}
		if destHash != "" {
			if e := a.store.SetBridgeDestHash(ctx, r.Operation, destHash); e != nil {
				continue
			}
		}
		if status != "" && status != r.Status {
			_, _ = a.store.UpdateBridge(ctx, r.Operation, r.Status, status, r.Hash, a.now().UnixMilli())
		}
	}
	return nil
}

func (a *API) reconcileFlash(ctx context.Context, rt *chainRuntime, owner core.Address, r store.FlashRun, head uint64) (string, string, error) {
	c, status, err := a.confirmedNetworkTx(ctx, rt, r.Hash, head, owner)
	if err != nil || status != "" || c == nil {
		return status, "", err
	}
	data, e := hexutil.Decode(r.Calldata)
	if !c.fromOwner || e != nil || c.tx.To() == nil || !bytes.Equal(c.tx.Data(), data) || c.tx.Value().Sign() != 0 {
		return "transaction_mismatch", "", nil
	}
	d, _ := flash.Sepolia(core.Sepolia)
	if r.Kind == "deploy" {
		if !bytes.Equal(c.tx.To().Bytes(), d.Create2Deployer[:]) {
			return "transaction_mismatch", "", nil
		}
		receiver, e := core.ParseAddress(r.Receiver)
		if e != nil {
			return "receipt_mismatch", "", nil
		}
		var code []byte
		_, e = rt.reader.RunPass(ctx, func(ctx context.Context, p *read.ReadPass) error {
			var x error
			code, x = p.Code(ctx, receiver)
			return x
		})
		if e != nil {
			return "", "", e
		}
		if !bytes.Equal(code, flash.ExpectedRuntime(owner)) {
			return "receipt_mismatch", "", nil
		}
		return "confirmed", "", nil
	}
	receiver, e := core.ParseAddress(r.Receiver)
	if e != nil || !bytes.Equal(c.tx.To().Bytes(), receiver[:]) {
		return "transaction_mismatch", "", nil
	}
	token := d.USDC
	if strings.EqualFold(r.Token, "WETH") {
		token = d.WETH9
	}
	minimum, _ := new(big.Int).SetString(r.MinProfit, 10)
	paid := new(big.Int)
	transfer := flashTransferTopic()
	for _, g := range c.receipt.Logs {
		if g == nil || g.Removed || g.Address.Bytes() == nil || len(g.Topics) != 3 || [32]byte(g.Topics[0]) != transfer || len(g.Data) != 32 {
			continue
		}
		var from, to core.Address
		copy(from[:], g.Topics[1][12:])
		copy(to[:], g.Topics[2][12:])
		if bytes.Equal(g.Address.Bytes(), token[:]) && from == receiver && to == owner {
			paid.Add(paid, new(big.Int).SetBytes(g.Data))
		}
		if bytes.Equal(g.Address.Bytes(), token[:]) && from == owner {
			return "receipt_mismatch", "", nil
		}
	}
	if minimum == nil || paid.Cmp(minimum) < 0 {
		return "receipt_mismatch", "", nil
	}
	return "confirmed", paid.String(), nil
}

// reconcileBridge checks a bridge transfer's Sepolia transaction. For a deposit to Base or OP
// Sepolia it also returns the hash of the L2 deposit transaction that the portal log creates.
func (a *API) reconcileBridge(ctx context.Context, rt *chainRuntime, owner core.Address, r store.BridgeTransfer, head uint64) (string, string, error) {
	c, status, err := a.confirmedNetworkTx(ctx, rt, r.Hash, head, owner)
	if err != nil || status != "" || c == nil {
		return status, "", err
	}
	data, e := hexutil.Decode(r.Calldata)
	value, ok := new(big.Int).SetString(r.Value, 10)
	d, exists := xchain.DestinationFor(r.DestChain)
	target := d.Bridge
	if r.Asset == "USDC" {
		target = cctp.Messenger
	}
	// A Circle burn sent with its approval as one atomic batch is not the plain burn call,
	// and a smart account's batch reaches the chain from a bundler. Its receipt must then
	// show the owner's exact USDC amount moving to Circle's TokenMessenger, checked below.
	direct := c.fromOwner && c.tx.To() != nil && bytes.Equal(c.tx.To().Bytes(), target[:]) && bytes.Equal(c.tx.Data(), data) && c.tx.Value().Cmp(value) == 0
	batched := !direct && r.Asset == "USDC" && c.tx.Value().Sign() == 0
	if e != nil || !ok || !exists || !direct && !batched {
		return "transaction_mismatch", "", nil
	}
	if r.Asset == "USDC" {
		amount, amountOK := new(big.Int).SetString(r.Amount, 10)
		minimum, minOK := new(big.Int).SetString(r.MinReceive, 10)
		_, domain, _, routeOK := cctpDestination(d.Name)
		if !amountOK || !minOK || !routeOK || minimum.Sign() <= 0 || minimum.Cmp(amount) >= 0 {
			return "transaction_mismatch", "", nil
		}
		burn := cctp.Burn{Amount: amount, DestinationDomain: domain, Owner: owner, MaxFee: new(big.Int).Sub(amount, minimum), Finality: cctp.FastFinality}
		expected, e := cctp.BuildBurn(core.Sepolia, burn)
		if e != nil || !bytes.Equal(expected.Data, data) {
			return "transaction_mismatch", "", nil
		}
		seen, burned := false, new(big.Int)
		transfer := common.HexToHash("0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef")
		for _, g := range c.receipt.Logs {
			if g == nil || g.Removed {
				continue
			}
			if bytes.Equal(g.Address.Bytes(), cctp.Messenger[:]) {
				seen = true
			}
			if batched && bytes.Equal(g.Address.Bytes(), cctp.USDC[:]) && len(g.Topics) == 3 && g.Topics[0] == transfer &&
				bytes.Equal(g.Topics[1][12:], owner[:]) && bytes.Equal(g.Topics[2][12:], cctp.Messenger[:]) && len(g.Data) == 32 {
				burned.Add(burned, new(big.Int).SetBytes(g.Data))
			}
		}
		if !seen || batched && burned.Cmp(amount) != 0 {
			return "receipt_mismatch", "", nil
		}
		return "sent", "", nil
	}
	bridgeEvent, portalEvent, destHash := false, false, ""
	for _, g := range c.receipt.Logs {
		if g == nil || g.Removed || len(g.Topics) == 0 {
			continue
		}
		t := [32]byte(g.Topics[0])
		if r.DestChain == xchain.ArbitrumSepolia {
			bridgeEvent = bridgeEvent || (bytes.Equal(g.Address.Bytes(), d.Bridge[:]) && t == xchain.TopicInboxMessageDelivered)
			portalEvent = bridgeEvent
			continue
		}
		bridgeEvent = bridgeEvent || (bytes.Equal(g.Address.Bytes(), d.Bridge[:]) && t == xchain.TopicETHDeposit)
		if bytes.Equal(g.Address.Bytes(), d.Portal[:]) && t == xchain.TopicTransactionDeposited {
			topics := make([][32]byte, len(g.Topics))
			for k, x := range g.Topics {
				topics[k] = x
			}
			h, err := xchain.DepositTxHash(g.BlockHash, uint64(g.Index), topics, g.Data)
			if err != nil || destHash != "" {
				// One canonical deposit makes exactly one portal deposit.
				return "receipt_mismatch", "", nil
			}
			portalEvent, destHash = true, hexutil.Encode(h[:])
		}
	}
	if !bridgeEvent || !portalEvent {
		return "receipt_mismatch", "", nil
	}
	return "sent", destHash, nil
}

func flashTransferTopic() [32]byte {
	return [32]byte{0xdd, 0xf2, 0x52, 0xad, 0x1b, 0xe2, 0xc8, 0x9b, 0x69, 0xc2, 0xb0, 0x68, 0xfc, 0x37, 0x8d, 0xaa, 0x95, 0x2b, 0xa7, 0xf1, 0x63, 0xc4, 0xa1, 0x16, 0x28, 0xf5, 0x5a, 0x4d, 0xf5, 0x23, 0xb3, 0xef}
}
