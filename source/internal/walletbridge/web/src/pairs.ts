// The page's own check of a send_calls batch (DA-05: zero viem; nothing shared with the
// Go code). Each call is checked as a sign_call is, and the batch keeps the approval
// rule: a non-zero approval is followed at once by the call that spends exactly that
// amount of that token through that spender, and no approval appears anywhere else. A V3
// mint or increase spends two tokens, so two approvals may come before it. An
// exact-output swap, an Aave repay, and a V3 mint or increase can take less than they
// were approved for, so such a spend ends with a revoke of each approval, the only
// approvals of zero a batch may hold.

import {
  MAX_BATCH_CALLS,
  MIN_BATCH_CALLS,
  checkCall,
  parseTables,
  rolesPinned,
  senderOf,
  tokenLine,
  tokenTableAgrees,
  type CallFields,
  type SessionTypedCall,
} from "./defi";

export interface SessionSendCalls {
  from: string;
  calls: SessionTypedCall[];
  // Each address of the batch that holds a registry role, with that role.
  roles: Record<string, string>;
  // Each token of the batch, with decimals() read at the review head.
  tokens: Record<string, number>;
}

export type PreparedCalls =
  | { ok: true; summary: string; detail: string; tokens: string; target: string }
  | { ok: false; errorCode: string };

// One allowance that a call spends. An increase names its position, not its tokens, so its
// token is undefined and stands for the token of its approval.
interface Spend {
  token?: string;
  amount?: bigint;
  spender?: string;
}

// The allowances that a call spends, in the order of their approvals: one for most spends,
// and one for each non-zero amount of a V3 mint or increase, token0 first (DA-113). A call
// that carries value spends none, and a repay of the whole debt states no amount.
function allowanceSpends(c: CallFields): Spend[] | null {
  switch (c.kind) {
    case "uniswap_v3_exact_in":
    case "uniswap_v2_tokens_for_eth":
      return [{ token: c.tokenIn, amount: c.amountIn, spender: c.target }];
    case "uniswap_v3_exact_out":
      return [{ token: c.tokenIn, amount: c.maxIn, spender: c.target }];
    case "aave_supply":
    case "aave_repay":
    case "wsteth_wrap":
    case "cctp_burn_with_hook":
      return [{ token: c.token, amount: c.amount, spender: c.target }];
    case "v3_mint":
    case "v3_increase": {
      const out: Spend[] = [];
      if (c.amount0 !== undefined) out.push({ token: c.tokenIn, amount: c.amount0, spender: c.target });
      if (c.amount1 !== undefined) out.push({ token: c.tokenOut, amount: c.amount1, spender: c.target });
      return out;
    }
    default:
      return null;
  }
}

// A spend that can take less than the allowance it uses: an exact-output swap takes what
// the output costs up to its maximum, an Aave repay takes the smaller of its amount and
// the debt, and a V3 mint or increase takes what the price and range need.
function spendCanUseLess(c: CallFields): boolean {
  return c.kind === "uniswap_v3_exact_out" || c.kind === "aave_repay" || c.kind === "v3_mint" || c.kind === "v3_increase";
}

function isRevokeOf(c: CallFields | undefined, token: string | undefined, spender: string | undefined): boolean {
  return c !== undefined && c.kind === "erc20_approve" && c.amount === 0n && c.token === token && c.spender === spender;
}

function isApproval(c: CallFields | undefined): boolean {
  return c !== undefined && c.kind === "erc20_approve" && c.amount !== undefined && c.amount !== 0n;
}

// The approval rule over the decoded calls of one batch. A run of approvals is followed
// at once by the call that spends exactly each of them. If that call can use less, the
// revokes follow it nested: approve A, approve B, spend, revoke B, revoke A.
export function approvalPairsHold(calls: CallFields[]): boolean {
  const cleanup = new Set<number>();
  for (let i = 0; i < calls.length; i++) {
    const c = calls[i];
    if (c === undefined || c.kind !== "erc20_approve") {
      continue;
    }
    // An approval of zero stands alone as a single call, except a revoke that a pair
    // whose spend can use less than its approval needs.
    if (!isApproval(c)) {
      if (!cleanup.has(i)) {
        return false;
      }
      continue;
    }
    let k = 1;
    while (isApproval(calls[i + k])) {
      k++;
    }
    const next = calls[i + k];
    const spends = next === undefined ? null : allowanceSpends(next);
    if (next === undefined || spends === null || spends.length !== k || (k === 2 && calls[i]?.token === calls[i + 1]?.token)) {
      return false;
    }
    for (const [j, sp] of spends.entries()) {
      const a = calls[i + j];
      if (a === undefined || (sp.token !== undefined && sp.token !== a.token) || sp.spender !== a.spender || sp.amount !== a.amount) {
        return false;
      }
    }
    if (spendCanUseLess(next)) {
      for (let j = 0; j < k; j++) {
        const a = calls[i + j];
        const at = i + 2 * k - j;
        if (a === undefined || !isRevokeOf(calls[at], a.token, a.spender)) {
          return false;
        }
        cleanup.add(at);
      }
    }
    i += k - 1; // the loop goes on at the spend
  }
  return true;
}

// Checks a send_calls session before any wallet RPC: the pinned roles of chainId, each
// call, the approval rule, and the token table against the tokens of every call.
export function prepareSendCalls(req: SessionSendCalls, nowMs: number, chainId: number): PreparedCalls {
  const from = req === null || typeof req !== "object" ? null : senderOf(req.from);
  if (
    from === null ||
    !Array.isArray(req.calls) ||
    req.calls.length < MIN_BATCH_CALLS ||
    req.calls.length > MAX_BATCH_CALLS ||
    !Number.isFinite(nowMs)
  ) {
    return { ok: false, errorCode: "invalid_session_payload" };
  }
  const tables = parseTables(req.roles, req.tokens);
  if (tables === null) {
    return { ok: false, errorCode: "invalid_session_payload" };
  }
  if (!rolesPinned(tables.roles, chainId)) {
    return { ok: false, errorCode: "role_not_pinned" };
  }
  const fields: CallFields[] = [];
  const want = new Map<string, number>();
  const lines: string[] = [];
  const entries: string[] = [];
  const targets: string[] = [];
  for (const [i, call] of req.calls.entries()) {
    const checked = checkCall(call, from, tables, nowMs);
    if (!checked.ok) {
      return checked;
    }
    for (const [address, decimals] of checked.want) {
      if (want.has(address) && want.get(address) !== decimals) {
        return { ok: false, errorCode: "token_decimals_mismatch" };
      }
      want.set(address, decimals);
    }
    fields.push(checked.fields);
    lines.push(`${String(i + 1)}. ${checked.summary}`);
    entries.push(...checked.tokenEntries.filter((e) => !entries.includes(e)));
    if (!targets.includes(call.to)) {
      targets.push(call.to);
    }
  }
  if (!approvalPairsHold(fields)) {
    return { ok: false, errorCode: "approval_not_paired" };
  }
  if (!tokenTableAgrees(want, tables)) {
    return { ok: false, errorCode: "token_decimals_mismatch" };
  }
  return {
    ok: true,
    summary: `Send ${String(req.calls.length)} contract calls together. All of them go through, or none does.`,
    detail: lines.join("\n"),
    tokens: tokenLine(entries),
    target: `${targets.length === 1 ? "Contract" : "Contracts"}: ${targets.join(", ")}`,
  };
}
