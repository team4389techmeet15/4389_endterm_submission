// Package morpho is the pure domain of Morpho on Ethereum Sepolia (DA-100,
// docs/design/morpho-plan.md): the pinned Morpho Blue markets and Morpho Vaults, market
// IDs, ABI builders for every call the app signs, the shares math, and position health.
// It imports no network, store, or UI package. Every address and selector here was
// checked on Sepolia on 2026-11-29 (plan sections 2.1 and 2.2).
package morpho

import (
	"errors"
	"fmt"
	"math/big"
	"strings"

	"accesslayer/internal/core"

	"github.com/ethereum/go-ethereum/crypto"
)

// Pinned Morpho contracts on Ethereum Sepolia.
var (
	Blue           = must("0xd011EE229E7459ba1ddd22631eF7bF528d424A14")
	AdaptiveIRM    = must("0x8C5dDCD3F601c91D1BF51c8ec26066010ACAbA7c")
	VaultV1Factory = must("0x98CbFE4053ad6778E0E3435943aC821f565D0b03")
	VaultV2Factory = must("0xb3fE2D5f8Af90f194B01db546397058Fcebb85D1")
	OracleFactory  = must("0xa6c843fc53aAf6EF1d173C4710B26419667bF6CD")
	// ChainlinkOracle is the factory-made MorphoChainlinkOracleV2 over the Chainlink
	// ETH / USD feed, for an 18-decimal collateral and a 6-decimal loan token
	// (isMorphoChainlinkOracleV2 is true; BASE_FEED_1 is 0x694AA1769357215DE4FAC081bf1f309aDC325306).
	// Markets the app creates use it.
	ChainlinkOracle = must("0xc28ba0dDdFB304352c9455211e7686820d35b9c4")

	USDC     = must("0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238") // Sepolia USDC (Circle), also the app's Uniswap USDC
	AaveUSDC = must("0x94a9D9AC8a22534E3FaCa9F4e7F2E2cf85d5E4C8") // the Aave V3 Sepolia faucet USDC
	WETH9    = must("0xfFf9976782d46CC05630D1f6eBAb18b2324d6B14")
)

// Token is an ERC-20 the pinned markets and vaults use.
type Token struct {
	Symbol   string
	Address  core.Address
	Decimals uint8
}

var (
	TokenUSDC     = Token{"USDC", USDC, 6}
	TokenAaveUSDC = Token{"Aave USDC", AaveUSDC, 6}
	TokenWETH     = Token{"WETH", WETH9, 18}
)

// MarketParams is Morpho Blue's MarketParams struct.
type MarketParams struct {
	LoanToken       core.Address
	CollateralToken core.Address
	Oracle          core.Address
	IRM             core.Address
	LLTV            *big.Int // 18 decimals
}

// ID is keccak256(abi.encode(params)), Morpho Blue's market ID.
func (p MarketParams) ID() [32]byte {
	var id [32]byte
	copy(id[:], crypto.Keccak256(p.words()))
	return id
}

func (p MarketParams) words() []byte {
	out := make([]byte, 0, 5*32)
	for _, a := range []core.Address{p.LoanToken, p.CollateralToken, p.Oracle, p.IRM} {
		out = append(out, addrWord(a)...)
	}
	return append(out, uintWord(p.LLTV)...)
}

// Market is one pinned Morpho Blue market.
type Market struct {
	Key        string // chat and API name, such as "weth-usdc"
	Name       string
	Loan       Token
	Collateral Token
	Params     MarketParams
}

// Vault is one Morpho Vault (ERC-4626): MetaMorpho V1.1 (Version 1) or Vault V2
// (Version 2). Own is a vault the signer created and owns, not on the pinned list.
type Vault struct {
	Key     string
	Name    string
	Address core.Address
	Asset   Token
	Version int
	Own     bool
}

var lltv86 = new(big.Int).Mul(big.NewInt(86), new(big.Int).Exp(big.NewInt(10), big.NewInt(16), nil))

