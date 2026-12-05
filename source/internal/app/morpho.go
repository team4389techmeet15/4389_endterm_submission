package app

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"math/big"
	"strings"
	"sync"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/core"
	"accesslayer/internal/morpho"

	"github.com/ethereum/go-ethereum/crypto"
)

// Morpho reads (DA-100): pinned markets and vaults, the wallet's positions and their
// health. Every read is at one verified block through the active Sepolia profile.

const venueMorpho = "morpho"

// MorphoMarketView is one pinned market at a block.
type MorphoMarketView struct {
	Key             string `json:"key"`
	Name            string `json:"name"`
	LoanAsset       string `json:"loanAsset"`
	CollateralAsset string `json:"collateralAsset"`
	SupplyAssets    string `json:"supplyAssets"`
	BorrowAssets    string `json:"borrowAssets"`
	Liquidity       string `json:"liquidity"`
	UtilizationPct  string `json:"utilizationPct"`
	BorrowAPYPct    string `json:"borrowApyPct"`
	SupplyAPYPct    string `json:"supplyApyPct"`
	LLTVPct         string `json:"lltvPct"`
	OraclePrice     string `json:"oraclePrice"` // loan units per collateral token
	// Position of the wallet.
	Supplied         string `json:"supplied"`
	Borrowed         string `json:"borrowed"`
	Collateral       string `json:"collateral"`
	HealthFactor     string `json:"healthFactor,omitempty"`
	LiquidationAt    string `json:"liquidationPrice,omitempty"`
	MaxBorrowExtra   string `json:"maxBorrowMore"`
	loanDec, collDec uint8
}

// MorphoVaultView is one pinned vault at a block.
type MorphoVaultView struct {
	Key         string `json:"key"`
	Name        string `json:"name"`
	Address     string `json:"address"`
	Asset       string `json:"asset"`
	TotalAssets string `json:"totalAssets"`
	APYPct      string `json:"apyPct"`
	FeePct      string `json:"feePct"`
	Curator     string `json:"curator"`
	TimelockSec uint64 `json:"timelockSec"`
	Markets     int    `json:"markets"`
	// Position of the wallet.
	Shares      string `json:"shares"`
	Value       string `json:"value"`
	CanWithdraw string `json:"canWithdraw"`
	Version     int    `json:"version"`
	Own         bool   `json:"own"`
	// Allocation of an own vault, market by market.
	Allocations  []MorphoAllocationView `json:"allocations,omitempty"`
	FeeRecipient string                 `json:"feeRecipient,omitempty"`
	dec          uint8
}

// MorphoAllocationView is one market of a vault: its cap, the vault's supply, and a
// pending cap with the time it can be accepted.
type MorphoAllocationView struct {
	Market       string `json:"market"`
	Cap          string `json:"cap"`
	Supplied     string `json:"supplied"`
	PendingCap   string `json:"pendingCap,omitempty"`
	PendingAtSec uint64 `json:"pendingAtSec,omitempty"`
	InQueue      bool   `json:"inQueue"`
}

// MorphoView is everything the Morpho screens and chat read at one block.
type MorphoView struct {
	Block   uint64             `json:"block"`
	Markets []MorphoMarketView `json:"markets"`
	Vaults  []MorphoVaultView  `json:"vaults"`
	// Creatable are markets of the creation space that do not exist yet.
	Creatable []string `json:"creatable"`
}

type morphoMarketState struct {
	SupplyAssets, SupplyShares, BorrowAssets, BorrowShares, LastUpdate, Fee *big.Int
}

type morphoPosition struct {
	SupplyShares, BorrowShares, Collateral *big.Int
}

func morphoRead(ctx context.Context, p *read.ReadPass, to core.Address, data []byte, words int) ([]*big.Int, error) {
	out, err := p.CallContract(ctx, to, data)
	if err != nil {
		return nil, err
	}
	if len(out) < words*32 {
		return nil, fmt.Errorf("morpho: short return from %s", to.Checksum())
	}
	ws := make([]*big.Int, words)
	for i := range ws {
		ws[i] = new(big.Int).SetBytes(out[i*32 : (i+1)*32])
	}
	return ws, nil
}

