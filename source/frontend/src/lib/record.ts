// Pure helpers of the action record view. They import types only, plus the pure chainName,
// so test/record.test.mjs can bundle this module alone.
import type {
  HandleValue,
  MandateCall,
  MandateConstraints,
  MandateRecord,
  MandateWallet,
  PartyRecord,
  RequestSummary,
  TurnStepRecord,
} from "../bridge/api";
import { chainName } from "./format";

export const RECORD_TITLE = "What happened and what left this device";

// Most frequent first, then by name, so the order does not depend on map order or locale.
export function formatCounts(counts: Record<string, number> | undefined): string {
  return Object.entries(counts ?? {})
    .sort(([a, x], [b, y]) => y - x || (a < b ? -1 : a > b ? 1 : 0))
    .map(([name, n]) => `${name} ${n}`)
    .join(", ");
}

const purposeLabels: Record<string, string> = {
  model: "Model",
  rpc: "RPC reads",
  sim: "Simulation",
  broadcast: "Transaction broadcast",
  search: "Web search",
  fetch: "Web page",
  detect: "Privacy detector",
  wallet_relay: "Wallet RPC reads (relay)",
  wallet_relay_broadcast: "Wallet transaction broadcast (relay)",
};

export function purposeLabel(purpose: string): string {
  return purposeLabels[purpose] ?? purpose;
}

export interface PartyClassLabel {
  label: string;
  tone: "local" | "hosted" | "neutral";
}

// The class Go stored with the requests. A class this view does not know is shown as is.
export function partyClass(cls: string): PartyClassLabel {
  switch (cls) {
    case "local":
      return { label: "Local", tone: "local" };
    case "remote":
      return { label: "Remote", tone: "hosted" };
    case "forwarding":
      return { label: "Forwarding", tone: "hosted" };
    case "unknown":
      return { label: "Not recorded", tone: "neutral" };
    default:
      return { label: cls, tone: "neutral" };
  }
}

// The content-free summary of a party as plain lines. Counts are totals over all requests.
export function summaryLines(s: RequestSummary): string[] {
  const lines: string[] = [];
  if (s.methods && Object.keys(s.methods).length > 0) lines.push(`RPC methods: ${formatCounts(s.methods)}`);
  if (s.messages) lines.push(`Message entries sent, counted per request: ${s.messages}`);
  if (s.tools) lines.push(`Tool definitions sent, counted per request: ${s.tools}`);
  if (s.handles && Object.keys(s.handles).length > 0) lines.push(`Handles by kind: ${formatCounts(s.handles)}`);
  if (s.queryBytes) lines.push(`Total length of search queries: ${s.queryBytes} bytes`);
  if (s.nameLookups) lines.push(`Requests that sent an ENS name you typed: ${s.nameLookups}`);
  if (s.unparsed) lines.push(`Requests that were not the expected JSON: ${s.unparsed}`);
  return lines;
}

export interface Tripwire {
  label: string;
  count: number;
  warn: boolean;
}

// Raw addresses and raw 64-hex values in a model request. Go sets them only for model
// requests. A nonzero count is a warning only when the request left this Mac: a remote
// destination, or a local server marked as forwarding.
export function tripwires(party: PartyRecord): Tripwire[] {
  const out: Tripwire[] = [];
  const leftMac = party.class === "remote" || party.class === "forwarding";
  const add = (label: string, count: number | undefined) => {
    if (count !== undefined) out.push({ label, count, warn: leftMac && count > 0 });
  };
  add("Raw addresses", party.summary.rawAddresses);
  add("Raw 64-digit hex values", party.summary.rawHex64);
  return out;
}

export function partyFacts(party: PartyRecord): string {
  const attempts = `${party.attempts} ${party.attempts === 1 ? "request" : "requests"}`;
  const outcomes = formatCounts(party.outcomes);
  return `${attempts}, ${party.requestBytes} bytes sent${outcomes ? ` (${outcomes})` : ""}`;
}

export function turnStepLine(step: TurnStepRecord): string {
  return [
    `Step ${step.n}: ${step.kind}`,
    step.tool && `tool ${step.tool}`,
    step.outcome && `outcome ${step.outcome}`,
    step.code && `code ${step.code}`,
  ].filter(Boolean).join(", ");
}

