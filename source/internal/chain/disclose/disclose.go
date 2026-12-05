// Package disclose reports what a transaction or delegated redemption makes
// permanently public on-chain and which external observers see it before or
// during broadcast. It is pure and has zero network or storage dependencies.
package disclose

import "accesslayer/internal/core"

// Field names one fact made permanently public on-chain by an execution.
type Field string

const (
	Sender            Field = "sender"
	Recipient         Field = "recipient"
	Amount            Field = "amount"
	Fee               Field = "fee"
	Time              Field = "time"
	TokenContract     Field = "token_contract"
	TransferEvent     Field = "transfer_event"
	ETHTransferLog    Field = "eth_transfer_log"
	Link              Field = "accounts_linked"
	DelegatorUpgraded Field = "delegator_upgraded"
	SessionDelegate   Field = "session_delegate"
)

// Payment describes the privacy-relevant characteristics of an ETH transfer,
// ERC-20 transfer, EIP-7702 atomic batch, or delegated grant redemption.
type Payment struct {
	// Native is true for a single native ETH transfer; false for a single ERC-20 transfer.
	Native bool
	// Amsterdam is true on chains that emit EIP-7708 ETH transfer logs.
	Amsterdam bool
	// Batch is true for an EIP-7702 / ERC-7821 atomic batch of multiple transfers.
	Batch bool
	// HasNative marks that a batch or delegated execution includes at least one ETH leg.
	HasNative bool
	// HasERC20 marks that a batch or delegated execution includes at least one ERC-20 leg.
	HasERC20 bool
	// Delegated is true when executed by a session delegate via MetaMask Delegation Framework.
	Delegated bool
	// DelegatorUpgraded is true when an EIP-7702 delegation authorization / upgraded EOA is exposed.
	DelegatorUpgraded bool
}

// Public returns the deterministic ordered set of facts that become permanently
// public on-chain for p.
func Public(p Payment) []Field {
	hasNative := p.HasNative
	hasERC20 := p.HasERC20
	if !p.Batch {
		if p.Native {
			hasNative = true
		} else {
			hasERC20 = true
		}
	} else {
		if p.Native {
			hasNative = true
		}
	}

	out := []Field{Sender, Recipient, Amount, Fee, Time}
	if hasERC20 {
		out = append(out, TokenContract, TransferEvent)
	}
	if hasNative && p.Amsterdam {
		out = append(out, ETHTransferLog)
	}
	if p.DelegatorUpgraded {
		out = append(out, DelegatorUpgraded)
	}
	if p.Delegated {
		out = append(out, SessionDelegate)
	}
	return append(out, Link)
}

// PublicBatch computes the public disclosure fields for an EIP-7702 atomic batch
// over legs. Because EIP-7702 batches run on an upgraded EOA, DelegatorUpgraded
// is included whenever delegatorUpgraded is true.
func PublicBatch(legs []Payment, amsterdam, delegatorUpgraded bool) []Field {
	var hasNative, hasERC20 bool
	for _, leg := range legs {
		if leg.Native || leg.HasNative {
			hasNative = true
		}
		if !leg.Native || leg.HasERC20 {
			hasERC20 = true
		}
	}
	return Public(Payment{
		Batch:             true,
		Amsterdam:         amsterdam,
		HasNative:         hasNative,
		HasERC20:          hasERC20,
		DelegatorUpgraded: delegatorUpgraded,
	})
}

// PublicRedemption computes the public disclosure fields for a single or batched
// MetaMask Delegation Framework grant redemption submitted by a session delegate.
func PublicRedemption(legs []Payment, amsterdam, delegatorUpgraded bool) []Field {
	var hasNative, hasERC20 bool
	for _, leg := range legs {
		if leg.Native || leg.HasNative {
			hasNative = true
		}
		if !leg.Native || leg.HasERC20 {
			hasERC20 = true
		}
	}
	return Public(Payment{
		Batch:             true,
		Amsterdam:         amsterdam,
		HasNative:         hasNative,
		HasERC20:          hasERC20,
		Delegated:         true,
		DelegatorUpgraded: delegatorUpgraded,
	})
}

// Observer identifies an off-chain party that learns about a payment before or
// apart from the public blockchain.
type Observer string

const (
	ProfileRPC             Observer = "profile_rpc_unsigned"
	WalletRPC              Observer = "wallet_rpc_signed"
	BroadcastRPC           Observer = "broadcast_rpc_signed"
	MetaMaskBalanceChanges Observer = "metamask_balance_changes_if_on"
	MetaMaskSecurityAlerts Observer = "metamask_security_alerts_if_on"
)

// Observers returns the off-chain observers for a wallet-signed transaction on chainID.
func Observers(chainID core.ChainID) []Observer {
	out := []Observer{ProfileRPC, WalletRPC}
	if chainID != core.Anvil {
		out = append(out, MetaMaskBalanceChanges)
	}
	return append(out, MetaMaskSecurityAlerts)
}

// RedemptionObservers returns the off-chain observers for a locally signed
// delegated grant redemption broadcast directly over a PurposeBroadcast endpoint.
func RedemptionObservers() []Observer {
	return []Observer{ProfileRPC, BroadcastRPC}
}
