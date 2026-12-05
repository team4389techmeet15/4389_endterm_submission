# Verity Desktop Architecture and Product Specification

**Status.** The approved desktop decisions are [DA-00 through DA-20 and the `Approved` carried `A-*` entries](../decisions.md).
Build instructions, local helpers, and verification commands live in [docs/setup.md](../setup.md).
The [requirements](../requirements.md) record the competition problem statement baseline.
Earlier daemon-era specs remain in git history on `origin/access-layer-v2` (`0c13cb5`).

## 1. Product and Scope

**Decision DA-00.**
Verity is a local-first, non-custodial macOS desktop application with one window for setup, settings, chat, wallet state, payment review, transaction lookup, receipts, and delegated grants.
The single desktop process hosts the Go core (`module accesslayer`) in-process and packages locally as `build/AccessLayer.app` (`org.accesslayer.desktop`).
A browser opens only for the fixed loopback wallet bridge (`127.0.0.1:42871`, in the user-selected installed browser) and for validated HTTPS external links (in the system default browser after native confirmation).
The team operates no required runtime service.
A user can run the full stack with a local model (`llama-server`) and local Anvil or their own Sepolia RPC.

| Capability | Implemented Desktop Contract (Repository Fact) |
| --- | --- |
| Platform | macOS 14.0+ `arm64` source build and locally ad-hoc signed `.app` bundle; Windows/Linux shell seams preserved (`DA-02`, `DA-18`, `DA-20`) |
| Desktop shell | Thin native AppKit + locked `WKWebView` host in `cmd/desktop` (no Wails), packaged under minimal macOS App Sandbox entitlements (`DA-02`, `DA-04`, `DA-20`) |
| Setup & Settings | Shared Model, Network, Wallet, Browser, and Execution settings editors; native `NSSecureTextField` entry; two-step native confirmations (`DA-06`) |
| Chat & grounded turns | Saved SQLite conversations, local streaming (`llama-server`), hosted API-key endpoints (OpenRouter et al.), Stop, bounded Go tool loop (`internal/turn`), `DA-11` destination pinning and read-only freeze |
| Privacy & screening | Zero-network secret and 64-hex blocking (`internal/privacy/secret`, `internal/privacy/guard`), sequential trust-scoped handle vaulting (`internal/privacy/vault`, `internal/privacy/screen`, `internal/privacy/thread`), web-taint lock stripping payment action tools (`DA-16`) |
| Web2 lookup | Optional SearXNG search and HTTPS page fetch through `internal/urlgate` (phishing/lookalike non-remember) and `internal/web` (hidden-DOM stripping) with pre-send approval (`DA-12`) |
| Networks & assets | Sepolia (`11155111`: `ETH`, `USDC`, `WETH`, `LINK`) and local Anvil (`31337`: `ETH` and the mainnet tokens `WETH`, `USDC`, `DAI`, `USDT`, `WBTC`, `stETH`, `wstETH`, `rETH` for a mainnet copy; `internal/chain/registry/tokens/`). These mainnet tokens are not deployed on a plain local Anvil. They need mainnet-copy mode (`docs/design/chain.md`, section 5.14). Mainnet (`1`) is hard-refused; EIP-1898 canonical hash-pinned reads and Helios loopback Sepolia light-client profile (`DA-13`) |
| Simulation & execution | Intent modes (`explain < prepare < send`), independent calldata decode (`internal/chain/decode`), separate local Anvil fork simulation via `internal/chain/relay` (`127.0.0.1:42872`), optional `eth_simulateV1` fallback (`RPC_TRUSTED_SIMULATION`), fail-closed when unavailable, contract-recipient `riskHash` gate, local-only private notes, canonical receipt tracking with wallet fee-edit settlement (`FeeEdited`) (`A-10`, `A-13`) |
| Wallet bridge & grants | Fixed `127.0.0.1:42871` loopback bridge (`internal/walletbridge`) with EIP-6963 Connect, Switch (`4902` guided), `eth_sendTransaction`, atomic EIP-5792 `wallet_sendCalls`, ERC-7715 `wallet_requestExecutionPermissions`, EIP-55 watch-only, and MetaMask Delegation Framework v1.3.0 grants (`DA-14`, `DA-15`, `A-21`) |
| Privacy transport | Optional pure-Go RFC 1928/1929 Tor SOCKS5 (`ATYP=0x03`, `IsolateSOCKSAuth`, fresh-per-broadcast circuit isolation, fail-closed `ErrTorDown`) (`DA-12`) |

## 2. System Architecture and Trust Boundaries

**Decisions DA-02 through DA-05, DA-12, DA-16, DA-17, A-21.**

```text
Desktop Window (Preact + TS + Vite, isolated WKContentWorld, non-persistent WKWebsiteDataStore)
  -- WKScriptMessageHandlerWithReply (frameInfo.isMainFrame + accesslayer://app origin) -->
  cmd/desktop (AppKit + Locked WKWebView + NSAlert/NSSecureTextField + NSWorkspace)
  <-- callAsyncJavaScript (typed change notices) --
    -> internal/app (45-method allow-listed app.API, drafts, native approvals, orchestration)
       -> internal/privacy/{secret,guard,vault,screen,thread}
       -> internal/turn + internal/intent (bounded tool loop, taint lock, intent rules)
       -> internal/model/openai -> internal/egress -> loopback / public HTTPS model
       -> internal/web + internal/urlgate -> internal/egress -> optional SearXNG / HTTPS fetch
       -> internal/chain/{rpc,read,registry,query,build,decode,preflight,sim,track,observe}
          -> internal/egress (LoopbackHTTP / PublicHTTPS / optional Tor SOCKS5 / egress_attempts)
          -> internal/chain/relay (127.0.0.1:42872 read-only simulation fork relay)
       -> internal/execution + internal/grants + internal/session + internal/permission + internal/record + internal/attempt
       -> internal/store + internal/store/executionstore -> modernc SQLite (WAL + flock + 6 migrations)
       -> internal/secrets -> macOS Security.framework (1 scoped physical Keychain item per dataDir)
       -> internal/walletbridge (127.0.0.1:42871) -> selected browser wallet extension

Headless tests drive internal/app directly with injected Host/Prompter/Browser/Secret/Bridge ports.
```

