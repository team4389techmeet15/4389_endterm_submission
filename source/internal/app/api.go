package app

import (
	"accesslayer/internal/chain/abi"
	"accesslayer/internal/web"
	"context"
	"crypto/rand"
	"encoding/hex"
	"io/fs"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/relay"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/docread"
	"accesslayer/internal/egress"
	"accesslayer/internal/execution"
	"accesslayer/internal/grants"
	"accesslayer/internal/model/openai"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
	"accesslayer/internal/store/executionstore"
	"accesslayer/internal/turn"
	"accesslayer/internal/urlgate"
	"accesslayer/internal/walletbridge"
)

type actionWalletBridge interface {
	execution.WalletBridge
	execution.CallBridge
	StartRequestGrant(context.Context, string, walletbridge.RequestGrantRequest) (walletbridge.Operation, error)
}

// Dependencies wires OS-independent port implementations and storage into API.
type Dependencies struct {
	Host         Host
	Prompter     Prompter
	Browser      BrowserLauncher
	Notifier     Notifier
	Store        *store.Store
	Secrets      secrets.SecretStore
	ModelAdapter openai.Adapter
	ChainReader  ChainReader
	InputGuard   InputGuard
	WalletBridge WalletBridge
	ActionBridge actionWalletBridge
	SimRelay     *relay.Server
	Clock        func() time.Time
	// Lifetime is cancelled when the app terminates. Chat turns and other work that
	// outlives one IPC call derive from it. Nil means context.Background().
	Lifetime context.Context
	// StorageUnavailable is a user-facing reason shown when Store is nil because it failed to open.
	StorageUnavailable string
	// Detector replaces the paired local privacy detector, for tests. When set, detection
	// is required for every model.
	Detector thread.Detector
	// HelperHost opens and connects to the bundled helper host. Nil means this build
	// runs no bundled service.
	HelperHost HelperHostPort
	// Licenses is the app's Resources folder, which holds licenses/index.json and
	// the notice files it names. Nil means this build has no license notices.
	Licenses fs.FS
	// Voice is the native speech-to-text port (DA-58). Nil means this
	// build has no voice input.
	Voice VoiceInput
	// DocumentPicker opens the OS file dialog for AttachDocument. Nil disables attachments.
	DocumentPicker DocumentPicker
	ReceiptSaver   ReceiptSaver
	// ParseKeys, when set, makes LlamaParse read attached documents with the user's key,
	// in place of the on-device reader (mobile, DA-121). It holds that key.
	ParseKeys SecretSlot
}

// helperHostWait is how long a call waits for a helper host that is starting.
const helperHostWait = 10 * time.Second

type storeJournalAdapter struct {
	st *store.Store
}

func (j storeJournalAdapter) BeginEgressAttempt(ctx context.Context, rec egress.AttemptRecord) error {
	return j.st.RecordEgressStart(ctx, store.EgressAttempt{
		AttemptID:        rec.AttemptID,
		Purpose:          store.EgressPurpose(rec.Purpose),
		DestinationLabel: rec.DestinationLabel,
		CorrelationID:    rec.CorrelationID,
		StartedAtMs:      rec.StartedAtMs,
		Scope:            rec.Scope,
		Party:            store.EgressParty(rec.Party),
		RequestBytes:     rec.RequestBytes,
		Summary:          rec.Summary,
	})
}

func (j storeJournalAdapter) FinishEgressAttempt(ctx context.Context, attemptID string, outcome egress.Outcome, completedAtMs int64) error {
	return j.st.FinishEgressAttempt(ctx, attemptID, store.EgressOutcome(outcome), completedAtMs)
}

