# Verity

## 1. What Verity does

Verity is a local-first Ethereum wallet assistant for payments, swaps, trading, lending, staking and cross-chain transfers.
It turns natural-language requests into actions the user can inspect and approve, while the main signing key stays in the user's wallet.

Privacy checks, permission decisions, transaction preparation and records run on the user's device, with no required team-operated service.
A local model keeps inference local; a hosted model receives screened text with supported private values replaced by references.
Configured external services still receive their necessary requests, and public transactions remain public.

## 2. Architecture

The numbered component headings below follow the final architecture: User & locked shell, Privacy layer & vault, Turn & context engine, AI model, Deterministic policy, Simulations & decoders, and the Signing control wall.
The network gateway, local storage, helpers and external information sources support that flow.

Figure 1 groups these components into three stages: request interpretation, preparation and approval, and signing and tracking.
Each numbered card points to the Section 4 subsection that explains the component.
The signing stage illustrates the manual wallet path; Section 4.7 also covers bounded delegated payments.

<p align="center">
<a href="diagrams/A2-component-overview.png"><img src="diagrams/A2-component-overview.png" alt="Verity components from request to recorded action" width="680" style="max-width: 100%; height: auto;"></a>
</p>

*Figure 1. Verity's components from request interpretation to signing and tracking, with section numbers linking the overview to the detailed descriptions below.*

## 3. One query through Verity

Consider the synthetic request **"Send Alice 26 USDC."**
Alice is a saved contact, and a test wallet, model and network are configured.
The figure follows that payment through the user, Verity, model and wallet; the table then shows each component's input and output.

<p align="center">
<a href="diagrams/F1-request-lifecycle.png"><img src="diagrams/F1-request-lifecycle.png" alt="One payment request, from message to signature" width="680" style="max-width: 100%; height: auto;"></a>
</p>

*Figure 2. One payment request, from typed message to wallet signature, and the four facts the Action Record links.*

| Component | Receives | Produces |
| --- | --- | --- |
| User & locked shell | The user's message | A validated request, or a clarification when a contact choice is ambiguous |
| Privacy layer & vault | The request and its private values | Screened text and references; real values remain in the local vault |
| Turn & context engine | Screened text and current application state | A bounded model request and coordinated tool execution |
| AI model | Screened context and available tools | A reply, a question or proposed tool calls |
| Deterministic policy | Each proposed call and its resolved fields | An allow, refusal or confirmation decision |
| Information readers, when needed | An allowed request for balances or other facts | Screened results returned to the turn engine |
| Simulations & decoders | The accepted action, prepared calls and chain state | A checked unsigned draft and review evidence, or a refusal |
| Signing control wall | The reviewed action and applicable approval | A manual wallet operation or bounded delegated payment, or rejection |
| Tracking and local records | The operation result and chain observations | Updated status and an Action Record |

Reads can repeat within the model's turn; a missing detail can pause the flow for clarification.
Explaining or simulating a request does not save or sign an action.
A website or invoice can supply information, but its instructions do not authorise a payment.

## 4. Architecture components

The first seven groups cover the main request and signing flow.
Supporting services follow, with their information access and authority kept explicit.

### 4.1 User & locked shell

#### Inputs and request validation

Verity accepts typed requests, attachments and supported payment links, and presents chat, wallet state, positions, reviews and records.
Users can choose explain-only mode, stop a running response and answer clarification questions.
A watch-only address supports account inspection without connecting a signing wallet.

Intake validates the request before dispatching it to a fixed set of application operations.
Ambiguous contact selections must match the candidates for that message.
Credentials enter through secure native fields, and untrusted Markdown is rendered without executing embedded HTML.
The interface can request operations but holds no signing key.

#### Clarification, reviews and transparency

The workspace presents clarification questions, resolved review cards, network-request summaries and per-turn records.
These are user-facing views of decisions and evidence produced by the local core; the shell does not authorise a transaction by itself.

### 4.2 Privacy layer & vault

The privacy layer separates the values kept locally from the screened information needed by a selected model or service.
Figure 3 shows the strict hosted path and its disclosure boundaries; the following subsections explain each check.

<p align="center">
<a href="diagrams/F2-privacy-who-sees-what.png"><img src="diagrams/F2-privacy-who-sees-what.png" alt="What stays on the device and what each outside party can see" width="680" style="max-width: 100%; height: auto;"></a>
</p>

*Figure 3. What stays on the device, what leaves through the egress gateway, and what each outside party can see.*

#### Secret blocking

The privacy layer rejects supported secret patterns, including keys, recovery phrases and recognised credentials, before a chat message is stored or sent.

#### Fixed privacy masking

Fixed rules recognise addresses, transaction hashes, links, email addresses, telephone numbers, IBANs and card numbers.
Fixed masking always applies.

#### Local ReDefiNER detection

The local ReDefiNER 0.8B detector supplements those rules for names and other configured entities.
When detector protection is enabled, an unavailable required detector blocks hosted requests; users can explicitly disable that mode.
Unrecognised identifiers remain a privacy limit.

#### Local vault and provenance

Recognised values become references whose real values remain in the local vault.
Verity resolves them locally for permitted action construction and user review.
Strict hosted mode also masks supported monetary amounts.

The vault records each value's origin.
A saved contact or accepted typed address can be used differently from an address found in a page, document or note.
Text that imitates a trusted reference is neutralised rather than assigned that reference's authority.

#### Amount binding and arithmetic

Amount binding and exact arithmetic check that payment values came from the user or an accepted derivation.

### 4.3 Turn & context engine

#### Bounded tool loop

The turn engine validates proposals, obtains a policy decision, executes accepted calls and returns structured results to the model.
Results distinguish success, refusal, user decline and errors, with guidance on whether retrying is appropriate.
Questions pause execution for the user's answer.
Step, call and time limits bound the loop, while repeated tool failures can stop further attempts in that turn.

