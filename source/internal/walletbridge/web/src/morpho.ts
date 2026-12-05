// Morpho (DA-100): the page's own decode of every Morpho call and batch, independent of
// Go. It has its own small helpers so that it shares no code with the Go decoder or with
// the rest of the page, and the decoder parity test imports it directly.

export interface MorphoSummary {
  kind: string;
  asset?: string;
  decimals?: number;
  amount: string;
  recipient?: string;
  lpData?: string;
}

export interface MorphoCall {
  to: string;
  valueHex: string;
  dataHex: string;
  summary: MorphoSummary;
}

type SessionCall = MorphoCall;

const ZERO_ADDRESS = "0x0000000000000000000000000000000000000000";
const MAX_UINT256 = (1n << 256n) - 1n;
const APPROVAL_CAP = 1n << 128n; // matches decode/morpho.go: refuses the uint256 max sentinel

function normalizeAddress(raw: unknown): string | null {
  return typeof raw === "string" && /^0x[0-9a-fA-F]{40}$/.test(raw) ? raw.toLowerCase() : null;
}

function wordUint(hex: string): bigint {
  return /^[0-9a-f]{1,64}$/.test(hex) ? BigInt("0x" + hex) : -1n;
}

function parseHexUint256(raw: unknown): bigint | null {
  if (typeof raw !== "string" || !/^0x(?:0|[1-9a-fA-F][0-9a-fA-F]{0,63})$/.test(raw)) return null;
  const v = BigInt(raw);
  return v <= MAX_UINT256 ? v : null;
}

function parseDecimalUint256(raw: unknown): bigint | null {
  if (typeof raw !== "string" || !/^(?:0|[1-9][0-9]{0,77})$/.test(raw)) return null;
  const v = BigInt(raw);
  return v <= MAX_UINT256 ? v : null;
}

// Morpho (DA-100): the page's own decode of every Morpho call, independent of Go. The
// summary carries the exact calldata; the target, selector, pinned market or vault, and
// every receiver and onBehalf (the signer) are checked here before the wallet sees it.
const MORPHO_BLUE = "0xd011ee229e7459ba1ddd22631ef7bf528d424a14";
const MORPHO_IRM = "0x8c5ddcd3f601c91d1bf51c8ec26066010acaba7c";
const MORPHO_VAULTS = new Set([
  "0x74e591d403ac4d47d8f3fae9bf77b271aa807fca",
  "0xa576d84ae7c0fc499ec5a94bfc7f876976b1d088",
  "0xf0ef1686a0c408ddb5ad0a62a0e88e0864eaf8b3",
  "0xa359e60f9d0d76e727cfd390b03435846be7b8c1", // Vault V2
]);
const MORPHO_TOKENS = new Set([
  "0x1c7d4b196cb0c7b01d743fbc6116a902379c7238",
  "0x94a9d9ac8a22534e3faca9f4e7f2e2cf85d5e4c8",
  "0xfff9976782d46cc05630d1f6ebab18b2324d6b14",
]);
const MORPHO_VAULT_FACTORY = "0x98cbfe4053ad6778e0e3435943ac821f565d0b03";
const MORPHO_ORACLE = "0xc28ba0dddfb304352c9455211e7686820d35b9c4"; // factory-made Chainlink ETH / USD
// Never the target or spender of an own-vault call.
const MORPHO_RESERVED = new Set([
  MORPHO_BLUE, MORPHO_IRM, MORPHO_VAULT_FACTORY, MORPHO_ORACLE,
  "0xb3fe2d5f8af90f194b01db546397058fcebb85d1", "0xa6c843fc53aaf6ef1d173c4710b26419667bf6cd",
  ...MORPHO_TOKENS, ...MORPHO_VAULTS,
]);
const morphoWord = (a: string) => "0".repeat(24) + a.slice(2);
const morphoLLTV = (permille: bigint) => (permille * 1000000000000000n).toString(16).padStart(64, "0");
const morphoMarket = (loan: string, oracle: string, permille: bigint) => morphoWord(loan) +
  morphoWord("0xfff9976782d46cc05630d1f6ebab18b2324d6b14") + morphoWord(oracle) + morphoWord(MORPHO_IRM) + morphoLLTV(permille);
