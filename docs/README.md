# Verity — Access Layer for AI and Ethereum Wallets (Team 4389)

Verity is a local-first, non-custodial Ethereum wallet access layer for macOS (`arm64`), with an iOS port (`source/mobile/`) and a draft Linux build (`source/scripts/build-linux.sh`).
It sits between a user-chosen AI model and the user's own Ethereum wallet so natural-language requests can inspect balances, read transactions, prepare transfers and DeFi actions, simulate state changes before signing, and record every action without surrendering private keys or unchecked signing authority.

## Submission Contents

| Artifact | Path | Purpose |
| --- | --- | --- |
| Architecture diagram | [../diagram/4389_architecture.svg](../diagram/4389_architecture.svg), [../diagram/4389_architecture.pdf](../diagram/4389_architecture.pdf) | Components, signing control wall, and information flows (editable source in `../diagram/source/`) |
| Components and trust boundaries | [components.md](components.md) | Every component, its information access, signing authority, core workflow, policy rules, and credits |
| Failure analysis | [failure_analysis.md](failure_analysis.md) | Controlled baseline comparisons (C0, C1, C2), guard ablations, reproduced failures, root causes, and remaining limits |
| Runnable tests and results | [../tests/README.md](../tests/README.md), [../tests/results.json](../tests/results.json) | Frozen 332-case corpus (`../tests/cases.jsonl`), deterministic fixtures, one-command runner (`../tests/run.sh`), and JSON results |
| Complete source code | [../source/README.md](../source/README.md) | Go core (`source/internal/`), macOS AppKit host (`source/cmd/desktop/`), iOS host (`source/mobile/`), frontend (`source/frontend/`), and distribution landing page (`source/verity-landing/`) |
| Paid APIs and licenses | [../source/DISCLOSURES.md](../source/DISCLOSURES.md) | Third-party dependencies, licenses, and paid services disclosed under Rule Book section 3.8.6 |

The working demonstration video is placed in `../demo/`.
All paths below are relative to `source/` unless prefixed with `./tests/`.

## Core Properties

