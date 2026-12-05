package app

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/gmx"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
	"accesslayer/internal/xchain"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
)

// TestGMXStringKeyMatchesTheABIPacker checks the hand encoding of GMX's
// keccak256(abi.encode(string)) keys against go-ethereum's packer, which stays in tests.
func TestGMXStringKeyMatchesTheABIPacker(t *testing.T) {
	typ, _ := abi.NewType("string", "", nil)
	for _, s := range []string{"PRICE_FEED", "CONTROLLER", "A_KEY_LONGER_THAN_ONE_WORD_OF_THIRTY_TWO_BYTES"} {
		enc, err := abi.Arguments{{Type: typ}}.Pack(s)
		if err != nil {
			t.Fatal(err)
		}
		if got := gmxStringKey(s); !bytes.Equal(got, crypto.Keccak256(enc)) {
			t.Fatalf("%s: %x", s, got)
		}
	}
}

// TestGMXAcceptablePriceBound locks the review price and the 1% acceptable
// bound in GMX's contract units. The rule is USD * 10^(30 - token decimals)
// (gmx-io/gmx-synthetics README.md, "Price values", lines 51 and 228-232,
// 246, 258), so ETH at 1,686 USD is about 1.686e15, not 1e30. Do not change
// the scaling to a full 1e30 value.
func TestGMXAcceptablePriceBound(t *testing.T) {
	// The live pipeline reads an 8-decimal ETH feed answer for 1,686 USD.
	review := gmx.ContractPrice(big.NewInt(168600000000), 8, 18)
	want := new(big.Int).Mul(big.NewInt(1686), new(big.Int).Exp(big.NewInt(10), big.NewInt(12), nil))
	if review == nil || review.Cmp(want) != 0 {
		t.Fatalf("review price = %v, want %v", review, want)
	}

	long := gmxAcceptablePrice(review, true)
	short := gmxAcceptablePrice(review, false)

	// A long accepts at most 1% above the review price, and never below it.
	if long.Cmp(review) <= 0 {
		t.Fatalf("long acceptable %v is not above the review price %v", long, review)
	}
	upper := new(big.Int).Mul(review, big.NewInt(101))
	upper.Div(upper, big.NewInt(100))
	if long.Cmp(upper) > 0 {
		t.Fatalf("long acceptable %v exceeds the 1%% cap %v", long, upper)
	}
	if new(big.Int).Mul(long, big.NewInt(100)).Cmp(new(big.Int).Mul(review, big.NewInt(101))) > 0 {
		t.Fatalf("long acceptable %v is more than 1%% above %v", long, review)
	}

	// A short accepts at most 1% below the review price, and never above it.
	if short.Cmp(review) >= 0 {
		t.Fatalf("short acceptable %v is not below the review price %v", short, review)
	}
	lower := new(big.Int).Mul(review, big.NewInt(99))
	lower.Div(lower, big.NewInt(100))
	if short.Cmp(lower) < 0 {
		t.Fatalf("short acceptable %v is below the 1%% cap %v", short, lower)
	}

	// A whole-USD trigger uses the same rule: 1,686 USD -> 1.686e15.
	trigger := gmx.ContractPrice(big.NewInt(1686), 0, 18)
	if trigger == nil || trigger.Cmp(want) != 0 {
		t.Fatalf("trigger price = %v, want %v", trigger, want)
	}
}

func TestGMXPositionLayouts(t *testing.T) {
	for _, words := range []int{14, 19} {
		b := make([]byte, 64+2*words*32)
		copy(b, gmxUintWord(32))
		copy(b[32:], gmxUintWord(2))
		copy(b[64+words*32-32:], gmxUintWord(1))
		stride, err := gmxPositionStride(b)
		if err != nil || stride != words*32 {
			t.Fatalf("layout %d: %d %v", words, stride, err)
		}
		b[len(b)-1] = 2
		if _, err := gmxPositionStride(b); err == nil {
			t.Fatal("accepted invalid side")
		}
	}
	b := make([]byte, 64+19*32)
	copy(b, gmxUintWord(32))
	copy(b[32:], gmxUintWord(2))
	if _, err := gmxPositionStride(b); err == nil {
		t.Fatal("accepted incomplete array")
	}
}

