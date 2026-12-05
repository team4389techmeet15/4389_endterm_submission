// DEV ONLY: an in-memory stand-in for the Go core, loaded by src/bridge/api.ts only when
// import.meta.env.DEV is true and no native bridge exists. Marker: AL_DEV_MOCK_BACKEND_7f3c.
// It answers with the same JSON envelopes as internal/app/router.go and emits the same notices.

import type {
  UIPreferences,
  ContactView,
  WatchActivityRow,
  ActivityUSDQuote,
  MorphoView,
  MorphoActionRow,
  MorphoLiquidationCandidate,
  ActionRecord,
  BrowserInfo,
  CaptureSecretResponse,
  ConversationView,
  EventView,
  GetStatusResponse,
  LocalnetMode,
  AllowanceView,
  GrantView,
  MessageStatus,
  MessageView,
  IncomingPayment,
  ModelConnectionView,
  ModelDraftRequest,
  PaymentProposal,
  PaymentReceipt,
  PaymentReview,
  PendingPayment,
  Preset,
  QuestionView,
  RPCDraftRequest,
  RPCProfileView,
  RowState,
  ServiceMode,
  ServiceView,
  SettingsView,
  StatusRow,
  TraceArgsShape,
  TraceCounters,
  TraceFlags,
  TraceStep,
  TurnStepRecord,
  TurnTraceResponse,
  UnsentAllowancePayment,
  WalletOperationInfo,
  WalletStateView,
  WatchAlertView,
  WatchStatusView,
} from "../bridge/api";
import { askDialog, type DialogMode } from "./dialogs";

export const DEV_MOCK_MARKER = "AL_DEV_MOCK_BACKEND_7f3c";

class MockError {
  constructor(
    readonly code: string,
    readonly message: string
  ) {}
}

type Emit = (raw: unknown) => void;

const params = new URLSearchParams(window.location.search);
const shortcutRecipient = "0x4590e901091b3Add6e99235c02C4BD8F496B2CaB";
const shortcutRequest = `ethereum:${shortcutRecipient}@11155111?value=50000000000000`;
const shortcutLink = (): IncomingPayment => ({ id: `card-${Date.now()}`, to: shortcutRecipient, chainId: 11155111,
  valueWei: "50000000000000", request: shortcutRequest, expiresAtMs: Date.now() + 120_000 });
// model=hosted makes the hosted model the default, so Privacy shows its hosted controls.
const hostedDefault = params.get("model") === "hosted";
export const scenario = params.get("state") ?? "ready";
// first-run-localnet is first-run with the local test network service of Tasks 19 and 20 in place,
// so the setup steps for MetaMask can be tested before that service exists.
const mobileSetup = scenario === "mobile-first-run";
const firstRun = scenario === "first-run" || scenario === "first-run-localnet" || mobileSetup;
// The payment scenarios seed one payment proposal in conv_gas and a connected wallet.
const paymentScenario = scenario.startsWith("payment");
// The verity-* scenarios copy the reference design's demo chats (Verity-app/Verity/index.html).
const verityScenario = scenario.startsWith("verity-");
const walletDisconnected = scenario === "verity-disconnected" || scenario === "bridge-unavailable" || params.get("wallet") === "none";
const LOCALNET_PORT = scenario === "mainnet-copy-restarted" ? 52345 : 51234;
const LOCALNET_ORIGIN = `http://127.0.0.1:${LOCALNET_PORT}`;
const localnetSeeded = scenario === "localnet-active" || scenario === "mainnet-copy-restarted";
const dialogMode = (params.get("dialogs") ?? "ask") as DialogMode;
const discover = params.get("discover") === "1";
const baseLatency = Number(params.get("latency") ?? 180);

const sleep = (ms: number) => new Promise<void>((r) => window.setTimeout(r, ms));
// The wallet state with no address: what remains after the wallet disconnects or is forgotten.
const walletWithoutAddress = (w: WalletStateView): WalletStateView => ({
  connected: false,
  unverifiedNotice: w.unverifiedNotice,
  bridgeAvailable: w.bridgeAvailable,
  ...(w.bridgeUnavailableNote ? { bridgeUnavailableNote: w.bridgeUnavailableNote } : {}),
});
const now = () => Date.now();
const MIN = 60_000;
const HOUR = 60 * MIN;
const DAY = 24 * HOUR;

// Stand-in license notices, shaped like licenses/index.json of a bundle (design 11.3).
const mockLicenses = [
  {
    id: "tor",
    name: "Tor",
    version: "0.4.9.17 (Tor Expert Bundle 16.0.3)",
    license: "BSD-3-Clause, with libevent (BSD-3-Clause) and OpenSSL (Apache-2.0). This build declares GPL-3.0.",
    text:
      "licenses/tor/tor.txt\n\nDev backend: Tor's own notice.\n<b>markup stays text</b>\n\n" +
      "licenses/tor/gpl-3.0.txt\n\n                    GNU GENERAL PUBLIC LICENSE\n                       Version 3, 29 June 2007\n\n" +
      "licenses/tor/source-directions.txt\n\nWhere to get the source code of Tor\n",
  },
  {
    id: "cpython",
    name: "CPython (python-build-standalone)",
    version: "3.12.16+20261124",
    license: "PSF-2.0",
    text:
      "detector/python/lib/python3.12/LICENSE.txt\n\nDev backend: PSF License Version 2\n\n" +
      "licenses/cpython/hacl-star-LICENSE.txt\n\nDev backend: MIT License for HACL*\n\n" +
      "licenses/cpython/license.rst\n\nDev backend: Mersenne Twister, SipHash24, cfuhash and the other incorporated software\n",
  },
  {
    id: "cpython-openssl",
    name: "OpenSSL, linked into the bundled Python",
    version: "3.5.9",
    license: "Apache-2.0",
    text: "licenses/cpython-openssl/LICENSE.txt\n\nDev backend: Apache License 2.0\n",
  },
  { id: "foundry", name: "Foundry (anvil)", version: "v1.10.0", license: "MIT OR Apache-2.0", text: "licenses/foundry/LICENSE-MIT\n\nDev backend: MIT License\n" },
  { id: "python-torch", name: "torch", version: "2.15.0", license: "BSD-3-Clause", text: "detector/python/.../LICENSE\n\nDev backend: torch notice\n" },
  {
    id: "go-github.com-ethereum-go-ethereum",
    name: "github.com/ethereum/go-ethereum",
    version: "v1.17.10",
    license: "LGPL-3.0",
    text:
      "licenses/go-github.com-ethereum-go-ethereum/COPYING\n\n                    GNU GENERAL PUBLIC LICENSE\n\n" +
      "licenses/go-github.com-ethereum-go-ethereum/COPYING.LESSER\n\n                   GNU LESSER GENERAL PUBLIC LICENSE\n",
  },
  { id: "npm-preact", name: "preact", version: "10.29.8", license: "MIT", text: "licenses/npm-preact/LICENSE\n\nDev backend: MIT License\n" },
];

const presets: Preset[] = [
  { id: "llama-server", displayName: "llama-server", defaultBaseUrl: "http://127.0.0.1:8080/v1", defaultModelId: "", defaultAuthRequired: false, defaultStream: true, isLocal: true },
  { id: "ollama", displayName: "Ollama", defaultBaseUrl: "http://127.0.0.1:11434/v1", defaultModelId: "", defaultAuthRequired: false, defaultStream: true, isLocal: true },
  { id: "lmstudio", displayName: "LM Studio", defaultBaseUrl: "http://127.0.0.1:1234/v1", defaultModelId: "", defaultAuthRequired: false, defaultStream: true, isLocal: true },
  { id: "openrouter", displayName: "OpenRouter", defaultBaseUrl: "https://openrouter.ai/api/v1", defaultModelId: "openai/gpt-4o-mini", defaultAuthRequired: true, defaultStream: false, isLocal: false },
  { id: "openai", displayName: "OpenAI", defaultBaseUrl: "https://api.openai.com/v1", defaultModelId: "gpt-4o-mini", defaultAuthRequired: true, defaultStream: false, isLocal: false },
  { id: "groq", displayName: "Groq", defaultBaseUrl: "https://api.groq.com/openai/v1", defaultModelId: "llama-3.1-8b-instant", defaultAuthRequired: true, defaultStream: false, isLocal: false },
  { id: "together", displayName: "Together", defaultBaseUrl: "https://api.together.xyz/v1", defaultModelId: "", defaultAuthRequired: true, defaultStream: false, isLocal: false },
  { id: "anthropic", displayName: "Anthropic", defaultBaseUrl: "https://api.anthropic.com/v1", defaultModelId: "claude-sonnet-5-5", defaultAuthRequired: true, defaultStream: false, isLocal: false },
  { id: "gemini", displayName: "Gemini", defaultBaseUrl: "https://generativelanguage.googleapis.com/v1beta/openai", defaultModelId: "gemini-2.5-flash", defaultAuthRequired: true, defaultStream: false, isLocal: false },
  { id: "github-models", displayName: "GitHub Models", defaultBaseUrl: "https://models.inference.ai.azure.com", defaultModelId: "gpt-4o", defaultAuthRequired: true, defaultStream: false, isLocal: false },
  { id: "huggingface", displayName: "Hugging Face", defaultBaseUrl: "https://router.huggingface.co/v1", defaultModelId: "Qwen/Qwen2.5-72B-Instruct", defaultAuthRequired: true, defaultStream: false, isLocal: false },
  { id: "chatgpt", displayName: "ChatGPT", defaultBaseUrl: "https://api.openai.com/v1", defaultModelId: "", defaultAuthRequired: true, defaultStream: false, isLocal: false },
  { id: "claude-code", displayName: "Claude Code", defaultBaseUrl: "http://127.0.0.1:42874/v1", defaultModelId: "sonnet", defaultAuthRequired: true, defaultStream: false, isLocal: false },
];

const browsers: BrowserInfo[] = [
  { bundleId: "com.google.Chrome", displayName: "Google Chrome", isDefault: true },
  { bundleId: "com.brave.Browser", displayName: "Brave Browser" },
  { bundleId: "org.mozilla.firefox", displayName: "Firefox" },
  { bundleId: "com.apple.Safari", displayName: "Safari" },
];

const LOCAL_MODEL = "qwen2.5-1.5b-instruct-q4_k_m.gguf";
const PUBLIC_SEPOLIA_RPC = "https://ethereum-sepolia-rpc.publicnode.com";
const PUBLIC_SEPOLIA_NOTICE =
  "publicnode.com can see your IP address and what the app looks up. Turn on Tor to hide your IP address.";
const ADDRESS = "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed";
const OTHER_ADDRESS = "0xfB6916095ca1df60bB79Ce92cE3Ea74c37c5d359";

// The steps of every mock chat turn, shared by its record and its trace: a model step that
// was retried and broke the prompt prefix after a configuration change, a read that ran, a
// web search that the policy refused after the private read, and the answer.
const MOCK_ACTIVITY_ARGS = '{"account":"[MY_WALLET]","outgoing_only":true}';
const MOCK_SEARCH_QUERY = "gas price difference sepolia vs anvil";
const MOCK_SEARCH_ARGS = JSON.stringify({ query: MOCK_SEARCH_QUERY });
const MOCK_TURN_STEPS: TurnStepRecord[] = [
  { n: 1, kind: "model", outcome: "call" },
  { n: 2, kind: "tool", tool: "chain_get_activity", argsJson: MOCK_ACTIVITY_ARGS, outcome: "ok" },
  { n: 3, kind: "tool", tool: "web_search", argsJson: MOCK_SEARCH_ARGS, outcome: "denied", code: "search_not_first" },
  { n: 4, kind: "model", outcome: "reply" },
];
const noFlags: TraceFlags = { page_text: false, web_call: false, private_read: false, drafted: false, drafts_off: false, diagnose: false };
const readFlags: TraceFlags = { ...noFlags, private_read: true };
const counters = (toolCalls: number): TraceCounters => ({
  model_steps: 1, tool_calls: toolCalls, repeat_count: 0, fail_streak: 0, effect_latched: false,
  has_interactive: false, interactive_ran: false, over_cap: false, last_step: false,
});
const activityShape: TraceArgsShape = { not_an_object: false, keys: { account: "handle:MY_WALLET", outgoing_only: "bool" }, unknown_keys: 0 };
const searchShape: TraceArgsShape = { not_an_object: false, keys: { query: `string(${MOCK_SEARCH_QUERY.length})` }, unknown_keys: 0 };
const mockTraceSteps: TraceStep[] = [
  {
    n: 1, kind: "model", t_ms: 30, wall_ms: 1480, outcome: "call", code: "", signal: "provider",
    model_step: {
      ttft_ms: 610, retry_count: 1, finish_reason: "tool_calls", prompt_tokens: 3120, output_tokens: 74, cache_read_tokens: 2816,
      request_bytes: 13240, prefix_reused_bytes: 0, prefix_break_index: 0, prefix_break_reason: "config_changed",
      calls: [{ tool: "chain_get_activity", args_shape: activityShape }, { tool: "web_search", args_shape: searchShape }],
    },
  },
  {
    n: 2, kind: "tool", t_ms: 1520, wall_ms: 830, outcome: "ok", code: "", signal: "",
    tool_step: {
      tool: "chain_get_activity", args_shape: activityShape,
      result: { status: "ok", code: "", retry: "", data_bytes: 1874, field: "", problem: "" },
      policy: {
        v: 1, known: true, spec: { reads: "private", ingests: false, egress: "resolved", effect: "none", spends: "none", interactive: false },
        gate: "tool", ran: true, counters: counters(0),
        policy: { fields: [], flags_before: noFlags, turn_kind: "user", explain_only: false, answer: "allow" },
        flags_after: readFlags,
      },
      rpc_ms: 640, sim_ms: 0, ens_ms: 0, web_ms: 0, detector_ms: 12,
    },
  },
  {
    n: 3, kind: "tool", t_ms: 2360, wall_ms: 4, outcome: "denied", code: "search_not_first", signal: "policy",
    tool_step: {
      tool: "web_search", args_shape: searchShape,
      result: { status: "denied", code: "search_not_first", retry: "", data_bytes: 0, field: "", problem: "" },
      policy: {
        v: 1, known: true, spec: { reads: "nothing", ingests: true, egress: "free_text", effect: "none", spends: "x402_budget", interactive: false },
        gate: "policy", rule: "search_not_first", ran: false, counters: counters(1),
        policy: { fields: [], flags_before: readFlags, turn_kind: "user", explain_only: false, answer: "deny", code: "search_not_first" },
        flags_after: readFlags,
      },
      rpc_ms: 0, sim_ms: 0, ens_ms: 0, web_ms: 0, detector_ms: 0,
    },
  },
  {
    n: 4, kind: "model", t_ms: 2380, wall_ms: 2310, outcome: "reply", code: "", signal: "",
    model_step: {
      ttft_ms: 520, retry_count: 0, finish_reason: "stop", prompt_tokens: 3560, output_tokens: 412, cache_read_tokens: 3072,
      request_bytes: 15020, prefix_reused_bytes: 13240, prefix_break_index: null, prefix_break_reason: "", calls: [],
    },
  },
];
// Copies of the sentences of turntrace.PolicyLines (internal/turntrace/explain.go) for the
// two tool steps above.
const mockPolicyLines: Record<string, string[]> = {
  "2": [
    "This tool reads your private data and sends values that the app resolved to a service you set up.",
    "Before this call, none of the turn's flags was set.",
    "Every check passed and the tool ran.",
    "With this call, a tool read your private data.",
  ],
  "3": [
    "This tool can return outside text (a web page or document), sends text that the model wrote off this computer and pays from the x402 budget.",
    "Before this call, a tool had read your private data.",
    "The policy refused the call because a web search runs only before any web tool or private read in a turn.",
  ],
};

// A copy of the model sentences of internal/app/disclosure.go, by party class.
const HOSTED_MODEL_TEXT =
  "the system prompt, the tool list, your screened messages and the tool results of this turn. " +
  "Addresses, transaction hashes, links, saved contact labels, reference codes and detected names appear as handles. " +
  "Amounts you type with an asset, and amounts in chain results, appear as amount references, and a balance also shows one significant digit. " +
  "Numbers without an asset and number words are sent as typed. " +
  "An older conversation can still send amounts that you typed before this change as digits.";
const modelSees: Record<"remote" | "forwarding" | "local", string> = {
  remote:
    "The hosted model provider receives " + HOSTED_MODEL_TEXT +
    " The provider also sees the API key of this connection if it has one, the time of each request and your IP address unless Tor is on." +
    " Each request carries Go's default User-Agent header, which names the HTTP library and not this app.",
  forwarding:
    "A model server on this computer receives this request, and you marked it as forwarding to a remote provider, so these messages left this Mac. It receives " +
    HOSTED_MODEL_TEXT +
    " It also receives the API key of this connection if it has one. The app cannot see the remote provider, and the app's Tor setting does not cover the server's own requests.",
  local:
    "The local model process on this computer receives the system prompt, the tool list, your screened messages and the tool results of this turn. " +
    "Addresses, transaction hashes, links, saved contact labels and detected names appear as handles. Amounts you type, balances and other chain amounts are exact. " +
    "The app cannot see whether that process forwards the request.",
};

function isLoopbackOrigin(origin: string): boolean {
  try {
    const u = new URL(origin);
    return u.protocol === "http:" && (u.hostname === "127.0.0.1" || u.hostname === "[::1]");
  } catch {
    return false;
  }
}

