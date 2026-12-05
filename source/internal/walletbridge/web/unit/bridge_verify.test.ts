// Independent TypeScript walletbridge verification tests (VHA-013, VHA-014, VHA-040).
import { test } from "node:test";
import assert from "node:assert/strict";
import { verifyCallAgainstSummary, verifyBatchPairing, describeTransferSummary, parseCallsStatus, type SessionCall } from "../src/bridge";
import { verifyMorpho, verifyMorphoBatch } from "../src/morpho";

const SEPOLIA = 11155111;
const FROM = "0x90F79bf6EB2c4f870365E785982E1f101E93b906";
const OTHER = "0x1111111111111111111111111111111111111111";
const V2_ROUTER = "0xeE567Fe1712Faf6149d80dA1E6934E354124CfE3";
const V3_ROUTER = "0x3bFA4769FB09eefC5a80d6E87c3B9C650f7Ae48E";
const NFPM = "0x1238536071E1c677A632429e3655c799b22cDA52";
const USDC = "0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238";
const WETH = "0xfFf9976782d46CC05630D1f6eBAb18b2324d6B14";
const STETH = "0x3e3FE7dBc6B4C189E7128855dD526361c49b40Af";
const WSTETH = "0xB82381A3fBD3FaFA77b3a7bE693342618240067b";
const CCTP = "0x8FE6B999Dc680CcFDD5Bf7EB0974218be2542DAA";
const MORPHO_BLUE = "0xd011EE229E7459ba1ddd22631eF7bF528d424A14";
const MORPHO_VAULT = "0x74E591d403Ac4D47d8F3fAe9bf77B271AA807FCA";
const MAX_U256 = (1n << 256n) - 1n;
const U128_BOUND = 1n << 128n;

const wUint = (v: bigint): string => v.toString(16).padStart(64, "0");
const wAddr = (a: string): string => a.toLowerCase().slice(2).padStart(64, "0");
const approveData = (spender: string, amount: bigint): string =>
  "0x095ea7b3" + wAddr(spender) + wUint(amount);

function v2SwapCalldata(minOut: bigint, recipient: string, deadline: bigint, token0: string, token1: string): string {
  return (
    "0x7ff36ab5" +
    wUint(minOut) +
    wUint(128n) +
    wAddr(recipient) +
    wUint(deadline) +
    wUint(2n) +
    wAddr(token0) +
    wAddr(token1)
  );
}

function v2SellCalldata(
  amountIn: bigint,
  minOut: bigint,
  recipient: string,
  deadline: bigint,
  token0: string,
  token1: string,
): string {
  return (
    "0x18cbafe5" +
    wUint(amountIn) +
    wUint(minOut) +
    wUint(160n) +
    wAddr(recipient) +
    wUint(deadline) +
    wUint(2n) +
    wAddr(token0) +
    wAddr(token1)
  );
}

test("VHA-013: V2 swap decodes full calldata and rejects tampered recipient, minOut, path, router, trailing bytes", () => {
  const good: SessionCall = {
    to: V2_ROUTER,
    valueHex: "0xde0b6b3a7640000",
    dataHex: v2SwapCalldata(1000n, FROM, 1_900_000_000n, WETH, USDC),
    summary: {
      kind: "swap",
      asset: "ETH",
      recipient: V2_ROUTER,
      amount: "1000000000000000000",
      token: USDC,
      decimals: 18,
    },
  };
  assert.equal(verifyCallAgainstSummary(FROM, good, SEPOLIA), true);
  assert.equal(
    verifyCallAgainstSummary(FROM, { ...good, dataHex: v2SwapCalldata(0n, FROM, 1_900_000_000n, WETH, USDC) }, SEPOLIA),
    false,
    "minOut=0 must fail",
  );
  assert.equal(
    verifyCallAgainstSummary(FROM, { ...good, dataHex: v2SwapCalldata(1000n, OTHER, 1_900_000_000n, WETH, USDC) }, SEPOLIA),
    false,
    "attacker recipient must fail",
  );
  assert.equal(
    verifyCallAgainstSummary(FROM, { ...good, dataHex: v2SwapCalldata(1000n, FROM, 1_900_000_000n, WETH, OTHER) }, SEPOLIA),
    false,
    "wrong path[1] must fail",
  );
  assert.equal(
    verifyCallAgainstSummary(FROM, { ...good, dataHex: good.dataHex + "00" }, SEPOLIA),
    false,
    "trailing bytes must fail",
  );
  assert.equal(
    verifyCallAgainstSummary(
      FROM,
      { ...good, to: OTHER, summary: { ...good.summary, recipient: OTHER } },
      SEPOLIA,
    ),
    false,
    "unpinned router must fail",
  );
});

