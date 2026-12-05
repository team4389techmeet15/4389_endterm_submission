package app

import (
	"bytes"
	"math/big"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
)

// gmxEventBytes reads a keyed bytes value from GMX's EventLogData.bytesItems.items.
// Every offset is relative to its containing ABI tuple or array.
func gmxEventBytes(raw, key string) []byte {
	b, err := hexutil.Decode(raw)
	if err != nil || len(b) > 1<<20 {
		return nil
	}
	word := func(at int) (int, bool) {
		if at < 0 || at > len(b)-32 {
			return 0, false
		}
		n := new(big.Int).SetBytes(b[at : at+32])
		if !n.IsUint64() || n.Uint64() > uint64(len(b)) {
			return 0, false
		}
		return int(n.Uint64()), true
	}
	offset := func(base, at int) (int, bool) {
		n, ok := word(at)
		if !ok || n%32 != 0 || base > len(b)-n {
			return 0, false
		}
		return base + n, true
	}
	value := func(at int) []byte {
		n, ok := word(at)
		if !ok || at+32 > len(b)-n {
			return nil
		}
		return b[at+32 : at+32+n]
	}
	event, ok := offset(0, 64)
	if !ok {
		return nil
	}
	items, ok := offset(event, event+5*32)
	if !ok {
		return nil
	}
	array, ok := offset(items, items)
	if !ok {
		return nil
	}
	count, ok := word(array)
	if !ok || count > 128 {
		return nil
	}
	for i := 0; i < count; i++ {
		item, ok := offset(array+32, array+32+i*32)
		if !ok {
			return nil
		}
		k, ok := offset(item, item)
		if !ok {
			return nil
		}
		v, ok := offset(item, item+32)
		if !ok {
			return nil
		}
		if string(value(k)) == key {
			return value(v)
		}
	}
	return nil
}

func gmxCancellationReason(logs []gmxEventLog, orderKey string) string {
	for _, log := range logs {
		if gmxOrderEventStatus([]gmxEventLog{log}, orderKey) != "cancelled" {
			continue
		}
		reason := gmxEventBytes(log.Data, "reasonBytes")
		if len(reason) != 68 {
			continue
		}
		if bytes.Equal(reason[:4], crypto.Keccak256([]byte("OrderNotFulfillableAtAcceptablePrice(uint256,uint256)"))[:4]) {
			return "GMX execution was outside the reviewed price limit. Request a fresh quote before retrying."
		}
		if bytes.Equal(reason[:4], crypto.Keccak256([]byte("InvalidCollateralTokenForMarket(address,address)"))[:4]) {
			return "GMX rejected the collateral token for this market."
		}
		return "GMX cancelled the order during execution. The cancellation contains an unrecognized protocol error."
	}
	return ""
}