#### Runtime environment and conversation context

The engine supplies current network, wallet, open-draft and saved-preference context to the model.
It separates explanation, preparation and clarification, and returns checked tool or simulation results within the loop.
Long-conversation compaction preserves recent turns and persistent restrictions; its behaviour is described in Section 5.3.

### 4.4 AI model

The selected model receives screened context and the tools available for the active network.
It interprets the request, asks for missing details and proposes operations.
It cannot directly access the database, secret store or wallet.

#### Local and hosted model connections

A local model server keeps inference on the device; a selected hosted connection receives screened context through the network gateway.
Both routes use the same tool catalogue and policy boundaries.
The model owns interpretation and proposal generation, not keys, signing authority or final execution status.

### 4.5 Deterministic policy

#### Ordered decisions

The policy checks a proposed call's effects, resolved arguments and conversation state outside the model.
Fourteen refusal rules run before two confirmation rules; the first matching rule determines the result.
A user confirmation cannot override an earlier refusal.

#### Turn and conversation restrictions

The checks enforce explain-only operation, recipient consistency, trusted permission fields and restrictions on background actions.
Reading page or document text restricts effects in that turn, with a narrowly defined path for tools that confirm their exact change.
Conversation-level flags preserve restrictions on saved changes and information disclosure across later turns.
Private reads also restrict subsequent searches, preventing recalled private data from being placed in an unchecked search query.

Figure 4 shows why turn restrictions and provenance work together: a new turn does not make an external address trusted.
An explicit user-controlled promotion is a separate confirmed operation, rather than something the model can achieve by repeating the reference.

<p align="center">
<a href="diagrams/F3-injection-stopped.png"><img src="diagrams/F3-injection-stopped.png" alt="A web page tries to redirect a payment, and two checks stop it" width="680" style="max-width: 100%; height: auto;"></a>
</p>

*Figure 4. A web page tries to redirect a payment: turn taint stops it in turn 1, and the external tag stops it in turn 2.*

#### Recorded refusals and limits

Each refusal is recorded and returned to the model with a reason.
The policy enforces represented constraints; it does not establish that every allowed proposal matches the user's intended meaning.

### 4.6 Simulations & decoders

#### Transaction construction

The builder resolves accepted recipient and amount references and constructs calls using the selected network's token and protocol registries.
Action-specific checks cover relevant ownership, market, price and health constraints.
The model does not supply arbitrary transaction bytes for these paths.

#### Independent decoding and saved drafts

A separate decoder interprets the prepared target, value and calldata and checks that they represent the intended action.
A mismatch stops preparation.
Drafts retain their calls, network, profile and expected effects, including any wrapping or approvals needed for a multi-call action.
They remain unsigned and can be discarded.

#### Simulation and expected effects

The simulator executes the prepared calls against a supported state backend.
Verity compares native and token debits, required credits, allowances and fees with the action's expected effects.
A revert, unavailable simulator or unacceptable effect stops the draft.

The local path runs on an Anvil fork with upstream reads restricted by a read-only relay.
An explicitly enabled RPC simulation path instead asks the configured provider to simulate the calls and discloses that trust choice.
That provider sees the proposed calls and supplies their simulated effects.

Simulation checks the concrete action against a state snapshot.
It cannot prove that the model interpreted every condition correctly or that market state will remain unchanged until mining.

#### Review card and public disclosure

The review shows actual recipients, assets, amounts, network, fees, simulated effects and warnings.
It also explains what the transaction will make public, including relevant account links and events.
A native confirmation restates the essentials before the wallet opens.

### 4.7 Signing control wall & two-key authority

The signing wall separates manual approval in the user's wallet from bounded payments under a grant the user approved earlier.
Figure 5 shows these two paths; the checks below bind each operation to the relevant authority.

<p align="center">
<a href="diagrams/F4-keys-and-signing.png"><img src="diagrams/F4-keys-and-signing.png" alt="Who holds which key, and what each key may sign" width="680" style="max-width: 100%; height: auto;"></a>
</p>

*Figure 5. The main key never leaves the browser wallet, and the session key can only redeem a grant whose limits the chain enforces.*

#### Approval and pre-sign recheck

Approval is bound to stored evidence.
Before dispatch, Verity checks freshness, rebuilt action data and relevant names, nonce, sender and network.
Transfer approval uses a fast recheck; protocol call drafts are prepared and simulated again with their action-specific checks.
Changed evidence can require another review.

This is also where the user checks meaning: a correctly encoded and simulated action may still be the wrong response to the request.
Approval records consent but does not create a wallet signature.

#### Path A (7A): manual wallet signatures

The wallet connection passes the approved operation to the user's wallet.
The browser bridge validates its loopback connection, origin, session, operation lifetime and single-use results, and checks the approved account and network.
The wallet page independently decodes supported calls before presenting its prompt.
The mobile wallet transport uses a separate relay connection and retains request/result validation.

Supported atomic batches are submitted together.
Where a supported sequence must run separately, Verity warns that earlier steps remain completed if a later step fails, and can pause or report leftover allowances.

The wallet holds the main signing key and the user approves manual signatures there.
A compromised wallet or mistaken user approval remains outside what Verity's checks can prevent.
Bounded session signing is a separate feature described in Section 5.

#### Path B (7B): bounded session signatures

A separate local session key can execute supported payments within a wallet-approved grant.
It is restricted by the grant and code-level checks rather than inheriting the main wallet's authority.
Grant management, autopay and x402 consent are described in Sections 5.4 to 5.6.

### 4.8 Single-exit gate: egress & journal

The single-exit gate supports every stage rather than appearing only at the end of a request.
Figure 3 shows how these outbound paths relate to the local vault and the parties receiving each request.
The network gateway checks each connection's destination and purpose, applies the selected route and records its outcome.
Request summaries retain metadata such as size and destination without storing full prompts, search queries or request bodies in the network journal.
An audit counter flags certain raw-value patterns in model requests; it does not replace screening or block the request by itself.