// Market creation (DA-100): the app creates only markets in a fixed space, so the wallet
// bridge can check every market independently. Loan USDC or Aave USDC, collateral WETH,
// the Adaptive Curve IRM, the factory-made Chainlink oracle, and an enabled LLTV
// (isLltvEnabled was true for each on 2026-11-29).
var EnabledLLTVs = []string{"38.5", "62.5", "77", "86", "91.5", "94.5", "96.5", "98"}

// LLTVFromPercent parses one of EnabledLLTVs.
func LLTVFromPercent(pct string) (*big.Int, bool) {
	pct = strings.TrimSuffix(strings.TrimSpace(pct), "%")
	for _, e := range EnabledLLTVs {
		if e == pct {
			whole, frac, _ := strings.Cut(e, ".")
			s := whole + frac + strings.Repeat("0", 16-len(frac))
			n, _ := new(big.Int).SetString(s, 10)
			return n, true
		}
	}
	return nil, false
}

// LLTVPercent formats an LLTV (18 decimals) as a percent, such as "91.5".
func LLTVPercent(lltv *big.Int) string {
	q, r := new(big.Int).QuoRem(lltv, new(big.Int).Exp(big.NewInt(10), big.NewInt(16), nil), new(big.Int))
	if r.Sign() == 0 {
		return q.String()
	}
	tenth := new(big.Int).Quo(r, new(big.Int).Exp(big.NewInt(10), big.NewInt(15), nil))
	return fmt.Sprintf("%s.%s", q, tenth)
}

// spaceMarkets are every market of the creation space that is not already pinned.
func spaceMarkets() []Market {
	var out []Market
	for _, loan := range []Token{TokenUSDC, TokenAaveUSDC} {
		prefix := "weth-usdc"
		if loan.Address == AaveUSDC {
			prefix = "weth-aave-usdc"
		}
		for _, pct := range EnabledLLTVs {
			if pct == "86" {
				continue // the pinned 86% markets
			}
			l, _ := LLTVFromPercent(pct)
			// A decimal point would be read as an amount and hidden from a hosted model,
			// so keys write it as "p" (weth-usdc-91p5).
			out = append(out, Market{Key: prefix + "-" + strings.ReplaceAll(pct, ".", "p"), Name: fmt.Sprintf("WETH collateral, %s loan, %s%% LLTV", loan.Symbol, pct), Loan: loan, Collateral: TokenWETH,
				Params: MarketParams{LoanToken: loan.Address, CollateralToken: WETH9, Oracle: ChainlinkOracle, IRM: AdaptiveIRM, LLTV: l}})
		}
	}
	return out
}

// AllMarkets are the pinned markets and the creation space. A market of the space may not
// exist on chain yet; the app reads market(id).lastUpdate to know.
func AllMarkets() []Market { return append(Markets(), spaceMarkets()...) }

// Markets are the pinned markets. Each oracle priced WETH at the Chainlink ETH / USD
// answer (1,624.05 USD) on 2026-11-29, and each uses the enabled Adaptive Curve IRM.
var markets = []Market{
	{Key: "weth-usdc", Name: "WETH collateral, USDC loan, 86% LLTV", Loan: TokenUSDC, Collateral: TokenWETH, Params: MarketParams{
		LoanToken: USDC, CollateralToken: WETH9, Oracle: must("0xc28ba0dDdFB304352c9455211e7686820d35b9c4"), IRM: AdaptiveIRM, LLTV: lltv86}},
	{Key: "weth-aave-usdc", Name: "WETH collateral, Aave USDC loan, 86% LLTV", Loan: TokenAaveUSDC, Collateral: TokenWETH, Params: MarketParams{
		LoanToken: AaveUSDC, CollateralToken: WETH9, Oracle: must("0xFf74A867124d6052dAa2E91B945Ca7560F5288b7"), IRM: AdaptiveIRM, LLTV: lltv86}},
}

