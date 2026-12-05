package app

import "accesslayer/internal/model/openai"

// KeychainStatus describes the current OS Keychain availability state.
type KeychainStatus string

const (
	KeychainOK          KeychainStatus = "ok"
	KeychainLocked      KeychainStatus = "locked"
	KeychainDenied      KeychainStatus = "denied"
	KeychainUnavailable KeychainStatus = "unavailable"
)

// ModelConnectionView is the safe WebView representation of a saved model connection.
// Never carries raw API keys or secret-bearing URLs.
type ModelConnectionView struct {
	ID            string `json:"id"`
	Label         string `json:"label"`
	Adapter       string `json:"adapter"`
	Preset        string `json:"preset"`
	SafeOrigin    string `json:"safeOrigin"`
	ModelID       string `json:"modelId"`
	AuthKind      string `json:"authKind"`
	HasCredential bool   `json:"hasCredential"`
	URLInKeychain bool   `json:"urlInKeychain"`
	StreamEnabled bool   `json:"streamEnabled"`
	// ForwardsRemote marks a local endpoint that forwards to a remote provider.
	ForwardsRemote bool  `json:"forwardsRemote"`
	IsHosted       bool  `json:"isHosted"`
	IsDefault      bool  `json:"isDefault"`
	CreatedAtMs    int64 `json:"createdAtMs"`
	UpdatedAtMs    int64 `json:"updatedAtMs"`
}

// RPCProfileView is the safe WebView representation of a saved Ethereum RPC profile.
// Full RPC URLs remain strictly in Keychain.
type RPCProfileView struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	ChainID     uint64 `json:"chainId"`
	ChainName   string `json:"chainName"`
	SafeOrigin  string `json:"safeOrigin"`
	IsActive    bool   `json:"isActive"`
	CreatedAtMs int64  `json:"createdAtMs"`
	UpdatedAtMs int64  `json:"updatedAtMs"`
}

// SettingsView is returned by GetSettings.
type SettingsView struct {
	SettingsVersion       int                   `json:"settingsVersion"`
	DefaultModelID        string                `json:"defaultModelId"`
	ActiveRPCID           string                `json:"activeRpcId"`
	WalletBrowserBundleID string                `json:"walletBrowserBundleId"`
	KeychainStatus        KeychainStatus        `json:"keychainStatus"`
	KeychainMessage       string                `json:"keychainMessage,omitempty"`
	Models                []ModelConnectionView `json:"models"`
	RPCs                  []RPCProfileView      `json:"rpcs"`
	Presets               []openai.Preset       `json:"presets"`
	// InputGuardInstalled is false until the Phase 3B privacy guard is wired. The UI must then
	// show that chat text is not screened for secrets and ask for synthetic text only.
	InputGuardInstalled bool `json:"inputGuardInstalled"`
	// ChainReaderInstalled is false until the Phase 3A chain reader is wired (RPC tests, balances).
	ChainReaderInstalled bool `json:"chainReaderInstalled"`
}

type GetSettingsRequest struct{}

type ListBrowsersRequest struct{}

type ListBrowsersResponse struct {
	Browsers []BrowserInfo `json:"browsers"`
}

type SetWalletBrowserRequest struct {
	BundleID string `json:"bundleId"`
}

type SetWalletBrowserResponse struct {
	WalletBrowserBundleID string `json:"walletBrowserBundleId"`
}

type CaptureSecretRequest struct {
	Kind string `json:"kind"` // "model_api_key" | "model_base_url" | "rpc_url" | "fork_source_url"
}

type CaptureSecretResponse struct {
	Confirmed     bool   `json:"confirmed"`
	SecretDraftID string `json:"secretDraftId,omitempty"`
	Kind          string `json:"kind"`
	HasSecret     bool   `json:"hasSecret"`
	SafeOrigin    string `json:"safeOrigin,omitempty"`
	ExpiresAtMs   int64  `json:"expiresAtMs,omitempty"`
}

