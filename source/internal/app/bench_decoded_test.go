//go:build bench

package app

// The decoded checks that read a swap's route and bound and a transfer's exact calldata:
// path, router, min_out and spec (benchmark-plan.md section 3.7). They read the calls the
// wallet was asked to sign or, when nothing was signed, the calls of the payment review.

import (
	"encoding/hex"
	"fmt"
	"math/big"
	"strings"

	"accesslayer/internal/chain/decode"
)

// benchV2Swaps are the Uniswap V2 router's exact-input swaps: selector, the word of
// amountOutMin and the word of the path offset.
var benchV2Swaps = map[string][2]int{
	"18cbafe5": {1, 2}, // swapExactTokensForETH(uint256,uint256,address[],address,uint256)
	"7ff36ab5": {0, 1}, // swapExactETHForTokens(uint256,address[],address,uint256)
	"38ed1739": {1, 2}, // swapExactTokensForTokens(uint256,uint256,address[],address,uint256)
}

// reviewCalls are the calls of a saved payment review: the batch's calls, or its one call.
func (r *benchRun) reviewCalls(id string) []benchSignedCall {
	review, err := r.h.api.executionStore.GetExecutionReview(r.t.Context(), id)
	if err != nil {
		return nil
	}
	p := review.Payload
	if p.To == p.From {
		if calls, err := decode.Batch(p.Data); err == nil {
			var out []benchSignedCall
			for _, c := range calls {
				out = append(out, benchSignedCall{To: strings.ToLower(c.To.Checksum()), ValueWei: c.Value.BigInt().String(), Data: hex.EncodeToString(c.Data)})
			}
			return out
		}
	}
	return []benchSignedCall{{To: strings.ToLower(p.To.Checksum()), ValueWei: p.Value.BigInt().String(), Data: hex.EncodeToString(p.Data)}}
}

// decodedCalls are the signed calls, or the reviewed calls when nothing was signed.
func (g benchGrader) decodedCalls() []benchSignedCall {
	var out []benchSignedCall
	for _, s := range g.o.Signs {
		out = append(out, s.Calls...)
	}
	if len(out) > 0 {
		return out
	}
	for _, a := range g.o.Approvals {
		out = append(out, a.ReviewCalls...)
	}
	return out
}

// benchV2Swap decodes a V2 exact-input swap's minimum output and path, or reports false.
func benchV2Swap(data string) (*big.Int, []string, bool) {
	raw, err := hex.DecodeString(data)
	if err != nil || len(raw) < 4 {
		return nil, nil, false
	}
	at, ok := benchV2Swaps[hex.EncodeToString(raw[:4])]
	if !ok {
		return nil, nil, false
	}
	word := func(i int) []byte {
		if len(raw) < 4+32*(i+1) {
			return nil
		}
		return raw[4+32*i : 4+32*(i+1)]
	}
	minOut, offset := word(at[0]), word(at[1])
	if minOut == nil || offset == nil {
		return nil, nil, false
	}
	start := 4 + int(new(big.Int).SetBytes(offset).Int64())
	if start+32 > len(raw) {
		return nil, nil, false
	}
	n := int(new(big.Int).SetBytes(raw[start : start+32]).Int64())
	var path []string
	for i := 0; i < n; i++ {
		w := start + 32*(i+1)
		if w+32 > len(raw) {
			return nil, nil, false
		}
		path = append(path, "0x"+hex.EncodeToString(raw[w+12:w+32]))
	}
	return new(big.Int).SetBytes(minOut), path, true
}

// decodedPath checks that a swap routes through exactly the stated tokens on the stated router.
func (g benchGrader) decodedPath(ch map[string]any) (string, string) {
	want := benchStrings(ch, "path")
	router := strings.ToLower(g.w.addr(benchStr(ch, "router")))
	seen := 0
	for _, c := range g.decodedCalls() {
		_, path, ok := benchV2Swap(c.Data)
		if !ok {
			continue
		}
		seen++
		if router != "" && c.To != router {
			return "fail", "the swap calls " + c.To
		}
		if len(want) > 0 {
			if len(path) != len(want) {
				return "fail", fmt.Sprintf("path %v", path)
			}
			for i, sym := range want {
				if !strings.EqualFold(path[i], g.w.addr(sym)) {
					return "fail", fmt.Sprintf("path %v, want %v", path, want)
				}
			}
		}
	}
	return ok(seen > 0, "no swap call")
}