func readMorphoMarket(ctx context.Context, p *read.ReadPass, id [32]byte) (morphoMarketState, error) {
	w, err := morphoRead(ctx, p, morpho.Blue, morpho.Call(morpho.SelMarket, morpho.IDWord(id)), 6)
	if err != nil {
		return morphoMarketState{}, err
	}
	return morphoMarketState{w[0], w[1], w[2], w[3], w[4], w[5]}, nil
}

func readMorphoPosition(ctx context.Context, p *read.ReadPass, id [32]byte, owner core.Address) (morphoPosition, error) {
	w, err := morphoRead(ctx, p, morpho.Blue, morpho.Call(morpho.SelPosition, morpho.IDWord(id), morpho.AddrWord(owner)), 3)
	if err != nil {
		return morphoPosition{}, err
	}
	return morphoPosition{w[0], w[1], w[2]}, nil
}

// verifyMorphoMarket checks the pinned params are the market Morpho Blue knows by its ID.
func verifyMorphoMarket(ctx context.Context, p *read.ReadPass, m morpho.Market) error {
	id := m.Params.ID()
	out, err := p.CallContract(ctx, morpho.Blue, morpho.Call(morpho.SelIDToParams, morpho.IDWord(id)))
	if err != nil {
		return err
	}
	want := make([]byte, 0, 160)
	for _, a := range []core.Address{m.Params.LoanToken, m.Params.CollateralToken, m.Params.Oracle, m.Params.IRM} {
		want = append(want, morpho.AddrWord(a)...)
	}
	want = append(want, morpho.UintWord(m.Params.LLTV)...)
	if !bytes.Equal(out, want) {
		return NewError("morpho_market_mismatch", "The pinned Morpho market does not match Morpho Blue on chain, so nothing was sent.")
	}
	return nil
}

// verifyMorphoVault checks a vault on chain before any read or action: a MetaMorpho V1.1
// vault is isMetaMorpho on the V1.1 factory, points at Morpho Blue, and holds its asset;
// a Vault V2 is isVaultV2 on the V2 factory, holds its asset, and has every gate at zero
// (a gate could refuse a deposit or a withdrawal). An own vault must also be owned by the
// signer.
func verifyMorphoVault(ctx context.Context, p *read.ReadPass, v morpho.Vault) error {
	mismatch := NewError("morpho_vault_mismatch", "The Morpho vault no longer matches its factory, market or asset, so nothing was sent.")
	word := func(to core.Address, data []byte) (*big.Int, error) {
		w, err := morphoRead(ctx, p, to, data, 1)
		if err != nil {
			return nil, err
		}
		return w[0], nil
	}
	addrIs := func(n *big.Int, a core.Address) bool { return n.Cmp(new(big.Int).SetBytes(a[:])) == 0 }
	asset, err := word(v.Address, morpho.SelAsset)
	if err != nil {
		return err
	}
	if !addrIs(asset, v.Asset.Address) {
		return mismatch
	}
	if v.Version == 2 {
		ok, err := word(morpho.VaultV2Factory, morpho.Call(morpho.SelIsVaultV2, morpho.AddrWord(v.Address)))
		if err != nil {
			return err
		}
		if ok.Sign() == 0 {
			return mismatch
		}
		for _, sel := range morpho.SelV2Gates {
			g, err := word(v.Address, sel)
			if err != nil {
				return err
			}
			if g.Sign() != 0 {
				return NewError("morpho_vault_gated", "This Morpho V2 vault now has an access gate, so Access Layer does not offer it.")
			}
		}
		return nil
	}
	ok, err := word(morpho.VaultV1Factory, morpho.Call(morpho.SelIsMetaMorpho, morpho.AddrWord(v.Address)))
	if err != nil {
		return err
	}
	blue, err := word(v.Address, morpho.SelMorpho)
	if err != nil {
		return err
	}
	if ok.Sign() == 0 || !addrIs(blue, morpho.Blue) {
		return mismatch
	}
	return nil
}