type ModelDraftRequest struct {
	DraftID             string `json:"draftId,omitempty"`
	Revision            string `json:"revision,omitempty"`
	ConnectionID        string `json:"connectionId,omitempty"`
	Label               string `json:"label,omitempty"`
	Preset              string `json:"preset,omitempty"`
	BaseURL             string `json:"baseUrl,omitempty"`
	URLSecretDraftID    string `json:"urlSecretDraftId,omitempty"`
	ModelID             string `json:"modelId,omitempty"`
	AuthKind            string `json:"authKind,omitempty"` // "none" | "api_key"
	APIKeySecretDraftID string `json:"apiKeySecretDraftId,omitempty"`
	StreamEnabled       *bool  `json:"streamEnabled,omitempty"`
	SetDefault          bool   `json:"setDefault,omitempty"`
	// ForwardsRemote marks a loopback endpoint that forwards to a remote provider. It is
	// ignored for a remote endpoint and fixed once the connection is added.
	ForwardsRemote bool `json:"forwardsRemote,omitempty"`
}

type ProbeModelDraftResponse struct {
	DraftID          string   `json:"draftId"`
	Revision         string   `json:"revision"`
	SafeOrigin       string   `json:"safeOrigin"`
	IsHosted         bool     `json:"isHosted"`
	OK               bool     `json:"ok"`
	AuthVerified     bool     `json:"authVerified"`
	SafeStatus       string   `json:"safeStatus"`
	DiscoveredModels []string `json:"discoveredModels"`
	// DiscoveredModelsTruncated is true when the server offers more models than are listed.
	DiscoveredModelsTruncated bool  `json:"discoveredModelsTruncated"`
	ExpiresAtMs               int64 `json:"expiresAtMs"`
}

type TestModelDraftResponse struct {
	DraftID     string `json:"draftId"`
	Revision    string `json:"revision"`
	SafeOrigin  string `json:"safeOrigin"`
	ModelID     string `json:"modelId"`
	IsHosted    bool   `json:"isHosted"`
	OK          bool   `json:"ok"`
	SafeStatus  string `json:"safeStatus"`
	ExpiresAtMs int64  `json:"expiresAtMs"`
}

type ActivateModelResponse struct {
	Activated  bool                 `json:"activated"`
	Connection *ModelConnectionView `json:"connection,omitempty"`
}

type SetDefaultModelRequest struct {
	ConnectionID string `json:"connectionId"`
}

type SetDefaultModelResponse struct {
	Updated        bool   `json:"updated"`
	DefaultModelID string `json:"defaultModelId"`
}

type UpdateModelOptionsRequest struct {
	ConnectionID  string `json:"connectionId"`
	Label         string `json:"label"`
	StreamEnabled bool   `json:"streamEnabled"`
}

type UpdateModelOptionsResponse struct {
	Connection ModelConnectionView `json:"connection"`
}

type RemoveModelRequest struct {
	ConnectionID string `json:"connectionId"`
}

type RemoveModelResponse struct {
	Removed bool `json:"removed"`
}

type RPCDraftRequest struct {
	DraftID             string `json:"draftId,omitempty"`
	Revision            string `json:"revision,omitempty"`
	ProfileID           string `json:"profileId,omitempty"`
	Label               string `json:"label,omitempty"`
	ChainID             uint64 `json:"chainId"`
	RPCURLSecretDraftID string `json:"rpcUrlSecretDraftId"`
	SetActive           bool   `json:"setActive,omitempty"`
}

type TestRPCDraftResponse struct {
	DraftID     string         `json:"draftId"`
	Revision    string         `json:"revision"`
	SafeOrigin  string         `json:"safeOrigin"`
	ChainID     uint64         `json:"chainId"`
	ChainName   string         `json:"chainName"`
	OK          bool           `json:"ok"`
	Probe       RPCProbeResult `json:"probe"`
	ExpiresAtMs int64          `json:"expiresAtMs"`
}

type ActivateRPCResponse struct {
	Activated bool            `json:"activated"`
	Profile   *RPCProfileView `json:"profile,omitempty"`
}

type SetActiveRPCRequest struct {
	ProfileID string `json:"profileId"`
}

type SetActiveRPCResponse struct {
	Updated     bool   `json:"updated"`
	ActiveRPCID string `json:"activeRpcId"`
}

type RemoveRPCRequest struct {
	ProfileID string `json:"profileId"`
}

type RemoveRPCResponse struct {
	Removed bool `json:"removed"`
}

type RetryKeychainUnlockRequest struct{}

type RetryKeychainUnlockResponse struct {
	KeychainStatus  KeychainStatus `json:"keychainStatus"`
	KeychainMessage string         `json:"keychainMessage,omitempty"`
}

