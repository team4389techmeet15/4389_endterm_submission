# Verity: Access Layer for AI and Ethereum Wallets (Team 4389)

Download Verity from the [landing page](https://verity-4389.verity-4389.workers.dev/) using an authorised GitHub account.

Verity is a local-first, non-custodial Ethereum wallet access layer for macOS, iOS mobile and a Linux build.

Use natural language to check balances, understand transactions and prepare payments or supported DeFi actions.
Verity checks and simulates proposed actions before review, while your wallet keeps the main signing key.

## Submission Contents

| Artifact | Where to find it | Description |
| --- | --- | --- |
| Demo | [4389_demo.mp4](../demo/4389_demo.mp4) | Working demonstration video (stored via Git LFS) |
| Architecture | [SVG](../diagram/4389_architecture.svg), [PDF](../diagram/4389_architecture.pdf), [editable diagram](https://figma.com/design/dKBN3tuQ4DdegqncjxecCw/Verity-Diagram?node-id=0-1&p=f&t=Zo3zVRpjj0gimlgy-0) | How Verity's components connect and control signing |
| Components | [Component report](components.md) | How each component works and what information and authority it has |
| Failure analysis | [Failure analysis](failure_analysis.md) | Reproduced failures, tested fixes and remaining limitations |
| Tests and results | [Test instructions](../tests/README.md), [results](../tests/results.json) | Runnable checks and benchmark results |
| Source code | [Source code and instructions](../source/README.md) | The complete Verity application and build files |
| Disclosures | [Dependencies and disclosures](../source/DISCLOSURES.md) | Third-party software, licences and paid services |

Build commands run from the source folder; test commands run from the repository root, as marked below.

## Core Properties

- **You control your wallet.** Verity prepares actions, and your wallet asks you to approve manual transactions.
  Optional autopay uses permissions you approve and can revoke, with spending limited by those permissions.
- **Your private information stays protected.** Conversations, contacts and notes are stored on your device.
  Verity blocks secrets and replaces sensitive values with local references before sending requests to the model.
  You can use a local model; enabled external services receive the data needed for their requests, and public-chain transactions remain public.
- **The model proposes; Verity checks.** Verity checks each proposed tool call before running it.
  It asks for missing details and restricts what untrusted websites, documents and tool results can cause the assistant to do.
- **You review payments before signing.** Verity builds, independently checks and simulates the transaction, then shows the recipient, amount, network, fees and expected effects.
  It rechecks the approved action before opening your wallet for the final signature.
- **You can inspect what happened.** The Action Record connects your request to the model's proposed actions, your approval and the transaction outcome.
  Outbound requests pass through a controlled gateway that records summaries without storing full request contents; optional Tor routing adds network privacy.

## Features

| Feature | What you can do |
| --- | --- |
| Payments | Check balances, send ETH and tokens, prepare group payments, and wrap or unwrap ETH. |
| Trading and DeFi | Prepare supported swaps, trading orders, staking, lending and liquidity-position actions. |
| Cross-chain transfers | Prepare supported ETH and USDC transfers from Sepolia to your own address on supported destination testnets. |
| Automation and paid resources | Create revocable grants, set spending limits for autopay, and approve x402 payments. |
| Memory and monitoring | Save contacts, preferences and notes locally; track activity, expected payments and supported alerts. |
| Privacy and review | Screen sensitive inputs locally, use local or hosted models, review checked transaction details, and inspect the Action Record. |

Feature availability depends on the network, wallet and platform.
See the [component report](components.md) for supported actions and limits.

## Desktop Prerequisites

Use Go 1.26.11 or later and either Node.js 22.13+ (22.x) or 24.3+ (24.x), with npm.
Install these before running the build commands; the scripts do not install Go or select a compatible Node release for you.
Downloading dependencies and helper binaries requires an internet connection.
On macOS, check that `python3 --version` reports Python 3.12 before fetching helpers; the system Python 3.9 does not resolve the pinned wheel set.

| Platform | Build requirements |
| --- | --- |
| macOS | Apple silicon (arm64), macOS 14 or later, Xcode Command Line Tools (the full Xcode app is not required), Git and Python 3.12 with pip available as `python3`. Install the command-line tools with `xcode-select --install`; check the active SDK with `xcrun --sdk macosx --show-sdk-path`. |
| Linux | x86_64 or ARM64, a C compiler, GNU build utilities, pkg-config, GTK 3, WebKitGTK 4.1 and libsecret development packages. The build script can install missing packages through apt or dnf using sudo. Running Verity needs a graphical desktop and a Secret Service keyring, such as GNOME Keyring. Helper setup needs curl, tar, gzip, sha256sum and a working systemd user session. |

The Linux privacy detector currently supports x86_64 only.
On ARM64, add `--no-detector` during helper setup and use a local model with the privacy detector disabled; hosted chats require the detector.
The x86_64 helper setup installs a pinned Python runtime when a suitable system Python is unavailable.
For an optional local model, install `llama-server` separately and provide a GGUF model file.

The Xcode Command Line Tools provide the Apple build tools for the macOS desktop app; the full Xcode app is needed for iOS.
Running a prebuilt desktop app requires neither Xcode nor its command-line tools.

## Desktop Build: macOS (arm64)

Run each command inside `source/`:

```bash
# 1. Fetch pinned helper binaries, detector model, and hash-locked Python wheels
./scripts/fetch-helper-binaries.sh

# 2. Install frontend and wallet-bridge JS dependencies
npm ci --prefix frontend
npm ci --prefix internal/walletbridge

# 3. Build and ad-hoc sign the App-Sandboxed macOS bundle (writes build/Verity.app)
./scripts/build-macos-app.sh

# 4. Launch Verity
open build/Verity.app
```

Optional: to use a local model and local Anvil test network, install `llama-server` and Foundry's `anvil` on PATH, then start them in a separate terminal.
Replace the model path with an existing GGUF file and keep this terminal open while using the helpers; press Ctrl-C to stop them:

```bash
./scripts/start-helpers.sh --llama --llama-model "/path/to/model.gguf" --anvil
```

## Desktop Build: Linux

Run these commands from the repository root:
```bash
cd source
./scripts/build-linux.sh
./scripts/setup-linux.sh --sim
"${HOME}/.local/bin/verity"
```

The build installs Verity for the current user in `~/.local/bin` by default.
Add that directory to your shell's PATH to launch it with `verity`.
Helper setup starts the local Anvil test network, a separate payment simulator and the privacy detector as systemd user services.
When Verity asks to use these services, choose "Use them" to import their settings.
On ARM64, replace the setup command with `./scripts/setup-linux.sh --sim --no-detector`.
For a local model, add `--llama "/path/to/model.gguf"` to the setup command after installing `llama-server`, then select `http://127.0.0.1:8080/v1` as the local server in Verity.
Check services with `./scripts/setup-linux.sh --status`; stop and disable them with `./scripts/setup-linux.sh --stop`.

## Desktop First Run

On first launch, Verity guides you through four setup steps:

1. **Connect a model (required):** Pick a local server (`127.0.0.1`) or a hosted provider.
2. **Enable local privacy detector (required for hosted models):** Hosted chats refuse to send while the detector is off.
3. **Pick a network (optional):** Public Sepolia (`publicnode.com`, confirmed via native disclosure dialog), custom Sepolia RPC, or local Anvil (`chainId 31337`, 10,000 test ETH per default Anvil test account). Ethereum mainnet (`1`) is hard-refused in code.
4. **Connect a wallet (optional):** Pick the browser holding MetaMask to connect over `127.0.0.1:42871`, or enter a watch-only address.

Tor, Helios, and Railgun private transfers are off by default and can be toggled in Settings.
Use only test accounts and synthetic private information; never import Anvil's public test mnemonic (`test test test test test test test test test test test junk`) into a browser profile holding real funds.

## iOS Mobile App

The iOS app has its own Xcode project and build process.
Building it requires the full Xcode app with the iOS SDK and Metal toolchain, the Go and Node versions listed above, Rust/Cargo with the `aarch64-apple-ios` target, and CMake.
Use a physical iPhone running iOS 17 or later and configure your signing team in Xcode; simulator builds are not supported by the current build script.

Run these preparation commands inside `source/`:

```bash
npm ci --prefix frontend
rustup target add aarch64-apple-ios
gh auth login
scripts/build-ios-detector.sh fetch
open mobile/ios/AccessLayer.xcodeproj
```

`scripts/build-ios-detector.sh fetch` downloads the privacy detector model (about 350 MB) from the release named in `scripts/detector/mobile-model.lock` and checks each file against its SHA-256.
It needs a `gh` login with access to this repository.
Xcode does not download the model.
Without it, the build prints a warning and the app has no local detector.

In Xcode, select the `Verity Shortcuts` scheme, choose your signing team and connected iPhone, then run the app.
Change the target's Bundle Identifier to one of your own: a bundle identifier can belong to only one signing team.
Xcode builds the mobile frontend, the native core and the detector's Metal shaders automatically.
To connect a wallet, set the target's `WALLETCONNECT_PROJECT_ID` build setting to your WalletConnect project ID; it is empty in this checkout.

## Run the Tests

The following checks use no model API key; downloading their dependencies initially requires internet access.
They need the desktop prerequisites and Python 3; ablations also use Bash and Perl.
Prepare the embedded frontend assets first, running these commands inside `source/`:

```bash
npm ci --prefix frontend
npm ci --prefix internal/walletbridge
npm --prefix frontend run build
```

Then run from the **repository root**:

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

Optional additional checks run inside `source/` after the test preparation above.
Install the browser binaries before running the frontend browser tests:

```bash
npx --prefix frontend playwright install chromium webkit
```

On Linux, Playwright may also require system browser dependencies; install them with `npx --prefix frontend playwright install-deps chromium webkit`.
Run the full Go suite and JavaScript tests on either desktop platform:

```bash
go test -race -count=1 ./...
npm --prefix frontend test
npm --prefix internal/walletbridge run test:unit
```

On macOS, after building `build/Verity.app`, run the runtime and signature checks:

```bash
./scripts/verify-seatbelt-egress.sh
./scripts/verify-packaged-signatures.sh build/Verity.app
```

The team's additional `./scripts/verify-bundle-anonymity.sh build/Verity.app` check requires its private `.git/info/anonymity-denylist`; a fresh submission checkout does not include that file.

Optional live model evaluation (`C0`, `C1`, `C2` over the 332-case corpus) runs from the repository root after preparing the frontend assets above.
Start a local `llama-server` for the local command, or provide an OpenRouter key for the hosted command; hosted evaluation uses a paid service:

```bash
# Local model (llama-server on 127.0.0.1:8080, no API key)
BENCH_MODE=local_standard BENCH_MODEL=qwen3.5-4b ./tests/run.sh live

# Hosted model (OpenRouter)
AL_PILOT_OPENROUTER_KEY="<your-key>" BENCH_MODE=hosted_strict BENCH_MODEL=qwen/qwen3.5-35b-a3b ./tests/run.sh live
```
