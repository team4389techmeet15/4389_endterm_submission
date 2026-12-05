//go:build record

// TestRecordPinned reads every pinned address of the protocol and token lists from the
// chain and writes the lists, or compares them with -check and writes nothing. Run it
// through scripts/record-pinned-addresses.sh, which starts the pinned Anvil for -chain
// anvil. The source endpoint comes from AL_RECORD_SOURCE_URL and is never printed: for
// anvil it reaches only the local Anvil, in the body of anvil_reset.

package registry

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"golang.org/x/crypto/sha3"
)

var (
	recordChain = flag.String("chain", "", "anvil or sepolia")
	recordBlock = flag.Uint64("block", 0, "block to read at; 0 reads the newest block (anvil) or the finalized block (sepolia), or the committed block with -check")
	recordAnvil = flag.String("anvil", "", "127.0.0.1:<port> of the pinned Anvil, for -chain anvil")
	recordCheck = flag.Bool("check", false, "compare the committed lists with the chain and write nothing")
)

// recordInput is a pinned address that comes from a published source, with the symbol
// that the chain must report for a token. docs/design/chain.md, section 5.1, cites each
// source and the date it was checked.
type recordInput struct {
	symbol string
	addr   string
}

// recordChainInputs are the published addresses of one chain. v3Pair names the pair whose
// pools decide which candidate fee tiers the list keeps.
type recordChainInputs struct {
	chainID core.ChainID
	tokens  []recordInput
	// funded lists the tokens whose balance slot the mainnet copy writes. The user gets
	// WETH, stETH, wstETH and rETH by wrapping or staking.
	funded                              []string
	weth, router02, quoterV2, v3Factory string
	v2Router02, aavePool, stETH, wstETH string
	rocketStorage, rETH, ensResolver    string
	// lighterMessaging is Lighter's testnet L1CoreMessaging (DA-96), Sepolia only.
	lighterMessaging string
	// flashVault and flashFeesCollector are the Balancer V2 Vault and its
	// ProtocolFeesCollector that flash arbitrage reads (DA-87), Sepolia only.
	flashVault, flashFeesCollector string
	// v3PositionManager is the Uniswap V3 NonfungiblePositionManager (DA-113). With it, the
	// list also pins the v3Pair pools as the trading and liquidity venue.
	v3PositionManager  string
	v3Pair             [2]string
	feeTierCandidates  []uint32
	aave, lido, rocket bool
	// feed is the Chainlink ETH/USD proxy with the decimals() and description() it must
	// report. Its heartbeat comes from the published source alone: no call returns it.
	feed priceFeedFile
}