Go owns all validation, state transitions, and security decisions.
Input from the WebView, model providers, fetched web pages, RPC endpoints, and wallet bridge is untrusted.
Type-aware compile-time architecture tests (`internal/archtest/archtest.go`) enforce strict structural isolation across every production package and verify each rule against planted failing fixtures:
- `internal/model/*` cannot import `internal/secrets`, `internal/walletbridge`, `internal/chain/*`, or `internal/store`.
- `internal/walletbridge` may import only `internal/chain/decode` and `internal/core` (never `model`, `secrets`, `store`, `app`, or `egress`).
- `internal/turn` may import only `internal/model` and `internal/store` (zero network, chain, or secrets reachability).
- `internal/web` and `internal/urlgate` remain isolated from `store`, `secrets`, `walletbridge`, and `chain/*`.
- `internal/chain/relay` may import only `internal/core` and `internal/egress` (never `store` or `secrets`).
- `internal/privacy/*` keeps `secret`, `guard`, `vault`, and `screen` free of `store`, `egress`, and `secrets`.
- Only `internal/egress` may open outbound network connections or resolve DNS (`net.Dial*`, `crypto/tls.Dial*`, and `net/http.Client/Transport` are banned elsewhere).
- Only two packages may open TCP listeners, each pinned to a fixed loopback constant: `internal/walletbridge` on `127.0.0.1:42871` (`DA-14`) and `internal/chain/relay` on `127.0.0.1:42872` (`DA-17`).
- Only `cmd/desktop` and `internal/secrets` may use cgo.
- Production packages cannot contain assembly or `.syso` files (`.s`, `.S`, `.syso`), `//go:linkname` directives, third-party network wrappers (`ethclient`, `go-ethereum/rpc`, `golang.org/x/net/proxy`, `grpc`, `websocket`), raw socket syscalls, or OS process execution (`os/exec`, `os.StartProcess`, `syscall.ForkExec`, `unix.Exec`).

| Party or Surface | Data It Sees or Can Affect | Control |
| --- | --- | --- |
| Desktop WebView | Safe view state, rendered chat, safe origins, labels, payment reviews, and receipts. Never sees raw API keys, raw credential-bearing URLs, delegate keys, or OS file/exec primitives. | Non-persistent `WKWebView`, app script in an isolated `WKContentWorld` under page `script-src 'none'`, `WKContentRuleList` blocking every non-app load, app-world sink lock, WebRTC removal, lexer-only Markdown, native secret capture, native approvals. |
| Local model (`llama-server`) | Screened chat text and sequential handles sent to literal loopback IP. Runs in a separate OS process started outside the sandbox. | `LoopbackHTTP` capability endpoint; zero access to wallet, chain, or Keychain; zero Tor routing. |
| Hosted model or router | Screened chat messages (with user-typed amounts, rounded balances, and request timing per `Q-07`), model ID, account credential. Proposal (DA-38, Proposed): typed and chain amounts arrive as `[AMT_N]` references, and balances show one significant digit. | Persistent destination disclosure in composer; `PublicHTTPS` egress (or configured Tor SOCKS5); wire streaming off by default; `DA-11` destination pinning; secret and credential-echo redaction. |
| Web search / fetched sites | Approved search query or fetched HTTPS URL; hostile HTML/JS/hidden text. | Pre-send search/fetch approval, `urlgate` typo/homoglyph non-remember, `PublicIP` SSRF/DNS-rebinding filter, hidden-DOM stripping, taint lock stripping payment tools, no raw-web cross-turn replay. |
| Configured RPC | Network metadata, watched/sender address, read methods, block queries, broadcast tx. Can lie about chain state or balances. | Full URL kept in Keychain; `eth_chainId` + local header hashing + EIP-1898 `requireCanonical` (or Helios verified-end-of-pass fallback); local Anvil simulation preferred over RPC `eth_simulateV1`; explicit `RPC_TRUSTED_SIMULATION` disclosure when fallback is enabled. |
| Wallet browser and extension | Fixed `127.0.0.1:42871` origin, account/chain queries, typed tx/batch/grant requests. Holds sole signing authority for manual actions and grant creation. | Isolated bridge package; fragment bootstrap + single-use session; exact Host/Origin + CSP; independent calldata decode in Go and bridge; pre-sign signer and chain check (`RNS-25`); raw signing and `wallet_addEthereumChain` forbidden. |
| Local disk and Keychain | Conversations, vault handles, turns, reviews, receipts, ledger, grants, private notes, and egress journal in SQLite (`0700`/`0600`) inside the App Sandbox container; secrets and delegate keys in file-based Keychain. | Minimal App Sandbox entitlements (`app-sandbox`, `network.client`, `network.server`, and `device.audio-input` (`DA-59`)), one physical Keychain item per canonical data directory, `flock`-serialized updates, orphan GC, zero plaintext fallback. |
| Team | Zero application traffic is sent to any team-operated service. | Verified via source build, `internal/archtest`, and macOS Seatbelt runtime egress gate. |

A compromised OS, browser profile, or wallet extension is outside the app's control.

## 3. Native Desktop Shell and Rendering Safety

**Decisions DA-02 through DA-05, DA-20.**
`cmd/desktop` implements three small Go port interfaces (`Host`, `Prompter`, `BrowserLauncher`) so the entire core remains OS-independent and headless-testable.

### macOS Shell and App Sandbox (`darwin`, ObjC ARC `.m` + cgo)
- `scripts/build-macos-app.sh` ad-hoc signs `build/AccessLayer.app` with the entitlements in `cmd/desktop/entitlements.plist`: `com.apple.security.app-sandbox`, `com.apple.security.network.client`, and `com.apple.security.network.server` (`DA-20`), plus `com.apple.security.device.audio-input` for voice input (`DA-59`). There are zero broad filesystem entitlements, and `scripts/verify-phase1-gate.sh` checks the exact set.
  SQLite and `state.lock` reside inside the app's sandbox container so the Go process cannot read or write unrelated user files outside the container.