test("VHA-013: V2 sell decodes full calldata and rejects tampered recipient, minOut, path, trailing bytes", () => {
  const amt = 5_000_000n;
  const good: SessionCall = {
    to: V2_ROUTER,
    valueHex: "0x0",
    dataHex: v2SellCalldata(amt, 1000n, FROM, 1_900_000_000n, USDC, WETH),
    summary: {
      kind: "sell",
      asset: "USDC",
      recipient: V2_ROUTER,
      amount: amt.toString(),
      token: USDC,
      decimals: 6,
    },
  };
  assert.equal(verifyCallAgainstSummary(FROM, good, SEPOLIA), true);
  assert.equal(
    verifyCallAgainstSummary(FROM, { ...good, dataHex: v2SellCalldata(amt, 0n, FROM, 1_900_000_000n, USDC, WETH) }, SEPOLIA),
    false,
  );
  assert.equal(
    verifyCallAgainstSummary(FROM, { ...good, dataHex: v2SellCalldata(amt, 1000n, OTHER, 1_900_000_000n, USDC, WETH) }, SEPOLIA),
    false,
  );
  assert.equal(
    verifyCallAgainstSummary(FROM, { ...good, dataHex: v2SellCalldata(amt, 1000n, FROM, 1_900_000_000n, USDC, OTHER) }, SEPOLIA),
    false,
  );
  assert.equal(
    verifyCallAgainstSummary(FROM, { ...good, dataHex: good.dataHex + "00" }, SEPOLIA),
    false,
  );
});

test("VHA-014: Morpho summary amount, asset, and decimals are bound to decoded calldata", () => {
  const amt = 5_000_000n;
  const depData = "0x6e553f65" + wUint(amt) + wAddr(FROM);
  const dep: SessionCall = {
    to: MORPHO_VAULT,
    valueHex: "0x0",
    dataHex: depData,
    summary: {
      kind: "morpho_vault_deposit",
      asset: "USDC",
      decimals: 6,
      amount: amt.toString(),
      recipient: FROM,
      lpData: depData,
    },
  };
  assert.equal(verifyMorpho(dep, FROM.toLowerCase(), SEPOLIA), true);
  assert.equal(
    verifyMorpho({ ...dep, summary: { ...dep.summary, amount: "1000000" } }, FROM.toLowerCase(), SEPOLIA),
    false,
    "mismatched amount must fail",
  );
  assert.equal(
    verifyMorpho({ ...dep, summary: { ...dep.summary, asset: "WETH" } }, FROM.toLowerCase(), SEPOLIA),
    false,
    "mismatched asset must fail",
  );
  assert.equal(
    verifyMorpho({ ...dep, summary: { ...dep.summary, decimals: 18 } }, FROM.toLowerCase(), SEPOLIA),
    false,
    "mismatched decimals must fail",
  );

  // Own-vault deposit batch must match the approved token's asset/decimals.
  const ownVault = "0x1111111111111111111111111111111111111111";
  const appData = approveData(ownVault, amt);
  const appCall: SessionCall = {
    to: USDC,
    valueHex: "0x0",
    dataHex: appData,
    summary: {
      kind: "morpho_approve_vault",
      asset: "USDC",
      decimals: 6,
      amount: amt.toString(),
      lpData: appData,
    },
  };
  const myDepGood: SessionCall = {
    to: ownVault,
    valueHex: "0x0",
    dataHex: depData,
    summary: {
      kind: "morpho_myvault_deposit",
      asset: "USDC",
      decimals: 6,
      amount: amt.toString(),
      recipient: FROM,
      lpData: depData,
    },
  };
  const myDepBadAsset: SessionCall = {
    ...myDepGood,
    summary: { ...myDepGood.summary, asset: "WETH", decimals: 18 },
  };
  assert.equal(verifyMorphoBatch([appCall, myDepGood]), true);
  assert.equal(verifyMorphoBatch([appCall, myDepBadAsset]), false);
});