var recordInputs = map[string]recordChainInputs{
	"anvil": {
		chainID: core.Anvil,
		tokens: []recordInput{
			{"WETH", "0xC02aaA39b223FE8D0A0e5C4F27eAD9083C756Cc2"},
			{"USDC", "0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48"},
			{"DAI", "0x6B175474E89094C44Da98b954EedeAC495271d0F"},
			{"USDT", "0xdAC17F958D2ee523a2206206994597C13D831ec7"},
			{"WBTC", "0x2260FAC5E5542a773Aa44fBCfeDf7C193bc2C599"},
			{"stETH", "0xae7ab96520DE3A18E5e111B5EaAb095312D7fE84"},
			{"wstETH", "0x7f39C581F595B53c5cb19bD0b3f8dA6c935E2Ca0"},
			{"rETH", "0xae78736Cd615f374D3085123A210448E74Fc6393"},
		},
		funded:            []string{"USDC", "DAI", "USDT", "WBTC"},
		weth:              "0xC02aaA39b223FE8D0A0e5C4F27eAD9083C756Cc2",
		router02:          "0x68b3465833fb72A70ecDF485E0e4C7bD8665Fc45",
		quoterV2:          "0x61fFE014bA17989E743c5F6cB21bF9697530B21e",
		v3Factory:         "0x1F98431c8aD98523631AE4a59f267346ea31F984",
		v2Router02:        "0x7a250d5630B4cF539739dF2C5dAcb4c659F2488D",
		aavePool:          "0x87870Bca3F3fD6335C3F4ce8392D69350B4fA4E2",
		stETH:             "0xae7ab96520DE3A18E5e111B5EaAb095312D7fE84",
		wstETH:            "0x7f39C581F595B53c5cb19bD0b3f8dA6c935E2Ca0",
		rocketStorage:     "0x1d8f8f00cfa6758d7bE78336684788Fb0ee0Fa46",
		rETH:              "0xae78736Cd615f374D3085123A210448E74Fc6393",
		ensResolver:       "0xeEeEEEeE14D718C2B47D9923Deab1335E144EeEe",
		v3Pair:            [2]string{"WETH", "USDC"},
		feeTierCandidates: []uint32{500, 3000, 100, 10000},
		aave:              true, lido: true, rocket: true,
		feed: priceFeedFile{Address: "0x5f4eC3Df9cbd43714FE2740f5E3616155c5b8419", Decimals: 8, Description: "ETH / USD", HeartbeatSeconds: 3600},
	},
	"sepolia": {
		chainID: core.Sepolia,
		tokens: []recordInput{
			{"USDC", "0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238"},
			{"WETH", "0xfFf9976782d46CC05630D1f6eBAb18b2324d6B14"},
			{"LINK", "0x779877A7B0D9E8603169DdbD7836e478b4624789"},
		},
		weth:               "0xfFf9976782d46CC05630D1f6eBAb18b2324d6B14",
		router02:           "0x3bFA4769FB09eefC5a80d6E87c3B9C650f7Ae48E",
		quoterV2:           "0xEd1f6473345F45b75F8179591dd5bA1888cf2FB3",
		v3Factory:          "0x0227628f3F023bb0B980b67D528571c95c6DaC1c",
		v2Router02:         "0xeE567Fe1712Faf6149d80dA1E6934E354124CfE3",
		ensResolver:        "0xeEeEEEeE14D718C2B47D9923Deab1335E144EeEe",
		lighterMessaging:   "0x3c2e94e027194142b47D6A28C644bdFB670133eA",
		flashVault:         "0xBA12222222228d8Ba445958a75a0704d566BF2C8",
		v3PositionManager:  "0x1238536071E1c677A632429e3655c799b22cDA52",
		flashFeesCollector: "0xce88686553686DA562CE7Cea497CE749DA109f9F",
		v3Pair:             [2]string{"WETH", "USDC"},
		feeTierCandidates:  []uint32{500, 3000, 100, 10000},
		feed:               priceFeedFile{Address: "0x694AA1769357215DE4FAC081bf1f309aDC325306", Decimals: 8, Description: "ETH / USD", HeartbeatSeconds: 3600},
	},
}

// recordHolder is a synthetic account for the funding-slot search. Only keccak hashes of
// it reach the source, as storage keys.
var recordHolder = core.Address{0x7e, 0xc0, 0x4d, 0xe5}

const recordFundingProbe = 0x1234567890