// Vaults are the pinned vaults: each isMetaMorpho on the V1.1 factory and points at Blue.
var vaults = []Vault{
	{Key: "optimex-usdc", Name: "Optimex USDC Vault", Address: must("0x74E591d403Ac4D47d8F3fAe9bf77B271AA807FCA"), Asset: TokenUSDC},
	{Key: "test-usdc", Name: "Test USDC vault", Address: must("0xA576d84ae7C0fc499Ec5a94bfc7F876976B1d088"), Asset: TokenUSDC},
	{Key: "c4-usdc", Name: "C4 USDC Vault", Address: must("0xF0Ef1686a0C408DDb5Ad0A62A0e88e0864Eaf8b3"), Asset: TokenUSDC},
	// Vault V2: isVaultV2 on VaultV2Factory, no gates, all assets in its liquidity adapter
	// (read on 2026-11-29).
	{Key: "morpho-usdc-v2", Name: "Morpho Sepolia USDC Test Vault (V2)", Address: must("0xa359e60F9D0D76e727CFd390B03435846bE7B8c1"), Asset: TokenUSDC, Version: 2},
}

// Markets returns a copy of the pinned markets.
func Markets() []Market { return append([]Market(nil), markets...) }

// Vaults returns a copy of the pinned vaults.
func Vaults() []Vault {
	out := append([]Vault(nil), vaults...)
	for i := range out {
		if out[i].Version == 0 {
			out[i].Version = 1
		}
	}
	return out
}

// TokenByAddress finds a pinned token.
func TokenByAddress(a core.Address) (Token, bool) {
	for _, t := range []Token{TokenUSDC, TokenAaveUSDC, TokenWETH} {
		if t.Address == a {
			return t, true
		}
	}
	return Token{}, false
}

// TokenBySymbol finds a pinned token by symbol: USDC, "Aave USDC" (or AUSDC), or WETH.
func TokenBySymbol(s string) (Token, bool) {
	switch strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(s), " ", "")) {
	case "USDC":
		return TokenUSDC, true
	case "AAVEUSDC", "AUSDC":
		return TokenAaveUSDC, true
	case "WETH", "ETH":
		return TokenWETH, true
	}
	return Token{}, false
}

// MarketByKey finds a pinned market, or a market of the creation space, by its key.
func MarketByKey(key string) (Market, bool) {
	key = strings.TrimSuffix(strings.TrimSpace(key), "%")
	if i := strings.LastIndex(key, "-"); i >= 0 {
		key = key[:i] + strings.ReplaceAll(key[i:], ".", "p") // weth-usdc-91.5 is weth-usdc-91p5
	}
	if strings.EqualFold(key, "weth-usdc-86") {
		key = "weth-usdc"
	}
	for _, m := range AllMarkets() {
		if strings.EqualFold(m.Key, strings.TrimSpace(key)) {
			return m, true
		}
	}
	return Market{}, false
}

// VaultByKey finds a pinned vault by its key.
func VaultByKey(key string) (Vault, bool) {
	for _, v := range vaults {
		if v.Version == 0 {
			v.Version = 1
		}
		if strings.EqualFold(v.Key, strings.TrimSpace(key)) {
			return v, true
		}
	}
	return Vault{}, false
}

// ErrParams is an action this package refuses to encode.
var ErrParams = errors.New("morpho: invalid parameters")

// Approve is ERC-20 approve(spender, amount) on token. A zero amount resets an approval.
func Approve(spender core.Address, amount *big.Int) ([]byte, error) {
	if spender.IsZero() || !uint256(amount) {
		return nil, ErrParams
	}
	return encode("approve(address,uint256)", addrWord(spender), uintWord(amount)), nil
}

// VaultDeposit is ERC-4626 deposit(assets, receiver).
func VaultDeposit(assets *big.Int, receiver core.Address) ([]byte, error) {
	if !positive(assets) || receiver.IsZero() {
		return nil, ErrParams
	}
	return encode("deposit(uint256,address)", uintWord(assets), addrWord(receiver)), nil
}

// VaultWithdraw is ERC-4626 withdraw(assets, receiver, owner).
func VaultWithdraw(assets *big.Int, receiver, owner core.Address) ([]byte, error) {
	if !positive(assets) || receiver.IsZero() || owner.IsZero() {
		return nil, ErrParams
	}
	return encode("withdraw(uint256,address,address)", uintWord(assets), addrWord(receiver), addrWord(owner)), nil
}

