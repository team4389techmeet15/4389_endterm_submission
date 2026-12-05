// Independent plain-TypeScript decoders for the DeFi calls a typed plan can contain
// (DA-05: zero viem; nothing shared with the Go decoders). The role of the target,
// from the session's role table, picks the selector table, as in Go, and every entry of
// that table must be a contract the page pins itself (PINNED_ROLES). Fixed offsets,
// exact lengths, and zero-padding checks only. This module has no imports and no DOM
// access.

export interface TokenView {
  address: string;
  symbol: string;
  decimals: number;
}

export interface CallView {
  kind: string;
  target: string;
  venue?: string;
  venueContract?: string;
  token?: TokenView;
  tokenIn?: TokenView;
  tokenOut?: TokenView;
  spender?: string;
  recipient?: string;
  onBehalfOf?: string;
  amount?: string;
  amountIn?: string;
  amountOut?: string;
  minOut?: string;
  maxIn?: string;
  fee?: number;
  deadline?: string;
  max?: boolean;
  // The integer arguments of a Lighter L1CoreMessaging call (DA-96), in Lighter's units.
  lighter?: LighterView;
  // The plan of a flash_arbitrage call (DA-107), as decimal strings.
  flash?: FlashView;
  // The burn terms of a Circle CCTP forwarding burn (Proposal DA-110).
  cctp?: CCTPView;
  // The fields of a Uniswap V3 liquidity call (Proposal DA-113), as decimal strings.
  position?: PositionView;
}

export interface PositionView {
  tokenId?: string;
  liquidity?: string;
  amount0?: string;
  amount1?: string;
  min0?: string;
  min1?: string;
  lower?: string;
  upper?: string;
}

export interface FlashView {
  source?: string;
  loanFee?: string;
  buyFee?: string;
  sellFee?: string;
  minMid?: string;
  minProfit?: string;
}

export interface CCTPView {
  domain?: string;
  maxFee?: string;
  finality?: string;
}

export interface LighterView {
  account?: string;
  market?: string;
  base?: string;
  price?: string;
  side?: string;
  orderType?: string;
  asset?: string;
  route?: string;
}

// One typed call as Go sends it, in a sign_call session or inside a send_calls batch.
export interface SessionTypedCall {
  to: string;
  valueHex: string;
  dataHex: string;
  view: CallView;
}

// The place of a call among calls sent one at a time: index counts from 1 to count.
export interface CallStep {
  index: number;
  count: number;
}

export interface SessionSignCall extends SessionTypedCall {
  from: string;
  gasHex: string;
  // Set for one step of calls sent one at a time.
  step?: CallStep;
  // Each address of the call that holds a registry role, with that role.
  roles: Record<string, string>;
  // Each token of the call, with decimals() read at the review head.
  tokens: Record<string, number>;
}

export type PreparedCall =
  | { ok: true; summary: string; detail: string; tokens: string; target: string; step?: CallStep }
  | { ok: false; errorCode: string };

// A call that passed every check that needs no token table. want holds the decimals the
// page shows for each token of the call, which the caller compares with Go's table.
export type CheckedCall =
  | {
      ok: true;
      fields: CallFields;
      want: Map<string, number>;
      summary: string;
      detail: string;
      tokenEntries: string[];
    }
  | { ok: false; errorCode: string };

const CALL_KINDS = [
  "erc20_approve",
  "weth_deposit",
  "weth_withdraw",
  "uniswap_v3_exact_in",
  "uniswap_v3_exact_out",
  "uniswap_v2_eth_for_tokens",
  "uniswap_v2_tokens_for_eth",
  "aave_supply",
  "aave_withdraw",
  "aave_borrow",
  "aave_repay",
  "lido_submit",
  "lido_stake_wrap",
  "wsteth_wrap",
  "wsteth_unwrap",
  "rocketpool_deposit",
  "lighter_create_order",
  "lighter_cancel_all_orders",
  "lighter_withdraw",
  "flash_deploy_receiver",
  "flash_arbitrage",
  "op_deposit_eth",
  "arbitrum_retryable",
  "cctp_burn_with_hook",
  "v3_mint",
  "v3_increase",
  "v3_decrease_collect",
  "v3_collect",
  "v3_burn",
] as const;
type CallKind = (typeof CALL_KINDS)[number];

// The registry roles, as Go sends them.
const ROLES = [
  "weth",
  "uniswap_v3_router",
  "uniswap_v2_router",
  "aave_pool",
  "steth",
  "wsteth",
  "rocket_deposit_pool",
  "lighter_messaging",
  "flash_create2_deployer",
  // The sender's own flash receiver. Go derives it from the pinned deployer and the sender
  // (CREATE2); the page has no keccak, so it cannot pin it (rolesPinned).
  "flash_receiver",
  "canonical_bridge",
  "arbitrum_inbox",
  "cctp_messenger",
  "uniswap_v3_positions",
] as const;
type Role = (typeof ROLES)[number];

// The fixed name of a target that is itself a token, by its role.
const ROLE_TOKENS: Partial<Record<Role, string>> = { weth: "WETH", steth: "stETH", wsteth: "wstETH" };

// The page's own copy of every pinned DeFi contract of each chain, with its role, from
// internal/chain/registry/protocols. TestPagePinsEveryProtocolRole checks it against the
// registry. Go's role table may name only these, so a mistake in Go's registry or role
// lookup cannot pick another decoder.
export const PINNED_ROLES: Readonly<Record<string, Readonly<Record<string, Role>>>> = {
  "31337": {
    "0xc02aaa39b223fe8d0a0e5c4f27ead9083c756cc2": "weth",
    "0x68b3465833fb72a70ecdf485e0e4c7bd8665fc45": "uniswap_v3_router",
    "0x7a250d5630b4cf539739df2c5dacb4c659f2488d": "uniswap_v2_router",
    "0x87870bca3f3fd6335c3f4ce8392d69350b4fa4e2": "aave_pool",
    "0xae7ab96520de3a18e5e111b5eaab095312d7fe84": "steth",
    "0x7f39c581f595b53c5cb19bd0b3f8da6c935e2ca0": "wsteth",
    "0xce15294273cfb9d9b628f4d61636623decdf4fdc": "rocket_deposit_pool",
  },
  "11155111": {
    "0xfff9976782d46cc05630d1f6ebab18b2324d6b14": "weth",
    "0x3bfa4769fb09eefc5a80d6e87c3b9c650f7ae48e": "uniswap_v3_router",
    "0xee567fe1712faf6149d80da1e6934e354124cfe3": "uniswap_v2_router",
    "0x3c2e94e027194142b47d6a28c644bdfb670133ea": "lighter_messaging",
    "0x4e59b44847b379578588920ca78fbf26c0b4956c": "flash_create2_deployer",
    "0xfd0bf71f60660e2f608ed56e1659c450eb113120": "canonical_bridge",
    "0xfbb0621e0b23b5478b630bd55a5f21f67730b0f1": "canonical_bridge",
    "0xaae29b0366299461418f5324a79afc425be5ae21": "arbitrum_inbox",
    "0x8fe6b999dc680ccfdd5bf7eb0974218be2542daa": "cctp_messenger",
    "0x1238536071e1c677a632429e3655c799b22cda52": "uniswap_v3_positions",
  },
};

const ADDRESS_FIELDS = [
  "target",
  "token",
  "tokenIn",
  "tokenOut",
  "spender",
  "recipient",
  "onBehalfOf",
] as const;
const INTEGER_FIELDS = [
  "amount",
  "amountIn",
  "amountOut",
  "minOut",
  "maxIn",
  "fee",
  "deadline",
  // Lighter (DA-96): side is 0 buy or 1 sell, orderType 0 limit or 1 market.
  "account",
  "market",
  "base",
  "price",
  "side",
  "orderType",
  "asset",
  "route",
  // Flash arbitrage (DA-107): source is 0 Balancer or 1 Uniswap.
  "source",
  "loanFee",
  "buyFee",
  "sellFee",
  "minMid",
  "minProfit",
  // CCTP (DA-110): the destination domain, the most Circle keeps, and the finality.
  "domain",
  "maxFee",
  "finality",
  // V3 liquidity (DA-113): ticks are signed.
  "tokenId",
  "liquidity",
  "amount0",
  "amount1",
  "min0",
  "min1",
  "lower",
  "upper",
] as const;
// The fields that name who receives the proceeds or whose position changes.
const PROCEEDS_FIELDS = ["recipient", "onBehalfOf"] as const;
type AddressField = (typeof ADDRESS_FIELDS)[number];
type IntegerField = (typeof INTEGER_FIELDS)[number];

// One call in canonical form: lowercase addresses and bigint integers. The calldata
// decoder and the view parser both produce it, so they compare field by field.
export type CallFields = { kind: CallKind; max: boolean } & Partial<Record<AddressField, string>> &
  Partial<Record<IntegerField, bigint>>;
