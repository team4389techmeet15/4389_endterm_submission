import { BridgeError, type SettingsSection } from "../bridge/api";

// "simulator": the step that helps is turning the simulator on or waiting for it.
export type ErrorAction = "settings" | "keychain" | "new-chat" | "wallet" | "simulator";

// An error that offers "Open Settings" must say which section the button opens, and no other action has one.
// The union makes the compiler refuse a settings error with no section.
export type ErrorCopy = {
  title: string;
  detail?: string;
} & (
  | { action: "settings"; section: SettingsSection }
  | { action?: Exclude<ErrorAction, "settings">; section?: never }
);

export interface ErrorContext {
  // Safe origin such as http://127.0.0.1:8080, shown so the user knows which server failed.
  origin?: string;
  hosted?: boolean;
  kind?: "model" | "rpc";
}

export function errorCode(err: unknown): string {
  return err instanceof BridgeError ? err.code : "unknown_error";
}

export function errorMessage(err: unknown): string {
  if (err instanceof BridgeError || err instanceof Error) {
    return err.message;
  }
  return "";
}

function where(ctx: ErrorContext): string {
  if (!ctx.origin) {
    return ctx.kind === "rpc" ? "the RPC endpoint" : "the model server";
  }
  try {
    return new URL(ctx.origin).host;
  } catch {
    return ctx.origin;
  }
}

// Plain, specific copy per Go error code (internal/app NewError calls).
// Go messages are safe for display; they are used as the detail when no better copy exists.
// Every shown sentence starts with a capital, also when it starts with a host such as "the model server".
export function capFirst(text: string): string {
  return text.charAt(0).toUpperCase() + text.slice(1);
}

export function describeError(code: string, goMessage = "", ctx: ErrorContext = {}): ErrorCopy {
  const copy = describeErrorText(code, goMessage, ctx);
  return { ...copy, title: capFirst(copy.title), ...(copy.detail ? { detail: capFirst(copy.detail) } : {}) };
}