// The allowed markets: the pinned Aave USDC market with its own oracle, and the creation
// space (both loan tokens, the factory Chainlink oracle, every enabled LLTV).
const MORPHO_MARKETS = new Set([
  morphoMarket("0x94a9d9ac8a22534e3faca9f4e7f2e2cf85d5e4c8", "0xff74a867124d6052daa2e91b945ca7560f5288b7", 860n),
  ...["0x1c7d4b196cb0c7b01d743fbc6116a902379c7238", "0x94a9d9ac8a22534e3faca9f4e7f2e2cf85d5e4c8"].flatMap((loan) =>
    [385n, 625n, 770n, 860n, 915n, 945n, 965n, 980n].map((p) => morphoMarket(loan, MORPHO_ORACLE, p))),
]);
// keccak256 of each allowed market's params (the page has no keccak; a Go test checks
// this list against the decoder's computed IDs).
const MORPHO_IDS = new Set([
  "e8928bf4c728fc9d62ce5d6d27d624bb3b1e629f52fd328eeaf9c95edaa5c3c9",
  "8b3c567cc51666b68d4f877be2c48411cccdc015b8269a4cfea4f3dc5e490d26",
  "4ac6d5d76923945f7dd7354ee66364a2ad720a538da5ea87ce71a35867619a8d",
  "e73c28cc082a88c884f1da35d1dbefac24998638af8ce63af50f92af0752ef1e",
  "2bba57f795a08e02efef2be232d23391221ea32ebf5d984f293a667e20be2409",
  "9777bee3e18d8f0907f6a73720f0a2d67cb78b6f9256f148f8e6cde1962ced73",
  "0d8682683b65eeda0c2131b089a62247edc363c56314cd63caf47de9127f5a2d",
  "3336adeb00b1dbb6cb9dd23ce0b52599d5e451c5f75360fbae48102648893a75",
  "6e2e6509cfe0433038a2eb0733812d30b44d563adbcea4f08cf241c47948177e",
  "674cf5731362608a284f16e360e4e21251c041a4201e9f1b2861a7bb6484ae13",
  "53d21b8ddd4b850bfc72a983edc46913f74191e34cc2cdf3e1f25b2eb9df3702",
  "5eb0ffcf73e2f4ad2154c13793cccfe12909d34bb5077759a6280d486517242f",
  "9b6046ce153bf5873b032cec410b3d3e66bdd7caa9ba80a9dba660d96400a118",
  "adaa677149c331abf9d2f4ba3e9fb09f50baa7d5c162b08304c4e06991e2d530",
  "2c84ff90e7c05a7e31fea3010065a63eac12a59f304a747535dd642b8c36418b",
  "95a07bf34b5e6e8b31be61ab059b9206844b0212f1ed77e4ff8b0ed653cdb5c7",
  "387940b567ef6ad3b66bb2023f0a2ab55c227ee406de36677d23477f5741c8b5",
]);
const MORPHO_SEL = {
  approve: "095ea7b3", deposit: "6e553f65", vaultWithdraw: "b460af94", redeem: "ba087652",
  supply: "a99aad89", withdraw: "5c2bea49", supplyCollateral: "238d6579",
  withdrawCollateral: "8720316d", borrow: "50d8cd4b", repay: "20b76e81",
  createMarket: "8c1358a2", liquidate: "d8eabcb8", createMetaMorpho: "b5102025",
  submitCap: "3b24c2bf", acceptCap: "6fda3868", setSupplyQueue: "2acc56f9", reallocate: "7299aa31",
  setFee: "69fe0e2d", setFeeRecipient: "e74b981b", setName: "c47f0027", setSymbol: "b84c8246",
} as const;
const MORPHO_CURATION = new Set(["morpho_vault_cap", "morpho_vault_accept_cap", "morpho_vault_queue",
  "morpho_vault_reallocate", "morpho_vault_fee_recipient", "morpho_vault_fee", "morpho_vault_name", "morpho_vault_symbol"]);

// createMetaMorpho(owner, timelock, asset, name, symbol, salt): the signer owns it, the
// timelock is at most two weeks, the asset is pinned, and both strings are short printable
// ASCII laid out exactly as the ABI encoder does.
function morphoCreateVaultOK(data: string, me: string): boolean {
  if (!data.startsWith(MORPHO_SEL.createMetaMorpho)) return false;
  const body = data.slice(8);
  const w = (off: number) => off * 2 + 64 <= body.length ? wordUint(body.slice(off * 2, off * 2 + 64)) : -1n;
  if (body.length < 6 * 64 || body.slice(0, 64) !== me || w(32) > 1209600n || w(32) < 0n ||
      !body.slice(128, 152).match(/^0+$/) || !MORPHO_TOKENS.has("0x" + body.slice(152, 192))) return false;
  return morphoStringsOK(body, 96, 192, 2);
}