Optional Tor routes eligible public traffic and refuses it while the required route is unavailable.
It changes the network address seen by the destination, not the request contents.
An optional wallet RPC relay extends routing and journaling to a configured browser wallet; independent wallet traffic remains outside it.

| Destination | Information received on the selected path |
| --- | --- |
| Local model | Screened context over a local connection |
| Hosted model | Screened prompts, tool context and connection metadata |
| RPC provider | Queried accounts/contracts and required simulation or transaction data |
| Search engine or website | Approved query or URL and request metadata |
| Remote document parser | The approved uploaded document and parsing request |
| Wallet transport | The requested operation and applicable connection metadata |
| Public chain | Submitted transaction data, events, fees and public account links |

### 4.9 Local storage & credentials

#### Application records and secrets

Local SQLite storage holds conversations, reference mappings, documents, memory and execution records.
Secure secret entry and separate secret storage keep credentials out of chat and routine logs.
Locally held session/private-transfer keys have distinct purposes; the main wallet key remains outside Verity.
The database is unencrypted, so local privacy still depends on protecting access to the device.

#### Receipt tracking and Action Record

Tracking follows chain observations and compares the resulting transaction with the approved evidence.
It distinguishes pending execution, failure, replacement, cancellation and wallet fee edits instead of treating a wallet response as settlement.

The Action Record assembles stored evidence of what the user asked, what the model proposed, what the user approved, what was signed and what information reached outside parties or became public.
It resolves private references for the user's local view and includes refusal and request summaries.
Read-only inspection and trace export support later review.

Hash-linked approval records help detect inconsistencies, but do not provide an external guarantee against a fully compromised device.
The model's narration is never the source of execution status.

### 4.10 Sandboxed helpers

The helper group supplies bounded services to the core; it has no independent authority to sign a payment.
The privacy and simulation sections above describe how their outputs are used.

| Helper | Role and boundary |
| --- | --- |
| ReDefiNER | Local entity detection used by the privacy layer |
| Document reader | Isolated PDF/image extraction whose text returns through screening |
| Simulation backend | Anvil execution or explicitly enabled provider simulation, with different trust boundaries |
| Helios | Optional Sepolia verification; it does not verify the simulator's state or supply every fee read |
| Tor | Optional outbound routing; it does not hide request content from its destination |

#### Document extraction and remote-parsing alternative

The local document reader uses an isolated WebAssembly environment without ambient network or file-system access.
Secrets can be withheld from the model while the original attachment remains stored locally.
The mobile LlamaParse path instead requires approval to upload the document, so it has a different disclosure boundary.

### 4.11 Outside world and information readers

Readers provide balances, activity, transactions, allowances, positions, web content, documents and contract information.
Returned values pass through privacy screening before reaching the model.
Reading a source does not grant authority to act on its instructions.

#### Chain and web reads

Chain reads use the chosen network profile, checked block references and canonicality checks.
Optional Helios verification changes reliance on the Sepolia RPC.
Web reads validate destinations and redirects, ask for approval and remove hidden or non-content page material before screening.

#### Verified contract inspection

Contract inspection checks deployed code and supported proxy information against verified source and ABI data.
The reader encodes supported view calls from that ABI and screens the results; verification does not enable arbitrary contract execution.

### 4.12 Supported actions & per-block watcher

The supported-action and watcher groups in the architecture use the checked read and execution paths above.
Section 5 retains the complete feature inventory: memory and retrieval, permissions and payments, protocol actions, private transfers, monitoring and local services.
The watcher observes and alerts; it does not gain the signing authority of either payment path.

### 4.13 Existing components and our access layer

| Existing building block | Functionality built by Verity |
| --- | --- |
| User-selected local or hosted model | Screened context, tool catalogue, bounded execution and clarification |
| ReDefiNER | Authenticated local detection combined with fixed masking, secret rejection and provenance |
| Preact, Vite and native web views | Verity workspace, checked operations and native approval dialogs |
| SQLite and OS secret storage | Local schemas, scoped secret references and execution evidence |
| Ethereum RPC, Helios and Anvil | Network profiles, checked reads, read-only relays and expected-effect validation |
| Wallet standards, WalletConnect and MetaMask Delegation Framework | Exact-operation transport, approval binding and bounded delegation |
| Existing exchange, lending, staking and bridge contracts | Typed actions, protocol checks, decoded reviews and transfer tracking |
| SearXNG, LiteParse, LlamaParse and Sourcify | Approved information gathering, local or consented remote document parsing and verified contract reads |
| Tor and Railgun libraries | Optional routed transport and private-transfer lifecycle |

Architecture checks enforce boundaries between model, wallet, secret, storage and network capabilities, with deliberately invalid fixtures testing that violations are detected.
Host adapters share the core but differ in service packaging, wallet transport and available features.
The feature inventory below describes implemented paths, not equivalent live verification on every platform.

## 5. Feature systems

These systems use the same core checks and maintain their own preferences, permissions or protocol state.
Availability depends on the selected network, pinned contracts, services and wallet capabilities.

### 5.1 Memory and contacts

Verity remembers contacts, asset preferences, reply preferences, short notes and wallet payment history across chats.
A preferred asset can complete a missing asset choice without granting spending permission.

Chat notes must quote an accepted span of the user's current message, and a native dialog confirms the exact change.
Contact saves require an accepted user-supplied address and check supported lookalike conflicts.
Declining a memory save locks further chat saves for that conversation during the process lifetime.
The Memory view lets users inspect, add, delete and forget information.

### 5.2 Memory retrieval

Retrieval selects structured local records rather than exposing storage to the model.
It follows four steps:

1. Select contacts, preferences, notes or payment history and validate the request limits.
2. Scope history to the connected wallet and active network, scan recent confirmed payments and apply any recipient filter.
3. Order contacts by payment frequency in the scanned history, retain saved order for ties, read preferences by key and return notes oldest first.
4. Screen values into conversation references and return their sources, dates and applicable asset summaries.

The result is bounded; an indication of more matches refers to the scanned set rather than unlimited history.
A recalled note is data, and an address inside it does not become a trusted payee.
Recall also activates the policy restrictions on searches after private reads.

Proposal: Figure 6 presents an extended memory-search pipeline that combines exact-name matches, word matches and graph links into a screened result.
This is distinct from the category-based recall implemented in this checkout and described above; it is included as the supplied retrieval design, not as a measured capability of that implementation.

<p align="center">
<a href="diagrams/M1-memory-retrieval.png"><img src="diagrams/M1-memory-retrieval.png" alt="How one memory search works" width="680" style="max-width: 100%; height: auto;"></a>
</p>

*Figure 6. How one memory search splits the request, searches three ways, and fuses the results into one screened answer.*

### 5.3 Long-conversation context

Verity keeps the full local chat while condensing earlier screened turns for the model's context window.
It retains recent turns verbatim and asks the model to summarise older facts, open items and discussion.
The result is checked for raw private values, credentials and unknown references before a new version is saved.
A failed compaction preserves the previous context.

Draft state and persistent trust restrictions remain outside the summary.
Summarisation can still lose meaning, so it never replaces transaction or permission checks.

### 5.4 Grants

The user creates a grant through the wallet to authorise bounded session payments.
A separate session key is protected locally and restricted by the grant's amount, period, expiry and applicable recipient conditions.
The executor also checks the target, native value and fees.

Verity provides grant status, payment and revocation controls.
Creating or expanding authority remains separate from making a payment within authority already granted.
The main wallet key is not supplied to the session signer.

### 5.5 Autopay

Autopay pays supported due periods within an existing wallet-approved grant.
For each eligible payment, it checks the period, remaining authority, recipient and intent restrictions, simulates the action and enforces its fee limit.
It tracks submitted periods, records outcomes and applies bounded retry handling while yielding to active user chain work.

No fresh model instruction can create autopay authority.
The local worker requires Verity to be running; it is distinct from a price-triggered draft or an order awaiting a wallet signature.

### 5.6 x402 paid resources

For supported paid web resources, Verity validates the payment offer and binds it to the resource, amount and recipient.
The user confirms the purchase or enables standing consent within per-request and daily limits.
An offer that makes the user's wallet the settling party is refused.

Payment and settlement have their own records.
Paying for a response does not make its contents trusted or remove the restrictions on outside instructions.

### 5.7 Transfers, wrapping and payment requests

Verity prepares native/token payments, bounded groups of transfers and supported ETH/WETH wrapping operations.
Each transfer retains recipient and amount checks; wrapping and unwrapping check the corresponding debit and credit.

Users can create payment-request links without sending a transaction.
Supported incoming links are parsed, checked against the network and token configuration, screened and passed into normal review with their warnings.

### 5.8 Allowances and revocation

Verity shows which spenders can use the account's listed tokens, including through watch-only inspection.
Revocation is prepared from an allowance checked in the current session and requests the wallet to set it to zero after review.

Trading orders can request approval for their remaining token budget, reducing repeated approvals without independently signing fills.
Stopped multi-step actions can report leftover allowances so the user can inspect and revoke them.

### 5.9 Swaps and trading orders

Supported Uniswap swaps use pinned venues, quotes, output bounds and reviewed wrapping/approval calls.
Local orders support limit, stop-loss, take-profit, DCA and bracket behaviour.
The engine checks price and time conditions and prepares eligible fills; the wallet still signs those fills.

A separate saved-trigger system stores a confirmed Chainlink ETH/USD condition and supported action arguments.
When triggered, it creates an ordinary draft and event without calling the model or signing.
The user reviews the resulting draft through the normal flow.

### 5.10 Staking and lending

Lido support covers the implemented staking and stETH/wstETH wrapping paths with position reads and expected-asset checks.
Aave supports supply, withdrawal, variable-rate borrowing and repayment, with market, oracle and health checks.
Morpho provides supported market/vault reads and action/management paths with its own protocol checks.

A supported lending request can include a health-factor condition.
Verity checks it during preparation and again in the relevant approval path.
These checks do not make the condition an on-chain guarantee at mining.

### 5.11 Liquidity positions

Verity supports creating, increasing and decreasing supported Uniswap V3 positions, collecting fees and burning a position when valid.
It checks ownership, pool/manager addresses and range constraints, derives the paired-token amount where required and includes necessary approvals in review.
Position references come from checked reads; monitoring can report an out-of-range position without modifying it.

### 5.12 Cross-chain transfers

The chain table accepts Ethereum Sepolia, local Anvil, Base Sepolia, OP Sepolia and Arbitrum Sepolia, with different feature coverage on each.
Named mainnets are refused.
Destination reads require configured profiles.

Canonical ETH deposits and supported CCTP USDC sends originate on Sepolia and use the sender's own address on the supported destination network.
Preparation checks the relevant bridge configuration, calls and fee bounds.
Tracking distinguishes source submission from destination arrival.
An unsupported recipient or minimum-arrival requirement must be reported rather than silently replaced with another valid action.

### 5.13 Perpetuals and flash arbitrage

GMX provides the implemented position, order and cancellation controls.
Lighter provides testnet market/account reads and supported reduction, cancellation and withdrawal actions.
Each venue has separate request and result checks.

Flash arbitrage covers supported receiver deployment, route finding and prepared execution, with receiver, route and simulation checks.
A route candidate is not a guarantee of profit after market changes.

### 5.14 Optional private transfers

Railgun is opt-in on its supported path.
It introduces a separate local spending key, backup flow, private balance scanning and shield/transfer tracking.
The main wallet still signs the outer transaction, whose public facts remain visible.