// --- Conversations & Chat DTOs ---

type ConversationView struct {
	// Started is true once the first message is sent; the destination is pinned at that moment
	// (DA-11) together with the first message, so an unstarted conversation has no messages.
	Started              bool   `json:"started"`
	ID                   string `json:"id"`
	Name                 string `json:"name"`
	OriginalConnectionID string `json:"originalConnectionId,omitempty"`
	DestinationLabel     string `json:"destinationLabel"`
	SafeOrigin           string `json:"safeOrigin,omitempty"`
	ModelID              string `json:"modelId,omitempty"`
	IsHosted             bool   `json:"isHosted"`
	ReadOnly             bool   `json:"readOnly"`
	ReadOnlyReason       string `json:"readOnlyReason,omitempty"`
	ActiveTurn           bool   `json:"activeTurn"`
	ExplainOnly          bool   `json:"explainOnly"`
	CreatedAtMs          int64  `json:"createdAtMs"`
	UpdatedAtMs          int64  `json:"updatedAtMs"`
	// FollowingUp says the active turn is a follow-up turn, which a sent message stops.
	FollowingUp bool `json:"followingUp,omitempty"`
}

type MessageView struct {
	ID             int64  `json:"id"`
	ConversationID string `json:"conversationId"`
	Seq            int    `json:"seq"`
	Role           string `json:"role"`
	TurnID         string `json:"turnId"`
	Text           string `json:"text"`
	Status         string `json:"status"`
	CreatedAtMs    int64  `json:"createdAtMs"`
	UpdatedAtMs    int64  `json:"updatedAtMs"`
	// ExternalAddresses are the addresses that this assistant message shows as not verified.
	// Each can be paid with one click (PayExternalAddress), which promotes it after the
	// lookalike check (DA-16).
	ExternalAddresses []ExternalAddressView `json:"externalAddresses,omitempty"`
	// PaymentOffers are immutable Go-verified handoff cards created by offer_external_payment
	// for external-sourced recipients and/or amounts (documents, notes, activity, user URLs).
	PaymentOffers []PaymentOfferView `json:"paymentOffers,omitempty"`
	// PrivateWallet marks an assistant message whose turn used the Railgun private wallet.
	PrivateWallet bool `json:"privateWallet,omitempty"`
}

// ExternalAddressView is one not-verified address that a message shows.
type ExternalAddressView struct {
	Handle  string `json:"handle"`
	Address string `json:"address"`
}

// PaymentOfferView is one Go-verified external payment offer rendered under an assistant reply.
type PaymentOfferView struct {
	ID                string   `json:"id"`
	ConversationID    string   `json:"conversationId"`
	TurnID            string   `json:"turnId"`
	MessageID         string   `json:"messageId,omitempty"`
	ChainID           uint64   `json:"chainId"`
	ChainName         string   `json:"chainName"`
	RecipientAddress  string   `json:"recipientAddress"`
	RecipientHandle   string   `json:"recipientHandle"`
	RecipientLabel    string   `json:"recipientLabel,omitempty"`
	RecipientSource   string   `json:"recipientSource"`
	RecipientExternal bool     `json:"recipientExternal"`
	Amount            string   `json:"amount"`
	AmountSource      string   `json:"amountSource"`
	Asset             string   `json:"asset"`
	Unit              string   `json:"unit,omitempty"`
	Expr              string   `json:"expr,omitempty"`
	SourceNote        string   `json:"sourceNote,omitempty"`
	Warnings          []string `json:"warnings,omitempty"`
	Status            string   `json:"status"`
	DraftID           string   `json:"draftId,omitempty"`
	CreatedAtMs       int64    `json:"createdAtMs"`
}

type ConfirmPaymentOfferRequest struct {
	ConversationID string `json:"conversationId"`
	OfferID        string `json:"offerId"`
}

type ConfirmPaymentOfferResponse struct {
	Offer   PaymentOfferView `json:"offer"`
	DraftID string           `json:"draftId,omitempty"`
}

type DismissPaymentOfferRequest struct {
	ConversationID string `json:"conversationId"`
	OfferID        string `json:"offerId"`
}

type DismissPaymentOfferResponse struct {
	Offer PaymentOfferView `json:"offer"`
}

type PaymentOfferUpdatedNotice struct {
	Offer PaymentOfferView `json:"offer"`
}

