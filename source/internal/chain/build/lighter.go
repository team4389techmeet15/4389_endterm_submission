package build

import (
	"accesslayer/internal/chain"
	"accesslayer/internal/core"
)

// Lighter's testnet L1CoreMessaging entry points (DA-96). lighter_test.go recomputes each
// selector from the signature in its comment, and decode checks the same bytes.
var (
	selectorLighterCreateOrder = [4]byte{0x38, 0x73, 0xd0, 0x62} // createOrder(uint48,uint64,uint48,uint32,uint8,uint8)
	selectorLighterCancelAll   = [4]byte{0xa4, 0xb6, 0xf7, 0x56} // cancelAllOrders(uint48)
	selectorLighterWithdraw    = [4]byte{0xd2, 0x01, 0x91, 0xbd} // withdraw(uint48,uint16,uint8,uint64)
)

const (
	maxUint48 = 1<<48 - 1
	maxUint32 = 1<<32 - 1
	maxUint16 = 1<<16 - 1
)

// LighterOrder is one Lighter order in the market's integer units. OrderType is 0 for a
// limit order and 1 for a market order.
type LighterOrder struct {
	Account, Market, BaseAmount, Price uint64
	Sell                               bool
	OrderType                          uint8
}

// LighterCreateOrder builds messaging.createOrder(account, market, baseAmount, price,
// isAsk, orderType). Size and price must be above zero and fit their widths.
func LighterCreateOrder(chainID core.ChainID, from, messaging core.Address, o LighterOrder) (chain.Payload, error) {
	if o.Account > maxUint48 || o.BaseAmount == 0 || o.BaseAmount > maxUint48 || o.Price == 0 || o.Price > maxUint32 || o.OrderType > 1 {
		return chain.Payload{}, ErrInvalidCall
	}
	var isAsk uint64
	if o.Sell {
		isAsk = 1
	}
	return defiCall(chainID, from, messaging, selectorLighterCreateOrder,
		abiUint64Word(o.Account), abiUint64Word(o.Market), abiUint64Word(o.BaseAmount),
		abiUint64Word(o.Price), abiUint64Word(isAsk), abiUint64Word(uint64(o.OrderType)))
}

// LighterCancelAll builds messaging.cancelAllOrders(account).
func LighterCancelAll(chainID core.ChainID, from, messaging core.Address, account uint64) (chain.Payload, error) {
	if account > maxUint48 {
		return chain.Payload{}, ErrInvalidCall
	}
	return defiCall(chainID, from, messaging, selectorLighterCancelAll, abiUint64Word(account))
}

// LighterWithdraw builds messaging.withdraw(account, asset, 0, amount): a withdrawal from
// the perps account, which Lighter pays to the account owner's own L1 address.
func LighterWithdraw(chainID core.ChainID, from, messaging core.Address, account, asset, amount uint64) (chain.Payload, error) {
	if account > maxUint48 || asset == 0 || asset > maxUint16 || amount == 0 {
		return chain.Payload{}, ErrInvalidCall
	}
	return defiCall(chainID, from, messaging, selectorLighterWithdraw,
		abiUint64Word(account), abiUint64Word(asset), abiUint64Word(0), abiUint64Word(amount))
}