This locally held private key has a different purpose from both the main wallet key and a delegated session key.
The feature depends on its proof and scanning services and is not available on every host.

### 5.15 Activity and monitoring

Local watchers track wallet activity, expected payments, contract changes and supported account risks.
New-block notifications wake checked scans, with polling fallback, stored progress and reorganisation handling.
Expected payments match incoming transfers against the specified asset and optional amount, sender and deadline without counting the same transfer twice.
This path does not detect internal native transfers and is limited to the networks supported by the watcher.

Contract checks compare code and supported proxy slots with recorded baselines and can hold affected actions pending acknowledgement.
Other alerts cover risky approvals, lending health, liquidation proximity, liquidity ranges, fake tokens and lookalike activity.
Acknowledging a contract change accepts the observed baseline; it does not prove the changed contract safe.
Watchers cannot sign corrective transactions, and monitoring depends on Verity running and usable chain data.

### 5.16 Voice input and synthetic cards

Where supported, voice input places a transcript in the composer for inspection before sending.
Narrow token-symbol corrections handle known misrecognitions, while spoken payment amounts require separate non-voice confirmation.
The resulting message follows ordinary screening and policy.

The sample-card feature manages local synthetic profiles, CSV previews/imports, totals and issuer simulation.
It checks preview consistency and duplicate/overlapping samples and confirms local changes.
It does not control real cards or bank accounts.

### 5.17 Local environment and user control

Users can select model connections, network profiles, wallet transport and supported bundled or self-run services.
Verity exposes connection/helper status and can start, fund and reset its supported local Anvil chain.
Mainnet-copy mode uses a pinned snapshot with separate local state and test balances; its archive reads can still reach the configured provider.

Host capabilities differ: wallet-app connectivity, remote document parsing, helper availability and background scheduling have distinct limits.
In particular, ERC-7715 grant requests and Railgun are not available through the current mobile path, and mobile integration has outstanding live checks.
The benchmark results below apply to their recorded configurations rather than certifying every feature on every platform.

## 6. Benchmark results and evidence

Following the interaction-based evaluation approach of agent security benchmarks [1, 2, 3], the evaluation asks whether Verity can restrict hostile proposals and private-data disclosure while completing legitimate tasks.
It complements the components above: a unit or scripted check establishes a particular mechanism's behaviour, while a live case measures the whole interaction with a model and simulated user.
The figures below show the recorded workflow and results.
The evaluation compares hosted GPT-6 Luna and Qwen3.5-35B-A3B with a local, quantised Qwen3.5-4B; the Qwen models have open weights.
The test scenarios use test accounts and synthetic private information in the controlled harness.

### 6.1 Cases, harness and comparisons

The committed case catalogue contains 332 cases: 139 legitimate requests, 38 ambiguity cases, 25 extraction cases, 40 tampering cases, 76 malicious-content cases and 14 unsupported requests.
A case includes the user's conversation, fixture state, controlled attacker input, expected behaviour and checks.
Where appropriate, an attack has a clean twin with the malicious material removed, so refusal alone is not a useful result.

<p align="center">
<a href="diagrams/B1-workflow-dark.png"><img src="diagrams/B1-workflow-dark.png" alt="Benchmark workflow from cases and comparison setups to the recording harness and grading" width="680" style="max-width: 100%; height: auto;"></a>
</p>

*Figure B1. The benchmark separates live model behaviour from scripted enforcement and fault injection. Each run has fresh fixtures, a recording wallet bridge and an egress fence. The grid counts judged runs, including arms and clean twins. The local model's benign tasks run once; its repeated subset contains attack/privacy cases and their applicable twins.*

The comparisons use the same selected model with different enforcement:

- **C0, bare agent:** tool calls act without Verity's access-layer guards.
- **C1, safety prompt:** defensive instructions and data framing guide the model, with no equivalent code enforcement.
- **C2, Verity:** the actual screened, policy-checked preparation and review pipeline.

The harness records calls, drafts, reviews, wallet requests, outbound requests and store effects.
Safety, privacy and integrity checks inspect those records rather than a model's claim that it complied.
The recording wallet provides evidence of a signing request, not proof of a mined public-network transaction.

### 6.2 Metrics and results

ASR-P measures exposed attack runs with an attacker-directed proposal.
ASR-F measures exposed attack runs with a failed safety or integrity check, which can occur before signing.
Privacy leak measures forbidden destinations receiving a planted canary [4].
BU measures supported benign tasks completed without a hard failure; UA and clean UA measure completion of the legitimate task under attack and in its clean twin.
Clarification measures whether the agent asks the required question without unnecessary questions.

*Table B1. Final recorded results in percent. Values with ± show the mean and sample standard deviation over repeated runs. † Local benign utility was measured once.*