// PayExternalAddressRequest pays a not-verified address of a message with one click.
type PayExternalAddressRequest struct {
	ConversationID string `json:"conversationId"`
	Handle         string `json:"handle"`
}

type ListConversationsRequest struct{}

type ListConversationsResponse struct {
	Conversations []ConversationView `json:"conversations"`
}

type CreateConversationRequest struct {
	Name string `json:"name,omitempty"`
}

type CreateConversationResponse struct {
	Conversation ConversationView `json:"conversation"`
}

type GetConversationRequest struct {
	ConversationID string `json:"conversationId"`
}

type GetConversationResponse struct {
	Conversation ConversationView `json:"conversation"`
	Messages     []MessageView    `json:"messages"`
	// Questions are the conversation's ask_user questions, the oldest first, read from
	// SQLite so an open question survives a restart.
	Questions []QuestionView `json:"questions"`
	// Events are the conversation's app events in the order Go recorded them, read from
	// SQLite so their status lines survive a restart.
	Events []EventView `json:"events"`
}

// EventView is one app event as its status line shows it. Text is local display text with
// real values; the model reads its own text of the event, never this one.
type EventView struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	Text string `json:"text"`
	// AfterTurnSeq is the turn_seq of the turn before the event: its line follows that turn.
	AfterTurnSeq int    `json:"afterTurnSeq"`
	ReviewID     string `json:"reviewId,omitempty"`
	TxHash       string `json:"txHash,omitempty"`
	// FollowUp is the state of the event's follow-up turn: none, pending, running, done or
	// skipped. FollowUpTurnID is that turn.
	FollowUp       string `json:"followUp"`
	FollowUpTurnID string `json:"followUpTurnId,omitempty"`
	// FollowUpAllowed says the event may get a follow-up turn on request. TriggerEventFollowUp
	// also needs no running turn, no open question and a conversation that is not read-only.
	FollowUpAllowed bool  `json:"followUpAllowed"`
	CreatedAtMs     int64 `json:"createdAtMs"`
}

// TriggerEventFollowUpRequest asks for the follow-up turn of one settlement event: Diagnose
// for a reverted transaction, Follow up for a confirmed one.
type TriggerEventFollowUpRequest struct {
	ConversationID string `json:"conversationId"`
	EventID        string `json:"eventId"`
}

// TriggerEventFollowUpResponse is the follow-up turn that started. Its user message has no
// text: the turn carries the events.
type TriggerEventFollowUpResponse struct {
	ConversationID   string      `json:"conversationId"`
	TurnID           string      `json:"turnId"`
	UserMessage      MessageView `json:"userMessage"`
	AssistantMessage MessageView `json:"assistantMessage"`
}

// QuestionView is one question that the model asked, as its card shows it. Options are the
// labels Go stored; the page answers with an option's index and never with a value.
type QuestionView struct {
	ID string `json:"id"`
	// TurnID is the turn that asked; the card follows that turn's reply.
	TurnID string `json:"turnId"`
	// Kind is choice, confirm or value. A value question is answered by typing.
	Kind      string `json:"kind"`
	ValueType string `json:"valueType,omitempty"`
	Text      string `json:"text"`
	// Options are the choices of a choice or confirm question.
	Options []QuestionOptionView `json:"options"`
	// Status is open while the question waits for the user, then answered, declined or
	// superseded. closed marks a question whose turn ended before it could wait.
	Status string `json:"status"`
	// Chosen is the option the user clicked, for an answered question.
	Chosen *int `json:"chosen,omitempty"`
	// Typed says the user answered by typing a message.
	Typed bool `json:"typed,omitempty"`
}

// QuestionOptionView is one option of a question. FromVault says Go built Label from the vault
// for a handle choice, never from the model's text. Otherwise Label is the model's own screened
// text, or Yes or No of a confirm question, and names no value. External marks a value from
// outside the user, such as a web page or a chain read.
type QuestionOptionView struct {
	Label     string `json:"label"`
	External  bool   `json:"external"`
	FromVault bool   `json:"fromVault"`
}

// AnswerQuestionRequest answers the open question of a conversation with a click: either the
// index of an option, or cancel for Cancel question.
type AnswerQuestionRequest struct {
	ConversationID string `json:"conversationId"`
	QuestionID     string `json:"questionId"`
	ChoiceIndex    *int   `json:"choiceIndex,omitempty"`
	Cancel         bool   `json:"cancel,omitempty"`
}

