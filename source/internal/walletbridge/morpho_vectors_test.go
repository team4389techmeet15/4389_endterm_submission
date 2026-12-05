package walletbridge

import (
	"encoding/hex"
	"math/big"
	"os"
	"regexp"
	"strings"
	"testing"

	"accesslayer/internal/chain/decode"
	"accesslayer/internal/core"
	"accesslayer/internal/morpho"
)

// morphoVector is one Morpho call, or batch of calls, with Go's verdict, for the page's
// own Morpho decoder (web/src/morpho.ts) to match.
type morphoVector struct {
	Name  string        `json:"name"`
	Calls []sessionCall `json:"calls"`
	Go    bool          `json:"go"`
}

// morphoCanonical is every Morpho call kind with one valid payload for owner.
func morphoCanonical(owner core.Address) []sessionCall {
	m, _ := morpho.MarketByKey("weth-usdc-77")
	pinned, _ := morpho.MarketByKey("weth-aave-usdc")
	v, _ := morpho.VaultByKey("optimex-usdc")
	v2, _ := morpho.VaultByKey("morpho-usdc-v2")
	own := morpho.Must("0x1111111111111111111111111111111111111111")
	amt, zero := big.NewInt(5_000_000), new(big.Int)
	var salt [32]byte
	salt[31] = 9
	b := func(d []byte, _ error) []byte { return d }
	c := func(kind string, to core.Address, data []byte, amount string) sessionCall {
		return sessionCall{To: to.Checksum(), ValueHex: "0x0", DataHex: "0x" + hex.EncodeToString(data),
			Summary: CallSummary{Kind: kind, Asset: "USDC", Amount: amount, Decimals: 6, Recipient: owner.Checksum(), LPData: "0x" + hex.EncodeToString(data)}}
	}
	ca := func(kind string, to core.Address, asset string, decimals uint8, data []byte, amount string) sessionCall {
		sc := c(kind, to, data, amount)
		sc.Summary.Asset, sc.Summary.Decimals = asset, decimals
		return sc
	}
	return []sessionCall{
		c("morpho_approve", morpho.USDC, b(morpho.Approve(morpho.Blue, amt)), amt.String()),
		c("morpho_approve_vault", morpho.USDC, b(morpho.Approve(own, amt)), amt.String()),
		c("morpho_vault_deposit", v.Address, b(morpho.VaultDeposit(amt, owner)), amt.String()),
		c("morpho_vault_withdraw", v2.Address, b(morpho.VaultWithdraw(amt, owner, owner)), amt.String()),
		c("morpho_vault_redeem", v.Address, b(morpho.VaultRedeem(amt, owner, owner)), amt.String()),
		c("morpho_supply", morpho.Blue, b(morpho.Supply(m.Params, amt, owner)), amt.String()),
		ca("morpho_withdraw", morpho.Blue, "Aave USDC", 6, b(morpho.Withdraw(pinned.Params, zero, amt, owner, owner)), amt.String()),
		ca("morpho_collateral_supply", morpho.Blue, "WETH", 18, b(morpho.SupplyCollateral(m.Params, amt, owner)), amt.String()),
		ca("morpho_collateral_withdraw", morpho.Blue, "WETH", 18, b(morpho.WithdrawCollateral(m.Params, amt, owner, owner)), amt.String()),
		c("morpho_borrow", morpho.Blue, b(morpho.Borrow(m.Params, amt, owner, owner)), amt.String()),
		c("morpho_repay", morpho.Blue, b(morpho.Repay(m.Params, zero, amt, owner)), amt.String()),
		c("morpho_market_create", morpho.Blue, b(morpho.CreateMarket(m.Params)), "0"),
		c("morpho_liquidate", morpho.Blue, b(morpho.Liquidate(m.Params, own, zero, amt)), amt.String()),
		c("morpho_vault_create", morpho.VaultV1Factory, b(morpho.CreateMetaMorpho(owner, big.NewInt(0), morpho.USDC, "My USDC Vault", "myUSDC", salt)), "0"),
		c("morpho_myvault_deposit", own, b(morpho.VaultDeposit(amt, owner)), amt.String()),
		c("morpho_myvault_withdraw", own, b(morpho.VaultWithdraw(amt, owner, owner)), amt.String()),
		c("morpho_myvault_redeem", own, b(morpho.VaultRedeem(amt, owner, owner)), amt.String()),
		c("morpho_vault_cap", own, b(morpho.SubmitCap(m.Params, amt)), amt.String()),
		c("morpho_vault_accept_cap", own, b(morpho.AcceptCap(m.Params)), "0"),
		c("morpho_vault_queue", own, b(morpho.SetSupplyQueue([][32]byte{m.Params.ID(), pinned.Params.ID()})), "0"),
		c("morpho_vault_reallocate", own, b(morpho.Reallocate([]morpho.Allocation{{Params: pinned.Params, Assets: amt}, {Params: m.Params, Assets: morpho.MaxAssets}})), "0"),
		c("morpho_vault_fee_recipient", own, b(morpho.SetFeeRecipient(owner)), "0"),
		c("morpho_vault_fee", own, b(morpho.SetFee(big.NewInt(5e16))), "0"),
		c("morpho_vault_name", own, b(morpho.SetName("My USDC Vault")), "0"),
		c("morpho_vault_symbol", own, b(morpho.SetSymbol("mvUSDC")), "0"),
	}
}