test("VHA-014: LP collect/burn/increase/decrease bind summary.amount to decoded tokenId", () => {
  const tokenId = 42n;
  const maxU128 = (1n << 128n) - 1n;
  const collectData = "0xfc6f7865" + wUint(tokenId) + wAddr(FROM) + wUint(maxU128) + wUint(maxU128);
  const collectCall: SessionCall = {
    to: NFPM,
    valueHex: "0x0",
    dataHex: collectData,
    summary: {
      kind: "lp_collect",
      asset: "LP",
      decimals: 0,
      amount: tokenId.toString(),
      recipient: FROM,
      lpData: collectData,
    },
  };
  assert.equal(verifyCallAgainstSummary(FROM, collectCall, SEPOLIA), true);
  assert.equal(
    verifyCallAgainstSummary(FROM, { ...collectCall, summary: { ...collectCall.summary, amount: "99" } }, SEPOLIA),
    false,
  );

  const burnData = "0x42966c68" + wUint(tokenId);
  const burnCall: SessionCall = {
    to: NFPM,
    valueHex: "0x0",
    dataHex: burnData,
    summary: {
      kind: "lp_burn",
      asset: "LP",
      decimals: 0,
      amount: tokenId.toString(),
      recipient: FROM,
      lpData: burnData,
    },
  };
  assert.equal(verifyCallAgainstSummary(FROM, burnCall, SEPOLIA), true);
  assert.equal(
    verifyCallAgainstSummary(FROM, { ...burnCall, summary: { ...burnCall.summary, amount: "7" } }, SEPOLIA),
    false,
  );
});

