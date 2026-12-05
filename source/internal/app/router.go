package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"

	"accesslayer/internal/core"
)

// MaxIPCRequestBytes bounds raw JSON payloads accepted from the WebView bridge.
const MaxIPCRequestBytes = 256 * 1024

type rpcEnvelope struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	OK     bool      `json:"ok"`
	Result any       `json:"result,omitempty"`
	Error  *APIError `json:"error,omitempty"`
}

type methodHandler func(ctx context.Context, params json.RawMessage) (any, error)

// Router dispatches strictly validated JSON requests to allow-listed API methods.
type Router struct {
	handlers map[string]methodHandler
	methods  []string
}

// NewRouter constructs an allow-listed JSON router bound to api.
func NewRouter(api *API) *Router {
	r := &Router{
		handlers: make(map[string]methodHandler),
	}
	if api == nil {
		return r
	}

	// Health
	registerMethod(r, "Ping", api.Ping)
	registerMethod(r, "TakePaymentLink", api.TakePaymentLink)

	// Voice input (Proposal, experimental): native on-device speech to text.
	registerMethod(r, "GetVoiceStatus", api.GetVoiceStatus)
	registerMethod(r, "StartVoice", api.StartVoice)
	registerMethod(r, "StopVoice", api.StopVoice)
	registerMethod(r, "CancelVoice", api.CancelVoice)
	registerMethod(r, "RevisePaymentAmount", api.RevisePaymentAmount)
	registerMethod(r, "RevisePaymentTransfer", api.RevisePaymentTransfer)

	// Settings & Profiles (DA-03, DA-06)
	registerMethod(r, "GetSettings", api.GetSettings)
	registerMethod(r, "ListBrowsers", api.ListBrowsers)
	registerMethod(r, "SetWalletBrowser", api.SetWalletBrowser)
	registerMethod(r, "CaptureSecret", api.CaptureSecret)
	registerMethod(r, "ProbeModelDraft", api.ProbeModelDraft)
	registerMethod(r, "TestModelDraft", api.TestModelDraft)
	registerMethod(r, "ActivateModel", api.ActivateModel)
	registerMethod(r, "SetDefaultModel", api.SetDefaultModel)
	registerMethod(r, "UpdateModelOptions", api.UpdateModelOptions)
	registerMethod(r, "RemoveModel", api.RemoveModel)
	registerMethod(r, "TestRPCDraft", api.TestRPCDraft)
	registerMethod(r, "ActivateRPC", api.ActivateRPC)
	registerMethod(r, "SetActiveRPC", api.SetActiveRPC)
	registerMethod(r, "RemoveRPC", api.RemoveRPC)
	registerMethod(r, "RetryKeychainUnlock", api.RetryKeychainUnlock)
	registerMethod(r, "CheckModelConnection", api.CheckModelConnection)
	registerMethod(r, "CheckRPCProfile", api.CheckRPCProfile)
	registerMethod(r, "ActivateNetworkPreset", api.ActivateNetworkPreset)

	// Status and bundled services
	registerMethod(r, "GetStatus", api.GetStatus)
	registerMethod(r, "RestartService", api.RestartService)
	registerMethod(r, "SetServiceMode", api.SetServiceMode)
	registerMethod(r, "DiscoverLocalModels", api.DiscoverLocalModels)
	registerMethod(r, "DiscoverOwnServices", api.DiscoverOwnServices)
	registerMethod(r, "SetHeliosConsensus", api.SetHeliosConsensus)
	registerMethod(r, "AddLocalnetTestETH", api.AddLocalnetTestETH)
	registerMethod(r, "ResetLocalnet", api.ResetLocalnet)
	registerMethod(r, "SetLocalnetMode", api.SetLocalnetMode)

	// Conversations & Chat (DA-09, DA-10, DA-11)
	registerMethod(r, "ListConversations", api.ListConversations)
	registerMethod(r, "CreateConversation", api.CreateConversation)
	registerMethod(r, "GetConversation", api.GetConversation)
	registerMethod(r, "RenameConversation", api.RenameConversation)
	registerMethod(r, "SetExplainOnly", api.SetExplainOnly)
	registerMethod(r, "DeleteConversation", api.DeleteConversation)
	registerMethod(r, "SendChat", api.SendChat)
	registerMethod(r, "AnswerQuestion", api.AnswerQuestion)
	registerMethod(r, "PayExternalAddress", api.PayExternalAddress)
	registerMethod(r, "ConfirmPaymentOffer", api.ConfirmPaymentOffer)
	registerMethod(r, "DismissPaymentOffer", api.DismissPaymentOffer)
	registerMethod(r, "TriggerEventFollowUp", api.TriggerEventFollowUp)
	registerMethod(r, "StopChat", api.StopChat)

	// Attached documents (docs/design/document-ingestion.md)
	registerMethod(r, "AttachDocument", api.AttachDocument)
	registerMethod(r, "ListDocuments", api.ListDocuments)
	registerMethod(r, "GetDocument", api.GetDocument)
	registerMethod(r, "RemoveDocument", api.RemoveDocument)

	// Wallet & Balance (DA-13, DA-14, DA-15)
	registerMethod(r, "GetWalletState", api.GetWalletState)
	registerMethod(r, "ConnectWallet", api.ConnectWallet)
	registerMethod(r, "SwitchWalletNetwork", api.SwitchWalletNetwork)
	registerMethod(r, "CancelWalletOperation", api.CancelWalletOperation)
	registerMethod(r, "ForgetWallet", api.ForgetWallet)

	// Local privacy detector and contacts
	registerMethod(r, "GetPrivacyDetector", api.GetPrivacyDetector)
	registerMethod(r, "PairPrivacyDetector", api.PairPrivacyDetector)
	registerMethod(r, "SetDetectorLocalChats", api.SetDetectorLocalChats)
	registerMethod(r, "GetLicenseNotices", api.GetLicenseNotices)
	registerMethod(r, "GetLicenseNotice", api.GetLicenseNotice)
	registerMethod(r, "ListContacts", api.ListContacts)
	registerMethod(r, "AddContact", api.AddContact)
	registerMethod(r, "UpdateContact", api.UpdateContact)
	registerMethod(r, "CreatePaymentRequest", api.CreatePaymentRequest)
	registerMethod(r, "DeleteContact", api.DeleteContact)
	registerMethod(r, "SetWatchAddress", api.SetWatchAddress)
	registerMethod(r, "ReadBalance", api.ReadBalance)

	// Trading (DA-84)
	registerMethod(r, "GetLendingPosition", api.GetLendingPosition)
	registerMethod(r, "RequestLendingAction", api.RequestLendingAction)
	registerMethod(r, "GetStakingPosition", api.GetStakingPosition)
	registerMethod(r, "RequestStakingAction", api.RequestStakingAction)
	registerMethod(r, "GetBridgeTransfers", api.GetBridgeTransfers)
	registerMethod(r, "RequestBridgeDeposit", api.RequestBridgeDeposit)
	registerMethod(r, "RequestCCTPTransfer", api.RequestCCTPTransfer)
	registerMethod(r, "GetGMXPositions", api.GetGMXPositions)
	registerMethod(r, "RequestGMXOrder", api.RequestGMXOrder)
	registerMethod(r, "RequestGMXCancel", api.RequestGMXCancel)
	registerMethod(r, "GetPoolState", api.GetPoolState)
	registerMethod(r, "GetQuote", api.GetQuote)
	registerMethod(r, "ListMyPositions", api.ListMyPositions)
	registerMethod(r, "ListWatchAlerts", api.ListWatchAlerts)
	registerMethod(r, "AckWatchAlert", api.AckWatchAlert)
	registerMethod(r, "GetWatchStatus", api.GetWatchStatus)
	registerMethod(r, "ListWatchActivity", api.ListWatchActivity)
	registerMethod(r, "GetChatHints", api.GetChatHints)
	registerMethod(r, "GetMorpho", api.GetMorpho)
	registerMethod(r, "RequestMorphoAction", api.RequestMorphoAction)
	registerMethod(r, "RequestMorphoManage", api.RequestMorphoManage)
	registerMethod(r, "GetMorphoLiquidations", api.GetMorphoLiquidations)
	registerMethod(r, "GetMorphoHistory", api.GetMorphoHistory)
	registerMethod(r, "RequestLPAction", api.RequestLPAction)
	registerMethod(r, "GetFlashStatus", api.GetFlashStatus)
	registerMethod(r, "RequestFlashSetup", api.RequestFlashSetup)
	registerMethod(r, "FindFlashArb", api.FindFlashArb)
	registerMethod(r, "RequestFlashArb", api.RequestFlashArb)
	registerMethod(r, "GetPositions", api.GetPositions)
	registerMethod(r, "CreateOrder", api.CreateOrder)
	registerMethod(r, "ListOrders", api.ListOrders)
	registerMethod(r, "CreateBracket", api.CreateBracket)
	registerMethod(r, "CancelOrder", api.CancelOrder)
	registerMethod(r, "PrepareOrderFill", api.PrepareOrderFill)
	registerMethod(r, "ApproveOrderFill", api.ApproveOrderFill)
	registerMethod(r, "ApproveOrderBudget", api.ApproveOrderBudget)
	// Memory across chats (stage 1: preferences; contacts and history are read only)
	registerMethod(r, "GetMemory", api.GetMemory)
	registerMethod(r, "SetPreferences", api.SetPreferences)
	registerMethod(r, "ForgetMemory", api.ForgetMemory)
	registerMethod(r, "AddMemoryNote", api.AddMemoryNote)
	registerMethod(r, "DeleteMemoryNote", api.DeleteMemoryNote)

	// Block and gas chips, and the theme and last view the UI restores
	registerMethod(r, "GetChainHead", api.GetChainHead)
	registerMethod(r, "GetUIPreferences", api.GetUIPreferences)
	registerMethod(r, "SetUIPreferences", api.SetUIPreferences)

	// Local payment and grant controls
	registerMethod(r, "ListPayments", api.ListPayments)
	registerMethod(r, "DownloadPaymentReceipt", api.DownloadPaymentReceipt)
	registerMethod(r, "DownloadStatement", api.DownloadStatement)
	registerMethod(r, "DiscardPayment", api.DiscardPayment)
	registerMethod(r, "PreparePayment", api.PreparePayment)
	registerMethod(r, "RequotePayment", api.RequotePayment)
	registerMethod(r, "ApprovePayment", api.ApprovePayment)
	registerMethod(r, "ApproveDraft", api.ApproveDraft)
	registerMethod(r, "TrackPayment", api.TrackPayment)
	registerMethod(r, "ListCallActions", api.ListCallActions)
	registerMethod(r, "ContinueCallSequence", api.ContinueCallSequence)
	registerMethod(r, "CancelCallSequence", api.CancelCallSequence)
	registerMethod(r, "GetExecutionConfig", api.GetExecutionConfig)
	registerMethod(r, "SetExecutionConfig", api.SetExecutionConfig)
	registerMethod(r, "ExplainChainTransaction", api.ExplainChainTransaction)
	registerMethod(r, "ListAllowances", api.ListAllowances)
	registerMethod(r, "RevokeAllowance", api.RevokeAllowance)
	registerMethod(r, "GetAccountSafety", api.GetAccountSafety)
	registerMethod(r, "ListGrants", api.ListGrants)
	registerMethod(r, "RequestGrant", api.RequestGrant)
	registerMethod(r, "RevokeGrant", api.RevokeGrant)
	registerMethod(r, "TrackGrant", api.TrackGrant)
	registerMethod(r, "PayDue", api.PayDue)
	registerMethod(r, "PayDraftWithGrant", api.PayDraftWithGrant)
	registerMethod(r, "RetryAllowancePayment", api.RetryAllowancePayment)
	registerMethod(r, "ListX402Payments", api.ListX402Payments)
	registerMethod(r, "RemoveX402Consent", api.RemoveX402Consent)
	registerMethod(r, "GetRailgunWallet", api.GetRailgunWallet)
	registerMethod(r, "CreateRailgunWallet", api.CreateRailgunWallet)
	registerMethod(r, "ShowRailgunRecoveryPhrase", api.ShowRailgunRecoveryPhrase)
	registerMethod(r, "GetRailgunSettings", api.GetRailgunSettings)
	registerMethod(r, "GetWalletRPC", api.GetWalletRPC)
	registerMethod(r, "GetWalletBrowserTor", api.GetWalletBrowserTor)
	registerMethod(r, "SetWalletBrowserTor", api.SetWalletBrowserTor)
	registerMethod(r, "SetRailgunSettings", api.SetRailgunSettings)
	registerMethod(r, "SetRailgunEnabled", api.SetRailgunEnabled)
	registerMethod(r, "RailgunSync", api.RailgunSync)
	registerMethod(r, "RailgunHistory", api.RailgunHistory)
	registerMethod(r, "RailgunShield", api.RailgunShield)
	registerMethod(r, "RailgunTransfer", api.RailgunTransfer)

	// Disclosure: what each party received for one turn, payment or grant request
	registerMethod(r, "GetActionRecord", api.GetActionRecord)
	registerMethod(r, "GetTurnTrace", api.GetTurnTrace)

	// External Links (DA-04) & OpenRouter OAuth PKCE
	registerMethod(r, "CancelOpenRouterOAuth", api.CancelOpenRouterOAuth)
	registerMethod(r, "OpenExternalLink", api.OpenExternalLink)
	registerMethod(r, "Cards", api.Cards)
	registerMethod(r, "PollOpenRouterOAuth", api.PollOpenRouterOAuth)
	registerMethod(r, "StartOpenRouterOAuth", api.StartOpenRouterOAuth)
	registerMethod(r, "StartChatGPTSignIn", api.StartChatGPTSignIn)
	registerMethod(r, "PollChatGPTSignIn", api.PollChatGPTSignIn)
	registerMethod(r, "CancelChatGPTSignIn", api.CancelChatGPTSignIn)

	slices.Sort(r.methods)
	return r
}