// verifyOwnMorphoVault also checks the signer is the vault's owner.
func verifyOwnMorphoVault(ctx context.Context, p *read.ReadPass, v morpho.Vault, owner core.Address) error {
	if err := verifyMorphoVault(ctx, p, v); err != nil {
		return err
	}
	w, err := morphoRead(ctx, p, v.Address, morpho.SelOwner, 1)
	if err != nil {
		return err
	}
	if w[0].Cmp(new(big.Int).SetBytes(owner[:])) != 0 {
		return NewError("morpho_not_owner", "Your wallet is not this vault's owner, so it cannot manage it.")
	}
	return nil
}

// morphoVaults are the pinned vaults and the signer's own confirmed vaults.
func (a *API) morphoVaults(ctx context.Context, owner core.Address) []morpho.Vault {
	out := morpho.Vaults()
	if a.store == nil {
		return out
	}
	own, err := a.store.MorphoVaults(ctx, owner.Checksum())
	if err != nil {
		return out
	}
	for _, v := range own {
		addr, err1 := core.ParseAddress(v.Address)
		assetAddr, err2 := core.ParseAddress(v.Asset)
		tok, ok := morpho.TokenByAddress(assetAddr)
		if err1 != nil || err2 != nil || !ok || v.Status != "confirmed" {
			continue
		}
		out = append(out, morpho.Vault{Key: v.Key, Name: v.Name, Address: addr, Asset: tok, Version: 1, Own: true})
	}
	return out
}

// morphoVaultByKey finds a pinned or own vault by its key, or an own vault by its name
// (a user says "my vault ORION" for the key my-orion).
func (a *API) morphoVaultByKey(ctx context.Context, owner core.Address, key string) (morpho.Vault, bool) {
	key = strings.TrimSpace(key)
	slug := "my-" + strings.Trim(slugRE.ReplaceAllString(strings.ToLower(key), "-"), "-")
	vaults := a.morphoVaults(ctx, owner)
	for _, v := range vaults {
		if strings.EqualFold(v.Key, key) {
			return v, true
		}
	}
	for _, v := range vaults {
		if v.Own && (strings.EqualFold(v.Name, key) || v.Key == slug) {
			return v, true
		}
	}
	return morpho.Vault{}, false
}

// morphoAPY turns a per-second rate (WAD) into a yearly percent with continuous
// compounding, the way Morpho's interfaces show it. It is for display only.
func morphoAPY(ratePerSecond *big.Int) float64 {
	r, _ := new(big.Float).Quo(new(big.Float).SetInt(ratePerSecond), big.NewFloat(1e18)).Float64()
	return (math.Exp(r*31_536_000) - 1) * 100
}

func pct2(v float64) string {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return "0.00"
	}
	return fmt.Sprintf("%.2f", v)
}