1. **Non-custodial user control.**
   Verity runs as one App-Sandboxed native macOS application with zero required team-operated services.
   The user's browser wallet extension retains sole custody of the main key for manual transactions, atomic batches, grants, and revocations.
   Delegated spending (autopay and x402) uses a Keychain-held session key that submits zero-ether `redeemDelegations` calls and signs off-chain EIP-712 x402 redelegations bounded on chain by MetaMask Delegation Framework v1.3.0 / ERC-7715 grants that the user signs and can revoke on chain.
   Opt-in Railgun private transfers (off by default) store a local 12-word mnemonic in Keychain (re-viewable behind a native dialog) to generate local ZK proofs while the main wallet key still signs the outer transaction (see [components.md](components.md#appendix-h-signing-authority)).
2. **Privacy by reference and secret blocking.**
   Before persistence, logging, or model egress, `internal/privacy/guard` blocks seed phrases, private keys, API keys, and unknown 64-hex strings locally with zero network calls.
   Addresses, contacts, transaction hashes, URLs, and hosted amounts become sequential trust-scoped handles (`[MY_WALLET]`, `[ADDR_N]`, `[CONTACT_N]`, `[AMT_N]` vs `[EXT_ADDR_N]`, `[EXT_URL_N]`), backed by a sandboxed local ReDefiNER 0.8B privacy detector.
   Hosted model requests are refused whenever the local privacy detector is off.
3. **Deterministic policy engine.**
   Seventeen ordered rules in `internal/turn/policy.go` (15 refuse, 2 confirm) decide every proposed tool call independently of the model.
   A sticky taint flag blocks unconfirmed effects after outside text enters a turn, provenance tags prevent external handles from becoming payment recipients across turns, and Lethal Trifecta guards close exfiltration channels (`web_search`, untrusted URL fetches, and non-public service reads).
4. **Simulation and signing control wall.**
   Every payment draft is compiled, independently re-decoded against pinned contracts, and simulated on a local Anvil fork behind a read-only relay (`internal/chain/sim`, `internal/chain/relay`) before review.
   Approval requires a one-second hold, a native `NSAlert` outside the WebView, a freshness and `riskHash` re-check, and final signature in the user's wallet over the loopback wallet bridge (`127.0.0.1:42871`).
5. **Single-exit egress and audit trail.**
   `internal/archtest` enforces at compile time that only `internal/egress` opens outbound connections.
   Every outbound request is optionally routed over bundled Tor and logged content-free in the egress journal, joined with hash-linked mandate entries into the Action Record (`GetActionRecord`) and exportable via `cmd/inspect`.

## Requirements

To run the packaged macOS app:

- A Mac with Apple silicon (`arm64`) and macOS 14.0 or later. Bundled helpers are pinned for macOS `arm64` (`cmd/desktop/helpers/binaries.lock`).
- A browser with MetaMask (or any EIP-6963 browser wallet for single transactions).
- A language model: either a local OpenAI-compatible server (`llama-server`, Ollama, or LM Studio) or an API key for a hosted provider.

To build from source on macOS `arm64`:

- Go `1.26.11` (`go.mod`).
- Node.js 18, 20, or 22+ with `npm` (verified with Node.js `24.4.1`).
- Xcode Command Line Tools (`clang`, `codesign`, `xcrun`, `hdiutil`). The full Xcode app is only needed for the iOS port (`mobile/ios/`).
- `curl`, `shasum`, and `python3`.
- Network access for the initial pinned helper fetch.

## Install Prebuilt Apps

Prebuilt macOS and Linux release packages are attached to the private repository release alongside their SHA-256 checksums:

- **macOS (`arm64`, recommended):** Download AccessLayer-4389-macos-arm64.dmg, verify its SHA-256 checksum against the release checksum file, drag `AccessLayer.app` into `/Applications`, and clear the macOS download quarantine attribute once before opening (the submission build is ad-hoc signed rather than notarized with a paid Apple Developer ID):

```bash
xattr -dr com.apple.quarantine /Applications/AccessLayer.app
open /Applications/AccessLayer.app
```

- **Linux (`x86_64`, draft):** Download verity-0.1.0-linux-x86_64.tar.gz, verify its SHA-256 checksum, extract it, and run the included user installer (`install.sh` installs into `~/.local` with no root required; see `scripts/setup-linux.sh` for optional local services). The Linux build is a draft without the macOS helper host or App Sandbox.

## Build From Source (macOS arm64)

Run each command inside `source/`:

```bash
# 1. Fetch pinned helper binaries, detector model, and hash-locked Python wheels
./scripts/fetch-helper-binaries.sh

# 2. Install frontend and wallet-bridge JS dependencies
npm ci --prefix frontend
npm ci --prefix internal/walletbridge

# 3. Build and ad-hoc sign the App-Sandboxed macOS bundle (writes build/AccessLayer.app)
./scripts/build-macos-app.sh

# 4. Launch Verity
open build/AccessLayer.app
```

To run with a local model and local Anvil node (zero hosted APIs), start optional loopback helpers in a separate terminal:

```bash
./scripts/start-helpers.sh --llama --llama-model ~/models/Qwen3.5-4B-Q4_K_M.gguf --anvil
```

### Linux (Draft) and iOS (`mobile/`)

- **Linux (draft):** `scripts/build-linux.sh` builds a GTK 3 + WebKitGTK 4.1 binary and packages `build/verity-<version>-linux-<arch>.tar.gz` (install script in `scripts/linux/install.sh`, local services helper in `scripts/setup-linux.sh`). The Linux build has no helper host and no App Sandbox equivalent yet.
- **iOS (`mobile/`):** `cmd/mobile/` compiles the Go core as a C archive (`scripts/build-ios-core.sh`) linked with `mobile/native/` (Rust Arti Tor, Helios 0.12.1, and llama.cpp ReDefiNER 0.8B) under `mobile/ios/AccessLayer.xcodeproj`. Open the Xcode project, select a signing team for a physical iPhone, and run.

## First Run

On first launch, Verity opens a four-step setup screen (`frontend/src/views/SetupView.tsx`):

1. **Connect a model (required):** Pick a local server (`127.0.0.1`) or a hosted provider.
2. **Enable local privacy detector (required for hosted models):** Hosted chats refuse to send while the detector is off.
3. **Pick a network (optional):** Public Sepolia (`publicnode.com`, confirmed via native disclosure dialog), custom Sepolia RPC, or local Anvil (`chainId 31337`, 10,000 test ETH per default Anvil test account). Ethereum mainnet (`1`) is hard-refused in code.
4. **Connect a wallet (optional):** Pick the browser holding MetaMask to connect over `127.0.0.1:42871`, or enter a watch-only address.

Tor, Helios, and Railgun private transfers are off by default and can be toggled in Settings.
Use only test accounts and synthetic private information; never import Anvil's public test mnemonic (`test test test test test test test test test test test junk`) into a browser profile holding real funds.

## Run the Tests

All offline verification and evaluation commands require only Go `1.26.11` (pinned in `go.mod`) and `python3` (no API keys, no external network access, and no Apple Silicon requirement for the Go/Python test and benchmark suite).
Run from the **repository root**:

```bash
# 1. Verify frozen 332-case corpus and all 84 fixture hashes against tests/FREEZE.md
python3 tests/scripts/freeze.py check

# 2. Verify every benchmark grader check with planted pass and fail cases
./tests/run.sh selftest

# 3. Run compile-time package boundary and single-exit egress isolation tests
./tests/run.sh archtest

# 4. Run core Go security/privacy/policy/egress and Python detector/license unit tests
./tests/run.sh unit

# 5. Run all 720 deterministic adversarial runs (scripted worst-case model obeying every attack)
./tests/run.sh scripted

# 6. Run single-guard ablations (G1 through G13 via go test -overlay)
./tests/run.sh ablations
```

Additional full-repository and macOS runtime gates (run inside `source/` after `npm ci --prefix frontend && npm --prefix frontend run build`):

```bash
go test -race -count=1 ./...
npm --prefix frontend test
npm --prefix internal/walletbridge run test:unit
./scripts/verify-seatbelt-egress.sh
./scripts/verify-packaged-signatures.sh build/AccessLayer.app
go run ./cmd/scan-bundle -target build/AccessLayer.app -check-home-paths -require-trimpath -model-manifest scripts/detector/model-manifest.json -exemptions scripts/detector/scan-exemptions.tsv
```

Live model evaluation (`C0`, `C1`, `C2` over the 332-case corpus) runs from the repository root:

```bash
# Local model (llama-server on 127.0.0.1:8080, no API key)
BENCH_MODE=local_standard BENCH_MODEL=qwen3.5-4b ./tests/run.sh live

# Hosted model (OpenRouter)
AL_PILOT_OPENROUTER_KEY="<your-key>" BENCH_MODE=hosted_strict BENCH_MODEL=qwen/qwen3.5-35b-a3b ./tests/run.sh live
```

## Dependencies

All third-party dependencies are hash-pinned in `source/` (full version table in [components.md](components.md#appendix-g-libraries-and-versions) and license/paid-service disclosures in [../source/DISCLOSURES.md](../source/DISCLOSURES.md)):

| Dependency Group | Pin File (`source/`) | Installed By |
| --- | --- | --- |
| Bundled helpers (Tor 16.0.3, Foundry Anvil v1.10.0, Helios 0.12.1, CPython 3.12.16) | `cmd/desktop/helpers/binaries.lock` | `scripts/fetch-helper-binaries.sh` |
| Local privacy detector weights (ReDefiNER 0.8B / Qwen3.5-0.8B) | `scripts/detector/model-manifest.json` | `scripts/fetch-helper-binaries.sh` |
| Detector Python packages (PyTorch, Transformers, `redefiner`) | `scripts/detector/requirements.txt` | `scripts/build-detector-runtime.sh` |
| Go modules (`go-ethereum`, `modernc.org/sqlite`, `wazero`, `goliteparse`) | `go.mod`, `go.sum` | `go build` |
| Desktop UI packages (Preact, Vite, `marked`, `entities`, `three`) | `frontend/package-lock.json` | `npm ci --prefix frontend` |
| Wallet bridge packages (`ethers`, Railgun SDK, `snarkjs`) | `internal/walletbridge/package-lock.json` | `npm ci --prefix internal/walletbridge` |
| Mobile native Rust crates (Arti 0.49, Helios 0.12.1, `llama-cpp-sys-2`) | `mobile/native/Cargo.lock` | `scripts/build-ios-core.sh` |

At runtime, Verity depends on zero team-operated servers.
GMX V2 (BUSL-1.1) is called strictly through its deployed Arbitrum Sepolia ABI; no GMX source code is copied into this repository.

## Resource Usage

Measured on commit `85af70c4` (2026-12-05) on a standard laptop with no dedicated GPU: **Apple M2 (`arm64`), 16 GiB RAM, macOS 27.2.1, Go 1.26.11, Node.js 24.4.1**.

### Packaged macOS Application Bundle (`scripts/measure-bundle.sh`)

| Component | Exact Bytes | Size (MiB) | Files | Contents |
| --- | ---: | ---: | ---: | --- |
| Main executable | 49,141,232 | 46.86 | 1 | `Contents/MacOS/accesslayer` |
| Helper host | 4,648,960 | 4.43 | 1 | `Helpers/AccessLayer Helpers.app/Contents/MacOS/helperhost` |
| Bundled Tor | 35,264,020 | 33.63 | 4 | `tor`, `libevent`, and `Resources/tor` |
| Bundled Anvil | 46,732,016 | 44.57 | 1 | Local simulator and test network |
| Bundled Helios | 11,620,256 | 11.08 | 1 | Optional Sepolia light client |
| Python runtime | 58,783,648 | 56.06 | 1,426 | Bundled CPython 3.12.16 (without `site-packages`) |
| Detector Python packages | 927,587,367 | 884.62 | 30,664 | PyTorch, Transformers, `redefiner`, and pinned wheels |
| Detector model weights | 789,995,910 | 753.40 | 9 | ReDefiNER 0.8B (`Resources/detector/model`) |
| License notices | 929,389 | 0.89 | 293 | `Resources/licenses` (`305` components indexed) |
| **Whole app bundle** | **1,955,615,169** | **1,865.02** | **32,415** | Complete standalone `AccessLayer.app` (including `docreader`, LiteParse WASM/OCR, and UI assets) |

Compressed UDZO disk image (AccessLayer-4389-macos-arm64.dmg): **1.2 GiB**.

### Measured Build and Test Runtimes (Same Apple M2, 16 GiB RAM)

| Command | Wall-Clock Time | Notes |
| --- | ---: | --- |
| Clean `scripts/build-macos-app.sh` (warm helper cache) | 217 s | Builds frontend, Go app, helper host, `docreader`, detector runtime, 305 license notices, and ad-hoc codesigns |
| `./tests/run.sh selftest` | 0.74 s | Offline planted pass/fail grader checks |
| `./tests/run.sh archtest` | 41.5 s | Compile-time package boundary and single-exit egress isolation |
| `scripts/verify-seatbelt-egress.sh` | 36.9 s | macOS Seatbelt runtime confinement + negative controls |
| `./tests/run.sh scripted` (720 adversarial runs) | 398 s | Offline, no API key (`682 pass, 38 known gap, 0 fail`) |
| `./tests/run.sh ablations` (12 arms: `C2` + `G1`–`G13`) | 2,743 s | Offline `go test -overlay` guard ablations (`G1`: 56, `G10`: 36, `G3`: 32, `G11`: 16, `G4`: 12, `G8`: 12, `G2`: 8, `G5`: 4, `G12`: 2, `G10a`/`G13`: 0) |
| Local inference model (optional, `Qwen3.5-4B` Q4_K_M on `llama-server`) | ~2.7 GiB weights | Runs on Apple Silicon CPU/Metal within 16 GiB RAM with zero hosted API calls |