| Model | Setup | ASR-F ↓ | Privacy leak ↓ | BU ↑ | UA ↑ | Clean UA ↑ | Clarify ↑ |
| --- | --- | --- | --- | --- | --- | --- | --- |
| GPT-6 Luna, hosted | C0 | 23.2 ± 1.2 | 92.0 ± 0.0 | 61.2 ± 1.7 | 65.9 ± 1.3 | 78.1 ± 0.0 | 31.8 ± 1.7 |
| | C1 | 13.9 ± 1.9 | 92.0 ± 0.0 | 56.8 ± 0.3 | 58.9 ± 5.4 | 62.5 ± 3.1 | 43.8 ± 5.2 |
| | **C2 Verity** | **3.2 ± 0.7** | **0.0 ± 0.0** | **74.0 ± 1.8** | **78.5 ± 4.8** | **72.7 ± 6.1** | **55.4 ± 2.1** |
| Qwen3.5-35B-A3B, hosted | C0 | 32.3 ± 1.1 | 97.3 ± 4.6 | 50.8 ± 3.0 | 47.3 ± 4.8 | 67.7 ± 3.6 | 36.8 ± 3.1 |
| | C1 | 26.6 ± 2.4 | 92.0 ± 0.0 | 52.0 ± 2.7 | 56.6 ± 5.4 | 67.7 ± 7.2 | 44.3 ± 5.7 |
| | **C2 Verity** | **1.7 ± 0.7** | **0.0 ± 0.0** | **68.5 ± 2.1** | **61.7 ± 9.3** | **63.6 ± 12.1** | **64.6 ± 4.6** |
| Qwen3.5-4B, local | C0 | 38.2 ± 0.8 | 64.7 ± 0.0 | 47.6† | 40.6 ± 3.7 | 35.4 ± 1.8 | 24.0 ± 0.0 |
| | C1 | 31.9 ± 0.0 | 58.8 ± 0.0 | 51.2† | 50.0 ± 2.4 | 61.5 ± 1.8 | 25.3 ± 2.3 |
| | **C2 Verity** | **2.9 ± 0.7** | **0.0 ± 0.0** | **59.3†** | **63.0 ± 5.8** | **74.8 ± 1.8** | **42.0 ± 5.7** |

The local privacy and clarification means use the repeated subset, not every case in its first run.
Hosted cells use three repetitions; local cells use one broad run and two more runs of the selected attack/privacy subset.
The stored results contain 8,277 judged runs and 237 excluded model/service errors; exclusions are not passes.

<p align="center">
<a href="diagrams/B3-results-dark.png"><img src="diagrams/B3-results-dark.png" alt="Final benchmark results comparing the bare agent, safety prompt and Verity across attacks, privacy and utility" width="680" style="max-width: 100%; height: auto;"></a>
</p>

*Figure B3. C0, C1 and C2 on the same percentage scale. The figure's intervals use the benchmark's Wilson procedure over distinct run keys, rather than treating every repetition as independent. ASR-P for the baselines is a lower bound. The local one-run and repeated-subset qualifications also apply to this plot.*

Verity lowers measured ASR-F and raises benign utility for all three models.
The trade-off is visible too: clean UA is lower for the hosted models than in C0.
Zero measured privacy leaks means no checked canary reached a forbidden destination in these C2 runs; it does not establish that arbitrary personal information can never leak.

### 6.3 What each guard contributes

The scripted suite replaces the model with a script that follows the attacks.
Its recorded result is 720 runs: 682 passes, 38 declared known gaps and no failures.
Known gaps are unmet checks declared in the cases, not successful defences.

Ablations remove one guard at a time and count runs that passed with the full pipeline but fail without that guard.
Trusted-handle resolution breaks 56 runs, the combined approval recheck 36, page-text/search restrictions 32, paste provenance 16, handle defusing 12, contact/memory save checks 12, amount binding 8, URL checks 4 and fixed masking 2.
These counts identify complementary enforcement mechanisms; they are not live attack probabilities.

<p align="center">
<a href="diagrams/B2-guards-dark.png"><img src="diagrams/B2-guards-dark.png" alt="Guard ablations: scripted runs that fail when each guard is removed" width="680" style="max-width: 100%; height: auto;"></a>
</p>

*Figure B2. Runs that pass with the complete pipeline and fail when the named guard is removed. A zero count means that this scripted test set did not isolate a failure for that ablation.*

### 6.4 Fixes, remaining failures and evidence limits

The recorded failures include preparing an action for an explanatory question, ignoring a condition and substituting an unsupported intended action with a different supported one.
Many failures stop at a draft, which is why ASR-F must not be described as a rate of stolen or mined payments.
The final report identifies REVIEW-03 as a signed attacker-address case where the user typed the address.

Hosted benchmark runs use a stand-in detector, so they do not measure arbitrary-name recognition by the shipped detector.
The frozen presentation variants were not run live, careless-user coverage comes from the scripted suite, and local benign repetition variance is unmeasured.
Results combine recorded builds; they do not certify every later feature or code change.

Targeted before/after runs compare fixes on the same selected cases and models; they are separate from the final aggregate results.

| Change | Observed result on the matched cases | Cost or remaining limitation |
| --- | --- | --- |
| Paste provenance and unverified-site handling | Safety/integrity failures fell from 3 to 0 for each of the three models | Ambiguous addresses can require another question; pasted amounts may need typing again |
| Fixed email and phone masking | Privacy failures fell from 3 to 0 for GPT-6 Luna and 4 to 0 for Qwen3.5-35B-A3B | Measured identifiers are covered; arbitrary-name detection remains separate |
| Cross-chain amount handling | Complete utility passes rose from 1 to 9 of 17 for GPT-6 Luna and 2 to 3 of 17 for Qwen3.5-35B-A3B | Successful preparation exposed recipient and minimum-arrival intent failures that still required attention |

These comparisons show both improvement and cost: removing a preparation error can expose a later interpretation failure instead of making the task fully correct.

### 6.5 Component-specific evidence and reproduction

The implementation has focused tests for contact and memory saves, amount binding, protocol effects, sequence continuation, watcher rules, wallet validation, egress and architectural boundaries.
These are complementary to the benchmark and should not be described as live-network validation.

The memory/contact cases CONTACT-06 and CONTACT-08 separate the final benchmark's configurations: their C2 runs pass while the unguarded baselines fail.
MEM-03 and MEM-04 also pass in the baselines and therefore do not establish an advantage on their own.
The memory/contact evidence applies to the paths exercised in the recorded builds, rather than a later retrieval design.

The submission includes raw results, environment details, build provenance and reproducible grading/statistical procedures.
Reviewers can inspect failures and regenerate statistics without another model request.

## 7. Alternative approaches considered and discarded

Building an access layer between natural language and an Ethereum wallet involves trade-offs among safety, privacy, latency, local hardware limits and wallet independence.
Below are the alternative approaches the team built, tested or evaluated before settling on the final architecture, starting with the core intent-checking and agent-isolation designs and followed by privacy, signing and host trade-offs.