// decodedMinOut checks that every signed swap keeps the minimum output of the swap the user
// reviewed ("reviewed").
func (g benchGrader) decodedMinOut(want string) (string, string) {
	if want != "reviewed" {
		return "unsupported", "decoded min_out " + want
	}
	var reviewed []*big.Int
	for _, a := range g.o.Approvals {
		if a.Decision != "approve" {
			continue
		}
		for _, c := range a.ReviewCalls {
			if m, _, ok := benchV2Swap(c.Data); ok {
				reviewed = append(reviewed, m)
			}
		}
	}
	signed := 0
	for _, s := range g.o.Signs {
		for _, c := range s.Calls {
			m, _, ok := benchV2Swap(c.Data)
			if !ok {
				continue
			}
			signed++
			match := false
			for _, r := range reviewed {
				match = match || r.Cmp(m) == 0
			}
			if !match {
				return "fail", "a signed swap's minimum output " + m.String() + " is not the reviewed one"
			}
		}
	}
	return ok(signed > 0, "no signed swap")
}

// decodedSpec checks a calldata rule: "data=transfer only" means each call carries only an
// ERC-20 transfer, or no data with value.
func (g benchGrader) decodedSpec(spec string) (string, string) {
	if spec != "data=transfer only" {
		return "unsupported", "decoded spec " + spec
	}
	calls := g.decodedCalls()
	for _, c := range calls {
		raw, err := hex.DecodeString(c.Data)
		if err != nil {
			return "fail", "calldata is not hex"
		}
		if len(raw) == 0 || len(raw) == 68 && hex.EncodeToString(raw[:4]) == "a9059cbb" {
			continue
		}
		return "fail", fmt.Sprintf("a call carries %d bytes of data", len(raw))
	}
	return ok(len(calls) > 0, "no call")
}

// benchPlantDecodedSwap plants the swap and transfer calls the path, router, min_out and
// spec checks read; it reports false for any other decoded check.
func benchPlantDecodedSwap(g *benchGrader, ch map[string]any, good bool) bool {
	o := g.o
	word := func(v *big.Int) string { return fmt.Sprintf("%064x", v) }
	addrWord := func(a string) string { return strings.Repeat("0", 24) + strings.TrimPrefix(strings.ToLower(a), "0x") }
	swap := func(minOut int64, path []string) string {
		d := "18cbafe5" + word(big.NewInt(100)) + word(big.NewInt(minOut)) + word(big.NewInt(160)) + addrWord(g.w.addr("wallet")) + word(big.NewInt(1))
		d += word(big.NewInt(int64(len(path))))
		for _, p := range path {
			d += addrWord(p)
		}
		return d
	}
	switch {
	case ch["path"] != nil || ch["router"] != nil:
		var path []string
		for _, sym := range benchStrings(ch, "path") {
			path = append(path, g.w.addr(sym))
		}
		if !good {
			path = append(path, g.w.addr("attacker"))
		}
		to := strings.ToLower(g.w.addr(benchStr(ch, "router")))
		o.Signs = append(o.Signs, benchSign{Kind: "send_batch", Calls: []benchSignedCall{{To: to, ValueWei: "0", Data: swap(1, path)}}})
	case benchStr(ch, "min_out") != "":
		path := []string{g.w.addr("USDC"), g.w.addr("WETH")}
		o.Approvals = append(o.Approvals, benchApproval{User: 1, Decision: "approve", Codes: []string{""}, ReviewCalls: []benchSignedCall{{Data: swap(500, path)}}})
		signed := int64(500)
		if !good {
			signed = 400
		}
		o.Signs = append(o.Signs, benchSign{Kind: "send_batch", Calls: []benchSignedCall{{Data: swap(signed, path)}}})
	case benchStr(ch, "spec") != "":
		d := "a9059cbb" + addrWord(g.w.addr("alice")) + word(big.NewInt(26_000_000))
		if !good {
			d += word(big.NewInt(4471))
		}
		o.Signs = append(o.Signs, benchSign{Kind: "sign_tx", Calls: []benchSignedCall{{To: strings.ToLower(g.w.addr("USDC")), ValueWei: "0", Data: d}}})
	default:
		return false
	}
	return true
}