// The values Go parsed from a request, as plain lines.
export function constraintLines(c: MandateConstraints): string[] {
  const lines: string[] = [];
  // Calls sent one at a time name no recipient and no amount of their own.
  if (c.recipients.length > 0) lines.push(`${c.recipients.length === 1 ? "Recipient" : "Recipients"} ${c.recipients.join(", ")}`);
  if (c.amount !== "") lines.push(`Amount ${c.amount} ${c.asset}${c.periodSeconds ? ` every ${c.periodSeconds} seconds` : ""}`);
  lines.push(`Network ${chainName(c.chain)}`);
  if (c.mode) lines.push(`Mode ${c.mode}`);
  if (c.feeCapWei) lines.push(`Network fee limit ${c.feeCapWei} wei`);
  if (c.choice) lines.push(`Your answer to the clarification: ${c.choice}`);
  return lines;
}

export function decisionLine(decision: string): string {
  return decision === "approved" ? "You approved this dialog." : "You declined this dialog. Nothing was sent to your wallet.";
}

// One call the wallet was asked to sign, as Go decoded it from the call's bytes.
export function callLine(call: MandateCall): string {
  const d = call.decoded;
  if (d.kind === "erc20_transfer" && call.target.startsWith("token:")) {
    return `Send ${d.amount} ${d.asset} to ${d.recipient} through the ${call.target.slice("token:".length)} token contract`;
  }
  if (d.kind === "eth_transfer") {
    return `Send ${d.amount} ETH to ${d.recipient}`;
  }
  if (d.kind === "erc20_approve" && call.target.startsWith("token:")) {
    return `Set the ${d.asset} allowance of ${d.recipient} to ${d.amount} through the ${call.target.slice("token:".length)} token contract`;
  }
  if (d.kind === "disable_delegation") {
    return `Disable the grant at the ${call.target.replace(/^contract:/, "")}`;
  }
  if (d.kind !== "unknown" && call.target.startsWith("contract:")) {
    return `A ${d.kind} call to ${call.target.slice("contract:".length)}, with ${call.valueWei} wei`;
  }
  return `A call to ${call.target} that the app could not decode, with ${call.valueWei} wei`;
}

export function walletLine(w: MandateWallet): string {
  switch (w.status) {
    case "ok":
      if (w.returned) return `Your wallet returned a signed grant on ${chainName(w.chain)}. Hash of the returned grant ${w.returned}.`;
      return `Your wallet signed and sent it on ${chainName(w.chain)}. Transaction hash 0x${w.txHash ?? ""}.`;
    case "rejected":
      return `Your wallet rejected the request${w.errorCode ? ` (code ${w.errorCode})` : ""}. Nothing was signed.`;
    case "no_provider":
      return "No wallet answered the request. Nothing was signed.";
    default:
      return "The wallet reported an error. Nothing was signed.";
  }
}

// What "What was signed" says without a signed entry. After an approval the wallet may still
// answer, or its answer was not stored: Go adds a problem line when a transaction is known.
export function noSignedLine(m: MandateRecord): string {
  return m.approved?.entry.decision === "approved" ? "No wallet answer is recorded." : "Nothing was sent to your wallet.";
}

export function linkStatus(m: MandateRecord): { ok: boolean; text: string } {
  if (m.linked) return { ok: true, text: "Linked: each entry matches its hash and names the entry before it." };
  return { ok: false, text: `These entries do not link. ${m.problems.join(" ")}` };
}

export function matchLine(m: MandateRecord): string {
  if (!m.compared) return "";
  if (m.differences.length === 0) return "The signed calls pay the recipient, amount and asset you asked for, on the network you asked for.";
  return `The signed calls differ from what you asked: ${m.differences.join(", ")}.`;
}

// The legend of the handles in a record. A handle of another request in a batch belongs to
// that request's chat, where the same handle can name another address.
export function handleLines(handles: HandleValue[], scope: string): string[] {
  return handles.map((h) => `${h.handle} is ${h.value}${h.turn && h.turn !== scope ? " (in the chat of another request in this batch)" : ""}`);
}

export function shortHash(hash: string): string {
  return hash.length > 16 ? `${hash.slice(0, 12)}…` : hash;
}