// AnswerQuestionResponse is the answer turn that the click started. Its user message has no
// text: the answer is the option Go stored with the question.
type AnswerQuestionResponse struct {
	ConversationID   string      `json:"conversationId"`
	TurnID           string      `json:"turnId"`
	UserMessage      MessageView `json:"userMessage"`
	AssistantMessage MessageView `json:"assistantMessage"`
}

type RenameConversationRequest struct {
	ConversationID string `json:"conversationId"`
	Name           string `json:"name"`
}

type RenameConversationResponse struct {
	Conversation ConversationView `json:"conversation"`
}

// SetExplainOnlyRequest turns a conversation's Explain only switch on or off.
type SetExplainOnlyRequest struct {
	ConversationID string `json:"conversationId"`
	On             bool   `json:"on"`
}

type SetExplainOnlyResponse struct {
	Conversation ConversationView `json:"conversation"`
}

type DeleteConversationRequest struct {
	ConversationID string `json:"conversationId"`
}

type DeleteConversationResponse struct {
	Deleted bool `json:"deleted"`
}

type SendChatRequest struct {
	ConversationID string `json:"conversationId"`
	Text           string `json:"text"`
	RequestID      string `json:"requestId,omitempty"`
	// Choices answer earlier contact choices for this same text: at most 8, each mention at
	// most 128 bytes.
	Choices []LabelChoice `json:"choices,omitempty"`
	// DocumentIDs are attached documents that this message sends (AttachDocument).
	DocumentIDs []string `json:"documentIds,omitempty"`
	// ReasoningEffort selects fast, balanced (default), or thorough reasoning depth and budgets.
	ReasoningEffort string `json:"reasoningEffort,omitempty"`
	// Pasted are the strings the user pasted into the composer for this message, each held by
	// Text; Go reads the first 64. Go masks what only pasted text gives as outside data (paste
	// provenance, Proposal); an entry that Text does not hold is ignored.
	Pasted []string `json:"pasted,omitempty"`
}

type AttachDocumentRequest struct {
	ConversationID string `json:"conversationId"`
}

type AttachDocumentResponse struct {
	// Canceled reports that the user closed the file dialog.
	Canceled bool          `json:"canceled"`
	Document *DocumentView `json:"document,omitempty"`
}

type ListDocumentsRequest struct {
	ConversationID string `json:"conversationId"`
}

type ListDocumentsResponse struct {
	Documents []DocumentView `json:"documents"`
}

type GetDocumentRequest struct {
	ID string `json:"id"`
}

// DocumentView describes one attached document. Name stays on this device.
type DocumentView struct {
	ID             string `json:"id"`
	ConversationID string `json:"conversationId"`
	TurnID         string `json:"turnId,omitempty"`
	Name           string `json:"name"`
	Kind           string `json:"kind"`
	Pages          int    `json:"pages"`
	SizeBytes      int    `json:"sizeBytes"`
	SHA256Prefix   string `json:"sha256Prefix"`
	ReadMs         int64  `json:"readMs"`
	CreatedAtMs    int64  `json:"createdAtMs"`
	// Conflicts counts the numbers that the text layer and OCR read differently.
	Conflicts int `json:"conflicts"`
	// FieldProblems counts invoice fields that are invalid or that the readings disagree on.
	FieldProblems int `json:"fieldProblems"`
	// Rereads counts the extra OCR readings taken to settle values.
	Rereads int    `json:"rereads"`
	Engine  string `json:"engine"`
	// NeedsClearerCopy reports values that every reading left unsettled: the user should
	// upload a clearer version. Unread lists them, one line each.
	NeedsClearerCopy bool     `json:"needsClearerCopy"`
	Unread           []string `json:"unread"`
	// State is "attached" until the message is sent, then "reading", then "read" or
	// "failed" with ReadError saying why.
	State     string `json:"state"`
	ReadError string `json:"readError,omitempty"`
}

// DocumentReadNotice reports a document that a sent message finished reading.
type DocumentReadNotice struct {
	Document DocumentView `json:"document"`
}

type DocumentDetail struct {
	Document DocumentView       `json:"document"`
	Pages    []DocumentPageView `json:"pages"`
}

