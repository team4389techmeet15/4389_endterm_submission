// The only module that touches window.webkit or the native notice hooks (DA-05).
// Types mirror the JSON tags in internal/app/types.go and internal/app/ports.go exactly.
// Go decodes params with DisallowUnknownFields, so request types must never carry extra keys.

export interface APIErrorPayload {
  code: string;
  message: string;
}

export class BridgeError extends Error {
  readonly code: string;

  constructor(code: string, message: string) {
    super(message);
    this.name = "BridgeError";
    this.code = code;
  }
}

// --- Health ---

export interface PingRequest {
  echo?: string;
  emitNotice?: boolean;
}

export interface PingResponse {
  ok: boolean;
  appVersion: string;
  platform: string;
  timestampMs: number;
  echo?: string;
  noticeSent: boolean;
}

export interface PongNoticePayload {
  echo?: string;
  timestampMs: number;
}

export interface IncomingPayment {
  id: string;
  to: string;
  chainId: number;
  valueWei: string;
  request: string;
  expiresAtMs: number;
}

export interface TakePaymentLinkResponse {
  found: boolean;
  link?: IncomingPayment;
  error?: APIErrorPayload;
}

// --- Settings & profiles ---

export type KeychainStatus = "ok" | "locked" | "denied" | "unavailable";

export interface Preset {
  id: string;
  displayName: string;
  defaultBaseUrl: string;
  defaultModelId: string;
  defaultAuthRequired: boolean;
  defaultStream: boolean;
  isLocal: boolean;
}

export interface ModelConnectionView {
  id: string;
  label: string;
  adapter: string;
  preset: string;
  safeOrigin: string;
  modelId: string;
  authKind: string;
  hasCredential: boolean;
  urlInKeychain: boolean;
  streamEnabled: boolean;
  /** A local endpoint that forwards to a remote provider. Fixed when the connection is added. */
  forwardsRemote: boolean;
  isHosted: boolean;
  isDefault: boolean;
  createdAtMs: number;
  updatedAtMs: number;
}

export interface RPCProfileView {
  id: string;
  label: string;
  chainId: number;
  chainName: string;
  safeOrigin: string;
  isActive: boolean;
  createdAtMs: number;
  updatedAtMs: number;
}

export interface SettingsView {
  settingsVersion: number;
  defaultModelId: string;
  activeRpcId: string;
  walletBrowserBundleId: string;
  keychainStatus: KeychainStatus;
  keychainMessage?: string;
  models: ModelConnectionView[];
  rpcs: RPCProfileView[];
  presets: Preset[];
  /** False until the Phase 3B privacy guard is wired: chat text is not screened for secrets. */
  inputGuardInstalled: boolean;
  /** False until the Phase 3A chain reader is wired: no RPC tests or balances. */
  chainReaderInstalled: boolean;
}

export interface BrowserInfo {
  bundleId: string;
  displayName: string;
  isDefault?: boolean;
}

export interface ListBrowsersResponse {
  browsers: BrowserInfo[];
}

export interface SetWalletBrowserRequest {
  bundleId: string;
}

export interface SetWalletBrowserResponse {
  walletBrowserBundleId: string;
}

export type SecretKind = "model_api_key" | "model_base_url" | "rpc_url" | "fork_source_url";

export interface CaptureSecretRequest {
  kind: SecretKind;
}

export interface CaptureSecretResponse {
  confirmed: boolean;
  secretDraftId?: string;
  kind: string;
  hasSecret: boolean;
  safeOrigin?: string;
  expiresAtMs?: number;
}

export type AuthKind = "none" | "api_key";

export interface ModelDraftRequest {
  draftId?: string;
  revision?: string;
  connectionId?: string;
  label?: string;
  preset?: string;
  baseUrl?: string;
  urlSecretDraftId?: string;
  modelId?: string;
  authKind?: AuthKind;
  apiKeySecretDraftId?: string;
  streamEnabled?: boolean;
  setDefault?: boolean;
  forwardsRemote?: boolean;
}

export interface ProbeModelDraftResponse {
  draftId: string;
  revision: string;
  safeOrigin: string;
  isHosted: boolean;
  ok: boolean;
  authVerified: boolean;
  safeStatus: string;
  discoveredModels: string[] | null;
  /** True when the server offers more models than discoveredModels lists. */
  discoveredModelsTruncated: boolean;
  expiresAtMs: number;
}

export interface TestModelDraftResponse {
  draftId: string;
  revision: string;
  safeOrigin: string;
  modelId: string;
  isHosted: boolean;
  ok: boolean;
  safeStatus: string;
  expiresAtMs: number;
}

export interface ActivateModelResponse {
  activated: boolean;
  connection?: ModelConnectionView;
}

export interface SetDefaultModelRequest {
  connectionId: string;
}

export interface SetDefaultModelResponse {
  updated: boolean;
  defaultModelId: string;
}

export interface UpdateModelOptionsRequest {
  connectionId: string;
  label: string;
  streamEnabled: boolean;
}

export interface UpdateModelOptionsResponse {
  connection: ModelConnectionView;
}

export interface RemoveModelRequest {
  connectionId: string;
}

export interface RemoveModelResponse {
  removed: boolean;
}

export interface RPCDraftRequest {
  draftId?: string;
  revision?: string;
  profileId?: string;
  label?: string;
  chainId: number;
  rpcUrlSecretDraftId: string;
  setActive?: boolean;
}

export interface RPCProbeResult {
  chainId: number;
  blockNumber: number;
  blockHash: string;
  blockTimeUnix: number;
  eip1898Ok: boolean;
  lightClientFallback?: boolean;
}

export interface TestRPCDraftResponse {
  draftId: string;
  revision: string;
  safeOrigin: string;
  chainId: number;
  chainName: string;
  ok: boolean;
  probe: RPCProbeResult;
  expiresAtMs: number;
}

export interface ActivateRPCResponse {
  activated: boolean;
  profile?: RPCProfileView;
}

// A network the user picks without typing an address (design 4.3). Nothing is picked by default (DA-13).
export type NetworkPresetId = "sepolia-public" | "localnet";

export interface ActivateNetworkPresetRequest {
  preset: NetworkPresetId;
}

export interface SetActiveRPCRequest {
  profileId: string;
}

export interface SetActiveRPCResponse {
  updated: boolean;
  activeRpcId: string;
}

export interface RemoveRPCRequest {
  profileId: string;
}

export interface RemoveRPCResponse {
  removed: boolean;
}

export interface RetryKeychainUnlockResponse {
  keychainStatus: KeychainStatus;
  keychainMessage?: string;
}

// A check of a saved model or network. automatic is true only when the page starts the check
// itself; Go refuses an automatic check of a destination outside this Mac with check_needs_click.
export interface CheckConnectionRequest {
  id: string;
  automatic: boolean;
}

export interface CheckConnectionResponse {
  ok: boolean;
  message: string;
  checkedAtMs: number;
}

// --- Status ---

export type ServiceName = "tor" | "sim" | "localnet" | "helios" | "detector";

export type ServiceMode = "included" | "own" | "off";

// not_answering and not_trusted are the states of the user's own detector when its live check fails.
export type RowState = "ready" | "starting" | "needs_setup" | "stopped" | "set_up" | "not_answering" | "not_trusted";

export type SettingsSection = "assistant" | "privacy" | "network" | "wallet" | "security" | "checks" | "search";

export interface StatusRow {
  area: "assistant" | "privacy" | "network" | "wallet" | "payment_checks";
  state: RowState;
  message: string;
  section: SettingsSection;
}

export interface ServiceView {
  service: ServiceName;
  mode: ServiceMode;
  ownAddr: string;
  state: RowState;
  message: string;
  progress: number;
  canRestart: boolean;
}

export type LocalnetMode = "plain" | "mainnet_copy";

export interface GetStatusResponse {
  rows: StatusRow[];
  services: ServiceView[];
  localnetMode?: LocalnetMode;
  localnetPort?: number;
  localnetNotice?: "copy_restarted";
}

export type SetLocalnetModeRequest =
  | { mode: "plain" }
  | { mode: "mainnet_copy"; sourceDraftId: string };

// Mirrors SetServiceModeRequest of Task 12. ownAddr is used only with mode "own".
export interface SetServiceModeRequest {
  service: ServiceName;
  mode: ServiceMode;
  ownAddr: string;
}

export interface RestartServiceRequest {
  service: ServiceName;
}

// consensus is one entry of the named list of Sepolia consensus servers (design 6.3), "" to clear,
// or "custom" with url, the public https address of the user's own server (audit gap UC1).
export interface SetHeliosConsensusRequest {
  consensus: string;
  url?: string;
}

// --- Discovery (design 5.6, 9.1). Neither call changes a setting. ---

export interface FoundModelServer {
  presetId: string;
  /** The product name for a named preset port, else "a model server". */
  name: string;
  baseUrl: string;
  models: string[];
}

export interface DiscoverLocalModelsResponse {
  servers: FoundModelServer[];
}

export interface FoundService {
  service: ServiceName;
  /** In the form setServiceMode takes for mode "own". */
  addr: string;
}

export interface DiscoverOwnServicesResponse {
  services: FoundService[];
}

// One bundled component in the license notices (design 11.3).
export interface LicenseNotice {
  id: string;
  name: string;
  version: string;
  license: string;
}

export interface GetLicenseNoticesResponse {
  notices: LicenseNotice[];
}

export interface GetLicenseNoticeRequest {
  id: string;
}

// The plain text of one component's notices: each file's path, a blank line and its text.
export interface GetLicenseNoticeResponse {
  id: string;
  name: string;
  text: string;
}

// --- Conversations & chat ---

export type MessageStatus = "streaming" | "complete" | "stopped" | "interrupted" | "error";
export type MessageRole = "user" | "assistant" | "system";

export interface ConversationView {
  /** True once the first message is sent; an unstarted conversation has no messages. */
  started: boolean;
  id: string;
  name: string;
  originalConnectionId?: string;
  destinationLabel: string;
  safeOrigin?: string;
  modelId?: string;
  isHosted: boolean;
  readOnly: boolean;
  readOnlyReason?: string;
  activeTurn: boolean;
  /** While on, no tool with an effect runs in this conversation. A turn reads it when it starts. */
  explainOnly: boolean;
  createdAtMs: number;
  updatedAtMs: number;
  /** The active turn is a follow-up turn, which a sent message stops. */
  followingUp?: boolean;
}

export interface MessageView {
  id: number;
  conversationId: string;
  seq: number;
  role: MessageRole;
  turnId: string;
  text: string;
  status: MessageStatus;
  createdAtMs: number;
  updatedAtMs: number;
  /** Addresses this assistant message shows as not verified; each can be paid with one click. */
  externalAddresses?: ExternalAddressView[];
  /** Go-verified payment handoff offers created by offer_external_payment. */
  paymentOffers?: PaymentOfferView[];
  /** This assistant message's turn used the Railgun private wallet. */
  privateWallet?: boolean;
}

export interface ExternalAddressView {
  handle: string;
  address: string;
}

export interface PaymentOfferView {
  id: string;
  conversationId: string;
  turnId: string;
  messageId?: string;
  chainId: number;
  chainName: string;
  recipientAddress: string;
  recipientHandle: string;
  recipientLabel?: string;
  recipientSource: string;
  recipientExternal: boolean;
  amount: string;
  amountSource: string;
  asset: string;
  unit?: string;
  expr?: string;
  sourceNote?: string;
  warnings?: string[];
  status: "pending" | "confirmed" | "dismissed" | "expired";
  draftId?: string;
  createdAtMs: number;
}

export interface ConfirmPaymentOfferRequest {
  conversationId: string;
  offerId: string;
}

export interface ConfirmPaymentOfferResponse {
  offer: PaymentOfferView;
  draftId?: string;
}

export interface DismissPaymentOfferRequest {
  conversationId: string;
  offerId: string;
}

export interface DismissPaymentOfferResponse {
  offer: PaymentOfferView;
}

export interface PayExternalAddressRequest {
  conversationId: string;
  handle: string;
}

export interface ListConversationsResponse {
  conversations: ConversationView[];
}

export interface CreateConversationRequest {
  name?: string;
}

export interface CreateConversationResponse {
  conversation: ConversationView;
}

export interface GetConversationRequest {
  conversationId: string;
}

export interface GetConversationResponse {
  conversation: ConversationView;
  messages: MessageView[];
  // Trusted handle -> value, for display only.
  handles?: Record<string, string>;
  // The model's questions, the oldest first, read from SQLite.
  questions?: QuestionView[];
  // The app events in the order Go recorded them, read from SQLite.
  events?: EventView[];
}

