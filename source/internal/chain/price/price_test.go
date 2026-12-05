package price

import (
	"bytes"
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"golang.org/x/crypto/sha3"
)

// fakeFeed answers the calls of one AggregatorV3Interface feed at one pinned block.
type fakeFeed struct {
	code        []byte
	codeErr     error
	decimals    []byte
	description []byte
	round       []*big.Int // roundId, answer, startedAt, updatedAt, answeredInRound
	failOn      []byte     // the selector whose call fails as a transport error would
	calls       [][]byte
}

var errTransport = errors.New("transport: connection reset")

func (f *fakeFeed) Code(context.Context, core.Address) ([]byte, error) { return f.code, f.codeErr }

func (f *fakeFeed) CallContract(_ context.Context, _ core.Address, data []byte) ([]byte, error) {
	f.calls = append(f.calls, append([]byte(nil), data...))
	if bytes.Equal(data, f.failOn) {
		return nil, errTransport
	}
	switch {
	case bytes.Equal(data, selectorDecimals):
		return f.decimals, nil
	case bytes.Equal(data, selectorDescription):
		return f.description, nil
	case bytes.Equal(data, selectorLatestRoundData):
		return encodeWords(f.round...), nil
	}
	return nil, errors.New("unexpected call")
}

func encodeWords(vals ...*big.Int) []byte {
	var out []byte
	for _, v := range vals {
		w := make([]byte, 32)
		if v.Sign() < 0 {
			v = new(big.Int).Add(v, new(big.Int).Lsh(big.NewInt(1), 256))
		}
		v.FillBytes(w)
		out = append(out, w...)
	}
	return out
}

func encodeString(s string) []byte {
	out := encodeWords(big.NewInt(32), big.NewInt(int64(len(s))))
	pad := make([]byte, (len(s)+31)/32*32)
	copy(pad, s)
	return append(out, pad...)
}

var block = Block{Number: 9_000, Hash: "0x01", Time: time.Unix(1_800_000_000, 0).UTC()}

// usd8 is a dollar price with 8 decimals.
func usd8(dollars, cents int64) *big.Int {
	return big.NewInt(dollars*100_000_000 + cents*1_000_000)
}

func ago(d time.Duration) *big.Int { return big.NewInt(block.Time.Add(-d).Unix()) }

func goodFeed() *fakeFeed {
	updated := ago(10 * time.Minute)
	return &fakeFeed{
		code: []byte{0x60}, decimals: encodeWords(big.NewInt(8)), description: encodeString("ETH / USD"),
		round: []*big.Int{big.NewInt(42), usd8(3000, 0), updated, updated, big.NewInt(42)},
	}
}

var pin = registry.PriceFeed{
	Address: core.Address{0x5f, 0x4e}, Decimals: 8, Description: "ETH / USD", Heartbeat: time.Hour,
}

func TestReadValidRound(t *testing.T) {
	ff := goodFeed()
	q, err := Read(context.Background(), ff, pin, block)
	if err != nil {
		t.Fatal(err)
	}
	if q.Answer.Cmp(usd8(3000, 0)) != 0 || q.RoundID.Int64() != 42 || q.Decimals != 8 || q.Feed != pin.Address ||
		q.Description != "ETH / USD" || !q.UpdatedAt.Equal(block.Time.Add(-10*time.Minute)) || q.Block != block {
		t.Fatalf("quote %+v", q)
	}
	if len(ff.calls) != 3 {
		t.Fatalf("%d calls", len(ff.calls))
	}
}