// readMorphoMarketView reads one market and the owner's position in it.
func readMorphoMarketView(ctx context.Context, p *read.ReadPass, m morpho.Market, owner core.Address) (MorphoMarketView, error) {
	v := MorphoMarketView{Key: m.Key, Name: m.Name, LoanAsset: m.Loan.Symbol, CollateralAsset: m.Collateral.Symbol, loanDec: m.Loan.Decimals, collDec: m.Collateral.Decimals}
	if err := verifyMorphoMarket(ctx, p, m); err != nil {
		return v, err
	}
	id := m.Params.ID()
	st, err := readMorphoMarket(ctx, p, id)
	if err != nil {
		return v, err
	}
	price, err := morphoRead(ctx, p, m.Params.Oracle, morpho.SelPrice, 1)
	if err != nil {
		return v, err
	}
	rateCall := morpho.Call(morpho.SelBorrowRate, morphoParamsWords(m.Params), morpho.UintWord(st.SupplyAssets), morpho.UintWord(st.SupplyShares),
		morpho.UintWord(st.BorrowAssets), morpho.UintWord(st.BorrowShares), morpho.UintWord(st.LastUpdate), morpho.UintWord(st.Fee))
	rate, err := morphoRead(ctx, p, m.Params.IRM, rateCall, 1)
	if err != nil {
		return v, err
	}
	util := 0.0
	if st.SupplyAssets.Sign() > 0 {
		u, _ := new(big.Float).Quo(new(big.Float).SetInt(st.BorrowAssets), new(big.Float).SetInt(st.SupplyAssets)).Float64()
		util = u
	}
	fee, _ := new(big.Float).Quo(new(big.Float).SetInt(st.Fee), big.NewFloat(1e18)).Float64()
	borrowAPY := morphoAPY(rate[0])
	v.SupplyAssets = formatBaseString(st.SupplyAssets.String(), m.Loan.Decimals)
	v.BorrowAssets = formatBaseString(st.BorrowAssets.String(), m.Loan.Decimals)
	liq := new(big.Int).Sub(st.SupplyAssets, st.BorrowAssets)
	v.Liquidity = formatBaseString(liq.String(), m.Loan.Decimals)
	v.UtilizationPct = pct2(util * 100)
	v.BorrowAPYPct = pct2(borrowAPY)
	v.SupplyAPYPct = pct2(borrowAPY * util * (1 - fee))
	v.LLTVPct = formatBaseString(m.Params.LLTV.String(), 16)
	v.OraclePrice = morpho.OraclePriceUSD(price[0], m.Collateral.Decimals, m.Loan.Decimals)
	pos, err := readMorphoPosition(ctx, p, id, owner)
	if err != nil {
		return v, err
	}
	v.Supplied = formatBaseString(morpho.ToAssetsDown(pos.SupplyShares, st.SupplyAssets, st.SupplyShares).String(), m.Loan.Decimals)
	v.Collateral = formatBaseString(pos.Collateral.String(), m.Collateral.Decimals)
	h := morpho.PositionHealth(pos.BorrowShares, pos.Collateral, st.BorrowAssets, st.BorrowShares, price[0], m.Params.LLTV)
	v.Borrowed = formatBaseString(h.Borrowed.String(), m.Loan.Decimals)
	room := new(big.Int).Sub(h.MaxBorrow, h.Borrowed)
	if room.Sign() < 0 {
		room.SetInt64(0)
	}
	if room.Cmp(liq) > 0 {
		room = liq
	}
	v.MaxBorrowExtra = formatBaseString(room.String(), m.Loan.Decimals)
	if h.Factor != nil {
		v.HealthFactor = formatBaseString(h.Factor.String(), 18)
		v.LiquidationAt = morpho.OraclePriceUSD(h.LiquidationP, m.Collateral.Decimals, m.Loan.Decimals)
	}
	return v, nil
}

func morphoParamsWords(p morpho.MarketParams) []byte {
	out := []byte{}
	for _, a := range []core.Address{p.LoanToken, p.CollateralToken, p.Oracle, p.IRM} {
		out = append(out, morpho.AddrWord(a)...)
	}
	return append(out, morpho.UintWord(p.LLTV)...)
}