// morphoStringsOK checks count ABI strings laid out back to back from byte end of body
// (hex), with their offsets in order at byte head: each 1 to 48 bytes of printable ASCII
// without quotes or backslashes, zero padded, and nothing after them.
function morphoStringsOK(body: string, head: number, end: number, count: number): boolean {
  const w = (off: number) => off * 2 + 64 <= body.length ? wordUint(body.slice(off * 2, off * 2 + 64)) : -1n;
  for (let i = 0; i < count; i++) {
    if (w(head + i * 32) !== BigInt(end)) return false;
    const len = w(end);
    if (len <= 0n || len > 48n) return false;
    const n = Number(len), padded = Math.ceil(n / 32) * 32;
    if ((end + 32 + padded) * 2 > body.length) return false;
    const bytes = body.slice((end + 32) * 2, (end + 32 + padded) * 2);
    for (let j = 0; j < padded; j++) {
      const c = parseInt(bytes.slice(j * 2, j * 2 + 2), 16);
      if (j < n && (c < 0x20 || c > 0x7e || c === 0x22 || c === 0x5c || c === 0x60)) return false;
      if (j >= n && c !== 0) return false;
    }
    end += 32 + padded;
  }
  return end * 2 === body.length;
}

const MORPHO_PINNED_VAULT_ASSET = "0x1c7d4b196cb0c7b01d743fbc6116a902379c7238";
const MORPHO_TOKEN_INFO: Record<string, { symbol: string; decimals: number }> = {
  "0x1c7d4b196cb0c7b01d743fbc6116a902379c7238": { symbol: "USDC", decimals: 6 },
  "0x94a9d9ac8a22534e3faca9f4e7f2e2cf85d5e4c8": { symbol: "Aave USDC", decimals: 6 },
  "0xfff9976782d46cc05630d1f6ebab18b2324d6b14": { symbol: "WETH", decimals: 18 },
};

function morphoSummaryMatchesCalldata(summary: MorphoSummary, target: string, data: string): boolean {
  const word = (i: number) => (8 + (i + 1) * 64 <= data.length ? data.slice(8 + i * 64, 8 + (i + 1) * 64) : "");
  const wordAddr = (i: number): string | null => {
    const w = word(i);
    return w.length === 64 && w.startsWith("0".repeat(24)) ? "0x" + w.slice(24) : null;
  };
  const wordNum = (i: number): bigint | null => {
    const w = word(i);
    if (w.length !== 64) return null;
    const v = wordUint(w);
    return v >= 0n ? v : null;
  };
  const matchesToken = (tok: string | null): boolean => {
    const meta = tok ? MORPHO_TOKEN_INFO[tok] : undefined;
    return meta !== undefined && summary.asset === meta.symbol && summary.decimals === meta.decimals;
  };
  const matchesAnyToken = (): boolean =>
    Object.values(MORPHO_TOKEN_INFO).some((meta) => summary.asset === meta.symbol && summary.decimals === meta.decimals);

  switch (summary.kind) {
    case "morpho_approve":
    case "morpho_approve_vault": {
      const amt = wordNum(1);
      return amt !== null && matchesToken(target) && amt.toString() === summary.amount;
    }
    case "morpho_vault_deposit":
    case "morpho_vault_withdraw":
    case "morpho_vault_redeem": {
      const amt = wordNum(0);
      return amt !== null && matchesToken(MORPHO_PINNED_VAULT_ASSET) && amt.toString() === summary.amount;
    }
    case "morpho_myvault_deposit":
    case "morpho_myvault_withdraw":
    case "morpho_myvault_redeem": {
      const amt = wordNum(0);
      return amt !== null && matchesAnyToken() && amt.toString() === summary.amount;
    }
    case "morpho_supply":
    case "morpho_borrow": {
      const amt = wordNum(5);
      return amt !== null && matchesToken(wordAddr(0)) && amt.toString() === summary.amount;
    }
    case "morpho_withdraw":
    case "morpho_repay": {
      const assets = wordNum(5);
      const shares = wordNum(6);
      const amt = assets !== null && assets > 0n ? assets : shares;
      return amt !== null && matchesToken(wordAddr(0)) && amt.toString() === summary.amount;
    }
    case "morpho_collateral_supply":
    case "morpho_collateral_withdraw": {
      const amt = wordNum(5);
      return amt !== null && matchesToken(wordAddr(1)) && amt.toString() === summary.amount;
    }
    case "morpho_market_create":
    case "morpho_liquidate":
      return matchesToken(wordAddr(0));
    case "morpho_vault_create":
      return matchesToken(wordAddr(2));
    default:
      return matchesAnyToken();
  }
}

