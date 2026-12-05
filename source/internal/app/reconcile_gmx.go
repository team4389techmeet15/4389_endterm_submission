package app

import (
	"accesslayer/internal/core"
	"accesslayer/internal/gmx"
	"bytes"
	"context"
	"encoding/json"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"math/big"
	"strings"
)

var gmxEventLog2 = [32]byte{0x46, 0x8a, 0x25, 0xa7, 0xba, 0x62, 0x4c, 0xee, 0xa6, 0xe5, 0x40, 0xad, 0x6f, 0x49, 0x17, 0x1b, 0x52, 0x49, 0x5b, 0x64, 0x84, 0x17, 0xae, 0x91, 0xbc, 0xa2, 0x16, 0x76, 0xd8, 0xa2, 0x4d, 0xc5}

func (a *API) reconcileGMX(ctx context.Context, owner core.Address) error {
	rows, e := a.store.GMXHistory(ctx, owner.Checksum())
	if e != nil {
		return e
	}
	pending := false
	for _, row := range rows {
		if row.Status == "submitted" || row.Status == "created" || row.Status == "frozen" || (row.Status == "cancelled" && row.ErrorCode == "" && row.ScanFromBlock > 0) {
			pending = true
			break
		}
	}
	if !pending {
		return nil
	}
	raw, e := a.destinationCall(ctx, 421614, "eth_blockNumber")
	if e != nil {
		return e
	}
	var hs string
	json.Unmarshal(raw, &hs)
	head, _ := new(big.Int).SetString(strings.TrimPrefix(hs, "0x"), 16)
	for _, r := range rows {
		if r.Status == "submitted" {
			var rc struct {
				Status, BlockNumber, BlockHash, TransactionHash string
				Logs                                            []struct {
					Address string
					Topics  []string
					Removed bool
				}
			}
			raw, e = a.destinationCall(ctx, 421614, "eth_getTransactionReceipt", r.Hash)
			if e != nil || json.Unmarshal(raw, &rc) != nil || rc.BlockNumber == "" || !strings.EqualFold(rc.TransactionHash, r.Hash) {
				continue
			}
			bn, _ := new(big.Int).SetString(strings.TrimPrefix(rc.BlockNumber, "0x"), 16)
			if head == nil || bn == nil || new(big.Int).Sub(head, bn).Cmp(big.NewInt(2)) < 0 {
				continue
			}
			// The block header and the transaction are hashed here, and the sender comes from the
			// signature under Arbitrum Sepolia's chain ID, instead of trusting the RPC's hash and from fields.
			var header types.Header
			raw, e = a.destinationCall(ctx, 421614, "eth_getBlockByNumber", rc.BlockNumber, false)
			if e != nil || json.Unmarshal(raw, &header) != nil || header.Number == nil || header.Number.Cmp(bn) != 0 || !strings.EqualFold(header.Hash().Hex(), rc.BlockHash) {
				continue
			}
			var tx types.Transaction
			var where struct{ BlockHash string }
			raw, e = a.destinationCall(ctx, 421614, "eth_getTransactionByHash", r.Hash)
			if e != nil || json.Unmarshal(raw, &tx) != nil || json.Unmarshal(raw, &where) != nil || !strings.EqualFold(tx.Hash().Hex(), r.Hash) || !strings.EqualFold(where.BlockHash, rc.BlockHash) {
				continue
			}
			if !sentAsReviewed(&tx, gmx.ChainID, owner, gmx.ExchangeRouter, r.Calldata) {
				_, _ = a.store.UpdateGMX(ctx, r.Operation, r.Status, "transaction_mismatch", r.Hash, "")
				continue
			}
			want, _ := new(big.Int).SetString(r.Value, 10)
			if want == nil || tx.Value().Cmp(want) != 0 {
				_, _ = a.store.UpdateGMX(ctx, r.Operation, r.Status, "transaction_mismatch", r.Hash, "")
				continue
			}
			if rc.Status == "0x0" {
				_, _ = a.store.UpdateGMX(ctx, r.Operation, r.Status, "reverted", r.Hash, "")
				continue
			}
			if rc.Status != "0x1" {
				continue
			}
			eventName, nextStatus := "OrderCreated", "created"
			if r.Kind == "cancel" {
				eventName, nextStatus = "OrderCancelled", "cancelled"
			}
			created := crypto.Keccak256Hash([]byte(eventName))
			key := ""
			for _, l := range rc.Logs {
				if l.Removed || !strings.EqualFold(l.Address, gmx.EventEmitter.LowerHex()) || len(l.Topics) != 4 {
					continue
				}
				t0, _ := hexutil.Decode(l.Topics[0])
				t1, _ := hexutil.Decode(l.Topics[1])
				if bytes.Equal(t0, gmxEventLog2[:]) && bytes.Equal(t1, created[:]) && strings.EqualFold(l.Topics[3], "0x"+strings.Repeat("0", 24)+strings.TrimPrefix(owner.LowerHex(), "0x")) {
					if data, err := hexutil.Decode(l.Topics[2]); err == nil && len(data) == 32 {
						key = l.Topics[2]
					}
				}
			}
			if key == "" {
				_, _ = a.store.UpdateGMX(ctx, r.Operation, r.Status, "transaction_mismatch", r.Hash, "")
			} else if r.Kind == "cancel" && !strings.EqualFold(key, r.OrderKey) {
				_, _ = a.store.UpdateGMX(ctx, r.Operation, r.Status, "transaction_mismatch", r.Hash, r.OrderKey)
			} else {
				_, _ = a.store.UpdateGMX(ctx, r.Operation, r.Status, nextStatus, r.Hash, key)
			}
		} else if (r.Status == "created" || r.Status == "frozen" || (r.Status == "cancelled" && r.ErrorCode == "" && r.ScanFromBlock > 0)) && r.OrderKey != "" {
			from := r.ScanFromBlock
			if r.Status == "cancelled" {
				// The terminal event was found in the most recent scanned batch.
				// Recover its explanation for orders recorded before reason decoding existed.
				from = 0
			}
			if from == 0 {
				raw, err := a.destinationCall(ctx, 421614, "eth_getTransactionReceipt", r.Hash)
				var created struct{ BlockNumber string }
				if err != nil || json.Unmarshal(raw, &created) != nil {
					continue
				}
				from, err = hexutil.DecodeUint64(created.BlockNumber)
				if err != nil {
					continue
				}
			}
			if r.Status == "cancelled" && r.ScanFromBlock > 1000 {
				from = max(from, r.ScanFromBlock-1000)
			}
			if head == nil || !head.IsUint64() || head.Uint64() < 2 || from > head.Uint64()-2 {
				continue
			}
			// Public RPCs limit eth_getLogs ranges. Resume at the first block
			// after the last successful query even after the app restarts.
			const keeperLogBatch = 1_000
			to := min(head.Uint64()-2, from+keeperLogBatch-1)
			if r.Status == "cancelled" {
				to = min(to, r.ScanFromBlock-1)
			}
			filter := map[string]any{
				"address":   gmx.EventEmitter.LowerHex(),
				"fromBlock": hexutil.EncodeUint64(from),
				"toBlock":   hexutil.EncodeUint64(to),
				"topics": []any{
					hexutil.Encode(gmxEventLog2[:]),
					[]any{
						crypto.Keccak256Hash([]byte("OrderExecuted")).Hex(),
						crypto.Keccak256Hash([]byte("OrderCancelled")).Hex(),
						crypto.Keccak256Hash([]byte("OrderFrozen")).Hex(),
					},
					r.OrderKey,
				},
			}
			raw, e := a.destinationCall(ctx, 421614, "eth_getLogs", filter)
			if e != nil {
				continue
			}
			var logs []gmxEventLog
			if json.Unmarshal(raw, &logs) != nil {
				continue
			}
			status := gmxOrderEventStatus(logs, r.OrderKey)
			if status == "" {
				status = r.Status
			}
			if status == "cancelled" {
				r.ErrorCode = "gmx_keeper_cancelled"
				r.ErrorMessage = gmxCancellationReason(logs, r.OrderKey)
				if r.ErrorMessage == "" {
					r.ErrorMessage = "GMX cancelled this order. A decoded cancellation reason is unavailable."
				}
			}
			_ = a.store.RecordGMXKeeperScan(ctx, r, status, to+1)
		}
	}
	return nil
}