// readMorphoVaultView reads one vault, its allocation-weighted APY, and the owner's position.
func readMorphoVaultView(ctx context.Context, p *read.ReadPass, v morpho.Vault, owner core.Address) (MorphoVaultView, error) {
	out := MorphoVaultView{Key: v.Key, Name: v.Name, Address: v.Address.Checksum(), Asset: v.Asset.Symbol, Version: v.Version, Own: v.Own, dec: v.Asset.Decimals}
	if err := verifyMorphoVault(ctx, p, v); err != nil {
		return out, err
	}
	if v.Version == 2 {
		return readMorphoVaultV2View(ctx, p, v, owner, out)
	}
	total, err := morphoRead(ctx, p, v.Address, morpho.SelTotalAssets, 1)
	if err != nil {
		return out, err
	}
	fee, err := morphoRead(ctx, p, v.Address, morpho.SelFee, 1)
	if err != nil {
		return out, err
	}
	timelock, err := morphoRead(ctx, p, v.Address, morpho.SelTimelock, 1)
	if err != nil {
		return out, err
	}
	curator, err := morphoRead(ctx, p, v.Address, morpho.SelCurator, 1)
	if err != nil {
		return out, err
	}
	out.TotalAssets = formatBaseString(total[0].String(), v.Asset.Decimals)
	feeF, _ := new(big.Float).Quo(new(big.Float).SetInt(fee[0]), big.NewFloat(1e18)).Float64()
	out.FeePct = pct2(feeF * 100)
	out.TimelockSec = timelock[0].Uint64()
	var c core.Address
	copy(c[:], curator[0].FillBytes(make([]byte, 32))[12:])
	out.Curator = c.Checksum()
	// APY: the vault's supply in each market of its supply queue, weighted by that
	// market's supply APY, after the vault fee.
	n, err := morphoRead(ctx, p, v.Address, morphoSelector("supplyQueueLength()"), 1)
	if err != nil {
		return out, err
	}
	weighted, allocated := 0.0, 0.0
	for i := int64(0); i < n[0].Int64() && i < 30; i++ {
		idw, err := morphoRead(ctx, p, v.Address, morpho.Call(morphoSelector("supplyQueue(uint256)"), morpho.UintWord(big.NewInt(i))), 1)
		if err != nil {
			return out, err
		}
		var id [32]byte
		copy(id[:], idw[0].FillBytes(make([]byte, 32)))
		paramsRaw, err := p.CallContract(ctx, morpho.Blue, morpho.Call(morpho.SelIDToParams, morpho.IDWord(id)))
		if err != nil || len(paramsRaw) < 160 {
			continue
		}
		st, err := readMorphoMarket(ctx, p, id)
		if err != nil {
			return out, err
		}
		pos, err := readMorphoPosition(ctx, p, id, v.Address)
		if err != nil {
			return out, err
		}
		assets := morpho.ToAssetsDown(pos.SupplyShares, st.SupplyAssets, st.SupplyShares)
		if assets.Sign() == 0 || st.SupplyAssets.Sign() == 0 {
			out.Markets++
			continue
		}
		irm := new(big.Int).SetBytes(paramsRaw[96:128])
		var irmAddr core.Address
		copy(irmAddr[:], irm.FillBytes(make([]byte, 32))[12:])
		rateCall := append(append([]byte{}, morpho.SelBorrowRate...), paramsRaw[:160]...)
		for _, w := range []*big.Int{st.SupplyAssets, st.SupplyShares, st.BorrowAssets, st.BorrowShares, st.LastUpdate, st.Fee} {
			rateCall = append(rateCall, morpho.UintWord(w)...)
		}
		rate := big.NewInt(0)
		if irmAddr.IsZero() {
			rate = big.NewInt(0)
		} else if r, err := morphoRead(ctx, p, irmAddr, rateCall, 1); err == nil {
			rate = r[0]
		}
		util, _ := new(big.Float).Quo(new(big.Float).SetInt(st.BorrowAssets), new(big.Float).SetInt(st.SupplyAssets)).Float64()
		mfee, _ := new(big.Float).Quo(new(big.Float).SetInt(st.Fee), big.NewFloat(1e18)).Float64()
		a, _ := new(big.Float).SetInt(assets).Float64()
		weighted += a * morphoAPY(rate) * util * (1 - mfee)
		allocated += a
		out.Markets++
	}
	if allocated > 0 {
		out.APYPct = pct2(weighted / allocated * (1 - feeF))
	} else {
		out.APYPct = "0.00"
	}
	if v.Own {
		allocs, recipient, err := readOwnVaultAllocations(ctx, p, v)
		if err != nil {
			return out, err
		}
		out.Allocations, out.FeeRecipient = allocs, recipient
	}
	shares, err := morphoRead(ctx, p, v.Address, morpho.Call(morpho.SelBalanceOf, morpho.AddrWord(owner)), 1)
	if err != nil {
		return out, err
	}
	value, err := morphoRead(ctx, p, v.Address, morpho.Call(morpho.SelConvertAssets, morpho.UintWord(shares[0])), 1)
	if err != nil {
		return out, err
	}
	maxW, err := morphoRead(ctx, p, v.Address, morpho.Call(morpho.SelMaxWithdraw, morpho.AddrWord(owner)), 1)
	if err != nil {
		return out, err
	}
	out.Shares = shares[0].String()
	out.Value = formatBaseString(value[0].String(), v.Asset.Decimals)
	out.CanWithdraw = formatBaseString(maxW[0].String(), v.Asset.Decimals)
	return out, nil
}