- AppKit is pinned to the OS main thread (`runtime.LockOSThread()`) and all Go-to-UI calls marshal via `dispatch_async(dispatch_get_main_queue(), ...)`.
- One `NSWindow` and a standard `NSMenu` with nil-target Edit items (`copy:`, `paste:`, `cut:`, `selectAll:`, `undo:`, `redo:`) preserve standard macOS shortcuts inside `WKWebView`.
- The `LockedWebView` subclass configures:
  - `WKWebsiteDataStore.nonPersistentDataStore()` so WebKit writes zero cookies, `localStorage`, `IndexedDB`, or HTTP cache to disk.
  - `[self unregisterDraggedTypes]` and `NSDraggingDestination` overrides returning `NSDragOperationNone` / `NO` without mutating the pasteboard.
  - Release lockdown: `isInspectable = NO`, `javaScriptCanOpenWindowsAutomatically = NO`, and context-menu filtering removing navigation, reload, and inspect actions.
- Bundled frontend assets are served from Go `embed.FS` (`frontend/embed.go`) through a `WKURLSchemeHandler` registered on `accesslayer://app` with explicit MIME types, `X-Content-Type-Options: nosniff`, `Cache-Control: no-store`, exact `Access-Control-Allow-Origin: accesslayer://app`, and:
  ```http
  Content-Security-Policy: default-src 'none'; script-src 'none'; style-src 'self'; img-src 'self'; font-src 'self'; connect-src 'none'; frame-src 'none'; object-src 'none'; base-uri 'none'; form-action 'none'; require-trusted-types-for 'script'; trusted-types 'none'
  ```
- The Vite build emits one classic IIFE `app.js` and an `index.html` with no script tag (`DA-03`, `DA-04`).
  The shell injects `app.js` as a `WKUserScript` into an isolated `WKContentWorld` (`accesslayer-app`) at document end so page script cannot run and cannot reach the `api` handler or app globals.
  Because WebKit does not enforce page CSP or Trusted Types inside an isolated content world, the shell adds three controls across every world:
  - a compiled `WKContentRuleList` installed before first load blocking every load except `accesslayer://app/` (plus `127.0.0.1:5173` in `-tags dev` builds only);
  - a document-start script in the app world locking raw HTML sinks, string-to-code (`eval`, function constructors, string timers), `on*`/`srcdoc` attributes, and frame/plugin element creation;
  - a document-start script in both worlds removing WebRTC constructors so no UDP traffic can escape CSP or content rules.
  After each load the shell probes both worlds and refuses to run if the app-world lock is missing.
- One `WKScriptMessageHandlerWithReply` (`api`) is registered in the isolated app world, enforcing `frameInfo.isMainFrame == YES`, exact `securityOrigin` (`accesslayer://app`, port `0`), a 256 KiB payload cap (`internal/app/router.go`), and strict JSON dispatch.
- Go pushes typed change notices into the app world via `callAsyncJavaScript:arguments:inFrame:inContentWorld:completionHandler:` using structured JSON arguments.
- `WKNavigationDelegate` allows only the initial `accesslayer://app/index.html` load and cancels all other navigations.
- `WKUIDelegate` blocks popups, `<input type="file">`, media permissions, and JS `alert`/`confirm`/`prompt` panels.
- `Prompter` uses native `NSAlert` (Cancel default) for confirmations and `NSAlert` with `NSSecureTextField` for secret capture.
- `BrowserLauncher` enumerates installed HTTP/HTTPS browsers via `NSWorkspace`, opens validated external HTTPS links in the system default browser after native confirmation, and launches `127.0.0.1:42871` bridge URLs strictly by `CFBundleIdentifier`.

### Frontend and Untrusted Markdown Rendering (`frontend/`)
- Built with Preact, TypeScript, and Vite (`sourcemap: false`, no `preact/compat`).
- All native IPC calls and notice subscriptions are confined to `frontend/src/bridge/api.ts`.
- Untrusted Markdown renders via `marked.lexer(text)` tokens into fixed Preact elements with HTML entity decoding via `entities` (never `innerHTML`).
- Raw `html` tokens and unknown token types render as literal text; image tokens render as text `[image: <alt> (<host>)]`; links render as `<button type="button">` elements calling `OpenExternalLink`.
- Raw HTML sinks and direct WebKit access are rejected both at lint time (ESLint) and at runtime (app-world sink lock).

## 4. Application API, Setup and Native Approvals

**Decisions DA-03, DA-06.**
`internal/app/router.go` defines the sole bound command surface.
Repository fact: the full allow-list is `internal/app/testdata/api_methods.golden`, and a golden test checks the router against it.
The table below lists the core surfaces only.
No method accepts or returns raw credentials, full credential-bearing URLs, arbitrary file paths, or generic execution primitives.

| Surface | Allow-Listed Methods (`internal/app/router.go`) |
| --- | --- |
| Health | `Ping` |
| Settings & Profiles | `GetSettings`, `ListBrowsers`, `SetWalletBrowser`, `CaptureSecret`, `ProbeModelDraft`, `TestModelDraft`, `ActivateModel`, `SetDefaultModel`, `UpdateModelOptions`, `RemoveModel`, `TestRPCDraft`, `ActivateRPC`, `SetActiveRPC`, `RemoveRPC`, `RetryKeychainUnlock`, `GetExecutionConfig`, `SetExecutionConfig` |
| Conversations & Chat | `ListConversations`, `CreateConversation`, `GetConversation`, `RenameConversation`, `DeleteConversation`, `SendChat`, `StopChat` |
| Wallet & Balance | `GetWalletState`, `ConnectWallet`, `SwitchWalletNetwork`, `CancelWalletOperation`, `ForgetWallet`, `SetWatchAddress`, `ReadBalance`, `ExplainChainTransaction` |
| Payments & Receipts | `ListPayments`, `ChoosePayment`, `DiscardPayment`, `PreparePayment`, `ApprovePayment`, `TrackPayment` |
| Grants & Allowances | `ListGrants`, `RequestGrant`, `TrackGrant`, `PayDue`, `PayDraftWithGrant`, `RetryAllowancePayment` |
| External Links | `OpenExternalLink` |

### Draft, Secret Capture, and Two-Step Approval Rules
1. First-run setup and Settings share the same editors.
   Active destinations remain usable while drafts are edited or tested.