function describeErrorText(code: string, goMessage: string, ctx: ErrorContext): ErrorCopy {
  const host = where(ctx);
  const isRPC = ctx.kind === "rpc";
  switch (code) {
    case "network_error":
      if (isRPC) {
        return {
          title: `Could not reach ${host}.`,
          detail: "Check that the RPC node is running and reachable, then try again.",
        };
      }
      return ctx.hosted
        ? { title: `Could not reach ${host}.`, detail: "Check your internet connection, then send again." }
        : {
            title: `Nothing is answering at ${host}.`,
            detail: "Start the local model server, then send again.",
          };
    case "timeout":
      return { title: `${host} did not respond in time.`, detail: "The request was abandoned after the time limit." };
    case "tls_failed":
      return { title: `The secure connection to ${host} failed.`, detail: "The certificate or TLS handshake was rejected." };
    case "non_public_destination":
      return { title: `${host} resolves to a private address.`, detail: "Hosted endpoints must resolve to a public IP address." };
    case "redirect_refused":
      return { title: `${host} answered with a redirect.`, detail: "Redirects are refused so requests cannot be sent elsewhere." };
    case "body_too_large":
    case "output_too_large":
      return { title: "The reply exceeded the size limit.", detail: "The text received before the limit is kept." };
    case "journal_failed":
      return { title: "The request was not sent.", detail: "Access Layer could not record the outbound request first, so it stopped." };
    case "auth_failed":
      return isRPC
        ? { title: `${host} rejected RPC authentication.`, detail: "Verify the RPC URL or API key in Settings.", action: "settings", section: "network" }
        : { title: `${host} rejected the API key.`, detail: "Capture a new key for this connection in Settings.", action: "settings", section: "assistant" };
    case "endpoint_not_found":
      return { title: `${host} does not know this endpoint or model ID.`, detail: "Check the model ID, then try again.", action: "settings", section: "assistant" };
    case "rate_limited":
      return { title: `${host} is rate limiting requests.`, detail: "Wait a moment, then send again." };
    case "mid_stream_error":
      // ChatGPT plan usage codes (developers.openai.com/siwc, "Errors and recovery").
      if (goMessage.includes("provider code: subscription_sharing_usage_limit_exceeded")) {
        return {
          title: "ChatGPT plan usage for this app is used up for now.",
          detail: "Check ChatGPT Settings > Usage: your plan limit or this app's own limit is reached. OpenAI gives no reset time here.",
        };
      }
      if (goMessage.includes("provider code: subscription_sharing_usage_unavailable")) {
        return {
          title: "OpenAI could not check your ChatGPT plan usage.",
          detail: "This is a temporary problem on OpenAI's side. Your sign-in is kept; try again in a little while.",
        };
      }
      return { title: "The provider reported an error partway through the reply.", ...providerCodeDetail(goMessage) };
    case "incomplete_stream":
      return { title: "The reply ended before the provider marked it complete.", detail: "The text received so far is kept." };
    case "provider_error":
      return { title: `${host} returned an error.`, ...providerCodeDetail(goMessage) };
    case "canceled":
      return { title: "Canceled. Nothing was sent." };
    case "storage_unavailable":
      return { title: "Access Layer cannot open its local data.", detail: goMessage };
    case "invalid_params":
      return goMessage ? { title: "Check the entered values.", detail: capitalize(goMessage) } : { title: "Check the entered values." };
    case "keychain_locked":
      return { title: "macOS Keychain is locked.", detail: "Unlock it, then retry.", action: "keychain" };
    case "keychain_denied":
      return { title: "Keychain access was declined.", detail: "Allow access when macOS asks, then retry.", action: "keychain" };
    case "keychain_unavailable":
      return { title: "macOS Keychain is unavailable.", action: "keychain" };
    case "credential_missing":
      return { title: "The saved credential is missing from Keychain.", detail: "Capture the key again in Settings.", action: "settings", section: "assistant" };
    case "credential_required":
      return { title: "An API key is required.", detail: "Enter it in the system prompt before testing." };
    case "draft_expired":
      return { title: "The captured value or verification expired.", detail: goMessage || "Capture or test again." };
    case "stale_draft":
      return { title: "The fields changed after verification.", detail: "Run the test again before activating." };
    case "model_not_configured":
      return { title: "No model is set up.", detail: "Add a model connection to start chatting.", action: "settings", section: "assistant" };
    case "conversation_read_only":
      return { title: "This conversation is read-only.", detail: goMessage, action: "new-chat" };
    case "turn_in_progress":
      return { title: "A reply is still generating in this conversation." };
    case "question_closed":
      return { title: "This question is already closed.", detail: "Your answer was not sent." };
    case "question_open":
      return { title: "A question waits for your answer.", detail: "Answer or close the question first." };
    case "follow_up_unavailable":
      return { title: "This result has no follow-up to start.", detail: "It already had one, or it is not a payment result." };
    case "input_blocked":
      return { title: "Message not sent.", detail: goMessage || "The privacy guard found sensitive content. Edit the message and send again." };
    case "guard_error":
      return { title: "The privacy guard failed, so the message was not sent." };
    case "corrupt_history":
      return { title: "This conversation's history failed an integrity check.", detail: "Start a new conversation.", action: "new-chat" };
    case "chain_reader_unavailable":
      return { title: "RPC verification arrives with the chain reader.", detail: "This build cannot test RPC endpoints or read balances yet." };
    case "rpc_not_configured":
      return { title: "No network is active.", detail: "Choose a network in Settings.", action: "settings", section: "network" };
    case "mainnet_refused":
      return { title: "Ethereum Mainnet is refused.", detail: "Use Sepolia or Anvil." };
    case "unsupported_chain":
      return { title: "Only Sepolia (11155111) and Anvil (31337) are supported." };
    case "wrong_chain":
      return {
        title: "RPC reported the wrong network.",
        detail: "Check that the RPC URL matches the network you selected (Sepolia or Anvil).",
      };
    case "header_invalid":
      return {
        title: "RPC block header failed verification.",
        detail: "The locally computed block hash did not match what the RPC reported.",
      };
    case "eip1898_unsupported":
      return {
        title: "RPC does not support canonical block-hash pinning (EIP-1898).",
        detail: "Choose an RPC provider or local node that supports EIP-1898 blockHash queries, or enable light-client mode for a local Sepolia Helios endpoint.",
      };
    case "rpc_stale_head":
      return {
        title: "Your network provider is behind.",
        detail: "It sent chain data that is too old to use. Ask again in a minute, or choose another network.",
        action: "settings",
        section: "network",
      };
    case "rpc_rate_limited":
      return {
        title: "Your network provider is limiting requests.",
        detail: "Wait a minute and ask again, or choose another network.",
        action: "settings",
        section: "network",
      };
    case "helios_behind":
      return {
        title: "Chain data on this Mac is still catching up.",
        detail: "Checking chain data on this Mac has not caught up with the network yet. Ask again in a minute.",
        action: "settings",
        section: "checks",
      };
    case "wrong_fork":
      return {
        title: "RPC reported an unexpected Ethereum fork.",
        detail: "Check that the endpoint matches the expected Sepolia fork configuration.",
      };
    case "tor_down":
      return {
        title: "Tor is not ready, so nothing was sent.",
        detail: "Wait a moment and try again. If this stays, check Tor under Privacy and checks in Settings.",
        action: "settings",
        section: "checks",
      };
    case "invalid_tor_socks":
      return {
        title: "Enter your own Tor address as 127.0.0.1 or [::1] and a port.",
        action: "settings",
        section: "checks",
      };
    case "wallet_required":
      return {
        title: "Connect a browser wallet to sign.",
        detail: goMessage || "Watch-only addresses cannot sign transactions.",
        action: "wallet",
      };
    case "signer_mismatch":
      return {
        title: "Connected wallet account does not match.",
        detail: goMessage || "Switch accounts in your browser wallet or prepare the payment again.",
        action: "wallet",
      };
    case "wallet_wrong_chain":
      return {
        title: "Switch your browser wallet network.",
        detail: goMessage || "Your browser wallet is on a different network than this payment.",
        action: "wallet",
      };
    case "wallet_fee_cap_unenforceable":
      return {
        title: "Explicit fee limit cannot be enforced by this wallet.",
        detail: goMessage || "Your browser wallet can edit network fees before signing.",
      };
    case "fee_cap":
      return {
        title: "Simulated network fee exceeds the limit.",
        detail: goMessage || "Wait for lower fees or raise the fee limit before reviewing again.",
      };
    case "insufficient_balance":
      return {
        title: "Insufficient asset balance.",
        detail: goMessage || "Your account does not hold enough balance for this payment.",
      };
    case "insufficient_gas_funds":
      return {
        title: "Not enough ETH for payment and gas.",
        detail: goMessage || "Fund the account with enough ETH to cover value plus maximum network fee.",
      };
    case "gas_cap_exceeded":
      return {
        title: "Gas requirement exceeds the safety cap.",
        detail: goMessage || "This transaction requires more gas than Access Layer permits.",
      };
    case "unsafe_recipient":
    case "recipient_lookalike":
      return {
        title: "Recipient blocked by safety check.",
        detail: goMessage || "Verify the exact destination address before continuing.",
      };
    case "sender_contract_unsupported":
    case "unsupported_asset":
    case "invalid_batch":
      return {
        title: "Payment cannot be prepared.",
        detail: goMessage || "Check the account, asset, and selected legs.",
      };
    case "simulation_unavailable":
      return {
        title: "Simulation is required before signing.",
        detail: goMessage || "Configure a separate local Anvil simulator or explicitly enable RPC simulation fallback in Settings.",
        action: "settings",
        section: "checks",
      };
    case "simulate_v1_unsupported":
      return {
        title: "RPC does not support eth_simulateV1.",
        detail: goMessage || "Configure a separate local Anvil simulator in Settings.",
        action: "settings",
        section: "network",
      };
    case "simulation_reverted":
      return {
        title: "Transaction reverted during simulation.",
        detail: goMessage || "Signing was blocked because execution reverted on the simulated block.",
      };
    case "simulation_effects":
      return {
        title: "Unexpected simulation effects detected.",
        detail: goMessage || "Balance or event changes did not match the intended payment. Signing was blocked.",
      };
    case "simulation_chain_mismatch":
      return {
        title: "The simulation node is on the wrong chain.",
        detail: goMessage || "Restart the simulation Anvil without --chain-id, then review again.",
      };
    case "review_expired":
    case "review_changed":
      return {
        title: "Payment review needs to be refreshed.",
        detail: goMessage || "Simulate the payment again to lock in fresh chain conditions.",
      };
    case "nonce_changed":
      return {
        title: "Another transaction left this account after the review.",
        detail: "Your wallet did not open. Refresh the simulation, then check the review again.",
      };
    case "name_changed":
      return {
        title: "The ENS name now points to a different address.",
        detail: "Your wallet did not open. Discard this draft and ask for the payment again.",
      };
    case "spoken_amount_unconfirmed":
      return { title: "Type the amount you spoke to confirm it, then continue." };
    case "pasted_amount_unconfirmed":
      return { title: "Type the amount from the pasted text to confirm it, then continue." };
    case "swap_amount_fixed":
      return {
        title: "A swap amount can't change here.",
        detail: "The swap needs a new quote. Discard this draft and ask again with the amount you mean.",
      };
    case "railgun_operation_running":
      return { title: "A private shield or transfer is still being built or waits for your wallet.", detail: goMessage || "Wait for it to finish." };
    case "railgun_proof_timeout":
      return {
        title: "The private transaction took too long to build.",
        detail: goMessage || "Nothing was sent. Keep Access Layer open and try again.",
      };
    case "railgun_engine_unavailable":
      return { title: "The Railgun engine stopped.", detail: goMessage || "Try again in a moment." };
    case "railgun_unsupported_network":
      return { title: "Private payments run on Sepolia only.", detail: goMessage || "Switch the network to Sepolia." };
    case "railgun_no_wallet":
      return { title: "No private wallet yet.", detail: goMessage || "Create a private wallet first." };
    case "railgun_sync_incomplete":
      return { title: "The private wallet is still syncing.", detail: goMessage || "Try again when the sync has finished." };
    case "railgun_history_unavailable":
    case "railgun_history_busy":
    case "railgun_history_failed":
      return { title: "The private history could not be shown.", detail: goMessage || "Try again in a moment." };
    case "tor_addr_unsupported":
      return { title: "The wallet browser cannot use this Tor address.", detail: goMessage || "Use the Tor that comes with the app." };
    case "tor_browser_unsupported":
      return { title: "The wallet browser through Tor needs a Chromium browser.", detail: goMessage || "Choose Chrome, Brave, Edge, Chromium, Vivaldi or Opera in Settings, Wallet." };
    case "tor_browser_unavailable":
    case "tor_browser_failed":
      return { title: "The wallet browser did not open through Tor.", detail: goMessage || "Nothing was opened. Try again." };
    case "dispatch_pending":
      return {
        title: "Another wallet approval is already in progress.",
        detail: goMessage || "Finish or check the status of the pending payment first.",
      };
    case "record_failed":
      return {
        title: "The record could not be saved. Try again. If it keeps failing, reopen the app.",
        detail: "Nothing was sent to your wallet.",
      };
    case "record_read_failed":
      return { title: "The record could not be read. Try again. If it keeps failing, reopen the app." };
    case "trace_read_failed":
      return { title: "The trace could not be read. Try again. If it keeps failing, reopen the app." };
    case "approval_declined":
      return {
        title: "Wallet approval canceled.",
        detail: "Nothing was sent to your browser wallet.",
      };
    case "invalid_execution_config":
      return {
        title: "Check your execution settings.",
        detail: goMessage || "The simulation Anvil node must be separate from your active RPC.",
        action: "settings",
        section: "checks",
      };
    case "reorg":
      return {
        title: "The latest block changed during verification.",
        detail: "Retry the request to verify against the new canonical head.",
      };
    case "rpc_bad_response":
    case "rpc_http_error":
    case "rpc_remote_error":
    case "rpc_error":
      return {
        title: "RPC request failed verification.",
        // Go's message for rpc_error repeats the title, so show the advice instead.
        detail: goMessage && !goMessage.startsWith("RPC request failed verification") ? goMessage : "Check the RPC endpoint and try again.",
      };
    case "local_storage_error":
      return { title: "Access Layer could not save or read its data on this Mac.", detail: "The cause is in the diagnostics log." };
    case "grant_l2_x402_only":
      return { title: "On this network, only x402 budgets are available.", detail: "Other grants work on Sepolia and Anvil." };
    // The composer shows these titles in place of Go's message and a code (design 3.4).
    case "detector_unavailable":
    case "detector_failed":
      return { title: "Privacy protection is not running", action: "settings", section: "privacy" };
    case "detector_loading":
      return { title: "Privacy protection is starting", detail: "Wait a moment, then send again.", action: "settings", section: "privacy" };
    case "detector_untrusted":
      return {
        title: "Privacy protection did not pass its check",
        detail: "Nothing was sent. Another program may be using its port.",
        action: "settings",
        section: "privacy",
      };
    case "lookalike_contact":
      return { title: "This address looks like a saved contact.", detail: goMessage };
    case "contact_exists":
      return { title: "This address is already a saved contact." };
    case "invalid_preference":
      return { title: "That preference cannot be saved.", detail: goMessage };
    case "contact_not_found":
      return { title: "That contact is no longer saved.", detail: "Open Contacts to see the current contacts." };
    case "detector_not_own":
      return {
        title: "Pairing applies only to a detector you run yourself.",
        detail: "Set privacy protection to My own in Settings, Privacy first.",
        action: "settings",
        section: "privacy",
      };
    case "simulator_not_ready":
      return {
        title: "The payment simulator is not ready yet.",
        detail: "Payments are checked on this Mac before signing. Wait a moment, then try again.",
        action: "settings",
        section: "checks",
      };
    case "simulator_off":
      // Go's sentence starts with the title again, so the detail gives only what to do.
      return {
        title: "Payment checks are off.",
        detail: "Your wallet did not open. Turn on payment checks in Settings, then review again.",
        action: "settings",
        section: "checks",
      };
    case "simulator_required":
      return {
        title: "Payments are always checked before you sign.",
        detail: "Choose the simulator that comes with the app, your own, or your network provider.",
        action: "settings",
        section: "checks",
      };
    case "simulator_slow":
      // The simulator runs but timed out reading the network's state; Go names the step.
      return {
        title: "The payment simulator timed out reading the network.",
        detail: goMessage || "Your wallet did not open. Review again in a moment.",
        action: "settings",
        section: "checks",
      };
    case "simulator_relay_down":
      return {
        title: "The payment simulator cannot read the network right now.",
        detail: goMessage || "Quit and reopen Access Layer, then review again.",
        action: "settings",
        section: "checks",
      };
    case "simulation_failed":
      // The app's message names the step that failed and the simulator's error code.
      return {
        title: "The payment simulator could not finish its check.",
        detail: goMessage || "Your wallet did not open. Review again.",
        action: "settings",
        section: "checks",
      };
    case "helios_not_ready":
      return {
        title: "Chain data is not ready yet.",
        detail: "Checking chain data on this Mac is still starting. Try again in a moment.",
        action: "settings",
        section: "checks",
      };
    case "helios_needs_setup":
      return {
        title: "Chain data checking needs setup.",
        detail: goMessage || "Choose a consensus server, or turn off checking chain data on this Mac.",
        action: "settings",
        section: "checks",
      };
    case "check_needs_click":
      return {
        title: "This connection is checked only when you ask.",
        detail: "Start the check yourself from its row.",
        action: "settings",
        section: isRPC ? "network" : "assistant",
      };
    case "localnet_only":
      return {
        title: "Test ETH is only available on the local test network.",
        detail: "Choose the local test network that comes with the app, then try again.",
        action: "settings",
        section: "network",
      };
    case "not_archive":
      return { title: "This endpoint does not keep old state.", detail: "An archive endpoint is required." };
    // Go's sentence says what the local test network needs, so it is the detail.
    case "localnet_not_ready":
      return {
        title: "The local test network is not ready.",
        detail: goMessage ? capitalize(goMessage) : "Choose another network for now.",
        action: "settings",
        section: "network",
      };
    // A failed Restart shows Go's sentence, which names the service (internal/app/services.go).
    case "restart_failed":
      return { title: goMessage ? capitalize(goMessage) : "The service could not restart. Try again in a moment." };
    case "helper_unavailable":
      return {
        title: "This copy of Access Layer has no background helper.",
        detail: "The services that come with the app cannot run. Choose My own or Off for each of them under Advanced.",
      };
    case "bridge_unavailable":
      return { title: "The wallet bridge is unavailable.", detail: goMessage };
    case "wallet_open_failed":
      return { title: "The browser wallet could not be opened.", detail: "Check that the wallet browser is installed, then try again." };
    case "browser_required":
    case "browser_unavailable":
      return { title: "No browser is available for the wallet bridge.", detail: goMessage, action: "settings", section: "wallet" };
    case "invalid_checksum":
      return { title: "The checksum does not match.", detail: "Mixed-case addresses must follow EIP-55. Paste it again or use all lowercase." };
    case "invalid_address":
      return { title: "That is not an Ethereum address.", detail: "Enter 0x followed by 40 hexadecimal characters." };
    case "wallet_not_set":
      return { title: "No wallet address yet.", detail: "Connect a wallet or watch an address first.", action: "wallet" };
    case "invalid_url":
      return { title: "That URL is not accepted.", detail: goMessage };
    case "prompt_failed":
      return { title: "The system dialog could not be shown." };
    case "browser_launch_failed":
      return { title: "The browser could not open the link." };
    case "bridge_transport":
    case "invalid_response":
      return { title: "The desktop bridge did not answer correctly.", detail: goMessage };
    case "fees_rose":
      return { title: "Fees rose. Check again.", detail: "The network fee went up after this review, so your wallet did not open." };
    case "contract_ack_required":
      return { title: "Tick the box that confirms you mean to pay a contract, then continue." };
    case "ens_ack_required":
      return { title: "Tick the box that confirms the address of the name, then continue." };
    case "invalid_hash":
      return { title: "Enter a 64-digit hexadecimal transaction hash." };
    case "payment_failed":
      return { title: "The payment check could not finish.", detail: "Your wallet did not open. Review again." };
    case "wallet_changed":
      return { title: "The wallet or network changed.", detail: goMessage || "Check again, then try again." };
    case "call_refused":
      return { title: "Access Layer cannot sign this call.", detail: "It is not a call that Access Layer can check, so your wallet did not open." };
    case "token_not_listed":
      return { title: "This token is not on the token list of the active network." };
    case "allowance_not_listed":
      return { title: "Check who can spend your tokens again.", detail: "Then revoke an allowance from that list." };
    case "allowance_revoking":
      return { title: "A revoke of this allowance is already on its way.", detail: "Wait until it is done, then check the allowances again." };
    case "sequence_not_due":
      return { title: "No call of these is waiting for you now.", detail: "A call can still be in your wallet or on its way." };
    case "sequence_busy":
      return { title: "A call of these is in your wallet or on its way.", detail: "Wait until it is done, then try again." };
    case "sequence_not_found":
      return { title: "These calls are not known to the app." };
    case "grant_framework_unavailable":
      return { title: "The required delegation contracts are unavailable.", detail: goMessage };
    case "grant_not_found":
      return { title: "This grant was not found for this wallet and network.", detail: "Refresh the grant list." };
    case "invalid_x402_budget":
      return { title: "An x402 budget needs a token amount per period and no recipient.", detail: "Each x402 payment names its own recipient." };
    case "pay_due_timeout":
      return { title: "Pay due stopped before it finished.", detail: goMessage || "Check the grant's payments before you try again: a payment may already be pending." };
    case "grant_per_payment_exceeded":
      return { title: "This payment is larger than the grant allows per payment." };
    case "grant_allowance_exceeded":
      return { title: "This payment is larger than what is left of the allowance." };
    case "grant_outside_window":
      return { title: "The grant is not active at this time.", detail: "It has not started yet, or it has expired." };
    case "grant_inactive":
      return { title: "The grant is disabled or revoked on chain." };
    case "swap_quote_stale":
      return { title: "The swap quote is out of date.", detail: "Review the swap again for a fresh quote." };
    case "swap_rejected":
      return { title: "The swap call did not match the swap you asked for.", detail: "Signing was blocked. Nothing was sent." };
    case "grant_revoking":
      return { title: "A revoke of this grant is on its way.", detail: "The grant cannot pay any more." };
    case "revoke_unsupported":
      return { title: "Access Layer can revoke only a grant with one recipient.", detail: "This grant pays more than one recipient. Revoke it in your wallet." };
    case "grant_unavailable":
      return { title: "The selected allowance does not cover this payment." };
    case "allowance_unavailable":
      return { title: "No allowance can pay this draft now.", detail: "It changed, was discarded or sent, or no allowance covers it. You can still review it and approve it in your wallet." };
    case "allowance_declined":
      return { title: "Allowance payment canceled.", detail: "Nothing was sent." };
    case "allowance_busy":
      return { title: "A payment of this draft is already in progress." };
    case "unresolved_broadcast":
      return { title: "An earlier payment of the session key is not resolved yet.", detail: "It is signed, but the network has not confirmed that it received it. Retry sending it, or wait until it settles, then try again. Nothing was sent." };
    case "broadcast_unacknowledged":
      return { title: "The payment is signed, but the network did not confirm that it received it.", detail: "It may still arrive. Retry sending sends the same signed transaction again." };
    case "allowance_resend_unavailable":
      return { title: "This allowance payment has nothing to send again.", detail: "The network received it, or it settled." };
    case "grant_intent_required":
      return { title: "Choose an exact send proposal to use a grant." };
    case "grant_scope_changed":
      return { title: "The wallet or network changed.", detail: "Review the grant again." };
    case "grant_request_not_found":
      return { title: "This grant request was not found for this wallet and network." };
    case "grant_verification_failed":
      return { title: "The grant your wallet signed does not match the one you approved." };
    case "owner_not_delegated":
      return { title: "The smart account that grants need is not active on this network." };
    case "already_delegated":
      return { title: "This account already has a delegation.", detail: "Check the account's delegation before setting up another." };
    case "fee_cap_exceeded":
      return { title: "The estimated network fee is above the approved limit." };
    case "delegate_fee_funds":
      return { title: "The account that sends grant payments has no ETH for the network fee." };
    case "invalid_operation":
      return { title: "This wallet request is not known.", detail: "Refresh the grant list." };
    case "invalid_grant":
      return { title: "These terms do not form a supported grant." };
    case "invalid_asset":
      return { title: "Choose an asset listed for this network." };
    case "invalid_expiry":
      return { title: "Choose an expiry more than five minutes away.", detail: "The interval of a periodic grant must fit before the expiry." };
    case "invalid_amount":
      return goMessage ? { title: "Enter a positive amount.", detail: capitalize(goMessage) } : { title: "Enter a positive amount." };
    case "invalid_fee_cap":
      return { title: "Enter a positive maximum network fee in ETH." };
    default:
      return { title: goMessage ? capitalize(goMessage) : "The request failed.", detail: `Code: ${code}` };
  }
}

function capitalize(s: string): string {
  const t = s.endsWith(".") ? s : `${s}.`;
  return t.charAt(0).toUpperCase() + t.slice(1);
}

export function describeThrown(err: unknown, ctx: ErrorContext = {}): ErrorCopy {
  return describeError(errorCode(err), errorMessage(err), ctx);
}

// providerCodeDetail shows the provider's own error code that Go appends to the message
// ("...; provider code: X, parameter: Y"). Go keeps only identifier-like tokens there.
function providerCodeDetail(goMessage: string): { detail?: string } {
  const i = goMessage.indexOf("provider code: ");
  return i >= 0 ? { detail: `Provider ${goMessage.slice(i + "provider ".length)}.` } : {};
}
