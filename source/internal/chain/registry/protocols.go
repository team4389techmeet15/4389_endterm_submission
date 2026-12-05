package registry

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"slices"
	"time"

	"accesslayer/internal/core"
)

// The record script (scripts/record-pinned-addresses.sh) writes the protocol lists and
// the token lists from chain reads at one block.
//
//go:embed protocols/*.json
var protocolLists embed.FS

var protocolFiles = map[core.ChainID]string{
	core.Sepolia: "protocols/sepolia.json",
	core.Anvil:   "protocols/anvil.json",
}

// Role names what a pinned contract does as a call target. The values are shared with the
// wallet bridge session and the bridge page, so they never change.
type Role string

const (
	RoleWETH            Role = "weth"
	RoleUniswapV3Router Role = "uniswap_v3_router"
	// RoleV3PositionManager is the Uniswap V3 NonfungiblePositionManager (Proposal DA-113).
	RoleV3PositionManager Role = "uniswap_v3_positions"
	RoleUniswapV2Router   Role = "uniswap_v2_router"
	RoleAavePool          Role = "aave_pool"
	RoleStETH             Role = "steth"
	RoleWstETH            Role = "wsteth"
	RoleRocketDepositPool Role = "rocket_deposit_pool"
	// RoleLighterMessaging is Lighter's L1CoreMessaging on Sepolia (DA-96).
	RoleLighterMessaging Role = "lighter_messaging"
	// RoleFlashDeployer is the CREATE2 deployer that deploys each user's flash receiver
	// (DA-87, DA-107).
	RoleFlashDeployer Role = "flash_create2_deployer"
	// RoleCanonicalBridge is the L1StandardBridge of an OP Stack chain, which takes ETH
	// deposits from Sepolia; RoleArbitrumInbox is the Arbitrum Sepolia Inbox; and
	// RoleCCTPMessenger is Circle's CCTP V2 TokenMessenger on Sepolia.
	RoleCanonicalBridge Role = "canonical_bridge"
	RoleArbitrumInbox   Role = "arbitrum_inbox"
	RoleCCTPMessenger   Role = "cctp_messenger"
)

// Names that Spender returns for the pinned contracts that pull tokens.
const (
	SpenderUniswapV3 = "Uniswap v3"
	// SpenderV3Positions names the position manager, which pulls the tokens of a liquidity
	// position it mints or increases.
	SpenderV3Positions = "Uniswap v3 positions"
	SpenderUniswapV2   = "Uniswap v2"
	SpenderAaveV3      = "Aave v3"
	SpenderLidoWstETH  = "Lido wstETH"
	// VenueLighter names the Lighter messaging contract on the wallet page. It pulls no token.
	VenueLighter = "Lighter testnet"
	// SpenderCCTP names Circle's TokenMessenger, which burns the USDC it is approved for.
	SpenderCCTP = "Circle CCTP"
)

// Chain IDs of the destinations that the canonical bridges and CCTP reach from Sepolia,
// from the chain table in internal/core.
const (
	BaseSepolia     = uint64(core.BaseSepolia)
	OPSepolia       = uint64(core.OPSepolia)
	ArbitrumSepolia = uint64(core.ArbitrumSepolia)
)

// bridgeVenues are the names the wallet page shows for each destination's deposit contract.
var bridgeVenues = map[uint64]string{
	BaseSepolia: "Base Sepolia bridge", OPSepolia: "OP Sepolia bridge", ArbitrumSepolia: "Arbitrum Sepolia Inbox",
}

// Uniswap v3 rejects a pool fee of 1_000_000 or more (hundredths of a basis point).
const (
	maxUniswapFee = 999_999
	maxFeeTiers   = 8
	maxV2Pairs    = 16
	// Bounds of a price feed pin: decimals(), the description() length and the heartbeat.
	maxFeedDecimals    = 18
	maxFeedDescription = 64
	maxFeedHeartbeat   = 86_400
)

var (
	// ErrInvalidProtocols indicates malformed or inconsistent protocol list data.
	ErrInvalidProtocols = errors.New("registry: invalid protocol list")
	// ErrNoProtocols indicates an allowed chain that has no pinned protocol list.
	ErrNoProtocols = errors.New("registry: no protocols on this chain")
)

