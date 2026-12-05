// The page's own decoders and approval rule for the V3 liquidity calls (Proposal DA-113).
import { test } from "node:test";
import assert from "node:assert/strict";
import { prepareSendCalls, type SessionSendCalls } from "../src/pairs";
import {
  prepareSignCall,
  type CallView,
  type SessionTypedCall,
} from "../src/defi";

const SEPOLIA = 11155111;
const FROM = "0x00000000000000000000000000000000000000a1";
const MANAGER = "0x1238536071E1c677A632429e3655c799b22cDA52";
const USDC = "0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238";
const WETH = "0xfFf9976782d46CC05630D1f6eBAb18b2324d6B14";
const DEADLINE = 1_900_000_000n;
const NOW_MS = 1_899_999_700_000;

const word = (v: bigint): string =>
  (v < 0n ? (1n << 256n) + v : v).toString(16).padStart(64, "0");
const addr = (a: string): string => word(BigInt(a));
const venue = { venue: "Uniswap v3 positions", venueContract: MANAGER };
const usdcView = { address: USDC, symbol: "USDC", decimals: 6 };
const wethView = { address: WETH, symbol: "WETH", decimals: 18 };

function approve(token: string, amount: bigint): SessionTypedCall {
  const view: CallView = {
    kind: "erc20_approve",
    target: token,
    token: token === USDC ? usdcView : wethView,
    spender: MANAGER,
    amount: amount.toString(),
  };
  if (amount > 0n) Object.assign(view, venue);
  return {
    to: token,
    valueHex: "0x0",
    dataHex: "0x095ea7b3" + addr(MANAGER) + word(amount),
    view,
  };
}

function mint(recipient: string): SessionTypedCall {
  const data =
    "0x88316456" +
    [
      addr(USDC),
      addr(WETH),
      word(500n),
      word(-200_000n),
      word(-190_000n),
      word(10n),
      word(20n),
      word(9n),
      word(19n),
      addr(recipient),
      word(DEADLINE),
    ].join("");
  return {
    to: MANAGER,
    valueHex: "0x0",
    dataHex: data,
    view: {
      kind: "v3_mint",
      target: MANAGER,
      ...venue,
      tokenIn: usdcView,
      tokenOut: wethView,
      recipient,
      fee: 500,
      deadline: DEADLINE.toString(),
      position: {
        amount0: "10",
        amount1: "20",
        min0: "9",
        min1: "19",
        lower: "-200000",
        upper: "-190000",
      },
    },
  };
}

function batch(calls: SessionTypedCall[]): SessionSendCalls {
  return {
    from: FROM,
    calls,
    roles: { [MANAGER]: "uniswap_v3_positions" },
    tokens: { [USDC]: 6, [WETH]: 18 },
  };
}

test("two approvals, the mint and the nested revokes pass", () => {
  const got = prepareSendCalls(
    batch([
      approve(USDC, 10n),
      approve(WETH, 20n),
      mint(FROM),
      approve(WETH, 0n),
      approve(USDC, 0n),
    ]),
    NOW_MS,
    SEPOLIA,
  );
  assert.equal(got.ok, true, JSON.stringify(got));
});

test("revokes out of order, a missing revoke and a larger approval are refused", () => {
  for (const calls of [
    [
      approve(USDC, 10n),
      approve(WETH, 20n),
      mint(FROM),
      approve(USDC, 0n),
      approve(WETH, 0n),
    ],
    [approve(USDC, 10n), approve(WETH, 20n), mint(FROM), approve(WETH, 0n)],
    [
      approve(USDC, 11n),
      approve(WETH, 20n),
      mint(FROM),
      approve(WETH, 0n),
      approve(USDC, 0n),
    ],
  ]) {
    assert.deepEqual(prepareSendCalls(batch(calls), NOW_MS, SEPOLIA), {
      ok: false,
      errorCode: "approval_not_paired",
    });
  }
});

test("a mint to another account is refused", () => {
  const other = "0x00000000000000000000000000000000000000b2";
  const got = prepareSendCalls(
    batch([
      approve(USDC, 10n),
      approve(WETH, 20n),
      mint(other),
      approve(WETH, 0n),
      approve(USDC, 0n),
    ]),
    NOW_MS,
    SEPOLIA,
  );
  assert.deepEqual(got, { ok: false, errorCode: "proceeds_not_sender" });
});

test("a decrease must collect the same position", () => {
  const collect = (id: bigint): string =>
    "fc6f7865" +
    word(id) +
    addr(FROM) +
    word((1n << 128n) - 1n) +
    word((1n << 128n) - 1n);
  const decrease =
    "0c49ccbe" + word(7n) + word(99n) + word(1n) + word(0n) + word(DEADLINE);
  const multicall = (id: bigint): string =>
    "0xac9650d8" +
    word(32n) +
    word(2n) +
    word(64n) +
    word(288n) +
    word(164n) +
    decrease +
    "0".repeat(56) +
    word(132n) +
    collect(id) +
    "0".repeat(56);
  const call = (id: bigint) => ({
    from: FROM,
    gasHex: "0x30000",
    roles: { [MANAGER]: "uniswap_v3_positions" },
    tokens: {},
    to: MANAGER,
    valueHex: "0x0",
    dataHex: multicall(id),
    view: {
      kind: "v3_decrease_collect",
      target: MANAGER,
      ...venue,
      recipient: FROM,
      deadline: DEADLINE.toString(),
      position: { tokenId: "7", liquidity: "99", min0: "1" },
    },
  });
  assert.equal(prepareSignCall(call(7n), NOW_MS, SEPOLIA).ok, true);
  assert.deepEqual(prepareSignCall(call(8n), NOW_MS, SEPOLIA), {
    ok: false,
    errorCode: "calldata_not_canonical",
  });
});