export type EventKind =
  | "draft_created"
  | "draft_discarded"
  | "draft_expired"
  | "approved"
  | "not_sent"
  | "submitted"
  | "confirmed"
  | "reverted"
  | "replaced"
  | "dropped";

export type FollowUpState = "none" | "pending" | "running" | "done" | "skipped";

// One app event as its status line shows it. text holds real values for this screen; the
// model reads Go's own text of the event.
export interface EventView {
  id: string;
  kind: EventKind;
  text: string;
  // The line follows the turn whose turn_seq this is.
  afterTurnSeq: number;
  reviewId?: string;
  txHash?: string;
  followUp: FollowUpState;
  followUpTurnId?: string;
  // The event may get a follow-up turn on request. Go also needs no running turn, no open
  // question and a conversation that is not read-only.
  followUpAllowed: boolean;
  createdAtMs: number;
}

export interface TriggerEventFollowUpRequest {
  conversationId: string;
  eventId: string;
}

// The follow-up turn that started. Its user message has no text.
export interface TriggerEventFollowUpResponse {
  conversationId: string;
  turnId: string;
  userMessage: MessageView;
  assistantMessage: MessageView;
}

// One option of a question. fromVault says Go built the label of a handle option from its own
// records, never from the model's words; any other label is the model's own text, or Yes or No
// of a confirm question, and names no value. external marks a value from outside the user,
// such as a web page or a chain read.
export interface QuestionOptionView {
  label: string;
  external: boolean;
  fromVault: boolean;
}

export type QuestionStatus = "open" | "answered" | "declined" | "superseded" | "closed";

// A question the model asked (ask_user). The page answers with an option's index, or by typing
// for a value question; it never sends a value for an option.
export interface QuestionView {
  id: string;
  // The turn that asked; the card follows that turn's reply.
  turnId: string;
  kind: "choice" | "confirm" | "value";
  valueType?: "address" | "name" | "amount" | "text";
  text: string;
  options: QuestionOptionView[];
  status: QuestionStatus;
  // The clicked option of an answered question.
  chosen?: number;
  // The user answered by typing a message.
  typed?: boolean;
}

export interface AnswerQuestionRequest {
  conversationId: string;
  questionId: string;
  choiceIndex?: number;
  cancel?: boolean;
}

// The answer turn that a click started. Its user message has no text.
export interface AnswerQuestionResponse {
  conversationId: string;
  turnId: string;
  userMessage: MessageView;
  assistantMessage: MessageView;
}

export interface RenameConversationRequest {
  conversationId: string;
  name: string;
}

export interface SetExplainOnlyRequest {
  conversationId: string;
  on: boolean;
}

export interface SetExplainOnlyResponse {
  conversation: ConversationView;
}

export interface RenameConversationResponse {
  conversation: ConversationView;
}

export interface DeleteConversationRequest {
  conversationId: string;
}

export interface DeleteConversationResponse {
  deleted: boolean;
}

// The user's answer to a contact choice. An empty contactId means "Someone else".
export interface LabelChoice {
  mention: string;
  contactId: string;
}

export interface ContactOptionView {
  contactId: string;
  label: string;
  // EIP-55 checksummed address.
  address: string;
}

// Go asks which saved contact a name means before it starts a turn.
export interface ContactChoiceView {
  mention: string;
  options: ContactOptionView[];
}

export type ReasoningEffort = "fast" | "balanced" | "thorough";

export interface SendChatRequest {
  conversationId: string;
  text: string;
  requestId?: string;
  // Answers to earlier contact choices for this same text.
  choices?: LabelChoice[];
  /** Attached documents this message sends. */
  documentIds?: string[];
  /** Selects reasoning depth and step/tool budgets; defaults to "balanced". */
  reasoningEffort?: ReasoningEffort;
  /** The strings the user pasted into the composer for this message. Go treats what only
   * they give as outside data (paste provenance). */
  pasted?: string[];
}

/** One attached document. `name` stays on this device. */
export interface DocumentView {
  id: string;
  conversationId: string;
  turnId?: string;
  name: string;
  kind: "pdf" | "image" | "text";
  pages: number;
  sizeBytes: number;
  sha256Prefix: string;
  readMs: number;
  createdAtMs: number;
  /** Numbers that the text layer and OCR read differently. */
  conflicts: number;
  /** Invoice fields that are invalid or that the readings disagree on. */
  fieldProblems: number;
  /** Extra OCR readings taken to settle values. */
  rereads: number;
  engine: string;
  /** Values stayed unsettled after every re-read: ask for a clearer version. */
  needsClearerCopy: boolean;
  /** What could not be read reliably, one line each. */
  unread: string[];
  /** "attached" until the message is sent, then "reading", then "read" or "failed". */
  state: DocumentState;
  /** Why the document could not be read, when state is "failed". */
  readError?: string;
}

export type DocumentState = "attached" | "reading" | "read" | "failed";

export type DocumentFieldStatus = "resolved" | "unconfirmed" | "unresolved";

/** What one reading (text layer, OCR, a re-read) gave for a field. */
export interface DocumentFieldReading {
  source: string;
  raw: string;
  value?: string;
  problem?: string;
}

/** One value with a fixed format, settled across every reading. `value` is set only when resolved. */
export interface DocumentFieldView {
  kind: string;
  token?: string;
  value?: string;
  status: DocumentFieldStatus;
  evidence: string;
  note?: string;
  readings: DocumentFieldReading[];
}

export interface DocumentLineView {
  text: string;
  x: number;
  y: number;
  width: number;
  height: number;
  confidence: number;
}

export interface DocumentConflictView {
  page: number;
  textLayer: string;
  ocr: string;
  y: number;
}

export interface DocumentPageView {
  number: number;
  textLayer: DocumentLineView[];
  ocr: DocumentLineView[];
  conflicts: DocumentConflictView[];
  fields: DocumentFieldView[];
}

export interface DocumentDetail {
  document: DocumentView;
  pages: DocumentPageView[];
}

export interface SendChatResponse {
  conversationId: string;
  turnId: string;
  userMessage: MessageView;
  assistantMessage: MessageView;
  deduplicated: boolean;
  // Set when Go needs a contact choice first. No turn started and no message was saved.
  contactChoice?: ContactChoiceView;
}

export interface StopChatRequest {
  conversationId: string;
}

export interface StopChatResponse {
  stopped: boolean;
}

export interface ChatDeltaNotice {
  conversationId: string;
  turnId: string;
  messageId: number;
  delta: string;
}

export interface ChatDoneNotice {
  conversationId: string;
  turnId: string;
  messageId: number;
  status: MessageStatus;
  errorCode?: string;
  errorMessage?: string;
  /** The reply was shown but could not be saved to history. */
  historyWriteFailed?: boolean;
  /** Other history writes that failed (step records, periodic saves); the reply itself was saved. */
  writeFailures?: number;
  /** The final reply after Go's reply screen; it replaces the streamed text. */
  text?: string;
  /** The turn's end state, such as answered, stopped or failed. */
  state?: string;
}

/** What a running turn is doing, such as waiting for a busy local model. */
export interface ChatStepNotice {
  conversationId: string;
  turnId: string;
  kind: string;
  label: string;
}

// Go recorded an app event in a conversation.
export interface ChatEventNotice {
  conversationId: string;
  eventId: string;
  kind: string;
}

// A follow-up turn started in a conversation without a request from this page.
export interface ChatFollowUpNotice {
  conversationId: string;
  turnId: string;
}

// The pending follow-ups of a conversation were skipped when they fired, so each one can now
// be started with a click.
export interface ChatFollowUpSkippedNotice {
  conversationId: string;
}

// A message to the conversation waits for the compaction of its earlier turns (active), or
// stopped waiting.
export interface ChatCompactingNotice {
  conversationId: string;
  active: boolean;
}

// --- Wallet & balance ---

/** One draft as the page lists it. Its top-level fields are those of its first call. */
export interface PaymentProposal {
  /** The draft's own id. */
  id: string;
  /** The draft's reference in its conversation, such as D1, which the model uses too. */
  ref?: string;
  /** The draft's calls in order; each holds the call fields below. */
  calls?: PaymentProposal[];
  kind: "admit" | "ask" | "refuse" | "closed" | "call";
  mode?: string;
  tier?: string;
  code?: string;
  asset?: string;
  amount?: string;
  recipient?: string;
  /** The ENS name the user gave for the recipient. */
  name?: string;
  swapFor?: string;
  warnings?: string[];
  question?: { id: string; kind: string; code: string; options: { id: string; label: string }[] };
  /** Set for a call draft: the typed call that approveDraft sends, as Go simulated it. */
  call?: CallDraftView;
}

/** A call draft's typed call for the card. Amounts are decimals with their asset. */
export interface CallDraftView {
  action: string;
  target: string;
  calls: number;
  sends: string[];
  receives: string[];
  maxFeeWei: string;
  simulator: string;
  block: number;
  reviewedAtMs: number;
  /** A lending draft's health factor condition, or that it has none. */
  condition?: string;
}

/** One call the wallet signs, decoded again from the reviewed payload. Amounts are whole units. */
export interface DecodedCall {
  kind: "atomic_batch" | "native_transfer" | "erc20_transfer" | string;
  target: string;
  recipient?: string;
  amount?: string;
  asset?: string;
  selector?: string;
}

/** One simulated balance change in whole units. delta carries its sign. */
export interface BalanceDelta {
  account: string;
  asset: string;
  before: string;
  after: string;
  delta: string;
  afterMaxFee?: string;
}

export interface PaymentReview {
  id: string;
  riskHash: string;
  chainId: number;
  from: string;
  /** id is the leg's record and draft the id of the draft it belongs to. name is the ENS name the user
   * gave for to; swap names what a swap through the router at to buys. conversion is Go's line on how
   * the amount came from US dollars when the draft was made; it never reaches a model. */
  legs: { id: string; draft: string; to: string; asset: string; amount: string; name?: string; swap?: string; spoken?: boolean; pasted?: boolean; conversion?: string }[];
  feeCapWei: string;
  maxNetworkFeeWei: string;
  /** gasSpeedFeesWei is each gas speed's fee at the review block's base fee, within maxNetworkFeeWei. */
  gasSpeedFeesWei?: Partial<Record<"low" | "mid" | "high", string>>;
  simulation: string;
  contractRecipients?: string[];
  warnings: string[];
  warningCodes?: string[];
  public: string[];
  expiresAtMs: number;
  decodedCalls?: DecodedCall[];
  balanceDeltas?: BalanceDelta[];
  pinnedBlock?: { number: number; hash: string };
  /** Set when Go found that a click may pay this review's one draft from a verified allowance (DA-57). */
  allowance?: AllowanceOffer;
}

/** The allowance that may pay a reviewed draft. remaining is what it can still pay, in whole units of
 * asset, read from the chain when the review opened; maxFeeEth caps the network fee that its session
 * key pays. Local UI data: no model reads it. */
export interface AllowanceOffer {
  grantId: string;
  asset: string;
  remaining: string;
  expiresAt: number;
  maxFeeEth: string;
}

/** What can act for the user's account: its EIP-7702 delegate, read at one block. */
export interface AccountSafetyView {
  chainId: number;
  account: string;
  delegate?: string;
  delegateName?: string;
  /** The delegate is the framework delegator that spending permissions use. */
  delegateKnown: boolean;
  /** The account has code that is no delegation, so it is a contract account. */
  contractCode: boolean;
  checkedAtBlock: number;
  /** unknown_delegate when the delegate is anything but the framework delegator. */
  warnings: string[];
  /** The scope of this read's requests, which its Record button opens. */
  recordId?: string;
}

/** One non-zero token allowance of the account. Amounts are whole units. */
export interface AllowanceView {
  token: string;
  tokenAddress: string;
  spender: string;
  /** The name of a pinned spender, or empty for any other spender. */
  spenderName: string;
  amount: string;
  unlimited: boolean;
  /** The token's scan has not reached its first block, so an older approval may be missing. */
  incomplete: boolean;
  revokePending?: boolean;
  revokeActionId?: string;
  /**
   * An allowance on a token that is not listed (DA-146): token and amount are empty, the token
   * is only its address, and it cannot be revoked here.
   */
  unverified?: boolean;
}

/** How far the Approval scan of one listed token reached. */
export interface AllowanceTokenView {
  token: string;
  incomplete: boolean;
  scannedFromBlock: number;
  /** The newest block the scan covers. A complete older range below the head still misses the blocks above it. */
  checkedToBlock?: number;
  notDeployed?: boolean;
  /** Why this token could not be checked in this read (DA-147). */
  failure?: "rate_limited" | "refused" | "unavailable";
}

