package store

import (
	"errors"

	"accesslayer/internal/core"
)

// CurrentSettingsVersion is the highest settings.settings_version supported by this binary.
const CurrentSettingsVersion = 2

var (
	// ErrUnsupportedSettingsVersion is returned when the database contains a newer settings_version.
	ErrUnsupportedSettingsVersion = errors.New("store: database settings_version is newer than this application supports")
	// ErrNotFound is returned when a requested record does not exist.
	ErrNotFound        = errors.New("store: not found")
	ErrActiveExecution = errors.New("store: conversation has an active payment or contract call")
	// ErrSequenceGap is returned when a conversation's message sequence numbers are not contiguous 1..N.
	ErrSequenceGap = errors.New("store: message sequence gap detected")
	// ErrDuplicateRequest is returned when a duplicate user request_id is inserted in a conversation.
	ErrDuplicateRequest = errors.New("store: duplicate request id")
	// ErrDestinationChanged is returned when a turn would bind a conversation that is already
	// pinned to a different destination fingerprint.
	ErrDestinationChanged = errors.New("store: conversation destination changed")
	// ErrInvalidEgressPurpose is returned when an attempt specifies a purpose outside the Go allow-list.
	ErrInvalidEgressPurpose = errors.New("store: invalid egress purpose")
	// ErrInvalidTorSOCKSAddr is returned when tor_socks_addr is neither empty nor a literal loopback host:port.
	ErrInvalidTorSOCKSAddr = errors.New("store: tor_socks_addr must be empty or literal 127.0.0.1:<port> / [::1]:<port>")
	// ErrInvalidServiceMode is returned for a mode outside included, own and off, or for a
	// Tor address that does not match its mode.
	ErrInvalidServiceMode = errors.New("store: invalid service mode")
	// ErrInvalidMessageRole is returned when a message specifies a role outside the Go allow-list.
	ErrInvalidMessageRole = errors.New("store: invalid message role")
	// ErrInvalidVaultEntry is returned when a vault entry fails validation before persistence.
	ErrInvalidVaultEntry = errors.New("store: invalid vault entry")
	// ErrVaultSequenceRegression is returned when SaveVaultState attempts to decrease next_handle_seq.
	ErrVaultSequenceRegression = errors.New("store: vault next_handle_seq cannot decrease")
	// ErrVaultConflict is returned when an existing persisted vault entry would change immutable fields.
	ErrVaultConflict = errors.New("store: vault entry conflicts with persisted state")
)

// EgressPurpose classifies outbound application network attempts.
type EgressPurpose string

const (
	EgressPurposeModel     EgressPurpose = "model"
	EgressPurposeRPC       EgressPurpose = "rpc"
	EgressPurposeSim       EgressPurpose = "sim"
	EgressPurposeBroadcast EgressPurpose = "broadcast"
	EgressPurposeFetch     EgressPurpose = "fetch"
	EgressPurposeSearch    EgressPurpose = "search"
	EgressPurposeDetect    EgressPurpose = "detect"
	EgressPurposeBeacon    EgressPurpose = "beacon"
	// Railgun engine traffic from the wallet bridge page (DA-52).
	EgressPurposePOI      EgressPurpose = "poi"
	EgressPurposeArtifact EgressPurpose = "artifact"
	EgressPurposeIndexer  EgressPurpose = "indexer"
	// Wallet RPC relay traffic (DA-79).
	EgressPurposeWalletRelay          EgressPurpose = "wallet_relay"
	EgressPurposeWalletRelayBroadcast EgressPurpose = "wallet_relay_broadcast"
	// Circle Iris sandbox attestation reads for CCTP (DA-89).
	EgressPurposeAttest EgressPurpose = "attest"
	// Lighter testnet reads (DA-96).
	EgressPurposeLighter EgressPurpose = "lighter"
	// Contract verification and ABI reads (docs/design/contract-calls.md).
	EgressPurposeABI EgressPurpose = "abi"
	// The document reader helper on loopback (Proposal DA-140).
	EgressPurposeDocread EgressPurpose = "docread"
	// The mobile app's WalletConnect relay socket (DA-120).
	EgressPurposeWalletConnect EgressPurpose = "walletconnect"
	// LlamaParse document uploads on mobile (DA-121).
	EgressPurposeParse EgressPurpose = "parse"

	PurposeModel     = EgressPurposeModel
	PurposeRPC       = EgressPurposeRPC
	PurposeSim       = EgressPurposeSim
	PurposeBroadcast = EgressPurposeBroadcast
	PurposeFetch     = EgressPurposeFetch
	PurposeSearch    = EgressPurposeSearch
	PurposeDetect    = EgressPurposeDetect
	PurposeBeacon    = EgressPurposeBeacon
	PurposeAttest    = EgressPurposeAttest
)

