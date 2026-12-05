package app

import (
	"math/big"
	"strings"

	"accesslayer/internal/core"
	"accesslayer/internal/gmx"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
)

// GMX V2 position events (DA-99, contract watcher rule 4.3). The EventEmitter emits every
// position decrease, liquidations included, as EventLog1 with the event name hashed in
// topic 1 and the account in topic 2. Its EventLogData carries keyed items; this file reads
// the static ones. The layout was checked against PositionDecrease logs of the pinned
// EventEmitter on Arbitrum Sepolia on 2026-11-29 (testdata/gmx_position_decrease.json).

var (
	// gmxEventLog1 is topic 0 of EventLog1, read from those logs.
	gmxEventLog1 = gmxMustTopic("0x137a44067c8961cd7e1d876f4754a5a3a75989b4552f1843fc69c3b372def160")
	// gmxPositionDecreaseTopic is the event name's topic.
	gmxPositionDecreaseTopic = crypto.Keccak256Hash([]byte("PositionDecrease")).Hex()
)

// gmxLiquidationOrderType is Order.OrderType.Liquidation in GMX V2 (Order.sol: MarketSwap,
// LimitSwap, MarketIncrease, LimitIncrease, MarketDecrease, LimitDecrease,
// StopLossDecrease, Liquidation).
const gmxLiquidationOrderType = 7

func gmxMustTopic(s string) string {
	if len(s) != 66 {
		panic("bad topic " + s)
	}
	return strings.ToLower(s)
}

// EventLogData sections, in the order of the GMX struct.
const (
	gmxAddressItems = 0
	gmxUintItems    = 1
	gmxBoolItems    = 3
)

// gmxEventWord reads the value word of a keyed static item (address, uint or bool) in one
// section of an EventLog data payload. Every offset is bounds-checked; a malformed payload
// gives nil.
func gmxEventWord(raw string, section int, key string) []byte {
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
	text := func(at int) string {
		n, ok := word(at)
		if !ok || at+32 > len(b)-n {
			return ""
		}
		return string(b[at+32 : at+32+n])
	}
	event, ok := offset(0, 64)
	if !ok {
		return nil
	}
	items, ok := offset(event, event+section*32)
	if !ok {
		return nil
	}
	array, ok := offset(items, items)
	if !ok {
		return nil
	}
	count, ok := word(array)
	if !ok || count > 256 {
		return nil
	}
	for i := 0; i < count; i++ {
		item, ok := offset(array+32, array+32+i*32)
		if !ok || item > len(b)-64 {
			return nil
		}
		k, ok := offset(item, item)
		if !ok {
			return nil
		}
		if text(k) == key {
			return b[item+32 : item+64]
		}
	}
	return nil
}

// gmxPositionDecrease is the part of one PositionDecrease event the watcher uses.
type gmxPositionDecrease struct {
	Market          core.Address
	CollateralToken core.Address
	Long            bool
	OrderType       uint64
	SizeAfterUSD    *big.Int // 30 decimals; zero when the decrease closed the position
	Block           uint64
	TxHash          string
}

// Liquidation reports whether GMX executed this decrease as a liquidation order.
func (d gmxPositionDecrease) Liquidation() bool { return d.OrderType == gmxLiquidationOrderType }

// decodeGMXPositionDecrease decodes a PositionDecrease log of the pinned EventEmitter for
// account. ok is false for any other log or a payload that does not decode.
func decodeGMXPositionDecrease(l gmxEventLog, account core.Address, block uint64, txHash string) (gmxPositionDecrease, bool) {
	if l.Removed || !strings.EqualFold(l.Address, gmx.EventEmitter.LowerHex()) || len(l.Topics) != 3 ||
		!strings.EqualFold(l.Topics[0], gmxEventLog1) || !strings.EqualFold(l.Topics[1], gmxPositionDecreaseTopic) ||
		!strings.EqualFold(l.Topics[2], "0x"+strings.Repeat("0", 24)+strings.TrimPrefix(account.LowerHex(), "0x")) ||
		gmxLogEventName(l.Data) != "PositionDecrease" {
		return gmxPositionDecrease{}, false
	}
	addr := func(key string) (core.Address, bool) {
		w := gmxEventWord(l.Data, gmxAddressItems, key)
		if len(w) != 32 || new(big.Int).SetBytes(w[:12]).Sign() != 0 {
			return core.Address{}, false
		}
		var a core.Address
		copy(a[:], w[12:])
		return a, true
	}
	uint := func(key string) (*big.Int, bool) {
		w := gmxEventWord(l.Data, gmxUintItems, key)
		if len(w) != 32 {
			return nil, false
		}
		return new(big.Int).SetBytes(w), true
	}
	acct, ok1 := addr("account")
	market, ok2 := addr("market")
	collateral, ok3 := addr("collateralToken")
	orderType, ok4 := uint("orderType")
	size, ok5 := uint("sizeInUsd")
	long := gmxEventWord(l.Data, gmxBoolItems, "isLong")
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || len(long) != 32 || acct != account || !orderType.IsUint64() || new(big.Int).SetBytes(long).BitLen() > 1 {
		return gmxPositionDecrease{}, false
	}
	return gmxPositionDecrease{Market: market, CollateralToken: collateral, Long: long[31] == 1, OrderType: orderType.Uint64(),
		SizeAfterUSD: size, Block: block, TxHash: txHash}, true
}