function morphoApprovalSpec(kind: string, dataHex: string): {
  canApprove: boolean;
  token: string | null;
  exact: bigint | null;
  allowReset: boolean;
} {
  const data = dataHex.toLowerCase().slice(2);
  const word = (i: number) => (8 + (i + 1) * 64 <= data.length ? data.slice(8 + i * 64, 8 + (i + 1) * 64) : "");
  const wordAddr = (i: number): string | null => {
    const w = word(i);
    return w.length === 64 && w.startsWith("0".repeat(24)) ? "0x" + w.slice(24) : null;
  };
  const wordNum = (i: number): bigint | null => {
    const w = word(i);
    if (w.length !== 64) return null;
    const v = wordUint(w);
    return v >= 0n ? v : null;
  };
  switch (kind) {
    case "morpho_vault_deposit":
      return { canApprove: true, token: MORPHO_PINNED_VAULT_ASSET, exact: wordNum(0), allowReset: false };
    case "morpho_myvault_deposit":
      return { canApprove: true, token: null, exact: wordNum(0), allowReset: false };
    case "morpho_supply": {
      const token = wordAddr(0);
      return token ? { canApprove: true, token, exact: wordNum(5), allowReset: false } : { canApprove: false, token: null, exact: null, allowReset: false };
    }
    case "morpho_collateral_supply": {
      const token = wordAddr(1);
      return token ? { canApprove: true, token, exact: wordNum(5), allowReset: false } : { canApprove: false, token: null, exact: null, allowReset: false };
    }
    case "morpho_repay": {
      const token = wordAddr(0);
      if (!token) return { canApprove: false, token: null, exact: null, allowReset: false };
      const assets = wordNum(5);
      return { canApprove: true, token, exact: assets !== null && assets > 0n ? assets : null, allowReset: true };
    }
    case "morpho_liquidate": {
      const token = wordAddr(0);
      return token ? { canApprove: true, token, exact: null, allowReset: true } : { canApprove: false, token: null, exact: null, allowReset: false };
    }
    default:
      return { canApprove: false, token: null, exact: null, allowReset: false };
  }
}

// A Morpho batch: only curation calls to one vault; or an optional WETH wrap first, exact
// approvals to the action's own target, exactly one action, and after a repay or a
// liquidation an optional zero approval. An own-vault approval only precedes a deposit
// into that vault. Creating a market or a vault is never batched.
export function verifyMorphoBatch(calls: SessionCall[]): boolean {
  const first = calls[0];
  if (!first) return false;
  const kinds = calls.map((c) => c.summary.kind as string);
  if (kinds.some((k) => k === "morpho_market_create" || k === "morpho_vault_create")) return false;
  const curation = kinds.filter((k) => MORPHO_CURATION.has(k)).length;
  if (curation > 0) {
    const vault = normalizeAddress(first.to);
    return curation === calls.length && calls.length <= 4 && calls.every((c) => normalizeAddress(c.to) === vault);
  }
  const isApproval = (k: string) => k === "morpho_approve" || k === "morpho_approve_vault";
  const actions = kinds.flatMap((k, i) => k.startsWith("morpho_") && !isApproval(k) ? [i] : []);
  const action = actions[0];
  const actionCall = action === undefined ? undefined : calls[action];
  if (actions.length !== 1 || action === undefined || !actionCall) return false;
  const target = normalizeAddress(actionCall.to), kind = actionCall.summary.kind as string;
  const spec = morphoApprovalSpec(kind, actionCall.dataHex);
  let preCount = 0, postCount = 0;
  let preToken = "", postToken = "";
  let preAsset: string | undefined;
  let preDecimals: number | undefined;
  let preAmount = -1n;
  for (let i = 0; i < calls.length; i++) {
    const c = calls[i];
    if (!c) return false;
    const k = c.summary.kind as string;
    if (i === action) continue;
    if (k === "weth_wrap") {
      if (i !== 0) return false;
      continue;
    }
    if (!isApproval(k)) return false;
    if (!spec.canApprove) return false;
    const callToken = normalizeAddress(c.to);
    const data = c.dataHex.toLowerCase().slice(2);
    const spender = "0x" + data.slice(8 + 24, 8 + 64), amount = wordUint(data.slice(72, 136));
    if (!callToken || spender !== target) return false;
    if (spec.token !== null && callToken !== spec.token) return false;
    if (k === "morpho_approve_vault" && (kind !== "morpho_myvault_deposit" || i > action)) return false;
    if (i > action) {
      if (amount !== 0n || !spec.allowReset) return false;
      postCount++;
      postToken = callToken;
    } else {
      if (amount <= 0n) return false;
      preCount++;
      preToken = callToken;
      preAsset = c.summary.asset;
      preDecimals = c.summary.decimals;
      preAmount = amount;
    }
  }
  if (preCount > 1 || postCount > 1) return false;
  if (preCount === 1 && postCount === 1 && preToken !== postToken) return false;
  if (preCount === 1) {
    if (kind === "morpho_myvault_deposit" && (actionCall.summary.asset !== preAsset || actionCall.summary.decimals !== preDecimals)) {
      return false;
    }
    const hasReset = postCount === 1 && spec.allowReset && preToken === postToken;
    if (spec.exact === null) {
      if (!hasReset) return false;
    } else if (!hasReset && preAmount !== spec.exact) {
      return false;
    }
  }
  return true;
}