// Protocols holds the pinned protocol contracts for one allowed chain. A nil section, or a
// zero ENSUniversalResolver, is absent on that chain.
type Protocols struct {
	ChainID core.ChainID
	// VerifiedAtBlock is the source-chain block at which every address was read.
	VerifiedAtBlock      uint64
	WETH                 core.Address
	UniswapV3            *UniswapV3
	UniswapV2            *UniswapV2
	Aave                 *AaveV3
	Lido                 *Lido
	RocketPool           *RocketPool
	Lighter              *Lighter
	Flash                *Flash
	ENSUniversalResolver core.Address
	// ETHUSD pins the Chainlink ETH/USD feed that converts a US dollar amount to ETH.
	ETHUSD *PriceFeed
	// Bridges pins the canonical ETH bridges from Sepolia, and CCTP Circle's burn contract
	// and USDC on Sepolia. Both are Sepolia only.
	Bridges *CanonicalBridges
	CCTP    *CCTP
}

// CanonicalBridges pins the deposit contracts of each destination of a canonical ETH
// deposit from Sepolia.
type CanonicalBridges struct {
	BaseSepolia, OPSepolia OPStackBridge
	ArbitrumSepolia        ArbitrumBridge
}

// OPStackBridge pins an OP Stack chain's L1StandardBridge, the OptimismPortal that it
// deposits through, and the L1CrossDomainMessenger that the bridge must name.
type OPStackBridge struct {
	StandardBridge, Portal, Messenger core.Address
}

// ArbitrumBridge pins the Arbitrum Inbox that takes retryable tickets and the Bridge that
// the Inbox must name.
type ArbitrumBridge struct {
	Inbox, Bridge core.Address
}

// CCTP pins Circle's CCTP V2 TokenMessenger and the USDC it burns, a listed token.
type CCTP struct {
	TokenMessenger, USDC core.Address
}

// OPStack returns the OP Stack bridge of a destination chain.
func (b *CanonicalBridges) OPStack(dest uint64) (OPStackBridge, bool) {
	switch {
	case b == nil:
	case dest == BaseSepolia:
		return b.BaseSepolia, true
	case dest == OPSepolia:
		return b.OPSepolia, true
	}
	return OPStackBridge{}, false
}

// DepositTarget returns the contract that a deposit to dest calls: the L1StandardBridge
// of an OP Stack chain, or the Arbitrum Inbox.
func (b *CanonicalBridges) DepositTarget(dest uint64) (core.Address, bool) {
	if op, ok := b.OPStack(dest); ok {
		return op.StandardBridge, true
	}
	if b != nil && dest == ArbitrumSepolia {
		return b.ArbitrumSepolia.Inbox, true
	}
	return core.Address{}, false
}

// destination returns the destination chain whose deposit contract is a.
func (b *CanonicalBridges) destination(a core.Address) (uint64, bool) {
	for _, dest := range []uint64{BaseSepolia, OPSepolia, ArbitrumSepolia} {
		if t, ok := b.DepositTarget(dest); ok && t == a {
			return dest, true
		}
	}
	return 0, false
}

// PriceFeed pins a Chainlink AggregatorV3Interface feed: its proxy address, the decimals()
// and description() it must report, and its heartbeat, the longest time between two of its
// updates, after which its answer is stale.
type PriceFeed struct {
	Address     core.Address
	Decimals    uint8
	Description string
	Heartbeat   time.Duration
}

// UniswapV3 pins SwapRouter02 with its QuoterV2 and factory.
type UniswapV3 struct {
	Router02 core.Address
	QuoterV2 core.Address
	Factory  core.Address
	// FeeTiers lists the pool fees to quote, in hundredths of a basis point.
	FeeTiers []uint32
	// PositionManager is the NonfungiblePositionManager, and Pools the pools of the trading
	// and liquidity venue (V3TradeVenue). Both are absent on a chain without that venue.
	PositionManager core.Address
	Pools           []V3Pool
}

// UniswapV2 pins the V2 Router02 and factory, and the token pairs whose pair contract the
// record script found. Each pair holds two listed token symbols.
type UniswapV2 struct {
	Router02 core.Address
	Factory  core.Address
	Pairs    [][2]string
}

// AaveV3 pins one Aave v3 pool and its reserves, keyed by token registry symbol.
type AaveV3 struct {
	Pool     core.Address
	Reserves map[string]AaveReserve
}

// AaveReserve pins the receipt and debt tokens of one reserve.
type AaveReserve struct {
	AToken            core.Address
	VariableDebtToken core.Address
	// BorrowingEnabled and LTVBps are the reserve configuration as read at
	// Protocols.VerifiedAtBlock. Pool governance can change both, so they inform planning
	// only. A reserve with LTVBps 0 gives no borrowing power.
	BorrowingEnabled bool
	LTVBps           uint16
}

// Lido pins stETH and wstETH, both listed tokens.
type Lido struct {
	StETH  core.Address
	WstETH core.Address
}