// API is the sole narrow, intent-level product command surface exposed to the desktop WebView.
// Every exported method on *API must be listed in testdata/api_methods.golden (DA-03).
type API struct {
	incomingPayments incomingPayments

	host           Host
	documentPicker DocumentPicker
	receiptSaver   ReceiptSaver
	docs           documentReader
	parseKeys      SecretSlot
	prompter       Prompter
	browser        BrowserLauncher
	notifier       Notifier
	voice          VoiceInput
	voiceMu        sync.Mutex        // guards voiceRecent
	voiceRecent    []voiceTranscript // final transcripts the voice amount safeguard checks
	store          *store.Store
	secrets        secrets.SecretStore
	coordinator    *secrets.Coordinator
	journal        egress.Journal
	modelAdapter   openai.Adapter
	engine         *turn.Engine
	chainReader    ChainReader
	inputGuard     InputGuard
	walletBridge   WalletBridge
	actionBridge   actionWalletBridge
	simRelay       sim.RelayOpener
	helperHost     *hostClient
	chainGate      chan struct{}
	executionStore *executionstore.Store
	paymentWork    *paymentBackground
	// revokes holds grant revokes that wait for the wallet's next nonce (grant_revoke_queue.go).
	revokes     revokeQueue
	tradeCancel context.CancelFunc
	tradeDone   chan struct{}
	// Contract watcher (DA-99): its loop, runtime state, and test seams for its sources.
	watchCancel     context.CancelFunc
	watchDone       chan struct{}
	watchRT         *watchRuntime
	watchSources    func(ctx context.Context) []*watchChain
	watchGMX        func(ctx context.Context) ([]GMXPosition, error)
	watchLP         func(ctx context.Context) ([]LPPositionView, map[uint32]int32, error)
	watchSocketDial func(ctx context.Context) (*egress.RPCEndpoint, string, error)
	tradeMu         sync.Mutex
	tradeReviews    map[string]*tradeReview
	// callChain and grantStates reach the chain for typed calls and for grant states.
	callChain   func(context.Context, core.ChainID, core.Address) (*execution.Coordinator, func(), error)
	grantStates func(context.Context, grantScope, []grants.VerifiedGrant) ([]grants.OnchainState, error)
	// lighterRead sends one allow-listed GET to Lighter's testnet API (DA-96).
	lighterRead func(ctx context.Context, path string) (*egress.Response, error)
	// irisFeeRead sends one GET to Circle's Iris sandbox API for the CCTP fee (cctp_xchain.go).
	irisFeeRead func(ctx context.Context, path string) (*egress.FetchResponse, error)
	// jsonWire is a test seam: tests whose fake model servers answer only the JSON fallback
	// wire set it, so every turn uses that wire. Release code never sets it.
	jsonWire  bool
	autopayMu sync.Mutex
	autopay   autopayState
	now       func() time.Time
	lifetime  context.Context
	// paymentChain reaches the chain for the preflight and simulation of a simulate or
	// draft tool.
	paymentChain func(context.Context, store.RPCProfile) (*execution.Coordinator, func(), error)

	// allowances remembers the allowance rows shown in this app session, the only
	// spenders RevokeAllowance accepts.
	allowances listedAllowances
	// allowanceScan is what allowance reads learned about providers and the wallet in this
	// app session, and the background scan's schedule (DA-147).
	allowanceScan allowanceScanState
	// allowanceClicks holds the drafts whose "Use allowance" click is running (DA-57).
	allowanceClicks sync.Map
	// morphoDraftClicks prevents overlapping approvals of the same draft.
	morphoDraftClicks sync.Map
	// offerMu serializes confirmation/dismissal of external payment offers.
	offerMu sync.Mutex

	storageUnavailable string

	draftMu      sync.Mutex
	secretDrafts map[string]*capturedSecretDraft
	modelDrafts  map[string]testedDraft
	rpcDrafts    map[string]testedDraft

	activateMu sync.Mutex

	kcMu      sync.RWMutex
	kcStatus  KeychainStatus
	kcMessage string

	// ownKeyMu guards ownKey, ownKeyRef and ownKeyErr. ownKey is the pairing key
	// of the user's own detector after its first good Keychain read, for the
	// pairing ownKeyRef, so a status load reads the Keychain at most once. After
	// a failed or cancelled read, ownKeyErr holds the error, and the app reads the
	// Keychain again only after Retry Keychain Unlock or a new pairing, so a
	// cancelled prompt does not come back at each load.
	ownKeyMu  sync.Mutex
	ownKey    []byte
	ownKeyRef string
	ownKeyErr error

	turnsMu     sync.Mutex
	activeTurns map[string]*activeTurn
	docReadsMu  sync.Mutex
	docReads    map[string]*activeDocRead
	// vaults holds the privacy coordinator of each running turn, for events written meanwhile.
	vaults liveVaults

	// contextMu guards contextSources, the sections RegisterContextProvider added to the
	// [Environment] block, in registration order.
	memoryMu       sync.Mutex      // guards memoryLocks
	memoryLocks    map[string]bool // conversation ID -> the user declined a memory save in it
	windowMu       sync.Mutex      // guards contextWindows
	contextWindows map[string]int  // connection ID and model ID -> context window the provider stated
	// probedWindows maps a base URL and model ID to the context window a models listing
	// stated, until ActivateModel keeps the chosen model's.
	probedWindows sync.Map
	compactMu     sync.Mutex // guards compactJobs
	// compactJobs maps a conversation ID to the compaction running after its last turn,
	// which its next turn waits for and DeleteConversation cancels and awaits (conversation_context.go).
	compactJobs    map[string]*compactJob
	contextMu      sync.Mutex
	contextSources []contextSource

	detectorOverride thread.Detector
	// sourcifyOverride answers contract lookups in tests instead of Sourcify.
	sourcifyOverride abi.Fetcher
	// fetchHopOverride answers web fetch hops in tests instead of the network. The URL gate,
	// the redirect rules, the dialogs and the extraction still run.
	fetchHopOverride web.HopFetcher
	// gateMu guards gate, the URL gate loaded once per run with the feeds in the data
	// folder (urlGate).
	gateMu sync.Mutex
	gate   *urlgate.Gate
	// urlDecisions is the person's own verdict history that the URL gate consults before
	// its curated lists (a host they flagged) and after its lookalike checks (a domain they
	// marked safe). It is passed to the gate whenever it is set (VHA-048).
	urlDecisions urlgate.Decisions
	licenses     fs.FS
	spanCache    spanCache
	// simOverride, when set, simulates every payment in place of the configured
	// simulators, which are then neither probed nor reached. Only tests set it.
	simOverride sim.Simulator
	// detectorKey is the bundled detector's key for this app run: 64 hex
	// digits of 32 random bytes (design 8.2). It lives only in memory and
	// leaves the app only in the detector's apply to the helper host. One
	// pointer for the whole run keeps equal plans equal.
	detectorKey hostSecret
	// docreaderKey is the document reader helper's key for this app run, made and kept
	// as detectorKey is (Proposal DA-140).
	docreaderKey hostSecret
	// docreaderWanted turns the document reader on, at the first read of a document.
	docreaderWanted atomic.Bool

	// changeMu serializes the user's changes of service settings, so the setting
	// that a downgrade dialog describes is the one the change replaces. It is held
	// across the dialog and taken before serviceMu, which the dialog never holds,
	// so the worker keeps syncing while a dialog is open.
	changeMu sync.Mutex
	// serviceMu serializes every change of service modes and every sync of the
	// bundled services, so the host's last apply matches the stored modes.
	serviceMu sync.Mutex
	// appliedPlans is the last apply the host accepted for each service.
	appliedPlans map[ServiceName]ServiceApply
	// servicesStale is set when the last sync failed, so the worker retries.
	servicesStale bool
	// limitRestarted marks a service that got its one restart from the app after
	// it reached restart_limit. A new apply, a user restart or a new host clears it.
	limitRestarted map[ServiceName]bool

	serviceKick       chan struct{}
	serviceWatchEvery time.Duration
	servicesCancel    context.CancelFunc
	servicesDone      chan struct{}

	// helios holds bundled Helios's relay sessions (helios.go).
	helios      heliosState
	heliosRelay heliosRelay
	// heliosFinalizedHeader replaces the read of the consensus server's
	// finalized header, for tests. Nil reads it through the beacon endpoint.
	heliosFinalizedHeader func(context.Context, *egress.BeaconEndpoint) ([]byte, error)

	// localnetPending keeps the local test network's plan on while the preset
	// starts it (ruling 23). localnetWait replaces localnetStartWait in tests.
	localnetPending atomic.Bool
	localnetWait    time.Duration
	localnetCopy    localnetCopyRuntime
	forkRelay       forkRelayOpener

	// x402 serializes the cap check, signing and record of x402 payments, and holds the
	// origins whose payment the user declined recently (DA-51).
	x402 x402State
	// chainWaiters counts user actions waiting for chainGate; reviewOpenUntilMs is when
	// the latest payment review expires. Autopay defers to both (grant_autopay.go).
	chainWaiters      atomic.Int32
	reviewOpenUntilMs atomic.Int64
	// payDueLimit bounds a manual Pay Due run after its confirmation; zero means payDueTimeout.
	payDueLimit time.Duration
	// rgEngine tracks the background Railgun engine (DA-54).
	rgEngine railgunEngineState
	// rgProgress serializes changes to the tracked private operations (DA-81).
	rgProgress railgunProgress
	// walletRelay keeps the wallet RPC relay's read endpoint for this app run (DA-79).
	walletRelay walletRelayState
	// railgunScan holds the last sync attempt (railgunScanState) per owner for this session.
	railgunScan sync.Map

	oauthMu               sync.Mutex
	oauthPending          map[string]*pendingOpenRouterOAuth
	oauthResults          map[string]openRouterOAuthResult
	openRouterAuthBaseURL string
	chatgptPending        map[string]*pendingChatGPT
	chatGPTIssuerURL      string
	chatgptRefreshMu      sync.Mutex
}