func TestRecordPinned(t *testing.T) {
	in, ok := recordInputs[*recordChain]
	if !ok {
		t.Fatalf("-chain must be anvil or sepolia")
	}
	source := os.Getenv("AL_RECORD_SOURCE_URL")
	if source == "" {
		t.Fatalf("AL_RECORD_SOURCE_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	protocolsPath := filepath.Join("protocols", *recordChain+".json")
	tokensPath := filepath.Join("tokens", *recordChain+".json")
	block := *recordBlock
	if *recordCheck && block == 0 {
		var committed protocolsFile
		data, err := os.ReadFile(protocolsPath)
		if err != nil {
			t.Fatalf("read committed list: %v", err)
		}
		if err := decodeStrict(data, &committed); err != nil || committed.VerifiedAtBlock == 0 {
			t.Fatalf("committed list %s has no verified_at_block: %v", protocolsPath, err)
		}
		block = committed.VerifiedAtBlock
	}

	var r *recorder
	switch *recordChain {
	case "anvil":
		if *recordAnvil == "" {
			t.Fatalf("-anvil is required for -chain anvil")
		}
		r = newRecorder(t, "http://"+*recordAnvil)
		fork := map[string]any{"jsonRpcUrl": source}
		if block != 0 {
			fork["blockNumber"] = block
		}
		if _, err := r.raw(ctx, "anvil_reset", map[string]any{"forking": fork}); err != nil {
			t.Fatalf("anvil_reset to the source: %v", err)
		}
		head, err := r.uint(ctx, "eth_blockNumber")
		if err != nil {
			t.Fatalf("eth_blockNumber after the reset: %v", err)
		}
		if block != 0 && head != block {
			t.Fatalf("fork head %d, want %d", head, block)
		}
		block = head
		// The mainnet copy relies on Anvil keeping chain ID 31337 after a reset to a
		// mainnet source (docs/design/chain.md, section 5.14).
		chainID, err := r.uint(ctx, "eth_chainId")
		if err != nil || chainID != uint64(core.Anvil) {
			t.Fatalf("Anvil eth_chainId after anvil_reset to the source = %d %v, want %d", chainID, err, uint64(core.Anvil))
		}
		t.Logf("Anvil eth_chainId after anvil_reset to the source: %d", chainID)
	case "sepolia":
		r = newRecorder(t, source)
		chainID, err := r.uint(ctx, "eth_chainId")
		if err != nil || chainID != uint64(core.Sepolia) {
			t.Fatalf("source eth_chainId = %d %v, want %d", chainID, err, uint64(core.Sepolia))
		}
		if block == 0 {
			raw, err := r.call(ctx, "eth_getBlockByNumber", "finalized", false)
			if err != nil {
				t.Fatalf("finalized block: %v", err)
			}
			var head struct {
				Number string `json:"number"`
			}
			if err := json.Unmarshal(raw, &head); err != nil {
				t.Fatalf("finalized block: %v", err)
			}
			if block, err = parseQuantity(head.Number); err != nil {
				t.Fatalf("finalized block number: %v", err)
			}
		}
	}
	r.block = block
	t.Logf("chain %s: reading at block %d", *recordChain, block)

	tokens, protocols := recordLists(ctx, t, r, in)
	tokenData := marshalList(t, tokens)
	protocolData := marshalList(t, protocols)

	// The written lists must load through the same parsers that the app uses.
	reg, err := parse(tokenData, in.chainID)
	if err != nil {
		t.Fatalf("recorded token list does not parse: %v", err)
	}
	if _, err := parseProtocols(protocolData, reg); err != nil {
		t.Fatalf("recorded protocol list does not parse: %v", err)
	}

	if *recordCheck {
		for path, want := range map[string][]byte{tokensPath: tokenData, protocolsPath: protocolData} {
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read %s: %v", path, err)
			}
			if !bytes.Equal(got, want) {
				t.Errorf("%s differs from the chain at block %d:\n%s", path, block, lineDiff(string(got), string(want)))
			}
		}
		if !t.Failed() {
			t.Logf("check: %s and %s match the chain at block %d", tokensPath, protocolsPath, block)
		}
		return
	}
	for path, data := range map[string][]byte{tokensPath: tokenData, protocolsPath: protocolData} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("wrote %s", path)
	}
}