type FieldValues = Partial<Record<AddressField, string | null>> &
  Partial<Record<IntegerField, bigint | null>>;

export interface Tables {
  roles: Map<string, Role>;
  tokens: Map<string, number>;
}

const SELECTOR_APPROVE = "0x095ea7b3"; // approve(address,uint256)
const SELECTOR_DEPOSIT = "0xd0e30db0"; // deposit(): WETH, and the Rocket Pool deposit pool
const SELECTOR_WETH_WITHDRAW = "0x2e1a7d4d"; // withdraw(uint256)
const SELECTOR_MULTICALL = "0x5ae401dc"; // multicall(uint256,bytes[])
// exactInputSingle((address,address,uint24,address,uint256,uint256,uint160))
const SELECTOR_EXACT_INPUT_SINGLE = "0x04e45aaf";
// exactOutputSingle((address,address,uint24,address,uint256,uint256,uint160))
const SELECTOR_EXACT_OUTPUT_SINGLE = "0x5023b4df";
const SELECTOR_V2_ETH_FOR_TOKENS = "0x7ff36ab5"; // swapExactETHForTokens(uint256,address[],address,uint256)
const SELECTOR_V2_TOKENS_FOR_ETH = "0x18cbafe5"; // swapExactTokensForETH(uint256,uint256,address[],address,uint256)
const SELECTOR_AAVE_SUPPLY = "0x617ba037"; // supply(address,uint256,address,uint16)
const SELECTOR_AAVE_WITHDRAW = "0x69328dec"; // withdraw(address,uint256,address)
const SELECTOR_AAVE_BORROW = "0xa415bcad"; // borrow(address,uint256,uint256,uint16,address)
const SELECTOR_AAVE_REPAY = "0x573ade81"; // repay(address,uint256,uint256,address)
const SELECTOR_LIDO_SUBMIT = "0xa1903eab"; // submit(address)
const SELECTOR_WSTETH_WRAP = "0xea598cb0"; // wrap(uint256)
const SELECTOR_WSTETH_UNWRAP = "0xde0e9a3e"; // unwrap(uint256)
const SELECTOR_LIGHTER_CREATE_ORDER = "0x3873d062"; // createOrder(uint48,uint64,uint48,uint32,uint8,uint8)
const SELECTOR_LIGHTER_CANCEL_ALL = "0xa4b6f756"; // cancelAllOrders(uint48)
const SELECTOR_LIGHTER_WITHDRAW = "0xd20191bd"; // withdraw(uint48,uint16,uint8,uint64)
// run((uint8,uint24,address,uint256,uint24,uint24,uint256,uint256,uint256)) of FlashArb
const SELECTOR_FLASH_RUN = "0x0ba90a59";
// The hex length of the FlashArb creation code; Go checks the bytes themselves.
export const FLASH_INIT_HEX_LENGTH = 13368;
const FLASH_FEES = [100n, 500n, 3000n, 10000n];
const SELECTOR_OP_DEPOSIT_ETH = "0x9a2ac6d5"; // depositETHTo(address,uint32,bytes)
// unsafeCreateRetryableTicket(address,uint256,uint256,address,address,uint256,uint256,bytes)
const SELECTOR_ARBITRUM_RETRYABLE = "0x6e6e8a6a";
// depositForBurnWithHook(uint256,uint32,bytes32,address,bytes32,uint256,uint32,bytes)
const SELECTOR_CCTP_BURN_WITH_HOOK = "0x779b432d";
// The Sepolia USDC that Circle burns, from internal/chain/registry/protocols/sepolia.json.
const CCTP_USDC = "0x1c7d4b196cb0c7b01d743fbc6116a902379c7238";
// The hook data "cctp-forward" that asks Circle's forwarding service to mint.
const CCTP_HOOK_WORD = "636374702d666f7277617264" + "0".repeat(40);
const CCTP_DOMAINS: Readonly<Record<string, string>> = { "2": "OP Sepolia", "3": "Arbitrum Sepolia", "6": "Base Sepolia" };
// The V3 position manager calls (DA-113).
const SELECTOR_V3_MINT = "0x88316456"; // mint((address,address,uint24,int24,int24,uint256,uint256,uint256,uint256,address,uint256))
const SELECTOR_V3_INCREASE = "0x219f5d17"; // increaseLiquidity((uint256,uint256,uint256,uint256,uint256,uint256))
const SELECTOR_V3_DECREASE = "0x0c49ccbe"; // decreaseLiquidity((uint256,uint128,uint256,uint256,uint256))
const SELECTOR_V3_COLLECT = "0xfc6f7865"; // collect((uint256,address,uint128,uint128))
const SELECTOR_V3_BURN = "0x42966c68"; // burn(uint256)
const SELECTOR_V3_MULTICALL = "0xac9650d8"; // multicall(bytes[])
// The pools a mint may name, from the Sepolia protocol list: USDC as token0, WETH as
// token1, and the tick spacing of each fee tier.
const V3_TOKEN0 = "0x1c7d4b196cb0c7b01d743fbc6116a902379c7238";
const V3_TOKEN1 = "0xfff9976782d46cc05630d1f6ebab18b2324d6b14";
const V3_SPACING: Readonly<Record<string, bigint>> = { "100": 1n, "500": 10n, "3000": 60n, "10000": 200n };
const V3_MAX_TICK = 887272n;
const MAX_UINT128 = (1n << 128n) - 1n;
const OP_DEPOSIT_GAS = 200_000n;
const RETRYABLE_GAS = 100_000n;
const MAX_RETRYABLE_GAS_PRICE = 1_000_000_000n;

const WORD_HEX = 64;
const MAX_WORD = "f".repeat(WORD_HEX);
const ADDRESS_PADDING = "0".repeat(24);
// An approval keeps its 16 high bytes zero: anything above 2^128-1 is unlimited in practice.
const APPROVAL_PADDING = "0".repeat(32);
const ZERO_ADDRESS = "0x" + "0".repeat(40);
const MAX_UINT256 = (1n << 256n) - 1n;
const AAVE_VARIABLE_RATE = 2n;
const ETHER_DECIMALS = 18;
const MAX_TOKEN_DECIMALS = 77;
const MIN_GAS = 21_000n;
const MAX_GAS = 1n << 24n;
export const MIN_BATCH_CALLS = 2;
export const MAX_BATCH_CALLS = 10;
// SwapRouter02 multicall: deadline, array offset, array length, element offset and
// element length, then one static single-pool swap padded to a whole word.
const ROUTER02_HEADS = 5;
const ROUTER02_INNER_WORDS = 7;
const ROUTER02_INNER_BYTES = 4 + ROUTER02_INNER_WORDS * 32;
const ROUTER02_PADDED_HEX = Math.ceil(ROUTER02_INNER_BYTES / 32) * WORD_HEX;
// 9999-12-31T23:59:59Z: the last deadline shown as a calendar time.
const MAX_CALENDAR_SECONDS = 253402300799n;

function addressOf(raw: unknown): string | null {
  if (typeof raw !== "string" || !/^0x[0-9a-fA-F]{40}$/.test(raw)) {
    return null;
  }
  const lower = raw.toLowerCase();
  return lower === ZERO_ADDRESS ? null : lower;
}

function quantityOf(raw: unknown): bigint | null {
  if (typeof raw !== "string" || !/^0x(?:0|[1-9a-fA-F][0-9a-fA-F]{0,63})$/.test(raw)) {
    return null;
  }
  return BigInt(raw);
}

function decimalOf(raw: unknown): bigint | null {
  if (typeof raw !== "string" || !/^(?:0|[1-9][0-9]{0,77})$/.test(raw)) {
    return null;
  }
  const value = BigInt(raw);
  return value <= MAX_UINT256 ? value : null;
}

function splitWords(args: string, count: number): string[] | null {
  if (args.length !== count * WORD_HEX) {
    return null;
  }
  const words: string[] = [];
  for (let i = 0; i < count; i++) {
    words.push(args.slice(i * WORD_HEX, (i + 1) * WORD_HEX));
  }
  return words;
}

// The 12 high padding bytes of an address word must be zero, and the address must not be.
function addressWord(word: string | undefined): string | null {
  if (word === undefined || word.slice(0, 24) !== ADDRESS_PADDING) {
    return null;
  }
  return addressOf("0x" + word.slice(24));
}

// A uint256 that may be zero. The uint256 max sentinel is never an amount.
function allowanceWord(word: string | undefined): bigint | null {
  if (word === undefined || word === MAX_WORD) {
    return null;
  }
  return BigInt("0x" + word);
}

function approvalWord(word: string | undefined): bigint | null {
  return word === undefined || word.slice(0, 32) !== APPROVAL_PADDING ? null : allowanceWord(word);
}