// VaultRedeem is ERC-4626 redeem(shares, receiver, owner).
func VaultRedeem(shares *big.Int, receiver, owner core.Address) ([]byte, error) {
	if !positive(shares) || receiver.IsZero() || owner.IsZero() {
		return nil, ErrParams
	}
	return encode("redeem(uint256,address,address)", uintWord(shares), addrWord(receiver), addrWord(owner)), nil
}

const tuple = "(address,address,address,address,uint256)"

// emptyBytes is the trailing empty `bytes data` argument: its offset word is set by the
// caller, then a zero length.
func withEmptyBytes(head [][]byte) []byte {
	offset := big.NewInt(int64((len(head) + 1) * 32)) // head words plus the offset word itself
	words := append(head, uintWord(offset), make([]byte, 32))
	out := []byte{}
	for _, w := range words {
		out = append(out, w...)
	}
	return out
}

// Supply is supply(params, assets, 0, onBehalf, "").
func Supply(p MarketParams, assets *big.Int, onBehalf core.Address) ([]byte, error) {
	if !positive(assets) || onBehalf.IsZero() {
		return nil, ErrParams
	}
	head := append(splitWords(p.words()), uintWord(assets), make([]byte, 32), addrWord(onBehalf))
	return append(selector("supply("+tuple+",uint256,uint256,address,bytes)"), withEmptyBytes(head)...), nil
}

// Withdraw is withdraw(params, assets, shares, onBehalf, receiver); exactly one of assets
// and shares is positive.
func Withdraw(p MarketParams, assets, shares *big.Int, onBehalf, receiver core.Address) ([]byte, error) {
	if !oneOf(assets, shares) || onBehalf.IsZero() || receiver.IsZero() {
		return nil, ErrParams
	}
	return encode("withdraw("+tuple+",uint256,uint256,address,address)", append(splitWords(p.words()), uintWord(assets), uintWord(shares), addrWord(onBehalf), addrWord(receiver))...), nil
}

// Borrow is borrow(params, assets, 0, onBehalf, receiver).
func Borrow(p MarketParams, assets *big.Int, onBehalf, receiver core.Address) ([]byte, error) {
	if !positive(assets) || onBehalf.IsZero() || receiver.IsZero() {
		return nil, ErrParams
	}
	return encode("borrow("+tuple+",uint256,uint256,address,address)", append(splitWords(p.words()), uintWord(assets), make([]byte, 32), addrWord(onBehalf), addrWord(receiver))...), nil
}

// Repay is repay(params, assets, shares, onBehalf, ""); exactly one of assets and shares
// is positive. Repaying a whole debt uses shares, so no dust is left.
func Repay(p MarketParams, assets, shares *big.Int, onBehalf core.Address) ([]byte, error) {
	if !oneOf(assets, shares) || onBehalf.IsZero() {
		return nil, ErrParams
	}
	head := append(splitWords(p.words()), uintWord(assets), uintWord(shares), addrWord(onBehalf))
	return append(selector("repay("+tuple+",uint256,uint256,address,bytes)"), withEmptyBytes(head)...), nil
}

// SupplyCollateral is supplyCollateral(params, assets, onBehalf, "").
func SupplyCollateral(p MarketParams, assets *big.Int, onBehalf core.Address) ([]byte, error) {
	if !positive(assets) || onBehalf.IsZero() {
		return nil, ErrParams
	}
	head := append(splitWords(p.words()), uintWord(assets), addrWord(onBehalf))
	return append(selector("supplyCollateral("+tuple+",uint256,address,bytes)"), withEmptyBytes(head)...), nil
}

// WithdrawCollateral is withdrawCollateral(params, assets, onBehalf, receiver).
func WithdrawCollateral(p MarketParams, assets *big.Int, onBehalf, receiver core.Address) ([]byte, error) {
	if !positive(assets) || onBehalf.IsZero() || receiver.IsZero() {
		return nil, ErrParams
	}
	return encode("withdrawCollateral("+tuple+",uint256,address,address)", append(splitWords(p.words()), uintWord(assets), addrWord(onBehalf), addrWord(receiver))...), nil
}