func recordLists(ctx context.Context, t *testing.T, r *recorder, in recordChainInputs) (listFile, protocolsFile) {
	t.Helper()
	pin := func(name, raw string) core.Address {
		addr, err := ParseChecksumAddress(raw)
		if err != nil {
			t.Fatalf("%s input %s: %v", name, raw, err)
		}
		r.requireCode(ctx, name, addr)
		return addr
	}
	comment := "Written by scripts/record-pinned-addresses.sh from chain reads at verified_at_block. Do not edit by hand."
	if in.chainID == core.Anvil {
		comment = "Chain 31337 is a copy of Ethereum mainnet at verified_at_block. " + comment
	}

	// Tokens: code, symbol, decimals and name, read from each contract.
	tokens := listFile{ChainID: uint64(in.chainID), Comment: comment, VerifiedAtBlock: r.block}
	tokens.Tokens = append(tokens.Tokens, tokenFile{Symbol: "ETH", Name: "Ether", Decimals: 18})
	bySymbol := map[string]core.Address{}
	for _, tok := range in.tokens {
		addr := pin(tok.symbol, tok.addr)
		symbol := r.callString(ctx, tok.symbol+".symbol()", addr, "symbol()")
		if symbol != tok.symbol {
			t.Fatalf("%s at %s reports symbol %q", tok.symbol, tok.addr, symbol)
		}
		decimals := r.callUint(ctx, tok.symbol+".decimals()", addr, "decimals()")
		if !decimals.IsUint64() || decimals.Uint64() > 77 {
			t.Fatalf("%s decimals %s", tok.symbol, decimals)
		}
		entry := tokenFile{
			Symbol: symbol, Name: r.callString(ctx, tok.symbol+".name()", addr, "name()"),
			Decimals: uint8(decimals.Uint64()), Address: addr.Checksum(),
		}
		for _, funded := range in.funded {
			if funded == tok.symbol {
				slot := r.fundingSlot(ctx, tok.symbol, addr)
				entry.FundingSlot = &slot
			}
		}
		tokens.Tokens = append(tokens.Tokens, entry)
		bySymbol[symbol] = addr
	}

	out := protocolsFile{ChainID: uint64(in.chainID), Comment: comment, VerifiedAtBlock: r.block}
	weth := pin("weth", in.weth)
	if bySymbol["WETH"] != weth {
		t.Fatalf("weth input is not the WETH token input")
	}
	out.WETH = weth.Checksum()

	// Uniswap v3: SwapRouter02 and QuoterV2 name the factory and WETH, and each fee tier
	// with a pool for the reference pair is listed.
	router, quoter, factory := pin("uniswap_v3.router02", in.router02), pin("uniswap_v3.quoter_v2", in.quoterV2), pin("uniswap_v3.factory", in.v3Factory)
	for name, c := range map[string]core.Address{"router02": router, "quoter_v2": quoter} {
		if got := r.callAddress(ctx, name+".factory()", c, "factory()"); got != factory {
			t.Fatalf("uniswap_v3.%s factory() = %s, want %s", name, got.Checksum(), factory.Checksum())
		}
		if got := r.callAddress(ctx, name+".WETH9()", c, "WETH9()"); got != weth {
			t.Fatalf("uniswap_v3.%s WETH9() = %s, want %s", name, got.Checksum(), weth.Checksum())
		}
	}
	a, b := bySymbol[in.v3Pair[0]], bySymbol[in.v3Pair[1]]
	v3 := &uniswapV3File{Router02: router.Checksum(), QuoterV2: quoter.Checksum(), Factory: factory.Checksum()}
	for _, fee := range in.feeTierCandidates {
		pool := r.callAddress(ctx, fmt.Sprintf("getPool(%s,%s,%d)", in.v3Pair[0], in.v3Pair[1], fee), factory,
			"getPool(address,address,uint24)", word(a), word(b), uintWord(uint64(fee)))
		if pool.IsZero() {
			t.Logf("uniswap_v3: no %s/%s pool at fee %d", in.v3Pair[0], in.v3Pair[1], fee)
			continue
		}
		r.requireCode(ctx, fmt.Sprintf("uniswap_v3 pool %d", fee), pool)
		v3.FeeTiers = append(v3.FeeTiers, fee)
		if in.v3PositionManager != "" {
			pair := []string{in.v3Pair[0], in.v3Pair[1]}
			if bytes.Compare(a[:], b[:]) > 0 {
				pair = []string{in.v3Pair[1], in.v3Pair[0]}
			}
			v3.Pools = append(v3.Pools, v3PoolFile{Address: pool.Checksum(), Tokens: pair, Fee: fee})
		}
	}
	if in.v3PositionManager != "" {
		manager := pin("uniswap_v3.position_manager", in.v3PositionManager)
		if got := r.callAddress(ctx, "position_manager.factory()", manager, "factory()"); got != factory {
			t.Fatalf("uniswap_v3.position_manager factory() = %s, want %s", got.Checksum(), factory.Checksum())
		}
		v3.PositionManager = manager.Checksum()
	}
	if len(v3.FeeTiers) == 0 {
		t.Fatalf("uniswap_v3: no pool for %s/%s at any candidate fee", in.v3Pair[0], in.v3Pair[1])
	}
	out.UniswapV3 = v3

	// Uniswap V2: the router names its factory and WETH, and a pair is listed only where
	// the factory has it. Without a pair, or with another WETH, the section stays out.
	v2Router := pin("uniswap_v2.router02", in.v2Router02)
	v2Factory := r.callAddress(ctx, "uniswap_v2.factory()", v2Router, "factory()")
	if v2WETH := r.callAddress(ctx, "uniswap_v2.WETH()", v2Router, "WETH()"); v2WETH != weth {
		t.Logf("uniswap_v2: the router's WETH() is %s, not the pinned WETH, so the section stays out", v2WETH.Checksum())
	} else {
		r.requireCode(ctx, "uniswap_v2.factory", v2Factory)
		v2 := &uniswapV2File{Router02: v2Router.Checksum(), Factory: v2Factory.Checksum()}
		for _, tok := range in.tokens {
			if tok.symbol == "WETH" {
				continue
			}
			pair := r.callAddress(ctx, "getPair(WETH,"+tok.symbol+")", v2Factory, "getPair(address,address)", word(weth), word(bySymbol[tok.symbol]))
			if pair.IsZero() {
				t.Logf("uniswap_v2: no WETH/%s pair", tok.symbol)
				continue
			}
			v2.Pairs = append(v2.Pairs, []string{"WETH", tok.symbol})
		}
		if len(v2.Pairs) > 0 {
			out.UniswapV2 = v2
		} else {
			t.Logf("uniswap_v2: no pair with a listed token, so the section stays out")
		}
	}

	// Aave v3: each listed token that is an active reserve, neither frozen nor paused,
	// with receipt and debt tokens whose underlying asset is that token.
	if in.aave {
		pool := pin("aave_v3.pool", in.aavePool)
		aave := &aaveFile{Pool: pool.Checksum()}
		for _, tok := range in.tokens {
			asset := bySymbol[tok.symbol]
			data := r.callRaw(ctx, "getReserveData("+tok.symbol+")", pool, "getReserveData(address)", word(asset))
			if len(data) < 15*32 {
				t.Fatalf("aave_v3 getReserveData(%s) returned %d bytes", tok.symbol, len(data))
			}
			aToken, debt := wordAddress(t, data, 8), wordAddress(t, data, 10)
			if aToken.IsZero() {
				t.Logf("aave_v3: %s is not a reserve", tok.symbol)
				continue
			}
			config := new(big.Int).SetBytes(data[:32])
			active, frozen, paused := config.Bit(56) == 1, config.Bit(57) == 1, config.Bit(60) == 1
			if !active || frozen || paused {
				t.Logf("aave_v3: %s reserve active=%v frozen=%v paused=%v, so it stays out", tok.symbol, active, frozen, paused)
				continue
			}
			for name, c := range map[string]core.Address{"a_token": aToken, "variable_debt_token": debt} {
				r.requireCode(ctx, tok.symbol+"."+name, c)
				if got := r.callAddress(ctx, tok.symbol+"."+name+".UNDERLYING_ASSET_ADDRESS()", c, "UNDERLYING_ASSET_ADDRESS()"); got != asset {
					t.Fatalf("aave_v3 %s %s underlying = %s", tok.symbol, name, got.Checksum())
				}
			}
			ltv := new(big.Int).And(config, big.NewInt(0xffff)).Uint64()
			aave.Reserves = append(aave.Reserves, reserveFile{
				Symbol: tok.symbol, AToken: aToken.Checksum(), VariableDebtToken: debt.Checksum(),
				BorrowingEnabled: config.Bit(58) == 1, LTVBps: uint16(ltv),
			})
		}
		out.Aave = aave
	}

	// Lido: wstETH wraps the pinned stETH.
	if in.lido {
		steth, wsteth := pin("lido.steth", in.stETH), pin("lido.wsteth", in.wstETH)
		if got := r.callAddress(ctx, "wstETH.stETH()", wsteth, "stETH()"); got != steth {
			t.Fatalf("wstETH.stETH() = %s, want %s", got.Checksum(), steth.Checksum())
		}
		out.Lido = &lidoFile{StETH: steth.Checksum(), WstETH: wsteth.Checksum()}
	}

	// Rocket Pool: RocketStorage resolves the deposit pool and rETH.
	if in.rocket {
		storage := pin("rocket_pool.storage", in.rocketStorage)
		resolve := func(name string) core.Address {
			key := keccak([]byte("contract.address" + name))
			addr := r.callAddress(ctx, "RocketStorage.getAddress("+name+")", storage, "getAddress(bytes32)", key)
			r.requireCode(ctx, name, addr)
			return addr
		}
		depositPool, reth := resolve("rocketDepositPool"), resolve("rocketTokenRETH")
		if reth.Checksum() != in.rETH {
			t.Fatalf("RocketStorage resolves rETH to %s, not the rETH token input %s", reth.Checksum(), in.rETH)
		}
		out.RocketPool = &rocketPoolFile{Storage: storage.Checksum(), DepositPool: depositPool.Checksum(), RETH: reth.Checksum()}
	}

	out.ENSUniversalResolver = pin("ens_universal_resolver", in.ensResolver).Checksum()

	// Lighter: L1CoreMessaging must have code at the block (DA-96).
	if in.lighterMessaging != "" {
		out.Lighter = &lighterFile{Messaging: pin("lighter.messaging", in.lighterMessaging).Checksum()}
	}
	// Flash: the vault, its fee collector and the CREATE2 deployer must have code (DA-87).
	if in.flashVault != "" {
		out.Flash = &flashFile{
			BalancerVault:         pin("flash.balancer_vault", in.flashVault).Checksum(),
			BalancerFeesCollector: pin("flash.balancer_fees_collector", in.flashFeesCollector).Checksum(),
			Create2Deployer:       pin("flash.create2_deployer", CREATE2Deployer.Checksum()).Checksum(),
		}
	}
	// The ETH/USD feed: code, decimals() and description() at the block, and the age of its
	// latest round there, which tells how long the mainnet copy keeps a usable price.
	feed := pin("eth_usd_feed", in.feed.Address)
	if got := r.callUint(ctx, "eth_usd_feed.decimals()", feed, "decimals()"); got.Cmp(new(big.Int).SetUint64(uint64(in.feed.Decimals))) != 0 {
		t.Fatalf("eth_usd_feed decimals() = %s, want %d", got, in.feed.Decimals)
	}
	if got := r.callString(ctx, "eth_usd_feed.description()", feed, "description()"); got != in.feed.Description {
		t.Fatalf("eth_usd_feed description() = %q, want %q", got, in.feed.Description)
	}
	round := r.callRaw(ctx, "eth_usd_feed.latestRoundData()", feed, "latestRoundData()")
	if len(round) != 5*32 {
		t.Fatalf("eth_usd_feed latestRoundData() returned %d bytes", len(round))
	}
	updated := new(big.Int).SetBytes(round[3*32 : 4*32]).Uint64()
	blockTime := r.blockTime(ctx)
	t.Logf("eth_usd_feed: round %s answer %s updated at %d, %d s before block %d (time %d)",
		new(big.Int).SetBytes(round[:32]), new(big.Int).SetBytes(round[32:64]), updated, int64(blockTime)-int64(updated), r.block, blockTime)
	out.ETHUSDFeed = &priceFeedFile{Address: feed.Checksum(), Decimals: in.feed.Decimals, Description: in.feed.Description, HeartbeatSeconds: in.feed.HeartbeatSeconds}

	// The default Anvil accounts: the copy clears their code, so record which have code.
	if in.chainID == core.Anvil {
		raw, err := r.raw(ctx, "eth_accounts")
		if err != nil {
			t.Fatalf("eth_accounts: %v", err)
		}
		var accounts []string
		if err := json.Unmarshal(raw, &accounts); err != nil || len(accounts) != 10 {
			t.Fatalf("eth_accounts = %s %v, want ten default accounts", raw, err)
		}
		withCode := 0
		for i, acct := range accounts {
			addr, err := core.ParseAddress(acct)
			if err != nil {
				t.Fatal(err)
			}
			code := r.code(ctx, addr)
			if len(code) > 0 {
				withCode++
			}
			t.Logf("default account %d: %d bytes of code at block %d", i, len(code), r.block)
		}
		t.Logf("default accounts with code: %d of 10", withCode)
	}
	return tokens, out
}