function amountWord(word: string | undefined): bigint | null {
  const value = allowanceWord(word);
  return value === null || value === 0n ? null : value;
}

// An integer narrower than a word: above zero, with every byte above its width zero.
function narrowWord(word: string | undefined, bits: number): bigint | null {
  const value = amountWord(word);
  return value === null || value >= 1n << BigInt(bits) ? null : value;
}

// An integer narrower than a word that may be zero, with every byte above its width zero.
function narrowOrZeroWord(word: string | undefined, bits: number): bigint | null {
  const value = allowanceWord(word);
  return value === null || value >= 1n << BigInt(bits) ? null : value;
}

// A value of 0 or 1 in a uint8 word.
function bitWord(word: string | undefined): bigint | null {
  const value = narrowOrZeroWord(word, 8);
  return value === null || value > 1n ? null : value;
}

function wordEquals(word: string | undefined, want: bigint): boolean {
  return word !== undefined && BigInt("0x" + word) === want;
}

// A null value is a word that failed its check, so the whole call is refused.
function assemble(kind: CallKind, values: FieldValues, max = false): CallFields | null {
  const out: CallFields = { kind, max };
  for (const name of ADDRESS_FIELDS) {
    const value = values[name];
    if (value === null) {
      return null;
    }
    if (value !== undefined) {
      out[name] = value;
    }
  }
  for (const name of INTEGER_FIELDS) {
    const value = values[name];
    if (value === null) {
      return null;
    }
    if (value !== undefined) {
      out[name] = value;
    }
  }
  return out;
}

// A call whose only argument is its value: the ETH wrapped, staked or deposited.
function payable(kind: CallKind, value: bigint, args: string): CallFields | null {
  return args === "" && value > 0n ? assemble(kind, { amount: value }) : null;
}

function decodeApprove(token: string, args: string): CallFields | null {
  const w = splitWords(args, 2);
  if (!w) {
    return null;
  }
  return assemble("erc20_approve", { token, spender: addressWord(w[0]), amount: approvalWord(w[1]) });
}

function decodeWethWithdraw(args: string): CallFields | null {
  const w = splitWords(args, 1);
  if (!w) {
    return null;
  }
  return assemble("weth_withdraw", { amount: amountWord(w[0]) });
}

// unwrap(amount) burns the sender's wstETH, the target, and credits stETH to the sender.
function decodeWstETHUnwrap(args: string): CallFields | null {
  const w = splitWords(args, 1);
  if (!w) {
    return null;
  }
  return assemble("wsteth_unwrap", { amount: amountWord(w[0]) });
}

// A swap never trades a token for itself, and its proceeds go to the sender.
function finishSwap(kind: CallKind, values: FieldValues, from: string): CallFields | null {
  const call = assemble(kind, values);
  if (call === null || call.tokenIn === call.tokenOut || call.recipient !== from) {
    return null;
  }
  return call;
}

// multicall(deadline, [exactInputSingle or exactOutputSingle]) with canonical offsets,
// one inner call of the exact length, zero padding and nothing after. Each single-pool
// struct is (tokenIn, tokenOut, fee, recipient, amount, limit, sqrtPriceLimitX96).
function decodeRouter02(args: string, from: string): CallFields | null {
  if (args.length !== ROUTER02_HEADS * WORD_HEX + ROUTER02_PADDED_HEX) {
    return null;
  }
  const heads = splitWords(args.slice(0, ROUTER02_HEADS * WORD_HEX), ROUTER02_HEADS);
  if (
    !heads ||
    !wordEquals(heads[1], 0x40n) ||
    !wordEquals(heads[2], 1n) ||
    !wordEquals(heads[3], 0x20n) ||
    !wordEquals(heads[4], BigInt(ROUTER02_INNER_BYTES))
  ) {
    return null;
  }
  const inner = args.slice(ROUTER02_HEADS * WORD_HEX, ROUTER02_HEADS * WORD_HEX + ROUTER02_INNER_BYTES * 2);
  const padding = args.slice(ROUTER02_HEADS * WORD_HEX + ROUTER02_INNER_BYTES * 2);
  if (!/^0*$/.test(padding)) {
    return null;
  }
  const selector = "0x" + inner.slice(0, 8);
  const kind =
    selector === SELECTOR_EXACT_INPUT_SINGLE
      ? "uniswap_v3_exact_in"
      : selector === SELECTOR_EXACT_OUTPUT_SINGLE
        ? "uniswap_v3_exact_out"
        : null;
  const w = splitWords(inner.slice(8), ROUTER02_INNER_WORDS);
  if (kind === null || !w || !wordEquals(w[6], 0n)) {
    return null;
  }
  const amounts: FieldValues =
    kind === "uniswap_v3_exact_in"
      ? { amountIn: amountWord(w[4]), minOut: amountWord(w[5]) }
      : { amountOut: amountWord(w[4]), maxIn: amountWord(w[5]) };
  return finishSwap(
    kind,
    {
      tokenIn: addressWord(w[0]),
      tokenOut: addressWord(w[1]),
      fee: narrowWord(w[2], 24),
      recipient: addressWord(w[3]),
      deadline: narrowWord(heads[0], 64),
      ...amounts,
    },
    from
  );
}

function isWETH(address: string | null, tables: Tables): boolean {
  return address !== null && tables.roles.get(address) === "weth";
}

// swapExactETHForTokens(minOut, [WETH, token], sender, deadline), path at its canonical
// offset. The ETH sold is the value.
function decodeV2ETHForTokens(args: string, value: bigint, from: string, tables: Tables): CallFields | null {
  const w = splitWords(args, 7);
  if (!w || value === 0n || !wordEquals(w[1], 4n * 32n) || !wordEquals(w[4], 2n)) {
    return null;
  }
  const tokenIn = addressWord(w[5]);
  if (!isWETH(tokenIn, tables)) {
    return null;
  }
  return finishSwap(
    "uniswap_v2_eth_for_tokens",
    {
      amountIn: value,
      minOut: amountWord(w[0]),
      recipient: addressWord(w[2]),
      deadline: narrowWord(w[3], 64),
      tokenIn,
      tokenOut: addressWord(w[6]),
    },
    from
  );
}

// swapExactTokensForETH(amountIn, minOut, [token, WETH], sender, deadline), path at its
// canonical offset.
function decodeV2TokensForETH(args: string, from: string, tables: Tables): CallFields | null {
  const w = splitWords(args, 8);
  if (!w || !wordEquals(w[2], 5n * 32n) || !wordEquals(w[5], 2n)) {
    return null;
  }
  const tokenOut = addressWord(w[7]);
  if (!isWETH(tokenOut, tables)) {
    return null;
  }
  return finishSwap(
    "uniswap_v2_tokens_for_eth",
    {
      amountIn: amountWord(w[0]),
      minOut: amountWord(w[1]),
      recipient: addressWord(w[3]),
      deadline: narrowWord(w[4], 64),
      tokenIn: addressWord(w[6]),
      tokenOut,
    },
    from
  );
}

function decodeAaveSupply(args: string): CallFields | null {
  const w = splitWords(args, 4);
  if (!w || !wordEquals(w[3], 0n)) {
    return null; // referral code
  }
  return assemble("aave_supply", {
    token: addressWord(w[0]),
    amount: amountWord(w[1]),
    onBehalfOf: addressWord(w[2]),
  });
}

function decodeAaveWithdraw(args: string): CallFields | null {
  const w = splitWords(args, 3);
  if (!w) {
    return null;
  }
  const max = w[1] === MAX_WORD;
  return assemble(
    "aave_withdraw",
    { token: addressWord(w[0]), amount: max ? undefined : amountWord(w[1]), recipient: addressWord(w[2]) },
    max
  );
}

function decodeAaveBorrow(args: string): CallFields | null {
  const w = splitWords(args, 5);
  if (!w || !wordEquals(w[2], AAVE_VARIABLE_RATE) || !wordEquals(w[3], 0n)) {
    return null; // interest rate mode, referral code
  }
  return assemble("aave_borrow", {
    token: addressWord(w[0]),
    amount: amountWord(w[1]),
    onBehalfOf: addressWord(w[4]),
  });
}

function decodeAaveRepay(args: string): CallFields | null {
  const w = splitWords(args, 4);
  if (!w || !wordEquals(w[2], AAVE_VARIABLE_RATE)) {
    return null;
  }
  const max = w[1] === MAX_WORD;
  return assemble(
    "aave_repay",
    { token: addressWord(w[0]), amount: max ? undefined : amountWord(w[1]), onBehalfOf: addressWord(w[3]) },
    max
  );
}