2. `CaptureSecret(kind)` triggers native `NSSecureTextField` capture and stores the secret only in short-lived Go memory under an expiring opaque `secretDraftID`, returning safe metadata (`safeOrigin` / presence) to the WebView.
3. Draft probes, tests, and activations bind strictly to an expiring Go-owned `(draftID, revision)` with zero fallback to active credentials.
4. Changing a model connection's base URL invalidates any stored credential and requires fresh native secret capture.
5. Go requires separate native confirmations for credentialed/replacement tests, activations, default model switches, active RPC switches, credential removals, web search/fetch approvals, payment dispatches, grant requests, and manual grant executions (`PayDue`, `PayDraftWithGrant`).
   Declining any confirmation sends zero network traffic and leaves state unchanged.
   Repository fact (`internal/app/allowance_pay.go`): `RetryAllowancePayment` shows no dialog.
   It sends again the signed bytes that the dialog of `PayDraftWithGrant` approved, and it signs nothing.
   Autopay grant executions have no per-payment confirmation: the user approves the grant limits once in the wallet (`internal/app/grant_autopay.go`).

## 5. Persistence, Locking and Keychain

**Decisions DA-07, DA-08, DA-11.**
`internal/store` uses pure-Go `modernc.org/sqlite` with `0700` directory permissions, `0600` file permissions, `Lstat` symlink checks, `_pragma=journal_mode(WAL)`, `_txlock=immediate`, `_pragma=busy_timeout(5000)`, `_pragma=synchronous(FULL)`, `_pragma=foreign_keys(1)`, and `SetMaxOpenConns(1)`.
`internal/store` stays decoupled from execution packages; `internal/store/executionstore` wraps the shared SQLite handle for execution, receipt, ledger, private note, and grant persistence.

| Migration | Tables Added / Updated (`internal/store/migrations/`) |
| --- | --- |
| `0001_init.sql` | `egress_attempts`, `settings` (singleton + fail-closed `settings_version`), `model_connections`, `rpc_profiles`, `conversations` (with `destination_fingerprint`), `messages`, `wallet_state` |
| `0002_layer1_egress_tor.sql` | Expands `egress_attempts.purpose` for all 6 purposes; adds `settings.tor_socks_addr` (`settings_version = 2`) |
| `0003_layer2_privacy_vault.sql` | Adds `messages.web_tainted`, `conversations.next_handle_seq`, and `vault_entries` (`trusted`/`external` sequential handles) |
| `0004_turns.sql` | Adds `turns` (state machine + taint flag) and `turn_steps` (model/tool/pause/repair trace) |
| `0005_intent_requests.sql` | Adds `intent_requests` (persisted intent snapshots, evidence hash, discard flag) |
| `0006_execution.sql` | Adds `session_delegates`, `grant_nonces`, `grant_pending_transactions`, `grant_dispatch_keys`, `reviews`, `records`, `confirmations`, `dispatches`, `dispatch_transaction_claims`, `attempts`, `receipts`, `ledger`, `grants`, `private_notes`, `execution_config`, `grant_requests` |

### Secrets and Cross-Process Locking (`internal/secrets`)
- `SecretStore` manages 128-bit logical secret IDs with a `Secret` type whose `String()`, `Format()`, `MarshalJSON()`, and `MarshalText()` always emit `[REDACTED]`.
- On macOS, `internal/secrets` uses cgo `Security.framework` file-based Keychain (`kSecUseDataProtectionKeychain = false`) packing all logical entries (API keys, RPC URLs, and approved grant delegate keys) into one physical item scoped to `"dir:" + hex(SHA-256(EvalSymlinks(dataDir)))`.
- Anonymous loopback models never touch Keychain.
- All Keychain writes, the SQLite commits that reference them, and orphan GC serialize under an exclusive `flock` on `<dataDir>/state.lock`.
  The lock is `FileLocker.WithLock` in `internal/store/lock.go`.
  Model keys, RPC URLs, and the privacy detector pairing key go through `CommitWithSecret` and `MutateAndPrune` in `internal/secrets/coordinator.go` (callers in `internal/app/settings.go` and `PairPrivacyDetector` in `internal/app/privacy_detector.go`).
  Delegate keys go through `EnsureSessionDelegate` in `internal/store/executionstore/session_store.go`.
  Orphan GC runs at start (`PruneStartupOrphans` in `internal/app/api.go`) and at Retry Keychain Unlock (`RetryKeychainUnlock` in `internal/app/settings.go`) through `PruneOrphans` in `internal/secrets/coordinator.go`.
  `ReferencedSecretRefs` in `internal/store/store.go` lists the live IDs for the GC: model keys, RPC URLs, delegate keys, and the privacy detector pairing key.
- Keychain lock or denial surfaces explicitly via `GetSettings` and `RetryKeychainUnlock` with zero plaintext fallback.
- On macOS, a secret read can wait on a Keychain prompt until the user answers it.
  The read runs on its own goroutine, so Stop and a conversation delete do not wait for that answer (`DarwinKeychainStore.Get` in `internal/secrets/keychain_darwin.go`).
  When the user answers, the store wipes the bytes of a read that no caller still waits for.

## 6. Models, Privacy Screening, Grounded Turns and Safe Web2

**Decisions DA-09 through DA-11, DA-16.**
- **Models (`internal/model/openai`):** OpenAI-compatible Chat Completions adapter separating `Probe` (OpenRouter `GET /api/v1/key`, OpenAI-compatible `GET /v1/models`) from `Generate`, with presets as data (`llama-server`, Ollama, LM Studio, OpenRouter, OpenAI, Groq, Together, Custom).
  Wire streaming defaults to ON for loopback and OFF for remote endpoints (`DA-10`).
  Each conversation pins to `original_connection_id` and SHA-256 `destination_fingerprint`; endpoint/model edits or connection deletion freeze the conversation read-only (`DA-11`).