// Each rejection of the strict rule, one change at a time from a valid round.
func TestReadRefusals(t *testing.T) {
	cases := map[string]struct {
		mutate func(*fakeFeed)
		want   error
	}{
		"no code":                 {func(f *fakeFeed) { f.code = nil }, ErrFeedMissing},
		"wrong decimals":          {func(f *fakeFeed) { f.decimals = encodeWords(big.NewInt(18)) }, ErrFeedMismatch},
		"decimals not one word":   {func(f *fakeFeed) { f.decimals = append(encodeWords(big.NewInt(8)), 0) }, ErrFeedMismatch},
		"wrong description":       {func(f *fakeFeed) { f.description = encodeString("BTC / USD") }, ErrFeedMismatch},
		"description not ABI":     {func(f *fakeFeed) { f.description = []byte("ETH / USD") }, ErrFeedMismatch},
		"overlong description":    {func(f *fakeFeed) { f.description = encodeString(string(make([]byte, 65))) }, ErrFeedMismatch},
		"zero answer":             {func(f *fakeFeed) { f.round[1] = big.NewInt(0) }, ErrBadRound},
		"negative answer":         {func(f *fakeFeed) { f.round[1] = big.NewInt(-1) }, ErrBadRound},
		"zero round":              {func(f *fakeFeed) { f.round[0] = big.NewInt(0) }, ErrBadRound},
		"answered in older round": {func(f *fakeFeed) { f.round[4] = big.NewInt(41) }, ErrBadRound},
		"never updated":           {func(f *fakeFeed) { f.round[3] = big.NewInt(0) }, ErrBadRound},
		"updatedAt past int64":    {func(f *fakeFeed) { f.round[3] = new(big.Int).Lsh(big.NewInt(1), 63) }, ErrBadRound},
		"stale past heartbeat":    {func(f *fakeFeed) { f.round[3] = ago(time.Hour + time.Second) }, ErrStale},
		"future past skew":        {func(f *fakeFeed) { f.round[3] = ago(-61 * time.Second) }, ErrFuture},
		"below one dollar":        {func(f *fakeFeed) { f.round[1] = big.NewInt(99_999_999) }, ErrOutOfRange},
		"above a million":         {func(f *fakeFeed) { f.round[1] = usd8(1_000_000, 1) }, ErrOutOfRange},
		"short round data":        {func(f *fakeFeed) { f.round = f.round[:4] }, ErrBadRound},
		"code read error":         {func(f *fakeFeed) { f.codeErr = errTransport }, errTransport},
		"decimals read error":     {func(f *fakeFeed) { f.failOn = selectorDecimals }, errTransport},
		"description read error":  {func(f *fakeFeed) { f.failOn = selectorDescription }, errTransport},
		"round read error":        {func(f *fakeFeed) { f.failOn = selectorLatestRoundData }, errTransport},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ff := goodFeed()
			tc.mutate(ff)
			if q, err := Read(context.Background(), ff, pin, block); !errors.Is(err, tc.want) {
				t.Fatalf("got %+v, %v; want %v", q, err, tc.want)
			}
		})
	}
}