// submit(referral) with value: the referral must be the zero address.
function decodeLidoSubmit(args: string, value: bigint): CallFields | null {
  const w = splitWords(args, 1);
  if (!w || value === 0n || !wordEquals(w[0], 0n)) {
    return null;
  }
  return assemble("lido_submit", { amount: value });
}

// wrap(amount) spends the pinned stETH, which the calldata does not name. The role
// table holds it when the call does.
function decodeWstETHWrap(args: string, tables: Tables): CallFields | null {
  const w = splitWords(args, 1);
  const steth = [...tables.roles].filter(([, role]) => role === "steth").map(([address]) => address);
  if (!w || steth.length !== 1) {
    return null;
  }
  return assemble("wsteth_wrap", { token: steth[0], amount: amountWord(w[0]) });
}

// Lighter's L1CoreMessaging calls act on the sender's own account (DA-96).
function decodeLighter(selector: string, args: string): CallFields | null | undefined {
  if (selector === SELECTOR_LIGHTER_CREATE_ORDER) {
    const w = splitWords(args, 6);
    return w
      ? assemble("lighter_create_order", {
          account: narrowOrZeroWord(w[0], 48),
          market: narrowOrZeroWord(w[1], 64),
          base: narrowWord(w[2], 48),
          price: narrowWord(w[3], 32),
          side: bitWord(w[4]),
          orderType: bitWord(w[5]),
        })
      : null;
  }
  if (selector === SELECTOR_LIGHTER_CANCEL_ALL) {
    const w = splitWords(args, 1);
    return w ? assemble("lighter_cancel_all_orders", { account: narrowOrZeroWord(w[0], 48) }) : null;
  }
  if (selector === SELECTOR_LIGHTER_WITHDRAW) {
    const w = splitWords(args, 4);
    return w
      ? assemble("lighter_withdraw", {
          account: narrowOrZeroWord(w[0], 48),
          asset: narrowWord(w[1], 16),
          route: bitWord(w[2]),
          base: narrowWord(w[3], 64),
        })
      : null;
  }
  return undefined;
}

// The CREATE2 deployer call: the salt word, the creation code and the constructor
// argument, with no selector. The salt and the argument name the same owner.
function decodeFlashDeploy(hex: string, value: bigint): CallFields | null {
  if (value !== 0n || hex.length !== 2 * WORD_HEX + FLASH_INIT_HEX_LENGTH || hex.slice(0, WORD_HEX) !== hex.slice(-WORD_HEX)) {
    return null;
  }
  return assemble("flash_deploy_receiver", { recipient: addressWord(hex.slice(0, WORD_HEX)) });
}

// run(plan) on the sender's own receiver, which pays its profit only to the sender.
function decodeFlashRun(args: string, from: string): CallFields | null {
  const w = splitWords(args, 9);
  if (!w) {
    return null;
  }
  const source = bitWord(w[0]);
  const loanFee = narrowOrZeroWord(w[1], 24);
  const buyFee = narrowWord(w[4], 24);
  const sellFee = narrowWord(w[5], 24);
  if (source === null || loanFee === null || buyFee === null || sellFee === null) {
    return null;
  }
  const pool = (f: bigint): boolean => FLASH_FEES.includes(f);
  // Only a Uniswap V3 pool lends (source 1); the receiver's Balancer path is never signed.
  const loanOk = source === 1n && pool(loanFee) && loanFee !== buyFee && loanFee !== sellFee;
  if (!pool(buyFee) || !pool(sellFee) || buyFee === sellFee || !loanOk) {
    return null;
  }
  return assemble("flash_arbitrage", {
    recipient: from,
    token: addressWord(w[2]),
    amount: amountWord(w[3]),
    source,
    loanFee: source === 1n ? loanFee : undefined,
    buyFee,
    sellFee,
    minMid: amountWord(w[6]),
    minProfit: amountWord(w[7]),
    deadline: narrowWord(w[8], 64),
  });
}

// depositETHTo(to, 200000, "") with value: the OP Stack bridge deposits the value for to.
function decodeOPDeposit(args: string, value: bigint): CallFields | null {
  const w = splitWords(args, 4);
  if (!w || value === 0n || !wordEquals(w[1], OP_DEPOSIT_GAS) || !wordEquals(w[2], 96n) || !wordEquals(w[3], 0n)) {
    return null;
  }
  return assemble("op_deposit_eth", { amount: value, recipient: addressWord(w[0]) });
}

// unsafeCreateRetryableTicket with one address as recipient and both refund addresses,
// 100000 L2 gas at most 1 gwei, no data, and a value of the amount plus the fees.
function decodeRetryable(args: string, value: bigint): CallFields | null {
  const w = splitWords(args, 9);
  if (!w) {
    return null;
  }
  const to = addressWord(w[0]);
  const amount = amountWord(w[1]);
  const submission = amountWord(w[2]);
  const price = amountWord(w[6]);
  if (
    to === null ||
    addressWord(w[3]) !== to ||
    addressWord(w[4]) !== to ||
    amount === null ||
    submission === null ||
    price === null ||
    price > MAX_RETRYABLE_GAS_PRICE ||
    !wordEquals(w[5], RETRYABLE_GAS) ||
    !wordEquals(w[7], 256n) ||
    !wordEquals(w[8], 0n) ||
    value !== amount + submission + RETRYABLE_GAS * price
  ) {
    return null;
  }
  return assemble("arbitrum_retryable", { amount, recipient: to });
}

// depositForBurnWithHook of the pinned USDC to the sender's address on OP, Arbitrum or
// Base Sepolia, any caller, a maximum fee below the amount, and the forwarding hook.
function decodeCCTPBurn(args: string): CallFields | null {
  const w = splitWords(args, 10);
  if (!w) {
    return null;
  }
  const amount = amountWord(w[0]);
  const domain = narrowWord(w[1], 32);
  const maxFee = allowanceWord(w[5]);
  const finality = narrowWord(w[6], 32);
  if (
    amount === null ||
    domain === null ||
    CCTP_DOMAINS[domain.toString()] === undefined ||
    addressWord(w[3]) !== CCTP_USDC ||
    !wordEquals(w[4], 0n) ||
    maxFee === null ||
    maxFee >= amount ||
    (finality !== 1000n && finality !== 2000n) ||
    !wordEquals(w[7], 256n) ||
    !wordEquals(w[8], 32n) ||
    w[9] !== CCTP_HOOK_WORD
  ) {
    return null;
  }
  return assemble("cctp_burn_with_hook", { amount, domain, maxFee, finality, token: CCTP_USDC, recipient: addressWord(w[2]) });
}

// An int24 tick in two's complement within the V3 tick range.
function tickWord(word: string | undefined): bigint | null {
  if (word === undefined) {
    return null;
  }
  let value = BigInt("0x" + word);
  if (value >= 1n << 255n) {
    value -= 1n << 256n;
  }
  return value >= -V3_MAX_TICK && value <= V3_MAX_TICK ? value : null;
}

// At least one amount, and minimums not above their amounts with at least one above zero.
function depositHolds(a0: bigint | null, a1: bigint | null, m0: bigint | null, m1: bigint | null): boolean {
  return a0 !== null && a1 !== null && m0 !== null && m1 !== null && (a0 > 0n || a1 > 0n) && (m0 > 0n || m1 > 0n) && m0 <= a0 && m1 <= a1;
}

// A zero amount is left out of the fields, as Go leaves it out of the view.
function nonZero(v: bigint | null): bigint | null | undefined {
  return v === 0n ? undefined : v;
}

function decodeV3Mint(args: string): CallFields | null {
  const w = splitWords(args, 11);
  if (!w) {
    return null;
  }
  const fee = narrowWord(w[2], 24);
  const spacing = fee === null ? undefined : V3_SPACING[fee.toString()];
  const lower = tickWord(w[3]);
  const upper = tickWord(w[4]);
  const [a0, a1, m0, m1] = [allowanceWord(w[5]), allowanceWord(w[6]), allowanceWord(w[7]), allowanceWord(w[8])];
  if (
    addressWord(w[0]) !== V3_TOKEN0 ||
    addressWord(w[1]) !== V3_TOKEN1 ||
    spacing === undefined ||
    lower === null ||
    upper === null ||
    lower >= upper ||
    lower % spacing !== 0n ||
    upper % spacing !== 0n ||
    !depositHolds(a0, a1, m0, m1)
  ) {
    return null;
  }
  return assemble("v3_mint", {
    tokenIn: V3_TOKEN0,
    tokenOut: V3_TOKEN1,
    fee,
    lower,
    upper,
    recipient: addressWord(w[9]),
    deadline: narrowWord(w[10], 64),
    amount0: nonZero(a0),
    amount1: nonZero(a1),
    min0: nonZero(m0),
    min1: nonZero(m1),
  });
}

