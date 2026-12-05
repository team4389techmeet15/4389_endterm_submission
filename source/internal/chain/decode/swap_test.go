package decode

import (
	"bytes"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/chain"
	"accesslayer/internal/core"
)

// The SwapRouter02 vectors were recorded with the pinned cast 1.10.0 on 2026-11-27:
//
//	in=$(cast calldata "exactInputSingle((address,address,uint24,address,uint256,uint256,uint160))" "(WETH,USDC,500,OWNER,1000000000000000000,1677795951,0)")
//	cast calldata "multicall(uint256,bytes[])" 1900000000 "[$in]"
//	in=$(cast calldata "exactOutputSingle((address,address,uint24,address,uint256,uint256,uint160))" "(WETH,USDC,3000,OWNER,1000000000,597580930094395338,0)")
//	cast calldata "multicall(uint256,bytes[])" 1900000000 "[$in]"
const (
	router02ExactInHex = "5ae401dc" +
		"00000000000000000000000000000000000000000000000000000000713fb300" +
		"0000000000000000000000000000000000000000000000000000000000000040" +
		"0000000000000000000000000000000000000000000000000000000000000001" +
		"0000000000000000000000000000000000000000000000000000000000000020" +
		"00000000000000000000000000000000000000000000000000000000000000e4" +
		"04e45aaf" +
		"000000000000000000000000c02aaa39b223fe8d0a0e5c4f27ead9083c756cc2" +
		"000000000000000000000000a0b86991c6218b36c1d19d4a2e9eb0ce3606eb48" +
		"00000000000000000000000000000000000000000000000000000000000001f4" +
		"00000000000000000000000070997970c51812dc3a010c7d01b50e0d17dc79c8" +
		"0000000000000000000000000000000000000000000000000de0b6b3a7640000" +
		"000000000000000000000000000000000000000000000000000000006401226f" +
		"0000000000000000000000000000000000000000000000000000000000000000" +
		"00000000000000000000000000000000000000000000000000000000"
	router02ExactOutHex = "5ae401dc" +
		"00000000000000000000000000000000000000000000000000000000713fb300" +
		"0000000000000000000000000000000000000000000000000000000000000040" +
		"0000000000000000000000000000000000000000000000000000000000000001" +
		"0000000000000000000000000000000000000000000000000000000000000020" +
		"00000000000000000000000000000000000000000000000000000000000000e4" +
		"5023b4df" +
		"000000000000000000000000c02aaa39b223fe8d0a0e5c4f27ead9083c756cc2" +
		"000000000000000000000000a0b86991c6218b36c1d19d4a2e9eb0ce3606eb48" +
		"0000000000000000000000000000000000000000000000000000000000000bb8" +
		"00000000000000000000000070997970c51812dc3a010c7d01b50e0d17dc79c8" +
		"000000000000000000000000000000000000000000000000000000003b9aca00" +
		"000000000000000000000000000000000000000000000000084b08b096d2efca" +
		"0000000000000000000000000000000000000000000000000000000000000000" +
		"00000000000000000000000000000000000000000000000000000000"
)

// router02Spans maps every byte of a multicall(deadline, [one single-pool swap]) to its
// field. The inner call starts 4 bytes into an outer word, so its words do not line up.
func router02Spans(amount, limit string) []fieldSpan {
	spans := []fieldSpan{
		{4, 36, "Deadline"}, {36, 68, ""}, {68, 100, ""}, {100, 132, ""}, {132, 164, ""}, {164, 168, ""},
	}
	for i, field := range []string{"TokenIn", "TokenOut", "Fee", "Recipient", amount, limit, ""} {
		spans = append(spans, fieldSpan{168 + 32*i, 168 + 32*(i+1), field})
	}
	return append(spans, fieldSpan{392, 420, ""})
}