export function verifyMorpho(call: SessionCall, owner: string, chain?: number): boolean {
  const summary = call.summary;
  const target = normalizeAddress(call.to);
  if (chain !== 11155111 || !target || parseHexUint256(call.valueHex) !== 0n ||
      call.dataHex.toLowerCase() !== summary.lpData || !/^0x[0-9a-f]+$/i.test(call.dataHex)) return false;
  const data = call.dataHex.toLowerCase().slice(2);
  const word = (i: number) => data.slice(8 + i * 64, 8 + (i + 1) * 64);
  const number = (i: number) => wordUint(word(i));
  const shape = (sel: string, words: number) => data.startsWith(sel) && data.length === 8 + words * 64;
  const me = morphoWord(owner);
  const pinned = () => MORPHO_MARKETS.has(data.slice(8, 8 + 5 * 64));
  const oneOf = (a: bigint, b: bigint) => (a > 0n) !== (b > 0n);
  const ownVault = target !== ZERO_ADDRESS && !MORPHO_RESERVED.has(target);
  const emptyBytesAt = (i: number) => number(i) === BigInt((i + 1) * 32) && number(i + 1) === 0n;
  if (summary.kind !== "morpho_approve" && summary.kind !== "morpho_approve_vault" && normalizeAddress(summary.recipient) !== owner) return false;
  let valid = false;
  switch (summary.kind) {
    case "morpho_approve": {
      const amount = parseDecimalUint256(summary.amount);
      const spender = "0x" + word(0).slice(24);
      valid = MORPHO_TOKENS.has(target) && shape(MORPHO_SEL.approve, 2) && word(0).startsWith("0".repeat(24)) &&
        (spender === MORPHO_BLUE || MORPHO_VAULTS.has(spender)) && amount !== null && amount < APPROVAL_CAP && number(1) === amount;
      break;
    }
    case "morpho_vault_deposit":
      valid = MORPHO_VAULTS.has(target) && shape(MORPHO_SEL.deposit, 2) && number(0) > 0n && word(1) === me;
      break;
    case "morpho_vault_withdraw":
      valid = MORPHO_VAULTS.has(target) && shape(MORPHO_SEL.vaultWithdraw, 3) && number(0) > 0n && word(1) === me && word(2) === me;
      break;
    case "morpho_vault_redeem":
      valid = MORPHO_VAULTS.has(target) && shape(MORPHO_SEL.redeem, 3) && number(0) > 0n && word(1) === me && word(2) === me;
      break;
    case "morpho_supply":
      valid = target === MORPHO_BLUE && shape(MORPHO_SEL.supply, 10) && pinned() && number(5) > 0n && number(6) === 0n && word(7) === me && emptyBytesAt(8);
      break;
    case "morpho_withdraw":
      valid = target === MORPHO_BLUE && shape(MORPHO_SEL.withdraw, 9) && pinned() && oneOf(number(5), number(6)) && word(7) === me && word(8) === me;
      break;
    case "morpho_collateral_supply":
      valid = target === MORPHO_BLUE && shape(MORPHO_SEL.supplyCollateral, 9) && pinned() && number(5) > 0n && word(6) === me && emptyBytesAt(7);
      break;
    case "morpho_collateral_withdraw":
      valid = target === MORPHO_BLUE && shape(MORPHO_SEL.withdrawCollateral, 8) && pinned() && number(5) > 0n && word(6) === me && word(7) === me;
      break;
    case "morpho_borrow":
      valid = target === MORPHO_BLUE && shape(MORPHO_SEL.borrow, 9) && pinned() && number(5) > 0n && number(6) === 0n && word(7) === me && word(8) === me;
      break;
    case "morpho_repay":
      valid = target === MORPHO_BLUE && shape(MORPHO_SEL.repay, 10) && pinned() && oneOf(number(5), number(6)) && word(7) === me && emptyBytesAt(8);
      break;
    case "morpho_market_create":
      valid = target === MORPHO_BLUE && shape(MORPHO_SEL.createMarket, 5) && pinned();
      break;
    case "morpho_liquidate":
      valid = target === MORPHO_BLUE && shape(MORPHO_SEL.liquidate, 10) && pinned() && word(5).startsWith("0".repeat(24)) &&
        /[1-9a-f]/.test(word(5)) && oneOf(number(6), number(7)) && emptyBytesAt(8);
      break;
    case "morpho_vault_create":
      valid = target === MORPHO_VAULT_FACTORY && morphoCreateVaultOK(data, me);
      break;
    case "morpho_approve_vault": {
      const amount = parseDecimalUint256(summary.amount);
      const spender = "0x" + word(0).slice(24);
      valid = MORPHO_TOKENS.has(target) && shape(MORPHO_SEL.approve, 2) && word(0).startsWith("0".repeat(24)) &&
        !MORPHO_RESERVED.has(spender) && /[1-9a-f]/.test(word(0)) && amount !== null && amount > 0n && amount < APPROVAL_CAP && number(1) === amount;
      break;
    }
    case "morpho_myvault_deposit":
      valid = ownVault && shape(MORPHO_SEL.deposit, 2) && number(0) > 0n && word(1) === me;
      break;
    case "morpho_myvault_withdraw":
      valid = ownVault && shape(MORPHO_SEL.vaultWithdraw, 3) && number(0) > 0n && word(1) === me && word(2) === me;
      break;
    case "morpho_myvault_redeem":
      valid = ownVault && shape(MORPHO_SEL.redeem, 3) && number(0) > 0n && word(1) === me && word(2) === me;
      break;
    case "morpho_vault_cap":
      valid = ownVault && shape(MORPHO_SEL.submitCap, 6) && pinned() && number(5) < (1n << 184n);
      break;
    case "morpho_vault_accept_cap":
      valid = ownVault && shape(MORPHO_SEL.acceptCap, 5) && pinned();
      break;
    case "morpho_vault_queue": {
      const len = number(1);
      if (!ownVault || number(0) !== 32n || len < 1n || len > 30n || !shape(MORPHO_SEL.setSupplyQueue, 2 + Number(len))) return false;
      for (let i = 0; i < Number(len); i++) if (!MORPHO_IDS.has(word(2 + i))) return false;
      valid = true;
      break;
    }
    case "morpho_vault_reallocate": {
      const len = number(1);
      if (!ownVault || number(0) !== 32n || len < 2n || len > 30n || !shape(MORPHO_SEL.reallocate, 2 + 6 * Number(len))) return false;
      for (let i = 0; i < Number(len); i++) {
        const at = 8 + (2 + 6 * i) * 64;
        if (!MORPHO_MARKETS.has(data.slice(at, at + 5 * 64))) return false;
      }
      valid = true;
      break;
    }
    case "morpho_vault_fee_recipient":
      valid = ownVault && shape(MORPHO_SEL.setFeeRecipient, 1) && word(0) === me;
      break;
    case "morpho_vault_fee":
      valid = ownVault && shape(MORPHO_SEL.setFee, 1) && number(0) <= 500000000000000000n;
      break;
    case "morpho_vault_name":
      valid = ownVault && data.startsWith(MORPHO_SEL.setName) && morphoStringsOK(data.slice(8), 0, 32, 1);
      break;
    case "morpho_vault_symbol":
      valid = ownVault && data.startsWith(MORPHO_SEL.setSymbol) && morphoStringsOK(data.slice(8), 0, 32, 1);
      break;
    default:
      return false;
  }
  return valid && morphoSummaryMatchesCalldata(summary, target, data);
}