type recorder struct {
	t      *testing.T
	ep     *egress.RPCEndpoint
	client *rpc.Client
	next   uint64
	block  uint64
}

type quietJournal struct{}

func (quietJournal) BeginEgressAttempt(context.Context, egress.AttemptRecord) error { return nil }
func (quietJournal) FinishEgressAttempt(context.Context, string, egress.Outcome, int64) error {
	return nil
}

func newRecorder(t *testing.T, rawURL string) *recorder {
	t.Helper()
	ep, err := egress.NewRPCEndpoint(egress.RPCEndpointConfig{
		RawURL: rawURL, DestinationLabel: "record", Journal: quietJournal{}, ResponseHeaderTimeout: time.Minute,
	})
	if err != nil {
		// The message names no part of the URL.
		t.Fatalf("the endpoint URL is not a valid RPC URL")
	}
	t.Cleanup(ep.Close)
	client, err := rpc.New(ep)
	if err != nil {
		t.Fatal(err)
	}
	return &recorder{t: t, ep: ep, client: client}
}

// call sends one read through the read-only client.
func (r *recorder) call(ctx context.Context, method string, args ...any) (json.RawMessage, error) {
	return r.client.Call(ctx, method, args...)
}

// raw sends a method that the read-only client refuses (anvil_reset, anvil_setStorageAt,
// eth_accounts) to the local Anvil. A remote error keeps only its code, because Anvil can
// echo the source endpoint in its message.
func (r *recorder) raw(ctx context.Context, method string, params ...any) (json.RawMessage, error) {
	r.next++
	if params == nil {
		params = []any{}
	}
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": r.next, "method": method, "params": params})
	if err != nil {
		return nil, err
	}
	resp, err := r.ep.PostJSON(ctx, body)
	if err != nil {
		return nil, fmt.Errorf("%s: transport error", method)
	}
	var out struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	if resp.StatusCode != 200 || json.Unmarshal(resp.Body, &out) != nil {
		return nil, fmt.Errorf("%s: HTTP %d", method, resp.StatusCode)
	}
	if out.Error != nil {
		return nil, fmt.Errorf("%s: remote error code %d", method, out.Error.Code)
	}
	return out.Result, nil
}