func registerMethod[Req any, Resp any](r *Router, name string, fn func(context.Context, Req) (Resp, error)) {
	if _, exists := r.handlers[name]; exists {
		panic(fmt.Sprintf("duplicate IPC method registration: %q", name))
	}
	r.methods = append(r.methods, name)
	r.handlers[name] = func(ctx context.Context, raw json.RawMessage) (any, error) {
		var req Req
		if err := decodeStrictParams(raw, &req); err != nil {
			return nil, NewError("invalid_params", "invalid method parameters")
		}
		return fn(ctx, req)
	}
}

// Methods returns a sorted copy of the allow-listed IPC method names.
func (r *Router) Methods() []string {
	if r == nil {
		return nil
	}
	out := make([]string, len(r.methods))
	copy(out, r.methods)
	return out
}

// Dispatch validates and executes one raw JSON IPC request, returning a JSON response envelope.
func (r *Router) Dispatch(ctx context.Context, raw []byte) []byte {
	if r == nil {
		return marshalError(NewError("internal_error", "router unavailable"))
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if len(raw) == 0 {
		return marshalError(NewError("invalid_request", "empty request"))
	}
	if len(raw) > MaxIPCRequestBytes {
		return marshalError(NewError("payload_too_large", "request exceeds maximum size"))
	}

	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return marshalError(NewError("invalid_request", "request must be a JSON object"))
	}

	var env rpcEnvelope
	if err := decodeStrictJSON(trimmed, &env); err != nil {
		return marshalError(NewError("invalid_request", "malformed request envelope"))
	}
	if env.Method == "" {
		return marshalError(NewError("invalid_request", "missing method"))
	}
	handler, ok := r.handlers[env.Method]
	if !ok {
		return marshalError(NewError("unknown_method", "method is not allowed"))
	}

	if existing := core.RefOf(ctx); existing == "" || existing.Validate() != nil {
		ref, err := core.NewCorrelationID()
		if err != nil {
			return marshalError(NewError("internal_error", "failed to initialize request context"))
		}
		ctx = core.WithRef(ctx, ref)
	}

	res, err := callHandler(ctx, env.Method, handler, env.Params)
	if err != nil {
		return marshalError(toAPIError(err))
	}
	out, err := json.Marshal(rpcResponse{
		OK:     true,
		Result: res,
	})
	if err != nil {
		return marshalError(NewError("internal_error", "failed to encode response"))
	}
	return out
}

// callHandler turns a handler panic into an internal error, so one bad RPC reply cannot quit the app.
// The panic value is not logged: it may quote request data.
func callHandler(ctx context.Context, method string, h methodHandler, params json.RawMessage) (res any, err error) {
	defer func() {
		if p := recover(); p != nil {
			logf("ipc", "%s panicked (%T)", method, p)
			res, err = nil, NewError("internal_error", "the request failed inside the app")
		}
	}()
	return h(ctx, params)
}

func decodeStrictParams(raw json.RawMessage, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if trimmed[0] != '{' {
		return errors.New("params must be a JSON object")
	}
	return decodeStrictJSON(trimmed, dst)
}

func decodeStrictJSON(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return errors.New("trailing JSON data")
	}
	return nil
}

func marshalError(apiErr *APIError) []byte {
	if apiErr == nil {
		apiErr = NewError("internal_error", "an internal error occurred")
	}
	out, err := json.Marshal(rpcResponse{
		OK:    false,
		Error: apiErr,
	})
	if err != nil {
		return []byte(`{"ok":false,"error":{"code":"internal_error","message":"failed to encode error"}}`)
	}
	return out
}