// readMorphoVaultV2View reads a Vault V2: total assets, fees, curator, and the wallet's
// position. Vault V2 returns 0 from maxWithdraw and maxRedeem by design, so the wallet's
// withdrawable value is previewRedeem of its shares; the simulation decides the rest. Its
// APY depends on its adapters and is not estimated.
func readMorphoVaultV2View(ctx context.Context, p *read.ReadPass, v morpho.Vault, owner core.Address, out MorphoVaultView) (MorphoVaultView, error) {
	one := func(to core.Address, data []byte) (*big.Int, error) {
		w, err := morphoRead(ctx, p, to, data, 1)
		if err != nil {
			return nil, err
		}
		return w[0], nil
	}
	total, err := one(v.Address, morpho.SelTotalAssets)
	if err != nil {
		return out, err
	}
	perf, err := one(v.Address, morpho.SelPerfFee)
	if err != nil {
		return out, err
	}
	curator, err := one(v.Address, morpho.SelCurator)
	if err != nil {
		return out, err
	}
	shares, err := one(v.Address, morpho.Call(morpho.SelBalanceOf, morpho.AddrWord(owner)))
	if err != nil {
		return out, err
	}
	value, err := one(v.Address, morpho.Call(morpho.SelPreviewRedeem, morpho.UintWord(shares)))
	if err != nil {
		return out, err
	}
	feeF, _ := new(big.Float).Quo(new(big.Float).SetInt(perf), big.NewFloat(1e18)).Float64()
	var c core.Address
	copy(c[:], curator.FillBytes(make([]byte, 32))[12:])
	out.TotalAssets = formatBaseString(total.String(), v.Asset.Decimals)
	out.FeePct, out.APYPct, out.Curator, out.Markets = pct2(feeF*100), "", c.Checksum(), 0
	out.Shares, out.Value, out.CanWithdraw = shares.String(), formatBaseString(value.String(), v.Asset.Decimals), formatBaseString(value.String(), v.Asset.Decimals)
	return out, nil
}

// readOwnVaultAllocations reads an own vault's markets from its withdraw queue (every
// market with a cap is in it), with caps, supply, pending caps, and supply queue membership.
func readOwnVaultAllocations(ctx context.Context, p *read.ReadPass, v morpho.Vault) ([]MorphoAllocationView, string, error) {
	inQueue := map[[32]byte]bool{}
	n, err := morphoRead(ctx, p, v.Address, morpho.SelSupplyQueueLen, 1)
	if err != nil {
		return nil, "", err
	}
	for i := int64(0); i < n[0].Int64() && i < 30; i++ {
		w, err := morphoRead(ctx, p, v.Address, morpho.Call(morpho.SelSupplyQueue, morpho.UintWord(big.NewInt(i))), 1)
		if err != nil {
			return nil, "", err
		}
		var id [32]byte
		copy(id[:], w[0].FillBytes(make([]byte, 32)))
		inQueue[id] = true
	}
	var out []MorphoAllocationView
	for _, m := range morpho.AllMarkets() {
		if m.Loan.Address != v.Asset.Address {
			continue
		}
		id := m.Params.ID()
		cfg, err := morphoRead(ctx, p, v.Address, morpho.Call(morpho.SelConfig, morpho.IDWord(id)), 3)
		if err != nil {
			return nil, "", err
		}
		pending, err := morphoRead(ctx, p, v.Address, morpho.Call(morpho.SelPendingCap, morpho.IDWord(id)), 2)
		if err != nil {
			return nil, "", err
		}
		if cfg[0].Sign() == 0 && pending[1].Sign() == 0 && !inQueue[id] {
			continue
		}
		a := MorphoAllocationView{Market: m.Key, Cap: formatBaseString(cfg[0].String(), m.Loan.Decimals), InQueue: inQueue[id], Supplied: "0"}
		if pending[1].Sign() > 0 {
			a.PendingCap, a.PendingAtSec = formatBaseString(pending[0].String(), m.Loan.Decimals), pending[1].Uint64()
		}
		st, err := readMorphoMarket(ctx, p, id)
		if err != nil {
			return nil, "", err
		}
		if st.LastUpdate.Sign() > 0 {
			pos, err := readMorphoPosition(ctx, p, id, v.Address)
			if err != nil {
				return nil, "", err
			}
			a.Supplied = formatBaseString(morpho.ToAssetsDown(pos.SupplyShares, st.SupplyAssets, st.SupplyShares).String(), m.Loan.Decimals)
		}
		out = append(out, a)
	}
	r, err := morphoRead(ctx, p, v.Address, morpho.SelFeeRecipient, 1)
	if err != nil {
		return nil, "", err
	}
	var rec core.Address
	copy(rec[:], r[0].FillBytes(make([]byte, 32))[12:])
	return out, rec.Checksum(), nil
}