// CreateMarket is Morpho Blue createMarket(params).
func CreateMarket(p MarketParams) ([]byte, error) {
	if p.LoanToken.IsZero() || p.CollateralToken.IsZero() || !uint256(p.LLTV) {
		return nil, ErrParams
	}
	return encode("createMarket("+tuple+")", splitWords(p.words())...), nil
}

// Liquidate is liquidate(params, borrower, seizedAssets, repaidShares, ""); exactly one
// of seizedAssets and repaidShares is positive.
func Liquidate(p MarketParams, borrower core.Address, seized, repaidShares *big.Int) ([]byte, error) {
	if borrower.IsZero() || !oneOf(seized, repaidShares) {
		return nil, ErrParams
	}
	head := append(splitWords(p.words()), addrWord(borrower), uintWord(seized), uintWord(repaidShares))
	return append(selector("liquidate("+tuple+",address,uint256,uint256,bytes)"), withEmptyBytes(head)...), nil
}

// MaxTimelock and MaxFee are MetaMorpho V1.1's bounds (ConstantsLib).
var (
	MaxTimelock = big.NewInt(2 * 7 * 24 * 3600)
	MaxFee      = new(big.Int).Quo(wad, big.NewInt(2))
)

// MaxNameLength bounds a vault name or symbol the app sends.
const MaxNameLength = 48

// ValidName is printable ASCII without quotes or backslashes, 1 to MaxNameLength long.
func ValidName(s string) bool {
	if len(s) == 0 || len(s) > MaxNameLength {
		return false
	}
	for _, r := range s {
		if r < 0x20 || r > 0x7e || r == '"' || r == '\\' || r == '`' {
			return false
		}
	}
	return true
}

// CreateMetaMorpho is MetaMorpho Factory V1.1 createMetaMorpho(owner, timelock, asset,
// name, symbol, salt).
func CreateMetaMorpho(owner core.Address, timelock *big.Int, asset core.Address, name, symbol string, salt [32]byte) ([]byte, error) {
	if owner.IsZero() || asset.IsZero() || !uint256(timelock) || timelock.Cmp(MaxTimelock) > 0 || !ValidName(name) || !ValidName(symbol) {
		return nil, ErrParams
	}
	nameEnc, symEnc := stringTail(name), stringTail(symbol)
	head := [][]byte{addrWord(owner), uintWord(timelock), addrWord(asset), uintWord(big.NewInt(6 * 32)), uintWord(big.NewInt(int64(6*32 + len(nameEnc)))), salt[:]}
	out := selector("createMetaMorpho(address,uint256,address,string,string,bytes32)")
	for _, w := range head {
		out = append(out, w...)
	}
	return append(append(out, nameEnc...), symEnc...), nil
}

func stringTail(s string) []byte {
	out := uintWord(big.NewInt(int64(len(s))))
	padded := make([]byte, (len(s)+31)/32*32)
	copy(padded, s)
	return append(out, padded...)
}

// SubmitCap is MetaMorpho submitCap(params, newSupplyCap).
func SubmitCap(p MarketParams, cap *big.Int) ([]byte, error) {
	if !uint256(cap) || cap.BitLen() > 184 {
		return nil, ErrParams
	}
	return encode("submitCap("+tuple+",uint256)", append(splitWords(p.words()), uintWord(cap))...), nil
}

// AcceptCap is MetaMorpho acceptCap(params), callable once the cap's timelock passed.
func AcceptCap(p MarketParams) ([]byte, error) {
	return encode("acceptCap("+tuple+")", splitWords(p.words())...), nil
}

// SetSupplyQueue is MetaMorpho setSupplyQueue(ids).
func SetSupplyQueue(ids [][32]byte) ([]byte, error) {
	if len(ids) == 0 || len(ids) > 30 {
		return nil, ErrParams
	}
	words := [][]byte{uintWord(big.NewInt(32)), uintWord(big.NewInt(int64(len(ids))))}
	for _, id := range ids {
		words = append(words, append([]byte{}, id[:]...))
	}
	return encode("setSupplyQueue(bytes32[])", words...), nil
}