func morphoGoAccepts(owner core.Address, calls []sessionCall) bool {
	validated := make([]sessionCall, len(calls))
	for i, c := range calls {
		data, err := hex.DecodeString(c.DataHex[2:])
		if err != nil {
			return false
		}
		value, _ := new(big.Int).SetString(c.ValueHex[2:], 16)
		units, _ := core.UnitsFromBigInt(value)
		if c.Summary.Kind == "weth_wrap" {
			validated[i] = c
			continue
		}
		v, err := validateTypedCall(owner, c.To, units, data, c.Summary)
		if err != nil {
			return false
		}
		validated[i] = v
	}
	if len(calls) == 1 {
		return !morphoIsApproval(calls[0].Summary.Kind) // single transactions refuse approvals
	}
	return checkMorphoBatch(validated) == nil
}

// morphoVectors varies every argument word of every canonical call, its target, and its
// value, and builds batches of valid and invalid shapes. Go's verdict is the bridge's own
// validation of the call or batch.
func morphoVectors(from string) ([]morphoVector, error) {
	owner, err := parseStrictEIP55(from)
	if err != nil {
		return nil, err
	}
	own := morpho.Must("0x1111111111111111111111111111111111111111")
	other := morpho.Must("0x2222222222222222222222222222222222222222")
	words := map[string][]byte{}
	for name, n := range map[string]*big.Int{"0": big.NewInt(0), "1": big.NewInt(1), "32": big.NewInt(32), "2^184": new(big.Int).Lsh(big.NewInt(1), 184),
		"half": morpho.MaxFee, "half+1": new(big.Int).Add(morpho.MaxFee, big.NewInt(1)), "2weeks+1": new(big.Int).Add(morpho.MaxTimelock, big.NewInt(1)), "max": morpho.MaxAssets} {
		words[name] = n.FillBytes(make([]byte, 32))
	}
	for name, a := range map[string]core.Address{"owner": owner, "other": other, "own": own, "blue": morpho.Blue, "usdc": morpho.USDC, "weth": morpho.WETH9,
		"oracle_other": morpho.Must("0xFf74A867124d6052dAa2E91B945Ca7560F5288b7"), "vault": morpho.Must("0x74E591d403Ac4D47d8F3fAe9bf77B271AA807FCA")} {
		w := make([]byte, 32)
		copy(w[12:], a[:])
		words["addr_"+name] = w
	}
	targets := []core.Address{morpho.Blue, morpho.USDC, morpho.VaultV1Factory, own, other, morpho.Must("0x74E591d403Ac4D47d8F3fAe9bf77B271AA807FCA"), morpho.Must("0xa359e60F9D0D76e727CFd390B03435846bE7B8c1")}
	var out []morphoVector
	add := func(name string, calls ...sessionCall) {
		out = append(out, morphoVector{Name: name, Calls: calls, Go: morphoGoAccepts(owner, calls)})
	}
	withData := func(c sessionCall, data []byte) sessionCall {
		c.DataHex = "0x" + hex.EncodeToString(data)
		c.Summary.LPData = c.DataHex
		return c
	}
	canon := morphoCanonical(owner)
	for _, c := range canon {
		add(c.Summary.Kind+"/canonical", c)
		data, _ := hex.DecodeString(c.DataHex[2:])
		for i := 4; i+32 <= len(data); i += 32 {
			for wname, w := range words {
				mut := append([]byte{}, data...)
				copy(mut[i:i+32], w)
				add(c.Summary.Kind+"/word"+itoa((i-4)/32)+"="+wname, withData(c, mut))
			}
		}
		for _, to := range targets {
			moved := c
			moved.To = to.Checksum()
			add(c.Summary.Kind+"/to="+to.Checksum(), moved)
		}
		short := withData(c, data[:len(data)-1])
		add(c.Summary.Kind+"/short", short)
		long := withData(c, append(append([]byte{}, data...), make([]byte, 32)...))
		add(c.Summary.Kind+"/long", long)
		valued := c
		valued.ValueHex = "0x1"
		add(c.Summary.Kind+"/value", valued)
		mismatch := c
		mismatch.Summary.LPData = "0x00"
		add(c.Summary.Kind+"/summary_mismatch", mismatch)
		foreign := c
		foreign.Summary.Recipient = other.Checksum()
		add(c.Summary.Kind+"/recipient_other", foreign)
		badAmt := c
		badAmt.Summary.Amount = "9999999"
		add(c.Summary.Kind+"/amount_mismatch", badAmt)
		badAsset := c
		badAsset.Summary.Asset = "WBTC"
		add(c.Summary.Kind+"/asset_mismatch", badAsset)
		badDec := c
		badDec.Summary.Decimals = 8
		add(c.Summary.Kind+"/decimals_mismatch", badDec)
	}
	byKind := map[string]sessionCall{}
	for _, c := range canon {
		byKind[c.Summary.Kind] = c
	}
	zeroApprove := func(spender core.Address) sessionCall {
		d, _ := morpho.Approve(spender, new(big.Int))
		c := withData(byKind["morpho_approve"], d)
		c.Summary.Amount = "0"
		return c
	}
	k := func(s string) sessionCall { return byKind[s] }
	approveN := func(n *big.Int) sessionCall {
		d, _ := morpho.Approve(morpho.Blue, n)
		c := withData(byKind["morpho_approve"], d)
		c.Summary.Amount = n.String()
		return c
	}
	approveToken := func(token core.Address, n *big.Int) sessionCall {
		c := approveN(n)
		c.To = token.Checksum()
		switch token {
		case morpho.WETH9:
			c.Summary.Asset, c.Summary.Decimals = "WETH", 18
		case morpho.AaveUSDC:
			c.Summary.Asset, c.Summary.Decimals = "Aave USDC", 6
		default:
			c.Summary.Asset, c.Summary.Decimals = "USDC", 6
		}
		return c
	}
	buffer := big.NewInt(5_005_001) // the canonical 5 USDC plus 0.1% and 1, as a repay by shares approves
	u256max := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
	add("morpho_approve/uint256max", approveN(u256max))
	spoofSupply := k("morpho_supply")
	spoofSupply.Summary.Amount = buffer.String()
	m77, _ := morpho.MarketByKey("weth-usdc-77")
	repayAssetsData, _ := morpho.Repay(m77.Params, big.NewInt(5_000_000), new(big.Int), owner)
	repayAssets := withData(k("morpho_repay"), repayAssetsData)
	batches := map[string][]sessionCall{
		"approve more+supply":              {approveN(buffer), k("morpho_supply")},
		"approve fake summary+supply":      {approveN(buffer), spoofSupply},
		"approve wrong token+supply":       {approveToken(morpho.WETH9, big.NewInt(5_000_000)), k("morpho_supply")},
		"approve wrong token+repay+reset":  {approveToken(morpho.WETH9, buffer), k("morpho_repay"), zeroApprove(morpho.Blue)},
		"approve+withdraw":                 {k("morpho_approve"), k("morpho_withdraw")},
		"two approvals+supply":             {k("morpho_approve"), k("morpho_approve"), k("morpho_supply")},
		"approve+repay shares no reset":    {k("morpho_approve"), k("morpho_repay")},
		"approve+repay assets":             {k("morpho_approve"), repayAssets},
		"approve+collateral_supply":        {approveToken(morpho.WETH9, big.NewInt(5_000_000)), k("morpho_collateral_supply")},
		"approve buffer+repay+reset":       {approveN(buffer), k("morpho_repay"), zeroApprove(morpho.Blue)},
		"approve buffer+repay":             {approveN(buffer), k("morpho_repay")},
		"approve buffer+liquidate":         {approveN(buffer), k("morpho_liquidate")},
		"approve u256max+repay+reset":      {approveN(u256max), k("morpho_repay"), zeroApprove(morpho.Blue)},
		"approve+supply":                   {k("morpho_approve"), k("morpho_supply")},
		"approve+repay+reset":              {k("morpho_approve"), k("morpho_repay"), zeroApprove(morpho.Blue)},
		"approve+liquidate+reset":          {k("morpho_approve"), k("morpho_liquidate"), zeroApprove(morpho.Blue)},
		"approve_vault+myvault_dep":     {k("morpho_approve_vault"), k("morpho_myvault_deposit")},
		"approve_vault+supply":          {k("morpho_approve_vault"), k("morpho_supply")},
		"approve+myvault_dep":           {k("morpho_approve"), k("morpho_myvault_deposit")},
		"supply+reset":                  {k("morpho_approve"), k("morpho_supply"), zeroApprove(morpho.Blue)},
		"two actions":                   {k("morpho_supply"), k("morpho_borrow")},
		"approvals only":                {k("morpho_approve"), k("morpho_approve")},
		"cap+accept+queue":              {k("morpho_vault_cap"), k("morpho_vault_accept_cap"), k("morpho_vault_queue")},
		"fee_recipient+fee":             {k("morpho_vault_fee_recipient"), k("morpho_vault_fee")},
		"cap+supply":                    {k("morpho_vault_cap"), k("morpho_supply")},
		"create market+supply":          {k("morpho_market_create"), k("morpho_approve"), k("morpho_supply")},
		"create vault+cap":              {k("morpho_vault_create"), k("morpho_vault_cap")},
		"five curation calls":           {k("morpho_vault_cap"), k("morpho_vault_accept_cap"), k("morpho_vault_queue"), k("morpho_vault_fee"), k("morpho_vault_fee_recipient")},
		"reset before repay":            {zeroApprove(morpho.Blue), k("morpho_repay")},
		"approve after myvault deposit": {k("morpho_myvault_deposit"), k("morpho_approve_vault")},
	}
	twoVaults := k("morpho_vault_fee")
	twoVaults.To = other.Checksum()
	batches["curation on two vaults"] = []sessionCall{k("morpho_vault_fee_recipient"), twoVaults}
	for name, calls := range batches {
		add("batch/"+name, calls...)
	}
	return out, nil
}