- **Privacy Layer 1 (`internal/privacy/secret`, `internal/privacy/guard`):** Detects BIP-39/SLIP-39 phrases and fragments, private keys, ambiguous 64-hex values, Base58Check `xprv`/`xpub`/WIF, keystore JSON, PEM keys, API keys, and Ethereum addresses.
  `Guard.CheckUserInput` hard-blocks real secrets and unknown 64-hex values before persistence or model egress with zero network calls; locally known receipt hashes pass safely using `secret.FoldedSpanRaw` so Unicode padding cannot shift offsets.
  Assistant outputs and provider discovery fields run through sliding-window credential-echo redaction before WebView publication or storage.
- **Privacy Layer 2 (`internal/privacy/vault`, `internal/privacy/screen`, `internal/privacy/thread`):** Defuses incoming bracket strings and assigns sequential global-counter `TrustedRef` (`[MY_WALLET]`, `[ADDR_N]`, `[CONTACT_N]`, `[TX_N]`, `[URL_N]`) and `ExternalRef` (`[EXT_ADDR_N]`, `[EXT_TX_N]`, `[EXT_URL_N]`) handles.
  Unknown/invented model handles surface visibly as `[UNKNOWN_HANDLE: ...]`, shortened addresses redact to `[REDACTED_SHORT_ADDR]`, high-precision balances round for hosted models while Go UI renders exact wei, and external-to-trusted promotion checks for address-poisoning lookalikes.
  Proposal (DA-38, Proposed): hosted and forwarding models get typed and chain amounts as `[AMT_N]` references, and the local screen reveals stored handles as values (`docs/design/privacy-display.md`).
  Proposal (DA-39, Proposed): saved contact labels become `[CONTACT_ALIAS_N]` handles with or without the detector.
  Go asks which contact an ambiguous name means before any model call.
- **ENS names (`internal/chain/ens`, `internal/app/ens.go`):** Proposal (DA-47 with the DA-50 amendment row, both Proposed): ingress replaces each typed `.eth` name with a `[NAME_N]` handle, a tool resolves it through the Universal Resolver at the pinned head with a reverse check, and dispatch resolves it again (`docs/design/chain.md`, sections 5.11 to 5.13).
  `ens.Normalize` applies ENSIP-15 (`github.com/adraffy/go-ens-normalize`), so names outside ASCII resolve too, and ENSIP-15 refuses mixed-script and confusable labels.
- **Grounded Turns & Intent (`internal/turn`, `internal/intent`, `internal/app/intent_flow.go`):** Runs a bounded Go tool loop (`get_balance`, `get_activity`, `propose_transfer`, optional `search_web` / `fetch_page`).
  Enforces `explain < prepare < send` modes, invoice-vs-amount separation, derived-amount snapshot confirmation (`AMOUNT_DERIVED`), ambiguous-recipient clarification (`RECIPIENT_AMBIGUOUS`, resolving trusted handle labels locally for UI buttons without sending raw addresses to the model), deterministic refusal of unsupported swaps/bridges/SIWE/Permit/typed-data signing prompts (`isUnsupportedSignRequest`, preserving educational questions), and idempotent annotation of ungrounded model broadcast claims (`guardWalletReply`).
- **Safe Web2 (`internal/urlgate`, `internal/web`):** Pre-send confirmation on search queries and fetches (supporting up to 5 validated redirects), phishing/typo/homoglyph checks that never remember lookalike domains, hidden-DOM stripping, and taint propagation (`messages.web_tainted` + `turns.tainted`) that strips payment action tools on any web-influenced turn and blocks raw-web cross-turn replay.
  The fetcher changes an `http://` link to the same `https://` URL before the user confirms it (`internal/web/fetch.go`, `internal/web/search.go`).
  This applies to a link that the user types and to a link in a search result.
  The fetcher refuses a redirect from an `https://` page to `http://`.

## 7. Egress, Tor, Chain Reads, Simulation, Execution and Grants

**Decisions DA-12, DA-13, DA-14, A-10, A-13, A-21.**
- **Capability Egress (`internal/egress`):** Only `internal/egress` dials outbound sockets or resolves DNS, using Go-validated purposes (`model`, `rpc`, `sim`, `broadcast`, `fetch`, `search`).
  `LoopbackHTTP` accepts only literal `127.0.0.1` / `[::1]` with dial-time loopback verification and never uses Tor.
  `PublicHTTPS` enforces `TLS >= 1.2`, `Proxy: nil`, redirect refusal, zero automatic retries, single-resolution `PublicIP` SSRF/rebinding checks, and sanitized error messages.
  When `torSocksAddr` is configured, `PublicHTTPS` routes strictly through a pure-Go stdlib RFC 1928/1929 SOCKS5 client (`ATYP=0x03` remote DNS, `IsolateSOCKSAuth` per `<purpose>-<correlationID>` and fresh random `broadcast-<hex>` per broadcast, `DisableKeepAlives: true`, HTTP/2 disabled) and fails closed with `ErrTorDown` (zero direct fallback).
  Chain read and simulation requests with a correlation ID reuse keep-alive connections only within a transport bound to their own `<purpose>-<correlationID>` circuit (`internal/egress/egress.go`, `transportFor`; pending DA-12 amendment).
  Simulation warming reads the storage slots that `eth_createAccessList` predicts in batched `eth_getStorageAt` requests at the fork block and loads them into Anvil with `anvil_setStorageAt` (`internal/chain/sim/warm.go`, `preloadStorage`), instead of Anvil fetching each slot through the relay. For an EIP-7702 batch it also predicts each inner call from the sender, because the sender is usually not delegated at the fork block.
  Every logical HTTP request commits a sanitized `egress_attempts` start row before reaching `http.Transport` (fail-closed).
- **Chain Reads (`internal/chain/rpc`, `internal/chain/read`, `internal/chain/query`):** Supports Sepolia (`11155111`) and Anvil (`31337`) only; mainnet (`1`) is hard-refused.
  Validates `eth_chainId`, locally hashes `types.Header.Hash()` with `go-ethereum v1.17.10` (post-Amsterdam Sepolia), and pins reads with EIP-1898 `{blockHash, requireCanonical: true}` (retrying once on `-32000`/`-32001`).
  When `rpcLightClient` is enabled on a loopback Sepolia endpoint (Helios), `internal/chain/read` uses `"latest"` nonces, `LogChunk = 500`, and conditional block-number fallback verified by a closing header-hash check.
