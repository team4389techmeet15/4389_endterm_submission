package venue

import (
	"context"
	"encoding/hex"
	"errors"
	"math/big"
	"testing"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
)

// Reference calldata produced with Foundry cast 1.5.1 on 2026-11-26.
const (
	goldenETHIn   = "5ae401dc000000000000000000000000000000000000000000000000000000006955b900000000000000000000000000000000000000000000000000000000000000004000000000000000000000000000000000000000000000000000000000000000020000000000000000000000000000000000000000000000000000000000000040000000000000000000000000000000000000000000000000000000000000016000000000000000000000000000000000000000000000000000000000000000e404e45aaf000000000000000000000000fff9976782d46cc05630d1f6ebab18b2324d6b140000000000000000000000001c7d4b196cb0c7b01d743fbc6116a902379c723800000000000000000000000000000000000000000000000000000000000001f400000000000000000000000090f79bf6eb2c4f870365e785982e1f101e93b906000000000000000000000000000000000000000000000000002386f26fc10000000000000000000000000000000000000000000000000000000000001a862940000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000412210e8a00000000000000000000000000000000000000000000000000000000"
	goldenETHOut  = "5ae401dc000000000000000000000000000000000000000000000000000000006955b900000000000000000000000000000000000000000000000000000000000000004000000000000000000000000000000000000000000000000000000000000000020000000000000000000000000000000000000000000000000000000000000040000000000000000000000000000000000000000000000000000000000000016000000000000000000000000000000000000000000000000000000000000000e404e45aaf0000000000000000000000001c7d4b196cb0c7b01d743fbc6116a902379c7238000000000000000000000000fff9976782d46cc05630d1f6ebab18b2324d6b140000000000000000000000000000000000000000000000000000000000000bb800000000000000000000000000000000000000000000000000000000000000020000000000000000000000000000000000000000000000000000000005f5e1000000000000000000000000000000000000000000000000000007cd1f6a87be40000000000000000000000000000000000000126913a23d15be7dd9292c174e2e00000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000004449404b7c0000000000000000000000000000000000000000000000000007cd1f6a87be4000000000000000000000000090f79bf6eb2c4f870365e785982e1f101e93b90600000000000000000000000000000000000000000000000000000000"
	goldenApprove = "095ea7b30000000000000000000000003bfa4769fb09eefc5a80d6e87c3b9c650f7ae48e0000000000000000000000000000000000000000000000000000000005f5e100"
	goldenQuote   = "c6a5026a000000000000000000000000fff9976782d46cc05630d1f6ebab18b2324d6b140000000000000000000000001c7d4b196cb0c7b01d743fbc6116a902379c7238000000000000000000000000000000000000000000000000002386f26fc1000000000000000000000000000000000000000000000000000000000000000001f40000000000000000000000000000000000000000000000000000000000000000"
	goldenObserve = "883bdbfd0000000000000000000000000000000000000000000000000000000000000020000000000000000000000000000000000000000000000000000000000000000200000000000000000000000000000000000000000000000000000000000007080000000000000000000000000000000000000000000000000000000000000000"
)

const deadline = 1767225600

var user = mustAddr("0x90F79bf6EB2c4f870365E785982E1f101E93b906")

func mustAddr(s string) core.Address {
	a, err := core.ParseAddress(s)
	if err != nil {
		panic(err)
	}
	return a
}

func bi(s string) *big.Int {
	v, ok := new(big.Int).SetString(s, 10)
	if !ok {
		panic(s)
	}
	return v
}

func sepolia(t *testing.T) (registry.V3TradeVenue, core.Address) {
	t.Helper()
	reg, err := registry.Load(core.Sepolia)
	if err != nil {
		t.Fatal(err)
	}
	v, ok := reg.V3TradeVenue()
	if !ok {
		t.Fatal("no venue")
	}
	usdc, _ := reg.BySymbol("USDC")
	return v, usdc.Address
}

func pool(t *testing.T, v registry.V3TradeVenue, fee uint32) registry.V3Pool {
	t.Helper()
	for _, p := range v.Pools {
		if p.Fee == fee {
			return p
		}
	}
	t.Fatalf("no pool with fee %d", fee)
	return registry.V3Pool{}
}