func itoa(i int) string { return big.NewInt(int64(i)).String() }

// The vectors cover both verdicts on every kind, and the expected batch verdicts hold.
func TestMorphoVectorsCoverBothVerdicts(t *testing.T) {
	vs, err := morphoVectors(testOwnerChecksum(t))
	if err != nil {
		t.Fatal(err)
	}
	ok, bad := map[string]int{}, map[string]int{}
	byName := map[string]bool{}
	for _, v := range vs {
		kind := v.Calls[0].Summary.Kind
		if v.Go {
			ok[kind]++
		} else {
			bad[kind]++
		}
		byName[v.Name] = v.Go
	}
	for _, c := range morphoCanonical(morpho.Must(testOwnerChecksum(t))) {
		if !morphoIsApproval(c.Summary.Kind) && ok[c.Summary.Kind] == 0 {
			t.Errorf("%s has no accepted vector", c.Summary.Kind)
		}
		if bad[c.Summary.Kind] == 0 {
			t.Errorf("%s has no refused vector", c.Summary.Kind)
		}
	}
	for name, want := range map[string]bool{
		"batch/approve+supply": true, "batch/approve+repay+reset": true, "batch/approve+liquidate+reset": true,
		"batch/approve_vault+myvault_dep": true, "batch/cap+accept+queue": true, "batch/fee_recipient+fee": true,
		"batch/approve_vault+supply": false, "batch/approve+myvault_dep": false, "batch/supply+reset": false, "batch/two actions": false,
		"batch/approvals only": false, "batch/cap+supply": false, "batch/create market+supply": false, "batch/create vault+cap": false,
		"batch/five curation calls": false, "batch/reset before repay": false, "batch/approve after myvault deposit": false,
		"batch/curation on two vaults": false, "morpho_approve_vault/canonical": false,
		"morpho_approve/canonical": false, "morpho_approve/uint256max": false, "batch/approve more+supply": false,
		"batch/approve fake summary+supply": false, "batch/approve wrong token+supply": false,
		"batch/approve wrong token+repay+reset": false, "batch/approve+withdraw": false,
		"batch/two approvals+supply": false, "batch/approve+repay shares no reset": false,
		"batch/approve+repay assets": true, "batch/approve+collateral_supply": true,
		"batch/approve buffer+repay+reset": true, "batch/approve buffer+repay": false, "batch/approve buffer+liquidate": false,
		"batch/approve u256max+repay+reset": false,
	} {
		if got, ok := byName[name]; !ok || got != want {
			t.Errorf("%s: Go %v, want %v", name, got, want)
		}
	}
	t.Logf("%d vectors", len(vs))
}

