package app

import (
	"context"
	"math/big"
	"strings"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/morpho"
	"accesslayer/internal/store"
)

func w(vals ...int64) []byte {
	out := []byte{}
	for _, v := range vals {
		out = append(out, morpho.UintWord(big.NewInt(v))...)
	}
	return out
}

func bigWord(v *big.Int) []byte { return morpho.UintWord(v) }

// The effect check refuses a batch that leaves an allowance, spends another amount, or
// ends a borrow under the 1.10 health factor.
func TestMorphoCheckEffects(t *testing.T) {
	v, _ := morpho.VaultByKey("optimex-usdc")
	dep := morphoPlan{action: "vault_deposit", vault: &v, token: v.Asset, target: v.Address, amount: big.NewInt(5_000_000)}
	before := [][]byte{w(10_000_000), w(0), w(0)}
	good := [][]byte{w(5_000_000), w(0), w(4_999)}
	if text, err := morphoCheckEffects(dep, before, good); err != nil || !strings.Contains(text, "Deposit 5 USDC") {
		t.Fatalf("good deposit: %q %v", text, err)
	}
	if _, err := morphoCheckEffects(dep, before, [][]byte{w(5_000_000), w(1), w(4_999)}); err == nil {
		t.Error("a leftover allowance was accepted")
	}
	if _, err := morphoCheckEffects(dep, before, [][]byte{w(4_000_000), w(0), w(4_999)}); err == nil {
		t.Error("spending more than reviewed was accepted")
	}

	m, _ := morpho.MarketByKey("weth-usdc")
	price, _ := new(big.Int).SetString("1624050000000000000000000000", 10) // 1624.05 USDC per WETH, scaled 1e36*1e6/1e18
	coll, _ := new(big.Int).SetString("10000000000000000", 10)             // 0.01 WETH
	borrow := func(amount int64) error {
		p := morphoPlan{action: "borrow", market: &m, token: m.Loan, target: morpho.Blue, amount: big.NewInt(amount)}
		pos := func(borrowShares int64) []byte { return append(w(0, borrowShares), bigWord(coll)...) }
		mkt := func(borrowAssets int64) []byte {
			return w(20_000_000, 20_000_000_000_000, borrowAssets, borrowAssets*1_000_000, 0, 0)
		}
		b := [][]byte{w(0), w(0), pos(0), mkt(0), bigWord(price)}
		a := [][]byte{w(amount), w(0), pos(amount * 1_000_000), mkt(amount), bigWord(price)}
		_, err := morphoCheckEffects(p, b, a)
		return err
	}
	if err := borrow(12_000_000); err != nil { // health 1.16
		t.Fatalf("a healthy borrow was refused: %v", err)
	}
	if err := borrow(13_000_000); !isAPIError(err, "health_too_low") { // health 1.07
		t.Fatalf("a borrow under 1.10 was not refused: %v", err)
	}
}

// An own vault resolves by its key or by the name the user gave it.
func TestMorphoOwnVaultResolvesByName(t *testing.T) {
	h := newTestHarness(t)
	ctx := context.Background()
	owner := core.Address{19: 0x42}
	addr := core.Address{19: 0x77}
	if err := h.store.AddMorphoVault(ctx, store.MorphoVault{Address: addr.Checksum(), Owner: owner.Checksum(), Key: "my-orion", Name: "ORION", Symbol: "mvUSDC",
		Asset: morpho.USDC.Checksum(), Operation: "op1", CreatedMs: 1}); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.api.morphoVaultByKey(ctx, owner, "ORION"); ok {
		t.Fatal("a pending vault resolved")
	}
	if err := h.store.SetMorphoVaultStatus(ctx, "op1", "confirmed"); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"ORION", "orion", "my-orion", "My-Orion"} {
		if v, ok := h.api.morphoVaultByKey(ctx, owner, key); !ok || v.Address != addr || !v.Own {
			t.Errorf("%q did not resolve: %+v %v", key, v, ok)
		}
	}
	if _, ok := h.api.morphoVaultByKey(ctx, owner, "optimex-usdc"); !ok {
		t.Error("a pinned vault did not resolve")
	}
}