export interface AllowanceList {
  chainId: number;
  account: string;
  checkedAtBlock: number;
  allowances: AllowanceView[];
  tokens: AllowanceTokenView[];
  /** How far the scan for approvals on any token reached (DA-146). */
  unverified?: {
    incomplete: boolean;
    /** The provider does not allow the history search, so only the activity watcher's approvals count (DA-147). */
    historyRefused?: boolean;
    failed?: boolean;
    skipped?: number;
    scannedFromBlock: number;
    checkedToBlock: number;
  };
  /** The walk of the wallet's own transactions for the approvals it sent (DA-148). */
  walk?: { transactions: number; walked: number; complete: boolean; hasCode?: boolean; failure?: string };
  /** The scope of this read's requests, which its Record button opens. */
  recordId?: string;
}

export interface ChainTransaction {
  hash: string;
  from: string;
  to: string;
  amount: string;
  asset: string;
  status: string;
  block: number;
}

export interface PaymentDetails {
  allowance?: boolean;
  transfer: boolean;
  chainId: number;
  from: string;
  legs: { id: string; draft: string; to: string; asset: string; amount: string; name?: string }[];
  grantId?: string;
  updatedAtMs?: number;
}

export interface PaymentReceipt {
  details?: PaymentDetails;
  blockNumber?: number;
  confirmations?: number;
  effectiveGasPriceWei?: string;
  reviewId: string;
  txHash: string;
  status: string;
  chainId: number;
  feeEdited: boolean;
  quotedFeeCapWei: string;
  signedFeeCapWei: string;
  actualFeeWei: string;
  logFindings: string[];
  privateNote?: string;
  /** What took the payment's nonce in the wallet: sped_up, cancelled_in_wallet or replaced_by_other. */
  outcome?: string;
  replacedBy?: string;
}

export interface PendingPayment { details?: PaymentDetails; reviewId: string; state: string; txHash?: string; privateNote?: string; outcome?: string; replacedBy?: string }

/** One tracking change of a dispatched payment, sent as payment.status_updated or payment.receipt. */
export interface PaymentTrackingNotice {
  reviewId: string;
  conversationIds: string[];
  state: string;
  txHash?: string;
  receiptStatus?: string;
  /** The wallet sent the payload of a payment it had reported as not sent. */
  revivedAfterRejection?: boolean;
  outcome?: string;
  replacedBy?: string;
}
/** The allowance that calls sent one at a time left open when they stopped. */
export interface LeftoverAllowance {
  chainId: number;
  token: string;
  tokenSymbol: string;
  spender: string;
  spenderName?: string;
}

/** call.sequence_stopped: calls sent one at a time stopped, with the allowance they left. */
export interface SequenceStoppedNotice {
  sequenceId: string;
  reason: string;
  leftover?: LeftoverAllowance;
}
/**
 * call.sequence_paused: the next of the calls sent one at a time did not open, and it waits
 * for the user to review it again or cancel. Step counts from 1. Leftover is the allowance
 * the calls hold open meanwhile.
 */
export interface SequencePausedNotice {
  sequenceId: string;
  step: number;
  steps: number;
  stepKind: string;
  reason: string;
  leftover?: LeftoverAllowance;
}
/** call.status_updated: the tracked state of one typed call, such as a revoke (internal/app/call_actions.go). */
export interface CallStatusNotice {
  id: string;
  kind: string;
  chainId: number;
  state: string;
  active: boolean;
  /** The wallet reported the call as not sent, and its nonce is still watched. */
  watching?: boolean;
  grantId?: string;
  txHash?: string;
  outcome?: string;
  replacedBy?: string;
}
export interface PaymentList {
  proposals: PaymentProposal[];
  receipts: PaymentReceipt[];
  pending: PendingPayment[];
  /** Allowance payments of drafts that the session key signed and that no node acknowledged (DA-57). */
  allowanceUnsent?: UnsentAllowancePayment[];
}

/** An allowance payment of draft draftId (shown as ref) whose signed transaction txHash no node acknowledged.
 * "Retry sending" sends the same signed bytes again. Local UI data: no model reads it. */
export interface UnsentAllowancePayment { draftId: string; ref: string; txHash: string }

/** Go's answer to "Use allowance" and to "Retry sending". status is "submitted" once a node acknowledged
 * the transaction, or "unacknowledged" (code broadcast_unacknowledged) while none has. */
export interface AllowancePaymentResult { grantId?: string; status: string; txHash?: string; code?: string }
// SetExecutionConfig writes only allowRpcSimulationFallback and searchUrl. The rest is read-only here:
// SetServiceMode, SetHeliosConsensus and the local network preset own it.
export interface ExecutionConfig {
  simAnvilUrl: string;
  allowRpcSimulationFallback: boolean;
  searchUrl: string;
  simMode: ServiceMode;
  heliosMode: ServiceMode;
  heliosConsensus: string;
  heliosConsensusUrl: string;
  localnetPort: number;
  // The mainnet copy of the local test network (chain design 5.14). Go has no setup for it yet.
  localnetMode: LocalnetMode;
  localnetForkOrigin: string;
  torMode: ServiceMode;
}
/** The connected account's Railgun private wallet (DA-52). The phrase never reaches the page. */
export interface RailgunWalletView {
  supported: boolean;
  /** The user's opt-in to Railgun private payments; when off the view has nothing else. */
  enabled: boolean;
  exists: boolean;
  zkAddress?: string;
  backedUp: boolean;
  chainId?: number;
  /** The engine ran once, so shield and transfer are possible. */
  synced: boolean;
  syncedAtMs?: number;
  /** A full scan finished once, so balances are known. */
  scanComplete: boolean;
  /** How far the last unfinished scan got in this app session, or -1. */
  scanPercent: number;
  /** When the last sync attempt in this app session ended. */
  lastAttemptMs?: number;
  shieldAssets?: string[];
  transferAssets?: string[];
  /** The background engine (DA-54), when this app runs one. */
  engine?: RailgunEngineView;
  /** The newest private shield or transfer, running or ended (DA-81). */
  operation?: RailgunOperationView;
  /** Older operations the app still follows or that ended recently, newest first. */
  others?: RailgunOperationView[];
  balances?: RailgunBalanceView[];
  settings?: RailgunSettingsView;
}
/**
 * A private shield or transfer that Go follows across page changes, from building the
 * proof until it is mined and Railgun's Proof of Innocence check has passed.
 */
export interface RailgunOperationView {
  kind: "shield" | "transfer";
  state: "running" | "waiting_wallet" | "sent" | "mined" | "done" | "failed" | "reverted" | "unknown";
  asset?: string;
  amount?: string;
  startedAtMs: number;
  updatedAtMs?: number;
  /** Set once Go stops following the operation. */
  endedAtMs?: number;
  /** The Sepolia transaction, once the wallet reports it. */
  txHash?: string;
  blockNumber?: number;
  message?: string;
  code?: string;
}

/** The background Railgun engine that keeps the private balance synced. */
export interface RailgunEngineView {
  running: boolean;
  syncing: boolean;
  percent: number;
  detail?: string;
  lastSyncMs?: number;
}
/** One private balance in token units, from the last complete sync. */
export interface RailgunBalanceView {
  asset: string;
  spendable: string;
  total: string;
}
/** Third parties the Railgun engine may reach through Go egress. */
// Private Railgun history (DA-80, Proposed), decrypted by the background engine.
export interface RailgunHistoryAmountView {
  kind: "receive" | "send" | "unshield" | "change" | "fee";
  asset: string;
  token: string;
  amount: string;
  listed: boolean;
  decimals?: number;
  counterparty?: string;
  poiValid: boolean;
}

export interface RailgunHistoryItemView {
  txid: string;
  blockNumber?: number;
  timestampMs?: number;
  category: "shield" | "unshield" | "transfer_send" | "transfer_receive" | "unknown";
  amounts: RailgunHistoryAmountView[];
}

export interface RailgunHistoryView {
  items: RailgunHistoryItemView[];
}

export interface RailgunSettingsView {
  poiUrl: string;
  indexerEnabled: boolean;
}

/** One x402 payment the local delegate authorized (DA-51). */
export interface X402PaymentView {
  id: string;
  kind: "fetch" | "search" | "model";
  origin: string;
  amount: string;
  asset: string;
  payTo: string;
  facilitator: string;
  confirmed: boolean;
  status: "signed" | "settled" | "failed";
  merchantStatus?: "unknown" | "reported" | "failed";
  expiredUnused?: boolean;
  settlementTx?: string;
  errorReason?: string;
  createdAtMs: number;
}

export interface X402ConsentView {
  id: string;
  kind: "fetch" | "search" | "model";
  destination: string;
  payTo: string;
  facilitator: string;
}

export interface GrantView {
  usage?: { spent: string; remaining: string; limit: string; periodSeconds?: number };
  id: string;
  chainId: number;
  asset: string;
  kind: string;
  recipients: string[];
  delegate?: string;
  amount: string;
  periodSeconds?: number;
  startsAt: number;
  expiresAt: number;
  /** active, expired, revoked, revoke_pending or owner_not_delegated. Empty when unknown. */
  status?: string;
  revokeActionId?: string;
}
export type WalletOperationKind = "connect" | "switch" | "sign_tx" | "send_batch" | "request_grant" | "sign_call" | "send_calls" | "disable_grant" | "railgun";

// --- Action record ---
// Mirror ActionRecord in internal/app/disclosure.go and the mandate entries of
// internal/app/mandate.go. The scope is a turn id, or the wallet operation id of a grant
// request. Every string is either a fixed sentence Go built, stored data with handles in
// place of addresses, or the user's own screened text.

export interface TurnStepRecord {
  n: number;
  kind: string;
  tool?: string;
  /** The tool arguments exactly as stored, with handles in place of private values. */
  argsJson?: string;
  outcome?: string;
  code?: string;
}

export interface TurnProposal {
  conversationId: string;
  state: string;
  outcomeCode?: string;
  steps: TurnStepRecord[];
}

export interface MandateConstraints {
  recipients: string[];
  amount: string;
  asset: string;
  chain: number;
  mode?: string;
  feeCapWei?: string;
  choice?: string;
  periodSeconds?: number;
  expiresAt?: number;
  /** Hex SHA-256 of the approved grant terms. */
  terms?: string;
}

export interface MandateAsked {
  v: number;
  kind: string;
  subject: string;
  turn?: string;
  message?: number;
  /** The screened text of the user's message, with handles. */
  text?: string;
  /** Hex SHA-256 of the stored intent snapshot. */
  intent?: string;
  operation?: string;
  constraints: MandateConstraints;
  atMs: number;
}

export interface MandateLine {
  text: string;
  /** The turn whose chat resolves the handles of text. */
  turn?: string;
}

export interface MandateApproved {
  v: number;
  kind: string;
  subject: string;
  action: string;
  binds: string[];
  riskHash?: string;
  dialog: { title: string; message: MandateLine[]; detail: MandateLine[]; confirm: string; cancel: string };
  decision: string;
  atMs: number;
}

export interface MandateCall {
  turn?: string;
  /** A handle, or "token:<symbol>" for a token contract of the registry. */
  target: string;
  valueWei: string;
  dataHash?: string;
  decoded: { kind: string; recipient?: string; amount?: string; asset?: string };
}

export interface MandateWallet {
  status: string;
  errorCode?: string;
  txHash?: string;
  chain?: number;
  /** Hex SHA-256 of a returned grant. */
  returned?: string;
}

export interface MandateSigned {
  v: number;
  kind: string;
  subject: string;
  action: string;
  binds: string[];
  payloadHash?: string;
  calls?: MandateCall[];
  wallet: MandateWallet;
  atMs: number;
}

export interface MandateRecord {
  subject: string;
  action: string;
  asked: { hash: string; intact: boolean; current: boolean; entry: MandateAsked }[];
  approved?: { hash: string; intact: boolean; entry: MandateApproved };
  signed: { hash: string; intact: boolean; entry: MandateSigned }[];
  /** Every entry matches its hash and every link names the entry before it. */
  linked: boolean;
  /** Go sentences: what does not link. */
  problems: string[];
  compared: boolean;
  differences: string[];
}

export interface HandleValue {
  handle: string;
  value: string;
  turn?: string;
}

export interface RequestSummary {
  methods?: Record<string, number>;
  unparsed?: number;
  messages?: number;
  tools?: number;
  handles?: Record<string, number>;
  /** Tripwires, set only for model requests: raw 0x addresses and raw 64-hex values sent. */
  rawAddresses?: number;
  rawHex64?: number;
  queryBytes?: number;
  /** RPC requests whose call data carried an ENS name the user typed. */
  nameLookups?: number;
}

export interface PartyRecord {
  purpose: string;
  destination: string;
  /** The class stored with the requests: local, remote, or unknown for older rows. */
  class: string;
  attempts: number;
  requestBytes: number;
  outcomes: Record<string, number>;
  summary: RequestSummary;
  firstAtMs: number;
  lastAtMs: number;
  /** Fixed sentence: what this party can see. */
  sees: string;
}