test("VHA-014: send_batch pairing enforces stake, CCTP, trade, and LP batch rules", () => {
  const amt = 1_000_000n;
  const stakeApprove: SessionCall = {
    to: STETH,
    valueHex: "0x0",
    dataHex: approveData(WSTETH, amt),
    summary: { kind: "stake_approve", asset: "stETH", decimals: 18, amount: amt.toString(), token: STETH, spender: WSTETH, recipient: FROM },
  };
  const stakeWrap: SessionCall = {
    to: WSTETH,
    valueHex: "0x0",
    dataHex: "0xea598cb0" + wUint(amt),
    summary: { kind: "stake_wrap", asset: "stETH", decimals: 18, amount: amt.toString(), token: STETH, spender: WSTETH, recipient: FROM },
  };
  assert.equal(verifyBatchPairing([stakeApprove, stakeWrap], SEPOLIA), true);
  assert.equal(verifyBatchPairing([stakeWrap, stakeApprove], SEPOLIA), false);
  assert.equal(verifyBatchPairing([stakeApprove, { ...stakeWrap, summary: { ...stakeWrap.summary, amount: "2" } }], SEPOLIA), false);

  const cctpApprove: SessionCall = {
    to: USDC,
    valueHex: "0x0",
    dataHex: approveData(CCTP, amt),
    summary: { kind: "cctp_approve", asset: "USDC", decimals: 6, amount: amt.toString(), token: USDC, spender: CCTP, recipient: FROM },
  };
  const cctpBurn: SessionCall = {
    to: CCTP,
    valueHex: "0x0",
    dataHex: "0x779b432d",
    summary: { kind: "cctp_burn", asset: "USDC", decimals: 6, amount: amt.toString(), recipient: FROM },
  };
  assert.equal(verifyBatchPairing([cctpApprove, cctpBurn], SEPOLIA), true);
  assert.equal(verifyBatchPairing([cctpBurn, cctpApprove], SEPOLIA), false);
  assert.equal(verifyBatchPairing([cctpApprove, { ...cctpBurn, summary: { ...cctpBurn.summary, amount: "5" } }], SEPOLIA), false);

  const tradeApprove: SessionCall = {
    to: USDC,
    valueHex: "0x0",
    dataHex: approveData(V3_ROUTER, amt),
    summary: { kind: "approve", asset: "USDC", decimals: 6, amount: amt.toString(), token: USDC, spender: V3_ROUTER },
  };
  const tradeCall: SessionCall = {
    to: V3_ROUTER,
    valueHex: "0x0",
    dataHex: "0x5ae401dc",
    summary: { kind: "trade", asset: "USDC", decimals: 6, amount: amt.toString(), token: USDC, spender: V3_ROUTER, recipient: FROM, assetOut: "ETH", tokenOut: WETH, minOut: "1", decimalsOut: 18 },
  };
  assert.equal(verifyBatchPairing([tradeApprove, tradeCall], SEPOLIA), true);
  assert.equal(verifyBatchPairing([tradeCall, tradeApprove], SEPOLIA), false);
  assert.equal(verifyBatchPairing([tradeApprove, { ...tradeCall, summary: { ...tradeCall.summary, amount: "9" } }], SEPOLIA), false);

  const deadline = BigInt(Math.floor(Date.now() / 1000) + 300);
  const incData =
    "0x219f5d17" +
    wUint(7n) +
    wUint(100n) +
    wUint(200n) +
    wUint(90n) +
    wUint(180n) +
    wUint(deadline);
  const lpAppUSDC: SessionCall = {
    to: USDC,
    valueHex: "0x0",
    dataHex: approveData(NFPM, 100n),
    summary: { kind: "lp_approve", asset: "USDC", decimals: 6, amount: "100", lpData: approveData(NFPM, 100n) },
  };
  const lpInc: SessionCall = {
    to: NFPM,
    valueHex: "0x0",
    dataHex: incData,
    summary: { kind: "lp_increase", asset: "LP", decimals: 0, amount: "7", recipient: FROM, lpData: incData },
  };
  assert.equal(verifyBatchPairing([lpAppUSDC, lpInc], SEPOLIA), true);
  assert.equal(verifyBatchPairing([lpInc, lpAppUSDC], SEPOLIA), false);
  const lpAppTooMuch: SessionCall = {
    ...lpAppUSDC,
    dataHex: approveData(NFPM, 101n),
    summary: { ...lpAppUSDC.summary, amount: "101", lpData: approveData(NFPM, 101n) },
  };
  assert.equal(verifyBatchPairing([lpAppTooMuch, lpInc], SEPOLIA), false);
  assert.equal(verifyBatchPairing([lpAppUSDC, lpAppUSDC, lpInc], SEPOLIA), false);
});