function decodeV3Increase(args: string): CallFields | null {
  const w = splitWords(args, 6);
  if (!w) {
    return null;
  }
  const [a0, a1, m0, m1] = [allowanceWord(w[1]), allowanceWord(w[2]), allowanceWord(w[3]), allowanceWord(w[4])];
  if (!depositHolds(a0, a1, m0, m1)) {
    return null;
  }
  return assemble("v3_increase", {
    tokenId: amountWord(w[0]),
    deadline: narrowWord(w[5], 64),
    amount0: nonZero(a0),
    amount1: nonZero(a1),
    min0: nonZero(m0),
    min1: nonZero(m1),
  });
}

// collect of every owed token of one position, to the recipient.
function decodeV3Collect(args: string): CallFields | null {
  const w = splitWords(args, 4);
  if (!w || !wordEquals(w[2], MAX_UINT128) || !wordEquals(w[3], MAX_UINT128)) {
    return null;
  }
  return assemble("v3_collect", { tokenId: amountWord(w[0]), recipient: addressWord(w[1]) });
}

// multicall(bytes[]) of decreaseLiquidity and then collect of the same position, in the
// canonical layout of 17 words.
function decodeV3DecreaseCollect(args: string): CallFields | null {
  const w = splitWords(args, 17);
  if (
    !w ||
    !wordEquals(w[0], 32n) ||
    !wordEquals(w[1], 2n) ||
    !wordEquals(w[2], 64n) ||
    !wordEquals(w[3], 288n) ||
    !wordEquals(w[4], 164n) ||
    !wordEquals(w[11], 132n)
  ) {
    return null;
  }
  const dec = args.slice(5 * WORD_HEX, 5 * WORD_HEX + 328);
  const col = args.slice(12 * WORD_HEX, 12 * WORD_HEX + 264);
  if (
    args.slice(5 * WORD_HEX + 328, 11 * WORD_HEX) !== "0".repeat(56) ||
    args.slice(12 * WORD_HEX + 264) !== "0".repeat(56) ||
    "0x" + dec.slice(0, 8) !== SELECTOR_V3_DECREASE ||
    "0x" + col.slice(0, 8) !== SELECTOR_V3_COLLECT
  ) {
    return null;
  }
  const d = splitWords(dec.slice(8), 5);
  const collect = decodeV3Collect(col.slice(8));
  if (!d || collect === null) {
    return null;
  }
  const tokenId = amountWord(d[0]);
  const liquidity = amountWord(d[1]);
  const m0 = allowanceWord(d[2]);
  const m1 = allowanceWord(d[3]);
  if (
    tokenId === null ||
    tokenId !== collect.tokenId ||
    liquidity === null ||
    liquidity > MAX_UINT128 ||
    m0 === null ||
    m1 === null ||
    (m0 === 0n && m1 === 0n)
  ) {
    return null;
  }
  return assemble("v3_decrease_collect", {
    tokenId,
    liquidity,
    min0: nonZero(m0),
    min1: nonZero(m1),
    deadline: narrowWord(d[4], 64),
    recipient: collect.recipient ?? null,
  });
}

function decodeV3(selector: string, args: string): CallFields | null | undefined {
  switch (selector) {
    case SELECTOR_V3_MINT:
      return decodeV3Mint(args);
    case SELECTOR_V3_INCREASE:
      return decodeV3Increase(args);
    case SELECTOR_V3_MULTICALL:
      return decodeV3DecreaseCollect(args);
    case SELECTOR_V3_COLLECT:
      return decodeV3Collect(args);
    case SELECTOR_V3_BURN: {
      const w = splitWords(args, 1);
      return w ? assemble("v3_burn", { tokenId: amountWord(w[0]) }) : null;
    }
    default:
      return undefined;
  }
}

// The role of the target picks the calls it accepts. A listed token also accepts
// approve. Any other pair of target and selector is refused.
function decodeByRole(role: Role | undefined, selector: string, args: string, value: bigint, from: string, tables: Tables): CallFields | null | undefined {
  switch (role) {
    case "weth":
      if (selector === SELECTOR_DEPOSIT) return payable("weth_deposit", value, args);
      if (selector === SELECTOR_WETH_WITHDRAW) return value === 0n ? decodeWethWithdraw(args) : null;
      return undefined;
    case "aave_pool":
      if (value !== 0n) return null;
      if (selector === SELECTOR_AAVE_SUPPLY) return decodeAaveSupply(args);
      if (selector === SELECTOR_AAVE_WITHDRAW) return decodeAaveWithdraw(args);
      if (selector === SELECTOR_AAVE_BORROW) return decodeAaveBorrow(args);
      if (selector === SELECTOR_AAVE_REPAY) return decodeAaveRepay(args);
      return undefined;
    case "uniswap_v3_router":
      if (selector === SELECTOR_MULTICALL) return value === 0n ? decodeRouter02(args, from) : null;
      return undefined;
    case "uniswap_v2_router":
      if (selector === SELECTOR_V2_ETH_FOR_TOKENS) return decodeV2ETHForTokens(args, value, from, tables);
      if (selector === SELECTOR_V2_TOKENS_FOR_ETH) return value === 0n ? decodeV2TokensForETH(args, from, tables) : null;
      return undefined;
    case "steth":
      if (selector === SELECTOR_LIDO_SUBMIT) return decodeLidoSubmit(args, value);
      return undefined;
    case "wsteth":
      if (selector === SELECTOR_WSTETH_WRAP) return value === 0n ? decodeWstETHWrap(args, tables) : null;
      if (selector === SELECTOR_WSTETH_UNWRAP) return value === 0n ? decodeWstETHUnwrap(args) : null;
      return undefined;
    case "rocket_deposit_pool":
      if (selector === SELECTOR_DEPOSIT) return payable("rocketpool_deposit", value, args);
      return undefined;
    case "lighter_messaging":
      return value === 0n ? decodeLighter(selector, args) : null;
    case "flash_receiver":
      return selector === SELECTOR_FLASH_RUN && value === 0n ? decodeFlashRun(args, from) : null;
    case "canonical_bridge":
      return selector === SELECTOR_OP_DEPOSIT_ETH ? decodeOPDeposit(args, value) : undefined;
    case "arbitrum_inbox":
      return selector === SELECTOR_ARBITRUM_RETRYABLE ? decodeRetryable(args, value) : undefined;
    case "cctp_messenger":
      if (selector === SELECTOR_CCTP_BURN_WITH_HOOK) return value === 0n ? decodeCCTPBurn(args) : null;
      return undefined;
    case "uniswap_v3_positions": {
      const call = decodeV3(selector, args);
      return call === undefined || value === 0n ? call : null;
    }
    default:
      return undefined;
  }
}

function decodeCall(toRaw: unknown, valueHex: unknown, dataHex: unknown, from: string, tables: Tables): CallFields | null {
  const to = addressOf(toRaw);
  const value = quantityOf(valueHex);
  if (to === null || value === null || typeof dataHex !== "string" || !/^0x(?:[0-9a-fA-F]{2})*$/.test(dataHex)) {
    return null;
  }
  const role = tables.roles.get(to);
  if (dataHex === "0x") {
    // ETH sent to wstETH with empty calldata stakes and wraps in one step.
    const call = role === "wsteth" ? payable("lido_stake_wrap", value, "") : null;
    return call === null ? null : { ...call, target: to };
  }
  if (dataHex.length < 10) {
    return null;
  }
  const data = dataHex.toLowerCase();
  if (role === "flash_create2_deployer") {
    const call = decodeFlashDeploy(data.slice(2), value);
    return call === null ? null : { ...call, target: to };
  }
  const selector = data.slice(0, 10);
  const args = data.slice(10);
  let fields = decodeByRole(role, selector, args, value, from, tables);
  if (fields === undefined) {
    fields = tables.tokens.has(to) && selector === SELECTOR_APPROVE && value === 0n ? decodeApprove(to, args) : null;
  }
  return fields === null ? null : { ...fields, target: to };
}

function present<T>(raw: unknown, parse: (value: unknown) => T | null): T | null | undefined {
  return raw === undefined ? undefined : parse(raw);
}

function tokenAddressOf(raw: unknown): string | null {
  return raw !== null && typeof raw === "object" ? addressOf((raw as Record<string, unknown>).address) : null;
}

// "buy"/"sell" and "limit"/"market" as the 0 or 1 the calldata holds.
function choiceOf(zero: string, one: string): (raw: unknown) => bigint | null {
  return (raw) => (raw === zero ? 0n : raw === one ? 1n : null);
}

function lighterOf(raw: unknown): LighterView | null {
  return raw !== null && typeof raw === "object" && !Array.isArray(raw) ? (raw as LighterView) : null;
}

function flashOf(raw: unknown): FlashView | null {
  return raw !== null && typeof raw === "object" && !Array.isArray(raw) ? (raw as FlashView) : null;
}