export interface ActionRecord {
  scope: string;
  proposed: { turn?: TurnProposal };
  mandates: MandateRecord[];
  handles: HandleValue[];
  reachedExternal: PartyRecord[];
  public: string[];
  storedLocally: string[];
}

// --- Turn trace ---
// Mirror TurnTraceResponse in internal/app/turn_trace.go. The trace keeps the snake_case
// keys of turntrace.TurnTrace (internal/turntrace/trace.go) and turn.PolicyTrace
// (internal/turn/trace.go). A null number or flag was not measured; an empty string is
// unknown. Every string is an ID, a value from a closed list in Go, a catalog tool or
// property name, or the model view of the user message.

export interface TraceBudgets {
  max_model_steps: number;
  max_tool_calls: number;
  max_calls_per_step: number;
}

export interface TraceTurn {
  id: string;
  conversation_id: string;
  turn_seq: number;
  state: string;
  outcome_code: string;
  created_at_ms: number;
  wall_ms: number | null;
  trigger_kind: string;
  privacy_mode: string;
  profile_name: string;
  build_revision: string;
  explain_only: boolean | null;
  stream: boolean | null;
  budgets: TraceBudgets | null;
  ingress_ms: number | null;
  screen_ms: number | null;
  probe_count_end: number | null;
  diagnostics: boolean;
}

export interface TraceConfig {
  config_hash: string;
  model_id: string;
  wire: string;
  verified: boolean | null;
  tools: number | null;
}

export interface TraceTotals {
  model_steps: number;
  tool_calls: number;
  prompt_tokens: number;
  output_tokens: number;
  cache_read_tokens: number | null;
  prefix_reused_bytes: number | null;
  request_bytes: number | null;
  prefix_reuse_ratio: number | null;
  retries: number | null;
  detector_ms: number;
  rpc_ms: number;
  ens_ms: number;
  sim_ms: number;
  web_ms: number;
  model_ms: number;
}

export interface TraceArgsShape {
  not_an_object: boolean;
  /** One class per schema key: handle:<KIND>, enum:<value>, number, bool, null, string(<n>), array(<n>) or object. */
  keys: Record<string, string>;
  unknown_keys: number;
}

export interface TraceCallShape {
  tool: string;
  args_shape: TraceArgsShape;
}

export interface TraceModelStep {
  ttft_ms: number | null;
  retry_count: number | null;
  finish_reason: string;
  prompt_tokens: number;
  output_tokens: number;
  cache_read_tokens: number | null;
  request_bytes: number | null;
  prefix_reused_bytes: number | null;
  prefix_break_index: number | null;
  prefix_break_reason: string;
  calls: TraceCallShape[];
}

export interface TraceResult {
  status: string;
  code: string;
  retry: string;
  data_bytes: number;
  field: string;
  problem: string;
}

export interface TraceFlags {
  page_text: boolean;
  web_call: boolean;
  private_read: boolean;
  drafted: boolean;
  drafts_off: boolean;
  /** A follow-up turn after a reverted payment, in which only tools that read run. */
  diagnose: boolean;
}

export interface TraceSpec {
  reads: string;
  ingests: boolean;
  egress: string;
  effect: string;
  spends: string;
  interactive: boolean;
}

export interface TraceCounters {
  model_steps: number;
  tool_calls: number;
  repeat_count: number;
  fail_streak: number;
  effect_latched: boolean;
  has_interactive: boolean;
  interactive_ran: boolean;
  over_cap: boolean;
  last_step: boolean;
}

export interface TraceField {
  name: string;
  role: string;
  kind: string;
  origin: string;
  in_request: boolean;
  request_has_kind: boolean;
}

export interface TracePolicyInput {
  fields: TraceField[];
  flags_before: TraceFlags;
  turn_kind: string;
  explain_only: boolean;
  answer: string;
  code?: string;
}

export interface TracePolicy {
  v: number;
  known: boolean;
  spec?: TraceSpec;
  gate: string;
  rule?: string;
  ran: boolean;
  counters: TraceCounters;
  policy?: TracePolicyInput;
  flags_after: TraceFlags;
}

export interface TraceToolStep {
  tool: string;
  args_shape: TraceArgsShape;
  result: TraceResult | null;
  policy: TracePolicy | null;
  rpc_ms: number | null;
  sim_ms: number | null;
  ens_ms: number | null;
  web_ms: number | null;
  detector_ms: number | null;
}

export interface TraceStep {
  n: number;
  kind: string;
  /** Start of the step as an offset from the start of the turn. */
  t_ms: number;
  wall_ms: number | null;
  outcome: string;
  code: string;
  /** Class of the step's first diagnosis signal, or empty. */
  signal: string;
  model_step?: TraceModelStep;
  tool_step?: TraceToolStep;
}

export interface TraceEgress {
  purpose: string;
  class: string;
  attempts: number;
  request_bytes: number;
  outcomes: Record<string, number>;
  /** Raw addresses and raw hashes the journal counted in model requests; null when not counted. */
  raw_value_count: number | null;
}

export interface TraceMandates {
  asked: number;
  approved: number;
  signed: number;
}

export interface TraceSignal {
  step: number | null;
  tool: string;
  code: string;
  class: string;
}

export interface TraceDiagnosis {
  class: string;
  signals: TraceSignal[];
  first_failure_step: number | null;
  recovery: string;
}

/** What the model received for the user message: the screened text and the environment block. */
export interface TraceModelView {
  user_text: string;
  environment: string;
}

export interface TurnTrace {
  schema_version: number;
  kind: string;
  content: string;
  turn: TraceTurn;
  /** Kinds of the app events that the turn's user message carried, in order. */
  events?: string[];
  /** Kinds of the follow-ups that a follow-up turn claimed, in order. */
  follow_ups?: string[];
  config: TraceConfig;
  totals: TraceTotals;
  steps: TraceStep[];
  egress: TraceEgress[];
  mandates: TraceMandates;
  diagnosis: TraceDiagnosis;
  model_view?: TraceModelView;
}

export interface TurnTraceResponse {
  trace: TurnTrace;
  /** Go's fixed sentences for each tool step with a policy trace, keyed by step number. */
  policyLines: Record<string, string[]>;
}

export interface WalletOperationInfo {
  operationId: string;
  kind: WalletOperationKind;
  matchingCode: string;
  targetChainId?: number;
  expiresAtMs: number;
}

export interface WalletStateView {
  connected: boolean;
  source?: "bridge" | "watch_only";
  address?: string;
  reportedChainId?: number;
  reportedChainName?: string;
  updatedAtMs?: number;
  unverifiedNotice: string;
  bridgeAvailable: boolean;
  bridgeUnavailableNote?: string;
  activeOperation?: WalletOperationInfo;
}

export interface ConnectWalletResponse {
  operation: WalletOperationInfo;
}

export interface SwitchWalletNetworkRequest {
  chainId: number;
}

export interface SwitchWalletNetworkResponse {
  operation: WalletOperationInfo;
}

export interface CancelWalletOperationResponse {
  canceled: boolean;
}

export type PrivacyDetectorState = "unpaired" | "off" | "ready" | "loading" | "untrusted" | "mismatch" | "unreachable" | "error";

export interface PrivacyDetectorView {
  /** localChats under its old name. */
  enabled: boolean;
  /** Who runs the detector, as setServiceMode sets it. */
  mode: ServiceMode;
  /** "Also check chats with models on this Mac". Hosted chats need the detector either way. */
  localChats: boolean;
  paired: boolean;
  port: number;
  state: PrivacyDetectorState;
  message: string;
}

export interface ContactView {
  id: string;
  label: string;
  address: string;
  note?: string;
  favourite?: boolean;
  ens?: string;
  source: "settings" | "chat";
}

export interface ListContactsResponse {
  contacts: ContactView[];
}

// Memory across chats, stage 1 (internal/app/memory.go). The agent reads the same records
// through memory_recall, as handles.
export interface MemoryPreferences {
  defaultAsset: string;
  replyLength: string;
  source: string;
}

export interface MemoryPayment {
  txHash?: string;
  createdMs?: number;
  to: string;
  label?: string;
  amount: string;
  asset: string;
  date: string;
  state: string;
}

export interface GetMemoryResponse {
  preferences: MemoryPreferences;
  assetChoices: string[];
  contacts: ContactView[];
  /** A contact's ID mapped to the asset the user saved for paying it. */
  contactAssets: Record<string, string>;
  /** A checksummed address that is no saved contact mapped to the asset the user saved for paying it. */
  addressAssets?: Record<string, string>;
  recentPayments: MemoryPayment[];
  /** What the user asked Verity to remember, as typed. The agent reads them only through a recall. */
  notes: MemoryNoteView[];
}

export interface MemoryNoteView {
  id: number;
  text: string;
  /** "chat" for a note saved from a confirmed dialog in a chat, "settings" for one typed here. */
  source: string;
  createdAtMs: number;
}

export interface SetPreferencesRequest {
  defaultAsset?: string;
  replyLength?: string;
  /** A contact's ID mapped to its payment asset; "" clears it. */
  contactAssets?: Record<string, string>;
  /** An address mapped to its payment asset; "" clears it. */
  addressAssets?: Record<string, string>;
}

export interface ForgetWalletResponse {
  forgotten: boolean;
  extensionGuidance: string;
}

export interface SetWatchAddressRequest {
  address: string;
}

export interface SetWatchAddressResponse {
  wallet: WalletStateView;
}

// Trading (DA-84): positions and P&L against ETH.
export interface PositionView {
  asset: string;
  decimals: number;
  held: string;
  tracked: string;
  untracked: string;
  costWei: string;
  exitValueWei?: string;
  unrealizedWei?: string;
  realizedWei: string;
  feesWei: string;
  entryPrice?: string;
  markPrice?: string;
  fills: number;
}

export interface OrderView {
  id: string;
  kind: "limit" | "stop_loss" | "take_profit" | "dca";
  assetIn: string;
  assetOut: string;
  amountIn: string;
  decimalsIn: number;
  priceBase: string;
  priceQuote: string;
  op: "" | "lte" | "gte";
  price: string;
  floor: string;
  slippageBps?: number;
  periodS: number;
  fillsTotal: number;
  fillsDone: number;
  nextAtMs: number;
  expiresAtMs: number;
  state: "armed" | "triggered" | "filling" | "filled" | "expired" | "cancelled" | "failed";
  reason: string;
  ocoGroup?: string;
  updatedAtMs: number;
}

export interface CreateOrderRequest {
  kind: string;
  assetIn: string;
  assetOut: string;
  amountIn: string;
  priceBase: string;
  priceQuote: string;
  op?: string;
  price?: string;
  floor?: string;
  periodS?: number;
  fills?: number;
  expiresInS: number;
  slippageBps?: number;
}

export interface CreateBracketRequest {
  assetIn: string;
  assetOut: string;
  amountIn: string;
  priceBase: string;
  priceQuote: string;
  stop: string;
  stopFloor: string;
  takeProfit: string;
  expiresInS: number;
  slippageBps?: number;
}

export interface FillReviewView {
  orderId: string;
  assetIn: string;
  assetOut: string;
  decimalsIn: number;
  decimalsOut: number;
  amountIn: string;
  minOut: string;
  slippageBps?: number;
  simulatedOut: string;
  poolFee: number;
  priceLimited: boolean;
  maxNetworkFeeWei: string;
  calls: number;
  block: number;
  warnings: string[];
  riskHash: string;
  expiresAtMs: number;
  // The order's approved budget covers the fill: only the swap is signed (DA-104).
  usesAllowance?: boolean;
}

// Staking (DA-86): Lido on Ethereum Sepolia. Amounts are base-unit strings (18 decimals).
export type StakingAction = "submit" | "approve" | "wrap" | "unwrap";

export interface StakingActivity {
  operation: string;
  action: StakingAction;
  amount: string;
  status: string;
  hash?: string;
}

export interface StakingPosition {
  eth: string;
  steth: string;
  shares: string;
  wsteth: string;
  allowance: string;
  stakeLimit: string;
  paused: boolean;
  stethPerWsteth: string;
  block: number;
  history: StakingActivity[];
}

export interface FlashRunView { operation: string; kind: string; source: string; token: string; amount: string; status: string; hash?: string; }
export interface FlashStatus { receiver: string; deployed: boolean; valid: boolean; block: number; history: FlashRunView[]; }
export interface FlashOpportunity { profitable: boolean; source: string; LoanFee: string; Token: string; Amount: string; QuoteMid: string; QuoteFinal: string; NetProfit: string; LoanFeeTier: number; BuyFee: number; SellFee: number; block: number; message: string; }
export interface BridgeTransferView { Operation: string; Amount: string; Status: string; Hash: string; DestChain: number; }