// New constructs an API instance from the given port dependencies.
func New(deps Dependencies) *API {
	clock := deps.Clock
	if clock == nil {
		clock = time.Now
	}
	adapter := deps.ModelAdapter
	if adapter == nil {
		adapter = openai.NewClient()
	}
	var coord *secrets.Coordinator
	var journal egress.Journal
	var engine *turn.Engine
	var executionStore *executionstore.Store
	if deps.Store != nil {
		coord = secrets.NewCoordinator(deps.Store.Locker(), deps.Secrets)
		journal = storeJournalAdapter{st: deps.Store}
		engine = turn.NewEngine(deps.Store, clock)
		executionStore = executionstore.New(deps.Store)
	}
	lifetime := deps.Lifetime
	if lifetime == nil {
		lifetime = context.Background()
	}
	kcStatus := KeychainOK
	kcMessage := ""
	if deps.Secrets == nil {
		kcStatus = KeychainUnavailable
		kcMessage = "Keychain backend is not configured."
	}
	var raw [32]byte
	_, _ = rand.Read(raw[:]) // never fails: crypto/rand.Read crashes the program instead
	detectorKey := hex.EncodeToString(raw[:])
	_, _ = rand.Read(raw[:])
	docreaderKey := hex.EncodeToString(raw[:])
	clear(raw[:])

	a := &API{
		host:           deps.Host,
		prompter:       deps.Prompter,
		documentPicker: deps.DocumentPicker,
		receiptSaver:   deps.ReceiptSaver,
		parseKeys:      deps.ParseKeys,
		docs:           &docread.Reader{},
		browser:        deps.Browser,
		notifier:       deps.Notifier,
		voice:          deps.Voice,
		store:          deps.Store,
		secrets:        deps.Secrets,
		coordinator:    coord,
		journal:        journal,
		modelAdapter:   adapter,
		engine:         engine,
		chainReader:    deps.ChainReader,
		inputGuard:     deps.InputGuard,
		walletBridge:   deps.WalletBridge,
		actionBridge:   deps.ActionBridge,
		chainGate:      make(chan struct{}, 1),
		executionStore: executionStore,
		paymentWork:    newPaymentBackground(lifetime),
		now:            clock,
		lifetime:       lifetime,
		watchRT:        newWatchRuntime(),

		storageUnavailable: deps.StorageUnavailable,
		secretDrafts:       make(map[string]*capturedSecretDraft),
		modelDrafts:        make(map[string]testedDraft),
		rpcDrafts:          make(map[string]testedDraft),
		kcStatus:           kcStatus,
		kcMessage:          kcMessage,
		activeTurns:        make(map[string]*activeTurn),
		docReads:           make(map[string]*activeDocRead),
		detectorOverride:   deps.Detector,
		licenses:           deps.Licenses,
		detectorKey:        &detectorKey,
		docreaderKey:       &docreaderKey,
		serviceKick:        make(chan struct{}, 1),
	}
	a.paymentWork.pass = a.trackPayment
	a.paymentWork.callPass = a.trackCall
	a.paymentWork.grantPass = a.readGrantPayment
	a.callChain, a.grantStates, a.paymentChain = a.openCallChain, a.readGrantStates, a.openPaymentChain
	a.lighterRead = a.readLighter
	a.irisFeeRead = a.readIris
	if deps.SimRelay != nil {
		a.simRelay = deps.SimRelay
		a.heliosRelay = deps.SimRelay
		a.forkRelay = deps.SimRelay
	}
	if deps.HelperHost != nil {
		a.attachHelperHost(deps.HelperHost, helperHostWait)
		// With a helper host, documents are read in its sandboxed helper, so this process
		// never compiles WebAssembly and keeps the hardened runtime as it is (Proposal DA-140).
		a.docs = helperReader{a: a}
	}
	if deps.Voice != nil {
		deps.Voice.SetVoiceEventSink(a.handleVoiceEvent)
	}
	registerPublicEgressAddresses()
	return a
}