func (r *recorder) uint(ctx context.Context, method string) (uint64, error) {
	raw, err := r.call(ctx, method)
	if err != nil {
		return 0, err
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return 0, err
	}
	return parseQuantity(s)
}

func (r *recorder) blockRef() map[string]string {
	return map[string]string{"blockNumber": "0x" + strconv.FormatUint(r.block, 16)}
}

func (r *recorder) code(ctx context.Context, addr core.Address) []byte {
	raw, err := r.call(ctx, "eth_getCode", addr.Checksum(), r.blockRef())
	if err != nil {
		r.t.Fatalf("eth_getCode(%s): %v", addr.Checksum(), err)
	}
	return decodeHexResult(r.t, raw)
}

// blockTime reads the timestamp of the block the recorder reads at.
func (r *recorder) blockTime(ctx context.Context) uint64 {
	raw, err := r.call(ctx, "eth_getBlockByNumber", "0x"+strconv.FormatUint(r.block, 16), false)
	if err != nil {
		r.t.Fatalf("block %d: %v", r.block, err)
	}
	var head struct {
		Timestamp string `json:"timestamp"`
	}
	if err := json.Unmarshal(raw, &head); err != nil {
		r.t.Fatalf("block %d: %v", r.block, err)
	}
	ts, err := parseQuantity(head.Timestamp)
	if err != nil {
		r.t.Fatalf("block %d timestamp: %v", r.block, err)
	}
	return ts
}