// Allocation is one MarketAllocation of reallocate: the vault's target supply in a
// market. MaxAssets (2^256-1) on the last one supplies everything withdrawn before it.
type Allocation struct {
	Params MarketParams
	Assets *big.Int
}

// MaxAssets is type(uint256).max.
var MaxAssets = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))

// Reallocate is MetaMorpho reallocate(allocations).
func Reallocate(allocs []Allocation) ([]byte, error) {
	if len(allocs) < 2 || len(allocs) > 30 {
		return nil, ErrParams
	}
	words := [][]byte{uintWord(big.NewInt(32)), uintWord(big.NewInt(int64(len(allocs))))}
	for _, a := range allocs {
		if !uint256(a.Assets) {
			return nil, ErrParams
		}
		words = append(append(words, splitWords(a.Params.words())...), uintWord(a.Assets))
	}
	return encode("reallocate(((address,address,address,address,uint256),uint256)[])", words...), nil
}

// SetFeeRecipient is MetaMorpho setFeeRecipient(recipient).
func SetFeeRecipient(recipient core.Address) ([]byte, error) {
	if recipient.IsZero() {
		return nil, ErrParams
	}
	return encode("setFeeRecipient(address)", addrWord(recipient)), nil
}

// SetFee is MetaMorpho setFee(fee), at most MaxFee (50%).
func SetFee(fee *big.Int) ([]byte, error) {
	if !uint256(fee) || fee.Cmp(MaxFee) > 0 {
		return nil, ErrParams
	}
	return encode("setFee(uint256)", uintWord(fee)), nil
}

// SetName is MetaMorpho V1.1 setName(name), which only the vault owner may call.
func SetName(name string) ([]byte, error) { return setString("setName(string)", name) }

// SetSymbol is MetaMorpho V1.1 setSymbol(symbol), which only the vault owner may call.
func SetSymbol(symbol string) ([]byte, error) { return setString("setSymbol(string)", symbol) }

func setString(sig, s string) ([]byte, error) {
	if !ValidName(s) {
		return nil, ErrParams
	}
	return append(encode(sig, uintWord(big.NewInt(32))), stringTail(s)...), nil
}

// LiquidationIncentive is Morpho Blue's LIF: min(1.15, 1 / (1 - 0.3 * (1 - lltv))), WAD.
func LiquidationIncentive(lltv *big.Int) *big.Int {
	cursor := new(big.Int).Quo(new(big.Int).Mul(big.NewInt(3), wad), big.NewInt(10))
	maxLIF := new(big.Int).Quo(new(big.Int).Mul(big.NewInt(115), wad), big.NewInt(100))
	denom := new(big.Int).Sub(wad, mulDiv(cursor, new(big.Int).Sub(wad, lltv), wad, false))
	lif := mulDiv(wad, wad, denom, false)
	if lif.Cmp(maxLIF) > 0 {
		return maxLIF
	}
	return lif
}

// SeizedFor is the collateral Morpho Blue seizes for repaying repaidAssets at price
// (liquidate's repaidShares path): repaidAssets * LIF / 1e18 * 1e36 / price, rounded down.
func SeizedFor(repaidAssets, price, lltv *big.Int) *big.Int {
	return mulDiv(mulDiv(repaidAssets, LiquidationIncentive(lltv), wad, false), oracleScale, price, false)
}

// Event topics the app reads.
var (
	TopicBorrow    = crypto.Keccak256Hash([]byte("Borrow(bytes32,address,address,address,uint256,uint256)"))
	TopicLiquidate = crypto.Keccak256Hash([]byte("Liquidate(bytes32,address,address,uint256,uint256,uint256,uint256,uint256)"))
	TopicSetName   = crypto.Keccak256Hash([]byte("SetName(string)"))
	TopicSetSymbol = crypto.Keccak256Hash([]byte("SetSymbol(string)"))
)