var publicEgressAddressesOnce sync.Once

// registerPublicEgressAddresses tells internal/egress which pinned public protocol/token
// contracts intentionally stay unmasked for the model so RawAddresses counts only private
// address leaks (F8).
func registerPublicEgressAddresses() {
	publicEgressAddressesOnce.Do(func() {
		var addrs []string
		for _, id := range core.AllowedChains() {
			reg, err := registry.Load(id)
			if err != nil {
				continue
			}
			for _, a := range reg.VaultExclusionAddresses() {
				addrs = append(addrs, a.Checksum())
			}
		}
		egress.SetPublicAddresses(addrs)
	})
}

// PruneStartupOrphans runs best-effort Keychain orphan cleanup at startup under flock
// when SQLite references at least one Keychain secret, leaving anonymous loopback setups
// strictly free of Keychain access (DA-08). Kept as a package function so *API exports
// only golden IPC methods.
func PruneStartupOrphans(ctx context.Context, a *API) {
	if a == nil || a.store == nil || a.coordinator == nil || a.secrets == nil {
		return
	}
	refs, err := a.store.ReferencedSecretRefs(ctx)
	if err != nil || len(refs) == 0 {
		return
	}
	_, pErr := a.coordinator.PruneOrphans(ctx, func() (map[string]struct{}, error) {
		return a.store.ReferencedSecretRefs(ctx)
	})
	if pErr != nil {
		a.updateKeychainStatus(pErr)
	}
}