func (r *recorder) requireCode(ctx context.Context, name string, addr core.Address) {
	if addr.IsZero() || len(r.code(ctx, addr)) == 0 {
		r.t.Fatalf("%s at %s has no code at block %d", name, addr.Checksum(), r.block)
	}
}

func (r *recorder) callRaw(ctx context.Context, label string, to core.Address, sig string, args ...[]byte) []byte {
	data := append(selector(sig), bytes.Join(args, nil)...)
	raw, err := r.call(ctx, "eth_call", map[string]string{"to": to.Checksum(), "data": "0x" + hex.EncodeToString(data)}, r.blockRef())
	if err != nil {
		r.t.Fatalf("%s: %v", label, err)
	}
	return decodeHexResult(r.t, raw)
}

func (r *recorder) callUint(ctx context.Context, label string, to core.Address, sig string, args ...[]byte) *big.Int {
	out := r.callRaw(ctx, label, to, sig, args...)
	if len(out) != 32 {
		r.t.Fatalf("%s returned %d bytes, want 32", label, len(out))
	}
	return new(big.Int).SetBytes(out)
}

func (r *recorder) callAddress(ctx context.Context, label string, to core.Address, sig string, args ...[]byte) core.Address {
	out := r.callRaw(ctx, label, to, sig, args...)
	if len(out) != 32 {
		r.t.Fatalf("%s returned %d bytes, want 32", label, len(out))
	}
	return wordAddress(r.t, out, 0)
}