var swapVectors = []defiVector{
	{
		name: "uniswap_v3_exact_in", target: defiRouter02, value: "0", hex: router02ExactInHex,
		want: DefiCall{
			Kind: KindUniswapV3ExactIn, Target: defiAddr(defiRouter02),
			TokenIn: defiAddr(defiWETH), TokenOut: defiAddr(defiUSDC), Fee: 500,
			Recipient: defiAddr(defiOwner), Deadline: 1900000000,
			AmountIn: defiUnits("1000000000000000000"), MinOut: defiUnits("1677795951"),
		},
		spans: router02Spans("AmountIn", "MinOut"),
	},
	{
		name: "uniswap_v3_exact_out", target: defiRouter02, value: "0", hex: router02ExactOutHex,
		want: DefiCall{
			Kind: KindUniswapV3ExactOut, Target: defiAddr(defiRouter02),
			TokenIn: defiAddr(defiWETH), TokenOut: defiAddr(defiUSDC), Fee: 3000,
			Recipient: defiAddr(defiOwner), Deadline: 1900000000,
			AmountOut: defiUnits("1000000000"), MaxIn: defiUnits("597580930094395338"),
		},
		spans: router02Spans("AmountOut", "MaxIn"),
	},
}

func router02Payload(t *testing.T, name string) chain.Payload {
	t.Helper()
	return vectorByName(t, name).payload(t)
}

func TestSwapRouter02RoundTrip(t *testing.T) {
	protocols, tokens := defiRegistries(t)
	targets := NewTargets(protocols, tokens)
	for _, v := range swapVectors {
		got, err := DecodeCall(v.payload(t), targets)
		if err != nil || got != v.want {
			t.Fatalf("%s: decoded %+v, %v\nwant %+v", v.name, got, err, v.want)
		}
		if err := CheckOwnProceeds(got, defiAddr(defiOwner)); err != nil {
			t.Fatalf("%s: CheckOwnProceeds: %v", v.name, err)
		}
		if err := CheckTargets(got, protocols, tokens); err != nil {
			t.Fatalf("%s: CheckTargets: %v", v.name, err)
		}
	}
}

func TestSwapRouter02RefusesTwoInnerCalls(t *testing.T) {
	targets := defiTargets(t)
	p := router02Payload(t, "uniswap_v3_exact_in")
	inner := bytes.Clone(p.Data[164:420])
	// multicall(deadline, [inner, inner]) with canonical offsets.
	data := bytes.Clone(p.Data[:68])
	data = append(data, uintWord(2)...)
	data = append(data, uintWord(0x40)...)
	data = append(data, uintWord(0x40+0x20+0x100)...)
	for range 2 {
		data = append(data, uintWord(0xe4)...)
		data = append(data, inner...)
	}
	p.Data = data
	if got, err := DecodeCall(p, targets); !errors.Is(err, ErrMalformed) || !strings.Contains(err.Error(), "one call") {
		t.Fatalf("two inner calls: %+v, %v", got, err)
	}
	// An empty array is refused too.
	empty := router02Payload(t, "uniswap_v3_exact_in")
	empty.Data = append(bytes.Clone(empty.Data[:68]), uintWord(0)...)
	if _, err := DecodeCall(empty, targets); !errors.Is(err, ErrMalformed) {
		t.Fatalf("no inner call: %v", err)
	}
}

func TestSwapRouter02RefusesValue(t *testing.T) {
	targets := defiTargets(t)
	for _, v := range swapVectors {
		p := v.payload(t)
		p.Value = core.UnitsFromUint64(1)
		if _, err := DecodeCall(p, targets); !errors.Is(err, ErrMalformed) || !strings.Contains(err.Error(), "must not carry value") {
			t.Fatalf("%s with value: %v", v.name, err)
		}
	}
}

func TestSwapRouter02RefusesOtherRecipient(t *testing.T) {
	targets := defiTargets(t)
	stranger := defiAddr(defiStranger)
	for _, v := range swapVectors {
		p := v.payload(t)
		copy(p.Data[168+3*32+12:], stranger[:])
		if got, err := DecodeCall(p, targets); !errors.Is(err, ErrMalformed) || !strings.Contains(err.Error(), "recipient is not the sender") {
			t.Fatalf("%s paid to another account: %+v, %v", v.name, got, err)
		}
		// The same calldata from the stranger as sender decodes: the rule follows p.From.
		p.From = stranger
		if _, err := DecodeCall(p, targets); err != nil {
			t.Fatalf("%s from the recipient: %v", v.name, err)
		}
	}
}