// gmxEventLog is one EventEmitter log. GMX does not put the event name in
// topics[0]; topics[0] is the generic EventLog1/EventLog2 signature and the
// name is ABI-encoded as a string inside data. topics[1] is keccak(name) and,
// for these order events, topics[2] is the order key.
type gmxEventLog struct {
	Address string   `json:"address"`
	Topics  []string `json:"topics"`
	Data    string   `json:"data"`
	Removed bool     `json:"removed"`
}

// gmxOrderEventStatus returns executed, cancelled, or frozen when logs carry
// one of those events for orderKey, and "" when the order is still pending.
func gmxOrderEventStatus(logs []gmxEventLog, orderKey string) string {
	want := strings.ToLower(strings.TrimPrefix(orderKey, "0x"))
	status := ""
	for _, l := range logs {
		if l.Removed || !strings.EqualFold(l.Address, gmx.EventEmitter.LowerHex()) || len(l.Topics) != 4 || !strings.EqualFold(l.Topics[0], hexutil.Encode(gmxEventLog2[:])) {
			continue
		}
		key := strings.ToLower(strings.TrimPrefix(l.Topics[2], "0x"))
		if key != want {
			continue
		}
		name := gmxLogEventName(l.Data)
		if !strings.EqualFold(l.Topics[1], crypto.Keccak256Hash([]byte(name)).Hex()) {
			continue
		}
		switch name {
		case "OrderExecuted":
			return "executed"
		case "OrderCancelled":
			return "cancelled"
		case "OrderFrozen":
			status = "frozen"
		}
	}
	return status
}

// gmxLogEventName decodes the event name string from an EventEmitter log.
// Data layout: emitter address, offset of the name, offset of the event data,
// then the name as an ABI string. Offsets are absolute from the start of data.
func gmxLogEventName(raw string) string {
	b, err := hexutil.Decode(raw)
	if err != nil || len(b) < 96 {
		return ""
	}
	offset := new(big.Int).SetBytes(b[32:64])
	nameOff := offset.Int64()
	if !offset.IsInt64() || nameOff < 96 || nameOff > int64(len(b))-32 {
		return ""
	}
	size := new(big.Int).SetBytes(b[nameOff : nameOff+32])
	l := size.Int64()
	if !size.IsInt64() || l <= 0 || l > int64(len(b))-nameOff-32 {
		return ""
	}
	return string(b[nameOff+32 : nameOff+32+l])
}