// Valid reports whether p is one of the Go-enforced egress purposes.
func (p EgressPurpose) Valid() bool {
	switch p {
	case EgressPurposeModel,
		EgressPurposeRPC,
		EgressPurposeSim,
		EgressPurposeBroadcast,
		EgressPurposeFetch,
		EgressPurposeSearch,
		EgressPurposeDetect,
		EgressPurposeBeacon,
		EgressPurposePOI,
		EgressPurposeArtifact,
		EgressPurposeIndexer,
		EgressPurposeWalletRelay,
		EgressPurposeWalletRelayBroadcast,
		EgressPurposeAttest,
		EgressPurposeLighter,
		EgressPurposeABI,
		EgressPurposeDocread,
		EgressPurposeWalletConnect,
		EgressPurposeParse:
		return true
	default:
		return false
	}
}

// EgressOutcome classifies the lifecycle state of an egress attempt.
type EgressOutcome string

const (
	EgressOutcomeStarted  EgressOutcome = "started"
	EgressOutcomeOK       EgressOutcome = "ok"
	EgressOutcomeFailed   EgressOutcome = "failed"
	EgressOutcomeCanceled EgressOutcome = "canceled"
	EgressOutcomeTimeout  EgressOutcome = "timeout"
)

// EgressAttempt is a sanitized outbound attempt journal row (zero bodies, URLs, or secrets).
type EgressAttempt struct {
	AttemptID        string
	Purpose          EgressPurpose
	DestinationLabel string
	CorrelationID    core.CorrelationID
	StartedAtMs      int64
	CompletedAtMs    *int64
	Outcome          EgressOutcome
	// Scope, Party, RequestBytes and Summary are the disclosure fields of migration 0011
	// (disclosure.go). A row without a Summary has no RequestBytes either.
	Scope        string
	Party        EgressParty
	RequestBytes int64
	Summary      string
}

// EgressParty classes the destination of an egress row. It is written with the row and
// never derived later from the current settings.
type EgressParty string

const (
	EgressPartyLocal  EgressParty = "local"
	EgressPartyRemote EgressParty = "remote"
	// EgressPartyForwarding is a loopback model endpoint that forwards to a remote
	// provider. The table accepts it so the configuration change needs no migration.
	EgressPartyForwarding EgressParty = "forwarding"
)

// Valid reports whether p is a known party class.
func (p EgressParty) Valid() bool {
	switch p {
	case EgressPartyLocal, EgressPartyRemote, EgressPartyForwarding:
		return true
	default:
		return false
	}
}

// ServiceMode says who runs a service: the app (included), the user (own), or nobody (off).
type ServiceMode string

const (
	ModeIncluded ServiceMode = "included"
	ModeOwn      ServiceMode = "own"
	ModeOff      ServiceMode = "off"
)

// Valid reports whether m is one of the three service modes.
func (m ServiceMode) Valid() bool {
	switch m {
	case ModeIncluded, ModeOwn, ModeOff:
		return true
	default:
		return false
	}
}

// Settings holds the singleton application settings row. TorSOCKSAddr is the user's own
// Tor address and is set only while TorMode is ModeOwn.
type Settings struct {
	SettingsVersion       int
	DefaultModelID        string
	ActiveRPCID           string
	WalletBrowserBundleID string
	TorMode               ServiceMode
	TorSOCKSAddr          string
	UpdatedAtMs           int64
}

// AuthKind identifies how a model connection authenticates.
type AuthKind string

const (
	AuthNone   AuthKind = "none"
	AuthAPIKey AuthKind = "api_key"
)

// ModelConnection represents a persisted model destination profile.
// BaseURL is populated only when URLInKeychain is false and AuthKind is AuthNone.
// ForwardsRemote marks a loopback server that forwards messages to a remote provider.
// It is fixed when the connection is added.
type ModelConnection struct {
	ID             string
	Label          string
	Adapter        string
	Preset         string
	SafeOrigin     string
	BaseURL        string
	URLInKeychain  bool
	ModelID        string
	AuthKind       AuthKind
	SecretRef      string
	StreamEnabled  bool
	ForwardsRemote bool
	CreatedAtMs    int64
	UpdatedAtMs    int64
}

// RPCProfile represents a persisted Sepolia or Anvil RPC destination.
// The full RPC URL is always stored in Keychain under SecretRef.
type RPCProfile struct {
	ID          string
	Label       string
	ChainID     core.ChainID
	SafeOrigin  string
	SecretRef   string
	CreatedAtMs int64
	UpdatedAtMs int64
}

// Conversation stores a chat thread pinned to its first-send destination fingerprint.
type Conversation struct {
	ID                     string
	Name                   string
	OriginalConnectionID   string
	DestinationFingerprint string
	DestinationLabel       string
	NextHandleSeq          int
	ExplainOnly            bool
	PrivateRead            bool
	UntrustedIngested      bool
	CreatedAtMs            int64
	UpdatedAtMs            int64
}

// MessageRole classifies the sender role of a persisted chat message.
type MessageRole string

const (
	RoleUser      MessageRole = "user"
	RoleAssistant MessageRole = "assistant"
	RoleSystem    MessageRole = "system"
	RoleTool      MessageRole = "tool"
)