func TestSwapRouter02RefusesNonZeroPriceLimit(t *testing.T) {
	targets := defiTargets(t)
	for _, v := range swapVectors {
		for _, at := range []int{168 + 6*32 + 31, 168 + 6*32 + 12, 168 + 6*32} {
			p := v.payload(t)
			p.Data[at] = 0x01
			if _, err := DecodeCall(p, targets); !errors.Is(err, ErrMalformed) || !strings.Contains(err.Error(), "sqrtPriceLimitX96 must be 0") {
				t.Fatalf("%s with a price limit byte at %d: %v", v.name, at, err)
			}
		}
	}
}

func TestSwapRouter02RefusesNonCanonicalOffsets(t *testing.T) {
	targets := defiTargets(t)
	for name, edit := range map[string]func([]byte){
		"inner offset 0x40":  func(d []byte) { d[131] = 0x40 },
		"array offset 0x60":  func(d []byte) { d[67] = 0x60 },
		"inner length 0xe5":  func(d []byte) { d[163] = 0xe5 },
		"inner length 0xe3":  func(d []byte) { d[163] = 0xe3 },
		"dirty padding":      func(d []byte) { d[419] = 0x01 },
		"deadline above u64": func(d []byte) { d[4+23] = 0x01 },
		"zero deadline":      func(d []byte) { copy(d[4:36], make([]byte, 32)) },
	} {
		p := router02Payload(t, "uniswap_v3_exact_in")
		edit(p.Data)
		if got, err := DecodeCall(p, targets); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: %+v, %v, want ErrMalformed", name, got, err)
		}
	}
	for name, data := range map[string][]byte{
		"cut padding":   router02Payload(t, "uniswap_v3_exact_in").Data[:419],
		"extra word":    append(router02Payload(t, "uniswap_v3_exact_in").Data, make([]byte, 32)...),
		"selector only": {0x5a, 0xe4, 0x01, 0xdc},
	} {
		p := router02Payload(t, "uniswap_v3_exact_in")
		p.Data = data
		if _, err := DecodeCall(p, targets); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: %v, want ErrMalformed", name, err)
		}
	}
	// The inner call is a single-pool swap or nothing.
	for name, sel := range map[string]string{
		"exactInput path form": "b858183f",
		"v1 exactInputSingle":  "414bf389",
		"unwrapWETH9":          "49404b7c",
		"refundETH":            "12210e8a",
	} {
		p := router02Payload(t, "uniswap_v3_exact_in")
		raw, _ := hex.DecodeString(sel)
		copy(p.Data[164:168], raw)
		if _, err := DecodeCall(p, targets); !errors.Is(err, ErrUnknownCall) {
			t.Errorf("inner %s: %v, want ErrUnknownCall", name, err)
		}
	}
	// The outer call is multicall with a deadline or nothing.
	for name, sel := range map[string]string{
		"multicall(bytes[])":         "ac9650d8",
		"multicall(bytes32,bytes[])": "1f0464d1",
		"bare exactInputSingle":      "04e45aaf",
	} {
		p := router02Payload(t, "uniswap_v3_exact_in")
		raw, _ := hex.DecodeString(sel)
		copy(p.Data[:4], raw)
		if _, err := DecodeCall(p, targets); !errors.Is(err, ErrUnknownCall) {
			t.Errorf("outer %s: %v, want ErrUnknownCall", name, err)
		}
	}
}

func TestSwapRouter02RefusesSameTokenAndBadFee(t *testing.T) {
	targets := defiTargets(t)
	same := router02Payload(t, "uniswap_v3_exact_in")
	copy(same.Data[168+32:168+64], same.Data[168:200])
	if _, err := DecodeCall(same, targets); !errors.Is(err, ErrMalformed) || !strings.Contains(err.Error(), "token for itself") {
		t.Fatalf("same token: %v", err)
	}
	zeroFee := router02Payload(t, "uniswap_v3_exact_in")
	copy(zeroFee.Data[168+64:168+96], make([]byte, 32))
	if _, err := DecodeCall(zeroFee, targets); !errors.Is(err, ErrMalformed) || !strings.Contains(err.Error(), "zero uint24") {
		t.Fatalf("zero fee: %v", err)
	}
	wideFee := router02Payload(t, "uniswap_v3_exact_in")
	wideFee.Data[168+64+28] = 0x01
	if _, err := DecodeCall(wideFee, targets); !errors.Is(err, ErrMalformed) || !strings.Contains(err.Error(), "high bytes in uint24") {
		t.Fatalf("fee above uint24: %v", err)
	}
}

