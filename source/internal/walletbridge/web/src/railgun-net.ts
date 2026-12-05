// Network rewrites for the Railgun bundle (DA-52). This module is imported first so the
// patches are in place before any SDK module captures fetch or XMLHttpRequest.
// Requests to the allow-listed external hosts go to the Go proxy at
// /railgun/p/<token>/x/<host>/<path>; any other cross-origin request is refused here
// (and by the page CSP).

const REWRITE_HOSTS = new Set(["ipfs-lb.com", "rail-squid.squids.live"]);
let proxyBase = "";

export function setProxyBase(base: string): void {
  proxyBase = base;
}

function rewrite(url: string): string {
  const u = new URL(url, window.location.origin);
  if (u.origin === window.location.origin) {
    return u.toString();
  }
  if (!proxyBase || u.protocol !== "https:" || !REWRITE_HOSTS.has(u.hostname)) {
    throw new Error(`blocked request to ${u.hostname}`);
  }
  return `${window.location.origin}${proxyBase}/x/${u.hostname}${u.pathname}${u.search}`;
}

// Counters the sync status line shows, so a slow or stuck sync says why: which block
// the log scan reached, the chain head, and how proxied requests fared. They hold no
// keys or addresses.
export interface NetStats {
  rpcOk: number;
  rpcFailed: number;
  rpcSlow: number; // took over 5 s, which the engine treats as a timeout and retries
  rpcSlowUpstream: number; // of those, the RPC endpoint itself took over 5 s
  logsFrom: number;
  scanFrom: number; // start of the latest history read (a range of blocks, not a head poll)
  head: number;
  upstreamMsTotal: number; // RPC time spent at the endpoint, from X-Upstream-Ms
  upstreamCount: number;
  indexerOk: number;
  indexerFailed: number;
}
const stats: NetStats = { rpcOk: 0, rpcFailed: 0, rpcSlow: 0, rpcSlowUpstream: 0, scanFrom: 0, upstreamMsTotal: 0, upstreamCount: 0, logsFrom: 0, head: 0, indexerOk: 0, indexerFailed: 0 };

export function netStats(): NetStats {
  return { ...stats };
}

// noteRPCRequest records the scan position and returns the ids of eth_blockNumber calls.
function noteRPCRequest(body: unknown): Set<unknown> {
  const headIDs = new Set<unknown>();
  let text: string;
  if (typeof body === "string") text = body;
  else if (body instanceof Uint8Array || body instanceof ArrayBuffer) text = new TextDecoder().decode(body);
  else return headIDs;
  try {
    const parsed = JSON.parse(text) as unknown;
    for (const q of Array.isArray(parsed) ? parsed : [parsed]) {
      const r = q as { id?: unknown; method?: string; params?: { fromBlock?: string; toBlock?: string }[] };
      if (r.method === "eth_blockNumber") headIDs.add(r.id);
      const from = r.method === "eth_getLogs" ? r.params?.[0]?.fromBlock : undefined;
      const to = r.method === "eth_getLogs" ? r.params?.[0]?.toBlock : undefined;
      if (typeof from === "string" && from.startsWith("0x")) {
        const f = parseInt(from, 16);
        stats.logsFrom = Math.max(stats.logsFrom, f);
        // A history read spans many blocks; a new-block poll spans one or two.
        if (typeof to === "string" && to.startsWith("0x") && parseInt(to, 16) - f >= 50) stats.scanFrom = f;
      }
    }
  } catch {
    /* not JSON */
  }
  return headIDs;
}

function noteRPCResponse(resp: Response, started: number, headIDs: Set<unknown>): void {
  const upstream = Number(resp.headers.get("X-Upstream-Ms") ?? "");
  if (Number.isFinite(upstream) && upstream >= 0 && resp.headers.has("X-Upstream-Ms")) {
    stats.upstreamMsTotal += upstream;
    stats.upstreamCount++;
  }
  if (Date.now() - started > 5000) {
    stats.rpcSlow++;
    if (Number(resp.headers.get("X-Upstream-Ms") ?? "0") > 5000) stats.rpcSlowUpstream++;
  }
  if (!resp.ok) {
    stats.rpcFailed++;
    return;
  }
  resp.clone().json().then((data: unknown) => {
    let failed = false;
    for (const r of Array.isArray(data) ? data : [data]) {
      const x = r as { id?: unknown; error?: unknown; result?: unknown };
      if (x?.error) failed = true;
      if (headIDs.has(x?.id) && typeof x?.result === "string" && /^0x[0-9a-f]{1,10}$/i.test(x.result)) {
        stats.head = Math.max(stats.head, parseInt(x.result, 16));
      }
    }
    if (failed) stats.rpcFailed++;
    else stats.rpcOk++;
  }).catch(() => { stats.rpcFailed++; });
}

const origFetch = window.fetch.bind(window);
window.fetch = (input: RequestInfo | URL, init?: RequestInit): Promise<Response> => {
  const url = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
  let target: string;
  try {
    target = rewrite(url);
  } catch (err) {
    return Promise.reject(err);
  }
  const started = Date.now();
  const isRPC = !!proxyBase && target.endsWith(`${proxyBase}/rpc`);
  const isIndexer = target.includes("/x/rail-squid.squids.live/");
  const headIDs = isRPC ? noteRPCRequest(init?.body) : new Set<unknown>();
  const p = input instanceof Request && target !== input.url
    ? origFetch(new Request(target, input), { ...init, credentials: "omit", redirect: "error" })
    : origFetch(target, { ...init, credentials: "omit", redirect: "error" });
  return p.then(
    (resp) => {
      if (isRPC) noteRPCResponse(resp, started, headIDs);
      if (isIndexer) {
        if (resp.ok) stats.indexerOk++;
        else stats.indexerFailed++;
      }
      return resp;
    },
    (err: unknown) => {
      if (isRPC) stats.rpcFailed++;
      if (isIndexer) stats.indexerFailed++;
      throw err;
    },
  );
};

const origOpen = XMLHttpRequest.prototype.open;
XMLHttpRequest.prototype.open = function (this: XMLHttpRequest, method: string, url: string | URL, ...rest: unknown[]) {
  const target = rewrite(url.toString());
  return (origOpen as (...a: unknown[]) => void).call(this, method, target, ...(rest.length ? rest : [true]));
} as typeof XMLHttpRequest.prototype.open;