func ethInFill(t *testing.T) (registry.V3TradeVenue, Fill) {
	v, usdc := sepolia(t)
	return v, Fill{
		Shape: ShapeETHIn, Pool: pool(t, v, 500), TokenIn: v.WETH9, TokenOut: usdc,
		AmountIn: bi("10000000000000000"), MinOut: bi("445000000"), SqrtLimit: new(big.Int),
		Recipient: user, Deadline: deadline,
	}
}

func ethOutFill(t *testing.T) (registry.V3TradeVenue, Fill) {
	v, usdc := sepolia(t)
	return v, Fill{
		Shape: ShapeETHOut, Pool: pool(t, v, 3000), TokenIn: usdc, TokenOut: v.WETH9,
		AmountIn: bi("100000000"), MinOut: bi("2195859651935808"),
		SqrtLimit: bi("373408406279362669651211121544750"), Recipient: user, Deadline: deadline,
	}
}

func TestBuildFillMatchesCast(t *testing.T) {
	v, f := ethInFill(t)
	approve, call, err := BuildFill(v, f)
	if err != nil {
		t.Fatal(err)
	}
	if approve != nil {
		t.Error("ETH in must not approve")
	}
	if call.To != v.Router || call.Value.Cmp(f.AmountIn) != 0 {
		t.Errorf("ETH in call = to %s value %s", call.To.Checksum(), call.Value)
	}
	if got := hex.EncodeToString(call.Data); got != goldenETHIn {
		t.Errorf("ETH in calldata differs from cast:\n got %s\nwant %s", got, goldenETHIn)
	}

	v, f = ethOutFill(t)
	approve, call, err = BuildFill(v, f)
	if err != nil {
		t.Fatal(err)
	}
	if call.Value.Sign() != 0 {
		t.Error("ETH out must send no ETH")
	}
	if got := hex.EncodeToString(call.Data); got != goldenETHOut {
		t.Errorf("ETH out calldata differs from cast:\n got %s\nwant %s", got, goldenETHOut)
	}
	if approve == nil || approve.To != f.TokenIn || hex.EncodeToString(approve.Data) != goldenApprove {
		t.Errorf("approval = %+v", approve)
	}
}

func TestDecodeFillRoundTrip(t *testing.T) {
	for _, mk := range []func(*testing.T) (registry.V3TradeVenue, Fill){ethInFill, ethOutFill} {
		v, want := mk(t)
		approve, call, err := BuildFill(v, want)
		if err != nil {
			t.Fatal(err)
		}
		got, err := DecodeFill(v, approve, call)
		if err != nil {
			t.Fatalf("%s: %v", want.Shape, err)
		}
		if got.Shape != want.Shape || got.Pool != want.Pool || got.TokenIn != want.TokenIn ||
			got.TokenOut != want.TokenOut || got.Recipient != want.Recipient || got.Deadline != want.Deadline ||
			got.AmountIn.Cmp(want.AmountIn) != 0 || got.MinOut.Cmp(want.MinOut) != 0 || got.SqrtLimit.Cmp(want.SqrtLimit) != 0 {
			t.Errorf("%s: decoded %+v, want %+v", want.Shape, got, want)
		}
	}
}

func TestValidateRefusesBadFills(t *testing.T) {
	v, base := ethInFill(t)
	stranger := mustAddr("0x00000000000000000000000000000000000000aa")
	cases := map[string]func(f *Fill){
		"unknown pool":          func(f *Fill) { f.Pool.Address = stranger },
		"same token":            func(f *Fill) { f.TokenOut = f.TokenIn },
		"token not in pool":     func(f *Fill) { f.TokenOut = stranger },
		"router as recipient":   func(f *Fill) { f.Recipient = v.Router },
		"router-self recipient": func(f *Fill) { f.Recipient = RouterSelf },
		"zero recipient":        func(f *Fill) { f.Recipient = core.Address{} },
		"zero amount":           func(f *Fill) { f.AmountIn = new(big.Int) },
		"zero min out":          func(f *Fill) { f.MinOut = new(big.Int) },
		"no deadline":           func(f *Fill) { f.Deadline = 0 },
		"limit over uint160":    func(f *Fill) { f.SqrtLimit = new(big.Int).Lsh(big.NewInt(1), 160) },
		"ETH in from USDC":      func(f *Fill) { f.TokenIn, f.TokenOut = f.TokenOut, f.TokenIn },
	}
	for name, mutate := range cases {
		f := base
		mutate(&f)
		if _, _, err := BuildFill(v, f); !errors.Is(err, ErrInvalidFill) {
			t.Errorf("%s: err = %v, want ErrInvalidFill", name, err)
		}
	}
}