- **Simulation, Review, Dispatch & Tracking (`internal/chain/{build,decode,preflight,sim,relay,track,observe}`, `internal/execution`, `internal/permission`, `internal/record`, `internal/attempt`):**
  - Primary simulation forks active state through read-only `internal/chain/relay` (`127.0.0.1:42872`) onto a separate local Anvil node (`simAnvilUrl`), checking exact balance and log effects and handling pre-unlocked local Anvil dev accounts (`eth_accounts`) without weakening the impersonation-leak probe for other senders.
  - Optional `allowRpcSimulationFallback` invokes `eth_simulateV1` on the active RPC and flags `RPC_TRUSTED_SIMULATION` in the review and native confirmation.
  - Missing simulation support blocks signing (`simulation_unavailable`).
  - Reviews bind to an expiring `riskHash` covering payload, fees, disclosure items, and detected contract recipients (`ContractRecipients` require explicit UI confirmation).
  - Optional local-only `PrivateNote` (UTF-8, control/bidi stripped, <= 500 bytes) saves to SQLite `private_notes` and never leaves the machine (`A-13`).
  - `ApprovePayment` pre-validates connected bridge wallet, signer, and chain before displaying the native confirmation dialog.
  - `Coordinator.Track` verifies locked fields post-sign, recovers lost wallet replies via `AtNonce`, handles reorgs and replacements, and settles user wallet fee edits with `FeeEdited` and exact actual/signed fee reporting (formatted in ETH for total fees and gwei/gas for EIP-1559 per-gas caps).
- **Wallet Bridge (`internal/walletbridge`):** Binds `127.0.0.1:42871` for process lifetime with fragment-clear -> atomic `POST /session` -> in-memory `X-Bridge-Session` -> single-use `POST /result`, exact Host/Origin, strict CSP, zero cookies/CORS, and independent calldata decode.
  Supports Connect, Switch (`4902` manual-add guidance), `SignTx` (`eth_sendTransaction` with pre-sign signer+chain guard), `SendBatch` (EIP-5792 `wallet_getCapabilities` / `wallet_sendCalls` v2.0.0 `atomicRequired` / `wallet_getCallsStatus`), and `RequestGrant` (ERC-7715 `wallet_requestExecutionPermissions`).
  When the network the wallet reports differs from the app's active network, every screen shows a warning with one action to switch the wallet and, for a supported chain, one to make a saved profile of the wallet's chain active or to add one (`NetworkMismatchStrip` in `frontend/src/App.tsx`).
  Proposal (`DA-43`, `DA-44`): add the typed-call kinds of `docs/design/chain.md` section 5.5.
  `sign_call` sends one decoded call with a `gas` hint (`internal/walletbridge/signcall.go`).
  `send_calls` sends 2 to 10 decoded calls under the approval rule (`sendcalls.go`), and `disable_grant` sends one `disableDelegation` call (`disable.go`).
  Raw message signing and `wallet_addEthereumChain` remain prohibited.
- **Delegated Grants (`internal/grants`, `internal/session`, `A-21`):** Uses MetaMask Delegation Framework v1.3.0 with EIP-7702 smart account and ERC-7715 permission requests.
  Verifies delegation signature, manager, caveats, expiry, nonce, and allowed recipients locally; stores the delegate key in macOS Keychain (`DA-08`), persists nonces and pending transactions before broadcast, enforces one dispatch per periodic window across restart, and requires `Exact` intent or bound periodic confirmation plus an explicit fee cap.
  Autopay (`internal/app/grant_autopay.go`): the background loop (`runBackgroundTicks` in `internal/app/execution_bridge.go`) pays due periods of verified periodic grants once a minute, and a chat turn that ends in an `Exact` send covered by a verified allowance is paid by the delegate and its proposal closed.
  Autopay gives way to the user: it skips a pass while a user chain action waits for the chain lock or a payment review is open (until it expires or Open wallet is clicked), and a running pass stops before any simulation or transaction when a user action starts waiting (`grants.PayDueRequest.Yield`). The app's own reads, such as receipt tracking, never hold it back. A grant payment that has started simulating still runs to the end.
  A grant whose revoke is on its way or on chain is not paid, by autopay or by Pay due (`dueSchedules` in `internal/app/grants_ui.go`, DA-46).
  A manual Pay due run stops after `payDueTimeout` (four minutes, chain wait included) with the `pay_due_timeout` error, and the diagnostics log records how long a user action waited for the chain lock (`internal/app/grants_ui.go`, `internal/app/chain_runtime.go`).
  Unattended runs use a fixed fee cap of 0.005 ETH per transaction, paid by the delegate key.
  A refused allowance payment leaves the proposal open for the normal wallet review.

- **x402 payments (`internal/x402`, `internal/app/x402.go`, DA-51):** Verity pays exact USDC offers from page, search, and model requests over HTTP.
  A budget is a user-signed ERC-7715 permission with an on-chain limit per period.
  It can be requested on Sepolia, Anvil and the L2 test networks; on an L2, an x402 budget is the only grant kind (migration `0059`, `RequestGrant`).
  The local session key signs one open ERC-7710 redelegation (delegate `ANY_DELEGATE`), as MetaMask's x402 buyer does.
  The caveats fix the USDC contract, zero ETH value, the exact recipient and amount, and an expiry.
  A `RedeemerEnforcer` caveat lets only the addresses in the offer's `extra.facilitatorAddresses` redeem it, so a facilitator with several sending addresses can settle it.
  An offer that lists no facilitator, more than 8, or an unusable address is not paid (`internal/x402/x402.go`).
  The authorization expires by the offer timeout, budget expiry, or period end, whichever comes first.
  The payment dialog shows the service, network, amount, recipient, facilitators, and the wallet address that the service learns.
  Pay once authorizes the current request.
  Allow future payments saves a separate approval for a configured endpoint or a link from the user.
  The approval binds the destination, service type, network, asset, recipient, facilitator set, wallet, and grant.
  Verity asks for approval when a page or search result supplied the link.
  Standing payments have a 0.50 USDC limit per request and a 5 USDC limit per wallet and network in a rolling 24-hour window.
  The daily limit counts all authorizations in that window, including failed requests.
  Before signing, Go checks the active wallet and network, the budget, pending revokes, deployment code, and funds already reserved.
  The deployment code check matched all 13 framework contracts on each of the four supported public test networks on 2026-12-01 (`docs/results/x402-framework-code-run.md`).
  A Cancel refuses the same service for the same wallet and network for 10 minutes, whatever recipient or facilitators the next offer names.
  The wallet revokes the root delegation on chain.
  A pending local revoke stops new signatures while it waits for the wallet or the chain.
  The original request gets at most one paid retry, and the retry can send the header only to the original URL.
  A merchant report is separate from on-chain confirmation.
  The app matches the recorded redelegation and exact transfer in a successful receipt.
  On public testnets, the settlement must be final before the app marks it confirmed.
  When the scan passes the expiry of an authorization without a redemption, Grants shows the payment as not paid.
  The local test gateway in `testdata/x402demo` simulates and redeems the authorization, or, with `-remote`, has a remote facilitator such as MetaMask's verify and settle it.
  Verity does not include this test gateway in its app bundle.