// The edges of the window: a round exactly one heartbeat old, a round up to the skew after
// the block, and the bounds themselves are usable.
func TestReadAcceptsTheEdges(t *testing.T) {
	for name, mutate := range map[string]func(*fakeFeed){
		"exactly one heartbeat old": func(f *fakeFeed) { f.round[3] = ago(time.Hour) },
		"skew after the block":      func(f *fakeFeed) { f.round[3] = ago(-60 * time.Second) },
		"answered in a later round": func(f *fakeFeed) { f.round[4] = big.NewInt(43) },
		"one dollar":                func(f *fakeFeed) { f.round[1] = usd8(1, 0) },
		"a million dollars":         func(f *fakeFeed) { f.round[1] = usd8(1_000_000, 0) },
	} {
		t.Run(name, func(t *testing.T) {
			ff := goodFeed()
			mutate(ff)
			if _, err := Read(context.Background(), ff, pin, block); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A pin that is not a usable feed reads nothing.
func TestReadRefusesAnIncompletePin(t *testing.T) {
	for name, f := range map[string]registry.PriceFeed{
		"zero address":   {Decimals: 8, Description: "ETH / USD", Heartbeat: time.Hour},
		"no decimals":    {Address: pin.Address, Description: "ETH / USD", Heartbeat: time.Hour},
		"no description": {Address: pin.Address, Decimals: 8, Heartbeat: time.Hour},
		"no heartbeat":   {Address: pin.Address, Decimals: 8, Description: "ETH / USD"},
	} {
		ff := goodFeed()
		if _, err := Read(context.Background(), ff, f, block); !errors.Is(err, ErrNoFeed) || len(ff.calls) != 0 {
			t.Errorf("%s: %v after %d calls", name, err, len(ff.calls))
		}
	}
}

func TestUSDToWeiRoundsDown(t *testing.T) {
	q := Quote{Answer: usd8(2500, 0), Decimals: 8}
	for _, tc := range []struct {
		usd   int64
		scale uint8
		want  string
	}{
		{2500_00, 2, "1000000000000000000"},
		{1, 2, "4000000000000"},
		{12_34, 2, "4936000000000000"},
		// 50 dollars at 18 decimals, as a typed amount of ETH reads it.
		{50, 0, "20000000000000000"},
	} {
		got, err := USDToWei(big.NewInt(tc.usd), tc.scale, q)
		if err != nil || got.String() != tc.want {
			t.Errorf("%d at scale %d: %v %v, want %s", tc.usd, tc.scale, got, err, tc.want)
		}
	}

	// $50.00 at $3,000.00 per ETH is 1/60 ETH, rounded down to the wei.
	q = Quote{Answer: usd8(3000, 0), Decimals: 8}
	fifty := new(big.Int).Mul(big.NewInt(50), pow10(18))
	wei, err := USDToWei(fifty, 18, q)
	if err != nil || wei.String() != "16666666666666666" {
		t.Fatalf("$50 at $3000: %v %v", wei, err)
	}
	// The wei are never worth more than the dollars, and one more wei would be.
	worth := func(w *big.Int) *big.Int {
		v := new(big.Int).Mul(w, q.Answer)
		return v.Mul(v, pow10(18)).Quo(v, pow10(18+8))
	}
	if worth(wei).Cmp(fifty) > 0 || worth(new(big.Int).Add(wei, big.NewInt(1))).Cmp(fifty) <= 0 {
		t.Fatalf("%s wei is not the largest amount within $50", wei)
	}

	// A cent at an odd price: 10^26 / 23456789123400 = 4263158076492 remainder 7589172887200.
	if got, err := USDToWei(big.NewInt(1), 2, Quote{Answer: big.NewInt(234567891234), Decimals: 8}); err != nil || got.String() != "4263158076492" {
		t.Fatalf("a cent at $2345.67891234: %v %v", got, err)
	}

	for name, tc := range map[string]struct {
		usd  *big.Int
		q    Quote
		want error
	}{
		"zero dollars":         {big.NewInt(0), q, ErrTooSmall},
		"no dollars":           {nil, q, ErrTooSmall},
		"converts to zero wei": {big.NewInt(1), Quote{Answer: new(big.Int).Lsh(big.NewInt(1), 200), Decimals: 0}, ErrTooSmall},
		"no answer":            {big.NewInt(1), Quote{Decimals: 8}, ErrBadRound},
		"past uint256":         {new(big.Int).Lsh(big.NewInt(1), 300), q, ErrOutOfRange},
	} {
		if _, err := USDToWei(tc.usd, 2, tc.q); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
}

func TestSelectorsMatchTheirSignatures(t *testing.T) {
	for sig, sel := range map[string][]byte{
		"decimals()": selectorDecimals, "description()": selectorDescription, "latestRoundData()": selectorLatestRoundData,
	} {
		h := sha3.NewLegacyKeccak256()
		h.Write([]byte(sig))
		if got := h.Sum(nil)[:4]; !bytes.Equal(got, sel) {
			t.Errorf("%s = %x, want %x", sig, sel, got)
		}
	}
}

func TestFormatUSD(t *testing.T) {
	for in, want := range map[string]string{
		"0": "$0.00", "0.05": "$0.05", "0.5": "$0.50", "5": "$5.00", "12.34": "$12.34", "1234.56": "$1,234.56",
		"1000000": "$1,000,000.00", "2345.67891234": "$2,345.67891234", "50.100": "$50.10", "007": "$7.00",
	} {
		if got := FormatUSD(in); got != want {
			t.Errorf("FormatUSD(%q) = %q, want %q", in, got, want)
		}
	}
}