test("VHA-040: unlimited (>= 2^128) approvals and zero-amount cctp_approve are refused", () => {
  for (const badAmt of [MAX_U256, U128_BOUND]) {
    const tradeApp: SessionCall = {
      to: USDC,
      valueHex: "0x0",
      dataHex: approveData(V3_ROUTER, badAmt),
      summary: { kind: "approve", asset: "USDC", decimals: 6, amount: badAmt.toString(), token: USDC, spender: V3_ROUTER },
    };
    assert.equal(verifyCallAgainstSummary(FROM, tradeApp, SEPOLIA), false, "trade approve >= 2^128");

    const lpData = approveData(NFPM, badAmt);
    const lpApp: SessionCall = {
      to: USDC,
      valueHex: "0x0",
      dataHex: lpData,
      summary: { kind: "lp_approve", asset: "USDC", decimals: 6, amount: badAmt.toString(), lpData },
    };
    assert.equal(verifyCallAgainstSummary(FROM, lpApp, SEPOLIA), false, "lp_approve >= 2^128");

    const stakeApp: SessionCall = {
      to: STETH,
      valueHex: "0x0",
      dataHex: approveData(WSTETH, badAmt),
      summary: { kind: "stake_approve", asset: "stETH", decimals: 18, amount: badAmt.toString(), token: STETH, spender: WSTETH, recipient: FROM },
    };
    assert.equal(verifyCallAgainstSummary(FROM, stakeApp, SEPOLIA), false, "stake_approve >= 2^128");

    const cctpApp: SessionCall = {
      to: USDC,
      valueHex: "0x0",
      dataHex: approveData(CCTP, badAmt),
      summary: { kind: "cctp_approve", asset: "USDC", decimals: 6, amount: badAmt.toString(), token: USDC, spender: CCTP, recipient: FROM },
    };
    assert.equal(verifyCallAgainstSummary(FROM, cctpApp, SEPOLIA), false, "cctp_approve >= 2^128");

    const v2App: SessionCall = {
      to: USDC,
      valueHex: "0x0",
      dataHex: approveData(V2_ROUTER, badAmt),
      summary: { kind: "approve", asset: "USDC", decimals: 6, amount: badAmt.toString(), token: USDC, recipient: V2_ROUTER },
    };
    assert.equal(verifyCallAgainstSummary(FROM, v2App, SEPOLIA), false, "v2 approve >= 2^128");

    const AAVE_POOL = "0x6Ae43d3271ff6888e7Fc43Fd7321a503ff738951";
    const AAVE_USDC = "0x94a9D9AC8a22534E3FaCa9F4e7F2E2cf85d5E4C8";
    const lendApp: SessionCall = {
      to: AAVE_USDC,
      valueHex: "0x0",
      dataHex: approveData(AAVE_POOL, badAmt),
      summary: { kind: "lend_approve", asset: "USDC", decimals: 6, amount: badAmt.toString(), token: AAVE_USDC, spender: AAVE_POOL, recipient: FROM },
    };
    assert.equal(verifyCallAgainstSummary(FROM, lendApp, SEPOLIA), false, "lend_approve >= 2^128");
  }

  // Exact upper boundary (2^128 - 1) is accepted; mismatched LP token summary is rejected.
  const maxAllowed = U128_BOUND - 1n;
  const okLPData = approveData(NFPM, maxAllowed);
  assert.equal(
    verifyCallAgainstSummary(
      FROM,
      {
        to: USDC,
        valueHex: "0x0",
        dataHex: okLPData,
        summary: { kind: "lp_approve", asset: "USDC", decimals: 6, amount: maxAllowed.toString(), lpData: okLPData },
      },
      SEPOLIA,
    ),
    true,
    "lp_approve at 2^128 - 1 must pass",
  );
  assert.equal(
    verifyCallAgainstSummary(
      FROM,
      {
        to: USDC,
        valueHex: "0x0",
        dataHex: okLPData,
        summary: { kind: "lp_approve", asset: "WETH", decimals: 18, amount: maxAllowed.toString(), lpData: okLPData },
      },
      SEPOLIA,
    ),
    false,
    "lp_approve with mismatched asset/decimals must fail",
  );

  const zeroCCTP: SessionCall = {
    to: USDC,
    valueHex: "0x0",
    dataHex: approveData(CCTP, 0n),
    summary: { kind: "cctp_approve", asset: "USDC", decimals: 6, amount: "0", token: USDC, spender: CCTP, recipient: FROM },
  };
  assert.equal(verifyCallAgainstSummary(FROM, zeroCCTP, SEPOLIA), false, "zero cctp_approve must fail");
  void MORPHO_BLUE;
});