- **Railgun private payments (`internal/railgun`, `internal/core/zkaddr.go`, `internal/app/railgun.go`, `internal/app/railgun_ops.go`, `internal/walletbridge/railgun.go`, `DA-52`):**
  - Key custody: `CreateRailgunWallet` generates a 12-word BIP-39 mnemonic in Go, stores it in the Keychain under a per-(chain, owner) reference registered in `railgun_wallets` (migration `0015`, covered by orphan cleanup), and shows it in a native dialog marked `Sensitive`, which shells never log or print. `ShowRailgunRecoveryPhrase` shows it again after a native confirmation, and a create that overlaps another re-checks under the data-directory lock before it writes the Keychain.
  - Key derivation: `railgun.DeriveKeys` reproduces `@railgun-community/engine` 9.9.1 spending (`m/44'/1984'/0'/0'/i'`) and viewing (`m/420'/1984'/0'/0'/i'`) keys; `internal/railgun/railgun_test.go` checks them against vectors produced by that engine for the public Anvil test mnemonic.
  - 0zk addresses: `core.ParseZkAddress` decodes bech32m `0zk` addresses (73 bytes, network ID XORed with `railgun`). The privacy screen maps valid ones to `[ZK_ADDR_N]` in user text and `[EXT_ZK_ADDR_N]` in external text; malformed ones stay text. External 0zk handles cannot be promoted to trusted yet.
  - Opt-in (`DA-53` (7), Proposed): `railgun_settings.enabled` (migration `0017`) is off by default. `SetRailgunEnabled` turns it on after a native confirmation and off without one, which stops the background engine and keeps the wallet and its Keychain item. Every Railgun action and the engine refuse while it is off.
  - Engine in the bridge page: `internal/walletbridge/web/src/railgun.ts` runs `@railgun-community/wallet` 11.3.5 (engine 9.9.1) in the loopback bridge page, loaded as `/railgun.js` only for operation kind `railgun`. `build-railgun.mjs` bundles it with esbuild, maps Node built-ins to browser polyfills, and maps the Railgun WASM helpers to an empty module so the engine uses its JavaScript fallbacks. The engine stores its Merkle tree in IndexedDB (`level-js`) and circuit artifacts in a separate IndexedDB store. The page registers a subclass of `RailgunWallet` that overrides `getSpendingKeyPair`, so the mnemonic never reaches the page.
  - Operations: `RailgunSync`, `RailgunShield` and `RailgunTransfer` (`internal/app/railgun_ops.go`) start a bridge operation (`walletbridge.StartRailgun`). The single-use session carries the viewing key on every operation, the spending key only for a transfer or once to learn the spending public key, and an app-derived shield key for a shield. The bridge keeps its own copies of the keys, sends them in the first session response only, and then clears its arrays; the hex strings in that response stay in memory until garbage collection. Shield and transfer require a completed sync; transfer also requires a POI aggregator and the indexer (`DA-53`, Proposed).
  - Network: the page reaches the network only through `/railgun/p/<proxy token>/...` on the bridge (CSP unchanged except `'wasm-unsafe-eval'`, `DA-53`). `railgun-net.ts` rewrites the SDK's `fetch` and XHR calls to that prefix and refuses other cross-origin URLs. Go forwards: read-only JSON-RPC methods, re-encoded from the checked request, to the active RPC profile (purpose `rpc`); `ppoi_*` methods to the configured POI aggregator (purpose `poi`); GET of the two pinned artifact CIDs on `ipfs-lb.com` (purpose `artifact`; the SDK checks each file against its pinned hashes); and, when enabled, POST to the indexer GraphQL path (purpose `indexer`). The proxy token is valid only after the page claims the session and until the result arrives. Go keeps one egress endpoint per destination for the operation, so a sync's log reads reuse connections, and closes them when the operation ends.
  - Review: before the page asks the wallet, it posts the transactions to `/review`. Each operation gets one review, whatever its outcome. Go decodes them (`internal/railgun/calldata.go`): an ERC-20 shield must be `approve(proxy, amount)` plus a `shield` of exactly that token and amount; an ETH shield must be one relay-adapt `multicall(true, [wrapBase(amount), shield(WETH, amount)])` with both inner calls to the relay adapt contract and zero value; a transfer must be one `transact` on Sepolia with no unshield and no adapt contract. Go cannot check the encrypted parts: the note recipient of a shield, and the amount, token and recipient of a private transfer. The native dialog says what Go checked and what it could not, and what is public. The bridge accepts a transaction hash or batch ID in the result only after an approved review.
  - Sync progress: a Railgun operation stays open 15 minutes (`walletbridge.RailgunOperationTTL`, the bridge maximum; other operations get 5). A shield or transfer waits until its transaction is mined, then syncs in the same operation. A sync that reaches the operation deadline reports how far it got (`scanPercent`). The app keeps that figure for the session, and the panel says that the full scan has not finished and that the next sync continues it; balances appear only after a complete scan.
  - Proposal: background engine (`DA-54`, Proposed; `internal/walletbridge/engine.go`, `internal/app/railgun_engine.go`, `cmd/desktop/engine_darwin.m`).
    The macOS host keeps a hidden `WKWebView` on the loopback `/engine` page while a private wallet exists on Sepolia; the background loop (`runBackgroundTicks`) starts it, and restarts it after the account or RPC profile changes or after it stops polling for 5 minutes.
    The page claims a one-time session, holds the viewing key, syncs every 5 minutes and after each sent Railgun transaction, and reports through the same validation as a tab sync.
    A shield or transfer command returns calls that Go decodes with the checks above and confirms natively; the browser wallet page then gets a `send` operation with exactly those calls, waits for the receipt through the RPC proxy, and loads no engine.
    The spending key reaches the engine only inside one transfer command and is cleared there afterwards.
    The engine also restarts when the Railgun network settings or the Tor setting change; failed starts back off from 2 to 15 minutes.
    A command the engine does not take within 30 seconds falls back to the browser-tab flow, so a long sync never holds a shield or transfer.
    On macOS 14 and later the view uses `WKInactiveSchedulingPolicyNone`; on macOS 13 it sits in an invisible off-screen window, so WebKit does not suspend it. Neither has run on a Mac yet; macOS 13 may still treat that window as occluded and throttle it.
    A send operation's proxy token reaches only the RPC route, for its receipt.
    Without the host capability the browser-tab flow below stays.
  - Results: `RecordWalletAction` stores the 0zk address (its viewing public key must match the stored wallet), the spending public key, and the balances of the listed tokens from a complete scan (`railgun_wallets`, migration `0016`). Network settings live in `railgun_settings`.
  - UI: the Grants section of the Wallet view has a private wallet panel with sync, shield, private transfer, balances and network settings.
  - Tests: `internal/walletbridge/railgun_test.go` and `internal/app/railgun_ops_test.go` cover request validation, key hand-off, proxy authorization and allow-lists, the single review and result rules. `internal/app/railgun_browser_test.go` (build tag `railgunbrowser`) runs the bundled engine in headless Chromium against the real bridge and a scripted Sepolia RPC: a sync, an ERC-20 shield batch, an ETH shield and a declined review.
  - Not yet tested: a shield or private transfer on live Sepolia, a private transfer proof in the page (it needs POI and indexer data), and MetaMask itself. The first sync without the indexer scans RPC logs from block 5784866 and can take a long time; it resumes across operations.
  The default POI aggregator URL is not verified from a primary source, so no default is set (`DA-53`, Proposed).