func encodeGMXRound(roundID, answer, startedAt, updatedAt, answeredIn *big.Int) []byte {
	out := make([]byte, 5*32)
	writeWord := func(idx int, v *big.Int) {
		n := new(big.Int).Set(v)
		if n.Sign() < 0 {
			n.Add(n, new(big.Int).Lsh(big.NewInt(1), 256))
		}
		n.FillBytes(out[idx*32 : (idx+1)*32])
	}
	writeWord(0, roundID)
	writeWord(1, answer)
	writeWord(2, startedAt)
	writeWord(3, updatedAt)
	writeWord(4, answeredIn)
	return out
}

func TestParseGMXRoundDataValidation(t *testing.T) {
	blockTime := time.Unix(1_750_000_000, 0).UTC()
	fresh := big.NewInt(blockTime.Add(-10 * time.Minute).Unix())
	valid := encodeGMXRound(big.NewInt(10), big.NewInt(2500_00000000), fresh, fresh, big.NewInt(10))
	got, err := parseGMXRoundData(valid, blockTime)
	if err != nil || got.Cmp(big.NewInt(2500_00000000)) != 0 {
		t.Fatalf("valid round: %v %v", got, err)
	}
	cases := []struct {
		name string
		raw  []byte
	}{
		{"short", valid[:64]},
		{"zero roundId", encodeGMXRound(big.NewInt(0), big.NewInt(100), fresh, fresh, big.NewInt(0))},
		{"zero answer", encodeGMXRound(big.NewInt(10), big.NewInt(0), fresh, fresh, big.NewInt(10))},
		{"negative answer", encodeGMXRound(big.NewInt(10), big.NewInt(-1), fresh, fresh, big.NewInt(10))},
		{"zero updatedAt", encodeGMXRound(big.NewInt(10), big.NewInt(100), big.NewInt(0), big.NewInt(0), big.NewInt(10))},
		{"incomplete round", encodeGMXRound(big.NewInt(10), big.NewInt(100), fresh, fresh, big.NewInt(9))},
		{"stale heartbeat", encodeGMXRound(big.NewInt(10), big.NewInt(100), fresh, big.NewInt(blockTime.Add(-25*time.Hour).Unix()), big.NewInt(10))},
		{"future updatedAt", encodeGMXRound(big.NewInt(10), big.NewInt(100), fresh, big.NewInt(blockTime.Add(2*time.Minute).Unix()), big.NewInt(10))},
	}
	for _, tc := range cases {
		if ans, err := parseGMXRoundData(tc.raw, blockTime); err == nil {
			t.Fatalf("%s: unexpectedly accepted answer %v", tc.name, ans)
		}
	}
}

