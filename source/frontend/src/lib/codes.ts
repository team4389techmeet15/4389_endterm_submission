// Plain copy for the codes that Go and the wallet bridge page send to this window.
// test/codes.test.mjs reads the Go and bridge page sources and fails when one of their
// codes has no row here.

// The warning codes that Go puts in a payment proposal, with Go's own text
// (paylinkWarningText, safetyWarningText and ensWarningText in internal/app). The review
// card gets the same text from Go.
export const PROPOSAL_WARNING_TEXT: Readonly<Record<string, string>> = {
  link_chain_assumed: "This payment link names no network, so it is read as the active network.",
  link_fee_ignored: "This payment link sets network fees. The app ignores them, and your wallet sets the fee.",
  ens_not_reverse: "This name's address does not name it back as its primary name. Check the address with the recipient.",
  first_recipient: "First payment to this address from this account. Check the address with the recipient before you approve.",
};

// Any other proposal warning holds words of the request that the intent layer could not
// place. The user typed them, so they show as they are.
export function proposalWarningText(warning: string): string {
  return PROPOSAL_WARNING_TEXT[warning] ?? warning;
}

const PAGE_REFUSED =
  "The browser page found that the request did not match what you reviewed, so it did not ask your wallet. Nothing was sent.";
const WALLET_FAILED = "Your wallet reported an error, so the request did not finish. Check the wallet, then try again.";
const STATUS_UNKNOWN = "Your wallet took the batch, but its status is unknown. Check the wallet's activity before you try again.";
const BATCH_FAILED = "Your wallet reports that the batch failed. Check the wallet's activity to see whether part of it went through.";
const BATCH_UNREADABLE = "Access Layer could not read your wallet's answer about the batch. Check the wallet's activity before you try again.";

// What the wallet page says when the bridge page reports an error for a wallet
// operation. The bridge page reports a rejection, an unknown network, a missing wallet
// and a wallet without atomic batches with their own status, which have their own banners.
export const WALLET_ERROR_TEXT: Readonly<Record<string, string>> = {
  // The page's own check refused the request before any wallet request.
  invalid_session_payload: PAGE_REFUSED,
  invalid_expected_signer: PAGE_REFUSED,
  payload_summary_mismatch: PAGE_REFUSED,
  calldata_not_canonical: PAGE_REFUSED,
  payload_view_mismatch: PAGE_REFUSED,
  proceeds_not_sender: PAGE_REFUSED,
  invalid_call_view: PAGE_REFUSED,
  invalid_gas_hint: PAGE_REFUSED,
  token_decimals_mismatch: PAGE_REFUSED,
  approval_not_paired: PAGE_REFUSED,
  disable_target_mismatch: PAGE_REFUSED,
  disable_value_nonzero: PAGE_REFUSED,
  delegator_not_sender: PAGE_REFUSED,
  invalid_grant_terms: PAGE_REFUSED,
  unsupported_kind: PAGE_REFUSED,
  role_not_pinned: PAGE_REFUSED,
  // The check of the connected wallet, just before the wallet request.
  no_accounts: "Your wallet shared no account. Unlock it and connect again, then try again. Nothing was sent.",
  signer_mismatch: "Your wallet is on another account. Switch to the account you reviewed, then try again. Nothing was sent.",
  chain_mismatch: "Your wallet is on another network. Switch to the network you reviewed, then try again. Nothing was sent.",
  // The wallet request itself.
  sign_error: WALLET_FAILED,
  batch_error: WALLET_FAILED,
  grant_error: WALLET_FAILED,
  provider_error: WALLET_FAILED,
  switch_error: WALLET_FAILED,
  invalid_tx_hash: "Your wallet answered with a transaction hash that is not valid. Check the wallet's activity before you try again.",
  invalid_grant_json: "Access Layer could not read your wallet's answer to the permission request. Check the wallet's permissions before you try again.",
  invalid_batch_call_id: "Your wallet did not say which batch it took. Check the wallet's activity before you try again.",
  // After the wallet took a batch.
  batch_timeout: STATUS_UNKNOWN,
  batch_status_unknown: STATUS_UNKNOWN,
  batch_failed: BATCH_FAILED,
  invalid_batch_status: BATCH_UNREADABLE,
  missing_batch_tx_hash: BATCH_UNREADABLE,
  // Go's answer to the page.
  invalid_wallet_response: "Access Layer refused the address or network that your wallet reported, so nothing was saved.",
  wallet_save_failed: "Your wallet answered, but Access Layer could not save the answer. Check the wallet's activity before you try again.",
  // A Railgun private wallet operation in the bridge page (DA-52).
  railgun_bad_session: PAGE_REFUSED,
  railgun_bad_amount: PAGE_REFUSED,
  railgun_bad_token: PAGE_REFUSED,
  railgun_bad_transfer: PAGE_REFUSED,
  railgun_unknown_action: PAGE_REFUSED,
  railgun_unknown_command: PAGE_REFUSED,
  railgun_load_failed: "The private wallet engine did not load in the browser page. Close the tab and try again. Nothing was sent.",
  railgun_sync_incomplete: "The private wallet sync stopped before it finished. Sync again: it continues where it stopped.",
  railgun_proof_failed: "The private transfer proof could not be built. Check the Proof of Innocence and indexer settings, then try again. Nothing was sent.",
  railgun_review_declined: "Access Layer did not approve the private wallet transaction, so the page did not ask your wallet. Nothing was sent.",
  railgun_tx_reverted: "The private wallet transaction failed on chain. Check the wallet's activity, then sync the private wallet.",
  railgun_failed: "The private wallet operation did not finish. Try again.",
  user_rejected: "You declined the request in your wallet. Nothing was sent.",
};

export function walletErrorText(code: string | undefined): string {
  if (code === undefined) {
    return WALLET_FAILED;
  }
  const text = WALLET_ERROR_TEXT[code];
  if (text !== undefined) {
    return text;
  }
  // A failed status of wallet_getCallsStatus, such as 500 for a batch that reverted.
  if (/^batch_status_\d+$/.test(code)) {
    return BATCH_FAILED;
  }
  // Any other code is the wallet's own numeric error code.
  return WALLET_FAILED;
}