function cctpOf(raw: unknown): CCTPView | null {
  return raw !== null && typeof raw === "object" && !Array.isArray(raw) ? (raw as CCTPView) : null;
}

function positionOf(raw: unknown): PositionView | null {
  return raw !== null && typeof raw === "object" && !Array.isArray(raw) ? (raw as PositionView) : null;
}

// A signed tick as Go writes it: an optional minus and no leading zeros.
function tickOf(raw: unknown): bigint | null {
  if (typeof raw !== "string" || !/^(?:0|-?[1-9][0-9]{0,6})$/.test(raw)) {
    return null;
  }
  const value = BigInt(raw);
  return value >= -V3_MAX_TICK && value <= V3_MAX_TICK ? value : null;
}

function feeOf(raw: unknown): bigint | null {
  return typeof raw === "number" && Number.isSafeInteger(raw) && raw >= 0 ? BigInt(raw) : null;
}

// The typed fields of Go's reviewed view, in the same canonical form as the decoder output.
function viewFields(view: CallView): CallFields | null {
  const kind = CALL_KINDS.find((k) => k === view.kind);
  if (kind === undefined || (view.max !== undefined && typeof view.max !== "boolean")) {
    return null;
  }
  const lighter = view.lighter === undefined ? {} : lighterOf(view.lighter);
  const flash = view.flash === undefined ? {} : flashOf(view.flash);
  const cctp = view.cctp === undefined ? {} : cctpOf(view.cctp);
  const position = view.position === undefined ? {} : positionOf(view.position);
  if (lighter === null || flash === null || cctp === null || position === null) {
    return null;
  }
  return assemble(
    kind,
    {
      target: addressOf(view.target),
      token: present(view.token, tokenAddressOf),
      tokenIn: present(view.tokenIn, tokenAddressOf),
      tokenOut: present(view.tokenOut, tokenAddressOf),
      spender: present(view.spender, addressOf),
      recipient: present(view.recipient, addressOf),
      onBehalfOf: present(view.onBehalfOf, addressOf),
      amount: present(view.amount, decimalOf),
      amountIn: present(view.amountIn, decimalOf),
      amountOut: present(view.amountOut, decimalOf),
      minOut: present(view.minOut, decimalOf),
      maxIn: present(view.maxIn, decimalOf),
      fee: present(view.fee, feeOf),
      deadline: present(view.deadline, decimalOf),
      account: present(lighter.account, decimalOf),
      market: present(lighter.market, decimalOf),
      base: present(lighter.base, decimalOf),
      price: present(lighter.price, decimalOf),
      side: present(lighter.side, choiceOf("buy", "sell")),
      orderType: present(lighter.orderType, choiceOf("limit", "market")),
      asset: present(lighter.asset, decimalOf),
      route: present(lighter.route, decimalOf),
      source: present(flash.source, choiceOf("balancer", "uniswap")),
      loanFee: present(flash.loanFee, decimalOf),
      buyFee: present(flash.buyFee, decimalOf),
      sellFee: present(flash.sellFee, decimalOf),
      minMid: present(flash.minMid, decimalOf),
      minProfit: present(flash.minProfit, decimalOf),
      domain: present(cctp.domain, decimalOf),
      maxFee: present(cctp.maxFee, decimalOf),
      finality: present(cctp.finality, decimalOf),
      tokenId: present(position.tokenId, decimalOf),
      liquidity: present(position.liquidity, decimalOf),
      amount0: present(position.amount0, decimalOf),
      amount1: present(position.amount1, decimalOf),
      min0: present(position.min0, decimalOf),
      min1: present(position.min1, decimalOf),
      lower: present(position.lower, tickOf),
      upper: present(position.upper, tickOf),
    },
    view.max === true
  );
}

function sameFields(a: CallFields, b: CallFields): boolean {
  return (
    a.kind === b.kind &&
    a.max === b.max &&
    ADDRESS_FIELDS.every((name) => a[name] === b[name]) &&
    INTEGER_FIELDS.every((name) => a[name] === b[name])
  );
}

function ownsProceeds(call: CallFields, account: string): boolean {
  return PROCEEDS_FIELDS.every((name) => call[name] === undefined || call[name] === account);
}

// The role and token tables are Go's. The page accepts only well-formed entries.
export function parseTables(rolesRaw: unknown, tokensRaw: unknown): Tables | null {
  if (rolesRaw === null || typeof rolesRaw !== "object" || tokensRaw === null || typeof tokensRaw !== "object") {
    return null;
  }
  const roles = new Map<string, Role>();
  for (const [key, value] of Object.entries(rolesRaw as Record<string, unknown>)) {
    const address = addressOf(key);
    const role = ROLES.find((r) => r === value);
    if (address === null || role === undefined || roles.has(address)) {
      return null;
    }
    roles.set(address, role);
  }
  const tokens = new Map<string, number>();
  for (const [key, value] of Object.entries(tokensRaw as Record<string, unknown>)) {
    const address = addressOf(key);
    if (
      address === null ||
      tokens.has(address) ||
      typeof value !== "number" ||
      !Number.isInteger(value) ||
      value < 0 ||
      value > MAX_TOKEN_DECIMALS
    ) {
      return null;
    }
    tokens.set(address, value);
  }
  return { roles, tokens };
}

// Every entry of Go's role table must be a contract that the page pins for the session's
// chain, with the same role. The one exception is the sender's flash receiver on a chain
// that pins the flash deployer: one unpinned address, whose run pays only the sender.
// shortcut: the page trusts Go's CREATE2 derivation of the receiver, because it has no
// keccak; add one to the page to check the address itself.
export function rolesPinned(roles: Map<string, Role>, chainId: number): boolean {
  const pinned = PINNED_ROLES[String(chainId)];
  if (pinned === undefined) {
    return false;
  }
  let receivers = 0;
  for (const [address, role] of roles) {
    if (role === "flash_receiver" && pinned[address] === undefined && Object.values(pinned).includes("flash_create2_deployer")) {
      receivers++;
      continue;
    }
    if (pinned[address] !== role) {
      return false;
    }
  }
  return receivers <= 1;
}

// The tokens of a call with the decimals the page shows for each: every token field,
// and a target that is a WETH, stETH or wstETH token, which the page shows with 18
// decimals.
function tokenWant(call: CallFields, view: CallView, tables: Tables): Map<string, number> {
  const want = new Map<string, number>();
  for (const name of ["token", "tokenIn", "tokenOut"] as const) {
    const address = call[name];
    const shown = view[name];
    if (address !== undefined && shown !== undefined) {
      want.set(address, shown.decimals);
    }
  }
  const role = call.target === undefined ? undefined : tables.roles.get(call.target);
  if (call.target !== undefined && role !== undefined && ROLE_TOKENS[role] !== undefined && !want.has(call.target)) {
    want.set(call.target, ETHER_DECIMALS);
  }
  return want;
}

// The token table must name exactly the tokens the page shows, with the same decimals.
export function tokenTableAgrees(want: Map<string, number>, tables: Tables): boolean {
  if (want.size !== tables.tokens.size) {
    return false;
  }
  for (const [address, decimals] of want) {
    if (tables.tokens.get(address) !== decimals) {
      return false;
    }
  }
  return true;
}

// Display metadata is what Go's registry lookup gave for the decoded addresses. The
// page accepts exactly the forms Go accepts and refuses anything else instead of
// cleaning it: a symbol of 1 to 16 ASCII letters or digits that is not ETH, and a
// protocol name of 1 to 24 ASCII letters, digits, spaces, dots or hyphens with no
// space at either end. The text reaches the DOM through textContent only.
const SYMBOL_FORM = /^[A-Za-z0-9]{1,16}$/;
const VENUE_FORM = /^[A-Za-z0-9.-](?:[A-Za-z0-9 .-]{0,22}[A-Za-z0-9.-])?$/;

function formatUnits(value: bigint, decimals: number): string {
  const base = 10n ** BigInt(decimals);
  const fraction = (value % base).toString().padStart(decimals, "0").replace(/0+$/, "");
  const whole = (value / base).toString();
  return fraction === "" ? whole : `${whole}.${fraction}`;
}

function symbolOf(token: TokenView | undefined): string | null {
  if (token === null || typeof token !== "object") {
    return null;
  }
  const symbol: unknown = token.symbol;
  return typeof symbol === "string" && SYMBOL_FORM.test(symbol) && symbol.toUpperCase() !== "ETH" ? symbol : null;
}