// Vault setters, for matching a wrapped rename to its event.
var (
	SelSetName   = selector("setName(string)")
	SelSetSymbol = selector("setSymbol(string)")
)

// Read calls, for the app's read passes.
var (
	SelMarket        = selector("market(bytes32)")           // (supplyAssets, supplyShares, borrowAssets, borrowShares, lastUpdate, fee)
	SelPosition      = selector("position(bytes32,address)") // (supplyShares, borrowShares, collateral)
	SelIDToParams    = selector("idToMarketParams(bytes32)") // MarketParams
	SelPrice         = selector("price()")                   // oracle price, scaled by 1e36
	SelBorrowRate    = selector("borrowRateView(" + tuple + ",(uint128,uint128,uint128,uint128,uint128,uint128))")
	SelTotalAssets   = selector("totalAssets()")
	SelTotalSupply   = selector("totalSupply()")
	SelBalanceOf     = selector("balanceOf(address)")
	SelAllowance     = selector("allowance(address,address)")
	SelConvertAssets = selector("convertToAssets(uint256)")
	SelPreviewDep    = selector("previewDeposit(uint256)")
	SelMaxWithdraw   = selector("maxWithdraw(address)")
	SelMaxRedeem     = selector("maxRedeem(address)")
	SelAsset         = selector("asset()")
	SelMorpho        = selector("MORPHO()")
	SelCurator       = selector("curator()")
	SelTimelock      = selector("timelock()")
	SelFee           = selector("fee()")

	SelOwner          = selector("owner()")
	SelName           = selector("name()")
	SelSymbol         = selector("symbol()")
	SelConfig         = selector("config(bytes32)")     // (uint184 cap, bool enabled, uint64 removableAt)
	SelPendingCap     = selector("pendingCap(bytes32)") // (uint192 value, uint64 validAt)
	SelSupplyQueueLen = selector("supplyQueueLength()")
	SelSupplyQueue    = selector("supplyQueue(uint256)")
	SelFeeRecipient   = selector("feeRecipient()")
	SelIsMetaMorpho   = selector("isMetaMorpho(address)")
	SelIsVaultV2      = selector("isVaultV2(address)")
	SelPreviewRedeem  = selector("previewRedeem(uint256)")
	SelLiquidityAdapt = selector("liquidityAdapter()")
	SelPerfFee        = selector("performanceFee()")
	SelMgmtFee        = selector("managementFee()")
	// Vault V2 gates: a non-zero gate can refuse deposits or withdrawals, so the app
	// offers a V2 vault only while every gate is zero.
	SelV2Gates = [][]byte{selector("receiveSharesGate()"), selector("sendSharesGate()"), selector("receiveAssetsGate()"), selector("sendAssetsGate()")}
)

// Call is selector followed by words, for read calls.
func Call(sel []byte, words ...[]byte) []byte {
	out := append([]byte{}, sel...)
	for _, w := range words {
		out = append(out, w...)
	}
	return out
}

// Word helpers for read calls.
func AddrWord(a core.Address) []byte { return addrWord(a) }
func UintWord(n *big.Int) []byte     { return uintWord(n) }
func IDWord(id [32]byte) []byte      { return append([]byte{}, id[:]...) }

// Shares math of Morpho Blue (SharesMathLib): virtual shares 1e6 and virtual assets 1.
var (
	virtualShares = big.NewInt(1_000_000)
	virtualAssets = big.NewInt(1)
	wad           = new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)
	oracleScale   = new(big.Int).Exp(big.NewInt(10), big.NewInt(36), nil)
)

// ToAssetsDown converts shares to assets, rounding down (a lender's balance).
func ToAssetsDown(shares, totalAssets, totalShares *big.Int) *big.Int {
	return mulDiv(shares, add(totalAssets, virtualAssets), add(totalShares, virtualShares), false)
}

// ToAssetsUp converts shares to assets, rounding up (a borrower's debt).
func ToAssetsUp(shares, totalAssets, totalShares *big.Int) *big.Int {
	return mulDiv(shares, add(totalAssets, virtualAssets), add(totalShares, virtualShares), true)
}

