// Package price reads a Chainlink AggregatorV3Interface ETH/USD feed and converts a US
// dollar amount to wei.
//
// The package does no I/O of its own. The caller passes a Caller that runs read-only calls
// pinned to one header-verified block (read.ReadPass), so a quote needs no new egress
// destination. The arithmetic is integer only, and a quote is valid for its block alone.
package price

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
)

// The selectors of AggregatorV3Interface that a read calls.
var (
	selectorDecimals        = []byte{0x31, 0x3c, 0xe5, 0x67} // decimals()
	selectorDescription     = []byte{0x72, 0x84, 0xe4, 0x16} // description()
	selectorLatestRoundData = []byte{0xfe, 0xaf, 0x96, 0x8c} // latestRoundData()
)

// Sanity bounds of an ETH/USD answer, in whole dollars. An answer outside them comes from a
// broken or wrong feed, not from the market.
const (
	minUSDPerETH = 1
	maxUSDPerETH = 1_000_000
)

// maxFutureSkew is how far a round's updatedAt may lie after the pinned block's timestamp.
const maxFutureSkew = 60 * time.Second

// maxDescription bounds the description() string a read accepts.
const maxDescription = 64

var (
	// ErrNoFeed means the pin is not a usable feed.
	ErrNoFeed = errors.New("price: no ETH/USD feed")
	// ErrFeedMissing means the feed address has no code at the pinned block.
	ErrFeedMissing = errors.New("price: feed contract not found")
	// ErrFeedMismatch means decimals() or description() differ from the pin.
	ErrFeedMismatch = errors.New("price: feed does not match its pin")
	// ErrBadRound means latestRoundData() returned an unusable round.
	ErrBadRound = errors.New("price: feed returned an invalid round")
	// ErrStale means the round is older than the feed's heartbeat at the pinned block.
	ErrStale = errors.New("price: feed answer is older than its heartbeat")
	// ErrFuture means the round is newer than the pinned block allows.
	ErrFuture = errors.New("price: feed answer is newer than the block")
	// ErrOutOfRange means the answer is outside the sanity bounds.
	ErrOutOfRange = errors.New("price: feed answer is out of range")
	// ErrTooSmall means the dollar amount converts to zero wei.
	ErrTooSmall = errors.New("price: amount converts to zero wei")
)

// Caller runs read-only calls pinned to one verified block. *read.ReadPass satisfies it.
type Caller interface {
	Code(ctx context.Context, account core.Address) ([]byte, error)
	CallContract(ctx context.Context, to core.Address, data []byte) ([]byte, error)
}

// Block is the header-verified block that a read is pinned to.
type Block struct {
	Number uint64
	Hash   string
	Time   time.Time
}

// Quote is one ETH/USD answer read at a pinned block.
type Quote struct {
	Feed        core.Address
	Description string
	RoundID     *big.Int
	// Answer is US dollars per ETH, scaled by 10^Decimals.
	Answer    *big.Int
	Decimals  uint8
	UpdatedAt time.Time
	Block     Block
}