func TestDecodeFillRefusesTampering(t *testing.T) {
	v, fIn := ethInFill(t)
	_, callIn, _ := BuildFill(v, fIn)
	v, fOut := ethOutFill(t)
	approveOut, callOut, _ := BuildFill(v, fOut)

	flip := func(d []byte, i int, b byte) []byte {
		c := append([]byte{}, d...)
		c[i] = b
		return c
	}
	stranger := mustAddr("0x00000000000000000000000000000000000000aa")

	cases := []struct {
		name    string
		approve *Call
		call    Call
	}{
		{"wrong router", nil, Call{To: stranger, Value: callIn.Value, Data: callIn.Data}},
		{"value differs from amount", nil, Call{To: callIn.To, Value: big.NewInt(1), Data: callIn.Data}},
		{"trailing byte", nil, Call{To: callIn.To, Value: callIn.Value, Data: append(append([]byte{}, callIn.Data...), 0)}},
		{"nonzero padding", nil, Call{To: callIn.To, Value: callIn.Value, Data: flip(callIn.Data, len(callIn.Data)-1, 1)}},
		{"ETH in with approval", approveOut, callIn},
		{"ETH out without approval", nil, callOut},
		{"approval to wrong token", &Call{To: stranger, Value: new(big.Int), Data: approveOut.Data}, callOut},
		{"approval amount off by one", &Call{To: approveOut.To, Value: new(big.Int), Data: flip(approveOut.Data, len(approveOut.Data)-1, 0x01)}, callOut},
		{"approval with ETH", &Call{To: approveOut.To, Value: big.NewInt(1), Data: approveOut.Data}, callOut},
	}
	for _, c := range cases {
		if _, err := DecodeFill(v, c.approve, c.call); err == nil {
			t.Errorf("%s: accepted", c.name)
		}
	}

	// ETH in without refundETH: rebuild the multicall with the swap alone.
	inner := EncodeExactInputSingle(fIn.TokenIn, fIn.TokenOut, 500, user, fIn.AmountIn, fIn.MinOut, new(big.Int))
	noRefund := Call{To: v.Router, Value: fIn.AmountIn, Data: EncodeMulticall(deadline, [][]byte{inner})}
	if _, err := DecodeFill(v, nil, noRefund); err == nil {
		t.Error("ETH in without refundETH accepted")
	}
	// ETH out paying the unwrap to someone else.
	swap := EncodeExactInputSingle(fOut.TokenIn, fOut.TokenOut, 3000, RouterSelf, fOut.AmountIn, fOut.MinOut, fOut.SqrtLimit)
	theft := Call{To: v.Router, Value: new(big.Int), Data: EncodeMulticall(deadline, [][]byte{swap, EncodeUnwrapWETH9(fOut.MinOut, v.Router)})}
	if _, err := DecodeFill(v, approveOut, theft); err == nil {
		t.Error("unwrap to the router accepted")
	}
	// Unwrap minimum lower than the swap minimum.
	low := Call{To: v.Router, Value: new(big.Int), Data: EncodeMulticall(deadline, [][]byte{swap, EncodeUnwrapWETH9(big.NewInt(1), user)})}
	if _, err := DecodeFill(v, approveOut, low); err == nil {
		t.Error("lower unwrap minimum accepted")
	}
	// A fee tier with no allowed pool.
	odd := EncodeExactInputSingle(fIn.TokenIn, fIn.TokenOut, 2500, user, fIn.AmountIn, fIn.MinOut, new(big.Int))
	if _, err := DecodeFill(v, nil, Call{To: v.Router, Value: fIn.AmountIn, Data: EncodeMulticall(deadline, [][]byte{odd, SelRefundETH[:]})}); err == nil {
		t.Error("unlisted fee tier accepted")
	}
}

// fakeCaller answers eth_call by (contract, selector) and records each request.
type fakeCaller struct {
	answers  map[string][]byte
	requests [][]byte
	fail     map[string]bool
}

func (f *fakeCaller) CallContract(_ context.Context, to core.Address, data []byte) ([]byte, error) {
	f.requests = append(f.requests, append([]byte{}, data...))
	key := to.LowerHex() + hex.EncodeToString(data[:4])
	if f.fail[key+hex.EncodeToString(data)] || f.fail[key] {
		return nil, errors.New("execution reverted")
	}
	out, ok := f.answers[key]
	if !ok {
		return nil, errors.New("unexpected call")
	}
	return out, nil
}