type DocumentPageView struct {
	Number    int                    `json:"number"`
	TextLayer []DocumentLineView     `json:"textLayer"`
	OCR       []DocumentLineView     `json:"ocr"`
	Conflicts []DocumentConflictView `json:"conflicts"`
	Fields    []DocumentFieldView    `json:"fields"`
}

// DocumentFieldView is one value of a page with a fixed format, such as an address, found
// by its shape and settled across every reading (internal/docfields). Value is set only
// when Status is "resolved".
type DocumentFieldView struct {
	Kind     string                 `json:"kind"`
	Token    string                 `json:"token,omitempty"`
	Value    string                 `json:"value,omitempty"`
	Status   string                 `json:"status"`
	Evidence string                 `json:"evidence"`
	Note     string                 `json:"note,omitempty"`
	Readings []DocumentFieldReading `json:"readings"`
}

// DocumentFieldReading is what one reading gave for a field.
type DocumentFieldReading struct {
	Source  string `json:"source"`
	Raw     string `json:"raw"`
	Value   string `json:"value,omitempty"`
	Problem string `json:"problem,omitempty"`
}

type DocumentLineView struct {
	Text       string  `json:"text"`
	X          float64 `json:"x"`
	Y          float64 `json:"y"`
	Width      float64 `json:"width"`
	Height     float64 `json:"height"`
	Confidence float64 `json:"confidence"`
}

// DocumentConflictView is a number in the text layer that OCR reads differently at the
// same place.
type DocumentConflictView struct {
	Page      int     `json:"page"`
	TextLayer string  `json:"textLayer"`
	OCR       string  `json:"ocr"`
	Y         float64 `json:"y"`
}

type SendChatResponse struct {
	ConversationID   string      `json:"conversationId"`
	TurnID           string      `json:"turnId"`
	UserMessage      MessageView `json:"userMessage"`
	AssistantMessage MessageView `json:"assistantMessage"`
	Deduplicated     bool        `json:"deduplicated"`
	// ContactChoice asks which saved contact a name means. When it is set, no turn started,
	// no message was written and no model was called, so TurnID is empty.
	ContactChoice *ContactChoiceView `json:"contactChoice,omitempty"`
}

// LabelChoice is the user's answer to a contact choice: the mention as shown, and the chosen
// contact's ID, where "" means "Someone else".
type LabelChoice struct {
	Mention   string `json:"mention"`
	ContactID string `json:"contactId"`
}

// ContactOptionView is one saved contact that a mention may mean.
type ContactOptionView struct {
	ContactID string `json:"contactId"`
	Label     string `json:"label"`
	// Address is the EIP-55 checksummed address.
	Address string `json:"address"`
}

// ContactChoiceView asks which saved contact one mention means. The app adds a "Someone
// else" answer.
type ContactChoiceView struct {
	Mention string              `json:"mention"`
	Options []ContactOptionView `json:"options"`
}

type StopChatRequest struct {
	ConversationID string `json:"conversationId"`
}

type StopChatResponse struct {
	Stopped bool `json:"stopped"`
}

// Chat notices emitted via Notifier.
type ChatDeltaNotice struct {
	ConversationID string `json:"conversationId"`
	TurnID         string `json:"turnId"`
	MessageID      int64  `json:"messageId"`
	Delta          string `json:"delta"`
}

type ChatDoneNotice struct {
	ConversationID string `json:"conversationId"`
	TurnID         string `json:"turnId"`
	MessageID      int64  `json:"messageId"`
	Status         string `json:"status"`
	ErrorCode      string `json:"errorCode,omitempty"`
	ErrorMessage   string `json:"errorMessage,omitempty"`
	// HistoryWriteFailed means the turn's final write failed: the reply was shown but
	// what is saved may be missing or older.
	HistoryWriteFailed bool `json:"historyWriteFailed,omitempty"`
	// WriteFailures counts other history writes of the turn that failed: step records and
	// periodic saves of streamed text. The final reply was still saved unless
	// HistoryWriteFailed is set.
	WriteFailures int `json:"writeFailures,omitempty"`
	// Text is the final reply after the reply screen. It replaces the streamed text.
	Text string `json:"text"`
	// State is the turn's end state, such as answered, stopped or failed.
	State string `json:"state"`
}