// Read checks the feed f at the pinned block b and returns its latest round. Every check
// fails closed: the feed has code and reports the pinned decimals and description, the
// round is answered (answer > 0, answeredInRound >= roundId, updatedAt set), updatedAt lies
// within the heartbeat before the block's timestamp and at most maxFutureSkew after it, and
// the answer is within the sanity bounds.
func Read(ctx context.Context, c Caller, f registry.PriceFeed, b Block) (Quote, error) {
	if f.Address.IsZero() || f.Decimals == 0 || f.Description == "" || f.Heartbeat <= 0 {
		return Quote{}, ErrNoFeed
	}
	code, err := c.Code(ctx, f.Address)
	if err != nil {
		return Quote{}, err
	}
	if len(code) == 0 {
		return Quote{}, fmt.Errorf("%w at %s", ErrFeedMissing, f.Address.Checksum())
	}
	out, err := c.CallContract(ctx, f.Address, selectorDecimals)
	if err != nil {
		return Quote{}, fmt.Errorf("decimals(): %w", err)
	}
	if len(out) != 32 || new(big.Int).SetBytes(out).Cmp(big.NewInt(int64(f.Decimals))) != 0 {
		return Quote{}, fmt.Errorf("%w: decimals", ErrFeedMismatch)
	}
	out, err = c.CallContract(ctx, f.Address, selectorDescription)
	if err != nil {
		return Quote{}, fmt.Errorf("description(): %w", err)
	}
	if desc, err := abiString(out); err != nil || desc != f.Description {
		return Quote{}, fmt.Errorf("%w: description", ErrFeedMismatch)
	}
	out, err = c.CallContract(ctx, f.Address, selectorLatestRoundData)
	if err != nil {
		return Quote{}, fmt.Errorf("latestRoundData(): %w", err)
	}
	if len(out) != 5*32 {
		return Quote{}, fmt.Errorf("%w: %d bytes", ErrBadRound, len(out))
	}
	round, answer, updated, answeredIn := uintWord(out, 0), intWord(out, 1), uintWord(out, 3), uintWord(out, 4)
	if round.Sign() == 0 || answer.Sign() <= 0 || updated.Sign() == 0 || !updated.IsInt64() || answeredIn.Cmp(round) < 0 {
		return Quote{}, ErrBadRound
	}
	q := Quote{
		Feed: f.Address, Description: f.Description, RoundID: round, Answer: answer, Decimals: f.Decimals,
		UpdatedAt: time.Unix(updated.Int64(), 0).UTC(), Block: b,
	}
	if q.UpdatedAt.After(b.Time.Add(maxFutureSkew)) {
		return Quote{}, ErrFuture
	}
	if b.Time.Sub(q.UpdatedAt) > f.Heartbeat {
		return Quote{}, fmt.Errorf("%w: updated %s before block %d", ErrStale, b.Time.Sub(q.UpdatedAt), b.Number)
	}
	scale := pow10(int(f.Decimals))
	low := new(big.Int).Mul(big.NewInt(minUSDPerETH), scale)
	high := new(big.Int).Mul(big.NewInt(maxUSDPerETH), scale)
	if answer.Cmp(low) < 0 || answer.Cmp(high) > 0 {
		return Quote{}, ErrOutOfRange
	}
	return q, nil
}

// USDToWei converts usd, an amount of US dollars in units of 10^-scale dollars, to wei at the
// quote's answer. It rounds down, so the wei are never worth more than usd at that answer:
//
//	wei = usd * 10^(18 + q.Decimals) / (q.Answer * 10^scale)
func USDToWei(usd *big.Int, scale uint8, q Quote) (*big.Int, error) {
	if usd == nil || usd.Sign() <= 0 {
		return nil, ErrTooSmall
	}
	if q.Answer == nil || q.Answer.Sign() <= 0 {
		return nil, ErrBadRound
	}
	num := new(big.Int).Mul(usd, pow10(18+int(q.Decimals)))
	den := new(big.Int).Mul(q.Answer, pow10(int(scale)))
	wei := num.Quo(num, den)
	if wei.Sign() == 0 {
		return nil, ErrTooSmall
	}
	if wei.BitLen() > 256 {
		return nil, ErrOutOfRange
	}
	return wei, nil
}

// FormatUSD writes a non-negative decimal amount of US dollars as "$1,234.56": the whole
// dollars grouped by thousands, and at least two decimals with no trailing zero after them.
func FormatUSD(decimal string) string {
	whole, frac, _ := strings.Cut(decimal, ".")
	frac = strings.TrimRight(frac, "0")
	for len(frac) < 2 {
		frac += "0"
	}
	whole = strings.TrimLeft(whole, "0")
	if whole == "" {
		whole = "0"
	}
	var b strings.Builder
	for i, r := range whole {
		if i > 0 && (len(whole)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	return "$" + b.String() + "." + frac
}

func pow10(n int) *big.Int {
	return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(n)), nil)
}

// uintWord reads word i of data, which the caller has checked is long enough.
func uintWord(data []byte, i int) *big.Int {
	return new(big.Int).SetBytes(data[i*32 : (i+1)*32])
}

// intWord reads word i of data as a two's-complement int256.
func intWord(data []byte, i int) *big.Int {
	v := uintWord(data, i)
	if v.Bit(255) == 1 {
		v.Sub(v, new(big.Int).Lsh(big.NewInt(1), 256))
	}
	return v
}

// abiString decodes one ABI-encoded string return value of at most maxDescription bytes.
func abiString(data []byte) (string, error) {
	if len(data) < 64 || uintWord(data, 0).Cmp(big.NewInt(32)) != 0 {
		return "", ErrFeedMismatch
	}
	n := uintWord(data, 1)
	if !n.IsInt64() || n.Int64() > maxDescription || 64+int(n.Int64()) > len(data) {
		return "", ErrFeedMismatch
	}
	return string(data[64 : 64+int(n.Int64())]), nil
}
