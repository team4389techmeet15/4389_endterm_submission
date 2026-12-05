package decode

import (
	"bytes"
	"math/big"
	"strings"

	"accesslayer/internal/core"

	"github.com/ethereum/go-ethereum/crypto"
)

// Morpho is the independent decoder of every Morpho call the wallet bridge may sign
// (DA-100). It keeps its own copy of the pinned addresses and market params, so a bug in
// internal/morpho cannot also hide in the check. It refuses any target, selector, market,
// or argument outside the pinned set, and every receiver and onBehalf must be the signer.
//
// Kinds:
//
//	morpho_approve            token.approve(Morpho Blue or a pinned vault, amount)
//	morpho_vault_deposit      vault.deposit(assets > 0, signer)
//	morpho_vault_withdraw     vault.withdraw(assets > 0, signer, signer)
//	morpho_vault_redeem       vault.redeem(shares > 0, signer, signer)
//	morpho_supply             Blue.supply(pinned, assets > 0, 0, signer, "")
//	morpho_withdraw           Blue.withdraw(pinned, assets xor shares, signer, signer)
//	morpho_collateral_supply  Blue.supplyCollateral(pinned, assets > 0, signer, "")
//	morpho_collateral_withdraw Blue.withdrawCollateral(pinned, assets > 0, signer, signer)
//	morpho_borrow             Blue.borrow(pinned, assets > 0, 0, signer, signer)
//	morpho_repay              Blue.repay(pinned, assets xor shares, signer, "")
//
// Creation, curation, and liquidation (tier 3 and 4 of the plan):
//
//	morpho_market_create      Blue.createMarket(market of the allowed space)
//	morpho_liquidate          Blue.liquidate(allowed, borrower, seized xor repaidShares, "")
//	morpho_vault_create       factory.createMetaMorpho(signer, timelock <= 2 weeks, pinned token, name, symbol, salt)
//	morpho_approve_vault      token.approve(the signer's own vault, amount), only in a batch with a deposit to that vault
//	morpho_myvault_deposit, morpho_myvault_withdraw, morpho_myvault_redeem
//	                          the ERC-4626 calls on the signer's own vault, receivers the signer
//	morpho_vault_cap          vault.submitCap(allowed, cap)
//	morpho_vault_accept_cap   vault.acceptCap(allowed)
//	morpho_vault_queue        vault.setSupplyQueue(IDs of allowed markets)
//	morpho_vault_reallocate   vault.reallocate(allocations in allowed markets)
//	morpho_vault_fee_recipient vault.setFeeRecipient(signer)
//	morpho_vault_fee          vault.setFee(at most 50%)
//	morpho_vault_name         vault.setName(short printable ASCII)
//	morpho_vault_symbol       vault.setSymbol(short printable ASCII)
//
// The own-vault kinds cannot name a pinned token, Morpho Blue, a factory, or a pinned
// vault as their target. The decoder cannot know a vault's owner: the app reads owner()
// and the factory's isMetaMorpho on chain, and every curation call reverts on chain for a
// caller without the vault role.
func Morpho(kind string, to, owner core.Address, data []byte) error {
	if owner.IsZero() || len(data) < 4 {
		return ErrMalformed
	}
	word := func(i int) []byte {
		if 4+(i+1)*32 > len(data) {
			return nil
		}
		return data[4+i*32 : 4+(i+1)*32]
	}
	n := func(i int) *big.Int { return new(big.Int).SetBytes(word(i)) }
	isOwner := func(i int) bool { a, ok := addr(word(i)); return ok && a == owner }
	shape := func(sig string, words int) bool {
		return len(data) == 4+words*32 && bytes.Equal(data[:4], morphoSel(sig))
	}
	// A trailing empty `bytes`: its offset word points just past the head, then length 0.
	emptyBytesAt := func(i int) bool {
		return n(i).Cmp(big.NewInt(int64((i+1)*32))) == 0 && n(i+1).Sign() == 0
	}
	marketAt := func(off int) bool { // five words at data offset off
		if off+5*32 > len(data) {
			return false
		}
		return morphoAllowedMarket(data[off : off+5*32])
	}
	pinnedMarket := func() bool { return marketAt(4) }
	ownVault := !to.IsZero() && !morphoReserved[to]
	oneOf := func(a, b *big.Int) bool { return (a.Sign() > 0) != (b.Sign() > 0) }
	const tuple = "(address,address,address,address,uint256)"
	switch kind {
	case "morpho_approve":
		spender, amount, err := ApproveRaw(data)
		if err != nil || !morphoTokens[to] || !morphoSpenders[spender] || amount.BitLen() > 128 { // refuses the uint256 max sentinel, as decode/defi.go approval does
			return ErrMalformed
		}
		return nil
	case "morpho_vault_deposit":
		if morphoVaults[to] && shape("deposit(uint256,address)", 2) && n(0).Sign() > 0 && isOwner(1) {
			return nil
		}
	case "morpho_vault_withdraw":
		if morphoVaults[to] && shape("withdraw(uint256,address,address)", 3) && n(0).Sign() > 0 && isOwner(1) && isOwner(2) {
			return nil
		}
	case "morpho_vault_redeem":
		if morphoVaults[to] && shape("redeem(uint256,address,address)", 3) && n(0).Sign() > 0 && isOwner(1) && isOwner(2) {
			return nil
		}
	case "morpho_supply":
		if to == morphoBlue && shape("supply("+tuple+",uint256,uint256,address,bytes)", 10) && pinnedMarket() &&
			n(5).Sign() > 0 && n(6).Sign() == 0 && isOwner(7) && emptyBytesAt(8) {
			return nil
		}
	case "morpho_withdraw":
		if to == morphoBlue && shape("withdraw("+tuple+",uint256,uint256,address,address)", 9) && pinnedMarket() &&
			oneOf(n(5), n(6)) && isOwner(7) && isOwner(8) {
			return nil
		}
	case "morpho_collateral_supply":
		if to == morphoBlue && shape("supplyCollateral("+tuple+",uint256,address,bytes)", 9) && pinnedMarket() &&
			n(5).Sign() > 0 && isOwner(6) && emptyBytesAt(7) {
			return nil
		}
	case "morpho_collateral_withdraw":
		if to == morphoBlue && shape("withdrawCollateral("+tuple+",uint256,address,address)", 8) && pinnedMarket() &&
			n(5).Sign() > 0 && isOwner(6) && isOwner(7) {
			return nil
		}
	case "morpho_borrow":
		if to == morphoBlue && shape("borrow("+tuple+",uint256,uint256,address,address)", 9) && pinnedMarket() &&
			n(5).Sign() > 0 && n(6).Sign() == 0 && isOwner(7) && isOwner(8) {
			return nil
		}
	case "morpho_repay":
		if to == morphoBlue && shape("repay("+tuple+",uint256,uint256,address,bytes)", 10) && pinnedMarket() &&
			oneOf(n(5), n(6)) && isOwner(7) && emptyBytesAt(8) {
			return nil
		}

	case "morpho_market_create":
		if to == morphoBlue && shape("createMarket("+tuple+")", 5) && pinnedMarket() {
			return nil
		}
	case "morpho_liquidate":
		if b, ok := addr(word(5)); to == morphoBlue && shape("liquidate("+tuple+",address,uint256,uint256,bytes)", 10) && pinnedMarket() &&
			ok && !b.IsZero() && oneOf(n(6), n(7)) && emptyBytesAt(8) {
			return nil
		}
	case "morpho_vault_create":
		if to == morphoVaultFactory && morphoCreateVaultOK(data, owner) {
			return nil
		}
	case "morpho_approve_vault":
		spender, amount, err := ApproveRaw(data)
		if err == nil && morphoTokens[to] && !spender.IsZero() && !morphoReserved[spender] && amount.Sign() > 0 && amount.BitLen() <= 128 {
			return nil
		}
	case "morpho_myvault_deposit":
		if ownVault && shape("deposit(uint256,address)", 2) && n(0).Sign() > 0 && isOwner(1) {
			return nil
		}
	case "morpho_myvault_withdraw":
		if ownVault && shape("withdraw(uint256,address,address)", 3) && n(0).Sign() > 0 && isOwner(1) && isOwner(2) {
			return nil
		}
	case "morpho_myvault_redeem":
		if ownVault && shape("redeem(uint256,address,address)", 3) && n(0).Sign() > 0 && isOwner(1) && isOwner(2) {
			return nil
		}
	case "morpho_vault_cap":
		if ownVault && shape("submitCap("+tuple+",uint256)", 6) && pinnedMarket() && n(5).BitLen() <= 184 {
			return nil
		}
	case "morpho_vault_accept_cap":
		if ownVault && shape("acceptCap("+tuple+")", 5) && pinnedMarket() {
			return nil
		}
	case "morpho_vault_queue":
		l := n(1)
		if ownVault && len(data) >= 4+64 && n(0).Cmp(big.NewInt(32)) == 0 && l.Sign() > 0 && l.Cmp(big.NewInt(30)) <= 0 &&
			shape("setSupplyQueue(bytes32[])", 2+int(l.Int64())) {
			for i := 0; i < int(l.Int64()); i++ {
				var id [32]byte
				copy(id[:], word(2+i))
				if !morphoAllowedIDs[id] {
					return ErrMalformed
				}
			}
			return nil
		}
	case "morpho_vault_reallocate":
		l := n(1)
		if ownVault && len(data) >= 4+64 && n(0).Cmp(big.NewInt(32)) == 0 && l.Cmp(big.NewInt(2)) >= 0 && l.Cmp(big.NewInt(30)) <= 0 &&
			shape("reallocate(((address,address,address,address,uint256),uint256)[])", 2+6*int(l.Int64())) {
			for i := 0; i < int(l.Int64()); i++ {
				if !marketAt(4 + (2+6*i)*32) {
					return ErrMalformed
				}
			}
			return nil
		}
	case "morpho_vault_fee_recipient":
		if ownVault && shape("setFeeRecipient(address)", 1) && isOwner(0) {
			return nil
		}
	case "morpho_vault_fee":
		if ownVault && shape("setFee(uint256)", 1) && n(0).Cmp(morphoMaxFee) <= 0 {
			return nil
		}
	case "morpho_vault_name":
		if ownVault && bytes.Equal(data[:4], morphoSel("setName(string)")) && morphoStringsOK(data[4:], 0, 32, 1) {
			return nil
		}
	case "morpho_vault_symbol":
		if ownVault && bytes.Equal(data[:4], morphoSel("setSymbol(string)")) && morphoStringsOK(data[4:], 0, 32, 1) {
			return nil
		}
	}
	return ErrMalformed
}