// ToSharesDown converts assets to shares, rounding down.
func ToSharesDown(assets, totalAssets, totalShares *big.Int) *big.Int {
	return mulDiv(assets, add(totalShares, virtualShares), add(totalAssets, virtualAssets), false)
}

// Health of a borrow position at an oracle price (scaled 1e36).
type Health struct {
	Borrowed     *big.Int // loan token base units, rounded up
	MaxBorrow    *big.Int // collateral * price / 1e36 * lltv / 1e18
	Factor       *big.Int // MaxBorrow * 1e18 / Borrowed; nil without debt
	LiquidationP *big.Int // oracle price (1e36 scale) at which Factor reaches 1; nil without debt
}

// PositionHealth computes health the way Morpho Blue's _isHealthy does.
func PositionHealth(borrowShares, collateral, totalBorrowAssets, totalBorrowShares, price, lltv *big.Int) Health {
	h := Health{Borrowed: ToAssetsUp(borrowShares, totalBorrowAssets, totalBorrowShares)}
	h.MaxBorrow = mulDiv(mulDiv(collateral, price, oracleScale, false), lltv, wad, false)
	if h.Borrowed.Sign() == 0 {
		return h
	}
	h.Factor = mulDiv(h.MaxBorrow, wad, h.Borrowed, false)
	denom := new(big.Int).Mul(collateral, lltv)
	if denom.Sign() > 0 {
		h.LiquidationP = mulDiv(new(big.Int).Mul(h.Borrowed, oracleScale), wad, denom, true)
	}
	return h
}

// OraclePriceUSD converts an oracle price (1e36 scale, loan per collateral) to the loan
// token's units per one whole collateral token, as a decimal string with two places.
func OraclePriceUSD(price *big.Int, collateralDecimals, loanDecimals uint8) string {
	perWhole := new(big.Int).Mul(price, new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(collateralDecimals)), nil))
	perWhole.Quo(perWhole, oracleScale) // loan base units per whole collateral
	scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(loanDecimals)), nil)
	whole, frac := new(big.Int).QuoRem(perWhole, scale, new(big.Int))
	cents := new(big.Int).Quo(new(big.Int).Mul(frac, big.NewInt(100)), scale)
	return fmt.Sprintf("%s.%02d", whole, cents)
}

func mulDiv(a, b, d *big.Int, up bool) *big.Int {
	n := new(big.Int).Mul(a, b)
	if d.Sign() == 0 {
		return new(big.Int)
	}
	if up {
		n.Add(n, new(big.Int).Sub(d, big.NewInt(1)))
	}
	return n.Quo(n, d)
}

func add(a, b *big.Int) *big.Int { return new(big.Int).Add(a, b) }

func positive(n *big.Int) bool { return n != nil && n.Sign() > 0 && n.BitLen() <= 256 }
func uint256(n *big.Int) bool  { return n != nil && n.Sign() >= 0 && n.BitLen() <= 256 }

func oneOf(assets, shares *big.Int) bool {
	if !uint256(assets) || !uint256(shares) {
		return false
	}
	return (assets.Sign() > 0) != (shares.Sign() > 0)
}

func selector(sig string) []byte { return crypto.Keccak256([]byte(sig))[:4] }

func encode(sig string, words ...[]byte) []byte {
	out := selector(sig)
	for _, w := range words {
		out = append(out, w...)
	}
	return out
}

func splitWords(b []byte) [][]byte {
	out := make([][]byte, 0, len(b)/32)
	for i := 0; i+32 <= len(b); i += 32 {
		out = append(out, b[i:i+32])
	}
	return out
}

func addrWord(a core.Address) []byte {
	w := make([]byte, 32)
	copy(w[12:], a[:])
	return w
}

func uintWord(n *big.Int) []byte {
	if n == nil {
		return make([]byte, 32)
	}
	return n.FillBytes(make([]byte, 32))
}

// Must parses a checksummed address and panics on error, for pinned constants and tests.
func Must(s string) core.Address { return must(s) }

func must(s string) core.Address {
	a, err := core.ParseAddress(s)
	if err != nil {
		panic(err)
	}
	return a
}