// A literal loopback address with a port, bare or as an http origin, as Go's own-address checks want.
function isLoopbackAddr(addr: string): boolean {
  const bare = addr.replace(/^http:\/\//, "").replace(/\/$/, "");
  return /^(127\.0\.0\.1|\[::1\]):\d{2,5}$/.test(bare);
}


function mkModel(p: Partial<ModelConnectionView> & Pick<ModelConnectionView, "id" | "label" | "preset" | "safeOrigin" | "modelId">): ModelConnectionView {
  return {
    adapter: "openai",
    authKind: "none",
    hasCredential: false,
    urlInKeychain: false,
    streamEnabled: true,
    forwardsRemote: false,
    isHosted: false,
    isDefault: false,
    createdAtMs: now() - 20 * DAY,
    updatedAtMs: now() - 20 * DAY,
    ...p,
  };
}

interface ConvRecord {
  view: ConversationView;
  messages: MessageView[];
  // The model's questions, as Go's GetConversation lists them.
  questions?: QuestionView[];
  // The app events, as Go's GetConversation lists them.
  events?: EventView[];
}

interface MockState {
  settings: SettingsView;
  convs: ConvRecord[];
  wallet: WalletStateView;
  nextMessageId: number;
  activeTurns: Map<string, { stop: () => void }>;
  secrets: Map<string, { kind: string; origin: string; expiresAtMs: number }>;
  drafts: Map<string, { revision: string; tested: boolean; expiresAtMs: number; req: ModelDraftRequest }>;
  opTimer: number | null;
}

const richReply = `Here is how the two networks compare for gas while you test.

## Sepolia
- Public test network, so fees follow real demand.
- Get test ETH from a faucet; it has **no monetary value**.

## Anvil
1. Runs locally with \`anvil\`, so blocks are instant.
2. Ten funded accounts are created at start.
3. Fees default to *1 gwei* and can be set with \`--gas-price\`.

| Network | Chain ID | Block time |
|---|:-:|--:|
| Sepolia | 11155111 | ~12 s |
| Anvil | 31337 | instant |

\`\`\`bash
anvil --chain-id 31337 --gas-price 1000000000
\`\`\`

> Balances shown in Access Layer come from your RPC and are labelled as reported.

See the [Foundry book](https://book.getfoundry.sh/anvil/) for flags. Raw HTML like <b>this</b> stays literal, and images become text: ![diagram](https://example.org/gas.png)`;

const streamingReplies = [
  `EIP-55 encodes a checksum in the **capitalization** of an address.

1. Lowercase the 40 hex characters.
2. Take the Keccak-256 hash of that ASCII string.
3. For each letter, uppercase it when the matching hash nibble is 8 or higher.

A wallet that receives a mixed-case address recomputes the hash and rejects it if any letter's case disagrees. All-lowercase or all-uppercase input carries no checksum, so it is accepted as is.`,
  `Short answer: keep the RPC URL out of the model's context.

- The URL often embeds an API key.
- Access Layer stores it in Keychain and only shows the origin.
- Requests go through Go, which pins the chain ID before reading.

\`\`\`ts
// The WebView never sees the URL, only this:
{ safeOrigin: "https://rpc.sepolia.example" }
\`\`\``,
];

function msg(id: number, convId: string, seq: number, role: "user" | "assistant", text: string, status: MessageStatus, at: number): MessageView {
  return { id, conversationId: convId, seq, role, turnId: `turn_${convId}_${Math.ceil(seq / 2)}`, text, status, createdAtMs: at, updatedAtMs: at };
}

function seed(): MockState {
  const local = mkModel({ id: "mdl_local", label: "llama-server", preset: "llama-server", safeOrigin: "http://127.0.0.1:8080", modelId: LOCAL_MODEL, isDefault: !hostedDefault, streamEnabled: true });
  const hosted = mkModel({
    id: "mdl_or",
    label: "OpenRouter",
    preset: "openrouter",
    safeOrigin: "https://openrouter.ai",
    modelId: "openai/gpt-4o-mini",
    authKind: "api_key",
    hasCredential: true,
    urlInKeychain: true,
    isHosted: true,
    isDefault: hostedDefault,
    streamEnabled: scenario === "hosted-stream",
  });
  const models = firstRun ? [] : [local, hosted];
  const rpcs: RPCProfileView[] =
    scenario === "with-rpc" || scenario === "contacts" || scenario === "l2-wallet" || scenario === "balance" || scenario === "wallet-receipt" || scenario === "grants" || scenario.startsWith("allowances") || scenario.startsWith("sequence-")
      ? [
          {
            id: "rpc_sepolia",
            label: "Public Sepolia endpoint",
            chainId: 11155111,
            chainName: "Sepolia",
            safeOrigin: "https://ethereum-sepolia-rpc.publicnode.com",
            isActive: true,
            createdAtMs: now() - 20 * DAY,
            updatedAtMs: now() - 20 * DAY,
          },
          {
            id: "rpc_anvil",
            label: "Local Anvil",
            chainId: 31337,
            chainName: "Anvil",
            safeOrigin: "http://127.0.0.1:8545",
            isActive: false,
            createdAtMs: now() - 10 * DAY,
            updatedAtMs: now() - 10 * DAY,
          },
        ]
      : [];
  if (scenario === "l2-wallet") {
    // The wallet is on Base Sepolia, a saved network that is not the active one.
    rpcs.push({
      id: "rpc_base", label: "Base Sepolia endpoint", chainId: 84532, chainName: "Base Sepolia",
      safeOrigin: "https://base-sepolia-rpc.publicnode.com", isActive: false, createdAtMs: now() - DAY, updatedAtMs: now() - DAY,
    });
  }
  if (localnetSeeded) {
    rpcs.push({
      id: "rpc_localnet", label: "Local test network", chainId: 31337, chainName: "Anvil",
      safeOrigin: LOCALNET_ORIGIN, isActive: true, createdAtMs: now(), updatedAtMs: now(),
    });
  }
  const settings: SettingsView = {
    settingsVersion: 1,
    defaultModelId: models.length ? (hostedDefault ? hosted.id : local.id) : "",
    activeRpcId: rpcs[0]?.id ?? "",
    walletBrowserBundleId: "",
    keychainStatus: scenario === "keychain-locked" ? "locked" : "ok",
    ...(scenario === "keychain-locked" ? { keychainMessage: "macOS Keychain is locked." } : {}),
    models,
    rpcs,
    presets,
    inputGuardInstalled: false,
    chainReaderInstalled: false,
  };

  const lockedHosted = scenario === "keychain-locked";
  const t = now();
  const bound = (id: string, name: string, mc: ModelConnectionView, updated: number): ConversationView => ({
    started: true,
    id,
    name,
    originalConnectionId: mc.id,
    destinationLabel: `${mc.safeOrigin} · ${mc.modelId}`,
    safeOrigin: mc.safeOrigin,
    modelId: mc.modelId,
    isHosted: mc.isHosted,
    readOnly: false,
    activeTurn: false,
    explainOnly: false,
    createdAtMs: updated - HOUR,
    updatedAtMs: updated,
  });

  let id = 100;
  const convs: ConvRecord[] = [];
  if (scenario === "railgun-sync") {
    // A reply whose turn opened the first Railgun sync shows its progress card.
    const rg = bound("conv_railgun", "Private wallet setup", local, t);
    const asked = msg(++id, rg.id, 1, "user", "create my private wallet for railgun", "complete", t - 3 * MIN);
    const reply = msg(++id, rg.id, 2, "assistant", "Your private wallet is created. Its first sync is running.", "complete", t - 2 * MIN);
    const shield = msg(++id, rg.id, 3, "user", "shield 10 usdc in my private wallet", "complete", t - MIN);
    const shielded = msg(++id, rg.id, 4, "assistant", "The shield is waiting for your wallet.", "complete", t);
    convs.push({ view: rg, messages: [asked, { ...reply, privateWallet: true }, shield, { ...shielded, privateWallet: true }] });
  }
  if (verityScenario) {
    const nonce = bound("conv_nonce", "What is a nonce and why does it matter?", local, t - 2 * MIN);
    convs.push({
      view: nonce,
      messages: [
        msg(++id, nonce.id, 1, "user", "What is a nonce and why does it matter?", "complete", t - 3 * MIN),
        msg(++id, nonce.id, 2, "assistant", "A **nonce** is a counter attached to every transaction your wallet sends. It starts at 0 and goes up by one each time.", "complete", t - 2 * MIN),
      ],
    });
    const payroll = bound("conv_payroll", "Gas check before payroll", local, t - HOUR);
    convs.push({
      view: payroll,
      messages: [
        msg(++id, payroll.id, 1, "user", "Is gas cheap enough to run payroll now?", "complete", t - HOUR - MIN),
        msg(++id, payroll.id, 2, "assistant", "Gas on Sepolia is **22 gwei** for a normal transfer, slightly below today's average.", "complete", t - HOUR),
      ],
    });
  } else if (!firstRun && scenario !== "empty") {
    const c1 = bound("conv_gas", "Gas on Sepolia and Anvil", local, t - 3 * MIN);
    convs.push({
      view: c1,
      messages: [
        msg(++id, c1.id, 1, "user", "How do gas fees differ between Sepolia and a local Anvil node when I'm testing?", "complete", t - 5 * MIN),
        msg(++id, c1.id, 2, "assistant", richReply, "complete", t - 4 * MIN),
      ],
    });

    const c2 = bound("conv_6963", "Summarize EIP-6963", hosted, t - 2 * HOUR);
    if (lockedHosted) {
      c2.readOnly = true;
      c2.readOnlyReason = "Unlock macOS Keychain to send messages to this destination.";
      delete c2.safeOrigin;
      delete c2.modelId;
    }
    convs.push({
      view: c2,
      messages: [
        msg(++id, c2.id, 1, "user", "Summarize EIP-6963 in three sentences.", "complete", t - 2 * HOUR - 2 * MIN),
        msg(
          ++id,
          c2.id,
          2,
          "assistant",
          "EIP-6963 lets several browser wallets announce themselves at once instead of fighting over `window.ethereum`. Each wallet dispatches an `eip6963:announceProvider` event with its name, icon and a reverse-DNS identifier. A page listens for those events and lets the user pick which wallet to use.",
          "complete",
          t - 2 * HOUR
        ),
      ],
    });

    const c3 = bound("conv_plan", "Test plan for the wallet bridge", local, t - 26 * HOUR);
    convs.push({
      view: c3,
      messages: [
        msg(++id, c3.id, 1, "user", "Draft a test plan for the loopback wallet bridge.", "complete", t - 26 * HOUR),
        msg(++id, c3.id, 2, "assistant", "Start with the session handshake:\n\n- Fragment token is cleared before any request.\n- `POST /session` consumes the token once.\n- A replayed token returns", "stopped", t - 26 * HOUR),
      ],
    });

    const c4: ConversationView = {
      started: true,
      id: "conv_old",
      name: "Notes on llama.cpp sampling",
      destinationLabel: "http://127.0.0.1:8081 · mistral-7b-instruct-v0.3",
      isHosted: false,
      readOnly: true,
      readOnlyReason: "Original model connection was removed. History is preserved read-only.",
      activeTurn: false,
      explainOnly: false,
      createdAtMs: t - 5 * DAY,
      updatedAtMs: t - 5 * DAY,
    };
    convs.push({
      view: c4,
      messages: [
        msg(++id, c4.id, 1, "user", "What does min-p sampling do?", "complete", t - 5 * DAY),
        msg(++id, c4.id, 2, "assistant", "Min-p keeps only tokens whose probability is at least *p* times the probability of the most likely token. It adapts to how confident the model is: a confident step keeps few candidates, an uncertain step keeps many.", "complete", t - 5 * DAY),
      ],
    });

    const c5 = bound("conv_eip55", "Explain EIP-55 checksums", local, t - 12 * DAY);
    convs.push({
      view: c5,
      messages: [
        msg(++id, c5.id, 1, "user", "Explain how EIP-55 checksums work.", "complete", t - 12 * DAY),
        msg(++id, c5.id, 2, "assistant", "EIP-55 encodes a checksum in the capitalization of an address. Lowercase the hex, hash it with Keccak-256, then", "interrupted", t - 12 * DAY),
      ],
    });

    const c6 = bound("conv_err", "RPC URL handling", local, t - 3 * DAY);
    convs.push({
      view: c6,
      messages: [
        msg(++id, c6.id, 1, "user", "Should the model ever see my RPC URL?", "complete", t - 3 * DAY),
        msg(++id, c6.id, 2, "assistant", "", "error", t - 3 * DAY),
      ],
    });

    const promote = (cid: string) => {
      const c = convs.find((x) => x.view.id === cid);
      if (c) {
        c.view.updatedAtMs = t - 20_000;
      }
    };
    if (scenario === "hosted" || scenario === "hosted-stream" || scenario === "keychain-locked" || scenario === "detector-unavailable") {
      promote("conv_6963");
    }
    if (scenario === "read-only") {
      promote("conv_old");
    }
    if (scenario === "streaming") {
      const c = convs[0];
      if (c) {
        c.view.activeTurn = true;
        c.messages.push(msg(++id, c.view.id, 3, "user", "Explain how EIP-55 checksums work, step by step.", "complete", t - 10_000));
        c.messages.push(msg(++id, c.view.id, 4, "assistant", "", "streaming", t - 9_000));
      }
    }
  }

  const walletBase: WalletStateView = {
    connected: false,
    unverifiedNotice:
      "Unverified observation reported by the browser wallet or watch-only input. Signing authority remains strictly in your wallet extension.",
    bridgeAvailable: scenario !== "bridge-unavailable",
    ...(scenario === "bridge-unavailable"
      ? { bridgeUnavailableNote: "Port 127.0.0.1:42871 is in use by another process." }
      : {}),
  };
  // Every scenario opens with a connected browser wallet, as the connect gate requires (spec 5.9), except the
  // ones that show the connect card: verity-disconnected, bridge-unavailable, or any scenario with ?wallet=none.
  let wallet = walletBase;
  if (!walletDisconnected) {
    wallet = {
      ...walletBase,
      connected: true,
      source: "bridge",
      address: ADDRESS,
      reportedChainId: scenario === "wrong-chain" ? 1 : scenario === "l2-wallet" ? 84532 : 11155111,
      reportedChainName: scenario === "wrong-chain" ? "Ethereum Mainnet" : scenario === "l2-wallet" ? "Base Sepolia" : "Sepolia",
      updatedAtMs: t - 40 * MIN,
    };
  }
  if (scenario === "watch-only") {
    wallet = { ...walletBase, connected: true, source: "watch_only", address: ADDRESS, updatedAtMs: t - 2 * HOUR };
  }
  if (scenario === "operation") {
    wallet = {
      ...wallet,
      activeOperation: { operationId: "op_seed", kind: "switch", matchingCode: "K7QM-4PXA", targetChainId: 31337, expiresAtMs: t + 4 * MIN + 32_000 },
    };
  }

  return {
    settings,
    convs,
    wallet,
    nextMessageId: id + 1,
    activeTurns: new Map(),
    secrets: new Map(),
    drafts: new Map(),
    opTimer: null,
  };
}

function code(): string {
  const a = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789";
  let s = "";
  for (let i = 0; i < 8; i++) {
    s += a[Math.floor(Math.random() * a.length)];
    if (i === 3) {
      s += "-";
    }
  }
  return s;
}

function rid(prefix: string): string {
  return `${prefix}${Math.random().toString(36).slice(2, 10)}`;
}

// The parts of the detector view the Privacy section reads. Its mode and state come from the services.
let devDetector = {
  localChats: scenario === "local-chats-on",
  paired: scenario === "detector-own-down" || scenario === "detector-own-untrusted",
  port: 42873,
};
// Matches Go: no saved row reads as source "", and a write from the Memory screen sets "settings".
let devPreferences = { defaultAsset: "", replyLength: "", source: "" };
// A contact's ID mapped to the asset the user saved for paying it, as GetMemory returns it.
let devContactAssets: Record<string, string> = {};
let devAddressAssets: Record<string, string> = {};
// Notes the user saved, as typed; the "ready" scenario starts with two.
let devMemoryNotes: { id: number; text: string; source: string; createdAtMs: number }[] =
  scenario === "ready"
    ? [
        { id: 1, text: "My landlord's name is Ravi", source: "chat", createdAtMs: Date.UTC(2026, 10, 30) },
        { id: 2, text: "I pay rent on the 5th", source: "settings", createdAtMs: Date.UTC(2026, 11, 1) },
      ]
    : [];
let devNextNoteId = 3;
const devAssetChoices = ["ETH", "USDC", "WETH", "LINK"];
const devMemoryPayments = [
  // In wallet-receipt the payment to Bob is the one with the stored receipt.
  { to: "0x8ba1f109551bD432803012645Ac136ddd64DBA72", label: "Bob", amount: "0.05", asset: "ETH", date: "2026-11-20", state: "confirmed", ...(scenario === "wallet-receipt" ? { txHash: "0x" + "5e".repeat(32) } : {}) },
  { to: "0x2b5AD5c4795c026514f8317c7a215E218DcCD6cF", amount: "25", asset: "USDC", date: "2026-11-02", state: "confirmed" },
];
let devContacts: ContactView[] =
  scenario === "contact-choice"
    ? [
        { id: "contact_bob", label: "Bob", address: "0x52908400098527886E0F7030069857D2E4169EE7", source: "settings" },
        { id: "contact_bob_smith", label: "Bob Smith", address: "0xdE709F2102306220921060314715629080E2fb77", source: "settings" },
      ]
    : scenario === "contacts" || scenario === "payment-drafts"
      ? [
        { id: "ct_bob", label: "Bob Mehta", address: "0x8ba1f109551bD432803012645Ac136ddd64DBA72", source: "settings", ens: "bob.eth", note: "Design contractor. Paid weekly from the allowance.", favourite: true },
        { id: "ct_alice", label: "Alice Chen", address: "0x373b00000000000000000000000000000000dd9a", source: "settings", ens: "alice.eth", note: "Splits dinners and travel." },
        { id: "ct_carol", label: "Carol Diaz", address: "0x2b5AD5c4795c026514f8317c7a215E218DcCD6cF", source: "settings", ens: "carol.eth", note: "Studio rent, paid on the 1st.", favourite: true },
        { id: "ct_vitalik", label: "Vitalik", address: "0x000000000000000000000000000000000000a114", source: "settings", ens: "vitalik.eth" },
        { id: "ct_validator", label: "Validator node", address: "0x3fC91A3afd70395Cd496C647d5a6CC9D4B2b7FAD", source: "settings" },
        { id: "ct_uniswap", label: "Uniswap treasury", address: "0x000000000000000000000000000000000000a115", source: "settings", ens: "uniswap.eth" },
      ]
      : [];

// memoryView is what GetMemory returns: a contact's saved asset stays only while it is saved.
function memoryView() {
  const contactAssets = Object.fromEntries(Object.entries(devContactAssets).filter(([id]) => devContacts.some((c) => c.id === id)));
  return { preferences: devPreferences, assetChoices: devAssetChoices, contacts: devContacts, contactAssets, addressAssets: { ...devAddressAssets }, recentPayments: devMemoryPayments, notes: devMemoryNotes };
}

// Every SendChat request in order, for the contact choice tests.
export const sentChats: { text: string; choices: { mention: string; contactId: string }[]; reasoningEffort?: string }[] = [];

const noMessage: MessageView = { id: 0, conversationId: "", seq: 0, role: "user", turnId: "", text: "", status: "complete", createdAtMs: 0, updatedAtMs: 0 };

// Same rule as vault.IsLookalikeAddress for this mock's purposes: the same start and end, a different middle.
function looksLike(a: string, b: string): boolean {
  const x = a.toLowerCase();
  const y = b.toLowerCase();
  return x !== y && x.slice(2, 6) === y.slice(2, 6) && x.slice(-4) === y.slice(-4);
}

export function installMockBackend(emit: Emit): { postMessage(payload: string): Promise<unknown> } {
  let incomingPayment = params.get("tag") === "1" ? shortcutLink() : null;
  let lastPaymentAt = incomingPayment ? Date.now() : 0;
  (window as unknown as { __mockOpenPaymentLink: () => void }).__mockOpenPaymentLink = () => {
    if (Date.now() - lastPaymentAt < 10_000) return;
    incomingPayment = shortcutLink();
    lastPaymentAt = Date.now();
    emit({ kind: "payment.link", payload: {} });
  };
  const st = seed();
  const mobileRPCDrafts = new Map<string, { req: RPCDraftRequest; revision: string }>();
  // Contract watcher (DA-99): open alerts, the held venues and the last pass. Only the
  // "watcher-alerts" scenario seeds alerts; every other scenario has none.
  const watchSeededAt = now();
  let watchAlerts: WatchAlertView[] =
    scenario === "watcher-alerts"
      ? [
          {
            id: 3, chainId: 11155111, kind: "contract_changed", severity: "critical", subject: "Uniswap SwapRouter02", block: 7_412_930,
            txHash: "0x" + "3c".repeat(32), message: "A pinned Uniswap contract changed on chain: its proxy implementation moved to 0x00000000000000000000000000000000000000ee. New Uniswap and flash reviews are blocked.",
            holdVenue: "uniswap", createdMs: watchSeededAt - 2 * MIN,
          },
          {
            id: 2, chainId: 11155111, kind: "aave_health", severity: "warning", subject: "Aave V3 account", block: 7_412_918,
            message: "Your Aave V3 health factor is 1.08, under the 1.2 warning level.", createdMs: watchSeededAt - 9 * MIN,
          },
          {
            id: 1, chainId: 11155111, kind: "baseline_recorded", severity: "info", subject: "Lido stETH", block: 7_412_900,
            message: "The watcher recorded the first baseline for the pinned Lido stETH contract.", createdMs: watchSeededAt - 21 * MIN,
          },
        ]
      : [];
  // Dev-only hook for the frontend tests: it seeds a new alert and lets the test dispatch a
  // watch.alert notice, which is how the view learns about an alert between its 30 s passes.
  (window as unknown as { __alMockWatch?: { addAlert: (alert: WatchAlertView) => void } }).__alMockWatch = {
    addAlert: (alert) => {
      watchAlerts = [alert, ...watchAlerts];
    },
  };
  // Railgun private wallet (DA-52). Operations return an operation id without opening a browser.
  const walletBrowserTor = { enabled: false, torOn: true };
  const railgun: {
    supported: boolean; enabled: boolean; exists: boolean; backedUp: boolean; synced: boolean; syncedAtMs?: number; zkAddress?: string;
    balances?: { asset: string; spendable: string; total: string }[]; settings: { poiUrl: string; indexerEnabled: boolean };
    scanComplete: boolean; scanPercent: number; shieldAssets: string[]; transferAssets: string[];
    operation?: { kind: "shield" | "transfer"; state: "sent" | "failed"; asset: string; amount: string; startedAtMs: number; updatedAtMs: number; endedAtMs?: number; txHash?: string; message: string };
    others?: NonNullable<typeof railgun.operation>[];
    engine?: { running: boolean; syncing: boolean; percent: number; detail?: string };
  } = {
    supported: true, enabled: false, exists: false, backedUp: false, synced: false, scanComplete: false, scanPercent: -1,
    shieldAssets: ["ETH", "USDC"], transferAssets: ["WETH", "USDC"], settings: { poiUrl: "", indexerEnabled: false },
  };
  const mockOperation = (kind: "railgun"): WalletOperationInfo => ({
    operationId: rid("op_"), kind, matchingCode: code(), targetChainId: 11155111, expiresAtMs: now() + 15 * MIN,
  });
  // UI preferences live in memory; ?theme= sets the first theme, as the parity harness opens the port with it.
  const uiThemes = ["dark", "light"];
  const uiViews = ["agent", "overview", "approvals", "contacts", "wallet", "settings"];
  let uiPrefs: UIPreferences = { theme: params.get("theme") === "light" ? "light" : "dark", lastView: "agent" };
  // Each chain head read moves one block forward, like a live chain.
  let headReads = 0;
  // The request log: every method name in order, read by tests that check a control sends nothing.
  const calls: string[] = [];
  (window as unknown as { __mockCalls?: string[] }).__mockCalls = calls;
  // The fields SetExecutionConfig writes. The modes come from the services below, as in Go.
  let executionConfig = { allowRpcSimulationFallback: false, searchUrl: "", heliosConsensus: "", heliosConsensusUrl: "" };
  console.info(`[${DEV_MOCK_MARKER}] dev mock backend active, scenario "${scenario}", dialogs "${dialogMode}"`);

  const confirm = async (title: string, message: string, detail: string, confirmLabel: string, destructive = false) =>
    (await askDialog(dialogMode, { type: "confirm", title, message, detail, confirmLabel, destructive }, "")).ok;

  // ?walletDropMs=<n>: the browser wallet disconnects n ms after start; with ?walletDropTo=watch, a watched
  // address replaces it instead, as SetWatchAddress does in the one wallet row.
  const walletDropMs = params.get("walletDropMs");
  if (walletDropMs) {
    window.setTimeout(() => {
      st.wallet = params.get("walletDropTo") === "watch"
        ? { ...walletWithoutAddress(st.wallet), connected: true, source: "watch_only", address: ADDRESS, updatedAtMs: now() }
        : walletWithoutAddress(st.wallet);
      emit({ kind: "wallet.updated" });
    }, Number(walletDropMs));
  }

  // ?accountSwitchMs=<n>: the browser wallet moves to another account n ms after start.
  const accountSwitchMs = params.get("accountSwitchMs");
  if (accountSwitchMs) {
    window.setTimeout(() => {
      st.wallet = { ...st.wallet, address: OTHER_ADDRESS, updatedAtMs: now() };
      emit({ kind: "wallet.updated" });
    }, Number(accountSwitchMs));
  }

  function conv(id: string): ConvRecord {
    const c = st.convs.find((x) => x.view.id === id);
    if (!c) {
      throw new MockError("not_found", "conversation not found");
    }
    return c;
  }

  // Go decides local or hosted from the address the draft names, a secret one included, and never
  // from the preset. Only a server on this Mac can carry the forwarding mark.
  function draftOrigin(req: ModelDraftRequest): string {
    if (req.urlSecretDraftId) {
      return st.secrets.get(req.urlSecretDraftId)?.origin ?? "";
    }
    try {
      return req.baseUrl ? new URL(req.baseUrl).origin : "";
    } catch {
      return "";
    }
  }

  function draftHosted(req: ModelDraftRequest): boolean {
    return !isLoopbackOrigin(draftOrigin(req)) || !!req.forwardsRemote;
  }

  function modelById(id: string): ModelConnectionView | undefined {
    return st.settings.models.find((m) => m.id === id);
  }

  // followUps holds the conversations whose running turn is a follow-up turn, which a sent
  // message stops, as in Go.
  const followUps = new Set<string>();

  function refreshConvViews(): void {
    for (const c of st.convs) {
      const bound = c.messages.length > 0;
      if (!bound && !c.view.originalConnectionId) {
        const mc = modelById(st.settings.defaultModelId);
        if (mc) {
          c.view.safeOrigin = mc.safeOrigin;
          c.view.modelId = mc.modelId;
          c.view.isHosted = mc.isHosted;
          c.view.destinationLabel = `${mc.safeOrigin} · ${mc.modelId}`;
          c.view.readOnly = false;
          delete c.view.readOnlyReason;
        } else {
          c.view.readOnly = true;
          c.view.readOnlyReason = "Configure and activate a model connection to start chatting.";
        }
      } else if (c.view.originalConnectionId && !modelById(c.view.originalConnectionId)) {
        c.view.readOnly = true;
        c.view.readOnlyReason = "Original model connection was removed. History is preserved read-only.";
        delete c.view.originalConnectionId;
        delete c.view.safeOrigin;
        delete c.view.modelId;
      }
      c.view.activeTurn = st.activeTurns.has(c.view.id);
      c.view.followingUp = c.view.activeTurn && followUps.has(c.view.id);
    }
  }

  // addTurn appends a turn's user message and its streaming reply. A click on a question's card
  // starts a turn with no user text.
  function addTurn(c: ConvRecord, text: string): { user: MessageView; assistant: MessageView } {
    const seq = c.messages.length;
    const turnId = rid("turn_");
    const user: MessageView = { id: st.nextMessageId++, conversationId: c.view.id, seq: seq + 1, role: "user", turnId, text, status: "complete", createdAtMs: now(), updatedAtMs: now() };
    const assistant: MessageView = { id: st.nextMessageId++, conversationId: c.view.id, seq: seq + 2, role: "assistant", turnId, text: "", status: "streaming", createdAtMs: now(), updatedAtMs: now() };
    c.messages.push(user, assistant);
    c.view.updatedAtMs = now();
    return { user, assistant };
  }

  // askQuestion ends a turn awaiting the user, as an ask_user call does in Go: the reply keeps
  // the text of the step, and the question's options carry the labels Go would build.
  function askQuestion(c: ConvRecord, assistant: MessageView): void {
    const question: QuestionView = {
      id: rid("q_"),
      turnId: assistant.turnId,
      kind: "choice",
      text: "Which address should get it?",
      options: [
        { label: `Alice (${ADDRESS})`, external: false, fromVault: true },
        { label: OTHER_ADDRESS, external: true, fromVault: true },
        { label: "Neither of these", external: false, fromVault: false },
      ],
      status: "open",
    };
    c.questions = [...(c.questions ?? []), question];
    window.setTimeout(() => {
      assistant.text = "I need one detail first.";
      assistant.status = "complete";
      assistant.updatedAtMs = now();
      emit({
        kind: "chat.done",
        payload: { conversationId: c.view.id, turnId: assistant.turnId, messageId: assistant.id, status: "complete", text: assistant.text, state: "awaiting_user" },
      });
    }, 300);
  }

  // settleTwoPayments records a confirmed and a reverted payment after the turn of assistant, as
  // the tracker does in Go, so the status lines and their buttons can be tried here. Neither
  // follows up on its own here, so the status lines and their buttons can be tried.
  function settleTwoPayments(c: ConvRecord, assistant: MessageView): void {
    const at = assistant.seq - 1;
    const line = (kind: "confirmed" | "reverted", text: string, n: number): EventView => ({
      id: rid("ev_"), kind, text, afterTurnSeq: at, reviewId: `rev_mock_${n}`, txHash: "0x" + String(n).repeat(64),
      followUp: "none", followUpAllowed: true, createdAtMs: now(),
    });
    window.setTimeout(() => {
      const events = [
        line("confirmed", `The payment of draft D1 is confirmed on chain in transaction 0x${"1".repeat(64)}: 0.01 ETH to ${ADDRESS}.`, 1),
        line("reverted", `The payment of draft D2 failed on chain: transaction 0x${"2".repeat(64)} reverted. Only the network fee was spent.`, 2),
      ];
      c.events = [...(c.events ?? []), ...events];
      for (const e of events) {
        emit({ kind: "chat.event", payload: { conversationId: c.view.id, eventId: e.id, kind: e.kind } });
      }
    }, 900);
  }

  function startTurn(c: ConvRecord, assistant: MessageView, mc: ModelConnectionView): void {
    const convId = c.view.id;
    const reply =
      params.get("shortcuts") === "1"
        ? params.get("noDraft") === "1" ? "I could not prepare this payment. Check the request and try again." : "The payment draft is ready for your review."
        : c.view.id === "conv_gas" && scenario !== "streaming"
        ? richReply
        : streamingReplies[c.messages.length % streamingReplies.length] ?? "OK.";
    let pos = 0;
    let timer = 0;
    const done = (status: MessageStatus, errorCode?: string, errorMessage?: string) => {
      const historyWriteFailed = scenario === "history-write-failed" && (status === "complete" || status === "stopped");
      window.clearTimeout(timer);
      st.activeTurns.delete(convId);
      assistant.status = status;
      assistant.updatedAtMs = now();
      c.view.activeTurn = false;
      c.view.updatedAtMs = now();
      emit({
        kind: "chat.done",
        payload: {
          conversationId: convId,
          turnId: assistant.turnId,
          messageId: assistant.id,
          status,
          ...(errorCode ? { errorCode, errorMessage } : {}),
          ...(historyWriteFailed ? { historyWriteFailed: true } : {}),
        },
      });
    };
    const delta = (text: string) => {
      assistant.text += text;
      emit({ kind: "chat.delta", payload: { conversationId: convId, turnId: assistant.turnId, messageId: assistant.id, delta: text } });
    };

    if (!mc.isHosted && scenario === "model-unreachable") {
      timer = window.setTimeout(() => done("error", "network_error", "network request failed"), 700);
      st.activeTurns.set(convId, { stop: () => done("stopped") });
      return;
    }
    if (!mc.isHosted && scenario === "model-auth-failed") {
      timer = window.setTimeout(() => done("error", "auth_failed", "the server rejected the API key"), 700);
      st.activeTurns.set(convId, { stop: () => done("stopped") });
      return;
    }
    if (!mc.streamEnabled) {
      timer = window.setTimeout(() => {
        delta(reply);
        done("complete");
      }, 1600);
      st.activeTurns.set(convId, { stop: () => done("stopped") });
      return;
    }
    const tick = () => {
      if (scenario === "interrupted" && pos > reply.length * 0.4) {
        done("interrupted", "incomplete_stream", "stream ended before completion marker");
        return;
      }
      if (pos >= reply.length) {
        done("complete");
        return;
      }
      const n = 3 + Math.floor(Math.random() * 9);
      delta(reply.slice(pos, pos + n));
      pos += n;
      timer = window.setTimeout(tick, 35 + Math.random() * 45);
    };
    timer = window.setTimeout(tick, 450);
    st.activeTurns.set(convId, { stop: () => done("stopped") });
  }

  if (scenario === "streaming") {
    const c = st.convs[0];
    const a = c?.messages[c.messages.length - 1];
    const mc = modelById("mdl_local");
    if (c && a && mc) {
      window.setTimeout(() => startTurn(c, a, mc), 600);
      st.activeTurns.set(c.view.id, { stop: () => undefined });
    }
  }

  function finishOperation(
    op: WalletOperationInfo,
    status: "ok" | "rejected" | "unrecognized_chain" | "no_provider" | "error",
    errorCode?: string
  ): void {
    if (st.wallet.activeOperation?.operationId !== op.operationId) {
      return;
    }
    delete st.wallet.activeOperation;
    if (status === "ok") {
      const chainId = op.kind === "switch" ? op.targetChainId ?? 11155111 : st.wallet.reportedChainId ?? 11155111;
      st.wallet = {
        ...st.wallet,
        connected: true,
        source: "bridge",
        address: ADDRESS,
        reportedChainId: chainId,
        reportedChainName: chainId === 31337 ? "Anvil" : chainId === 1 ? "Ethereum Mainnet" : "Sepolia",
        updatedAtMs: now(),
      };
      emit({ kind: "wallet.updated" });
    }
    emit({
      kind: "wallet.result",
      payload: {
        operationId: op.operationId,
        kind: op.kind,
        status,
        ...(op.targetChainId ? { targetChainId: op.targetChainId } : {}),
        ...(status === "no_provider" ? {} : { providerName: "MetaMask" }),
        ...(errorCode ? { errorCode } : {}),
      },
    });
  }

  function startOperation(kind: "connect" | "switch", targetChainId?: number): WalletOperationInfo {
    if (!st.wallet.bridgeAvailable) {
      throw new MockError("bridge_unavailable", st.wallet.bridgeUnavailableNote ?? "loopback wallet bridge is unavailable");
    }
    if (scenario === "no-browser") {
      throw new MockError("browser_unavailable", "no browser is available for the wallet bridge");
    }
    const op: WalletOperationInfo = {
      operationId: rid("op_"),
      kind,
      matchingCode: code(),
      ...(targetChainId ? { targetChainId } : {}),
      expiresAtMs: now() + 5 * MIN,
    };
    st.wallet.activeOperation = op;
    if (st.opTimer) {
      window.clearTimeout(st.opTimer);
    }
    const outcome =
      scenario === "wallet-declined"
        ? "rejected"
        : scenario === "unrecognized-chain" && kind === "switch"
          ? "unrecognized_chain"
          : scenario === "no-provider"
            ? "no_provider"
            : scenario === "wrong-wallet" || (scenario === "chain-mismatch" && kind === "switch")
              ? "error"
              : "ok";
    const resultCode =
      scenario === "wrong-wallet" ? "invalid_wallet_response" : scenario === "chain-mismatch" ? "chain_mismatch" : undefined;
    // ?opEnd=silent: the request expires at opms with no answer from the browser page.
    const silent = params.get("opEnd") === "silent";
    st.opTimer = window.setTimeout(
      () => (silent ? delete st.wallet.activeOperation : finishOperation(op, outcome, resultCode)),
      Number(params.get("opms") ?? 6000)
    );
    return op;
  }

  // --- Payments ---
  // A draft reviews into one sign_tx operation, or a batch for several calls. The wallet
  // answers opms later, then the chain reports submitted and settled, as the Go trackers do.
  // The "payment-drafts" scenario holds two open drafts, the second with two calls.
  const PAYEE = "0x70997970C51812dc3A010C7d01b50e0d17dc79C8";
  // The allowance revokes of this session by call action, for the mandate in their record.
  const revokeRecords = new Map<string, { token: string; tokenAddress: string; spender: string; owner: string; at: number }>();
  const call = (id: string, amount: string, extra: Partial<PaymentProposal> = {}): PaymentProposal =>
    ({ id, kind: "admit", mode: "send", tier: "exact", asset: "ETH", amount, recipient: PAYEE, ...extra });
  const draft = (id: string, ref: string, calls: PaymentProposal[]): PaymentProposal => ({ ...calls[0]!, ref, calls });
  const pay = {
    proposals: scenario === "payment-call-draft"
      // One bridge call draft, as internal/app/call_drafts.go shows it.
      ? [{ conversationId: "conv_gas", proposal: { id: "draft_call", kind: "call", ref: "D1", call: {
          action: "cctp_send", target: PAYEE, calls: 2, sends: params.get("noSends") === "1" ? [] : ["10 USDC"], receives: [params.get("noSends") === "1" ? "9.900247 USDC" : "10 USDC on base_sepolia"],
          maxFeeWei: "42000000000000", simulator: "anvil", block: 6021490, reviewedAtMs: now() } } as PaymentProposal },
        // ?twoCalls=1 adds a second call draft, newer than the first, as two LP closes are.
        ...(params.get("twoCalls") === "1" ? [{ conversationId: "conv_gas", proposal: { id: "draft_call2", kind: "call", ref: "D2", call: {
          action: "lp_decrease", target: PAYEE, calls: 1, sends: [], receives: ["29.699999 USDC"],
          maxFeeWei: "42000000000000", simulator: "anvil", block: 6021491, reviewedAtMs: now() } } as PaymentProposal }] : [])]
      : paymentScenario
      ? [
          {
            conversationId: "conv_gas",
            // The "payment-link" scenario: a pasted link with no network and with fee fields.
            proposal: draft("draft_1", "D1", [call("draft_1", "0.01", scenario === "payment-link" ? { warnings: ["link_chain_assumed", "link_fee_ignored"] } : {})]),
          },
          ...(scenario === "payment-drafts"
            ? [{ conversationId: "conv_gas", proposal: draft("draft_2", "D2", [call("draft_2", "0.02"), call("draft_2", "0.03", { recipient: ADDRESS })]) }]
            : []),
        ]
      : [],
    reviews: new Map<string, PaymentReview>(),
    // Reviews made by RequotePayment, which the "payment-nonce-changed" scenario lets through.
    requoted: new Set<string>(),
    pending: [] as PendingPayment[],
    receipts: [] as PaymentReceipt[],
    // Allowance payments that no node acknowledged, in the "payment-allowance-unsent" scenario.
    unsent: [] as (UnsentAllowancePayment & { conversationId: string })[],
  };

  if (scenario === "wallet-receipt") {
    pay.receipts.push({
      reviewId: "rev_preview", txHash: "0x" + "5e".repeat(32), status: "confirmed", chainId: 11155111,
      feeEdited: true, quotedFeeCapWei: "20000000000", signedFeeCapWei: "22000000000",
      actualFeeWei: "420000000000000", logFindings: ["Transfer confirmed on chain."],
      privateNote: "Synthetic local note",
    });
  }

  if (scenario.startsWith("transfer-effects")) {
    const failed = scenario.endsWith("reverted");
    const receipt: PaymentReceipt = {
      reviewId: "rev_effects", txHash: "0x" + "5e".repeat(32), status: failed ? "reverted" : "succeeded", chainId: 11155111,
      feeEdited: false, quotedFeeCapWei: "24000000000", signedFeeCapWei: "24000000000",
      actualFeeWei: "468000000000000", logFindings: [], blockNumber: 6021490, confirmations: 3, effectiveGasPriceWei: "22300000000",
      privateNote: "Synthetic local note",
      details: { transfer: true, chainId: 11155111, from: ADDRESS, grantId: "synthetic-grant", updatedAtMs: now(), legs: [{ id: "record_effects", draft: "draft_effects", to: PAYEE, name: "bob.eth", asset: "ETH", amount: "0.01" }] },
    };
    pay.receipts.push(receipt);
    const chat = conv("conv_gas");
    chat.view.name = "Send 0.01 ETH to bob.eth";
    chat.messages = [msg(8101, "conv_gas", 1, "user", "Send 0.01 ETH to bob.eth", "complete", now()), msg(8102, "conv_gas", 2, "assistant", failed ? "The payment reverted. Only the network fee was spent." : "Covered by your allowance. The payment is confirmed on chain.", "complete", now())];
    chat.events = [{ id: "event_effects", kind: failed ? "reverted" : "confirmed", text: failed ? "Payment reverted" : "Payment confirmed", afterTurnSeq: 1, reviewId: receipt.reviewId, txHash: receipt.txHash, followUp: "none", followUpAllowed: true, createdAtMs: now() }];
  }

  function mockReview(drafts: PaymentProposal[]): PaymentReview {
    // Each call of each draft is a leg; the first call's leg has the draft's id.
    const legs = drafts.flatMap((d) => (d.calls ?? [d]).map((x, i) => ({ ...x, leg: i === 0 ? d.id : `${d.id}-${i}`, draft: d.id })));
    const review: PaymentReview = {
      id: rid("rev_"),
      riskHash: rid("") + rid("") + rid("") + rid(""),
      chainId: 11155111,
      from: ADDRESS,
      legs: legs.map((x) => ({
        id: x.leg, draft: x.draft, to: x.recipient ?? PAYEE, asset: params.get("mixedTokens") === "1" && x.leg.endsWith("-1") ? "USDC" : x.asset ?? "ETH", amount: params.get("amount") ?? x.amount ?? "0",
        ...(scenario === "payment-ens" ? { name: "alice.eth" } : {}),
        ...(scenario === "payment-usd"
          ? {
            conversion: `Converted from $23.4567891234 when the draft was made, at $2,345.67891234 per ETH from the Chainlink ETH / USD feed 0x694AA1769357215DE4FAC081bf1f309aDC325306, round updated 2026-11-29 08:50:00 UTC, read at block 7654321. The draft sends exactly ${x.amount ?? "0"} ETH and does not follow later prices.`,
          }
          : {}),
      })),
      feeCapWei: "42000000000000",
      maxNetworkFeeWei: "42000000000000",
      gasSpeedFeesWei: { low: "22050000000000", mid: "23100000000000", high: "25200000000000" },
      simulation: "anvil_fork",
      warnings: scenario === "payment-first" ? ["First payment to this address from this account. Check the address with the recipient before you approve."]
        : scenario === "payment-ens" ? ["This name's address does not name it back as its primary name. Check the address with the recipient."] : [],
      ...(scenario === "payment-first" ? { warningCodes: ["first_recipient"] } : {}),
      // ?firstToo=1 adds the first-payment warning, to show two warnings together.
      ...(scenario === "payment-ens" ? { warningCodes: params.get("firstToo") === "1" ? ["ens_not_reverse", "first_recipient"] : ["ens_not_reverse"] } : {}),
      public: ["sender", "recipient", "amount"],
      expiresAtMs: now() + 2 * MIN,
      ...(scenario === "payment-contract" ? { contractRecipients: [PAYEE] } : {}),
      // The "payment-allowance" scenarios: Go found a verified allowance that may pay a review of one draft.
      ...(scenario.startsWith("payment-allowance") && drafts.length === 1 && legs.length === 1
        ? { allowance: { grantId: "grant_mock", asset: "ETH", remaining: "0.25", expiresAt: Math.floor(now() / 1000) + 30 * 86_400, maxFeeEth: "0.005" } }
        : {}),
      decodedCalls: legs.map((x) => ({ kind: "native_transfer", target: x.recipient ?? PAYEE, recipient: x.recipient ?? PAYEE, amount: x.amount ?? "0", asset: "ETH" })),
      balanceDeltas: [
        { account: ADDRESS, asset: "ETH", before: "1.5", after: "1.489979", delta: "-0.010021", afterMaxFee: "1.489958" },
        { account: PAYEE, asset: "ETH", before: "0", after: "0.01", delta: "+0.01" },
      ],
      pinnedBlock: { number: 7_654_321, hash: "0x" + "9f".repeat(32) },
    };
    pay.reviews.set(review.id, review);
    return review;
  }

  // ?repeatNotices=1 posts each tracking notice twice, as Go can post not_sent from the
  // wallet answer and again from the tracker's pass.
  function trackingNotice(kind: string, reviewId: string, state: string, extra: Record<string, unknown>): void {
    const snapshot = (extra.pending ?? extra.receipt) as PendingPayment | PaymentReceipt | undefined;
    const notice = { kind, payload: { reviewId, conversationIds: ["conv_gas"], state,
      ...(snapshot?.txHash ? { txHash: snapshot.txHash } : {}),
      ...(snapshot?.outcome ? { outcome: snapshot.outcome } : {}),
      ...(snapshot?.replacedBy ? { replacedBy: snapshot.replacedBy } : {}),
      ...extra } };
    emit(notice);
    if (params.get("repeatNotices") === "1") {
      emit(notice);
    }
  }

  function dispatchPayment(review: PaymentReview): WalletOperationInfo {
    const op: WalletOperationInfo = { operationId: rid("op_"), kind: "sign_tx", matchingCode: code(), expiresAtMs: now() + 5 * MIN };
    st.wallet.activeOperation = op;
    const ids = review.legs.map((l) => l.draft);
    pay.proposals = pay.proposals.filter((x) => !ids.includes(x.proposal.id));
    const pending: PendingPayment = { reviewId: review.id, state: "dispatching", details: { transfer: true, chainId: review.chainId, from: review.from, legs: review.legs, updatedAtMs: now() } };
    pay.pending = [...pay.pending, pending];
    const opms = Number(params.get("opms") ?? 6000);
    const txHash = "0x" + "ab".repeat(32);
    if (scenario === "payment-rejected") {
      window.setTimeout(() => {
        finishOperation(op, "rejected");
        pay.pending = pay.pending.filter((x) => x !== pending);
        trackingNotice("payment.status_updated", review.id, "not_sent", { pending: { ...pending, state: "not_sent" } });
      }, opms);
      return op;
    }
    window.setTimeout(() => {
      finishOperation(op, "ok");
      pending.state = "submitted";
      pending.txHash = txHash;
      trackingNotice("payment.status_updated", review.id, "submitted", { pending });
    }, opms);
    // "payment-dropped" and "payment-cancel" end the payment without a receipt.
    if (scenario === "payment-dropped" || scenario === "payment-cancel") {
      window.setTimeout(() => {
        pay.pending = pay.pending.filter((x) => x !== pending);
        const state = scenario === "payment-dropped" ? "dropped" : "cancelled";
        trackingNotice("payment.status_updated", review.id, state, { pending: { reviewId: review.id, state, txHash } });
      }, opms * 2);
      return op;
    }
    if (scenario === "payment-cancelled") {
      window.setTimeout(() => {
        pay.pending = pay.pending.filter((x) => x !== pending);
        const by = "0x" + "cd".repeat(32);
        trackingNotice("payment.status_updated", review.id, "replaced", {
          pending: { reviewId: review.id, state: "replaced", txHash: by, outcome: "cancelled_in_wallet", replacedBy: by },
        });
      }, opms * 2);
      return op;
    }
    window.setTimeout(() => {
      pay.pending = pay.pending.filter((x) => x !== pending);
      const receipt: PaymentReceipt = {
        reviewId: review.id, txHash, status: "succeeded", chainId: review.chainId, feeEdited: false, ...(pending.details ? { details: pending.details } : {}), blockNumber: 7654321, confirmations: 3,
        quotedFeeCapWei: "2000000000", signedFeeCapWei: "2000000000", actualFeeWei: "21000000000000", logFindings: [],
      };
      pay.receipts = [...pay.receipts, receipt];
      trackingNotice("payment.receipt", review.id, "final", { receipt });
    }, opms * 2);
    return op;
  }

  // ?revokeOutcome=rejected|reverted|landed finishes the wallet operation of a revoke after
  // opms and posts call.status_updated as Go's call tracker does: not_sent, or submitted
  // and then reverted or included. Without it the wallet never answers.
  function settleRevoke(
    op: WalletOperationInfo,
    call: { id: string; kind: string; grantId?: string },
    effects: { failed: () => void; landed: () => void }
  ): void {
    const how = params.get("revokeOutcome");
    if (!how) {
      return;
    }
    const opms = Number(params.get("opms") ?? 6000);
    const txHash = "0x" + "ef".repeat(32);
    const post = (state: string, active: boolean, extra: Record<string, unknown>) =>
      emit({
        kind: "call.status_updated",
        payload: { id: call.id, kind: call.kind, chainId: 11155111, state, active, ...(call.grantId ? { grantId: call.grantId } : {}), createdAtMs: now(), updatedAtMs: now(), ...extra },
      });
    window.setTimeout(() => {
      if (how === "rejected") {
        effects.failed();
        finishOperation(op, "rejected");
        post("not_sent", false, { watching: true });
        return;
      }
      finishOperation(op, "ok");
      post("submitted", true, { txHash });
      window.setTimeout(() => {
        if (how === "reverted") {
          effects.failed();
          post("reverted", false, { txHash });
        } else {
          effects.landed();
          post("included", true, { txHash });
        }
      }, opms);
    }, opms);
  }

  // The "grants" scenario lists one grant in each state.
  const grantBase = { usage: { spent: "6.25", remaining: "18.75", limit: "25" }, chainId: 11155111, asset: "USDC", kind: "allowance", amount: "25", startsAt: Math.floor(now() / 1000) - 3600 };
  let sequenceStopNoticed = false;
  // The "sequence-paused" scenario: the swap after a landed approval did not open because
  // the fee rose, so the calls wait for the user with the Uniswap v3 allowance open.
  let sequencePauseNoticed = false;
  const sequencePausedLeftover = () => {
    const left = allowanceRows[0]!;
    return { chainId: 11155111, token: left.tokenAddress, tokenSymbol: left.token, spender: left.spender, spenderName: left.spenderName };
  };
  let outcomeNoticed = false;
  // The "allowances" scenario: an unlimited Uniswap v3 allowance and an unnamed spender.
  const allowanceRows: AllowanceView[] = [
    {
      token: "USDC", tokenAddress: "0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238", spender: "0x3bFA4769FB09eefC5a80d6E87c3B9C650f7Ae48E",
      spenderName: "Uniswap v3", amount: "", unlimited: true, incomplete: false,
    },
    {
      token: "WETH", tokenAddress: "0xfFf9976782d46CC05630D1f6eBAb18b2324d6B14", spender: "0x5A77000000000000000000000000000000000001",
      spenderName: "", amount: "2.5", unlimited: false, incomplete: true,
    },
  ];
  // An allowance on a token outside the list: address only, no symbol or amount, no revoke.
  const unverifiedAllowance: AllowanceView = {
    token: "", tokenAddress: "0x7E00000000000000000000000000000000000001", spender: "0xD400000000000000000000000000000000000000",
    spenderName: "", amount: "", unlimited: true, incomplete: true, unverified: true,
  };
  const pendingGrants = params.get("pendingGrant") === "returned" ? [{ operationId: "request_waiting", status: "returned" }] : [];
  const grantList: GrantView[] = scenario === "grants"
    ? [
        { ...grantBase, id: "grant_active", recipients: [PAYEE], expiresAt: Math.floor(now() / 1000) + 7 * 86_400, status: "active" },
        { ...grantBase, id: "grant_pending", recipients: [PAYEE], expiresAt: Math.floor(now() / 1000) + 7 * 86_400, status: "revoke_pending", revokeActionId: "call_1" },
        { ...grantBase, id: "grant_revoked", recipients: [PAYEE], expiresAt: Math.floor(now() / 1000) + 7 * 86_400, status: "revoked", revokeActionId: "call_0" },
        { ...grantBase, id: "grant_expired", recipients: [PAYEE], expiresAt: Math.floor(now() / 1000) - 60, status: "expired" },
        { ...grantBase, id: "grant_owner", recipients: [PAYEE], expiresAt: Math.floor(now() / 1000) + 7 * 86_400, status: "owner_not_delegated" },
        { ...grantBase, id: "grant_x402", usage: { spent: "10", remaining: "15", limit: "25", periodSeconds: 3600 }, periodSeconds: 3600, kind: "x402", recipients: [], expiresAt: Math.floor(now() / 1000) + 7 * 86_400, status: "active" },
      ]
    : [];
  if (scenario === "grants") delete grantList.find((grant) => grant.id === "grant_owner")!.usage;
  // The messages of the RevokeAllowance refusals in internal/app/allowances.go.
  const allowanceRefusals: Record<string, string> = {
    allowance_not_listed: "Check who can spend your tokens again, then revoke an allowance from that list.",
    allowance_revoking: "A revoke of this allowance is on its way.",
    token_not_listed: "This token is not on the token list for Sepolia.",
    wallet_changed: "The wallet or network changed. Check the allowances again.",
  };

  let statusCalls = 0;
  let localnetMode: LocalnetMode = scenario === "mainnet-copy-restarted" ? "mainnet_copy" : "plain";
  let localnetNotice: GetStatusResponse["localnetNotice"] =
    scenario === "mainnet-copy-restarted" ? "copy_restarted" : undefined;
  // status-starting and status-poll-error: bundled Tor is starting in the first answer, and ready after.
  const torStartsFirst = scenario === "status-starting" || scenario === "status-poll-error";
  const services: ServiceView[] = [
    scenario === "service-stopped" || scenario === "restart-fails"
      ? { service: "tor", mode: "included", ownAddr: "", state: "stopped", message: "Tor stopped after three restarts. Restart it to try again.", progress: 0, canRestart: true }
      : scenario === "tor-on" || torStartsFirst
        ? { service: "tor", mode: "included", ownAddr: "", state: "ready", message: "Tor is running. Requests from this Mac go through Tor.", progress: 0, canRestart: true }
        : { service: "tor", mode: "off", ownAddr: "", state: "stopped", message: "Tor is off.", progress: 0, canRestart: false },
    scenario === "payment-sim-off"
      ? { service: "sim", mode: "off", ownAddr: "", state: "stopped", message: "Your network provider checks payments, so it sees each payment before you approve it.", progress: 0, canRestart: false }
      : { service: "sim", mode: "included", ownAddr: "", state: "ready", message: "The payment simulator is running. Payments are checked on this Mac before you sign.", progress: 0, canRestart: true },
    // Go sends the local test network as off and stopped. Before Tasks 19 and 20, Use fails with
    // localnet_not_ready; first-run-localnet has the service in place.
    { service: "localnet", mode: "off", ownAddr: "", state: "stopped", message: "The local test network is off.", progress: 0, canRestart: false },
    { service: "helios", mode: "off", ownAddr: "", state: "stopped", message: "Chain data is not verified on this Mac.", progress: 0, canRestart: false },
    scenario === "detector-own"
      ? { service: "detector", mode: "own", ownAddr: "127.0.0.1:42873", state: "needs_setup", message: "Pair your own privacy detector before Access Layer uses it.", progress: 0, canRestart: false }
      : scenario === "detector-own-down" || scenario === "detector-own-untrusted"
        ? { service: "detector", mode: "own", ownAddr: "127.0.0.1:42873", state: "set_up", message: "Your own privacy detector is set up.", progress: 0, canRestart: false }
        : hostedDefault
          ? { service: "detector", mode: "included", ownAddr: "", state: "ready", message: "Privacy protection is running.", progress: 0, canRestart: true }
          : { service: "detector", mode: "off", ownAddr: "", state: "stopped", message: "Privacy protection is off.", progress: 0, canRestart: false },
  ];
  // A bundled service that was just turned on or restarted says "starting" for a moment, then
  // "ready", as the helper host reports it.
  const startedAt = new Map<string, number>();

  const serviceLabel: Record<string, string> = {
    tor: "Tor",
    sim: "The payment simulator",
    localnet: "The local test network",
    helios: "Chain data verification",
    detector: "Privacy protection",
  };
  // The sentences of internal/app/services.go for a bundled service.
  function startingMessage(name: string): string {
    return name === "tor" ? "Tor is starting. Nothing leaves this Mac until it is ready." : `${serviceLabel[name] ?? "This service"} is starting.`;
  }
  const readyMessage: Record<string, string> = {
    tor: "Tor is running. Requests from this Mac go through Tor.",
    sim: "The payment simulator is running. Payments are checked on this Mac before you sign.",
    helios: "Chain data is checked on this Mac.",
  };

  function markStarting(svc: ServiceView): void {
    startedAt.set(svc.service, now());
    svc.state = "starting";
    svc.message = startingMessage(svc.service);
    svc.canRestart = false;
  }

  // The rows of statusRows in internal/app/services.go, built from the same service views.
  function currentStatus(torStarting = false): GetStatusResponse {
    for (const svc of services) {
      const t = startedAt.get(svc.service);
      if (svc.mode === "included" && t !== undefined && now() - t >= 1500) {
        startedAt.delete(svc.service);
        svc.state = "ready";
        svc.message = readyMessage[svc.service] ?? `${serviceLabel[svc.service] ?? "This service"} is running.`;
        svc.canRestart = true;
      }
    }
    const views = services.map((x) => ({ ...x }));
    const view = (name: string) => views.find((v) => v.service === name) as ServiceView;
    // Go runs the live check of a paired own detector for its status (ownDetectorState).
    const ownDetector = view("detector");
    if (ownDetector.mode === "own" && devDetector.paired) {
      const live = detectorLiveCheck(ownDetector);
      const rowState: Record<string, RowState> = { ready: "set_up", loading: "starting", untrusted: "not_trusted", mismatch: "not_trusted", error: "needs_setup" };
      Object.assign(ownDetector, {
        state: rowState[live.state] ?? "not_answering",
        message: live.state === "ready" ? "Your own privacy detector is set up." : live.message,
      });
    }
    if (torStarting) {
      Object.assign(view("tor"), { state: "starting", message: startingMessage("tor"), canRestart: false });
    }
    const tor = view("tor");
    const sim = view("sim");
    const detector = view("detector");
    // With a saved network the row follows the active one, so a change in Settings changes the row.
    const activeRpc = st.settings.rpcs.find((r) => r.isActive);
    if (activeRpc?.safeOrigin === LOCALNET_ORIGIN) {
      Object.assign(view("localnet"), {
        mode: "included", state: "ready", message: "The local test network is running.", canRestart: true,
      });
    }
    const network: StatusRow =
      tor.mode === "included" && tor.state !== "ready"
        ? { area: "network", state: tor.state, message: tor.message, section: "network" }
        : activeRpc
          ? { area: "network", state: "set_up", message: `Using ${activeRpc.chainName}.`, section: "network" }
          : { area: "network", state: "needs_setup", message: "Add a network to read balances and check payments.", section: "network" };
    const wallet: StatusRow = !st.wallet.connected
      ? { area: "wallet", state: "needs_setup", message: "No wallet is connected.", section: "wallet" }
      : st.wallet.source === "watch_only"
        ? { area: "wallet", state: "set_up", message: "A watch-only address is set. It cannot sign.", section: "wallet" }
        : { area: "wallet", state: "set_up", message: "A wallet is connected.", section: "wallet" };
    const checks: StatusRow =
      sim.mode !== "off"
        ? { area: "payment_checks", state: sim.state, message: sim.message, section: "network" }
        : executionConfig.allowRpcSimulationFallback
          ? { area: "payment_checks", state: "set_up", message: "Your network provider checks payments before you sign.", section: "network" }
          : { area: "payment_checks", state: "stopped", message: "Payments are not checked, so your wallet will not open. Turn on payment checks.", section: "network" };
    return {
      rows: [
        st.settings.defaultModelId
          ? { area: "assistant", state: "set_up", message: "A model is set up.", section: "assistant" }
          : { area: "assistant", state: "needs_setup", message: "Add a model to start chatting.", section: "assistant" },
        { area: "privacy", state: detector.state, message: detector.message, section: "privacy" },
        network,
        wallet,
        checks,
      ],
      services: views,
      localnetMode,
      ...(activeRpc?.safeOrigin === LOCALNET_ORIGIN ? { localnetPort: LOCALNET_PORT } : {}),
      ...(localnetNotice ? { localnetNotice } : {}),
    };
  }

  const offMessage: Record<string, string> = {
    tor: "Tor is off.",
    sim: "Your network provider checks payments, so it sees each payment before you approve it.",
    helios: "Chain data is not verified on this Mac.",
    detector: "Privacy protection is off.",
  };
  const ownMessage: Record<string, string> = {
    tor: "Your own Tor answers at this address. Requests go through it.",
    sim: "Payments are checked on your own simulator. Access Layer does not check it.",
    helios: "Chain data is checked by your own light client on the active network.",
    detector: "Your own privacy detector is set up.",
  };

  // The state and sentence Go gives a service in its mode. An included service moves from
  // starting to ready with time in currentStatus.
  function settleService(svc: ServiceView): void {
    svc.canRestart = false;
    if (svc.mode === "off") {
      svc.state = "stopped";
      svc.message = offMessage[svc.service] ?? "It is off.";
    } else if (svc.mode === "own" && svc.service === "detector" && !devDetector.paired) {
      svc.state = "needs_setup";
      svc.message = "Pair your own privacy detector before Access Layer uses it.";
    } else if (svc.mode === "own") {
      svc.state = "set_up";
      svc.message = ownMessage[svc.service] ?? "It is set up.";
    } else if (svc.service === "helios" && !executionConfig.heliosConsensus) {
      svc.state = "needs_setup";
      svc.message = "Choose a consensus server for chain data verification.";
    } else {
      svc.state = "ready";
      svc.message = readyMessage[svc.service] ?? `${serviceLabel[svc.service] ?? "This service"} is running.`;
      svc.canRestart = true;
    }
  }

  // Same dialogs as internal/app (design 4.4): a declined one changes nothing.
  async function approveDowngrade(title: string, message: string): Promise<void> {
    if (!(await confirm(title, message, "", "Change"))) {
      throw new MockError("canceled", "Nothing changed.");
    }
  }

  // As Go's ensureHostedDetector: a hosted default model always runs privacy protection.
  function ensureHostedDetector(): void {
    const detector = services.find((s) => s.service === "detector");
    if (!st.settings.models.find((m) => m.isDefault)?.isHosted || !detector || detector.mode !== "off") return;
    detector.mode = "included";
    settleService(detector);
    markStarting(detector);
  }

  function modeOf(name: string): ServiceMode {
    return services.find((s) => s.service === name)?.mode ?? "off";
  }

  // GetPrivacyDetector of internal/app/privacy_detector.go: the configuration and a live check.
  function detectorLiveCheck(detector: ServiceView | undefined): { state: string; message: string } {
    const ready = { state: "ready", message: "Privacy protection is ready. The pinned model and policy are verified." };
    switch (detector?.mode) {
      case "included":
        if (detector.state === "starting") {
          return { state: "loading", message: "Privacy protection is starting. Chats that need it wait until it is ready." };
        }
        return detector.state === "ready" ? ready : { state: "unreachable", message: "Privacy protection is not running." };
      case "own":
        if (!devDetector.paired) {
          return { state: "unpaired", message: "Your own detector is not paired yet. Pair it before Access Layer uses it." };
        }
        // detector-own-down: nothing answers on the first port, and a detector answers on any other.
        if (scenario === "detector-own-down" && devDetector.port === 42873) {
          return { state: "unreachable", message: "Your own detector does not answer on 127.0.0.1. Start it, then try again." };
        }
        // detector-own-untrusted: the program on the first port holds another key.
        if (scenario === "detector-own-untrusted" && devDetector.port === 42873) {
          return { state: "untrusted", message: "The program on this port does not hold the pairing key, so nothing is sent to it." };
        }
        return ready;
      default:
        return { state: "off", message: "Privacy protection is off. Hosted chats stay blocked until you turn it on." };
    }
  }

  function detectorView() {
    currentStatus();
    const detector = services.find((s) => s.service === "detector");
    return {
      enabled: devDetector.localChats,
      mode: detector?.mode ?? "off",
      localChats: devDetector.localChats,
      paired: devDetector.paired,
      port: devDetector.port,
      ...detectorLiveCheck(detector),
    };
  }

  function executionView() {
    return {
      simAnvilUrl: modeOf("sim") === "own" ? (services.find((s) => s.service === "sim")?.ownAddr ?? "") : "",
      allowRpcSimulationFallback: executionConfig.allowRpcSimulationFallback,
      searchUrl: executionConfig.searchUrl,
      simMode: modeOf("sim"),
      heliosMode: modeOf("helios"),
      heliosConsensus: executionConfig.heliosConsensus,
      heliosConsensusUrl: executionConfig.heliosConsensusUrl,
      localnetPort: st.settings.rpcs.some((r) => r.safeOrigin === LOCALNET_ORIGIN) ? LOCALNET_PORT : 0,
      localnetMode,
      localnetForkOrigin: "",
      torMode: modeOf("tor"),
    };
  }

  const handlers: Record<string, (p: Record<string, unknown>) => Promise<unknown> | unknown> = {
    Ping: () => ({ ok: true, appVersion: "dev-mock", platform: params.get("shortcuts") === "1" ? "ios" : "browser", timestampMs: now(), noticeSent: false }),
    TakePaymentLink: () => {
      const link = incomingPayment;
      incomingPayment = null;
      if (!link) return { found: false };
      if (params.get("linkError") === "1") return { found: true, error: { code: "payment_link_expired", message: "The card request expired. Tap the card again." } };
      return { found: true, link };
    },

    GetSettings: () => {
      if (scenario === "boot-error") {
        throw new MockError("internal_error", "an internal error occurred");
      }
      if (scenario === "storage-unavailable") {
        throw new MockError("storage_unavailable", "The local database was created by a newer version of Access Layer and cannot be opened by this version.");
      }
      return st.settings;
    },
    GetStatus: (): GetStatusResponse => {
      statusCalls += 1;
      // Scenarios that need the first answer to differ from the later ones.
      if (scenario === "status-error" && statusCalls === 1) {
        throw new MockError("internal_error", "an internal error occurred");
      }
      // status-starting: the first answer says starting. status-poll-error: the second one (the re-check) fails.
      if (scenario === "status-poll-error" && statusCalls === 2) {
        throw new MockError("internal_error", "an internal error occurred");
      }
      return currentStatus(torStartsFirst && statusCalls === 1);
    },
    // Same contract as SetServiceMode of Task 12: the answer is the status after the change. The log
    // line lets tests see which modes the page set.
    SetServiceMode: async (p) => {
      const name = String(p.service);
      const mode = String(p.mode);
      const ownAddr = mode === "own" ? String(p.ownAddr ?? "").trim() : "";
      console.info(`[${DEV_MOCK_MARKER}] service mode ${name} ${mode}${ownAddr ? ` ${ownAddr}` : ""}`);
      const svc = services.find((s) => s.service === name);
      if (!svc || name === "localnet" || !["included", "own", "off"].includes(mode)) {
        throw new MockError("invalid_params", "invalid service or mode");
      }
      if (mode === "own" && (name === "tor" || name === "sim") && !isLoopbackAddr(ownAddr)) {
        throw new MockError("invalid_params", name === "tor" ? "Enter your own Tor address as 127.0.0.1 or [::1] and a port." : "Enter your own simulator as http://127.0.0.1 and a port.");
      }
      // Go keeps the saved port when the address is empty, and takes only 127.0.0.1 and a port from 1024.
      let detectorPort = devDetector.port;
      if (mode === "own" && name === "detector" && ownAddr) {
        const m = /^127\.0\.0\.1:(\d{1,5})$/.exec(ownAddr);
        detectorPort = m ? Number(m[1]) : 0;
        if (detectorPort < 1024 || detectorPort > 65535) {
          throw new MockError("invalid_params", "Enter your own detector as 127.0.0.1 and a port from 1024.");
        }
      }
      // Same rule as internal/app/services.go: the simulator's Off is "RPC provider (remote)".
      if (name === "sim" && mode === "off" && !executionConfig.allowRpcSimulationFallback) {
        await approveDowngrade("Let your network provider check payments?", "Your network provider checks payments that this Mac does not. The provider then sees each payment before you approve it.");
      }
      if (name === "sim") {
        executionConfig = { ...executionConfig, allowRpcSimulationFallback: mode === "off" };
      }
      if (name === "detector" && mode === "off" && st.settings.models.find((m) => m.isDefault)?.isHosted) {
        throw new MockError("detector_required", "Hosted models always use privacy protection. Make a model on this Mac the default to turn it off.");
      }
      if (name === "tor" && mode === "off" && svc.mode !== "off") {
        await approveDowngrade("Turn off Tor?", "Requests from this Mac then go straight to each service the app uses, and each of them sees your IP address.");
      }
      if (name === "tor" && mode === "own" && svc.mode === "included") {
        await approveDowngrade("Switch to your own Tor?", "Access Layer checks the Tor that comes with it, but it cannot check yours. A Tor that is not genuine can see and change everything the app sends.");
      }
      svc.mode = mode as ServiceMode;
      svc.ownAddr = ownAddr;
      startedAt.delete(name);
      settleService(svc);
      if (name === "detector") {
        devDetector = { ...devDetector, port: detectorPort };
        svc.ownAddr = mode === "own" ? `127.0.0.1:${detectorPort}` : "";
      }
      // Go reports a service that was just turned on as starting, then ready.
      if (mode === "included" && (name === "detector" || name === "tor" || name === "sim")) {
        markStarting(svc);
      }
      return currentStatus();
    },
    RestartService: (p) => {
      const name = String(p.service);
      console.info(`[${DEV_MOCK_MARKER}] restart service ${name}`);
      const svc = services.find((s) => s.service === name);
      if (!svc || svc.mode !== "included") {
        throw new MockError("invalid_params", "Only a service included with Access Layer can restart.");
      }
      // restart-fails: the helper host refuses the restart (internal/app/services.go RestartService).
      if (scenario === "restart-fails") {
        throw new MockError("restart_failed", "Tor could not restart. Try again in a moment.");
      }
      // Go answers with the host's state right after the restart.
      markStarting(svc);
      return currentStatus();
    },
    // Same contract as SetHeliosConsensus: an ID from the named list, or "custom" with an https URL.
    SetHeliosConsensus: (p) => {
      const id = String(p.consensus ?? "");
      const url = String(p.url ?? "").trim();
      console.info(`[${DEV_MOCK_MARKER}] helios consensus ${id}`);
      if (id === "custom" ? !url.startsWith("https://") : id !== "chainsafe-lodestar" || url !== "") {
        throw new MockError("invalid_params", "Choose a consensus server from the list.");
      }
      executionConfig = { ...executionConfig, heliosConsensus: id, heliosConsensusUrl: url.replace(/\/+$/, "") };
      const helios = services.find((s) => s.service === "helios");
      if (helios) {
        settleService(helios);
      }
      return currentStatus();
    },
    // discover=1 finds a server on 8080, Ollama and Tor, in the order Go looks (internal/app/discovery.go).
    DiscoverLocalModels: () => ({
      servers: discover
        ? [
            { presetId: "llama-server", name: "a model server", baseUrl: "http://127.0.0.1:8080/v1", models: [LOCAL_MODEL] },
            { presetId: "ollama", name: "Ollama", baseUrl: "http://127.0.0.1:11434/v1", models: ["llama3:8b", "qwen2.5:7b"] },
          ]
        : [],
    }),
    DiscoverOwnServices: () => ({ services: discover ? [{ service: "tor", addr: "127.0.0.1:9050" }] : [] }),
    GetLicenseNotices: () => ({ notices: mockLicenses.map(({ id, name, version, license }) => ({ id, name, version, license })) }),
    GetLicenseNotice: (p) => {
      const notice = mockLicenses.find((n) => n.id === p.id);
      if (!notice) {
        throw new MockError("not_found", "No license notice has that name.");
      }
      return { id: notice.id, name: notice.name, text: notice.text };
    },
    ListBrowsers: () => ({ browsers }),
    // Voice input needs the native shell; the browser dev server reports no engine.
    GetVoiceStatus: () => ({
      engines: [
        { id: "apple-en-US", label: "Apple, English (US)", available: scenario === "mobile-features", live: true, reason: "Voice input needs the native app." },
        { id: "apple-new-en-US", label: "Apple new API", available: false, live: true, reason: "Voice input needs the macOS app." },
      ],
    }),
    StartVoice: () => {
      if (scenario === "mobile-features") {
        emit({ kind: "voice.event", payload: { type: "state", engine: "apple-en-US", session: 1, state: "listening" } });
        window.setTimeout(() => emit({ kind: "voice.event", payload: { type: "partial", engine: "apple-en-US", session: 1, text: "Explain Ethereum" } }), 100);
        return { ok: true };
      }
      throw new MockError("voice_unavailable", "Voice input needs the macOS app.");
    },
    StopVoice: () => {
      if (scenario === "mobile-features") {
        emit({ kind: "voice.event", payload: { type: "final", engine: "apple-en-US", session: 1, text: "Explain Ethereum" } });
        emit({ kind: "voice.event", payload: { type: "state", engine: "apple-en-US", session: 1, state: "idle" } });
      }
      return { ok: true };
    },
    CancelVoice: () => ({ ok: true }),
    SetWalletBrowser: (p) => {
      st.settings.walletBrowserBundleId = String(p.bundleId ?? "");
      return { walletBrowserBundleId: st.settings.walletBrowserBundleId };
    },
    CaptureSecret: async (p) => {
      const kind = String(p.kind);
      const spec =
        kind === "fork_source_url"
          ? { title: "Enter Archive RPC URL", message: "Enter an HTTPS Ethereum archive RPC URL.", placeholder: "https://archive.example/" }
          : kind === "model_api_key"
            ? { title: "Enter Model API Key", message: "Enter your provider API key. It stays in Go memory and macOS Keychain and never enters the WebView.", placeholder: "sk-..." }
            : kind === "rpc_url"
              ? { title: "Enter Ethereum RPC URL", message: "Enter the Sepolia or local Anvil RPC URL.", placeholder: "https://... or http://127.0.0.1:8545" }
              : { title: "Enter Secret Model Base URL", message: "Enter the model endpoint base URL. Only its safe origin will be shown in the UI.", placeholder: "https://provider.example/v1" };
      const auto = mobileSetup && kind === "rpc_url" ? "http://127.0.0.1:8545" : kind === "fork_source_url" ? "https://archive.example/" : kind === "rpc_url" ? "https://ethereum-sepolia.example.org/v3/key" : kind === "model_base_url" ? "https://llm.example.net/v1" : "sk-dev-mock";
      const r = await askDialog(dialogMode, { type: "secret", ...spec }, auto);
      if (!r.ok) {
        return { confirmed: false, kind, hasSecret: false };
      }
      let origin = "";
      if (kind !== "model_api_key") {
        try {
          origin = new URL(r.value).origin;
          if (kind === "fork_source_url" && !origin.startsWith("https://")) {
            throw new Error("archive source requires HTTPS");
          }
        } catch {
          throw new MockError("invalid_url", "invalid URL");
        }
      }
      const id = rid("sec_");
      const exp = now() + 10 * MIN;
      st.secrets.set(id, { kind, origin, expiresAtMs: exp });
      const res: CaptureSecretResponse = { confirmed: true, secretDraftId: id, kind, hasSecret: true, expiresAtMs: exp };
      if (origin && kind !== "fork_source_url") {
        res.safeOrigin = origin;
      }
      return res;
    },
    ProbeModelDraft: async (p) => {
      const req = p as ModelDraftRequest;
      const hosted = draftHosted(req);
      if (req.authKind === "api_key" && !req.apiKeySecretDraftId) {
        throw new MockError("credential_required", "API key must be captured via native secure entry");
      }
      if (hosted || req.authKind === "api_key" || st.settings.models.length > 0) {
        const origin = req.baseUrl ? new URL(req.baseUrl).origin : "https://llm.example.net";
        if (!(await confirm("Approve Model Probe", `Send a probe request to ${origin}?`, `Destination: ${origin}`, "Run Probe"))) {
          throw new MockError("canceled", "request canceled");
        }
      }
      await sleep(500);
      if (scenario === "model-unreachable" && !hosted) {
        throw new MockError("network_error", "network request failed");
      }
      const id = req.draftId && st.drafts.has(req.draftId) ? req.draftId : rid("mdraft_");
      const exp = now() + 10 * MIN;
      st.drafts.set(id, { revision: rid("rev_"), tested: false, expiresAtMs: exp, req });
      const origin = req.baseUrl ? new URL(req.baseUrl).origin : "https://llm.example.net";
      return {
        draftId: id,
        revision: st.drafts.get(id)?.revision,
        safeOrigin: origin,
        isHosted: hosted,
        ok: true,
        authVerified: req.authKind === "api_key",
        safeStatus: req.authKind === "api_key" ? (hosted ? "API key accepted" : "Server reachable with your key") : "Server reachable",
        discoveredModels: hosted ? [] : [LOCAL_MODEL, "llama-3.2-3b-instruct-q4_k_m.gguf"],
        discoveredModelsTruncated: false,
        expiresAtMs: exp,
      };
    },
    TestModelDraft: async (p) => {
      const req = p as ModelDraftRequest;
      if (!req.modelId) {
        throw new MockError("invalid_params", "modelId is required");
      }
      if (req.modelId.includes("/") && (presets.find((x) => x.id === req.preset)?.isLocal ?? false)) {
        throw new MockError("invalid_params", "modelId looks like a file path; use the model name the server reports");
      }
      const hosted = draftHosted(req);
      if (hosted || req.authKind === "api_key" || st.settings.models.length > 0) {
        if (!(await confirm("Approve Model Test", "Send a synthetic test prompt?", `Model: ${req.modelId}`, "Run Test"))) {
          throw new MockError("canceled", "request canceled");
        }
      }
      await sleep(700);
      const id = req.draftId && st.drafts.has(req.draftId) ? req.draftId : rid("mdraft_");
      const rev = rid("rev_");
      const exp = now() + 10 * MIN;
      st.drafts.set(id, { revision: rev, tested: true, expiresAtMs: exp, req });
      return {
        draftId: id,
        revision: rev,
        safeOrigin: req.baseUrl ? new URL(req.baseUrl).origin : "https://llm.example.net",
        modelId: req.modelId,
        isHosted: hosted,
        ok: true,
        safeStatus: "Model completion verified",
        expiresAtMs: exp,
      };
    },
    ActivateModel: async (p) => {
      const req = p as ModelDraftRequest;
      const d = req.draftId ? st.drafts.get(req.draftId) : undefined;
      if (!d || !d.tested || d.revision !== req.revision) {
        throw new MockError("draft_expired", "model draft must be tested and unexpired before activation");
      }
      if (!!d.req.forwardsRemote !== !!req.forwardsRemote) {
        throw new MockError("stale_draft", "draft fields changed after verification; re-run model test");
      }
      const preset = presets.find((x) => x.id === req.preset);
      const origin = d.req.baseUrl ? new URL(d.req.baseUrl).origin : "https://llm.example.net";
      if (!(await confirm("Activate Model Connection", `Save and activate ${origin} (${req.modelId})?`, `Destination: ${origin}`, "Activate Model"))) {
        return { activated: false };
      }
      const remote = !isLoopbackOrigin(draftOrigin(d.req));
      const forwardsRemote = !remote && !!req.forwardsRemote;
      const hosted = remote || forwardsRemote;
      const setDefault = req.setDefault || !st.settings.defaultModelId;
      const mc = mkModel({
        id: rid("mdl_"),
        label: req.label || (preset?.displayName ?? "Custom"),
        preset: req.preset ?? "llama-server",
        safeOrigin: origin,
        modelId: req.modelId ?? "",
        authKind: req.authKind ?? "none",
        hasCredential: req.authKind === "api_key",
        urlInKeychain: req.authKind === "api_key" || !!req.urlSecretDraftId,
        forwardsRemote,
        isHosted: hosted,
        streamEnabled: req.streamEnabled ?? !hosted,
        createdAtMs: now(),
        updatedAtMs: now(),
      });
      st.settings.models.push(mc);
      if (setDefault) {
        st.settings.defaultModelId = mc.id;
      }
      st.settings.models.forEach((m) => (m.isDefault = m.id === st.settings.defaultModelId));
      ensureHostedDetector();
      refreshConvViews();
      return { activated: true, connection: mc };
    },
    SetDefaultModel: async (p) => {
      const mc = modelById(String(p.connectionId));
      if (!mc) {
        throw new MockError("not_found", "model connection not found");
      }
      if (!(await confirm("Switch Default Model", `Set ${mc.safeOrigin} (${mc.modelId}) as the default model for new conversations?`, "Existing conversations stay pinned to their original destination.", "Switch Default"))) {
        return { updated: false, defaultModelId: st.settings.defaultModelId };
      }
      st.settings.defaultModelId = mc.id;
      st.settings.models.forEach((m) => (m.isDefault = m.id === mc.id));
      ensureHostedDetector();
      refreshConvViews();
      return { updated: true, defaultModelId: mc.id };
    },
    UpdateModelOptions: (p) => {
      const mc = modelById(String(p.connectionId));
      if (!mc) {
        throw new MockError("not_found", "model connection not found");
      }
      mc.label = String(p.label);
      mc.streamEnabled = !!p.streamEnabled;
      mc.updatedAtMs = now();
      return { connection: mc };
    },
    RemoveModel: async (p) => {
      const mc = modelById(String(p.connectionId));
      if (!mc) {
        throw new MockError("not_found", "model connection not found");
      }
      if (!(await confirm("Remove Model Connection", `Remove model connection "${mc.label}"?`, "Saved conversations will remain readable in read-only mode.", "Remove", true))) {
        return { removed: false };
      }
      st.settings.models = st.settings.models.filter((m) => m.id !== mc.id);
      if (st.settings.defaultModelId === mc.id) {
        st.settings.defaultModelId = "";
      }
      refreshConvViews();
      return { removed: true };
    },
    SetLocalnetMode: async (p) => {
      const mode = p.mode;
      if (mode !== "plain" && mode !== "mainnet_copy") {
        throw new MockError("invalid_params", "unknown local network mode");
      }
      if (!st.settings.rpcs.some((r) => r.isActive && r.safeOrigin === LOCALNET_ORIGIN)) {
        throw new MockError("localnet_not_ready", "Choose the bundled local test network first.");
      }
      if (mode === "mainnet_copy") {
        const id = String(p.sourceDraftId ?? "");
        const draft = st.secrets.get(id);
        if (draft?.kind !== "fork_source_url" || draft.expiresAtMs <= now()) {
          throw new MockError("draft_expired", "Capture the archive endpoint again.");
        }
        st.secrets.delete(id);
      }
      const confirmed = mode === "mainnet_copy"
        ? await confirm("Start mainnet copy?", "Access Layer will use this archive endpoint to read mainnet state.", "", "Start")
        : await confirm("Return to the plain local network?", "The local test network will restart in plain mode.", "", "Switch");
      if (!confirmed) {
        throw new MockError("canceled", "Canceled.");
      }
      localnetMode = mode;
      localnetNotice = undefined;
      return currentStatus();
    },
    TestRPCDraft: async (p) => {
      const req = p as unknown as RPCDraftRequest;
      console.info(`[${DEV_MOCK_MARKER}] rpc test chain=${req.chainId}`);
      if (req.chainId === 1) {
        throw new MockError("mainnet_refused", "Ethereum mainnet (chain 1) is refused; use Sepolia or Anvil");
      }
      if (mobileSetup) {
        const secret = st.secrets.get(req.rpcUrlSecretDraftId);
        if (!secret || secret.kind !== "rpc_url") throw new MockError("draft_expired", "Enter an RPC URL first");
        if (req.chainId !== 31337) throw new MockError("chain_mismatch", "This test endpoint serves Anvil");
        const draftId = rid("rdraft_"), revision = rid("rev_");
        mobileRPCDrafts.set(draftId, { req, revision });
        return { draftId, revision, safeOrigin: secret.origin, chainId: req.chainId, chainName: "Anvil", ok: true, probe: { chainId: req.chainId, blockNumber: 42, blockHash: "0x" + "ab".repeat(32), blockTimeUnix: Math.floor(now() / 1000), eip1898Ok: true }, expiresAtMs: now() + 10 * MIN };
      }
      throw new MockError("chain_reader_unavailable", "chain reader verification is not available in this build phase");
    },
    ActivateRPC: (p) => {
      console.info(`[${DEV_MOCK_MARKER}] network save rpc`);
      if (mobileSetup) {
        const req = p as unknown as RPCDraftRequest;
        const draft = mobileRPCDrafts.get(req.draftId || "");
        if (!draft || draft.revision !== req.revision || draft.req.chainId !== req.chainId || draft.req.rpcUrlSecretDraftId !== req.rpcUrlSecretDraftId) throw new MockError("stale_draft", "Test the same network before activation");
        const profile: RPCProfileView = { id: rid("rpc_"), label: req.label || "Anvil", chainId: req.chainId, chainName: "Anvil", safeOrigin: st.secrets.get(req.rpcUrlSecretDraftId)?.origin || "", isActive: true, createdAtMs: now(), updatedAtMs: now() };
        st.settings.rpcs = [...st.settings.rpcs.map(rpc => ({ ...rpc, isActive: false })), profile];
        st.settings.activeRpcId = profile.id;
        return { activated: true, profile };
      }
      throw new MockError("draft_expired", "RPC draft expired or missing; re-test before activation");
    },
    // Same order as internal/app/presets.go: the dialog, then the test, then the save. The log line
    // lets tests see that nothing saves a network by itself.
    ActivateNetworkPreset: async (p) => {
      const preset = String(p.preset);
      console.info(`[${DEV_MOCK_MARKER}] network save ${preset}`);
      if (preset === "localnet") {
        if (scenario !== "first-run-localnet" && !localnetSeeded) {
          throw new MockError("localnet_not_ready", "The local test network is not available in this copy of Access Layer yet. Choose another network for now.");
        }
        if (!(await confirm("Use this network?", "The app will read your balances from this server.", `Network: Local test network (ID 31337)\nServer: ${LOCALNET_ORIGIN}`, "Use network"))) {
          return { activated: false };
        }
        const id = rid("rpc_");
        st.settings.rpcs = [
          ...st.settings.rpcs.map((r) => ({ ...r, isActive: false })),
          { id, label: "Local test network", chainId: 31337, chainName: "Anvil", safeOrigin: LOCALNET_ORIGIN, isActive: true, createdAtMs: now(), updatedAtMs: now() },
        ];
        st.settings.activeRpcId = id;
        return { activated: true, profile: st.settings.rpcs.find((r) => r.id === id) };
      }
      if (preset !== "sepolia-public") {
        throw new MockError("unknown_preset", "unknown network preset");
      }
      const existing = st.settings.rpcs.find((r) => r.chainId === 11155111 && r.safeOrigin === PUBLIC_SEPOLIA_RPC);
      const switching = st.settings.activeRpcId !== "" && st.settings.activeRpcId !== existing?.id;
      const note = switching ? "The app will read your balances from this server instead of the current one." : "The app will read your balances from this server.";
      if (!(await confirm("Use this network?", `${note} ${PUBLIC_SEPOLIA_NOTICE}`, `Network: Sepolia (ID 11155111)\nServer: ${PUBLIC_SEPOLIA_RPC}`, "Use network"))) {
        return { activated: false };
      }
      await sleep(300);
      const id = existing?.id ?? rid("rpc_");
      if (!existing) {
        st.settings.rpcs.push({ id, label: "Public Sepolia endpoint", chainId: 11155111, chainName: "Sepolia", safeOrigin: PUBLIC_SEPOLIA_RPC, isActive: true, createdAtMs: now(), updatedAtMs: now() });
      }
      st.settings.rpcs = st.settings.rpcs.map((r) => ({ ...r, isActive: r.id === id, ...(r.id === id ? { updatedAtMs: now() } : {}) }));
      st.settings.activeRpcId = id;
      return { activated: true, profile: st.settings.rpcs.find((r) => r.id === id) };
    },
    SetActiveRPC: (p) => {
      const profile = st.settings.rpcs.find((r) => r.id === p.profileId);
      if (!profile) {
        throw new MockError("not_found", "network profile not found");
      }
      st.settings.rpcs = st.settings.rpcs.map((r) => ({ ...r, isActive: r.id === profile.id }));
      st.settings.activeRpcId = profile.id;
      return { updated: true, activeRpcId: profile.id };
    },
    RemoveRPC: () => ({ removed: false }),
    RetryKeychainUnlock: async () => {
      await sleep(600);
      if (params.get("unlock") === "1") {
        st.settings.keychainStatus = "ok";
        delete st.settings.keychainMessage;
      }
      return { keychainStatus: st.settings.keychainStatus, ...(st.settings.keychainMessage ? { keychainMessage: st.settings.keychainMessage } : {}) };
    },
    // Same rules as internal/app/connection_check.go. The log line lets tests see which rows were
    // checked without a click.
    CheckModelConnection: async (p) => {
      const id = String(p.id);
      const automatic = p.automatic === true;
      console.info(`[${DEV_MOCK_MARKER}] connection check CheckModelConnection ${id} automatic=${automatic}`);
      const mc = modelById(id);
      if (!mc) {
        throw new MockError("not_found", "model connection not found");
      }
      if (automatic && (mc.isHosted || scenario === "check-needs-click")) {
        throw new MockError("check_needs_click", "this connection leaves the Mac, so it is checked only when you ask");
      }
      await sleep(300);
      if (!mc.isHosted && scenario === "model-unreachable") {
        throw new MockError("network_error", "network request failed");
      }
      const message = mc.preset === "openrouter" ? "API key accepted" : mc.hasCredential ? "Server reachable with your key" : "Server reachable";
      return { ok: true, message, checkedAtMs: now() };
    },
    CheckRPCProfile: async (p) => {
      const id = String(p.id);
      const automatic = p.automatic === true;
      console.info(`[${DEV_MOCK_MARKER}] connection check CheckRPCProfile ${id} automatic=${automatic}`);
      const profile = st.settings.rpcs.find((r) => r.id === id);
      if (!profile) {
        throw new MockError("not_found", "RPC profile not found");
      }
      if (automatic && !isLoopbackOrigin(profile.safeOrigin)) {
        throw new MockError("check_needs_click", "this connection leaves the Mac, so it is checked only when you ask");
      }
      await sleep(300);
      return { ok: true, message: `Block ${profile.chainId === 31337 ? 42 : 7654321} verified`, checkedAtMs: now() };
    },

    ListConversations: () => {
      refreshConvViews();
      return { conversations: st.convs.map((c) => c.view) };
    },
    CreateConversation: (p) => {
      const id = rid("conv_");
      const c: ConvRecord = {
        view: {
          started: false,
          id,
          name: typeof p.name === "string" && p.name ? p.name : "New Conversation",
          destinationLabel: "",
          isHosted: false,
          readOnly: false,
          activeTurn: false,
          explainOnly: false,
          createdAtMs: now(),
          updatedAtMs: now(),
        },
        messages: [],
      };
      st.convs.unshift(c);
      refreshConvViews();
      return { conversation: c.view };
    },
    GetConversation: async (p) => {
      if (scenario === "slow") {
        await sleep(4000);
      }
      const c = conv(String(p.conversationId));
      refreshConvViews();
      return {
        conversation: c.view,
        messages: c.messages.map((m) => ({ ...m })),
        questions: (c.questions ?? []).map((q) => ({ ...q, options: q.options.map((o) => ({ ...o })) })),
        events: (c.events ?? []).map((e) => ({ ...e })),
      };
    },
    RenameConversation: (p) => {
      const c = conv(String(p.conversationId));
      c.view.name = String(p.name).trim().slice(0, 120);
      return { conversation: c.view };
    },
    SetExplainOnly: (p) => {
      const c = conv(String(p.conversationId));
      c.view.explainOnly = p.on === true;
      return { conversation: c.view };
    },
    DeleteConversation: (p) => {
      const id = String(p.conversationId);
      st.activeTurns.get(id)?.stop();
      st.convs = st.convs.filter((c) => c.view.id !== id);
      return { deleted: true };
    },
    SendChat: (p) => {
      const c = conv(String(p.conversationId));
      const text = String(p.text ?? "").trim();
      if (!text) {
        throw new MockError("invalid_params", "conversationId and non-empty text are required");
      }
      if (scenario === "corrupt-history") {
        throw new MockError("corrupt_history", "conversation history sequence integrity check failed");
      }
      if (st.activeTurns.has(c.view.id) && followUps.has(c.view.id)) {
        st.activeTurns.get(c.view.id)?.stop();
      }
      followUps.delete(c.view.id);
      if (st.activeTurns.has(c.view.id)) {
        throw new MockError("turn_in_progress", "a reply is already generating in this conversation");
      }
      const choices = (Array.isArray(p.choices) ? p.choices : []).map((ch: { mention?: unknown; contactId?: unknown }) => ({
        mention: String(ch.mention ?? ""),
        contactId: String(ch.contactId ?? ""),
      }));
      const rawEffort = p.reasoningEffort === undefined ? "" : String(p.reasoningEffort).trim();
      if (rawEffort !== "" && rawEffort !== "fast" && rawEffort !== "balanced" && rawEffort !== "thorough") {
        throw new MockError("invalid_params", "reasoningEffort must be fast, balanced, or thorough");
      }
      sentChats.push({ text, choices, ...(rawEffort ? { reasoningEffort: rawEffort } : {}) });
      // Like Go, ask which saved contact "Bob" means while two contacts start with that name.
      const bob = /\bbob\b/i.exec(text);
      const bobs = devContacts.filter((x) => /^bob\b/i.test(x.label));
      if (bob && bobs.length > 1 && !choices.some((ch) => ch.mention.toLowerCase() === "bob")) {
        return {
          conversationId: c.view.id, turnId: "", userMessage: noMessage, assistantMessage: noMessage, deduplicated: false,
          contactChoice: { mention: bob[0], options: bobs.map((x) => ({ contactId: x.id, label: x.label, address: x.address })) },
        };
      }
      const cardRequest = params.get("shortcuts") === "1" && text === shortcutRequest;
      if ((!cardRequest && /0x[0-9a-fA-F]{40}/.test(text)) || /sk-[A-Za-z0-9]{8,}/.test(text)) {
        throw new MockError("input_blocked", "Message blocked by the privacy guard: it contains an Ethereum address or an API key. Remove it and send again.");
      }
      refreshConvViews();
      if (c.view.readOnly) {
        throw new MockError("conversation_read_only", c.view.readOnlyReason ?? "conversation is read-only");
      }
      const mc = modelById(c.view.originalConnectionId || st.settings.defaultModelId);
      if (!mc) {
        throw new MockError("model_not_configured", "configure and activate a model connection before sending messages");
      }
      if (mc.isHosted && st.settings.keychainStatus !== "ok") {
        throw new MockError("keychain_locked", "macOS Keychain is locked; unlock it and retry");
      }
      if (mc.isHosted && scenario === "detector-unavailable") {
        throw new MockError("detector_unavailable", "Blocked before sending: this model needs the privacy detector, and it is not running.");
      }
      c.view.originalConnectionId = mc.id;
      c.view.started = true;
      c.view.destinationLabel = `${mc.safeOrigin} · ${mc.modelId}`;
      // Like Go, text sent while a question is open answers it.
      for (const q of c.questions ?? []) {
        if (q.status === "open") {
          q.status = "answered";
          q.typed = true;
        }
      }
      const { user, assistant } = addTurn(c, text);
      if (cardRequest && params.get("noDraft") !== "1") {
        const count = params.get("multipleDrafts") === "1" ? 2 : 1;
        for (let i = 0; i < count; i++) {
          const id = rid("draft_");
          pay.proposals.push({ conversationId: c.view.id, proposal: draft(id, `D${i + 1}`, [call(id, "0.00005", { recipient: shortcutRecipient })]) });
        }
      }
      // "ask me" in the text makes the model ask a question, so the card can be tried here.
      if (/\bask me\b/i.test(text)) {
        askQuestion(c, assistant);
      } else {
        startTurn(c, assistant, mc);
        c.view.activeTurn = true;
      }
      // "settle" in the text settles two payments after the turn, so their lines can be tried.
      if (/\bsettle\b/i.test(text)) {
        settleTwoPayments(c, assistant);
      }
      return { conversationId: c.view.id, turnId: user.turnId, userMessage: { ...user }, assistantMessage: { ...assistant }, deduplicated: false };
    },
    PayExternalAddress: (p) => {
      const c = conv(String(p.conversationId));
      if (st.activeTurns.has(c.view.id)) {
        throw new MockError("turn_in_progress", "a reply is already generating in this conversation");
      }
      const found = c.messages.flatMap((m) => m.externalAddresses ?? []).find((x) => x.handle === p.handle);
      if (!found) {
        throw new MockError("unknown_address", "This address is no longer in this conversation.");
      }
      const mc = modelById(c.view.originalConnectionId || st.settings.defaultModelId);
      if (!mc) {
        throw new MockError("model_not_configured", "configure and activate a model connection before sending messages");
      }
      const { user, assistant } = addTurn(c, `Make the payment from my earlier request to ${found.address}.`);
      startTurn(c, assistant, mc);
      c.view.activeTurn = true;
      return { conversationId: c.view.id, turnId: user.turnId, userMessage: { ...user }, assistantMessage: { ...assistant }, deduplicated: false };
    },
    ConfirmPaymentOffer: (p) => {
      const c = conv(String(p.conversationId));
      const offer = c.messages.flatMap((m) => m.paymentOffers ?? []).find((o) => o.id === p.offerId);
      if (!offer || offer.status !== "pending") {
        throw new MockError("offer_closed", "This payment offer was already used or dismissed.");
      }
      offer.status = "confirmed";
      return { offer: { ...offer }, draftId: `draft_${Date.now().toString(16)}` };
    },
    DismissPaymentOffer: (p) => {
      const c = conv(String(p.conversationId));
      const offer = c.messages.flatMap((m) => m.paymentOffers ?? []).find((o) => o.id === p.offerId);
      if (!offer || offer.status !== "pending") {
        throw new MockError("offer_closed", "This payment offer was already used or dismissed.");
      }
      offer.status = "dismissed";
      return { offer: { ...offer } };
    },
    AnswerQuestion: (p) => {
      const c = conv(String(p.conversationId));
      if ((p.cancel === true) === (typeof p.choiceIndex === "number")) {
        throw new MockError("invalid_params", "conversationId, questionId and either choiceIndex or cancel are required");
      }
      if (st.activeTurns.has(c.view.id)) {
        throw new MockError("turn_in_progress", "a reply is already generating in this conversation");
      }
      const q = (c.questions ?? []).find((x) => x.id === p.questionId && x.status === "open");
      if (!q) {
        throw new MockError("question_closed", "This question is already closed.");
      }
      if (p.cancel === true) {
        q.status = "declined";
      } else {
        const i = Number(p.choiceIndex);
        if (q.kind === "value" || !Number.isInteger(i) || i < 0 || i >= q.options.length) {
          throw new MockError("invalid_params", "choiceIndex does not name an option of this question.");
        }
        q.status = "answered";
        q.chosen = i;
      }
      const mc = modelById(c.view.originalConnectionId || st.settings.defaultModelId);
      if (!mc) {
        throw new MockError("model_not_configured", "configure and activate a model connection before sending messages");
      }
      const { user, assistant } = addTurn(c, "");
      startTurn(c, assistant, mc);
      c.view.activeTurn = true;
      return { conversationId: c.view.id, turnId: user.turnId, userMessage: { ...user }, assistantMessage: { ...assistant } };
    },
    TriggerEventFollowUp: (p) => {
      const c = conv(String(p.conversationId));
      const e = (c.events ?? []).find((x) => x.id === p.eventId);
      if (!e) {
        throw new MockError("not_found", "event not found");
      }
      if (!e.followUpAllowed) {
        throw new MockError("follow_up_unavailable", "This event has no follow-up to start.");
      }
      if (st.activeTurns.has(c.view.id)) {
        throw new MockError("turn_in_progress", "a reply is already generating in this conversation");
      }
      if ((c.questions ?? []).some((q) => q.status === "open")) {
        throw new MockError("question_open", "A question waits for your answer in this conversation. Answer or close it first.");
      }
      refreshConvViews();
      if (c.view.readOnly) {
        throw new MockError("conversation_read_only", c.view.readOnlyReason ?? "conversation is read-only");
      }
      const mc = modelById(c.view.originalConnectionId || st.settings.defaultModelId);
      if (!mc) {
        throw new MockError("model_not_configured", "configure and activate a model connection before sending messages");
      }
      const { user, assistant } = addTurn(c, "");
      Object.assign(e, { followUp: "done", followUpTurnId: user.turnId, followUpAllowed: false });
      startTurn(c, assistant, mc);
      followUps.add(c.view.id);
      c.view.activeTurn = true;
      return { conversationId: c.view.id, turnId: user.turnId, userMessage: { ...user }, assistantMessage: { ...assistant } };
    },
    StopChat: (p) => {
      const t = st.activeTurns.get(String(p.conversationId));
      if (!t) {
        return { stopped: false };
      }
      t.stop();
      return { stopped: true };
    },

    DownloadStatement: (p) => {
      const n = (Array.isArray(p.watchIds) ? p.watchIds.length : 0) + (Array.isArray(p.paymentTxs) ? p.paymentTxs.length : 0);
      if (!n) throw new MockError("invalid_request", "Choose between 1 and 2000 transactions.");
      console.log(`statement ${JSON.stringify(p.watchIds)} ${JSON.stringify(p.paymentTxs)}`);
      return { saved: true, openedInPreview: true };
    },
    DownloadPaymentReceipt: (p) => {
      if (!pay.receipts.some((receipt) => receipt.reviewId === p.id)) throw new MockError("receipt_unavailable", "A tracked receipt is not available for this payment yet.");
      return { saved: params.get("saveReceipt") !== "cancel" };
    },
    ListPayments: (p) => {
      const conversationId = String(p.conversationId ?? "");
      const proposals = pay.proposals.filter((x) => !conversationId || x.conversationId === conversationId).map((x) => x.proposal);
      const allowanceUnsent = pay.unsent.filter((x) => !conversationId || x.conversationId === conversationId)
        .map(({ draftId, ref, txHash }) => ({ draftId, ref, txHash }));
      return !conversationId || conversationId === "conv_gas" ? { proposals, pending: pay.pending, receipts: pay.receipts, allowanceUnsent } : { proposals, pending: [], receipts: [], allowanceUnsent };
    },
    RevisePaymentTransfer: (p) => {
      const entry = pay.proposals.find((x) => p.id === x.proposal.id || String(p.id).startsWith(`${x.proposal.id}-`));
      if (!entry) throw new MockError("review_changed", "This draft is no longer available.");
      const previous = entry.proposal;
      const calls = structuredClone(previous.calls ?? [previous]);
      const index = p.id === previous.id ? 0 : Number(String(p.id).slice(previous.id.length + 1));
      const call = calls[index];
      if (!call) throw new MockError("review_changed", "This transfer is no longer available.");
      if (p.amount !== undefined) {
        if (!/^\d+(\.\d{1,18})?$/.test(String(p.amount)) || !/[1-9]/.test(String(p.amount))) throw new MockError("invalid_amount", "Type an exact positive amount.");
        call.amount = String(p.amount);
      }
      if (p.contactId) {
        const contact = devContacts.find((c) => c.id === p.contactId);
        if (!contact) throw new MockError("invalid_params", "Choose a saved contact.");
        call.recipient = contact.address;
      }
      const id = rid("draft_");
      for (const item of calls) item.id = id;
      entry.proposal = { ...previous, ...calls[0]!, id, calls };
      return { proposal: entry.proposal };
    },
    PreparePayment: (p) => {
      // Go checks the simulator before it reads any proposal, as in internal/app/payments.go.
      if (scenario === "payment-sim-off") {
        throw new MockError("simulator_off", "Payment checks are off, so your wallet did not open. Turn on payment checks in Settings, then review again.");
      }
      const ids = Array.isArray(p.ids) ? p.ids.map(String) : [];
      const picked = pay.proposals.filter((x) => ids.includes(x.proposal.id));
      if (!picked.length || picked.length !== ids.length) {
        throw new MockError("review_changed", "Only an authorized payment draft can be prepared.");
      }
      // Go refuses drafts that cannot share one batch, such as a transfer and a swap.
      if (params.get("noBatch") === "1" && picked.length > 1) {
        throw new MockError("invalid_batch", "These payments cannot be combined into a single batch.");
      }
      const review = mockReview(picked.map((x) => x.proposal));
      if (params.get("shortcutMismatch") === "network") review.chainId = 1;
      if (params.get("shortcutMismatch") === "amount") review.legs[0]!.amount = "0.01";
      if (params.get("shortcutMismatch") === "recipient") review.legs[0]!.to = PAYEE;
      return { review };
    },
    ApprovePayment: async (p) => {
      const review = pay.reviews.get(String(p.id ?? ""));
      if (!review || review.riskHash !== p.riskHash) {
        throw new MockError("review_changed", "The payment, wallet, or chain conditions changed. Review again.");
      }
      if (review.contractRecipients?.length && p.acknowledgeContracts !== true) {
        throw new MockError("contract_ack_required", "Tick the box that confirms you mean to pay a contract, then continue.");
      }
      if (review.warningCodes?.includes("ens_not_reverse") && p.acknowledgeNames !== true) {
        throw new MockError("ens_ack_required", "Tick the box that confirms the address of the name, then continue.");
      }
      // Go's check before the dialog finds the sender's nonce changed since the review.
      if (scenario === "payment-nonce-changed" && !pay.requoted.has(review.id)) {
        throw new MockError("nonce_changed", "Another transaction from this account went out after the review. Refresh the simulation.");
      }
      if (!(await confirm("Open wallet approval?", review.legs.map((l) => `${l.amount} ${l.asset} to ${l.to}`).join("\n"), "Network Sepolia.", "Open wallet"))) {
        throw new MockError("approval_declined", "Wallet approval was not opened.");
      }
      return { operation: dispatchPayment(review) };
    },
    RequotePayment: (p) => {
      const old = pay.reviews.get(String(p.id ?? ""));
      const picked = pay.proposals.filter((x) => old?.legs.some((l) => l.draft === x.proposal.id));
      if (!old || !picked.length) {
        throw new MockError("review_changed", "The payment, wallet, or chain conditions changed. Review again.");
      }
      const review = mockReview(picked.map((x) => x.proposal));
      pay.requoted.add(review.id);
      return { review };
    },
    // As internal/app/call_drafts.go ApproveDraft: the native dialog, then the wallet opens.
    // Go then lists the sent call from its call action: pending, then a receipt (appendCallPayments).
    ApproveDraft: (p) => {
      const id = String(p.id ?? "");
      const draft = pay.proposals.find((x) => x.proposal.id === id)?.proposal;
      pay.proposals = pay.proposals.filter((x) => x.proposal.id !== id);
      const op: WalletOperationInfo = { operationId: "op_call", kind: "sign_call", matchingCode: "CALL-0001", targetChainId: 11155111, expiresAtMs: now() + 600_000 };
      st.wallet.activeOperation = op;
      const [amount = "", asset = ""] = (draft?.call?.sends[0] ?? "").split(" ");
      const pending: PendingPayment = { reviewId: id, state: "dispatching",
        details: { transfer: false, chainId: 11155111, from: ADDRESS, legs: [{ id, draft: id, to: draft?.call?.target ?? PAYEE, asset, amount }], updatedAtMs: now() } };
      pay.pending = [...pay.pending, pending];
      const txHash = "0x" + "ce".repeat(32);
      const status = (state: string) => emit({ kind: "call.status_updated", payload: { id, kind: "defi_call", chainId: 11155111, state, txHash, active: state !== "final", createdAtMs: now(), updatedAtMs: now() } });
      const opms = Number(params.get("opms") ?? 6000);
      window.setTimeout(() => {
        finishOperation(op, "ok");
        pending.state = "submitted";
        pending.txHash = txHash;
        status("submitted");
      }, opms);
      window.setTimeout(() => {
        pay.pending = pay.pending.filter((x) => x !== pending);
        pay.receipts = [...pay.receipts, { reviewId: id, txHash, status: "succeeded", chainId: 11155111, feeEdited: false, ...(pending.details ? { details: pending.details } : {}),
          blockNumber: 7654322, confirmations: 3, quotedFeeCapWei: "2000000000", signedFeeCapWei: "2000000000", actualFeeWei: "42000000000000", logFindings: [] }];
        status("final");
      }, opms * 2);
      return { operation: op };
    },
    DiscardPayment: (p) => {
      pay.proposals = pay.proposals.filter((x) => x.proposal.id !== p.id);
      return { discarded: true };
    },
    // As internal/app/allowance_pay.go: Go pays only a draft whose review it offered an
    // allowance for, after the native dialog, and the paid draft leaves the list.
    PayDraftWithGrant: async (p) => {
      const review = pay.reviews.get(String(p.reviewId ?? ""));
      if (!review || review.riskHash !== p.riskHash) {
        throw new MockError("review_expired", "The review expired. Simulate the payment again.");
      }
      const leg = review.legs[0];
      if (!review.allowance || !leg || leg.draft !== p.id || !pay.proposals.some((x) => x.proposal.id === p.id)) {
        throw new MockError("allowance_unavailable", "This draft cannot be paid from an allowance now. It changed, was discarded or sent, or no allowance covers it.");
      }
      if (!(await confirm("Pay with grant?", `${leg.amount} ${leg.asset} to ${leg.to}`, `Network Sepolia\nMax network fee ${review.allowance.maxFeeEth} ETH`, "Pay with grant"))) {
        throw new MockError("allowance_declined", "The allowance payment was canceled. Nothing was sent.");
      }
      const paid = pay.proposals.find((x) => x.proposal.id === p.id)!;
      pay.proposals = pay.proposals.filter((x) => x.proposal.id !== p.id);
      const txHash = "0x" + "5e".repeat(32);
      // The "payment-allowance-unsent" scenario: the node did not acknowledge the signed transaction.
      if (scenario === "payment-allowance-unsent") {
        pay.unsent.push({ draftId: paid.proposal.id, ref: paid.proposal.ref ?? "", txHash, conversationId: paid.conversationId });
        return { grantId: review.allowance.grantId, status: "unacknowledged", code: "broadcast_unacknowledged", txHash };
      }
      return { grantId: review.allowance.grantId, status: "submitted", txHash };
    },
    // As RetryAllowancePayment: the same signed transaction is sent again, and this time the node acknowledges it.
    RetryAllowancePayment: (p) => {
      const unsent = pay.unsent.find((x) => x.draftId === p.id);
      if (!unsent) {
        throw new MockError("allowance_resend_unavailable", "This allowance payment has nothing to send again. The network received it, or it settled.");
      }
      pay.unsent = pay.unsent.filter((x) => x !== unsent);
      return { status: "submitted", txHash: unsent.txHash };
    },
    TrackPayment: (p) => {
      const pending = pay.pending.find((x) => x.reviewId === p.id);
      return pending ? { state: pending.state, pending } : { state: "final", receipt: pay.receipts.find((x) => x.reviewId === p.id) };
    },
    // The record of a chat turn. `?record=mandate` adds a linked payment mandate and
    // `?record=broken` one whose signed entry does not link. The sentences are copied from
    // internal/app/disclosure.go and internal/app/mandate_record.go.
    GetActionRecord: (p): ActionRecord => {
      const scope = String(p.scope ?? "");
      // The wallet RPC relay files every request under one scope (DA-79).
      if (scope === "wallet_relay") {
        return {
          scope, proposed: {}, mandates: [], handles: [], public: [],
          reachedExternal: [{
            purpose: "wallet_relay", destination: "https://sepolia.example", class: "remote", attempts: 4, requestBytes: 1200, outcomes: { ok: 4 },
            firstAtMs: now(), lastAtMs: now(), summary: { methods: { eth_chainId: 1, eth_blockNumber: 3 } },
            sees: "The RPC provider sees the reads your browser wallet sent through the app: your accounts, balances and the transactions the wallet looks up. The provider sees your IP address unless Tor is on.",
          }],
          storedLocally: ["This record of outbound requests: purpose, destination, request size and a content-free summary of each."],
        };
      }
      // A panel read ("rec_") or a revoke ("call_") sent RPC reads and nothing else. An
      // allowance revoke also has its click, its dialog and the wallet's answer, as
      // internal/app/call_mandate.go writes them.
      if (scope.startsWith("rec_") || scope.startsWith("call_")) {
        const read: ActionRecord = {
          scope, proposed: {}, mandates: [], handles: [], public: [],
          reachedExternal: [{
            purpose: "rpc", destination: "https://sepolia.example", class: "remote", attempts: 3, requestBytes: 900, outcomes: { ok: 3 },
            firstAtMs: now(), lastAtMs: now(), summary: { methods: { eth_call: 3 } },
            sees: "The RPC provider receives each read with the addresses and data in it, the time of each request and your IP address unless Tor is on.",
          }],
          storedLocally: ["This record of outbound requests: purpose, destination, request size and a content-free summary of each."],
        };
        const revoke = revokeRecords.get(scope);
        if (revoke) {
          read.mandates.push({
            subject: "revoke_allowance", action: scope, linked: true, problems: [], compared: false, differences: [],
            asked: [{ hash: "a1".repeat(32), intact: true, current: true, entry: {
              v: 1, kind: "asked", subject: "revoke_allowance", text: `You clicked Revoke to set the ${revoke.token} allowance of [SPENDER] to 0.`,
              constraints: { recipients: ["[SPENDER]"], amount: "0", asset: revoke.token, chain: 11155111 }, atMs: revoke.at,
            } }],
            approved: { hash: "b2".repeat(32), intact: true, entry: {
              v: 1, kind: "approved", subject: "revoke_allowance", action: scope, binds: ["a1".repeat(32)], riskHash: "c3".repeat(32),
              dialog: {
                title: "Revoke this allowance?", confirm: "Open wallet", cancel: "Cancel",
                message: [{ text: `Set the ${revoke.token} allowance of [SPENDER] to 0.` }, { text: "Token contract [TOKEN]" }, { text: "Spender [SPENDER]" }],
                detail: [{ text: "Network Sepolia from [OWNER]." }],
              },
              decision: "approved", atMs: revoke.at + 1000,
            } },
            signed: [{ hash: "d4".repeat(32), intact: true, entry: {
              v: 1, kind: "signed", subject: "revoke_allowance", action: scope, binds: ["b2".repeat(32)], payloadHash: "e5".repeat(32),
              calls: [{ target: `token:${revoke.token}`, valueWei: "0", dataHash: "f6".repeat(32), decoded: { kind: "erc20_approve", recipient: "[SPENDER]", amount: "0", asset: revoke.token } }],
              wallet: { status: "ok", txHash: "a7".repeat(32), chain: 11155111 }, atMs: revoke.at + 2000,
            } }],
          });
          read.handles.push({ handle: "[OWNER]", value: revoke.owner }, { handle: "[SPENDER]", value: revoke.spender }, { handle: "[TOKEN]", value: revoke.tokenAddress });
          read.storedLocally.push("What you asked, what you approved and what was signed for this action, linked by hash, with addresses as handles.");
        }
        return read;
      }
      const conv = st.convs.find((c) => c.messages.some((m) => m.turnId === scope));
      if (!conv) {
        throw new MockError("not_found", "Nothing is recorded under this id.");
      }
      const model = modelById(conv.view.originalConnectionId ?? "");
      const hosted = model?.isHosted ?? false;
      const cls = model?.forwardsRemote ? "forwarding" : hosted ? "remote" : "local";
      const at = conv.messages.find((m) => m.turnId === scope)?.createdAtMs ?? now();
      const record: ActionRecord = {
        scope,
        proposed: { turn: { conversationId: conv.view.id, state: "answered", steps: MOCK_TURN_STEPS } },
        mandates: [],
        handles: [],
        reachedExternal: [{
          purpose: "model", destination: model?.safeOrigin ?? "http://127.0.0.1:8080", class: cls,
          attempts: 1, requestBytes: 6120, outcomes: { ok: 1 }, firstAtMs: at, lastAtMs: at,
          summary: { messages: 2, tools: 3, handles: { MY_WALLET: 1 }, rawAddresses: 0, rawHex64: 0 },
          sees: modelSees[cls],
        }],
        public: [],
        storedLocally: [
          "Your message as you typed it and its screened form, and the assistant reply.",
          "Each model step and tool call of this turn, with the arguments and results the model saw.",
          "This record of outbound requests: purpose, destination, request size and a content-free summary of each.",
          "The app stores these rows unencrypted in its own data folder.",
        ],
      };
      const mandate = params.get("record");
      if (mandate === "mandate" || mandate === "broken") {
        const recipient = "0x2222222222222222222222222222222222222222";
        record.mandates.push({
          subject: "payment", action: "rev_mock", linked: true, problems: [], compared: true, differences: [],
          asked: [{ hash: "a1".repeat(32), intact: true, current: true, entry: {
            v: 1, kind: "asked", subject: "payment", turn: scope, message: 1, text: "send 1.5 USDC to [ADDR_2]", intent: "0f".repeat(32),
            constraints: { recipients: ["[ADDR_2]"], amount: "1.5", asset: "USDC", chain: 31337, mode: "send" }, atMs: at,
          } }],
          approved: { hash: "b2".repeat(32), intact: true, entry: {
            v: 1, kind: "approved", subject: "payment", action: "rev_mock", binds: ["a1".repeat(32)], riskHash: "c3".repeat(32),
            dialog: {
              title: "Open wallet approval?", confirm: "Open wallet", cancel: "Cancel",
              message: [{ text: "1.5 USDC to [ADDR_2]", turn: scope }, { text: "Quoted maximum network fee 0.000105 ETH. Check the final fee in your wallet." }],
              detail: [{ text: "Network Anvil from [MY_WALLET].", turn: scope }],
            },
            decision: "approved", atMs: at + 1000,
          } },
          signed: [{ hash: "d4".repeat(32), intact: true, entry: {
            v: 1, kind: "signed", subject: "payment", action: "rev_mock", binds: ["b2".repeat(32)], payloadHash: "e5".repeat(32),
            calls: [{ turn: scope, target: "token:USDC", valueWei: "0", dataHash: "f6".repeat(32), decoded: { kind: "erc20_transfer", recipient: "[ADDR_2]", amount: "1.5", asset: "USDC" } }],
            wallet: { status: "ok", txHash: "a7".repeat(32), chain: 31337 }, atMs: at + 2000,
          } }],
        });
        record.handles.push({ handle: "[ADDR_2]", value: recipient, turn: scope });
        if (st.wallet.address) {
          record.handles.push({ handle: "[MY_WALLET]", value: st.wallet.address, turn: scope });
        }
        const last = record.mandates[0];
        if (mandate === "broken" && last) {
          last.linked = false;
          last.problems = ["The signed entry does not link to the approval above."];
          last.differences = ["amount"];
        }
        record.storedLocally.splice(2, 0, "What you asked, what you approved and what was signed for this action, linked by hash, with addresses as handles.");
      }
      return record;
    },
    // The trace of a chat turn: the steps of MOCK_TURN_STEPS on one time scale, with what
    // the model received for the user message, shown as typed because it holds no private value.
    GetTurnTrace: (p): TurnTraceResponse => {
      const turnId = String(p.turnId ?? "");
      const conv = st.convs.find((c) => c.messages.some((m) => m.turnId === turnId));
      const user = conv?.messages.find((m) => m.turnId === turnId && m.role === "user");
      if (!conv || !user) {
        throw new MockError("not_found", "No turn is recorded under this id.");
      }
      const model = modelById(conv.view.originalConnectionId ?? "");
      const hosted = model?.isHosted ?? false;
      const at = user.createdAtMs;
      return {
        trace: {
          schema_version: 1, kind: "turn_trace", content: "model_view",
          turn: {
            id: turnId, conversation_id: conv.view.id, turn_seq: user.seq, state: "answered", outcome_code: "", created_at_ms: at, wall_ms: 4720,
            trigger_kind: "user", privacy_mode: hosted ? "hosted_strict" : "local_standard", profile_name: hosted ? "hosted_native" : "local_native",
            build_revision: "", explain_only: false, stream: true, budgets: { max_model_steps: 8, max_tool_calls: 12, max_calls_per_step: 4 },
            ingress_ms: 3, screen_ms: 18, probe_count_end: 0, diagnostics: true,
          },
          config: {
            config_hash: "3f9a1c2b7d04e6f8a9b0c1d2e3f405162738495a6b7c8d9e0f1a2b3c4d5e6f70",
            model_id: model?.modelId ?? LOCAL_MODEL, wire: "native", verified: true, tools: 11,
          },
          totals: {
            model_steps: 2, tool_calls: 2, prompt_tokens: 6680, output_tokens: 486, cache_read_tokens: 5888, prefix_reused_bytes: 13240,
            request_bytes: 28260, prefix_reuse_ratio: 0.4685, retries: 1, detector_ms: 12, rpc_ms: 640, ens_ms: 0, sim_ms: 0, web_ms: 0, model_ms: 3790,
          },
          steps: mockTraceSteps,
          egress: [
            { purpose: "model", class: model?.forwardsRemote ? "forwarding" : hosted ? "remote" : "local", attempts: 3, request_bytes: 41500, outcomes: { ok: 2, failed: 1 }, raw_value_count: 0 },
            { purpose: "rpc", class: "remote", attempts: 3, request_bytes: 912, outcomes: { ok: 3 }, raw_value_count: null },
            { purpose: "detect", class: "local", attempts: 2, request_bytes: 1460, outcomes: { ok: 2 }, raw_value_count: null },
          ],
          mandates: { asked: 0, approved: 0, signed: 0 },
          diagnosis: {
            class: "provider",
            signals: [{ step: 1, tool: "", code: "retried", class: "provider" }, { step: 3, tool: "web_search", code: "search_not_first", class: "policy" }],
            first_failure_step: 1, recovery: "moved_on",
          },
          model_view: {
            user_text: user.text,
            environment: `[Environment]\ndate: ${new Date(at).toISOString().slice(0, 10)} (UTC)\nnetwork: Sepolia; assets: ETH, USDC\nwallet: [MY_WALLET]\ndrafts: none\nexplain only: off\nflags: none`,
          },
        },
        policyLines: mockPolicyLines,
      };
    },
    ExplainChainTransaction: (p) => ({ transactions: scenario === "contacts" ? [{hash:String(p.hash),from:"0x373b00000000000000000000000000000000dd9a",to:ADDRESS,amount:"43",asset:"USDC",status:"confirmed",block:6021490}] : [] }),
    GetChainHead: () => {
      if (scenario === "verity-chain-error") {
        throw new MockError("rpc_not_configured", "no RPC endpoint is configured");
      }
      return { chainId: scenario === "verity-anvil" ? 31337 : 11155111, blockNumber: 6_021_488 + headReads++, blockTimeUnix: Math.floor(now() / 1000), baseFeeWei: "22400000000" };
    },
    GetUIPreferences: () => ({ ...uiPrefs }),
    SetUIPreferences: (p) => {
      const theme = p.theme;
      const lastView = p.lastView;
      if (!uiThemes.includes(theme as string) || !uiViews.includes(lastView as string)) {
        throw new MockError("invalid_ui_preference", "unknown theme or view");
      }
      uiPrefs = { theme: theme as UIPreferences["theme"], lastView: lastView as UIPreferences["lastView"] };
      return { ...uiPrefs };
    },
    ListGrants: () => ({ grants: grantList, pending: pendingGrants.map((entry) => ({ ...entry })), supportedAssets: ["ETH", "USDC"], ...(grantList.length ? { recordId: rid("rec_") } : {}) }),
    TrackGrant: (p) => {
      const index = pendingGrants.findIndex((entry) => entry.operationId === p.operationId);
      if (index < 0) throw new MockError("not_found", "Grant request was not found.");
      pendingGrants.splice(index, 1);
      return { status: "verified" };
    },
    ApproveOrderBudget: () => ({ operationId: rid("op_"), kind: "sign_tx", matchingCode: "BDGT-0001", targetChainId: 11155111, expiresAtMs: now() + 120_000 }),
    // The "order-triggered" scenario has one order waiting to fill (the order-ready strip).
    ListOrders: () => ({
      orders: scenario === "order-triggered"
        ? [{ id: "ord-ready", kind: "limit", assetIn: "ETH", assetOut: "USDC", amountIn: "10000000000000000", decimalsIn: 18, priceBase: "ETH", priceQuote: "USDC",
            op: "gte", price: "3000", floor: "", periodS: 0, fillsTotal: 1, fillsDone: 0, nextAtMs: 0, expiresAtMs: now() + 3_600_000, state: "triggered", reason: "" }]
        : [],
    }),
    GetStakingPosition: () => ({
      eth: "316542562245829110", steth: "0", shares: "0", wsteth: "0", allowance: "0",
      stakeLimit: "150000000000000000000000", paused: false, stethPerWsteth: "1037717825760305089", block: 12219078, history: [],
    }),
    GetFlashStatus: () => ({ receiver: "0x1111111111111111111111111111111111111111", deployed: false, valid: false, block: 12223713, history: [] }),
    RequestFlashSetup: () => ({ operationId: rid("op_"), kind: "sign_tx", matchingCode: "123456", targetChainId: 11155111, expiresAtMs: now()+300000 }),
    FindFlashArb: () => ({ profitable: true, source: "uniswap", LoanFee: "500", Token: "USDC", Amount: "2000000000", QuoteMid: "47000000000000000", QuoteFinal: "2010000000", NetProfit: "10000000", LoanFeeTier: 0, BuyFee: 500, SellFee: 100, block: 12223713, message: "" }),
    RequestFlashArb: () => ({ operationId: rid("op_"), kind: "sign_tx", matchingCode: "123456", targetChainId: 11155111, expiresAtMs: now()+300000 }),
    GetBridgeTransfers: () => ({ transfers: [] }),
    RequestBridgeDeposit: () => ({ operationId: rid("op_"), kind: "sign_tx", matchingCode: "123456", targetChainId: 11155111, expiresAtMs: now()+300000 }),
    GetPositions: () => ({ chainId: 11155111, quote: "ETH", block: 12218052, skipped: 0, positions: [] }),
    RevokeGrant: async (p) => {
      const grant = grantList.find((g) => g.id === p.grantId);
      if (!grant) {
        throw new MockError("grant_not_found", "The grant was not found for this wallet and network.");
      }
      // Go refuses a pending revoke, but not a second call while the first dialog is open.
      console.info(`[mock] RevokeGrant ${grant.id}`);
      if (grant.status === "revoke_pending") {
        throw new MockError("grant_revoking", "A revoke of this grant is on its way. The grant cannot pay any more.");
      }
      const x402 = grant.kind === "x402";
      const terms = `${grant.amount} ${grant.asset} ${x402 ? "for x402 payments" : `to ${grant.recipients[0]}`}`;
      if (!(await confirm(x402 ? "Revoke this x402 budget?" : "Revoke this grant?", terms, "Network Sepolia.", "Open wallet"))) {
        throw new MockError("approval_declined", "Wallet approval was not opened.");
      }
      const op: WalletOperationInfo = { operationId: rid("op_"), kind: "disable_grant", matchingCode: code(), expiresAtMs: now() + 5 * MIN };
      st.wallet.activeOperation = op;
      grant.status = "revoke_pending";
      const actionId = rid("call_");
      grant.revokeActionId = actionId;
      settleRevoke(op, { id: actionId, kind: "disable_grant", grantId: grant.id }, {
        failed: () => {
          grant.status = "active";
          delete grant.revokeActionId;
        },
        landed: () => {
          grant.status = "revoked";
        },
      });
      return { operation: op, actionId };
    },
    ListAllowances: () => ({
      chainId: 11155111,
      account: st.wallet.address ?? ADDRESS,
      checkedAtBlock: 7_412_903,
      recordId: rid("rec_"),
      allowances: scenario === "allowances"
        ? allowanceRows.map((row) => ({ ...row }))
        : scenario === "allowances-unverified" || scenario === "allowances-provider"
          ? [{ ...allowanceRows[0] }, unverifiedAllowance]
          : [],
      // "allowances-unverified": the any-token scan (DA-146) found one unlisted token and has not reached block 0.
      // "allowances-provider" (DA-147): one token rate limited, the history search refused by the
      // provider, and the walk of the wallet's own transactions still running.
      walk: scenario === "allowances-provider" ? { transactions: 40, walked: 12, complete: false } : undefined,
      unverified: scenario === "allowances-unverified"
        ? { incomplete: true, scannedFromBlock: 7_362_904, checkedToBlock: 7_412_903 }
        : scenario === "allowances-provider"
          ? { incomplete: true, historyRefused: true, scannedFromBlock: 0, checkedToBlock: 0 }
        : { incomplete: false, scannedFromBlock: 0, checkedToBlock: 7_412_903 },
      tokens: scenario === "allowances-provider" ? [
        { token: "USDC", incomplete: true, scannedFromBlock: 0, checkedToBlock: 0, failure: "rate_limited" },
        { token: "WETH", incomplete: false, scannedFromBlock: 0, checkedToBlock: 7_412_903 },
      ] : [
        { token: "USDC", incomplete: false, scannedFromBlock: 0, checkedToBlock: 7_412_903 },
        { token: "WETH", incomplete: scenario === "allowances", scannedFromBlock: scenario === "allowances" ? 7_362_904 : 0, checkedToBlock: 7_412_903 },
        // A scan that reached the first block earlier, with newer blocks still to check.
        { token: "DAI", incomplete: scenario === "allowances", scannedFromBlock: 0, checkedToBlock: scenario === "allowances" ? 7_400_000 : 7_412_903 },
      ],
    }),
    RevokeAllowance: async (p) => {
      // ?revokeError=<code> answers with that refusal of internal/app/allowances.go.
      const forced = params.get("revokeError");
      if (forced) {
        throw new MockError(forced, allowanceRefusals[forced] ?? "The revoke was refused.");
      }
      const row = allowanceRows.find((r) => r.tokenAddress === p.token && r.spender === p.spender);
      if (!row) {
        throw new MockError("allowance_not_listed", "Check who can spend your tokens again, then revoke an allowance from that list.");
      }
      if (row.revokePending) {
        throw new MockError("allowance_revoking", "A revoke of this allowance is on its way.");
      }
      if (!(await confirm("Revoke this allowance?", `Set the ${row.token} allowance of ${row.spenderName || "an unnamed spender"} to 0.`, "Network Sepolia.", "Open wallet"))) {
        throw new MockError("approval_declined", "Wallet approval was not opened.");
      }
      const op: WalletOperationInfo = { operationId: rid("op_"), kind: "sign_call", matchingCode: code(), expiresAtMs: now() + 5 * MIN };
      st.wallet.activeOperation = op;
      row.revokePending = true;
      const actionId = rid("call_");
      row.revokeActionId = actionId;
      revokeRecords.set(actionId, { token: row.token, tokenAddress: row.tokenAddress, spender: row.spender, owner: st.wallet.address ?? ADDRESS, at: now() });
      settleRevoke(op, { id: actionId, kind: "revoke_allowance" }, {
        failed: () => {
          row.revokePending = false;
        },
        landed: () => {
          allowanceRows.splice(allowanceRows.indexOf(row), 1);
        },
      });
      return { operation: op, actionId };
    },
    ContinueCallSequence: async (p) => {
      if (p.id !== "call_seq2" || scenario !== "sequence-paused") {
        throw new MockError("sequence_not_found", "These calls are not known to the app.");
      }
      if (!(await confirm("Continue sending these calls one at a time?", "Your wallet cannot send these together. They will go one at a time. If one fails, the ones before it stay done.", "The call before it is on chain. Call 2 of 2 opens your wallet.", "Continue"))) {
        throw new MockError("approval_declined", "Wallet approval was not opened.");
      }
      st.wallet.activeOperation = { operationId: rid("op_"), kind: "sign_call", matchingCode: code(), expiresAtMs: now() + 5 * MIN };
      return {};
    },
    CancelCallSequence: (p) => {
      if (p.id !== "call_seq2" || scenario !== "sequence-paused") {
        throw new MockError("sequence_not_found", "These calls are not known to the app.");
      }
      window.setTimeout(() => emit({
        kind: "call.sequence_stopped", payload: { sequenceId: "call_seq2", reason: "cancelled", leftover: sequencePausedLeftover() },
      }), 50);
      return {};
    },
    GetAccountSafety: async () => {
      const unknown = "0xBAD0000000000000000000000000000000000001";
      const account = st.wallet.address ?? ADDRESS;
      // The "delegated-unknown" delegation is on the seeded account only. ?safetyMs slows the
      // read of any other account.
      const delegated = scenario === "delegated-unknown" && account === ADDRESS;
      if (account !== ADDRESS) {
        await sleep(Number(params.get("safetyMs") ?? 0));
      }
      return {
        chainId: 11155111,
        account,
        checkedAtBlock: 7_412_903,
        delegateKnown: false,
        contractCode: false,
        warnings: delegated ? ["unknown_delegate"] : [],
        recordId: rid("rec_"),
        ...(delegated ? { delegate: unknown } : {}),
      };
    },
    ListX402Payments: () => ({ payments: [], consents: [] }),
    RemoveX402Consent: () => ({}),
    GetWalletBrowserTor: () => ({ ...walletBrowserTor }),
    SetWalletBrowserTor: (p) => {
      walletBrowserTor.enabled = p.enabled === true;
      return { ...walletBrowserTor };
    },
    GetWalletRPC: () => ({ url: "http://127.0.0.1:42871/rpc/11155111/" + "ab".repeat(32), scope: "wallet_relay" }),
    RailgunHistory: () => ({
      items: [
        {
          txid: "0x" + "ab".repeat(32),
          blockNumber: 7_000_000,
          timestampMs: Date.now() - 3_600_000,
          category: "shield",
          amounts: [{ kind: "receive", asset: "WETH", token: "0xfFf9976782d46CC05630D1f6eBAb18b2324d6B14", amount: "0.00975", listed: true, decimals: 18, poiValid: true }],
        },
      ],
    }),
    GetRailgunWallet: () => {
      if (scenario === "railgun-sync" && !railgun.scanComplete) {
        // The background engine scans 30% more on each read, then the scan completes.
        Object.assign(railgun, { enabled: true, exists: true, backedUp: true });
        railgun.operation ??= { kind: "shield", state: "failed", asset: "USDC", amount: "10", startedAtMs: now(), updatedAtMs: now(), endedAtMs: now(), message: "The wallet did not send it. Nothing was sent." };
        const percent = Math.min(100, (railgun.engine?.percent ?? 10) + 30);
        railgun.engine = { running: true, syncing: percent < 100, percent, detail: `Scanning Railgun history, ${percent}%` };
        if (percent >= 100) Object.assign(railgun, { synced: true, scanComplete: true, scanPercent: 100, syncedAtMs: Date.now() });
      }
      return { ...railgun };
    },
    CreateRailgunWallet: () => {
      Object.assign(railgun, { exists: true, backedUp: true });
      return { ...railgun };
    },
    ShowRailgunRecoveryPhrase: () => ({ ...railgun }),
    GetRailgunSettings: () => ({ ...railgun.settings }),
    SetRailgunEnabled: (p) => {
      railgun.enabled = p.enabled === true;
      return { ...railgun };
    },
    SetRailgunSettings: (p) => {
      railgun.settings = { poiUrl: String(p.poiUrl ?? "").trim(), indexerEnabled: p.indexerEnabled === true };
      return { ...railgun.settings };
    },
    RailgunSync: () => {
      if (!railgun.exists) throw new MockError("railgun_no_wallet", "Create a private wallet first.");
      Object.assign(railgun, {
        synced: true, syncedAtMs: Date.now(), scanComplete: true, scanPercent: 100,
        zkAddress: "0zk1qy9up60yxgcgpr55l0265f2z5qatklly50c2nncgpjz6wkcynqu22unpd9kx0h6c5aqtk9h699e7guzkt6529ur9wf87ktj86407pzdjygsjteyfzxcruyvk5x2",
        balances: [{ asset: "WETH", spendable: "0", total: "0" }, { asset: "USDC", spendable: "0", total: "0" }],
      });
      return { operation: mockOperation("railgun") };
    },
    RailgunShield: (p) => {
      if (!railgun.synced) throw new MockError("railgun_sync_first", "Sync the private wallet once before you shield or transfer.");
      // As Go reports it once the wallet sent the shield (internal/app/railgun_progress.go).
      // An earlier one still followed stays listed (DA-81).
      if (railgun.operation) railgun.others = [railgun.operation, ...(railgun.others ?? [])];
      railgun.operation = {
        kind: "shield", state: "sent", asset: String(p.asset ?? ""), amount: String(p.amount ?? ""), startedAtMs: Date.now(), updatedAtMs: Date.now(),
        txHash: "0x" + "cd".repeat(32), message: "Sent. Waiting for it to be mined on Sepolia.",
      };
      return { operation: mockOperation("railgun") };
    },
    RailgunTransfer: () => {
      if (!railgun.settings.poiUrl || !railgun.settings.indexerEnabled) {
        throw new MockError("railgun_settings_required", "Private transfers need a Proof of Innocence aggregator and the Railgun indexer. Set both in the private wallet settings.");
      }
      return { operation: mockOperation("railgun") };
    },
    GetExecutionConfig: () => executionView(),
    // Same rule as internal/app/payments.go: only the fallback and the search address are written.
    SetExecutionConfig: async (p) => {
      if (p.allowRpcSimulationFallback !== true && services.find((s) => s.service === "sim")?.mode === "off") {
        throw new MockError("simulator_required", "Payments are always checked before you sign. Choose the simulator that comes with the app or your own first.");
      }
      if (p.allowRpcSimulationFallback === true && !executionConfig.allowRpcSimulationFallback) {
        await approveDowngrade("Let your network provider check payments?", "Your network provider checks payments that this Mac does not. The provider then sees each payment before you approve it.");
      }
      executionConfig = {
        ...executionConfig,
        allowRpcSimulationFallback: p.allowRpcSimulationFallback === true,
        searchUrl: String(p.searchUrl ?? "").trim(),
      };
      return executionView();
    },
    GetWalletState: () => {
      // ?outcome=<kind>:<status>[:<errorCode>] posts one wallet.result, as RecordWalletAction
      // does after the bridge page answers an operation of that kind.
      const outcome = params.get("outcome");
      if (outcome && !outcomeNoticed) {
        outcomeNoticed = true;
        const [kind, status, errorCode] = outcome.split(":");
        window.setTimeout(() => emit({
          kind: "wallet.result",
          payload: { operationId: "op_outcome", kind, status, providerName: "MetaMask", ...(errorCode ? { errorCode } : {}) },
        }), 200);
      }
      // The "sequence-stopped" scenario: calls sent one at a time stopped after the
      // approval, so the Uniswap v3 allowance of USDC is left open.
      if (scenario === "sequence-paused" && !sequencePauseNoticed) {
        sequencePauseNoticed = true;
        window.setTimeout(() => emit({
          kind: "call.sequence_paused",
          payload: { sequenceId: "call_seq2", step: 2, steps: 2, stepKind: "uniswap_v3_exact_in", reason: "fees_rose", leftover: sequencePausedLeftover() },
        }), 200);
      }
      if (scenario === "sequence-stopped" && !sequenceStopNoticed) {
        sequenceStopNoticed = true;
        const left = allowanceRows[0]!;
        window.setTimeout(() => emit({
          kind: "call.sequence_stopped",
          payload: {
            sequenceId: "call_seq1", reason: "the wallet did not send step 2",
            leftover: { chainId: 11155111, token: left.tokenAddress, tokenSymbol: left.token, spender: left.spender, spenderName: left.spenderName },
          },
        }), 200);
      }
      return { ...st.wallet };
    },
    ConnectWallet: () => ({ operation: startOperation("connect") }),
    SwitchWalletNetwork: (p) => {
      const chainId = Number(p.chainId);
      if (chainId === 1) {
        throw new MockError("mainnet_refused", "Ethereum mainnet (chain 1) is refused; switch only to Sepolia or Anvil");
      }
      return { operation: startOperation("switch", chainId) };
    },
    CancelWalletOperation: () => {
      delete st.wallet.activeOperation;
      if (st.opTimer) {
        window.clearTimeout(st.opTimer);
      }
      return { canceled: true };
    },
    GetPrivacyDetector: () => detectorView(),
    // Pairing applies only to a detector the user runs (task 26). Port 0 is the saved port, and the
    // detector answers only there, as in Go.
    PairPrivacyDetector: async (p) => {
      const detector = services.find((s) => s.service === "detector");
      if (detector?.mode !== "own") {
        throw new MockError("detector_not_own", "Pairing applies only to a detector you run yourself.");
      }
      const port = Number(p.port ?? 0) || devDetector.port;
      console.info(`[${DEV_MOCK_MARKER}] pair port ${port}`);
      if (!(await confirm("Pair the privacy detector", "Paste the pairing token of your own detector. Access Layer stores it in the macOS Keychain.", "Dev backend: no token is read.", "Pair"))) {
        throw new MockError("canceled", "Pairing canceled. Nothing was stored.");
      }
      if (port !== devDetector.port) {
        throw new MockError("detector_failed", "Privacy protection is not running, so nothing was sent. Check it in Settings, under Privacy, then try again.");
      }
      devDetector = { ...devDetector, localChats: true, paired: true };
      settleService(detector);
      return detectorView();
    },
    SetDetectorLocalChats: async (p) => {
      const localChats = p.localChats === true;
      if (!localChats && devDetector.localChats) {
        await approveDowngrade("Stop checking chats with models on this Mac?", "Names and other private details in chats with models on this Mac then reach the model unchanged.");
      }
      devDetector = { ...devDetector, localChats };
      return currentStatus();
    },
    ListContacts: () => ({ contacts: devContacts }),
    GetMemory: () => memoryView(),
    SetPreferences: (p) => {
      // As in Go: check every named field first, then write them together; a request that
      // names none changes nothing, source included.
      const next = { ...devPreferences };
      let changed = false;
      if (typeof p.defaultAsset === "string") {
        const value = p.defaultAsset.trim();
        const match = devAssetChoices.find((a) => a.toLowerCase() === value.toLowerCase());
        if (value !== "" && !match) {
          throw new MockError("invalid_preference", "Choose a default asset from the list.");
        }
        next.defaultAsset = match ?? "";
        changed = true;
      }
      if (typeof p.replyLength === "string") {
        const value = p.replyLength.trim().toLowerCase();
        if (value !== "" && value !== "short" && value !== "normal") {
          throw new MockError("invalid_preference", "Choose short or normal replies.");
        }
        next.replyLength = value;
        changed = true;
      }
      const assets = { ...devContactAssets };
      for (const [id, raw] of Object.entries(p.contactAssets ?? {})) {
        if (!devContacts.some((c) => c.id === id)) {
          throw new MockError("contact_not_found", "That contact is no longer saved.");
        }
        const value = String(raw).trim();
        const match = devAssetChoices.find((a) => a.toLowerCase() === value.toLowerCase());
        if (value !== "" && !match) {
          throw new MockError("invalid_preference", "Choose the contact's asset from the list.");
        }
        if (match) {
          assets[id] = match;
        } else {
          delete assets[id];
        }
      }
      const addressAssets = { ...devAddressAssets };
      for (const [rawAddress, rawAsset] of Object.entries(p.addressAssets ?? {})) {
        const address = rawAddress.trim();
        if (!/^0x[0-9a-fA-F]{40}$/.test(address)) {
          throw new MockError("invalid_address", "That address is not valid.");
        }
        const value = String(rawAsset).trim();
        const match = devAssetChoices.find((a) => a.toLowerCase() === value.toLowerCase());
        if (value !== "" && !match) {
          throw new MockError("invalid_preference", "Choose the address's asset from the list.");
        }
        const key = Object.keys(addressAssets).find((a) => a.toLowerCase() === address.toLowerCase()) ?? address;
        if (match) addressAssets[key] = match;
        else delete addressAssets[key];
      }
      if (changed) {
        devPreferences = { ...next, source: "settings" };
      }
      devContactAssets = assets;
      devAddressAssets = addressAssets;
      return memoryView();
    },
    ForgetMemory: async () => {
      if (!(await confirm("Forget saved preferences?", "Verity will stop using your default asset, reply length and the payment assets of contacts and addresses in chats.", "Saved contacts and payment history are not affected.", "Forget", true))) {
        throw new MockError("canceled", "Nothing was forgotten.");
      }
      devPreferences = { defaultAsset: "", replyLength: "", source: "" };
      devContactAssets = {};
      devAddressAssets = {};
      return memoryView();
    },
    // Matches Go: one line of text, 1 to 280 characters, no duplicate ignoring case, at most 20.
    AddMemoryNote: async (p) => {
      const text = String(p.text ?? "").trim().split(/\s+/).join(" ");
      if (text === "" || [...text].length > 280) {
        throw new MockError("invalid_note", "Type a note of 1 to 280 characters.");
      }
      if (devMemoryNotes.some((n) => n.text.toLowerCase() === text.toLowerCase())) {
        throw new MockError("note_exists", "A saved note already says this.");
      }
      if (devMemoryNotes.length >= 20) {
        throw new MockError("memory_notes_full", "Memory holds 20 notes. Delete one first.");
      }
      devMemoryNotes = [...devMemoryNotes, { id: devNextNoteId++, text, source: "settings", createdAtMs: Date.now() }];
      return memoryView();
    },
    DeleteMemoryNote: async (p) => {
      devMemoryNotes = devMemoryNotes.filter((n) => n.id !== Number(p.id));
      return memoryView();
    },
    AddContact: async (p) => {
      const label = String(p.label ?? "").trim();
      const address = String(p.address ?? "").trim();
      if (!label || !/^0x[0-9a-fA-F]{40}$/.test(address)) {
        throw new MockError("invalid_params", "Enter a name and a full Ethereum address.");
      }
      const twin = devContacts.find((c) => looksLike(c.address, address));
      if (twin) {
        throw new MockError("lookalike_contact", `This address looks like the saved contact ${twin.label} but differs. Check it against a source you trust.`);
      }
      if (!(await confirm("Save contact?", `${label} will receive payments at ${address}`, "Check every character of the address against a source you trust.", "Save contact"))) {
        throw new MockError("canceled", "Contact not saved.");
      }
      devContacts = [...devContacts, { id: String(Date.now()), label, address, source: "settings", note: String(p.note ?? ""), favourite: !!p.favourite }];
      return { contacts: devContacts };
    },
    UpdateContact: async (p) => {
      const existing = devContacts.find((c) => c.id === p.id);
      if (!existing) throw new MockError("not_found", "Contact not found.");
      const label = String(p.label ?? "").trim(), raw = String(p.address ?? "").trim();
      const named = devContacts.find((c) => c.ens === raw);
      const address = named?.address ?? raw;
      if (!label || !/^0x[0-9a-fA-F]{40}$/.test(address)) throw new MockError("invalid_params", "Enter a name and a full Ethereum address.");
      if (devContacts.some((c) => c.id !== p.id && c.address.toLowerCase() === address.toLowerCase())) throw new MockError("contact_exists", "This address is already a saved contact.");
      if ((label !== existing.label || address !== existing.address) && !(await confirm("Save contact?", `${label} will receive payments at ${address}`, "Check every character of the address against a source you trust.", "Save contact"))) throw new MockError("canceled", "Contact not saved.");
      devContacts = devContacts.map((c) => c.id === p.id ? { ...c, label, address, note: String(p.note ?? "").trim(), favourite: !!p.favourite, ens: named?.ens ?? (address === c.address ? c.ens ?? "" : "") } : c);
      return { contacts: devContacts };
    },
    CreatePaymentRequest: (p) => {
      if (!st.wallet.address) throw new MockError("wallet_required", "Connect a wallet first.");
      const raw = String(p.amount ?? "");
      const asset = String(p.asset ?? "");
      const decimals = asset === "ETH" ? 18 : asset === "USDC" ? 6 : -1;
      const parts = raw.split(".");
      if (decimals < 0 || !/^\d+(\.\d+)?$/.test(raw) || (parts[1]?.length ?? 0) > decimals) throw new MockError("invalid_amount", "Enter a positive amount within the token's precision.");
      const amount = BigInt(parts[0]! + (parts[1] ?? "").padEnd(decimals, "0"));
      if (amount <= 0n) throw new MockError("invalid_amount", "Enter a positive amount within the token's precision.");
      return { url: asset === "ETH" ? `ethereum:${st.wallet.address}@11155111?value=${amount}` : `ethereum:0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238@11155111/transfer?address=${st.wallet.address}&uint256=${amount}` };
    },
    DeleteContact: (p) => {
      devContacts = devContacts.filter((c) => c.id !== p.id);
      return { contacts: devContacts };
    },
    ForgetWallet: () => {
      delete st.wallet.activeOperation;
      st.wallet = walletWithoutAddress(st.wallet);
      emit({ kind: "wallet.updated" });
      return {
        forgotten: true,
        extensionGuidance:
          "Access Layer forgot the saved wallet address locally. To revoke site permissions inside your browser wallet (for example MetaMask), open Connected Sites and disconnect http://127.0.0.1:42871.",
      };
    },
    // Contract watcher (DA-99). Badge counts open warning and critical alerts; info alerts
    // never raise it. An acknowledging dialog appears only for an alert that holds a venue.
    ListWatchAlerts: (p) => {
      const openOnly = p.openOnly !== false;
      return { alerts: watchAlerts.filter((a) => !openOnly || !a.ackedMs) };
    },
    AckWatchAlert: async (p) => {
      const id = Number(p.id);
      const alert = watchAlerts.find((a) => a.id === id && !a.ackedMs);
      if (!alert) {
        throw new MockError("alert_not_found", "There is no open alert with that number.");
      }
      if (alert.holdVenue) {
        const ok = await confirm(
          "Acknowledge watcher alert?",
          `Alert ${alert.id} (${alert.severity})`,
          `${alert.message}\n\nAcknowledging allows new reviews for ${alert.holdVenue} again and accepts the contract's current code as its baseline.`,
          "Acknowledge and allow",
          true
        );
        if (!ok) {
          throw new MockError("canceled", "The alert was not acknowledged.");
        }
      }
      watchAlerts = watchAlerts.map((a) => (a.id === id ? { ...a, ackedMs: now() } : a));
      return { alerts: watchAlerts.filter((a) => !a.ackedMs) };
    },
    GetChatHints: () => ({ openAlert: "2", ownVaults: ["my-orion-vault"], openExpectations: ["1"], destination: "Arbitrum Sepolia" }),
    ListWatchActivity: (p): { activity: WatchActivityRow[]; usdQuote?: ActivityUSDQuote } => ({
      ...(p.withPrices && params.get("oracle") !== "unavailable" ? { usdQuote: { chainId: 11155111, asset: "ETH", priceUSD: "2345.67891234", feed: "0x694AA1769357215DE4FAC081bf1f309aDC325306", updatedAtMs: now() - 600_000, block: 6021490 } } : {}),
      activity: scenario === "contacts" ? [
        ...["43000000", "30600000000000000", "44500000000000000", "40500000000000000", "21000000", "51300000000000000", "33410000000000000000"].map((amount, i): WatchActivityRow => ({
          id: 100+i, chainId: 11155111, block: 6021490-i, txHash: "0x"+(i+10).toString(16).repeat(64).slice(0,64), logIndex: i, kind: i === 0 || i === 4 || i === 6 ? "token_received" : "tx_received",
          counterparty: "0x373b00000000000000000000000000000000dd9a", label: "Alice Chen", token: i === 0 || i === 4 ? "0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238" : "",
          symbol: i === 0 || i === 4 ? "USDC" : i === 6 ? "LINK" : "ETH", decimals: i === 0 || i === 4 ? 6 : 18, amount, ok: true, flag: "", createdMs: now()-(i+6)*60000,
        })),
      ] : [
        { id: 3, chainId: 11155111, block: 7_412_930, txHash: "0x" + "ab".repeat(32), logIndex: 4, kind: "token_received", counterparty: "0x1234000000000000000000000000000000005678",
          label: "", token: "0x00000000000000000000000000000000000000fa", symbol: "USDC", decimals: 6, amount: "1000000", ok: true, flag: "fake_token", createdMs: now() - 60_000 },
        { id: 2, chainId: 11155111, block: 7_412_920, txHash: "0x" + "cd".repeat(32), logIndex: -1, kind: "tx_sent", counterparty: "0xd011EE229E7459ba1ddd22631eF7bF528d424A14",
          label: "Morpho Blue", token: "", symbol: "ETH", decimals: 18, amount: "0", ok: true, flag: "", createdMs: now() - 120_000, feeWei: "21000000000000" },
        { id: 1, chainId: 11155111, block: 7_412_920, txHash: "0x" + "cd".repeat(32), logIndex: 2, kind: "token_sent", counterparty: "0xd011EE229E7459ba1ddd22631eF7bF528d424A14",
          label: "Morpho Blue", token: "0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238", symbol: "USDC", decimals: 6, amount: "5000000", ok: true, flag: "", createdMs: now() - 120_000 },
        { id: 4, chainId: 421614, block: 98_100_200, txHash: "0x" + "ef".repeat(32), logIndex: -1, kind: "tx_received", counterparty: "0x373b00000000000000000000000000000000dd9a",
          label: "", token: "", symbol: "ETH", decimals: 18, amount: "20000000000000000", ok: true, flag: "", createdMs: now() - 3_600_000 },
      ],
    }),
    GetMorpho: (): MorphoView => ({
      block: 7_412_930,
      markets: [
        { key: "weth-usdc", name: "WETH collateral, USDC loan, 86% LLTV", loanAsset: "USDC", collateralAsset: "WETH", supplyAssets: "15", borrowAssets: "3",
          liquidity: "12", utilizationPct: "20.00", borrowApyPct: "4.10", supplyApyPct: "0.82", lltvPct: "86", oraclePrice: "1624.05",
          supplied: "5", borrowed: "3", collateral: "0.01", healthFactor: "4.65", liquidationPrice: "348.83", maxBorrowMore: "10.96" },
      ],
      vaults: [
        { key: "optimex-usdc", name: "Optimex USDC Vault", address: "0x74E591d403Ac4D47d8F3fAe9bf77B271AA807FCA", asset: "USDC", totalAssets: "1851.12", apyPct: "0.00",
          feePct: "0.00", curator: "0x0000000000000000000000000000000000000000", timelockSec: 0, markets: 1, shares: "0", value: "0", canWithdraw: "0", version: 1, own: false },
        { key: "my-vault", name: "My Vault", address: "0x1111111111111111111111111111111111111111", asset: "USDC", totalAssets: "4", apyPct: "0.00",
          feePct: "5.00", curator: "0x0000000000000000000000000000000000000000", timelockSec: 0, markets: 2, shares: "4000000000000000000", value: "4", canWithdraw: "4",
          version: 1, own: true, allocations: [{ market: "weth-usdc", cap: "100", supplied: "4", inQueue: true }] },
      ],
      creatable: ["weth-usdc-77", "weth-usdc-91.5"],
    }),
    GetMorphoHistory: (): MorphoActionRow[] => [
      { operation: "op_m1", action: "supply", targetKey: "weth-usdc", target: "0xd011EE229E7459ba1ddd22631eF7bF528d424A14", asset: "USDC", amount: "5000000", status: "confirmed", hash: "0x" + "ab".repeat(32), createdMs: now() - 60_000 },
    ],
    GetMorphoLiquidations: (): MorphoLiquidationCandidate[] => [],
    RequestMorphoAction: async (): Promise<WalletOperationInfo> => {
      const ok = await confirm("Review Morpho action", "Lend 5 USDC in Morpho market weth-usdc, credited to your wallet.", "RPC-trusted simulation.", "Open wallet");
      if (!ok) throw new MockError("approval_declined", "The Morpho action was cancelled.");
      return { operationId: rid("op_"), kind: "send_batch", matchingCode: code(), expiresAtMs: now() + 5 * MIN };
    },
    RequestMorphoManage: async (): Promise<WalletOperationInfo> => {
      const ok = await confirm("Review Morpho action", "Create Morpho market weth-usdc-77.", "RPC-trusted simulation.", "Open wallet");
      if (!ok) throw new MockError("approval_declined", "The Morpho action was cancelled.");
      return { operationId: rid("op_"), kind: "sign_tx", matchingCode: code(), expiresAtMs: now() + 5 * MIN };
    },
    GetWatchStatus: (): WatchStatusView => {
      const open = watchAlerts.filter((a) => !a.ackedMs);
      return {
        running: true,
        lastPassMs: now() - 12_000,
        chains: [
          {
            chainId: 11155111, name: "Ethereum Sepolia", state: "up to date", mode: "websocket",
            head: 7_412_930, intervalSec: 30, checkedMs: now() - 12_000,
          },
        ],
        openAlerts: open.length,
        badge: open.filter((a) => a.severity !== "info").length,
        heldVenues: [...new Set(open.flatMap((a) => (a.holdVenue ? [a.holdVenue] : [])))].sort(),
      };
    },
    SetWatchAddress: (p) => {
      const raw = String(p.address ?? "").trim();
      if (!/^0x[0-9a-fA-F]{40}$/.test(raw)) {
        throw new MockError("invalid_address", "enter a valid 0x-prefixed 40-hex-character Ethereum address");
      }
      const mixed = /[a-f]/.test(raw.slice(2)) && /[A-F]/.test(raw.slice(2));
      if (mixed && raw !== ADDRESS) {
        throw new MockError("invalid_checksum", "address has invalid mixed-case EIP-55 checksum");
      }
      delete st.wallet.activeOperation;
      // The mock cannot compute Keccak-256; it returns the known checksummed sample for any valid input.
      st.wallet = { ...st.wallet, connected: true, source: "watch_only", address: raw.toLowerCase() === ADDRESS.toLowerCase() ? ADDRESS : raw, updatedAtMs: now() };
      delete st.wallet.reportedChainId;
      delete st.wallet.reportedChainName;
      emit({ kind: "wallet.updated" });
      return { wallet: { ...st.wallet } };
    },
    ReadBalance: () => {
      if (scenario === "balance") {
        return {
          balance: {
            address: ADDRESS,
            chainId: 11155111,
            wei: "482100000000000000",
            formattedEth: "0.4821",
            blockNumber: 7_412_903,
            blockHash: "0x",
            blockTimeUnix: Math.floor(now() / 1000) - 14,
            headerAgeSec: 14,
            profileLabel: "Sepolia RPC",
            safeOrigin: "https://ethereum-sepolia.example.org",
            sourceLabel: "RPC-reported",
          },
        };
      }
      if (scenario === "balance-no-rpc") {
        throw new MockError("rpc_not_configured", "no active RPC profile");
      }
      throw new MockError("chain_reader_unavailable", "chain reader is not available in this build phase");
    },

    OpenExternalLink: async (p) => {
      const url = String(p.url ?? "");
      let canonical = "";
      try {
        const u = new URL(url);
        if (u.protocol !== "https:") {
          throw new MockError("invalid_url", "only HTTPS external links are permitted");
        }
        canonical = u.toString();
      } catch (e) {
        if (e instanceof MockError) {
          throw e;
        }
        throw new MockError("invalid_url", "malformed external URL");
      }
      const ok = await confirm("Open External Link", "Open this HTTPS link in your system default browser?", `Canonical URL:\n${canonical}`, "Open Link");
      return { opened: ok, canonicalUrl: canonical };
    },
    CancelOpenRouterOAuth: () => ({ canceled: true }),
    CancelChatGPTSignIn: () => ({ canceled: true }),
    StartChatGPTSignIn: () => ({
      started: true,
      state: "mock_chatgpt_state",
      expiresAtMs: now() + 600_000,
      authorizeUrl: "https://auth.openai.com/api/accounts/authorize?client_id=dynamic_agent_client&state=mock_chatgpt_state",
    }),
    PollChatGPTSignIn: () => ({
      confirmed: true,
      secretDraftId: `sec_${Math.random().toString(36).slice(2, 10)}`,
      kind: "model_api_key",
      hasSecret: true,
      expiresAtMs: now() + 600_000,
    }),
    StartOpenRouterOAuth: () => ({ started: true, state: "mock_oauth_state", expiresAtMs: now() + 300_000 }),
    PollOpenRouterOAuth: () => ({
      confirmed: true,
      secretDraftId: `sec_${Math.random().toString(36).slice(2, 10)}`,
      kind: "model_api_key",
      hasSecret: true,
      expiresAtMs: now() + 300_000,
    }),
  };

  return {
    async postMessage(payload: string): Promise<unknown> {
      const env = JSON.parse(payload) as { method: string; params?: Record<string, unknown> };
      calls.push(env.method);
      await sleep(baseLatency * (0.6 + Math.random() * 0.8));
      const h = handlers[env.method];
      if (!h) {
        return JSON.stringify({ ok: false, error: { code: "unknown_method", message: "method is not allowed" } });
      }
      try {
        const result = await h(env.params ?? {});
        return JSON.stringify({ ok: true, result });
      } catch (e) {
        if (e instanceof MockError) {
          return JSON.stringify({ ok: false, error: { code: e.code, message: e.message } });
        }
        console.error(e);
        return JSON.stringify({ ok: false, error: { code: "internal_error", message: "an internal error occurred" } });
      }
    },
  };
}