// morphoCreateVaultOK checks createMetaMorpho(owner, timelock, asset, name, symbol, salt):
// the signer owns it, the timelock is at most two weeks, the asset is pinned, and both
// strings are short printable ASCII laid out exactly as the ABI encoder does.
func morphoCreateVaultOK(data []byte, owner core.Address) bool {
	if len(data) < 4+6*32 || !bytes.Equal(data[:4], morphoSel("createMetaMorpho(address,uint256,address,string,string,bytes32)")) {
		return false
	}
	body := data[4:]
	w := func(off int) *big.Int {
		if off < 0 || off+32 > len(body) {
			return big.NewInt(-1)
		}
		return new(big.Int).SetBytes(body[off : off+32])
	}
	o, ok := addr(body[0:32])
	asset, ok2 := addr(body[64:96])
	if !ok || !ok2 || o != owner || w(32).Cmp(morphoMaxTimelock) > 0 || !morphoTokens[asset] {
		return false
	}
	return morphoStringsOK(body, 96, 6*32, 2)
}

// morphoStringsOK checks count ABI strings laid out back to back from byte end of body,
// with their offsets in order at byte head: each 1 to 48 bytes of
// printable ASCII without quotes or backslashes, zero padded, and nothing after them.
func morphoStringsOK(body []byte, head, end, count int) bool {
	w := func(off int) *big.Int {
		if off < 0 || off+32 > len(body) {
			return big.NewInt(-1)
		}
		return new(big.Int).SetBytes(body[off : off+32])
	}
	for i := 0; i < count; i++ {
		off := w(head + i*32)
		if off.Cmp(big.NewInt(int64(end))) != 0 {
			return false
		}
		l := w(end)
		if l.Sign() <= 0 || l.Cmp(big.NewInt(48)) > 0 {
			return false
		}
		n := int(l.Int64())
		padded := (n + 31) / 32 * 32
		if end+32+padded > len(body) {
			return false
		}
		for j, c := range body[end+32 : end+32+padded] {
			if j < n && (c < 0x20 || c > 0x7e || c == '"' || c == '\\' || c == '`') {
				return false
			}
			if j >= n && c != 0 {
				return false
			}
		}
		end += 32 + padded
	}
	return end == len(body)
}

