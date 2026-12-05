package build_test

import (
	"bytes"
	"errors"
	"testing"

	"golang.org/x/crypto/sha3"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/decode"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
)

func lighterSetup(t *testing.T) (registry.Protocols, registry.Registry, core.Address) {
	t.Helper()
	protocols, err := registry.LoadProtocols(core.Sepolia)
	if err != nil {
		t.Fatal(err)
	}
	tokens, err := registry.Load(core.Sepolia)
	if err != nil {
		t.Fatal(err)
	}
	if protocols.Lighter == nil {
		t.Fatal("the Sepolia list pins no Lighter messaging contract")
	}
	owner, err := registry.ParseChecksumAddress(defiOwner)
	if err != nil {
		t.Fatal(err)
	}
	return protocols, tokens, owner
}

// TestLighterCallsRoundTrip builds each Lighter call, checks its selector against the
// signature, and decodes it back through the Sepolia registry with every DA-96 check.
func TestLighterCallsRoundTrip(t *testing.T) {
	protocols, tokens, owner := lighterSetup(t)
	messaging := protocols.Lighter.Messaging
	order, err := build.LighterCreateOrder(core.Sepolia, owner, messaging, build.LighterOrder{
		Account: 281474976710654, Market: 4095, BaseAmount: 100, Price: 165000, Sell: true, OrderType: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	cancel, err := build.LighterCancelAll(core.Sepolia, owner, messaging, 7)
	if err != nil {
		t.Fatal(err)
	}
	withdraw, err := build.LighterWithdraw(core.Sepolia, owner, messaging, 7, 3, 2_500_000)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		sig  string
		p    chain.Payload
		want decode.DefiCall
	}{
		{"createOrder(uint48,uint64,uint48,uint32,uint8,uint8)", order, decode.DefiCall{Kind: decode.KindLighterCreateOrder, Target: messaging,
			Lighter: decode.LighterCall{AccountIndex: 281474976710654, MarketIndex: 4095, BaseAmount: 100, Price: 165000, IsAsk: 1, OrderType: 1}}},
		{"cancelAllOrders(uint48)", cancel, decode.DefiCall{Kind: decode.KindLighterCancelAll, Target: messaging,
			Lighter: decode.LighterCall{AccountIndex: 7}}},
		{"withdraw(uint48,uint16,uint8,uint64)", withdraw, decode.DefiCall{Kind: decode.KindLighterWithdraw, Target: messaging,
			Lighter: decode.LighterCall{AccountIndex: 7, AssetIndex: 3, BaseAmount: 2_500_000}}},
	} {
		h := sha3.NewLegacyKeccak256()
		h.Write([]byte(tc.sig))
		if !bytes.Equal(h.Sum(nil)[:4], tc.p.Data[:4]) {
			t.Errorf("%s: selector %x", tc.sig, tc.p.Data[:4])
		}
		got, err := decode.VerifyCall(tc.p, owner, protocols, tokens)
		if err != nil {
			t.Fatalf("%s: VerifyCall: %v", tc.sig, err)
		}
		if got != tc.want {
			t.Errorf("%s: decoded %+v, want %+v", tc.sig, got, tc.want)
		}
	}
}

func TestLighterBuildersRefuseOutOfRange(t *testing.T) {
	protocols, _, owner := lighterSetup(t)
	messaging := protocols.Lighter.Messaging
	for name, o := range map[string]build.LighterOrder{
		"zero size":      {Market: 1, Price: 1},
		"size over 48":   {Market: 1, BaseAmount: 1 << 48, Price: 1},
		"zero price":     {Market: 1, BaseAmount: 1},
		"price over 32":  {Market: 1, BaseAmount: 1, Price: 1 << 32},
		"account over":   {Account: 1 << 48, Market: 1, BaseAmount: 1, Price: 1},
		"unknown type 2": {Market: 1, BaseAmount: 1, Price: 1, OrderType: 2},
	} {
		if _, err := build.LighterCreateOrder(core.Sepolia, owner, messaging, o); !errors.Is(err, build.ErrInvalidCall) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if _, err := build.LighterWithdraw(core.Sepolia, owner, messaging, 1, 3, 0); !errors.Is(err, build.ErrInvalidCall) {
		t.Errorf("zero withdraw: err = %v", err)
	}
	if _, err := build.LighterWithdraw(core.Sepolia, owner, messaging, 1, 1<<16, 1); !errors.Is(err, build.ErrInvalidCall) {
		t.Errorf("asset over 16 bits: err = %v", err)
	}
	if _, err := build.LighterCancelAll(core.Sepolia, owner, messaging, 1<<48); !errors.Is(err, build.ErrInvalidCall) {
		t.Errorf("account over 48 bits: err = %v", err)
	}
}

// TestLighterDecodeRefusesWideOrForeignCalls sets one byte above each narrow width, an
// unknown side or order type, and another target, and expects each to be refused.
func TestLighterDecodeRefusesWideOrForeignCalls(t *testing.T) {
	protocols, tokens, owner := lighterSetup(t)
	p, err := build.LighterCreateOrder(core.Sepolia, owner, protocols.Lighter.Messaging, build.LighterOrder{Market: 1, BaseAmount: 1, Price: 1})
	if err != nil {
		t.Fatal(err)
	}
	// Words 0 and 2 are uint48, 3 is uint32, 4 and 5 are uint8: the byte just above each width.
	for word, at := range map[int]int{0: 25, 2: 25, 3: 27, 4: 30, 5: 30} {
		bad := p
		bad.Data = bytes.Clone(p.Data)
		bad.Data[4+word*32+at] = 1
		if _, err := decode.VerifyCall(bad, owner, protocols, tokens); err == nil {
			t.Errorf("word %d byte %d: decoded a wide value", word, at)
		}
	}
	for _, word := range []int{4, 5} {
		bad := p
		bad.Data = bytes.Clone(p.Data)
		bad.Data[4+word*32+31] = 2
		if _, err := decode.VerifyCall(bad, owner, protocols, tokens); err == nil {
			t.Errorf("word %d = 2 decoded", word)
		}
	}
	other := p
	other.To = protocols.WETH
	if _, err := decode.VerifyCall(other, owner, protocols, tokens); err == nil {
		t.Error("createOrder to a contract other than the pinned messaging decoded")
	}
	valued := p
	valued.Value = core.WeiFromUint64(1)
	if _, err := decode.VerifyCall(valued, owner, protocols, tokens); err == nil {
		t.Error("createOrder with value decoded")
	}
}