## 8. Verification Gates

**Decisions DA-17, DA-18, DA-20.**

| Gate | Command | Enforces |
| --- | --- | --- |
| Compile-time architecture invariants | `go test -tags smoke ./internal/archtest` | Package DAG, outbound dial/DNS/proxy ban, fixed listeners (`42871`, `42872`), `os/exec` ban, cgo/asm/`linkname` limits, and 23 planted failing fixtures |
| Runtime egress confinement | `./scripts/verify-seatbelt-egress.sh` | macOS Seatbelt (`sandbox-exec`) network confinement, 1:1 pre-transport `egress_attempts` journaling over keep-alive reuse, planted stray-dial and unjournaled-request failures |
| Wallet bridge browser security | `./scripts/test-walletbridge-playwright.sh` | 21 Playwright tests covering EIP-6963, XSS text escaping, CSP (with `'wasm-unsafe-eval'`, `DA-53` Proposed), framing, replay/expiry, `4902`, `RNS-25` signer guard, `SendBatch`, and `RequestGrant` |
| Railgun engine in the bridge page | `go test -tags railgunbrowser -run RailgunSyncInHeadlessChromium -v ./internal/app` | Bundled engine sync, ERC-20 and ETH shield reviews and a declined review in headless Chromium (Python Playwright) against the real bridge and a scripted Sepolia RPC (`DA-52`) |
| Railgun background engine | `go test -tags railgunbrowser -run RailgunEngineInHeadlessChromium -v ./internal/app` | The `/engine` page in headless Chromium standing in for the hidden `WKWebView`: background sync, engine-built ERC-20 and ETH shields decoded and confirmed in Go, sent by the wallet page, re-sync after the send, and a declined review that never opens the wallet (`DA-54`). The native view itself is checked only by a macOS build and run. |
| App Sandbox & WebView lockdown | `./scripts/verify-phase1-gate.sh` | ESLint planted sink ban, minimal entitlements, container isolation (`EPERM` outside container), page/app world isolation, WebRTC/external load block, edit shortcuts, and WebContent crash recovery |
| Bundle anonymity | `./scripts/verify-bundle-anonymity.sh` | `cmd/scan-bundle` inspection of Mach-O load commands, decompressed DWARF, `go version -m`, strings, plists, and frontend assets |
| Live local matrix | `AL_LIVE_MATRIX=1 go test -tags live ./internal/app` | Local `Qwen3-4B` / `Qwen2.5-1.5B`, dual Anvil simulation modes, Tor fail-closed, hidden-DOM/`urlgate`, and optional live Sepolia RPC checks |

## 9. Deferred Work and Forward Seams

**Proposal.** The following items are intentionally deferred outside the current macOS desktop scope and require explicit decisions in [docs/decisions.md](../decisions.md) before implementation.
See [architecture-direction.md](architecture-direction.md) for the parallel research workstreams and comparison protocol against this baseline:
- **Cross-OS desktop shells (`DA-02`):** Windows (`WebView2` + `TaskDialogIndirect` + `wincred`/DPAPI) and Linux (`GTK` + `WebKitGTK` + `GtkAlertDialog` + Secret Service) behind the existing `Host`, `Prompter`, `BrowserLauncher`, and `SecretStore` interfaces.
- **Additional model adapters (`DA-09`):** Anthropic Messages, OpenAI Responses, and subscription CLI routes (`A-08`).
- **Additional action surfaces:** PDF/OCR ingestion (`RNS-14..17`), bounded spot swaps (`RNS-29`), cross-chain bridges (`RNS-30`), SIWE/Permit signing (`RNS-31`), stuck-transaction replacement (`A-14`), and the secondary external-agent MCP surface (`A-06`).
- **Live MetaMask extension grant compatibility:** Verify ERC-7715 grant rendering and redemption against a non-affected MetaMask release (tracking MetaMask issue #47707 noted in [docs/decisions.md](../decisions.md)).