func (r *recorder) callString(ctx context.Context, label string, to core.Address, sig string) string {
	out := r.callRaw(ctx, label, to, sig)
	if len(out) < 64 || new(big.Int).SetBytes(out[:32]).Cmp(big.NewInt(32)) != 0 {
		r.t.Fatalf("%s is not an ABI string", label)
	}
	n := new(big.Int).SetBytes(out[32:64])
	if !n.IsUint64() || n.Uint64() > 64 || uint64(len(out)) < 64+n.Uint64() {
		r.t.Fatalf("%s has a bad string length", label)
	}
	return string(out[64 : 64+n.Uint64()])
}

// fundingSlot finds the mapping slot of balanceOf: it writes a probe value at
// keccak256(pad(holder) ++ pad(slot)) for each candidate slot and reads balanceOf back.
func (r *recorder) fundingSlot(ctx context.Context, symbol string, token core.Address) uint64 {
	probe := uintWord(recordFundingProbe)
	for slot := uint64(0); slot < 32; slot++ {
		key := keccak(word(recordHolder), uintWord(slot))
		if _, err := r.raw(ctx, "anvil_setStorageAt", token.Checksum(), "0x"+hex.EncodeToString(key), "0x"+hex.EncodeToString(probe)); err != nil {
			r.t.Fatalf("anvil_setStorageAt for %s: %v", symbol, err)
		}
		data := append(selector("balanceOf(address)"), word(recordHolder)...)
		raw, err := r.call(ctx, "eth_call", map[string]string{"to": token.Checksum(), "data": "0x" + hex.EncodeToString(data)}, "latest")
		if err != nil {
			r.t.Fatalf("%s balanceOf: %v", symbol, err)
		}
		if bytes.Equal(decodeHexResult(r.t, raw), probe) {
			r.t.Logf("%s funding slot %d", symbol, slot)
			return slot
		}
	}
	r.t.Fatalf("%s: no balance slot below 32", symbol)
	return 0
}

func marshalList(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return append(data, '\n')
}

func selector(sig string) []byte { return keccak([]byte(sig))[:4] }

func keccak(parts ...[]byte) []byte {
	h := sha3.NewLegacyKeccak256()
	for _, p := range parts {
		h.Write(p)
	}
	return h.Sum(nil)
}

func word(a core.Address) []byte {
	w := make([]byte, 32)
	copy(w[12:], a[:])
	return w
}

func uintWord(v uint64) []byte {
	w := make([]byte, 32)
	new(big.Int).SetUint64(v).FillBytes(w)
	return w
}

func wordAddress(t *testing.T, data []byte, i int) core.Address {
	t.Helper()
	w := data[i*32 : (i+1)*32]
	if !bytes.Equal(w[:12], make([]byte, 12)) {
		t.Fatalf("word %d is not an address", i)
	}
	return core.Address(w[12:])
}

func decodeHexResult(t *testing.T, raw json.RawMessage) []byte {
	t.Helper()
	var s string
	if err := json.Unmarshal(raw, &s); err != nil || !strings.HasPrefix(s, "0x") {
		t.Fatalf("result is not hex: %s", raw)
	}
	out, err := hex.DecodeString(s[2:])
	if err != nil {
		t.Fatalf("result is not hex: %v", err)
	}
	return out
}

func parseQuantity(s string) (uint64, error) {
	if !strings.HasPrefix(s, "0x") {
		return 0, fmt.Errorf("quantity %q has no 0x prefix", s)
	}
	return strconv.ParseUint(s[2:], 16, 64)
}

// lineDiff lists the lines of got and want that differ, by line number.
func lineDiff(got, want string) string {
	g, w := strings.Split(got, "\n"), strings.Split(want, "\n")
	var b strings.Builder
	for i := 0; i < len(g) || i < len(w); i++ {
		var gl, wl string
		if i < len(g) {
			gl = g[i]
		}
		if i < len(w) {
			wl = w[i]
		}
		if gl != wl {
			fmt.Fprintf(&b, "line %d:\n  committed: %s\n  chain:     %s\n", i+1, gl, wl)
		}
	}
	return b.String()
}