test("H-SURV-10: plain ETH and ERC-20 transfer summaries display verified amount", () => {
  const ethCall: SessionCall = {
    to: OTHER,
    valueHex: "0xde0b6b3a7640000", // 1 ETH
    dataHex: "0x",
    summary: { kind: "eth", asset: "ETH", decimals: 18, amount: "1000000000000000000", recipient: OTHER },
  };
  assert.equal(
    describeTransferSummary(FROM, ethCall, "Sepolia", SEPOLIA),
    `Requested action: Sign 1 ETH transfer to ${OTHER} on Sepolia`,
  );

  const usdcAmount = 25_500_000n; // 25.5 USDC
  const erc20Call: SessionCall = {
    to: USDC,
    valueHex: "0x0",
    dataHex: "0xa9059cbb" + wAddr(OTHER) + wUint(usdcAmount),
    summary: { kind: "erc20", asset: "USDC", decimals: 6, amount: usdcAmount.toString(), token: USDC, recipient: OTHER },
  };
  assert.equal(
    describeTransferSummary(FROM, erc20Call, "Sepolia", SEPOLIA),
    `Requested action: Sign 25.5 USDC transfer to ${OTHER} on Sepolia`,
  );

  // Tampered summary amount must be rejected instead of rendered.
  const tampered: SessionCall = {
    ...erc20Call,
    summary: { ...erc20Call.summary, amount: "1000000" },
  };
  assert.equal(describeTransferSummary(FROM, tampered, "Sepolia", SEPOLIA), null);

  // Out-of-range or non-integer decimals must fail both verification and display.
  for (const badDecimals of [-1, 37, 1.5, Number.NaN]) {
    const badErc20: SessionCall = {
      ...erc20Call,
      summary: { ...erc20Call.summary, decimals: badDecimals },
    };
    assert.equal(verifyCallAgainstSummary(FROM, badErc20, SEPOLIA), false);
    assert.equal(describeTransferSummary(FROM, badErc20, "Sepolia", SEPOLIA), null);

    const badApprove: SessionCall = {
      to: USDC,
      valueHex: "0x0",
      dataHex: approveData(V2_ROUTER, usdcAmount),
      summary: { kind: "approve", asset: "USDC", decimals: badDecimals, amount: usdcAmount.toString(), token: USDC, recipient: V2_ROUTER },
    };
    assert.equal(verifyCallAgainstSummary(FROM, badApprove, SEPOLIA), false);
  }
});

// An account upgrade call goes to the signer's own account with no value and no data, and an
// upgrade batch holds upgrade calls only.
test("upgrade calls move nothing and never ride with a payment", () => {
  const upgrade: SessionCall = { to: FROM, valueHex: "0x0", dataHex: "0x", summary: { kind: "upgrade", asset: "ETH", recipient: FROM, amount: "0", decimals: 18 } };
  assert.equal(verifyCallAgainstSummary(FROM, upgrade, SEPOLIA), true);
  assert.equal(verifyBatchPairing([upgrade, upgrade], SEPOLIA), true);
  assert.equal(verifyCallAgainstSummary(FROM, { ...upgrade, valueHex: "0x1" }, SEPOLIA), false);
  assert.equal(verifyCallAgainstSummary(FROM, { ...upgrade, dataHex: "0xdeadbeef" }, SEPOLIA), false);
  assert.equal(verifyCallAgainstSummary(FROM, { ...upgrade, to: OTHER }, SEPOLIA), false);
  assert.equal(verifyCallAgainstSummary(FROM, { ...upgrade, summary: { ...upgrade.summary, amount: "1" } }, SEPOLIA), false);
  const payment: SessionCall = { to: OTHER, valueHex: "0x1", dataHex: "0x", summary: { kind: "eth", asset: "ETH", recipient: OTHER, amount: "1", decimals: 18 } };
  assert.equal(verifyBatchPairing([upgrade, payment], SEPOLIA), false);
});

test("a failed batch carries a hash only when a receipt shows it reached the chain", () => {
  const hash = "0x" + "ab".repeat(32);
  assert.deepEqual(parseCallsStatus({ status: 500, receipts: [] }), { state: "failed", errorCode: "batch_status_500", txHash: undefined });
  assert.equal(parseCallsStatus({ status: 500, receipts: [{ transactionHash: hash }] }).txHash, hash);
  assert.equal(parseCallsStatus({ status: 400 }).txHash, undefined);
});