func testOwnerChecksum(t *testing.T) string {
	t.Helper()
	return core.Address{19: 0x42}.Checksum()
}

// The page has no keccak, so it carries the allowed market IDs as constants. They must be
// exactly the IDs the Go decoder computes from the allowed market params.
func TestPageMorphoIDsMatchTheDecoder(t *testing.T) {
	src, err := os.ReadFile("web/src/morpho.ts")
	if err != nil {
		t.Fatal(err)
	}
	block := string(src)
	start := strings.Index(block, "const MORPHO_IDS = new Set([")
	end := strings.Index(block[start:], "]);")
	if start < 0 || end < 0 {
		t.Fatal("MORPHO_IDS not found")
	}
	page := map[string]bool{}
	for _, m := range regexp.MustCompile(`"([0-9a-f]{64})"`).FindAllStringSubmatch(block[start:start+end], -1) {
		page[m[1]] = true
	}
	want := decode.MorphoAllowedMarketIDs()
	if len(page) != len(want) {
		t.Fatalf("page has %d IDs, decoder %d", len(page), len(want))
	}
	for _, id := range want {
		if !page[hex.EncodeToString(id[:])] {
			t.Errorf("page lacks %x", id)
		}
	}
	for _, m := range morpho.AllMarkets() {
		id := m.Params.ID()
		if !page[hex.EncodeToString(id[:])] {
			t.Errorf("market %s is not allowed by the page", m.Key)
		}
	}
}