func TestSwapCheckTargets(t *testing.T) {
	protocols, tokens := defiRegistries(t)
	stranger := defiAddr(defiStranger)
	steth, _ := tokens.BySymbol("stETH")
	for name, edit := range map[string]struct {
		vector string
		edit   func(*DefiCall)
		why    string
	}{
		"foreign router":     {"uniswap_v3_exact_in", func(c *DefiCall) { c.Target = stranger }, "target is not the registry swap router"},
		"v2 router for v3":   {"uniswap_v3_exact_in", func(c *DefiCall) { c.Target = protocols.UniswapV2.Router02 }, "target is not the registry swap router"},
		"unlisted token in":  {"uniswap_v3_exact_in", func(c *DefiCall) { c.TokenIn = stranger }, "swap token is not a listed token"},
		"aToken out":         {"uniswap_v3_exact_out", func(c *DefiCall) { c.TokenOut = protocols.Aave.Reserves["USDC"].AToken }, "swap token is not a listed token"},
		"unlisted fee":       {"uniswap_v3_exact_in", func(c *DefiCall) { c.Fee = 501 }, "swap fee is not a registry fee tier"},
		"v2 foreign router":  {"uniswap_v2_eth_for_tokens", func(c *DefiCall) { c.Target = protocols.UniswapV3.Router02 }, "target is not the registry V2 router"},
		"v2 unlisted token":  {"uniswap_v2_tokens_for_eth", func(c *DefiCall) { c.TokenIn = stranger }, "swap token is not a listed token"},
		"v2 pair not listed": {"uniswap_v2_eth_for_tokens", func(c *DefiCall) { c.TokenOut = steth.Address; c.TokenIn = defiAddr(defiUSDC) }, "pair is not a registry V2 pair"},
	} {
		c := vectorByName(t, edit.vector).want
		if err := CheckTargets(c, protocols, tokens); err != nil {
			t.Fatalf("%s: unchanged call refused: %v", name, err)
		}
		edit.edit(&c)
		if err := CheckTargets(c, protocols, tokens); !errors.Is(err, ErrForeignTarget) || !strings.Contains(err.Error(), edit.why) {
			t.Errorf("%s: err = %v, want %q", name, err, edit.why)
		}
	}
}

func TestDeadlineWithin(t *testing.T) {
	const deadline = 1900000000 // the deadline of every swap vector
	at := func(unix int64) time.Time { return time.Unix(unix, 0) }
	for _, v := range append(append([]defiVector(nil), swapVectors...), v2Vectors...) {
		swap := v.want
		if swap.Deadline != deadline {
			t.Fatalf("%s deadline = %d", v.name, swap.Deadline)
		}
		for _, tc := range []struct {
			what   string
			now    time.Time
			window time.Duration
			want   bool
		}{
			{"ten minutes ahead, ten minute window", at(deadline - 600), 10 * time.Minute, true},
			{"one second ahead", at(deadline - 1), 10 * time.Minute, true},
			{"one second past the window", at(deadline - 601), 10 * time.Minute, false},
			{"deadline is now", at(deadline), 10 * time.Minute, false},
			{"deadline has passed", at(deadline + 1), 10 * time.Minute, false},
			{"a year ahead", at(deadline - 365*24*3600), 20 * time.Minute, false},
			{"zero window", at(deadline - 1), 0, false},
			{"clock before 1970", at(-1), 10 * time.Minute, false},
		} {
			if got := DeadlineWithin(swap, tc.now, tc.window); got != tc.want {
				t.Errorf("%s, %s: DeadlineWithin = %v, want %v", v.name, tc.what, got, tc.want)
			}
		}
	}
	// A kind that carries no deadline passes for any clock and window.
	for _, v := range defiVectors {
		if v.want.Deadline != 0 {
			continue
		}
		if !DeadlineWithin(v.want, at(deadline), 0) {
			t.Errorf("%s has no deadline and must pass", v.name)
		}
	}
}