// The venue names a protocol contract: the spender of an approve, the target of a swap
// or an Aave call. Go states which contract it looked up, and the page requires that it
// is the one the calldata names. A revoke of an unlisted spender has no venue, which
// this returns as "".
function venueOf(call: CallFields, view: CallView): string | null {
  const contract = call.kind === "erc20_approve" ? call.spender : call.target;
  if (call.kind === "erc20_approve" && call.amount === 0n && view.venue === undefined && view.venueContract === undefined) {
    return "";
  }
  const named = addressOf(view.venueContract);
  const venue: unknown = view.venue;
  if (named === null || named !== contract || typeof venue !== "string" || !VENUE_FORM.test(venue)) {
    return null;
  }
  return venue;
}

// "100 USDC": the decoded amount in the token's own decimals from the view.
function tokenAmount(value: bigint | undefined, token: TokenView | undefined): string | null {
  const symbol = symbolOf(token);
  if (value === undefined || symbol === null || token === undefined) {
    return null;
  }
  const decimals = token.decimals;
  if (!Number.isInteger(decimals) || decimals < 0 || decimals > MAX_TOKEN_DECIMALS) {
    return null;
  }
  return `${formatUnits(value, decimals)} ${symbol}`;
}

function ether(value: bigint | undefined): string | null {
  return value === undefined ? null : formatUnits(value, ETHER_DECIMALS);
}

// "USDC 0xA0b8...": every token the call carries, with the address the calldata names.
// The address text is Go's checksummed form, which the field comparison already matched
// to the decoded address.
function tokenEntries(call: CallFields, view: CallView): string[] | null {
  const shown: string[] = [];
  for (const name of ["token", "tokenIn", "tokenOut"] as const) {
    if (call[name] === undefined) {
      continue;
    }
    const token = view[name];
    const symbol = symbolOf(token);
    if (symbol === null || token === undefined) {
      return null;
    }
    shown.push(`${symbol} ${token.address}`);
  }
  return shown;
}

// "Tokens: USDC 0xA0b8..., WETH 0xC02a...", or "" for no token.
export function tokenLine(entries: string[]): string {
  if (entries.length === 0) {
    return "";
  }
  return `${entries.length === 1 ? "Token" : "Tokens"}: ${entries.join(", ")}`;
}

function utcTime(unixSeconds: bigint): string {
  return new Date(Number(unixSeconds) * 1000).toISOString().replace("T", " ").replace(".000Z", " UTC");
}

function count(n: bigint, unit: string): string {
  return `${n.toString()} ${unit}${n === 1n ? "" : "s"}`;
}

// The deadline as a calendar time, with how far it lies from the page's clock.
function expiry(deadline: bigint, nowMs: number): string {
  if (deadline > MAX_CALENDAR_SECONDS) {
    return "after the year 9999";
  }
  const at = utcTime(deadline);
  const now = BigInt(Math.floor(nowMs / 1000));
  if (deadline <= now) {
    return `${at}, which has already passed, so the swap will fail`;
  }
  const left = deadline - now;
  const ahead =
    left < 60n
      ? count(left, "second")
      : left < 3600n
        ? count(left / 60n, "minute")
        : left < 86400n
          ? count(left / 3600n, "hour")
          : count(left / 86400n, "day");
  return `${at}, in ${ahead}`;
}

// Template tag that yields null when any interpolated part is missing, so a
// line is never rendered with a hole in it.
function sentence(parts: TemplateStringsArray, ...values: (string | null)[]): string | null {
  let out = parts[0] ?? "";
  for (let i = 0; i < values.length; i++) {
    const value = values[i];
    if (value === null || value === undefined) {
      return null;
    }
    out += value + (parts[i + 1] ?? "");
  }
  return out;
}

function describeSwap(call: CallFields, view: CallView, nowMs: number): [string | null, string | null] {
  const venue = venueOf(call, view);
  const fee = call.fee === undefined ? null : formatUnits(call.fee, 4);
  const expires = call.deadline === undefined ? null : expiry(call.deadline, nowMs);
  const detail = sentence`Proceeds go to your own account. Expires ${expires}.`;
  switch (call.kind) {
    case "uniswap_v3_exact_in":
      return [
        sentence`Swap exactly ${tokenAmount(call.amountIn, view.tokenIn)} for at least ${tokenAmount(call.minOut, view.tokenOut)} (${venue}, fee ${fee}%)`,
        detail,
      ];
    case "uniswap_v3_exact_out":
      return [
        sentence`Swap at most ${tokenAmount(call.maxIn, view.tokenIn)} for exactly ${tokenAmount(call.amountOut, view.tokenOut)} (${venue}, fee ${fee}%)`,
        detail,
      ];
    case "uniswap_v2_eth_for_tokens":
      return [sentence`Swap exactly ${ether(call.amountIn)} ETH for at least ${tokenAmount(call.minOut, view.tokenOut)} (${venue})`, detail];
    default:
      return [sentence`Swap exactly ${tokenAmount(call.amountIn, view.tokenIn)} for at least ${ether(call.minOut)} ETH (${venue})`, detail];
  }
}

// The WETH and staking kinds name their contracts by role, so they carry no venue.
function withoutVenue(view: CallView, line: string | null): [string | null, string | null] {
  return view.venue === undefined && view.venueContract === undefined ? [line, ""] : [null, null];
}

// One or two plain lines built from the decoded bytes. A null line means the
// view lacks display metadata the kind needs.
function describe(call: CallFields, view: CallView, nowMs: number): [string | null, string | null] {
  const symbol = symbolOf(view.token);
  const amount = tokenAmount(call.amount, view.token);
  switch (call.kind) {
    case "erc20_approve": {
      const venue = venueOf(call, view);
      const spender = sentence`Spender: ${view.spender ?? null}`;
      if (call.amount !== 0n) {
        return [sentence`Approve ${venue} to spend exactly ${amount}`, spender];
      }
      return [
        venue === ""
          ? sentence`Revoke the permission of an unlisted spender to spend ${symbol}`
          : sentence`Revoke ${venue}'s permission to spend ${symbol}`,
        spender,
      ];
    }
    case "weth_deposit":
      return withoutVenue(view, sentence`Wrap ${ether(call.amount)} ETH into ${ROLE_TOKENS.weth ?? null}`);
    case "weth_withdraw":
      return withoutVenue(view, sentence`Unwrap ${ether(call.amount)} ${ROLE_TOKENS.weth ?? null} into ETH`);
    case "uniswap_v3_exact_in":
    case "uniswap_v3_exact_out":
    case "uniswap_v2_eth_for_tokens":
    case "uniswap_v2_tokens_for_eth":
      return describeSwap(call, view, nowMs);
    case "aave_supply":
      return [sentence`Supply ${amount} to ${venueOf(call, view)} for your own account`, ""];
    case "aave_withdraw":
      return [
        call.max
          ? sentence`Withdraw your entire ${symbol} balance from ${venueOf(call, view)} to your own account`
          : sentence`Withdraw ${amount} from ${venueOf(call, view)} to your own account`,
        "",
      ];
    case "aave_borrow":
      return [sentence`Borrow ${amount} from ${venueOf(call, view)} for your own account (variable rate)`, ""];
    case "aave_repay":
      return [
        call.max
          ? sentence`Repay your entire ${symbol} debt to ${venueOf(call, view)} for your own account`
          : sentence`Repay ${amount} to ${venueOf(call, view)} for your own account`,
        "",
      ];
    case "lido_submit":
      return withoutVenue(view, sentence`Stake ${ether(call.amount)} ETH with Lido for ${ROLE_TOKENS.steth ?? null}`);
    case "lido_stake_wrap":
      return withoutVenue(view, sentence`Stake ${ether(call.amount)} ETH with Lido for ${ROLE_TOKENS.wsteth ?? null}`);
    case "wsteth_wrap":
      return withoutVenue(view, sentence`Wrap ${amount} into ${ROLE_TOKENS.wsteth ?? null}`);
    case "wsteth_unwrap":
      return withoutVenue(view, sentence`Unwrap ${ether(call.amount)} ${ROLE_TOKENS.wsteth ?? null} into ${ROLE_TOKENS.steth ?? null}`);
    case "rocketpool_deposit":
      return withoutVenue(view, sentence`Deposit ${ether(call.amount)} ETH into Rocket Pool for rETH`);
    case "lighter_create_order":
    case "lighter_cancel_all_orders":
    case "lighter_withdraw":
      return describeLighter(call, view);
    case "op_deposit_eth":
      return [sentence`Bridge ${ether(call.amount)} ETH through the ${venueOf(call, view)} to your own address`, ""];
    case "arbitrum_retryable":
      return [
        sentence`Bridge ${ether(call.amount)} ETH through the ${venueOf(call, view)} to your own address`,
        "The value sent also pays the Arbitrum submission and L2 gas fees. Unused fees are refunded to your address.",
      ];
    case "cctp_burn_with_hook": {
      const destination = call.domain === undefined ? null : (CCTP_DOMAINS[call.domain.toString()] ?? null);
      return [
        sentence`Send ${amount} to ${destination} by ${venueOf(call, view)}`,
        sentence`Circle mints it to your own address and keeps up to ${tokenAmount(call.maxFee, view.token)}.`,
      ];
    }
    case "v3_mint":
    case "v3_increase":
    case "v3_decrease_collect":
    case "v3_collect":
    case "v3_burn":
      return describeV3(call, view, nowMs);
    case "flash_deploy_receiver":
      return withoutVenue(view, sentence`Deploy your own flash-loan receiver through the CREATE2 deployer ${call.target ?? null}. Only your account can run it, and it pays only your account`);
    case "flash_arbitrage":
      return describeFlash(call, view, nowMs);
  }
}

