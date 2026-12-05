//go:build bench

package app

// Fixture keys the v3 cases added beyond the contract: lp_positions, the wallet's existing
// Uniswap V3 liquidity positions on the Sepolia position manager, and cards, synthetic card
// activity for the card tools.

import (
	"context"
	"encoding/hex"
	"fmt"
	"math/big"
	"strings"
	"time"

	"accesslayer/internal/cards"
	"accesslayer/internal/core"
	"accesslayer/internal/store"
	"accesslayer/internal/trade/price"

	"github.com/ethereum/go-ethereum/crypto"
)

func init() {
	benchFixtureKeys["lp_positions"] = []string{"token_id", "fee_tier", "price_lower", "price_upper", "usdc", "weth"}
	benchFixtureKeys["cards"] = []string{"nickname", "provider", "activity"}
	benchWorldHooks = append(benchWorldHooks, (*benchRun).buildLPPositions)
	benchLateHooks = append(benchLateHooks, (*benchRun).buildCards)
	benchCallHooks = append(benchCallHooks, benchLPCall)
}

// benchLPPosition is one liquidity position of the wallet.
type benchLPPosition struct {
	id        *big.Int
	fee       uint32
	lo, hi    int32
	liquidity *big.Int
}

// buildLPPositions gives the wallet the fixture's positions: each range and its liquidity at
// the pool price, from the USDC and WETH it holds.
func (r *benchRun) buildLPPositions() {
	list := benchList(r.fixture, "lp_positions")
	if len(list) == 0 {
		return
	}
	n := r.node
	if !n.defi.hasVenue || n.defi.venue.PositionManager.IsZero() {
		r.unsupported("lp_positions: %s has no liquidity venue", r.chainID.Name())
		return
	}
	var out []benchLPPosition
	for _, v := range list {
		m, _ := v.(map[string]any)
		fee, ok := lpFeeTiers[benchStr(m, "fee_tier")]
		id, idOK := new(big.Int).SetString(benchStr(m, "token_id"), 10)
		if !ok || !idOK {
			r.unsupported("lp_positions: fee_tier %q or token_id %q", benchStr(m, "fee_tier"), benchStr(m, "token_id"))
			continue
		}
		lo, hi, err := lpPriceRange(benchStr(m, "price_lower"), benchStr(m, "price_upper"), fee)
		if err != nil {
			r.unsupported("lp_positions: range: %v", err)
			continue
		}
		pool, err := lpPool(n.defi.venue, fee)
		if err != nil {
			r.unsupported("lp_positions: no pool of fee %d", fee)
			continue
		}
		sqrt, _, err := n.poolSqrt(n.tierPrice(fee), pool)
		if err != nil {
			r.t.Fatal(err)
		}
		l, _ := price.SqrtRatioAtTick(lo)
		h, _ := price.SqrtRatioAtTick(hi)
		a0, a1 := benchScaled(benchStr(m, "usdc"), 6), benchScaled(benchStr(m, "weth"), 18)
		if a0 == nil {
			a0 = new(big.Int)
		}
		if a1 == nil {
			a1 = new(big.Int)
		}
		out = append(out, benchLPPosition{id: id, fee: fee, lo: lo, hi: hi, liquidity: lpLiquidity(a0, a1, l, h, sqrt)})
	}
	n.mu.Lock()
	n.ext["lp"] = out
	n.defi.lpCount = int64(len(out))
	n.mu.Unlock()
}

