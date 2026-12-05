package gmx_test

import (
	"accesslayer/internal/chain/decode"
	"accesslayer/internal/core"
	"accesslayer/internal/gmx"
	"bytes"
	"math/big"
	"testing"
)

func TestOrderRoundTripAndRefusals(t *testing.T) {
	owner := core.Address{19: 1}
	o := gmx.Order{Owner: owner, Market: gmx.ETHMarket, Kind: gmx.MarketIncrease, IsLong: true, CollateralWei: big.NewInt(5e15), SizeDeltaUSD: new(big.Int).SetUint64(20_000_000_000_000_000), TriggerPrice: new(big.Int), AcceptablePrice: big.NewInt(170000000), ExecutionFee: big.NewInt(5e14)}
	c, e := gmx.BuildOrder(o)
	if e != nil {
		t.Fatal(e)
	}
	d, key, e := decode.GMXCall(c.To, c.Data, c.Value, owner)
	if e != nil || key != nil || d.Kind != 2 || d.Market != gmx.ETHMarket || !d.IsLong {
		t.Fatalf("decode: %+v %v", d, e)
	}
	for _, mut := range []func([]byte){func(b []byte) { b[0] ^= 1 }, func(b []byte) {
		i := bytes.Index(b, owner[:])
		if i < 0 {
			t.Fatal("owner absent")
		}
		b[i+19] ^= 1
	}} {
		bad := append([]byte(nil), c.Data...)
		mut(bad)
		if _, _, e := decode.GMXCall(c.To, bad, c.Value, owner); e == nil {
			t.Fatal("tampered call accepted")
		}
	}
	if _, _, e := decode.GMXCall(c.To, c.Data, new(big.Int).Add(c.Value, big.NewInt(1)), owner); e == nil {
		t.Fatal("wrong value accepted")
	}
}
func TestCancelRoundTrip(t *testing.T) {
	owner := core.Address{19: 1}
	key := [32]byte{31: 1}
	c, _ := gmx.BuildCancel(key)
	_, got, e := decode.GMXCall(c.To, c.Data, c.Value, owner)
	if e != nil || got == nil || *got != key {
		t.Fatal(e)
	}
}