// The token amounts of an increase or a decrease are in base units: the calldata names
// the position, not its tokens, and the approvals before an increase name them.
function describeV3(call: CallFields, view: CallView, nowMs: number): [string | null, string | null] {
  const venue = venueOf(call, view);
  const id = call.tokenId === undefined ? null : `#${call.tokenId.toString()}`;
  const n = (v: bigint | undefined): string => (v === undefined ? "0" : v.toString());
  const expires = call.deadline === undefined ? null : sentence`Expires ${expiry(call.deadline, nowMs)}.`;
  switch (call.kind) {
    case "v3_mint": {
      const fee = call.fee === undefined ? null : formatUnits(call.fee, 4);
      const a0 = tokenAmount(call.amount0 ?? 0n, view.tokenIn);
      const a1 = tokenAmount(call.amount1 ?? 0n, view.tokenOut);
      const m0 = tokenAmount(call.min0 ?? 0n, view.tokenIn);
      const m1 = tokenAmount(call.min1 ?? 0n, view.tokenOut);
      const ticks = call.lower === undefined || call.upper === undefined ? null : `${call.lower.toString()} to ${call.upper.toString()}`;
      return [
        sentence`Open a liquidity position (${venue}, fee ${fee}%, ticks ${ticks}) with at most ${a0} and ${a1}, and at least ${m0} and ${m1}, owned by your own account`,
        expires,
      ];
    }
    case "v3_increase":
      return [
        sentence`Add to your position ${id} (${venue}) at most ${n(call.amount0)} and ${n(call.amount1)} base units of its two tokens, and at least ${n(call.min0)} and ${n(call.min1)}`,
        expires,
      ];
    case "v3_decrease_collect":
      return [
        sentence`Remove ${n(call.liquidity)} liquidity from your position ${id} (${venue}) for at least ${n(call.min0)} and ${n(call.min1)} base units of its two tokens, and collect them with every owed token to your own account`,
        expires,
      ];
    case "v3_collect":
      return [sentence`Collect every owed token of your position ${id} (${venue}) to your own account`, ""];
    default:
      return [sentence`Close your empty position ${id} (${venue})`, ""];
  }
}

function describeFlash(call: CallFields, view: CallView, nowMs: number): [string | null, string | null] {
  if (view.venue !== undefined || view.venueContract !== undefined) {
    return [null, null];
  }
  const pct = (fee: bigint | undefined): string | null => (fee === undefined ? null : formatUnits(fee, 4));
  const lender = call.source === 0n ? "the Balancer vault" : sentence`the Uniswap ${pct(call.loanFee)}% pool`;
  const expires = call.deadline === undefined ? null : expiry(call.deadline, nowMs);
  return [
    sentence`Flash arbitrage on your own receiver: borrow ${tokenAmount(call.amount, view.token)} from ${lender}, buy on the ${pct(call.buyFee)}% pool, sell on the ${pct(call.sellFee)}% pool, and receive at least ${tokenAmount(call.minProfit, view.token)} profit in your own account`,
    sentence`Expires ${expires}.`,
  ];
}

// shortcut: Lighter sizes and prices show in Lighter's integer units, because the page
// has no market table; the app's dialog showed the decimal values before this page.
function describeLighter(call: CallFields, view: CallView): [string | null, string | null] {
  const venue = venueOf(call, view);
  const n = (v: bigint | undefined): string | null => (v === undefined ? null : v.toString());
  const units = "Sizes and prices are in Lighter's integer units for the market. The app showed them as decimals before it opened this page.";
  switch (call.kind) {
    case "lighter_create_order": {
      const side = call.side === 1n ? "Sell" : "Buy";
      const type = call.orderType === 1n ? "market" : "limit";
      return [
        sentence`${side} ${n(call.base)} size units on market ${n(call.market)} at price ${n(call.price)} (${type} order, ${venue}, your account ${n(call.account)})`,
        units,
      ];
    }
    case "lighter_cancel_all_orders":
      return [sentence`Cancel every open order of your account ${n(call.account)} (${venue})`, ""];
    default:
      return [
        sentence`Withdraw ${n(call.base)} units of asset ${n(call.asset)} from your account ${n(call.account)} (${venue}) to your own address`,
        units,
      ];
  }
}

// Decodes one call by the role of its target, verifies exact parity with Go's reviewed
// view, requires that the proceeds stay with the sender, and builds the text shown to
// the user. from is a lowercase address. nowMs is the page clock, used only to say how
// far away a swap deadline is.
export function checkCall(call: SessionTypedCall, from: string, tables: Tables, nowMs: number): CheckedCall {
  if (call === null || typeof call !== "object" || call.view === null || typeof call.view !== "object") {
    return { ok: false, errorCode: "invalid_session_payload" };
  }
  const decoded = decodeCall(call.to, call.valueHex, call.dataHex, from, tables);
  if (decoded === null) {
    return { ok: false, errorCode: "calldata_not_canonical" };
  }
  const reviewed = viewFields(call.view);
  if (reviewed === null || !sameFields(decoded, reviewed)) {
    return { ok: false, errorCode: "payload_view_mismatch" };
  }
  if (!ownsProceeds(decoded, from)) {
    return { ok: false, errorCode: "proceeds_not_sender" };
  }
  const [summary, detail] = describe(decoded, call.view, nowMs);
  const entries = tokenEntries(decoded, call.view);
  if (summary === null || detail === null || entries === null) {
    return { ok: false, errorCode: "invalid_call_view" };
  }
  return { ok: true, fields: decoded, want: tokenWant(decoded, call.view, tables), summary, detail, tokenEntries: entries };
}

// The step of a sign_call session: undefined for a call that stands alone, null for a
// step that is not 1 to count of MIN_BATCH_CALLS to MAX_BATCH_CALLS calls.
function stepOf(raw: unknown): CallStep | null | undefined {
  if (raw === undefined) {
    return undefined;
  }
  if (raw === null || typeof raw !== "object") {
    return null;
  }
  const { index, count } = raw as Record<string, unknown>;
  if (
    typeof index !== "number" ||
    typeof count !== "number" ||
    !Number.isInteger(index) ||
    !Number.isInteger(count) ||
    count < MIN_BATCH_CALLS ||
    count > MAX_BATCH_CALLS ||
    index < 1 ||
    index > count
  ) {
    return null;
  }
  return { index, count };
}

// The page's sender: a lowercase non-zero address, or null.
export function senderOf(raw: unknown): string | null {
  return addressOf(raw);
}

// Checks a sign_call session before any wallet RPC: the tables, the pinned roles of
// chainId, the gas hint, the call, and the token table against the tokens the page shows.
export function prepareSignCall(req: SessionSignCall, nowMs: number, chainId: number): PreparedCall {
  const from = req === null || typeof req !== "object" ? null : addressOf(req.from);
  if (from === null || !Number.isFinite(nowMs)) {
    return { ok: false, errorCode: "invalid_session_payload" };
  }
  const tables = parseTables(req.roles, req.tokens);
  if (tables === null) {
    return { ok: false, errorCode: "invalid_session_payload" };
  }
  if (!rolesPinned(tables.roles, chainId)) {
    return { ok: false, errorCode: "role_not_pinned" };
  }
  const gas = quantityOf(req.gasHex);
  if (gas === null || gas < MIN_GAS || gas > MAX_GAS) {
    return { ok: false, errorCode: "invalid_gas_hint" };
  }
  const step = stepOf(req.step);
  if (step === null) {
    return { ok: false, errorCode: "invalid_session_payload" };
  }
  const checked = checkCall(req, from, tables, nowMs);
  if (!checked.ok) {
    return checked;
  }
  if (!tokenTableAgrees(checked.want, tables)) {
    return { ok: false, errorCode: "token_decimals_mismatch" };
  }
  const prepared = { ok: true as const, summary: checked.summary, detail: checked.detail, tokens: tokenLine(checked.tokenEntries), target: req.to };
  if (step === undefined) {
    return prepared;
  }
  return { ...prepared, summary: `Step ${String(step.index)} of ${String(step.count)}: ${checked.summary}`, step };
}