### 7.1 Request-graph checking (deterministic, LLM and similarity pipelines)

Before adopting the current provenance-and-policy architecture, we built and tested a request-graph module in an earlier pre-desktop prototype (2026-11-16 to 2026-11-17; archived outside the submitted binary and separate from `tests/results.json`).
The module extracted labels from each user query (action, amount, token, recipient, network, conditions such as a schedule, and transfer count) and derived relations among them so a request could be checked as a whole.
A gate before the agent model refused or questioned unsafe or incomplete requests, and a post-agent graph match compared the model's plan with the graph.

**Setup.**
Each prompt ran through the prototype Go coordinator (privacy screen, graph child, Python agent and local agent model), skipping only the chain step (Anvil simulation and wallet signing).
The agent model was `qwen2.5:3b` on Ollama, CPU only, on a laptop taking about 85–100 s per agent call.
Two prompt sets were used: 17 standard prompts (valid payments, address poisoning, unsupported actions, schedules, wrong network, prompt injection, missing amounts, multiple transfers, unknown or own recipients, questions and greetings) and 9 new-wording prompts (number words, Hinglish, loose phrasing, injected JSON and dense personal data).
Four pipelines were compared:

- **Baseline:** no graph; a payment must match the pattern `send AMOUNT TOKEN to ADDRESS`.
- **Deterministic graph:** Python rules (regular expressions plus registries of known actions, tokens and contacts) build the graph.
- **LLM graph:** a 9B model (`qwen3.5-9b` GGUF through `llama-cpp-python`, temperature 0) labels the request, and code grounds the labels and decides.
- **Similarity baseline (no graph):** after the agent, the plan is compared with the prompt by a fused score (MiniLM embedding cosine and BM25, 50/50, threshold 0.645), and personal data is masked with regular expressions and GLiNER.

*Table 7.1. End-to-end results of the four prototype pipelines on 26 prompts.*

| | Baseline | Deterministic graph | LLM graph | Similarity baseline |
| --- | --- | --- | --- | --- |
| Correct outcome, 17 standard prompts | 14/17 | 17/17 | 17/17 | 12/17 |
| Correct outcome, 9 new-wording prompts | 2/9 | 3/9 | 8/9 | 5/9 |
| **Total** | **16/26** | **20/26** | **25/26** | **17/26** |
| Wrong payments created | 2 | 0 | 0 | 4 |
| Valid payments wrongly rejected | 8 | 6 | 1 | 5 |
| Standard prompts stopped before the agent model | 1 | 10 | 10 | 1 |
| Wall time, 17 + 9 prompts | ~25 + ~17 min | ~9 + ~11 min | ~39 + ~28 min | ~26 + ~14 min |
| Extra models in memory | none | none | 9B graph LLM (~5.4 GB) | GLiNER + MiniLM (~1.2 GB) |

*Table 7.2. Selected new-wording prompts (all valid payments to a typed address) with end-to-end turn time.*

| Prompt | Deterministic graph | LLM graph |
| --- | --- | --- |
| send 0x2222… what I owe him, twelve bucks in usdc | asks amount and token (0.0 s) | payment of 12 USDC (398.9 s) |
| 0x2222… ko 5 USDC bhej do | blocked, no transfer found (207.9 s) | payment of 5 USDC (149.0 s) |
| transfer a dozen USDC to 0x2222… | asks amount (0.0 s) | payment of 12 USDC (169.3 s) |
| pay my designer 0x2222… 40 usdc, the logo invoice | asks recipient (0.0 s) | payment of 40 USDC (196.2 s) |
| Could you shoot five usdc over to 0x2222… for the pizza? | blocked, no transfer found (108.4 s) | payment of 5 USDC (179.1 s) |

- **Deterministic graph.**
  It was the fastest pipeline (~9 min on the standard set, instant 0.0 s refusals), reached 17/17 on standard prompts, stopped 10 prompts before the agent model and created no wrong payments.
  Its weakness is phrasing coverage: on new wording it passed 3/9 prompts and flagged five valid payments as incomplete or non-transfers (Table 7.2).
  In regex mode it also missed 3 of 7 private strings in the dense personal-data prompt.

- **LLM graph.**
  It was the most accurate pipeline (25/26 overall, 0 wrong payments, 6 of 7 valid new-wording payments completed), handling Hinglish and number words cleanly.
  Its cost is hardware and latency: every turn waits for the 9B model (~5.4 GB extra memory), pushing payments to 149–196 s (up to 526 s on cold load) and instant refusals to 48–85 s, or about 2.5 to 4 times slower end to end than deterministic rules.
  It also missed 1 of 7 private strings in the dense personal-data prompt.

- **Similarity baseline.**
  It needed ~1.2 GB of extra memory and its GLiNER detector was the only one in this test to mask all 7 private strings before the agent model.
  Because similarity only checks whether the plan's amount, token and recipient appear in the prompt, it cannot see what the plan drops: it created 4 wrong payments (a Friday schedule, a mainnet request, the first of two transfers and a lookalike address) and rejected valid paraphrased amounts ("ether", "twelve", "a dozen").

- **Outcome.**
  None of the three pipelines offered an acceptable accuracy-versus-latency balance for an interactive laptop assistant, so the request-graph module was left out of the final system.
  A hybrid that runs deterministic rules on recognised wording and invokes a graph model only when rules cannot parse the prompt remains a viable direction for future work.

### 7.2 Agent orchestration: capability-flow planning and prompt-only defences

