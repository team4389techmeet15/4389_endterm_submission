package app

import (
	"errors"

	"accesslayer/internal/turn"
)

// APIError is a safe, user-facing error returned across the desktop IPC boundary.
// Never put raw credentials, secret URLs, or untrusted upstream bodies in Message.
type APIError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *APIError) Error() string {
	if e == nil {
		return ""
	}
	return e.Code + ": " + e.Message
}

// NewError creates a typed APIError safe for WebView display.
func NewError(code, message string) *APIError {
	return &APIError{Code: code, Message: message}
}

func toAPIError(err error) *APIError {
	if err == nil {
		return nil
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr != nil {
		return apiErr
	}
	return &APIError{
		Code:    "internal_error",
		Message: "an internal error occurred",
	}
}

// modelErrorText uses only the error code. The desktop message can contain private data.
func modelErrorText(code string) string {
	switch code {
	case "position_not_empty":
		return "Remove all liquidity to collect the tokens. Close the empty position afterwards."
	case "wallet_wrong_chain":
		return "Switch the browser wallet to the active RPC network, or select an RPC profile on the wallet's network."
	case "wrong_chain":
		return "Select an RPC profile on the network required by this action."
	case "wrong_fork":
		return "Select a local Anvil profile that forks Ethereum Sepolia."
	case "rpc_not_configured":
		return "Activate an RPC profile first."
	case "signer_mismatch":
		return "Switch to the browser wallet account selected for this action."
	case "wallet_required", "bridge_unavailable":
		return "Connect a browser wallet to sign."
	case "wallet_not_set":
		return "Connect a wallet or choose a watch-only account."
	case "wallet_open_failed":
		return "The app could not open the browser wallet."
	case "unsupported_action", "venue_unavailable", "not_deployed":
		return "This action is unavailable on the active network."
	case "unsupported_asset", "unsupported_token", "asset_unknown":
		return "Choose an asset that this action supports on the active network."
	case "mainnet_refused":
		return "Select a supported test network."
	case "invalid_amount":
		return "Enter an amount within the range this action supports."
	case "approval_declined":
		return "The user declined the action."
	case "receiver_missing":
		return "Set up flash loans before using a flash loan."
	case "no_opportunity":
		return "No eligible flash arbitrage opportunity was found."
	case "condition_not_met":
		return "The health factor condition was not met. The app stopped before opening the wallet."
	case "withdraw_exceeds_available", "withdraw_exceeds_supplied":
		return "Use a smaller withdrawal amount."
	case "borrow_exceeds_available", "health_too_low":
		return "Reduce the amount and review the resulting position."
	case "repay_exceeds_debt":
		return "The amount exceeds the current debt. Ask to repay all, or use a smaller amount."
	case "helios_needs_setup":
		return "Checking chain data on this Mac is on but not set up, so nothing was read. Waiting does not help. Tell the user to finish its setup in Settings, for example by choosing a consensus server, or to turn it off there."
	case "simulation_reverted", "simulation_effects", "simulation_unavailable":
		return "The simulation could not establish the expected result. The app stopped before opening the wallet."
	}
	return ""
}

// recoverableAPI keeps the API error code and adds fixed guidance when available.
func recoverableAPI(e *APIError) error {
	if msg := modelErrorText(e.Code); msg != "" {
		return turn.RecoverableError{Code: e.Code, Data: msg}
	}
	return turn.RecoverableError{Code: e.Code}
}