// RocketPool pins RocketStorage, the deposit pool that it resolved at VerifiedAtBlock, and
// rETH, a listed token. The deposit pool can move in an upgrade, so a caller resolves it
// again before a deposit.
type RocketPool struct {
	Storage     core.Address
	DepositPool core.Address
	RETH        core.Address
}

// Lighter pins the testnet L1CoreMessaging contract, which takes Lighter orders,
// cancels and withdrawals from the account owner's own wallet (DA-96).
type Lighter struct {
	Messaging core.Address
}

// Flash pins the contracts of flash arbitrage (DA-87, DA-107): the Balancer V2 Vault that
// lends, its ProtocolFeesCollector, whose flash-loan fee must be zero, and the CREATE2
// deployer that deploys each user's receiver. The receiver address is derived from the
// deployer and the owner, so it is never pinned.
type Flash struct {
	BalancerVault         core.Address
	BalancerFeesCollector core.Address
	Create2Deployer       core.Address
}

type reserveFile struct {
	Symbol            string `json:"symbol"`
	AToken            string `json:"a_token"`
	VariableDebtToken string `json:"variable_debt_token"`
	BorrowingEnabled  bool   `json:"borrowing_enabled"`
	LTVBps            uint16 `json:"ltv_bps"`
}

type uniswapV3File struct {
	Router02        string       `json:"router02"`
	QuoterV2        string       `json:"quoter_v2"`
	Factory         string       `json:"factory"`
	FeeTiers        []uint32     `json:"fee_tiers"`
	PositionManager string       `json:"position_manager,omitempty"`
	Pools           []v3PoolFile `json:"pools,omitempty"`
}

// v3PoolFile is one pool of the venue: its address, its two listed token symbols and its fee.
type v3PoolFile struct {
	Address string   `json:"address"`
	Tokens  []string `json:"tokens"`
	Fee     uint32   `json:"fee"`
}

type uniswapV2File struct {
	Router02 string     `json:"router02"`
	Factory  string     `json:"factory"`
	Pairs    [][]string `json:"pairs"`
}

type aaveFile struct {
	Pool     string        `json:"pool"`
	Reserves []reserveFile `json:"reserves"`
}

type lidoFile struct {
	StETH  string `json:"steth"`
	WstETH string `json:"wsteth"`
}

type rocketPoolFile struct {
	Storage     string `json:"storage"`
	DepositPool string `json:"deposit_pool"`
	RETH        string `json:"reth"`
}

type lighterFile struct {
	Messaging string `json:"messaging"`
}

type flashFile struct {
	BalancerVault         string `json:"balancer_vault"`
	BalancerFeesCollector string `json:"balancer_fees_collector"`
	Create2Deployer       string `json:"create2_deployer"`
}

type opStackBridgeFile struct {
	StandardBridge string `json:"l1_standard_bridge"`
	Portal         string `json:"optimism_portal"`
	Messenger      string `json:"l1_cross_domain_messenger"`
}

type arbitrumBridgeFile struct {
	Inbox  string `json:"inbox"`
	Bridge string `json:"bridge"`
}

type bridgesFile struct {
	BaseSepolia     *opStackBridgeFile  `json:"base_sepolia"`
	OPSepolia       *opStackBridgeFile  `json:"op_sepolia"`
	ArbitrumSepolia *arbitrumBridgeFile `json:"arbitrum_sepolia"`
}

type cctpFile struct {
	TokenMessenger string `json:"token_messenger"`
	USDC           string `json:"usdc"`
}

type priceFeedFile struct {
	Address          string `json:"address"`
	Decimals         uint8  `json:"decimals"`
	Description      string `json:"description"`
	HeartbeatSeconds uint32 `json:"heartbeat_seconds"`
}

type protocolsFile struct {
	ChainID              uint64          `json:"chain_id"`
	Comment              string          `json:"comment,omitempty"`
	VerifiedAtBlock      uint64          `json:"verified_at_block"`
	WETH                 string          `json:"weth"`
	UniswapV3            *uniswapV3File  `json:"uniswap_v3,omitempty"`
	UniswapV2            *uniswapV2File  `json:"uniswap_v2,omitempty"`
	Aave                 *aaveFile       `json:"aave_v3,omitempty"`
	Lido                 *lidoFile       `json:"lido,omitempty"`
	RocketPool           *rocketPoolFile `json:"rocket_pool,omitempty"`
	Lighter              *lighterFile    `json:"lighter,omitempty"`
	Flash                *flashFile      `json:"flash,omitempty"`
	ENSUniversalResolver string          `json:"ens_universal_resolver,omitempty"`
	ETHUSDFeed           *priceFeedFile  `json:"eth_usd_feed,omitempty"`
	Bridges              *bridgesFile    `json:"canonical_bridges,omitempty"`
	CCTP                 *cctpFile       `json:"cctp,omitempty"`
}