func morphoSelector(sig string) []byte { return crypto.Keccak256([]byte(sig))[:4] }

// GetMorpho reads every pinned market and vault and the wallet's positions.
func (a *API) GetMorpho(ctx context.Context, _ struct{}) (MorphoView, error) {
	var view MorphoView
	if err := a.requireStore(); err != nil {
		return view, err
	}
	ws, err := a.store.GetWalletState(ctx)
	if err != nil {
		return view, err
	}
	if ws == nil {
		return view, NewError("wallet_not_set", "Connect or watch a wallet to read Morpho.")
	}
	rt, err := a.openChain(ctx, core.Sepolia)
	if err != nil {
		return view, paymentError(err)
	}
	defer rt.close()
	head, err := rt.reader.RunPass(ctx, func(ctx context.Context, p *read.ReadPass) error {
		view.Markets, view.Vaults, view.Creatable = nil, nil, nil
		markets := morpho.AllMarkets()
		vaults := a.morphoVaults(ctx, ws.Address)
		// The first read runs alone, so a light-client profile settles its block pin
		// before the reads below run side by side (at most eight at a time).
		if _, err := readMorphoMarket(ctx, p, markets[0].Params.ID()); err != nil {
			return err
		}
		marketViews := make([]*MorphoMarketView, len(markets))
		created := make([]bool, len(markets))
		vaultViews := make([]MorphoVaultView, len(vaults))
		errs := make([]error, len(markets)+len(vaults))
		sem := make(chan struct{}, 8)
		var wg sync.WaitGroup
		run := func(i int, fn func() error) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				errs[i] = fn()
			}()
		}
		for i, m := range markets {
			run(i, func() error {
				st, err := readMorphoMarket(ctx, p, m.Params.ID())
				if err != nil || st.LastUpdate.Sign() == 0 {
					return err
				}
				created[i] = true
				mv, err := readMorphoMarketView(ctx, p, m, ws.Address)
				marketViews[i] = &mv
				return err
			})
		}
		for i, v := range vaults {
			run(len(markets)+i, func() error {
				vv, err := readMorphoVaultView(ctx, p, v, ws.Address)
				vaultViews[i] = vv
				return err
			})
		}
		wg.Wait()
		for _, err := range errs {
			if err != nil {
				return err
			}
		}
		for i, m := range markets {
			if !created[i] {
				view.Creatable = append(view.Creatable, m.Key)
			} else if marketViews[i] != nil {
				view.Markets = append(view.Markets, *marketViews[i])
			}
		}
		view.Vaults = vaultViews
		return nil
	})
	if err != nil {
		if apiErr, ok := err.(*APIError); ok {
			return view, apiErr
		}
		return view, mapChainAPIError(err)
	}
	view.Block = head.Number
	return view, nil
}

func isZeroDecimal(s string) bool { return strings.Trim(strings.ReplaceAll(s, ".", ""), "0") == "" }

func timelockText(sec uint64) string {
	switch {
	case sec == 0:
		return "none (the curator can change caps at once)"
	case sec%86400 == 0:
		return fmt.Sprintf("%d days", sec/86400)
	case sec%3600 == 0:
		return fmt.Sprintf("%d hours", sec/3600)
	}
	return fmt.Sprintf("%d seconds", sec)
}