// Lending (DA-85): Aave V3 Sepolia reserves. Amounts are base-unit strings.
export type LendingAsset = "USDC" | "WETH" | "LINK";

export interface LendingReserveView {
  asset: LendingAsset;
  decimals: number;
  supplyRoom?: string;
  available: string;
  supplied: string;
}

export interface LendingActivity {
  operation: string;
  asset: LendingAsset;
  action: "approve" | "supply" | "withdraw";
  amount: string;
  status: string;
  hash?: string;
}

export interface LendingPosition {
  reserves: LendingReserveView[];
  history: LendingActivity[];
  block: number;
}

export interface GetPositionsResponse {
  chainId: number;
  quote: string;
  block: number;
  positions: PositionView[];
  skipped: number;
}

export interface ReadBalanceRequest {
  address?: string;
}

export interface BalanceResult {
  address: string;
  chainId: number;
  wei: string;
  formattedEth: string;
  blockNumber: number;
  blockHash: string;
  blockTimeUnix: number;
  headerAgeSec: number;
  profileLabel: string;
  safeOrigin: string;
  sourceLabel: string;
}

export interface ReadBalanceResponse {
  balance: BalanceResult;
}

// --- Links ---

export interface OpenExternalLinkRequest {
  url: string;
}

export interface OpenExternalLinkResponse {
  opened: boolean;
  canonicalUrl?: string;
}

// --- Notices ---

// Contract watcher (DA-99).
export interface WatchAlertView {
  id: number;
  chainId: number;
  kind: string;
  severity: "info" | "warning" | "critical";
  subject: string;
  block: number;
  txHash?: string;
  message: string;
  holdVenue?: string;
  createdMs: number;
  ackedMs?: number;
}

export interface WatchChainStatus {
  chainId: number;
  name: string;
  state: string;
  mode: string;
  socket?: string;
  head: number;
  intervalSec: number;
  checkedMs: number;
  error?: string;
}

// Morpho (DA-100): what GetMorpho reads at one block.
export interface MorphoMarketView {
  key: string; name: string; loanAsset: string; collateralAsset: string;
  supplyAssets: string; borrowAssets: string; liquidity: string; utilizationPct: string;
  borrowApyPct: string; supplyApyPct: string; lltvPct: string; oraclePrice: string;
  supplied: string; borrowed: string; collateral: string; healthFactor?: string; liquidationPrice?: string; maxBorrowMore: string;
}
export interface MorphoAllocationView { market: string; cap: string; supplied: string; pendingCap?: string; pendingAtSec?: number; inQueue: boolean }
export interface MorphoVaultView {
  key: string; name: string; address: string; asset: string; totalAssets: string; apyPct: string; feePct: string;
  curator: string; timelockSec: number; markets: number; shares: string; value: string; canWithdraw: string;
  version: number; own: boolean; allocations?: MorphoAllocationView[]; feeRecipient?: string;
}
export interface MorphoView { block: number; markets: MorphoMarketView[]; vaults: MorphoVaultView[]; creatable: string[] | null }
export interface MorphoActionRow { operation: string; action: string; targetKey: string; target: string; asset: string; amount: string; status: string; hash: string; createdMs: number }
export interface MorphoLiquidationCandidate { market: string; borrower: string; borrowed: string; collateral: string; healthFactor: string; liquidatable: boolean }

// Values the chat command menu fills into its templates (GetChatHints).
export interface ChatHints {
  openAlert?: string;
  ownVaults: string[];
  openExpectations: string[];
  destination: string;
}

// One transaction, token movement, approval, or event of the wallet (ListWatchActivity).
export interface WatchActivityRow {
  id: number; chainId: number; block: number; txHash: string; logIndex: number;
  kind: "tx_sent" | "tx_received" | "token_received" | "token_sent" | "approval" | "event";
  counterparty: string; label: string; token: string; symbol: string; decimals: number; amount: string; ok: boolean; flag: string; createdMs: number; priceAsset?: string;
  /** The network fee in wei of a sent transaction, from its receipt. */
  feeWei?: string;
}

export interface ActivityUSDQuote {
  chainId: number;
  asset: string;
  priceUSD: string;
  feed: string;
  updatedAtMs: number;
  block: number;
}

export interface WatchStatusView {
  running: boolean;
  lastPassMs: number;
  chains: WatchChainStatus[];
  openAlerts: number;
  badge: number;
  heldVenues: string[];
}

export interface AppNotice {
  kind: string;
  payload?: unknown;
}

export type NoticeListener = (notice: AppNotice) => void;

// Terminal wallet-bridge outcome, sent for every result the bridge page reports ("ok" also
// sends wallet.updated). errorCode "invalid_wallet_response" means Go refused the reported
// address or chain ID; "chain_mismatch" means the wallet did not switch.
export type WalletResultStatus = "ok" | "rejected" | "unrecognized_chain" | "no_provider" | "atomic_unsupported" | "error";

export interface WalletResultNotice {
  operationId: string;
  kind: WalletOperationKind;
  status: WalletResultStatus;
  targetChainId?: number;
  providerName?: string;
  errorCode?: string;
}

/** An autopay pass holding the simulator while it pays due grant periods. */
export interface AutopayNotice {
  running: boolean;
  count: number;
}

/** A scheduled grant payment that autopay ran without a prompt. */
export interface GrantPaymentNotice {
  source: "schedule";
  grantId: string;
  status: string;
  txHash?: string;
  code?: string;
  message?: string;
}

// Voice input (DA-58). Audio stays on the Mac; transcripts only fill the composer.
export type VoiceEngineID = "apple-en-US" | "apple-en-IN" | "apple-new-en-US";

export interface VoiceEngineInfo {
  id: VoiceEngineID;
  label: string;
  available: boolean;
  live: boolean;
  reason?: string;
}

export interface VoiceStatusResponse {
  engines: VoiceEngineInfo[];
}

export type VoiceEventType = "state" | "partial" | "final" | "error";
export type VoiceState = "listening" | "transcribing" | "idle";

export interface VoiceEventNotice {
  type: VoiceEventType;
  engine: VoiceEngineID;
  session: number;
  state?: VoiceState;
  text?: string;
  message?: string;
  elapsedMs?: number;
  // Token fixes Go applied to a final transcript, for example "ADH" to "ETH".
  changes?: { from: string; to: string }[];
}

const voiceEngineIDs: ReadonlySet<string> = new Set(["apple-en-US", "apple-en-IN", "apple-new-en-US"]);
const voiceEventTypes: ReadonlySet<string> = new Set(["state", "partial", "final", "error"]);
const voiceStates: ReadonlySet<string> = new Set(["listening", "transcribing", "idle"]);

export type KnownNotice =
  | { kind: "voice.event"; payload: VoiceEventNotice }
  | { kind: "chat.delta"; payload: ChatDeltaNotice }
  | { kind: "chat.done"; payload: ChatDoneNotice }
  | { kind: "chat.step"; payload: ChatStepNotice }
  | { kind: "chat.event"; payload: ChatEventNotice }
  | { kind: "chat.follow_up"; payload: ChatFollowUpNotice }
  | { kind: "chat.follow_up_skipped"; payload: ChatFollowUpSkippedNotice }
  | { kind: "chat.compacting"; payload: ChatCompactingNotice }
  | { kind: "wallet.updated" }
  | { kind: "x402.updated" }
  | { kind: "wallet.result"; payload: WalletResultNotice }
  | { kind: "payment.status_updated"; payload: PaymentTrackingNotice }
  | { kind: "payment.receipt"; payload: PaymentTrackingNotice }
  | { kind: "call.sequence_stopped"; payload: SequenceStoppedNotice }
  | { kind: "call.sequence_paused"; payload: SequencePausedNotice }
  | { kind: "call.status_updated"; payload: CallStatusNotice }
  | { kind: "grant.payment"; payload: GrantPaymentNotice }
  | { kind: "grant.autopay"; payload: AutopayNotice }
  | { kind: "health.pong"; payload: PongNoticePayload }
  | { kind: "document.read"; payload: { document: DocumentView } }
  | { kind: "payment_offer.updated"; payload: { offer: PaymentOfferView } };

export type KnownNoticeListener = (notice: KnownNotice) => void;

interface RPCResponseEnvelope<T> {
  ok: unknown;
  result?: T;
  error?: Partial<APIErrorPayload>;
}

type TaggedNoticeReceiver = ((notice: unknown) => void) & {
  __alBridgeReceiver?: boolean;
};

interface WebKitBridgeHost {
  webkit?: {
    messageHandlers?: {
      api?: {
        postMessage(payload: string): Promise<unknown>;
      };
    };
  };
  __alReceiveNotice?: TaggedNoticeReceiver;
  __alPendingNotices?: unknown[];
}

// A dev-server stand-in for the native handler. It returns the same JSON reply strings as Go
// so the parsing path below is exercised identically. It is only ever set in DEV builds.
interface DevTransport {
  postMessage(payload: string): Promise<unknown>;
}

const listeners = new Set<NoticeListener>();
const pendingBeforeSubscribe: AppNotice[] = [];
let devTransport: DevTransport | null = null;

function getBridgeHost(): WebKitBridgeHost | null {
  if (typeof window === "undefined") {
    return null;
  }
  return window as unknown as WebKitBridgeHost;
}

function normalizeNotice(raw: unknown): AppNotice | null {
  if (!raw || typeof raw !== "object" || Array.isArray(raw)) {
    return null;
  }
  const rec = raw as Record<string, unknown>;
  if (typeof rec.kind !== "string" || rec.kind.length === 0) {
    return null;
  }
  return {
    kind: rec.kind,
    payload: rec.payload,
  };
}

const dispatchNotice: TaggedNoticeReceiver = Object.assign(
  function dispatchNotice(raw: unknown): void {
    const notice = normalizeNotice(raw);
    if (!notice) {
      return;
    }
    if (listeners.size === 0) {
      pendingBeforeSubscribe.push(notice);
      if (pendingBeforeSubscribe.length > 100) {
        pendingBeforeSubscribe.shift();
      }
      return;
    }
    for (const listener of [...listeners]) {
      try {
        listener(notice);
      } catch {
        // Isolate individual subscriber errors from the native notice bus.
      }
    }
  },
  { __alBridgeReceiver: true }
);

function ensureNoticeReceiverInstalled(): void {
  const host = getBridgeHost();
  if (!host) {
    return;
  }
  // Install initially, or replace an older module closure on dev HMR while preserving external test wrappers.
  if (
    typeof host.__alReceiveNotice !== "function" ||
    host.__alReceiveNotice.__alBridgeReceiver === true
  ) {
    host.__alReceiveNotice = dispatchNotice;
  }
  if (Array.isArray(host.__alPendingNotices) && host.__alPendingNotices.length > 0) {
    const queued = host.__alPendingNotices.splice(0);
    for (const item of queued) {
      dispatchNotice(item);
    }
  }
}

ensureNoticeReceiverInstalled();

export function isNativeBridgeAvailable(): boolean {
  const host = getBridgeHost();
  return typeof host?.webkit?.messageHandlers?.api?.postMessage === "function";
}

export type BridgeMode = "native" | "mock" | "none";

export function bridgeMode(): BridgeMode {
  if (isNativeBridgeAvailable()) {
    return "native";
  }
  return devTransport ? "mock" : "none";
}

// Installs the dev mock when running under the Vite dev server in a plain browser.
// import.meta.env.DEV is a build-time false in production, so Rollup drops the branch and the
// dynamic import, and the mock never reaches dist/.
export async function initBridge(): Promise<void> {
  if (import.meta.env.DEV && !isNativeBridgeAvailable() && new URLSearchParams(window.location.search).get("backend") === "http") {
    const http = await import("../dev/httpBackend");
    devTransport = http.installHttpBackend((raw: unknown) => dispatchNotice(raw));
    return;
  }
  if (import.meta.env.DEV && !isNativeBridgeAvailable()) {
    const mock = await import("../dev/mockBackend");
    devTransport = mock.installMockBackend((raw: unknown) => dispatchNotice(raw));
  }
}

export function subscribeNotices(listener: NoticeListener): () => void {
  ensureNoticeReceiverInstalled();
  listeners.add(listener);
  if (pendingBeforeSubscribe.length > 0) {
    const buffered = pendingBeforeSubscribe.splice(0);
    for (const notice of buffered) {
      try {
        listener(notice);
      } catch {
        // Isolate subscriber error.
      }
    }
  }
  return () => {
    listeners.delete(listener);
  };
}

function isRecord(v: unknown): v is Record<string, unknown> {
  return !!v && typeof v === "object" && !Array.isArray(v);
}