// LoadProtocols returns the embedded protocol list for an allowed chain. Mainnet (chain
// ID 1) is refused with core.ErrMainnetRefused, and an allowed chain without a list
// returns ErrNoProtocols.
func LoadProtocols(chainID core.ChainID) (Protocols, error) {
	if err := chainID.Validate(); err != nil {
		return Protocols{}, err
	}
	path, ok := protocolFiles[chainID]
	if !ok {
		return Protocols{}, fmt.Errorf("%w: %d", ErrNoProtocols, uint64(chainID))
	}
	tokens, err := Load(chainID)
	if err != nil {
		return Protocols{}, err
	}
	data, err := protocolLists.ReadFile(path)
	if err != nil {
		return Protocols{}, err
	}
	return parseProtocols(data, tokens)
}

func parseProtocols(data []byte, tokens Registry) (Protocols, error) {
	if err := tokens.ChainID.Validate(); err != nil {
		return Protocols{}, err
	}
	var file protocolsFile
	if err := decodeStrict(data, &file); err != nil {
		return Protocols{}, fmt.Errorf("%w: %w", ErrInvalidProtocols, err)
	}
	if file.ChainID != uint64(tokens.ChainID) || file.VerifiedAtBlock == 0 {
		return Protocols{}, fmt.Errorf("%w: chain or verification block mismatch", ErrInvalidProtocols)
	}
	// Aave's Sepolia pool lists its own faucet tokens, and staking exists only on the
	// mainnet copy (docs/design/chain.md, sections 5.1 and 6).
	if tokens.ChainID == core.Sepolia {
		for name, present := range map[string]bool{
			"aave_v3": file.Aave != nil, "lido": file.Lido != nil, "rocket_pool": file.RocketPool != nil,
		} {
			if present {
				return Protocols{}, fmt.Errorf("%w: %s is not allowed on chain %d", ErrInvalidProtocols, name, uint64(core.Sepolia))
			}
		}
	}
	// Lighter's testnet settles on Sepolia only (DA-96), and the canonical bridges and CCTP
	// sign on Sepolia only (Proposals DA-109 and DA-110).
	for name, present := range map[string]bool{
		"lighter": file.Lighter != nil, "canonical_bridges": file.Bridges != nil, "cctp": file.CCTP != nil,
	} {
		if present && tokens.ChainID != core.Sepolia {
			return Protocols{}, fmt.Errorf("%w: %s is allowed on chain %d only", ErrInvalidProtocols, name, uint64(core.Sepolia))
		}
	}
	// The flash receiver swaps on the Sepolia WETH9/USDC pools (DA-87).
	if file.Flash != nil && (tokens.ChainID != core.Sepolia || file.UniswapV3 == nil) {
		return Protocols{}, fmt.Errorf("%w: flash is allowed on chain %d with uniswap_v3 only", ErrInvalidProtocols, uint64(core.Sepolia))
	}

	// Every pinned contract is a distinct, non-reserved address.
	seen := make(map[core.Address]bool)
	pin := func(name, raw string) (core.Address, error) {
		addr, err := ParseChecksumAddress(raw)
		if err != nil {
			return core.Address{}, fmt.Errorf("%w: invalid EIP-55 address for %s: %w", ErrInvalidProtocols, name, err)
		}
		if IsReserved(addr) || IsFrameworkContract(addr) || seen[addr] {
			return core.Address{}, fmt.Errorf("%w: reserved or duplicate address for %s", ErrInvalidProtocols, name)
		}
		seen[addr] = true
		return addr, nil
	}
	// A pinned contract that is not a token is never a listed token.
	contract := func(name, raw string) (core.Address, error) {
		addr, err := pin(name, raw)
		if err == nil && tokens.IsTokenContract(addr) {
			err = fmt.Errorf("%w: %s is a listed token", ErrInvalidProtocols, name)
		}
		return addr, err
	}
	// A pinned token is the listed token of its symbol.
	token := func(name, raw, symbol string) (core.Address, error) {
		addr, err := pin(name, raw)
		if err != nil {
			return core.Address{}, err
		}
		if listed, ok := tokens.BySymbol(symbol); !ok || listed.Symbol != symbol || listed.Address != addr {
			return core.Address{}, fmt.Errorf("%w: %s is not the listed %s token", ErrInvalidProtocols, name, symbol)
		}
		return addr, nil
	}

	out := Protocols{ChainID: tokens.ChainID, VerifiedAtBlock: file.VerifiedAtBlock}
	var err error
	if out.WETH, err = token("weth", file.WETH, "WETH"); err != nil {
		return Protocols{}, err
	}

	if u := file.UniswapV3; u != nil {
		uni := &UniswapV3{}
		if uni.Router02, err = contract("uniswap_v3.router02", u.Router02); err != nil {
			return Protocols{}, err
		}
		if uni.QuoterV2, err = contract("uniswap_v3.quoter_v2", u.QuoterV2); err != nil {
			return Protocols{}, err
		}
		if uni.Factory, err = contract("uniswap_v3.factory", u.Factory); err != nil {
			return Protocols{}, err
		}
		if len(u.FeeTiers) == 0 || len(u.FeeTiers) > maxFeeTiers {
			return Protocols{}, fmt.Errorf("%w: uniswap_v3 needs 1 to %d fee tiers", ErrInvalidProtocols, maxFeeTiers)
		}
		for _, fee := range u.FeeTiers {
			if fee == 0 || fee > maxUniswapFee || slices.Contains(uni.FeeTiers, fee) {
				return Protocols{}, fmt.Errorf("%w: invalid or duplicate uniswap_v3 fee tier %d", ErrInvalidProtocols, fee)
			}
			uni.FeeTiers = append(uni.FeeTiers, fee)
		}
		if (u.PositionManager == "") != (len(u.Pools) == 0) || len(u.Pools) > maxFeeTiers {
			return Protocols{}, fmt.Errorf("%w: uniswap_v3 needs both position_manager and 1 to %d pools, or neither", ErrInvalidProtocols, maxFeeTiers)
		}
		if u.PositionManager != "" {
			if uni.PositionManager, err = contract("uniswap_v3.position_manager", u.PositionManager); err != nil {
				return Protocols{}, err
			}
		}
		for i, f := range u.Pools {
			name := fmt.Sprintf("uniswap_v3.pools[%d]", i)
			addr, err := contract(name, f.Address)
			if err != nil {
				return Protocols{}, err
			}
			if len(f.Tokens) != 2 {
				return Protocols{}, fmt.Errorf("%w: %s needs two tokens", ErrInvalidProtocols, name)
			}
			a, okA := tokens.BySymbol(f.Tokens[0])
			b, okB := tokens.BySymbol(f.Tokens[1])
			if !okA || !okB || a.IsNative() || b.IsNative() || a.Symbol != f.Tokens[0] || b.Symbol != f.Tokens[1] ||
				bytes.Compare(a.Address[:], b.Address[:]) >= 0 || !slices.Contains(uni.FeeTiers, f.Fee) ||
				slices.ContainsFunc(uni.Pools, func(q V3Pool) bool { return q.Fee == f.Fee && q.Token0 == a.Address && q.Token1 == b.Address }) {
				return Protocols{}, fmt.Errorf("%w: %s needs two listed tokens in pool order and a distinct fee tier", ErrInvalidProtocols, name)
			}
			uni.Pools = append(uni.Pools, V3Pool{Address: addr, Token0: a.Address, Token1: b.Address, Fee: f.Fee})
		}
		out.UniswapV3 = uni
	}

	if u := file.UniswapV2; u != nil {
		v2 := &UniswapV2{}
		if v2.Router02, err = contract("uniswap_v2.router02", u.Router02); err != nil {
			return Protocols{}, err
		}
		if v2.Factory, err = contract("uniswap_v2.factory", u.Factory); err != nil {
			return Protocols{}, err
		}
		if len(u.Pairs) == 0 || len(u.Pairs) > maxV2Pairs {
			return Protocols{}, fmt.Errorf("%w: uniswap_v2 needs 1 to %d pairs", ErrInvalidProtocols, maxV2Pairs)
		}
		for _, raw := range u.Pairs {
			if len(raw) != 2 || raw[0] == raw[1] || !listedERC20Symbol(tokens, raw[0]) || !listedERC20Symbol(tokens, raw[1]) {
				return Protocols{}, fmt.Errorf("%w: invalid uniswap_v2 pair %q", ErrInvalidProtocols, raw)
			}
			pair := [2]string{raw[0], raw[1]}
			if slices.ContainsFunc(v2.Pairs, func(p [2]string) bool { return samePair(p, pair) }) {
				return Protocols{}, fmt.Errorf("%w: duplicate uniswap_v2 pair %q", ErrInvalidProtocols, raw)
			}
			v2.Pairs = append(v2.Pairs, pair)
		}
		out.UniswapV2 = v2
	}

	if a := file.Aave; a != nil {
		aave := &AaveV3{Reserves: make(map[string]AaveReserve, len(a.Reserves))}
		if aave.Pool, err = contract("aave_v3.pool", a.Pool); err != nil {
			return Protocols{}, err
		}
		if len(a.Reserves) == 0 {
			return Protocols{}, fmt.Errorf("%w: aave_v3 has no reserves", ErrInvalidProtocols)
		}
		for _, item := range a.Reserves {
			if !listedERC20Symbol(tokens, item.Symbol) {
				return Protocols{}, fmt.Errorf("%w: reserve %q is not a listed ERC-20 symbol", ErrInvalidProtocols, item.Symbol)
			}
			if _, dup := aave.Reserves[item.Symbol]; dup {
				return Protocols{}, fmt.Errorf("%w: duplicate reserve %q", ErrInvalidProtocols, item.Symbol)
			}
			if item.LTVBps > 10_000 {
				return Protocols{}, fmt.Errorf("%w: reserve %q ltv_bps over 10000", ErrInvalidProtocols, item.Symbol)
			}
			res := AaveReserve{BorrowingEnabled: item.BorrowingEnabled, LTVBps: item.LTVBps}
			if res.AToken, err = contract(item.Symbol+".a_token", item.AToken); err != nil {
				return Protocols{}, err
			}
			if res.VariableDebtToken, err = contract(item.Symbol+".variable_debt_token", item.VariableDebtToken); err != nil {
				return Protocols{}, err
			}
			aave.Reserves[item.Symbol] = res
		}
		out.Aave = aave
	}

	if l := file.Lido; l != nil {
		lido := &Lido{}
		if lido.StETH, err = token("lido.steth", l.StETH, "stETH"); err != nil {
			return Protocols{}, err
		}
		if lido.WstETH, err = token("lido.wsteth", l.WstETH, "wstETH"); err != nil {
			return Protocols{}, err
		}
		out.Lido = lido
	}

	if r := file.RocketPool; r != nil {
		rp := &RocketPool{}
		if rp.Storage, err = contract("rocket_pool.storage", r.Storage); err != nil {
			return Protocols{}, err
		}
		if rp.DepositPool, err = contract("rocket_pool.deposit_pool", r.DepositPool); err != nil {
			return Protocols{}, err
		}
		if rp.RETH, err = token("rocket_pool.reth", r.RETH, "rETH"); err != nil {
			return Protocols{}, err
		}
		out.RocketPool = rp
	}

	if l := file.Lighter; l != nil {
		lighter := &Lighter{}
		if lighter.Messaging, err = contract("lighter.messaging", l.Messaging); err != nil {
			return Protocols{}, err
		}
		out.Lighter = lighter
	}

	if f := file.Flash; f != nil {
		fl := &Flash{}
		if fl.BalancerVault, err = contract("flash.balancer_vault", f.BalancerVault); err != nil {
			return Protocols{}, err
		}
		if fl.BalancerFeesCollector, err = contract("flash.balancer_fees_collector", f.BalancerFeesCollector); err != nil {
			return Protocols{}, err
		}
		if fl.Create2Deployer, err = contract("flash.create2_deployer", f.Create2Deployer); err != nil {
			return Protocols{}, err
		}
		// The receiver address of an owner depends on the deployer, so only the canonical one.
		if fl.Create2Deployer != CREATE2Deployer {
			return Protocols{}, fmt.Errorf("%w: flash.create2_deployer is not the canonical CREATE2 deployer", ErrInvalidProtocols)
		}
		out.Flash = fl
	}

	if b := file.Bridges; b != nil {
		if b.BaseSepolia == nil || b.OPSepolia == nil || b.ArbitrumSepolia == nil {
			return Protocols{}, fmt.Errorf("%w: canonical_bridges needs base_sepolia, op_sepolia and arbitrum_sepolia", ErrInvalidProtocols)
		}
		bridges := &CanonicalBridges{}
		for _, op := range []struct {
			name string
			file *opStackBridgeFile
			dst  *OPStackBridge
		}{{"base_sepolia", b.BaseSepolia, &bridges.BaseSepolia}, {"op_sepolia", b.OPSepolia, &bridges.OPSepolia}} {
			if op.dst.StandardBridge, err = contract("canonical_bridges."+op.name+".l1_standard_bridge", op.file.StandardBridge); err != nil {
				return Protocols{}, err
			}
			if op.dst.Portal, err = contract("canonical_bridges."+op.name+".optimism_portal", op.file.Portal); err != nil {
				return Protocols{}, err
			}
			if op.dst.Messenger, err = contract("canonical_bridges."+op.name+".l1_cross_domain_messenger", op.file.Messenger); err != nil {
				return Protocols{}, err
			}
		}
		if bridges.ArbitrumSepolia.Inbox, err = contract("canonical_bridges.arbitrum_sepolia.inbox", b.ArbitrumSepolia.Inbox); err != nil {
			return Protocols{}, err
		}
		if bridges.ArbitrumSepolia.Bridge, err = contract("canonical_bridges.arbitrum_sepolia.bridge", b.ArbitrumSepolia.Bridge); err != nil {
			return Protocols{}, err
		}
		out.Bridges = bridges
	}

	if c := file.CCTP; c != nil {
		pins := &CCTP{}
		if pins.TokenMessenger, err = contract("cctp.token_messenger", c.TokenMessenger); err != nil {
			return Protocols{}, err
		}
		if pins.USDC, err = token("cctp.usdc", c.USDC, "USDC"); err != nil {
			return Protocols{}, err
		}
		out.CCTP = pins
	}

	if file.ENSUniversalResolver != "" {
		if out.ENSUniversalResolver, err = contract("ens_universal_resolver", file.ENSUniversalResolver); err != nil {
			return Protocols{}, err
		}
	}

	if f := file.ETHUSDFeed; f != nil {
		feed := &PriceFeed{Decimals: f.Decimals, Description: f.Description, Heartbeat: time.Duration(f.HeartbeatSeconds) * time.Second}
		if feed.Address, err = contract("eth_usd_feed.address", f.Address); err != nil {
			return Protocols{}, err
		}
		if f.Decimals == 0 || f.Decimals > maxFeedDecimals {
			return Protocols{}, fmt.Errorf("%w: eth_usd_feed.decimals must be 1 to %d", ErrInvalidProtocols, maxFeedDecimals)
		}
		if !printableASCII(f.Description, maxFeedDescription) {
			return Protocols{}, fmt.Errorf("%w: eth_usd_feed.description must be 1 to %d printable ASCII characters", ErrInvalidProtocols, maxFeedDescription)
		}
		if f.HeartbeatSeconds == 0 || f.HeartbeatSeconds > maxFeedHeartbeat {
			return Protocols{}, fmt.Errorf("%w: eth_usd_feed.heartbeat_seconds must be 1 to %d", ErrInvalidProtocols, maxFeedHeartbeat)
		}
		out.ETHUSD = feed
	}
	return out, nil
}