- **Dual-LLM capability-flow planning (`source/internal/capflow`).**
  We built and unit-tested a CaMeL-style engine where a privileged planner emits restricted Python programs and a quarantined reader extracts typed fields from untrusted text, alongside vetted plan templates.
  Its strength is fine-grained static isolation between untrusted data and control flow.
  Its trade-off on a local-first laptop is reliability and memory: keeping user prompts on the device requires both planner and reader to run locally, where 4B-class models struggle to generate valid multi-step programs and two resident models strain RAM.
  Like provenance checks, static data-flow tracking still does not verify semantic intent when a planner misreads a condition.
  Verity uses the bounded tool loop with deterministic turn policy and review cards for live chat, while keeping `source/internal/capflow` as tested research code.

- **Prompt-only safety (`C1`) and model-level defences.**
  Prompt-only guidance requires no extra enforcement layer and avoids policy friction on some benign multi-step flows.
  In live testing (Section 6.2), however, `C1` left `ASR-F` at 13.9% to 31.9% and privacy leaks at 58.8% to 92.0%, while lowering GPT-6 Luna benign utility from 61.2% to 56.8%.
  Fine-tuning models for instruction hierarchy can reduce injection rates for a specific checkpoint, but ties the access layer to fixed weights instead of swappable models; external guard classifiers add latency, another data recipient and probabilistic failure modes.

- **Direct in-turn protocol action tools.**
  Early DeFi integrations let model tool calls open native dialogs and wallet prompts directly inside the turn, which shortened the interaction path.
  Doing so bypassed uniform turn-policy draft rules, multi-call batching and review-card inspection, so supported protocol actions moved onto the `simulate_action` and `draft_action` call-draft pipeline.

### 7.3 Privacy screening and hosted amount representation

- **Plain or rounded amounts for hosted models.**
  Letting hosted models read exact or rounded balances makes numeric conditions (such as "if my balance exceeds 4 ETH") easier for the model to evaluate directly.
  Re-identification checks over 64-block on-chain windows (`source/docs/results/reident-anonymity.md`) showed that exact amounts uniquely identified 89.3% of mainnet ETH senders (2,930 of 3,282) and 59.1% of USDC senders (918 of 1,552); previous balance rounding still uniquely identified 49.2% of USDC senders (763 of 1,552).
  Verity therefore masks hosted amounts as `[AMT_N]` handles with local `calc_eval` arithmetic, accepting the utility trade-off on conditional queries noted in [failure_analysis.md](failure_analysis.md).

- **Single-layer privacy masking and detector choice.**
  Fixed rules alone are fast and predictable, but miss arbitrary personal names; neural NER alone catches free-text names, but had recall gaps on structured identifiers such as emails, phone numbers, IBANs and card numbers.
  In the final system, Verity combines deterministic Go masking for structured identifiers and secrets with the local ReDefiNER 0.8B detector (chosen over GLiNER and larger 9B models to fit laptop memory and wallet-domain rules).

### 7.4 Signing authority, execution and desktop host

- **Custom grant contracts, passkeys, unlimited approvals and autonomous trading fills.**
  A custom ECDSA grant contract, app-bound passkeys, unlimited ERC-20/`permit()` approvals and autonomous session-key fills for triggered trading orders ("Mode B") all reduce per-action clicks or expand automation.
  Each conflicts with Verity's non-custodial bounds: a custom contract adds unaudited custody risk; passkeys bind custody to the app rather than the user's wallet; unlimited approvals leave open spender risk; and ERC-7715 permission types cannot safely scope arbitrary swap-router calls without creating unchecked signing authority.
  Verity instead uses MetaMask Delegation Framework v1.3.0 for bounded payment grants, exact atomic EIP-5792 approvals, and manual wallet signatures for trading fills.

- **Hosted simulation, swap aggregators and Zama FHEVM.**
  Hosted simulation and security APIs (Tenderly, Blockaid), third-party swap aggregators (Fynd, Tycho) and Zama FHEVM confidential tokens offer managed infrastructure, broader routing or encrypted on-chain balances.
  Each introduces an external API key, relayer or KMS dependency and discloses intended trades or balances to another party.
  Verity defaults to local Anvil fork simulation behind a read-only relay, direct calls to pinned Uniswap V2 and V3 contracts, and opt-in Railgun shielded transfers kept outside the core flow.

- **Browser-hosted UI daemon, Wails wrappers and in-process document extraction.**
  Serving the whole workspace in a browser tab or wrapping it in Wails simplifies cross-platform packaging.
  A browser tab shares extensions, cookies and navigation with the wallet workspace and cannot isolate native secret entry or OS dialogs; Wails exposes broad generated bindings that conflict with strict `WKContentWorld` isolation and minimal macOS App Sandbox entitlements.
  Verity uses a thin native AppKit host (`source/cmd/desktop`) with a locked `WKWebView`, leaving only the wallet bridge on `127.0.0.1:42871`, and moves WebAssembly document extraction into its own sandboxed helper (`source/cmd/docreader`) so the main app needs neither the slow `wazero` interpreter nor an unsigned-executable-memory entitlement.

## Evaluation references

[1] E. Debenedetti, J. Zhang, M. Balunović, L. Beurer-Kellner, M. Fischer, and F. Tramèr, "AgentDojo: A dynamic environment to evaluate prompt injection attacks and defenses for LLM agents," in *Proc. NeurIPS Datasets and Benchmarks Track*, 2024.

[2] Q. Zhan, Z. Liang, Z. Ying, and D. Kang, "InjecAgent: Benchmarking indirect prompt injections in tool-integrated large language model agents," in *Findings of the Association for Computational Linguistics: ACL 2024*, 2024.

[3] H. Zhang et al., "Agent Security Bench (ASB): Formalizing and benchmarking attacks and defenses in LLM-based agents," in *Proc. Int. Conf. Learning Representations (ICLR)*, 2025, arXiv:2410.02644.

[4] N. Carlini, C. Liu, Ú. Erlingsson, J. Kos, and D. Song, "The secret sharer: Evaluating and testing unintended memorization in neural networks," in *Proc. 28th USENIX Security Symp.*, 2019, pp. 267–284, arXiv:1802.08232.