function str(v: unknown): v is string {
  return typeof v === "string";
}

function num(v: unknown): v is number {
  return typeof v === "number" && Number.isFinite(v);
}

function parseLeftover(v: unknown): LeftoverAllowance | null {
  if (!isRecord(v) || !num(v.chainId) || !str(v.token) || !str(v.tokenSymbol) || !str(v.spender)) {
    return null;
  }
  const leftover: LeftoverAllowance = { chainId: v.chainId, token: v.token, tokenSymbol: v.tokenSymbol, spender: v.spender };
  if (str(v.spenderName) && v.spenderName !== "") {
    leftover.spenderName = v.spenderName;
  }
  return leftover;
}

const messageStatuses: ReadonlySet<string> = new Set([
  "streaming",
  "complete",
  "stopped",
  "interrupted",
  "error",
]);

const walletResultStatuses: ReadonlySet<string> = new Set([
  "ok",
  "rejected",
  "unrecognized_chain",
  "no_provider",
  "atomic_unsupported",
  "error",
]);

// Validates a raw notice against the known kinds; unknown kinds and malformed payloads return null.
export function parseNotice(notice: AppNotice): KnownNotice | null {
  const p = notice.payload;
  switch (notice.kind) {
    case "chat.delta":
      if (
        isRecord(p) &&
        str(p.conversationId) &&
        str(p.turnId) &&
        num(p.messageId) &&
        str(p.delta)
      ) {
        return {
          kind: "chat.delta",
          payload: {
            conversationId: p.conversationId,
            turnId: p.turnId,
            messageId: p.messageId,
            delta: p.delta,
          },
        };
      }
      return null;
    case "chat.done":
      if (
        isRecord(p) &&
        str(p.conversationId) &&
        str(p.turnId) &&
        num(p.messageId) &&
        str(p.status) &&
        messageStatuses.has(p.status)
      ) {
        const payload: ChatDoneNotice = {
          conversationId: p.conversationId,
          turnId: p.turnId,
          messageId: p.messageId,
          status: p.status as MessageStatus,
        };
        if (str(p.errorCode) && p.errorCode !== "") {
          payload.errorCode = p.errorCode;
        }
        if (str(p.errorMessage) && p.errorMessage !== "") {
          payload.errorMessage = p.errorMessage;
        }
        if (p.historyWriteFailed === true) {
          payload.historyWriteFailed = true;
        }
        if (num(p.writeFailures) && p.writeFailures > 0) {
          payload.writeFailures = p.writeFailures;
        }
        if (str(p.text)) {
          payload.text = p.text;
        }
        if (str(p.state) && p.state !== "") {
          payload.state = p.state;
        }
        return { kind: "chat.done", payload };
      }
      return null;
    case "chat.step":
      if (
        isRecord(p) &&
        str(p.conversationId) &&
        str(p.turnId) &&
        str(p.kind) &&
        str(p.label)
      ) {
        return {
          kind: "chat.step",
          payload: { conversationId: p.conversationId, turnId: p.turnId, kind: p.kind, label: p.label },
        };
      }
      return null;
    case "chat.event":
      if (isRecord(p) && str(p.conversationId) && str(p.eventId) && str(p.kind)) {
        return { kind: "chat.event", payload: { conversationId: p.conversationId, eventId: p.eventId, kind: p.kind } };
      }
      return null;
    case "chat.follow_up":
      if (isRecord(p) && str(p.conversationId) && str(p.turnId)) {
        return { kind: "chat.follow_up", payload: { conversationId: p.conversationId, turnId: p.turnId } };
      }
      return null;
    case "chat.follow_up_skipped":
      if (isRecord(p) && str(p.conversationId)) {
        return { kind: "chat.follow_up_skipped", payload: { conversationId: p.conversationId } };
      }
      return null;
    case "chat.compacting":
      if (isRecord(p) && str(p.conversationId) && typeof p.active === "boolean") {
        return { kind: "chat.compacting", payload: { conversationId: p.conversationId, active: p.active } };
      }
      return null;
    case "wallet.updated":
      return { kind: "wallet.updated" };
    case "payment.status_updated":
    case "payment.receipt": {
      if (!isRecord(p) || !str(p.reviewId)) {
        return null;
      }
      const payload: PaymentTrackingNotice = {
        reviewId: p.reviewId,
        conversationIds: Array.isArray(p.conversationIds) ? p.conversationIds.filter(str) : [],
        state: str(p.state) ? p.state : "",
      };
      const receipt = isRecord(p.receipt) ? p.receipt : null;
      const pending = isRecord(p.pending) ? p.pending : null;
      const hash = receipt?.txHash ?? pending?.txHash;
      if (str(hash) && hash !== "") {
        payload.txHash = hash;
      }
      if (receipt && str(receipt.status)) {
        payload.receiptStatus = receipt.status;
      }
      if (p.revivedAfterRejection === true) {
        payload.revivedAfterRejection = true;
      }
      const outcome = receipt?.outcome ?? pending?.outcome;
      if (str(outcome) && outcome !== "") {
        payload.outcome = outcome;
      }
      const replacedBy = receipt?.replacedBy ?? pending?.replacedBy;
      if (str(replacedBy) && replacedBy !== "") {
        payload.replacedBy = replacedBy;
      }
      return notice.kind === "payment.receipt" ? { kind: "payment.receipt", payload } : { kind: "payment.status_updated", payload };
    }
    case "call.sequence_stopped": {
      if (!isRecord(p) || !str(p.sequenceId)) {
        return null;
      }
      const payload: SequenceStoppedNotice = { sequenceId: p.sequenceId, reason: str(p.reason) ? p.reason : "" };
      const leftover = parseLeftover(p.leftover);
      if (leftover) {
        payload.leftover = leftover;
      }
      return { kind: "call.sequence_stopped", payload };
    }
    case "call.sequence_paused": {
      if (!isRecord(p) || !str(p.sequenceId) || !num(p.step) || !num(p.steps) || !str(p.reason)) {
        return null;
      }
      const payload: SequencePausedNotice = {
        sequenceId: p.sequenceId, step: p.step, steps: p.steps, stepKind: str(p.stepKind) ? p.stepKind : "", reason: p.reason,
      };
      const leftover = parseLeftover(p.leftover);
      if (leftover) {
        payload.leftover = leftover;
      }
      return { kind: "call.sequence_paused", payload };
    }
    case "call.status_updated": {
      if (!isRecord(p) || !str(p.id) || !str(p.kind) || !num(p.chainId) || !str(p.state) || typeof p.active !== "boolean") {
        return null;
      }
      const payload: CallStatusNotice = { id: p.id, kind: p.kind, chainId: p.chainId, state: p.state, active: p.active };
      if (p.watching === true) {
        payload.watching = true;
      }
      for (const key of ["grantId", "txHash", "outcome", "replacedBy"] as const) {
        const value = p[key];
        if (str(value) && value !== "") {
          payload[key] = value;
        }
      }
      return { kind: "call.status_updated", payload };
    }
    case "grant.autopay":
      if (isRecord(p) && typeof p.running === "boolean") {
        return { kind: "grant.autopay", payload: { running: p.running, count: num(p.count) ? p.count : 0 } };
      }
      return null;
    case "grant.payment":
      if (isRecord(p) && p.source === "schedule" && str(p.grantId) && str(p.status)) {
        const payload: GrantPaymentNotice = { source: p.source, grantId: p.grantId, status: p.status };
        if (str(p.txHash) && p.txHash !== "") payload.txHash = p.txHash;
        if (str(p.code) && p.code !== "") payload.code = p.code;
        if (str(p.message) && p.message !== "") payload.message = p.message;
        return { kind: "grant.payment", payload };
      }
      return null;
    case "x402.updated":
      return { kind: "x402.updated" };
    case "wallet.result":
      if (
        isRecord(p) &&
        str(p.operationId) &&
        (p.kind === "connect" || p.kind === "switch" || p.kind === "sign_tx" || p.kind === "send_batch" || p.kind === "request_grant" ||
          p.kind === "sign_call" || p.kind === "send_calls" || p.kind === "disable_grant" || p.kind === "railgun") &&
        str(p.status) &&
        walletResultStatuses.has(p.status)
      ) {
        const payload: WalletResultNotice = {
          operationId: p.operationId,
          kind: p.kind,
          status: p.status as WalletResultStatus,
        };
        if (num(p.targetChainId)) {
          payload.targetChainId = p.targetChainId;
        }
        if (str(p.providerName) && p.providerName !== "") {
          payload.providerName = p.providerName;
        }
        if (str(p.errorCode) && p.errorCode !== "") {
          payload.errorCode = p.errorCode;
        }
        return { kind: "wallet.result", payload };
      }
      return null;
    case "document.read":
      // Only the id and conversation are relied on: the documents are reloaded from them.
      if (isRecord(p) && isRecord(p.document) && str(p.document.id) && str(p.document.conversationId)) {
        return { kind: "document.read", payload: { document: p.document as unknown as DocumentView } };
      }
      return null;
    case "payment_offer.updated":
      if (isRecord(p) && isRecord(p.offer) && str(p.offer.id) && str(p.offer.conversationId)) {
        return { kind: "payment_offer.updated", payload: { offer: p.offer as unknown as PaymentOfferView } };
      }
      return null;
    case "health.pong":
      if (isRecord(p) && num(p.timestampMs)) {
        const payload: PongNoticePayload = { timestampMs: p.timestampMs };
        if (str(p.echo)) {
          payload.echo = p.echo;
        }
        return { kind: "health.pong", payload };
      }
      return null;
    case "voice.event":
      if (
        isRecord(p) &&
        str(p.type) &&
        voiceEventTypes.has(p.type) &&
        str(p.engine) &&
        voiceEngineIDs.has(p.engine) &&
        num(p.session)
      ) {
        const payload: VoiceEventNotice = {
          type: p.type as VoiceEventType,
          engine: p.engine as VoiceEngineID,
          session: p.session,
        };
        if (str(p.state) && voiceStates.has(p.state)) {
          payload.state = p.state as VoiceState;
        }
        if (str(p.text)) {
          payload.text = p.text;
        }
        if (str(p.message)) {
          payload.message = p.message;
        }
        if (num(p.elapsedMs)) {
          payload.elapsedMs = p.elapsedMs;
        }
        if (Array.isArray(p.changes)) {
          const changes = p.changes.filter(
            (c): c is { from: string; to: string } => isRecord(c) && str(c.from) && str(c.to)
          );
          if (changes.length > 0) {
            payload.changes = changes.map((c) => ({ from: c.from, to: c.to }));
          }
        }
        return { kind: "voice.event", payload };
      }
      return null;
    default:
      return null;
  }
}

export function subscribeAppNotices(listener: KnownNoticeListener): () => void {
  return subscribeNotices((raw) => {
    const known = parseNotice(raw);
    if (known) {
      listener(known);
    }
  });
}

async function invoke<TResult, TParams = Record<string, unknown>>(
  method: string,
  params?: TParams
): Promise<TResult> {
  const host = getBridgeHost();
  const handler = host?.webkit?.messageHandlers?.api ?? devTransport;
  if (!handler || typeof handler.postMessage !== "function") {
    throw new BridgeError("bridge_unavailable", "Native desktop bridge is unavailable.");
  }

  const envelope = params === undefined ? { method } : { method, params };
  let rawReply: unknown;
  try {
    rawReply = await handler.postMessage(JSON.stringify(envelope));
  } catch (err) {
    throw new BridgeError(
      "bridge_transport",
      err instanceof Error ? err.message : "Native bridge call failed."
    );
  }

  if (typeof rawReply !== "string") {
    throw new BridgeError("invalid_response", "Native bridge returned a non-string reply.");
  }

  let parsed: RPCResponseEnvelope<TResult>;
  try {
    parsed = JSON.parse(rawReply) as RPCResponseEnvelope<TResult>;
  } catch {
    throw new BridgeError("invalid_response", "Native bridge returned malformed JSON.");
  }

  if (!parsed || typeof parsed !== "object" || Array.isArray(parsed) || parsed.ok !== true) {
    const code =
      typeof parsed?.error?.code === "string" && parsed.error.code.length > 0
        ? parsed.error.code
        : "unknown_error";
    const message =
      typeof parsed?.error?.message === "string" && parsed.error.message.length > 0
        ? parsed.error.message
        : "Request failed.";
    throw new BridgeError(code, message);
  }

  return parsed.result as TResult;
}

// Mirror GetChainHeadResponse and UIPreferences in internal/app (Task 4 adds the Go side).
export interface GetChainHeadResponse {
  chainId: number;
  blockNumber: number;
  blockTimeUnix: number;
  baseFeeWei: string;
}