// printableASCII reports whether s holds 1 to max printable ASCII characters.
func printableASCII(s string, max int) bool {
	if s == "" || len(s) > max {
		return false
	}
	for i := range len(s) {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// listedERC20Symbol reports whether symbol is the exact symbol of a listed ERC-20 token.
func listedERC20Symbol(tokens Registry, symbol string) bool {
	tok, ok := tokens.BySymbol(symbol)
	return ok && !tok.IsNative() && tok.Symbol == symbol
}

func samePair(a, b [2]string) bool {
	return a == b || (a[0] == b[1] && a[1] == b[0])
}

// Role returns the call-target role of a pinned contract. Quoters, factories, Aave receipt
// and debt tokens, RocketStorage, rETH and the ENS resolver have no role.
func (p Protocols) Role(a core.Address) (Role, bool) {
	switch {
	case a.IsZero():
		return "", false
	case a == p.WETH:
		return RoleWETH, true
	case p.UniswapV3 != nil && a == p.UniswapV3.Router02:
		return RoleUniswapV3Router, true
	case p.UniswapV3 != nil && a == p.UniswapV3.PositionManager:
		return RoleV3PositionManager, true
	case p.UniswapV2 != nil && a == p.UniswapV2.Router02:
		return RoleUniswapV2Router, true
	case p.Aave != nil && a == p.Aave.Pool:
		return RoleAavePool, true
	case p.Lido != nil && a == p.Lido.StETH:
		return RoleStETH, true
	case p.Lido != nil && a == p.Lido.WstETH:
		return RoleWstETH, true
	case p.RocketPool != nil && a == p.RocketPool.DepositPool:
		return RoleRocketDepositPool, true
	case p.Lighter != nil && a == p.Lighter.Messaging:
		return RoleLighterMessaging, true
	case p.Flash != nil && a == p.Flash.Create2Deployer:
		return RoleFlashDeployer, true
	case p.CCTP != nil && a == p.CCTP.TokenMessenger:
		return RoleCCTPMessenger, true
	}
	if dest, ok := p.Bridges.destination(a); ok {
		if dest == ArbitrumSepolia {
			return RoleArbitrumInbox, true
		}
		return RoleCanonicalBridge, true
	}
	return "", false
}

// BridgeDestination returns the destination chain whose deposit contract is a.
func (p Protocols) BridgeDestination(a core.Address) (uint64, bool) {
	return p.Bridges.destination(a)
}

// Venue returns the name the wallet page shows for a pinned contract that a call targets
// or approves: a spender, the Lighter messaging contract, or a bridge deposit contract.
func (p Protocols) Venue(a core.Address) (string, bool) {
	if p.Lighter != nil && a == p.Lighter.Messaging {
		return VenueLighter, true
	}
	if dest, ok := p.Bridges.destination(a); ok {
		return bridgeVenues[dest], true
	}
	return p.Spender(a)
}

// Spender returns the protocol name of a pinned contract that pulls tokens with an
// allowance: SwapRouter02, the V2 router, the Aave pool and wstETH, which pulls stETH in
// wrap.
func (p Protocols) Spender(a core.Address) (string, bool) {
	switch {
	case a.IsZero():
		return "", false
	case p.UniswapV3 != nil && a == p.UniswapV3.Router02:
		return SpenderUniswapV3, true
	case p.UniswapV3 != nil && a == p.UniswapV3.PositionManager:
		return SpenderV3Positions, true
	case p.UniswapV2 != nil && a == p.UniswapV2.Router02:
		return SpenderUniswapV2, true
	case p.Aave != nil && a == p.Aave.Pool:
		return SpenderAaveV3, true
	case p.Lido != nil && a == p.Lido.WstETH:
		return SpenderLidoWstETH, true
	case p.CCTP != nil && a == p.CCTP.TokenMessenger:
		return SpenderCCTP, true
	}
	return "", false
}

// Spenders returns every contract that Spender names, in a fixed order.
func (p Protocols) Spenders() []core.Address {
	var out []core.Address
	if p.UniswapV3 != nil {
		out = append(out, p.UniswapV3.Router02)
		if !p.UniswapV3.PositionManager.IsZero() {
			out = append(out, p.UniswapV3.PositionManager)
		}
	}
	if p.UniswapV2 != nil {
		out = append(out, p.UniswapV2.Router02)
	}
	if p.Aave != nil {
		out = append(out, p.Aave.Pool)
	}
	if p.Lido != nil {
		out = append(out, p.Lido.WstETH)
	}
	if p.CCTP != nil {
		out = append(out, p.CCTP.TokenMessenger)
	}
	return out
}

// IsProtocolContract reports whether a is a pinned contract that is not a listed token:
// a router, a quoter, a factory, the lending pool, an aToken, a variable debt token,
// RocketStorage, the deposit pool, the ENS resolver or the price feed. None of them is ever
// a token to approve, swap or supply, whatever a token list says.
func (p Protocols) IsProtocolContract(a core.Address) bool {
	if a.IsZero() {
		return false
	}
	if u := p.UniswapV3; u != nil && (a == u.Router02 || a == u.QuoterV2 || a == u.Factory || a == u.PositionManager ||
		slices.ContainsFunc(u.Pools, func(q V3Pool) bool { return q.Address == a })) {
		return true
	}
	if u := p.UniswapV2; u != nil && (a == u.Router02 || a == u.Factory) {
		return true
	}
	if r := p.RocketPool; r != nil && (a == r.Storage || a == r.DepositPool) {
		return true
	}
	if a == p.ENSUniversalResolver || (p.ETHUSD != nil && a == p.ETHUSD.Address) {
		return true
	}
	if p.Lighter != nil && a == p.Lighter.Messaging {
		return true
	}
	if f := p.Flash; f != nil && (a == f.BalancerVault || a == f.BalancerFeesCollector || a == f.Create2Deployer) {
		return true
	}
	if p.CCTP != nil && a == p.CCTP.TokenMessenger {
		return true
	}
	if b := p.Bridges; b != nil && slices.Contains([]core.Address{
		b.BaseSepolia.StandardBridge, b.BaseSepolia.Portal, b.BaseSepolia.Messenger,
		b.OPSepolia.StandardBridge, b.OPSepolia.Portal, b.OPSepolia.Messenger,
		b.ArbitrumSepolia.Inbox, b.ArbitrumSepolia.Bridge,
	}, a) {
		return true
	}
	if p.Aave == nil {
		return false
	}
	if a == p.Aave.Pool {
		return true
	}
	for _, reserve := range p.Aave.Reserves {
		if a == reserve.AToken || a == reserve.VariableDebtToken {
			return true
		}
	}
	return false
}