// MorphoKind reports whether kind is one of the Morpho call kinds.
func MorphoKind(kind string) bool { return strings.HasPrefix(kind, "morpho_") }

func morphoSel(sig string) []byte { return crypto.Keccak256([]byte(sig))[:4] }

// The decoder's own pinned copy (checked on Sepolia on 2026-11-29).
var (
	morphoBlue = mustDecodeAddress("0xd011EE229E7459ba1ddd22631eF7bF528d424A14")
	morphoUSDC = mustDecodeAddress("0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238")
	morphoAUSD = mustDecodeAddress("0x94a9D9AC8a22534E3FaCa9F4e7F2E2cf85d5E4C8")
	morphoWETH = mustDecodeAddress("0xfFf9976782d46CC05630D1f6eBAb18b2324d6B14")
	morphoIRM  = mustDecodeAddress("0x8C5dDCD3F601c91D1BF51c8ec26066010ACAbA7c")

	morphoVaults = map[core.Address]bool{
		mustDecodeAddress("0x74E591d403Ac4D47d8F3fAe9bf77B271AA807FCA"): true,
		mustDecodeAddress("0xA576d84ae7C0fc499Ec5a94bfc7F876976B1d088"): true,
		mustDecodeAddress("0xF0Ef1686a0C408DDb5Ad0A62A0e88e0864Eaf8b3"): true,
		mustDecodeAddress("0xa359e60F9D0D76e727CFd390B03435846bE7B8c1"): true, // Vault V2
	}
	morphoTokens   = map[core.Address]bool{morphoUSDC: true, morphoAUSD: true, morphoWETH: true}
	morphoSpenders = func() map[core.Address]bool {
		out := map[core.Address]bool{morphoBlue: true}
		for v := range morphoVaults {
			out[v] = true
		}
		return out
	}()
	morphoVaultFactory = mustDecodeAddress("0x98CbFE4053ad6778E0E3435943aC821f565D0b03")
	morphoOracle       = mustDecodeAddress("0xc28ba0dDdFB304352c9455211e7686820d35b9c4") // factory-made Chainlink ETH / USD
	morphoMaxTimelock  = big.NewInt(14 * 24 * 3600)
	morphoMaxFee       = new(big.Int).Quo(new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil), big.NewInt(2))

	// morphoMarkets are the allowed MarketParams, ABI-encoded as five words: the pinned
	// Aave USDC market with its own oracle, and the creation space (both loan tokens,
	// WETH collateral, the factory Chainlink oracle, the Adaptive IRM, every enabled LLTV).
	morphoMarkets = func() [][]byte {
		out := [][]byte{morphoParams(morphoAUSD, morphoWETH, mustDecodeAddress("0xFf74A867124d6052dAa2E91B945Ca7560F5288b7"), 860)}
		for _, loan := range []core.Address{morphoUSDC, morphoAUSD} {
			for _, permille := range []int64{385, 625, 770, 860, 915, 945, 965, 980} {
				out = append(out, morphoParams(loan, morphoWETH, morphoOracle, permille))
			}
		}
		return out
	}()
	morphoAllowedIDs = func() map[[32]byte]bool {
		out := map[[32]byte]bool{}
		for _, m := range morphoMarkets {
			var id [32]byte
			copy(id[:], crypto.Keccak256(m))
			out[id] = true
		}
		return out
	}()
	// morphoReserved can never be the target of an own-vault call or an own-vault spender.
	morphoReserved = func() map[core.Address]bool {
		out := map[core.Address]bool{morphoBlue: true, morphoVaultFactory: true, morphoIRM: true, morphoOracle: true,
			mustDecodeAddress("0xb3fE2D5f8Af90f194B01db546397058Fcebb85D1"): true, mustDecodeAddress("0xa6c843fc53aAf6EF1d173C4710B26419667bF6CD"): true}
		for t := range morphoTokens {
			out[t] = true
		}
		for v := range morphoVaults {
			out[v] = true
		}
		return out
	}()
)

func morphoAllowedMarket(words []byte) bool {
	for _, m := range morphoMarkets {
		if bytes.Equal(words, m) {
			return true
		}
	}
	return false
}

// MorphoAllowedMarketIDs lists the allowed market IDs, for the browser page's own copy.
func MorphoAllowedMarketIDs() [][32]byte {
	out := make([][32]byte, 0, len(morphoAllowedIDs))
	for _, m := range morphoMarkets {
		var id [32]byte
		copy(id[:], crypto.Keccak256(m))
		out = append(out, id)
	}
	return out
}

func morphoParams(loan, collateral, oracle core.Address, lltvPermille int64) []byte {
	lltv := new(big.Int).Mul(big.NewInt(lltvPermille), new(big.Int).Exp(big.NewInt(10), big.NewInt(15), nil))
	out := []byte{}
	for _, a := range []core.Address{loan, collateral, oracle, morphoIRM} {
		w := make([]byte, 32)
		copy(w[12:], a[:])
		out = append(out, w...)
	}
	return append(out, lltv.FillBytes(make([]byte, 32))...)
}