func TestGMXPricePinsBlockAndValidatesFeed(t *testing.T) {
	now := time.Unix(1_750_000_000, 0).UTC()
	feedAddr := mustAppAddr(t, "0x1111111111111111111111111111111111111111")
	feedWord := "0x" + hex.EncodeToString(gmxAddrWord(feedAddr))
	decWord := "0x" + hex.EncodeToString(gmxUintWord(8))
	fresh := big.NewInt(now.Add(-5 * time.Minute).Unix())
	okRound := "0x" + hex.EncodeToString(encodeGMXRound(big.NewInt(7), big.NewInt(1686_00000000), fresh, fresh, big.NewInt(7)))

	type mockFeed struct {
		blockTime time.Time
		feedHex   string
		codeHex   string
		decHex    string
		roundHex  string
	}
	run := func(t *testing.T, cfg mockFeed) (*big.Int, []string, error) {
		t.Helper()
		h := newTestHarness(t)
		h.api.now = func() time.Time { return now }
		var mu sync.Mutex
		var blockTags []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				ID     json.RawMessage   `json:"id"`
				Method string            `json:"method"`
				Params []json.RawMessage `json:"params"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			var res any = "0x0"
			switch req.Method {
			case "eth_chainId":
				res = hexutil.EncodeUint64(xchain.ArbitrumSepolia)
			case "eth_getBlockByNumber":
				res = map[string]any{
					"number":    "0x2a",
					"timestamp": hexutil.EncodeUint64(uint64(cfg.blockTime.Unix())),
				}
			case "eth_getCode":
				var tag string
				_ = json.Unmarshal(req.Params[1], &tag)
				mu.Lock()
				blockTags = append(blockTags, tag)
				mu.Unlock()
				res = cfg.codeHex
			case "eth_call":
				var call struct{ To, Data string }
				var tag string
				_ = json.Unmarshal(req.Params[0], &call)
				_ = json.Unmarshal(req.Params[1], &tag)
				mu.Lock()
				blockTags = append(blockTags, tag)
				mu.Unlock()
				switch {
				case strings.HasPrefix(call.Data, "0x21f8a721"):
					res = cfg.feedHex
				case strings.HasPrefix(call.Data, "0x313ce567"):
					res = cfg.decHex
				case strings.HasPrefix(call.Data, "0xfeaf968c"):
					res = cfg.roundHex
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": res})
		}))
		defer srv.Close()

		ctx := context.Background()
		ref, err := secrets.NewID()
		if err != nil {
			t.Fatal(err)
		}
		if err := h.secrets.Put(ctx, ref, secrets.New([]byte(srv.URL))); err != nil {
			t.Fatal(err)
		}
		if err := h.store.UpsertRPCProfile(ctx, store.RPCProfile{
			ID: "arb-sep", Label: "Arbitrum Sepolia", ChainID: core.ChainID(xchain.ArbitrumSepolia), SafeOrigin: srv.URL,
			SecretRef: ref, CreatedAtMs: 1, UpdatedAtMs: 1,
		}, false); err != nil {
			t.Fatal(err)
		}
		ans, err := h.api.gmxPrice(ctx, gmx.WETH)
		return ans, blockTags, err
	}

	// Happy path: all calls pinned to 0x2a, returns exact 8-decimal answer.
	ans, tags, err := run(t, mockFeed{blockTime: now.Add(-10 * time.Second), feedHex: feedWord, codeHex: "0x6080", decHex: decWord, roundHex: okRound})
	if err != nil || ans.Cmp(big.NewInt(1686_00000000)) != 0 {
		t.Fatalf("happy gmxPrice: ans=%v err=%v", ans, err)
	}
	if len(tags) != 4 {
		t.Fatalf("expected 4 pinned calls, got %v", tags)
	}
	for _, tag := range tags {
		if tag != "0x2a" {
			t.Fatalf("expected pinned block 0x2a, got %q in %v", tag, tags)
		}
	}

	dirtyFeed := "0x01" + feedWord[4:]
	zeroFeed := "0x" + strings.Repeat("00", 32)
	wrongDec := "0x" + hex.EncodeToString(gmxUintWord(6))
	zeroRound := "0x" + hex.EncodeToString(encodeGMXRound(big.NewInt(7), big.NewInt(0), fresh, fresh, big.NewInt(7)))
	negRound := "0x" + hex.EncodeToString(encodeGMXRound(big.NewInt(7), big.NewInt(-5), fresh, fresh, big.NewInt(7)))
	staleRound := "0x" + hex.EncodeToString(encodeGMXRound(big.NewInt(7), big.NewInt(1686_00000000), fresh, big.NewInt(now.Add(-25*time.Hour).Unix()), big.NewInt(7)))

	for _, tc := range []struct {
		name string
		cfg  mockFeed
	}{
		{"stale head", mockFeed{blockTime: now.Add(-5 * time.Minute), feedHex: feedWord, codeHex: "0x6080", decHex: decWord, roundHex: okRound}},
		{"zero feed", mockFeed{blockTime: now.Add(-10 * time.Second), feedHex: zeroFeed, codeHex: "0x6080", decHex: decWord, roundHex: okRound}},
		{"dirty feed upper bytes", mockFeed{blockTime: now.Add(-10 * time.Second), feedHex: dirtyFeed, codeHex: "0x6080", decHex: decWord, roundHex: okRound}},
		{"empty feed code", mockFeed{blockTime: now.Add(-10 * time.Second), feedHex: feedWord, codeHex: "0x", decHex: decWord, roundHex: okRound}},
		{"wrong decimals", mockFeed{blockTime: now.Add(-10 * time.Second), feedHex: feedWord, codeHex: "0x6080", decHex: wrongDec, roundHex: okRound}},
		{"zero answer", mockFeed{blockTime: now.Add(-10 * time.Second), feedHex: feedWord, codeHex: "0x6080", decHex: decWord, roundHex: zeroRound}},
		{"negative answer", mockFeed{blockTime: now.Add(-10 * time.Second), feedHex: feedWord, codeHex: "0x6080", decHex: decWord, roundHex: negRound}},
		{"stale answer", mockFeed{blockTime: now.Add(-10 * time.Second), feedHex: feedWord, codeHex: "0x6080", decHex: decWord, roundHex: staleRound}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, _, err := run(t, tc.cfg); err == nil {
				t.Fatalf("%s: unexpectedly succeeded with %v", tc.name, got)
			}
		})
	}
}