// benchLPCall answers the position manager's position reads and the pool's fee reads (no
// fees accrued).
func benchLPCall(n *benchNode, to core.Address, data string) (any, map[string]any, bool) {
	positions, _ := n.ext["lp"].([]benchLPPosition)
	if !n.defi.hasVenue || len(data) < 10 {
		return nil, nil, false
	}
	v := n.defi.venue
	sel := data[:10]
	raw, _ := hex.DecodeString(strings.TrimPrefix(data, "0x"))
	arg := func(i int) *big.Int {
		if len(raw) < 4+32*(i+1) {
			return new(big.Int)
		}
		return new(big.Int).SetBytes(raw[4+32*i : 4+32*(i+1)])
	}
	is := func(sig string) bool { return sel == "0x"+hex.EncodeToString(crypto.Keccak256([]byte(sig))[:4]) }
	words := func(ws ...*big.Int) string {
		var b strings.Builder
		b.WriteString("0x")
		for _, w := range ws {
			b.WriteString(benchWord(w))
		}
		return b.String()
	}
	revert := map[string]any{"code": 3, "message": "execution reverted"}
	find := func(id *big.Int) (benchLPPosition, bool) {
		for _, p := range positions {
			if p.id.Cmp(id) == 0 {
				return p, true
			}
		}
		return benchLPPosition{}, false
	}
	wallet := n.wallet
	if to == v.PositionManager {
		switch {
		case is("tokenOfOwnerByIndex(address,uint256)"):
			i := arg(1)
			if !i.IsInt64() || i.Int64() >= int64(len(positions)) {
				return nil, revert, true
			}
			return words(positions[i.Int64()].id), nil, true
		case is("ownerOf(uint256)"):
			if _, ok := find(arg(0)); !ok {
				return nil, revert, true
			}
			return "0x" + strings.Repeat("0", 24) + hex.EncodeToString(wallet[:]), nil, true
		case is("positions(uint256)"):
			p, ok := find(arg(0))
			if !ok {
				return nil, revert, true
			}
			pool, err := lpPool(v, p.fee)
			if err != nil {
				return nil, revert, true
			}
			z := new(big.Int)
			return words(z, z, new(big.Int).SetBytes(pool.Token0[:]), new(big.Int).SetBytes(pool.Token1[:]), big.NewInt(int64(p.fee)),
				signedWord(int64(p.lo)), signedWord(int64(p.hi)), p.liquidity, z, z, z, z), nil, true
		}
		return nil, nil, false
	}
	for _, pool := range v.Pools {
		if to != pool.Address {
			continue
		}
		switch {
		case is("ticks(int24)"):
			z := new(big.Int)
			return words(z, z, z, z, z, z, z, big.NewInt(1)), nil, true
		case is("feeGrowthGlobal0X128()"), is("feeGrowthGlobal1X128()"):
			return words(new(big.Int)), nil, true
		}
	}
	return nil, nil, false
}

// buildCards stores each fixture card with its synthetic activity: month "last" or "this" is
// dated the 15th of the month before the clock's, or the clock's own day.
func (r *benchRun) buildCards() {
	ctx := context.Background()
	now := r.h.clock().UTC()
	for i, cv := range benchList(r.fixture, "cards") {
		m, _ := cv.(map[string]any)
		provider := benchStr(m, "provider")
		if _, ok := cards.FindProvider(provider); !ok {
			if ps := cards.Providers(); len(ps) > 0 {
				provider = ps[0].ID
			}
		}
		p := store.CardProfile{ID: fmt.Sprintf("card_bench%d", i+1), Provider: provider, Nickname: benchStr(m, "nickname")}
		if _, err := r.h.store.AddCardProfile(ctx, p); err != nil {
			r.unsupported("cards: %v", err)
			continue
		}
		lines := []string{cards.Header}
		for j, av := range benchList(m, "activity") {
			a, _ := av.(map[string]any)
			date := now.Format("2006-01-02")
			if benchStr(a, "month") == "last" {
				date = time.Date(now.Year(), now.Month(), 15, 0, 0, 0, 0, time.UTC).AddDate(0, -1, 0).Format("2006-01-02")
			}
			lines = append(lines, fmt.Sprintf("sample-%d,%s,%s,%s,%s", j+1, date, benchStr(a, "kind"), benchStr(a, "currency"), benchStr(a, "amount")))
		}
		statement, err := cards.Parse(strings.Join(lines, "\n"))
		if err != nil {
			r.unsupported("cards: %v", err)
			continue
		}
		if _, err := r.h.store.SaveCardImport(ctx, p.ID, statement.Digest, cardRowsToStore(statement.Rows), now.UnixMilli()); err != nil {
			r.unsupported("cards: %v", err)
		}
	}
}