// Valid reports whether r is one of the Go-enforced message roles.
func (r MessageRole) Valid() bool {
	switch r {
	case RoleUser, RoleAssistant, RoleSystem, RoleTool:
		return true
	default:
		return false
	}
}

// MessageStatus tracks the lifecycle of a persisted chat message.
type MessageStatus string

const (
	StatusStreaming   MessageStatus = "streaming"
	StatusComplete    MessageStatus = "complete"
	StatusStopped     MessageStatus = "stopped"
	StatusInterrupted MessageStatus = "interrupted"
	StatusError       MessageStatus = "error"
)

// Message is one ordered message inside a conversation.
type Message struct {
	ID             int64
	ConversationID string
	Seq            int
	Role           MessageRole
	TurnID         string
	RequestID      string
	Text           string
	Status         MessageStatus
	WebTainted     bool
	CreatedAtMs    int64
	UpdatedAtMs    int64
}

// VaultTrustClass classifies the provenance boundary of a persisted vault handle.
type VaultTrustClass string

const (
	VaultTrustTrusted  VaultTrustClass = "trusted"
	VaultTrustExternal VaultTrustClass = "external"
	VaultTrustAlias    VaultTrustClass = "alias"
	VaultTrustDerived  VaultTrustClass = "derived"
)

// Valid reports whether t is a supported vault trust class.
func (t VaultTrustClass) Valid() bool {
	return t == VaultTrustTrusted || t == VaultTrustExternal || t == VaultTrustAlias || t == VaultTrustDerived
}

// VaultSourceOrigin records how a vault entry entered the session.
type VaultSourceOrigin string

const (
	VaultOriginUser         VaultSourceOrigin = "user"
	VaultOriginContactBook  VaultSourceOrigin = "contact_book"
	VaultOriginChainRead    VaultSourceOrigin = "chain_read"
	VaultOriginWeb          VaultSourceOrigin = "web"
	VaultOriginCalc         VaultSourceOrigin = "calc"
	VaultOriginGlobalMemory VaultSourceOrigin = "global_memory"
)

// Valid reports whether o is a supported vault source origin.
func (o VaultSourceOrigin) Valid() bool {
	switch o {
	case VaultOriginUser, VaultOriginContactBook, VaultOriginChainRead,
		VaultOriginWeb, VaultOriginCalc, VaultOriginGlobalMemory:
		return true
	default:
		return false
	}
}

// VaultEntryKind classifies the value kind of a persisted vault handle.
type VaultEntryKind string

const (
	VaultKindWallet  VaultEntryKind = "wallet"
	VaultKindAddress VaultEntryKind = "address"
	VaultKindContact VaultEntryKind = "contact"
	VaultKindENSName VaultEntryKind = "ens_name"
	VaultKindTx      VaultEntryKind = "tx"
	VaultKindURL     VaultEntryKind = "url"
	VaultKindAmount  VaultEntryKind = "amount"
	// VaultKindZkAddress is a Railgun 0zk address (DA-52).
	VaultKindZkAddress VaultEntryKind = "zk_address"

	VaultKindPerson    VaultEntryKind = "person"
	VaultKindEmail     VaultEntryKind = "email"
	VaultKindPhone     VaultEntryKind = "phone"
	VaultKindStreet    VaultEntryKind = "street_address"
	VaultKindAccountID VaultEntryKind = "account_id"
	VaultKindOrderID   VaultEntryKind = "order_id"
)

// Valid reports whether k is a supported vault entry kind.
func (k VaultEntryKind) Valid() bool {
	switch k {
	case VaultKindWallet, VaultKindAddress, VaultKindContact, VaultKindENSName, VaultKindTx, VaultKindURL, VaultKindAmount, VaultKindZkAddress,
		VaultKindPerson, VaultKindEmail, VaultKindPhone, VaultKindStreet, VaultKindAccountID, VaultKindOrderID:
		return true
	default:
		return false
	}
}

// RedactionOnly reports whether k is an alias kind persisted without its value.
func (k VaultEntryKind) RedactionOnly() bool {
	switch k {
	case VaultKindEmail, VaultKindPhone, VaultKindStreet, VaultKindAccountID, VaultKindOrderID:
		return true
	default:
		return false
	}
}

// VaultEntry is one persisted handle-to-canonical-value mapping row for a conversation.
type VaultEntry struct {
	ConversationID string
	SeqNum         int
	Handle         string
	TrustClass     VaultTrustClass
	Kind           VaultEntryKind
	CanonicalValue string
	DisplayLabel   string
	EntityID       string
	SourceOrigin   VaultSourceOrigin
	AmountMeta     string
	TurnSeq        int
	ContactID      string
	CreatedAtMs    int64
}

// WalletSource identifies how wallet_state was observed.
type WalletSource string

const (
	WalletSourceBridge    WalletSource = "bridge"
	WalletSourceWatchOnly WalletSource = "watch_only"
)

// WalletState stores the unverified latest wallet observation.
type WalletState struct {
	Source          WalletSource
	Address         core.Address
	ReportedChainID *uint64
	UpdatedAtMs     int64
}