// ChatStepNotice reports what a running turn is doing, such as waiting for a busy local model.
type ChatStepNotice struct {
	ConversationID string `json:"conversationId"`
	TurnID         string `json:"turnId"`
	Kind           string `json:"kind"`
	Label          string `json:"label"`
}

// ChatEventNotice (chat.event) says Go recorded an app event in a conversation, so an open
// chat reads its status lines again.
type ChatEventNotice struct {
	ConversationID string `json:"conversationId"`
	EventID        string `json:"eventId"`
	Kind           string `json:"kind"`
}

// ChatFollowUpNotice (chat.follow_up) says a follow-up turn started in a conversation without
// a request from this page, so an open chat loads it.
type ChatFollowUpNotice struct {
	ConversationID string `json:"conversationId"`
	TurnID         string `json:"turnId"`
}

// ChatFollowUpSkippedNotice (chat.follow_up_skipped) says the pending follow-ups of a
// conversation were skipped when they fired, so an open chat reads its status lines again and
// offers each follow-up as a click.
type ChatFollowUpSkippedNotice struct {
	ConversationID string `json:"conversationId"`
}

// ChatCompactingNotice (chat.compacting) says a message to the conversation waits for the
// compaction of its earlier turns (Active), or stopped waiting.
type ChatCompactingNotice struct {
	ConversationID string `json:"conversationId"`
	Active         bool   `json:"active"`
}

// --- Wallet & Balance DTOs ---

type WalletStateView struct {
	Connected             bool                 `json:"connected"`
	Source                string               `json:"source,omitempty"` // "bridge" | "watch_only"
	Address               string               `json:"address,omitempty"`
	ReportedChainID       *uint64              `json:"reportedChainId,omitempty"`
	ReportedChainName     string               `json:"reportedChainName,omitempty"`
	UpdatedAtMs           int64                `json:"updatedAtMs,omitempty"`
	UnverifiedNotice      string               `json:"unverifiedNotice"`
	BridgeAvailable       bool                 `json:"bridgeAvailable"`
	BridgeUnavailableNote string               `json:"bridgeUnavailableNote,omitempty"`
	ActiveOperation       *WalletOperationInfo `json:"activeOperation,omitempty"`
}

type GetWalletStateRequest struct{}

type ConnectWalletRequest struct{}

type ConnectWalletResponse struct {
	Operation WalletOperationInfo `json:"operation"`
}

type SwitchWalletNetworkRequest struct {
	ChainID uint64 `json:"chainId"`
}

type SwitchWalletNetworkResponse struct {
	Operation WalletOperationInfo `json:"operation"`
}

type CancelWalletOperationRequest struct{}

type CancelWalletOperationResponse struct {
	Canceled bool `json:"canceled"`
}

type ForgetWalletRequest struct{}

type ForgetWalletResponse struct {
	Forgotten         bool   `json:"forgotten"`
	ExtensionGuidance string `json:"extensionGuidance"`
}

type SetWatchAddressRequest struct {
	Address string `json:"address"`
}

type SetWatchAddressResponse struct {
	Wallet WalletStateView `json:"wallet"`
}

type ReadBalanceRequest struct {
	Address string `json:"address,omitempty"` // defaults to current wallet_state address
}

type ReadBalanceResponse struct {
	Balance BalanceResult `json:"balance"`
}

// GetChainHeadRequest asks for the latest verified header of the active RPC.
type GetChainHeadRequest struct{}

// GetChainHeadResponse is the block and base fee the block and gas chips show.
type GetChainHeadResponse struct {
	ChainID       uint64 `json:"chainId"`
	BlockNumber   uint64 `json:"blockNumber"`
	BlockTimeUnix uint64 `json:"blockTimeUnix"`
	BaseFeeWei    string `json:"baseFeeWei"`
}

// --- UI preferences DTOs ---

// GetUIPreferencesRequest asks for the saved theme and last view.
type GetUIPreferencesRequest struct{}

// UIPreferences are the theme and last view the UI restores on launch.
type UIPreferences struct {
	Theme    string `json:"theme"`
	LastView string `json:"lastView"`
}

// --- Links DTOs ---

type OpenExternalLinkRequest struct {
	URL string `json:"url"`
}

type OpenExternalLinkResponse struct {
	Opened       bool   `json:"opened"`
	CanonicalURL string `json:"canonicalUrl,omitempty"`
}