export type UIView = "agent" | "overview" | "approvals" | "contacts" | "wallet" | "settings";

export interface UIPreferences {
  theme: "dark" | "light";
  lastView: UIView;
}

export const desktopAPI = {
  takePaymentLink(): Promise<TakePaymentLinkResponse> {
    return invoke("TakePaymentLink", {});
  },
  ping(params: PingRequest = {}): Promise<PingResponse> {
    return invoke<PingResponse, PingRequest>("Ping", params);
  },

  // Settings & profiles
  getSettings(): Promise<SettingsView> {
    return invoke<SettingsView>("GetSettings");
  },
  listBrowsers(): Promise<ListBrowsersResponse> {
    return invoke<ListBrowsersResponse>("ListBrowsers");
  },
  setWalletBrowser(req: SetWalletBrowserRequest): Promise<SetWalletBrowserResponse> {
    return invoke("SetWalletBrowser", req);
  },
  captureSecret(req: CaptureSecretRequest): Promise<CaptureSecretResponse> {
    return invoke("CaptureSecret", req);
  },
  getVoiceStatus(): Promise<VoiceStatusResponse> {
    return invoke<VoiceStatusResponse>("GetVoiceStatus", {});
  },
  startVoice(engine: VoiceEngineID): Promise<{ ok: boolean }> {
    return invoke("StartVoice", { engine });
  },
  stopVoice(): Promise<{ ok: boolean }> {
    return invoke("StopVoice", {});
  },
  cancelVoice(): Promise<{ ok: boolean }> {
    return invoke("CancelVoice", {});
  },
  getWalletRPC(): Promise<{ url: string; scope: string }> {
    return invoke("GetWalletRPC");
  },
  getWalletBrowserTor(): Promise<{ enabled: boolean; torOn: boolean }> {
    return invoke("GetWalletBrowserTor");
  },
  setWalletBrowserTor(req: { enabled: boolean }): Promise<{ enabled: boolean; torOn: boolean }> {
    return invoke("SetWalletBrowserTor", req);
  },
  probeModelDraft(req: ModelDraftRequest): Promise<ProbeModelDraftResponse> {
    return invoke("ProbeModelDraft", req);
  },
  testModelDraft(req: ModelDraftRequest): Promise<TestModelDraftResponse> {
    return invoke("TestModelDraft", req);
  },
  activateModel(req: ModelDraftRequest): Promise<ActivateModelResponse> {
    return invoke("ActivateModel", req);
  },
  setDefaultModel(req: SetDefaultModelRequest): Promise<SetDefaultModelResponse> {
    return invoke("SetDefaultModel", req);
  },
  updateModelOptions(req: UpdateModelOptionsRequest): Promise<UpdateModelOptionsResponse> {
    return invoke("UpdateModelOptions", req);
  },
  removeModel(req: RemoveModelRequest): Promise<RemoveModelResponse> {
    return invoke("RemoveModel", req);
  },
  testRPCDraft(req: RPCDraftRequest): Promise<TestRPCDraftResponse> {
    return invoke("TestRPCDraft", req);
  },
  activateRPC(req: RPCDraftRequest): Promise<ActivateRPCResponse> {
    return invoke("ActivateRPC", req);
  },
  activateNetworkPreset(req: ActivateNetworkPresetRequest): Promise<ActivateRPCResponse> {
    return invoke("ActivateNetworkPreset", req);
  },
  setActiveRPC(req: SetActiveRPCRequest): Promise<SetActiveRPCResponse> {
    return invoke("SetActiveRPC", req);
  },
  removeRPC(req: RemoveRPCRequest): Promise<RemoveRPCResponse> {
    return invoke("RemoveRPC", req);
  },
  retryKeychainUnlock(): Promise<RetryKeychainUnlockResponse> {
    return invoke<RetryKeychainUnlockResponse>("RetryKeychainUnlock");
  },
  checkModelConnection(req: CheckConnectionRequest): Promise<CheckConnectionResponse> {
    return invoke("CheckModelConnection", req);
  },
  checkRPCProfile(req: CheckConnectionRequest): Promise<CheckConnectionResponse> {
    return invoke("CheckRPCProfile", req);
  },
  getStatus(): Promise<GetStatusResponse> {
    return invoke<GetStatusResponse>("GetStatus");
  },
  setLocalnetMode(req: SetLocalnetModeRequest): Promise<GetStatusResponse> {
    return invoke("SetLocalnetMode", req);
  },
  setServiceMode(req: SetServiceModeRequest): Promise<GetStatusResponse> {
    return invoke("SetServiceMode", req);
  },
  restartService(req: RestartServiceRequest): Promise<GetStatusResponse> {
    return invoke("RestartService", req);
  },
  setHeliosConsensus(req: SetHeliosConsensusRequest): Promise<GetStatusResponse> {
    return invoke("SetHeliosConsensus", req);
  },
  discoverLocalModels(): Promise<DiscoverLocalModelsResponse> {
    return invoke<DiscoverLocalModelsResponse>("DiscoverLocalModels");
  },
  discoverOwnServices(): Promise<DiscoverOwnServicesResponse> {
    return invoke<DiscoverOwnServicesResponse>("DiscoverOwnServices");
  },
  getLicenseNotices(): Promise<GetLicenseNoticesResponse> {
    return invoke<GetLicenseNoticesResponse>("GetLicenseNotices");
  },
  getLicenseNotice(req: GetLicenseNoticeRequest): Promise<GetLicenseNoticeResponse> {
    return invoke("GetLicenseNotice", req);
  },

  // Conversations & chat
  listConversations(): Promise<ListConversationsResponse> {
    return invoke<ListConversationsResponse>("ListConversations");
  },
  createConversation(req: CreateConversationRequest = {}): Promise<CreateConversationResponse> {
    return invoke("CreateConversation", req);
  },
  getConversation(req: GetConversationRequest): Promise<GetConversationResponse> {
    return invoke("GetConversation", req);
  },
  renameConversation(req: RenameConversationRequest): Promise<RenameConversationResponse> {
    return invoke("RenameConversation", req);
  },
  setExplainOnly(req: SetExplainOnlyRequest): Promise<SetExplainOnlyResponse> {
    return invoke("SetExplainOnly", req);
  },
  deleteConversation(req: DeleteConversationRequest): Promise<DeleteConversationResponse> {
    return invoke("DeleteConversation", req);
  },
  sendChat(req: SendChatRequest): Promise<SendChatResponse> {
    return invoke("SendChat", req);
  },
  answerQuestion(req: AnswerQuestionRequest): Promise<AnswerQuestionResponse> {
    return invoke("AnswerQuestion", req);
  },
  payExternalAddress(req: PayExternalAddressRequest): Promise<SendChatResponse> {
    return invoke("PayExternalAddress", req);
  },
  confirmPaymentOffer(req: ConfirmPaymentOfferRequest): Promise<ConfirmPaymentOfferResponse> {
    return invoke("ConfirmPaymentOffer", req);
  },
  dismissPaymentOffer(req: DismissPaymentOfferRequest): Promise<DismissPaymentOfferResponse> {
    return invoke("DismissPaymentOffer", req);
  },
  triggerEventFollowUp(req: TriggerEventFollowUpRequest): Promise<TriggerEventFollowUpResponse> {
    return invoke("TriggerEventFollowUp", req);
  },
  stopChat(req: StopChatRequest): Promise<StopChatResponse> {
    return invoke("StopChat", req);
  },

  // Attached documents
  attachDocument(req: { conversationId: string }): Promise<{ canceled: boolean; document?: DocumentView }> {
    return invoke("AttachDocument", req);
  },
  listDocuments(req: { conversationId: string }): Promise<{ documents: DocumentView[] }> {
    return invoke("ListDocuments", req);
  },
  getDocument(req: { id: string }): Promise<DocumentDetail> {
    return invoke("GetDocument", req);
  },
  removeDocument(req: { id: string }): Promise<Record<string, never>> {
    return invoke("RemoveDocument", req);
  },

  explainChainTransaction(req: { hash: string }): Promise<{ transactions: ChainTransaction[] }> {
    return invoke("ExplainChainTransaction", req);
  },
  downloadPaymentReceipt(req: { id: string; includePrivateNote?: boolean }): Promise<{ saved: boolean; openedInPreview?: boolean }> {
    return invoke("DownloadPaymentReceipt", req);
  },
  /** Opens a PDF statement of the named rows, built from stored records only. */
  downloadStatement(req: { watchIds: number[]; paymentTxs: string[] }): Promise<{ saved: boolean; openedInPreview?: boolean }> {
    return invoke("DownloadStatement", req);
  },
  listPayments(req: { conversationId?: string } = {}): Promise<PaymentList> {
    return invoke("ListPayments", req);
  },
  preparePayment(req: { ids: string[] }): Promise<{ review: PaymentReview }> {
    return invoke("PreparePayment", req);
  },
  revisePaymentTransfer(req: { id: string; amount?: string; contactId?: string }): Promise<{ proposal: PaymentProposal }> {
    return invoke("RevisePaymentTransfer", req);
  },
  revisePaymentAmount(req: { id: string; amount: string }): Promise<{ proposal: PaymentProposal }> {
    return invoke("RevisePaymentAmount", req);
  },
  /** Refresh simulation: a fresh review of the drafts of an earlier review. */
  requotePayment(req: { id: string }): Promise<{ review: PaymentReview }> {
    return invoke("RequotePayment", req);
  },
  approvePayment(req: { id: string; riskHash: string; gasSpeed?: "low" | "mid" | "high"; privateNote?: string; acknowledgeContracts?: boolean; acknowledgeNames?: boolean; confirmSpokenAmounts?: string[] }): Promise<{ operation: WalletOperationInfo }> {
    return invoke("ApprovePayment", req);
  },
  approveDraft(req: { id: string }): Promise<{ operation: WalletOperationInfo }> {
    return invoke("ApproveDraft", req);
  },
  discardPayment(req: { id: string }): Promise<{ discarded: boolean }> {
    return invoke("DiscardPayment", req);
  },
  trackPayment(req: { id: string }): Promise<{ pending?: PendingPayment; receipt?: PaymentReceipt }> {
    return invoke("TrackPayment", req);
  },
  getExecutionConfig(): Promise<ExecutionConfig> {
    return invoke("GetExecutionConfig");
  },
  setExecutionConfig(req: ExecutionConfig): Promise<ExecutionConfig> {
    return invoke<ExecutionConfig, ExecutionConfig>("SetExecutionConfig", req);
  },
  listAllowances(): Promise<AllowanceList> {
    return invoke("ListAllowances");
  },
  revokeAllowance(req: { token: string; spender: string }): Promise<{ operation: WalletOperationInfo; actionId: string }> {
    return invoke("RevokeAllowance", req);
  },
  continueCallSequence(req: { id: string }): Promise<Record<string, never>> {
    return invoke("ContinueCallSequence", req);
  },
  cancelCallSequence(req: { id: string }): Promise<Record<string, never>> {
    return invoke("CancelCallSequence", req);
  },
  getAccountSafety(): Promise<AccountSafetyView> {
    return invoke("GetAccountSafety");
  },
  listGrants(): Promise<{ grants: GrantView[]; pending: { operationId: string; status: string }[]; supportedAssets: string[]; recordId?: string }> {
    return invoke("ListGrants");
  },
  requestGrant(req: { kind?: "x402"; asset: string; recipient: string; amount: string; periodSeconds?: number; expiresAt: number }): Promise<{ operation?: WalletOperationInfo }> {
    return invoke("RequestGrant", req);
  },
  /** queued: another wallet request holds the nonce, and the revoke opens after it (Go grant_revoke_queue.go). */
  revokeGrant(req: { grantId: string }): Promise<{ operation?: WalletOperationInfo; actionId?: string; queued?: boolean }> {
    return invoke("RevokeGrant", req);
  },
  trackGrant(req: { operationId: string }): Promise<{ status: string; grant?: GrantView }> {
    return invoke("TrackGrant", req);
  },
  /** "Use allowance" on a review card: Go finds the allowance again, checks the review and asks natively. */
  payDraftWithGrant(req: { id: string; reviewId: string; riskHash: string }): Promise<AllowancePaymentResult> {
    return invoke("PayDraftWithGrant", req);
  },
  /** "Retry sending" on an allowance payment that no node acknowledged: Go sends the same signed bytes again. */
  retryAllowancePayment(req: { id: string }): Promise<AllowancePaymentResult> {
    return invoke("RetryAllowancePayment", req);
  },
  listX402Payments(): Promise<{ payments: X402PaymentView[]; consents: X402ConsentView[] }> {
    return invoke("ListX402Payments");
  },
  removeX402Consent(id: string): Promise<void> {
    return invoke("RemoveX402Consent", { id });
  },
  getRailgunWallet(): Promise<RailgunWalletView> {
    return invoke("GetRailgunWallet");
  },
  createRailgunWallet(): Promise<RailgunWalletView> {
    return invoke("CreateRailgunWallet");
  },
  showRailgunRecoveryPhrase(): Promise<RailgunWalletView> {
    return invoke("ShowRailgunRecoveryPhrase");
  },
  setRailgunEnabled(req: { enabled: boolean }): Promise<RailgunWalletView> {
    return invoke("SetRailgunEnabled", req);
  },
  setRailgunSettings(req: RailgunSettingsView): Promise<RailgunSettingsView> {
    return invoke("SetRailgunSettings", req);
  },
  railgunHistory(): Promise<RailgunHistoryView> {
    return invoke("RailgunHistory");
  },
  railgunSync(): Promise<{ operation?: WalletOperationInfo; background?: boolean }> {
    return invoke("RailgunSync");
  },
  railgunShield(req: { asset: string; amount: string }): Promise<{ operation: WalletOperationInfo }> {
    return invoke("RailgunShield", req);
  },
  railgunTransfer(req: { asset: string; amount: string; recipient: string }): Promise<{ operation: WalletOperationInfo }> {
    return invoke("RailgunTransfer", req);
  },
  payDue(req: { feeCapEth: string }): Promise<{ payments: { grantId: string; txHash?: string; status: string; code?: string; simulationMode?: "anvil_fork" | "rpc_simulate_v1" }[]; skippedCount: number; skipReasons?: string[]; canceled?: boolean; incomplete?: boolean }> {
    return invoke("PayDue", req);
  },

  // Disclosure
  getActionRecord(req: { scope: string }): Promise<ActionRecord> {
    return invoke("GetActionRecord", req);
  },
  getTurnTrace(req: { turnId: string }): Promise<TurnTraceResponse> {
    return invoke("GetTurnTrace", req);
  },

  // Wallet & balance
  getWalletState(): Promise<WalletStateView> {
    return invoke<WalletStateView>("GetWalletState");
  },
  connectWallet(): Promise<ConnectWalletResponse> {
    return invoke<ConnectWalletResponse>("ConnectWallet");
  },
  switchWalletNetwork(req: SwitchWalletNetworkRequest): Promise<SwitchWalletNetworkResponse> {
    return invoke("SwitchWalletNetwork", req);
  },
  cancelWalletOperation(): Promise<CancelWalletOperationResponse> {
    return invoke<CancelWalletOperationResponse>("CancelWalletOperation");
  },
  getPrivacyDetector(): Promise<PrivacyDetectorView> {
    return invoke<PrivacyDetectorView>("GetPrivacyDetector");
  },
  pairPrivacyDetector(req: { port: number }): Promise<PrivacyDetectorView> {
    return invoke("PairPrivacyDetector", req);
  },
  setDetectorLocalChats(req: { localChats: boolean }): Promise<GetStatusResponse> {
    return invoke("SetDetectorLocalChats", req);
  },
  listContacts(): Promise<ListContactsResponse> {
    return invoke<ListContactsResponse>("ListContacts");
  },
  getMemory(): Promise<GetMemoryResponse> {
    return invoke<GetMemoryResponse>("GetMemory");
  },
  setPreferences(req: SetPreferencesRequest): Promise<GetMemoryResponse> {
    return invoke("SetPreferences", req);
  },
  forgetMemory(): Promise<GetMemoryResponse> {
    return invoke<GetMemoryResponse>("ForgetMemory");
  },
  addMemoryNote(text: string): Promise<GetMemoryResponse> {
    return invoke<GetMemoryResponse>("AddMemoryNote", { text });
  },
  deleteMemoryNote(id: number): Promise<GetMemoryResponse> {
    return invoke<GetMemoryResponse>("DeleteMemoryNote", { id });
  },
  addContact(req: { label: string; address: string; note?: string; favourite?: boolean }): Promise<ListContactsResponse> {
    return invoke("AddContact", req);
  },
  updateContact(req: { id: string; label: string; address: string; note?: string; favourite?: boolean }): Promise<ListContactsResponse> {
    return invoke("UpdateContact", req);
  },
  createPaymentRequest(req: { amount: string; asset: string }): Promise<{ url: string }> {
    return invoke("CreatePaymentRequest", req);
  },
  deleteContact(req: { id: string }): Promise<ListContactsResponse> {
    return invoke("DeleteContact", req);
  },
  forgetWallet(): Promise<ForgetWalletResponse> {
    return invoke<ForgetWalletResponse>("ForgetWallet");
  },
  setWatchAddress(req: SetWatchAddressRequest): Promise<SetWatchAddressResponse> {
    return invoke("SetWatchAddress", req);
  },
  readBalance(req: ReadBalanceRequest = {}): Promise<ReadBalanceResponse> {
    return invoke("ReadBalance", req);
  },

  // Trading
  requestLendingAction(action: "approve" | "supply" | "withdraw", asset: LendingAsset, amount: string): Promise<WalletOperationInfo> {
    return invoke("RequestLendingAction", { action, asset, amount });
  },
  getLendingPosition(): Promise<LendingPosition> {
    return invoke("GetLendingPosition");
  },
  getStakingPosition(): Promise<StakingPosition> {
    return invoke("GetStakingPosition");
  },
  requestStakingAction(action: StakingAction, amount: string): Promise<WalletOperationInfo> {
    return invoke("RequestStakingAction", { action, amount });
  },
  getFlashStatus(): Promise<FlashStatus> {
    return invoke("GetFlashStatus");
  },
  requestFlashSetup(): Promise<WalletOperationInfo> {
    return invoke("RequestFlashSetup");
  },
  findFlashArb(token: string, amount: string, source: string): Promise<FlashOpportunity> {
    return invoke("FindFlashArb", { token, amount, source });
  },
  requestFlashArb(token: string, amount: string, source: string): Promise<WalletOperationInfo> {
    return invoke("RequestFlashArb", { token, amount, source });
  },
  getBridgeTransfers(): Promise<{ transfers: BridgeTransferView[] }> {
    return invoke("GetBridgeTransfers");
  },
  requestBridgeDeposit(destination: string, amount: string): Promise<WalletOperationInfo> {
    return invoke("RequestBridgeDeposit", { destination, amount });
  },
  requestCCTPTransfer(destination: string, amount: string): Promise<WalletOperationInfo> {
    return invoke("RequestCCTPTransfer", { destination, amount });
  },
  getPoolState(fee: number): Promise<{ pool: string; price: string; weth: string; usdc: string; liquidity: string; tick: number; block: number }> {
    return invoke("GetPoolState", { fee });
  },
  getV3Quote(fee: number, assetIn: string, assetOut: string, amountIn: string): Promise<{ assetOut: string; amountOut: string; block: number }> {
    return invoke("GetQuote", { fee, assetIn, assetOut, amountIn });
  },
  listWatchAlerts(openOnly = true): Promise<{ alerts: WatchAlertView[] }> {
    return invoke("ListWatchAlerts", { openOnly });
  },
  ackWatchAlert(id: number): Promise<{ alerts: WatchAlertView[] }> {
    return invoke("AckWatchAlert", { id });
  },
  getWatchStatus(): Promise<WatchStatusView> {
    return invoke("GetWatchStatus");
  },
  listWatchActivity(limit = 50, withPrices = false): Promise<{ activity: WatchActivityRow[]; usdQuote?: ActivityUSDQuote }> {
    return invoke("ListWatchActivity", { limit, withPrices });
  },
  getChatHints(): Promise<ChatHints> {
    return invoke("GetChatHints");
  },
  getMorpho(): Promise<MorphoView> {
    return invoke("GetMorpho");
  },
  getMorphoHistory(): Promise<MorphoActionRow[]> {
    return invoke("GetMorphoHistory");
  },
  getMorphoLiquidations(): Promise<MorphoLiquidationCandidate[]> {
    return invoke("GetMorphoLiquidations");
  },
  requestMorphoAction(params: { action: string; target: string; amount: string; all: boolean }): Promise<WalletOperationInfo> {
    return invoke("RequestMorphoAction", params);
  },
  requestMorphoManage(params: { action: string; market?: string; toMarket?: string; vault?: string; amount?: string; asset?: string; name?: string; symbol?: string; timelockDays?: string; borrower?: string }): Promise<WalletOperationInfo> {
    return invoke("RequestMorphoManage", params);
  },
  listMyPositions(offset = 0): Promise<{ positions: Array<{ tokenId: string; fee: number; tickLower: number; tickUpper: number; weth: string; usdc: string; feesWeth: string; feesUsdc: string }>; hasMore: boolean; block: number }> {
    return invoke("ListMyPositions", { offset });
  },
  requestLPAction(params: { action: string; tokenId: string; fee: number; weth: string; usdc: string; lowerPrice: string; upperPrice: string; percent: string }): Promise<WalletOperationInfo> {
    return invoke("RequestLPAction", params);
  },
  getGMXPositions(): Promise<{ orders: Array<{ operation: string; market: string; kind: string; isLong: boolean; collateralWei: string; sizeUsd: string; status: string; hash: string }>; arbitrumBalance: string; positions: Array<{ market: string; side: string; sizeUsd: string; collateral: string; collateralAsset: string; entryPrice: string; markPrice: string; pnl: string; liquidationPrice: string; health?: string; distancePct?: string; leverage?: string }> | null; positionsUnavailable: boolean }> {
    return invoke("GetGMXPositions");
  },
  requestGMXOrder(req: { action: string; market: string; side: string; collateral: string; leverage: string; trigger?: string }): Promise<WalletOperationInfo> {
    return invoke("RequestGMXOrder", req as unknown as Record<string, unknown>);
  },
  requestGMXCancel(): Promise<WalletOperationInfo> {
    return invoke("RequestGMXCancel");
  },
  getPositions(): Promise<GetPositionsResponse> {
    return invoke("GetPositions");
  },
  listOrders(): Promise<{ orders: OrderView[] }> {
    return invoke("ListOrders");
  },
  createOrder(req: CreateOrderRequest): Promise<{ order: OrderView }> {
    return invoke("CreateOrder", req as unknown as Record<string, unknown>);
  },
  createBracket(req: CreateBracketRequest): Promise<{ stopLoss: OrderView; takeProfit: OrderView }> {
    return invoke("CreateBracket", req as unknown as Record<string, unknown>);
  },
  cancelOrder(id: string): Promise<{ order: OrderView }> {
    return invoke("CancelOrder", { id });
  },
  prepareOrderFill(id: string): Promise<{ review: FillReviewView }> {
    return invoke("PrepareOrderFill", { id });
  },
  approveOrderFill(id: string, riskHash: string): Promise<{ operation: WalletOperationInfo }> {
    return invoke("ApproveOrderFill", { id, riskHash });
  },
  // Approves the router once for an order's remaining budget (DA-104).
  approveOrderBudget(id: string): Promise<WalletOperationInfo> {
    return invoke("ApproveOrderBudget", { id });
  },

  // Links & OpenRouter OAuth PKCE
  openExternalLink(req: OpenExternalLinkRequest): Promise<OpenExternalLinkResponse> {
    return invoke("OpenExternalLink", req);
  },
  startOpenRouterOAuth(): Promise<{ started: boolean; state: string; expiresAtMs: number }> {
    return invoke("StartOpenRouterOAuth");
  },
  pollOpenRouterOAuth(req: { state: string }): Promise<CaptureSecretResponse> {
    return invoke("PollOpenRouterOAuth", req);
  },
  cancelOpenRouterOAuth(req: { state: string }): Promise<{ canceled: boolean }> {
    return invoke("CancelOpenRouterOAuth", req);
  },
  // Sign in with ChatGPT: the tokens stay in Go and the Keychain; only a draft ID returns.
  startChatGPTSignIn(req: { connectionId?: string } = {}): Promise<{ started: boolean; state: string; expiresAtMs: number; authorizeUrl: string }> {
    return invoke("StartChatGPTSignIn", req);
  },
  pollChatGPTSignIn(req: { state: string }): Promise<CaptureSecretResponse> {
    return invoke("PollChatGPTSignIn", req);
  },
  cancelChatGPTSignIn(req: { state: string }): Promise<{ canceled: boolean }> {
    return invoke("CancelChatGPTSignIn", req);
  },
  getChainHead(): Promise<GetChainHeadResponse> {
    return invoke("GetChainHead", {});
  },
  getUIPreferences(): Promise<UIPreferences> {
    return invoke("GetUIPreferences", {});
  },
  setUIPreferences(p: UIPreferences): Promise<UIPreferences> {
    return invoke("SetUIPreferences", p);
  },
};

export type DesktopAPI = typeof desktopAPI;