func words(ws ...string) []byte {
	var out []byte
	for _, w := range ws {
		v, ok := new(big.Int).SetString(w, 0)
		if !ok {
			panic(w)
		}
		b := make([]byte, 32)
		if v.Sign() < 0 {
			v = new(big.Int).Add(v, new(big.Int).Lsh(big.NewInt(1), 256))
		}
		v.FillBytes(b)
		out = append(out, b...)
	}
	return out
}

func TestReadSlot0AndMeanTick(t *testing.T) {
	v, _ := sepolia(t)
	p := pool(t, v, 500)
	key := p.Address.LowerHex()
	fc := &fakeCaller{answers: map[string][]byte{
		key + "3850c7bd": words("373186587841455960191185700565752", "169158", "134", "900", "900", "0", "1"),
		key + "883bdbfd": words("64", "160", "2", "16339715985576", "16340020469652", "2", "1", "2"),
	}}
	s, err := ReadSlot0(context.Background(), fc, p)
	if err != nil || s.Tick != 169158 || s.ObservationCardinality != 900 {
		t.Fatalf("ReadSlot0 = %+v, %v", s, err)
	}
	tick, err := ReadMeanTick(context.Background(), fc, p, 1800)
	if err != nil || tick != 169157 {
		t.Fatalf("ReadMeanTick = %d, %v; want 169157", tick, err)
	}
	if got := hex.EncodeToString(fc.requests[1]); got != goldenObserve {
		t.Errorf("observe request differs from cast:\n got %s\nwant %s", got, goldenObserve)
	}

	// A slot0 whose tick does not match its sqrt price is refused.
	fc.answers[key+"3850c7bd"] = words("373186587841455960191185700565752", "169000", "134", "900", "900", "0", "1")
	if _, err := ReadSlot0(context.Background(), fc, p); err == nil {
		t.Error("inconsistent slot0 accepted")
	}
	// Negative cumulatives decode as signed int56.
	fc.answers[key+"883bdbfd"] = words("64", "160", "2", "-3600", "-7200", "2", "1", "2")
	tick, err = ReadMeanTick(context.Background(), fc, p, 1800)
	if err != nil || tick != -2 {
		t.Errorf("negative cumulatives: tick %d, %v; want -2", tick, err)
	}
}

func TestBestQuote(t *testing.T) {
	v, usdc := sepolia(t)
	outs := map[uint32]string{100: "450165260", 500: "450440275", 3000: "447893920", 10000: "453919639"}
	// Answer each pool's quote request by the fee in its fourth word; the 0.3% pool reverts.
	caller := callerFunc(func(_ context.Context, to core.Address, data []byte) ([]byte, error) {
		if to != v.Quoter {
			t.Errorf("quote sent to %s, want the quoter", to.Checksum())
		}
		fee := uint32(new(big.Int).SetBytes(data[4+3*32 : 4+4*32]).Uint64())
		if fee == 500 && hex.EncodeToString(data) != goldenQuote {
			t.Errorf("0.05%% quote request differs from cast")
		}
		if fee == 3000 {
			return nil, errors.New("execution reverted")
		}
		return words(outs[fee], "0", "1", "80000"), nil
	})
	best, err := BestQuote(context.Background(), caller, v, v.WETH9, usdc, bi("10000000000000000"))
	if err != nil {
		t.Fatal(err)
	}
	if best.Pool.Fee != 10000 || best.AmountOut.String() != "453919639" || best.GasEstimate != 80000 {
		t.Errorf("BestQuote = fee %d out %s gas %d", best.Pool.Fee, best.AmountOut, best.GasEstimate)
	}
	none := callerFunc(func(context.Context, core.Address, []byte) ([]byte, error) { return nil, errors.New("reverted") })
	if _, err := BestQuote(context.Background(), none, v, v.WETH9, usdc, bi("1")); !errors.Is(err, ErrNoQuote) {
		t.Errorf("all pools failing: err = %v, want ErrNoQuote", err)
	}
}

type callerFunc func(ctx context.Context, to core.Address, data []byte) ([]byte, error)

func (f callerFunc) CallContract(ctx context.Context, to core.Address, data []byte) ([]byte, error) {
	return f(ctx, to, data)
}