// ShutdownAPI joins the payment workers, cancels all in-flight turns and wipes in-memory secret drafts cleanly.
// Kept as a package function (not a method on *API) so *API exports only golden IPC methods.
func ShutdownAPI(a *API) {
	if a == nil {
		return
	}
	a.paymentWork.close()
	a.stopRailgunEngine()
	if a.tradeCancel != nil {
		a.tradeCancel()
		<-a.tradeDone
	}
	stopContractWatcher(a)
	a.turnsMu.Lock()
	turns := make([]*activeTurn, 0, len(a.activeTurns))
	for _, t := range a.activeTurns {
		turns = append(turns, t)
	}
	a.turnsMu.Unlock()

	for _, t := range turns {
		t.cancel()
	}
	for _, t := range turns {
		<-t.done
	}
	a.cancelAllDocumentReads()
	a.stopServices()
	a.zeroAllDrafts()
}

func (a *API) clock() time.Time {
	if a == nil || a.now == nil {
		return time.Now()
	}
	return a.now()
}

// PingRequest is the input payload for API.Ping.
type PingRequest struct {
	Echo       string `json:"echo,omitempty"`
	EmitNotice bool   `json:"emitNotice,omitempty"`
}

// PingResponse is the safe health payload returned by API.Ping.
type PingResponse struct {
	OK          bool   `json:"ok"`
	AppVersion  string `json:"appVersion"`
	Platform    string `json:"platform"`
	TimestampMs int64  `json:"timestampMs"`
	Echo        string `json:"echo,omitempty"`
	NoticeSent  bool   `json:"noticeSent"`
}

// PongNotice is pushed via Notifier when Ping is called with EmitNotice set.
type PongNotice struct {
	Echo        string `json:"echo,omitempty"`
	TimestampMs int64  `json:"timestampMs"`
}

const maxPingEchoBytes = 128

// Ping reports application health and optionally emits a Go-to-UI notice.
func (a *API) Ping(ctx context.Context, req PingRequest) (PingResponse, error) {
	if len(req.Echo) > maxPingEchoBytes || !utf8.ValidString(req.Echo) {
		return PingResponse{}, NewError("invalid_params", "echo must be valid UTF-8 up to 128 bytes")
	}
	nowMs := a.clock().UnixMilli()
	platform := "unknown"
	version := "dev"
	if a.host != nil {
		if p := a.host.Platform(); p != "" {
			platform = p
		}
		if v := a.host.AppVersion(); v != "" {
			version = v
		}
	}

	noticeSent := false
	if req.EmitNotice && a.notifier != nil {
		a.notifier.Notify(Notice{
			Kind: "health.pong",
			Payload: PongNotice{
				Echo:        req.Echo,
				TimestampMs: nowMs,
			},
		})
		noticeSent = true
	}

	return PingResponse{
		OK:          true,
		AppVersion:  version,
		Platform:    platform,
		TimestampMs: nowMs,
		Echo:        req.Echo,
		NoticeSent:  noticeSent,
	}, nil
}
