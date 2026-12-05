// Package permission implements the pure, side-effect-free payment authorization
// policy evaluator for manual single transfers, EIP-7702 atomic batches, and
// MetaMask Delegation Framework v1.3.0 delegated grants.
package permission

import (
	"slices"
	"strings"
	"time"

	"accesslayer/internal/chain"
	"accesslayer/internal/core"
)

// Mode identifies the requested execution path for a prepared payment.
type Mode string

const (
	Manual      Mode = "manual"
	ManualBatch Mode = "manual_batch"
	Delegated   Mode = "delegated"
)

// Outcome is the policy verdict returned by Evaluate.
type Outcome string

const (
	Denied              Outcome = "denied"
	NeedsWalletApproval Outcome = "needs_wallet_approval"
	NeedsBatchApproval  Outcome = "needs_batch_approval"
	GrantEligible       Outcome = "grant_eligible"
)

// Reason classifies why Evaluate returned Denied.
type Reason string

const (
	InvalidPreparation  Reason = "INVALID_PREPARATION"
	IntentUnmatched     Reason = "INTENT_UNMATCHED"
	IntentNotExact      Reason = "INTENT_NOT_EXACT"
	SimulationFailed    Reason = "SIMULATION_FAILED"
	RiskUnconfirmed     Reason = "RISK_UNCONFIRMED"
	ContactChanged      Reason = "CONTACT_CHANGED"
	ModeUnavailable     Reason = "MODE_UNAVAILABLE"
	AccountMismatch     Reason = "ACCOUNT_MISMATCH"
	SignerMismatch      Reason = "SIGNER_MISMATCH"
	ChainMismatch       Reason = "CHAIN_MISMATCH"
	AssetMismatch       Reason = "ASSET_MISMATCH"
	BatchInvalid        Reason = "BATCH_INVALID"
	GrantMissing        Reason = "GRANT_MISSING"
	GrantInactive       Reason = "GRANT_INACTIVE"
	GrantNotOnchain     Reason = "GRANT_NOT_ONCHAIN"
	GrantStale          Reason = "GRANT_STALE"
	GrantNotStarted     Reason = "GRANT_NOT_STARTED"
	GrantExpired        Reason = "GRANT_EXPIRED"
	GrantLimitExceeded  Reason = "GRANT_LIMIT_EXCEEDED"
	RecipientRestricted Reason = "RECIPIENT_RESTRICTED"
)

const (
	// MinBatchMembers and MaxBatchMembers bound EIP-7702 atomic batches (DT-38).
	MinBatchMembers = 2
	MaxBatchMembers = 10

	// maxGrantAge bounds how old an on-chain grant verification snapshot may be.
	maxGrantAge = 30 * time.Second
)

// Wallet describes the currently connected browser wallet observation.
type Wallet struct {
	Connected bool
	Account   core.Address
	ChainID   core.ChainID
}

// Grant describes a verified MetaMask Delegation Framework v1.3.0 grant snapshot.
type Grant struct {
	ID             string
	Active         bool
	Onchain        bool
	Account        core.Address
	ChainID        core.ChainID
	Asset          string
	Token          core.Address
	SessionSigner  core.Address
	Recipients     []core.Address
	PerPayment     core.Units
	PerTransaction core.Units
	Remaining      core.Units
	Start          time.Time
	Expiry         time.Time
	CheckedAt      time.Time
	BlockNumber    uint64
}

// BatchMember describes one constituent manual record in an EIP-7702 atomic batch.
type BatchMember struct {
	RecordID         string
	Revision         uint64
	Payment          chain.Payment
	PayloadHash      [32]byte
	RiskHash         [32]byte
	IntentMatched    bool
	RiskConfirmed    bool
	ContactUnchanged bool
	ManualOnly       bool
}

// Input holds all verified facts required by Evaluate and Decision.Matches.
type Input struct {
	Mode               Mode
	Payment            chain.Payment
	RecordID           string
	Revision           uint64
	PayloadHash        [32]byte
	RiskHash           [32]byte
	BatchID            string
	IntentMatched      bool
	IntentExactTier    bool
	SimulationPassed   bool
	RiskConfirmed      bool
	ContactUnchanged   bool
	Now                time.Time
	LocalSessionSigner core.Address
	Wallet             *Wallet
	Grant              *Grant
	BatchMembers       []BatchMember
}

// Binding cryptographically ties an authorization decision to one exact prepared
// record revision, payload, risk summary, mode, and optional batch.
type Binding struct {
	RecordID    string
	Revision    uint64
	PayloadHash [32]byte
	RiskHash    [32]byte
	Mode        Mode
	BatchID     string
	Payment     chain.Payment
}

// Decision is the immutable result of Evaluate.
type Decision struct {
	Outcome Outcome
	Reason  Reason
	Binding Binding
}

// Evaluate checks a prepared payment against the selected execution mode and all
// mandatory safety guards (intent, simulation, risk confirmation, contact immutability).
func Evaluate(input Input) Decision {
	if !validPreparation(input) {
		return deny(InvalidPreparation)
	}
	if !input.IntentMatched {
		return deny(IntentUnmatched)
	}
	if !input.SimulationPassed {
		return deny(SimulationFailed)
	}
	if !input.RiskConfirmed {
		return deny(RiskUnconfirmed)
	}
	if !input.ContactUnchanged {
		return deny(ContactChanged)
	}

	var decision Decision
	switch input.Mode {
	case Manual:
		if input.BatchID != "" {
			return deny(BatchInvalid)
		}
		decision = evaluateManual(input.Payment, input.Wallet)
	case ManualBatch:
		decision = evaluateManualBatch(input)
	case Delegated:
		if input.BatchID != "" {
			return deny(BatchInvalid)
		}
		decision = evaluateDelegated(input)
	default:
		return deny(ModeUnavailable)
	}

	if decision.Outcome != Denied {
		decision.Binding = Binding{
			RecordID:    input.RecordID,
			Revision:    input.Revision,
			PayloadHash: input.PayloadHash,
			RiskHash:    input.RiskHash,
			Mode:        input.Mode,
			BatchID:     input.BatchID,
			Payment:     input.Payment,
		}
	}
	return decision
}

// Matches strictly verifies that a positive Decision still binds the exact
// (RecordID, Revision, PayloadHash, RiskHash, Mode, BatchID, Payment) tuple
// and that all runtime safety guards remain satisfied.
func (d Decision) Matches(input Input) bool {
	if d.Reason != "" {
		return false
	}
	if !validPreparation(input) || !input.IntentMatched || !input.SimulationPassed ||
		!input.RiskConfirmed || !input.ContactUnchanged {
		return false
	}
	switch input.Mode {
	case Manual:
		if d.Outcome != NeedsWalletApproval || input.BatchID != "" {
			return false
		}
	case ManualBatch:
		if d.Outcome != NeedsBatchApproval || input.BatchID == "" {
			return false
		}
	case Delegated:
		if d.Outcome != GrantEligible || input.BatchID != "" || !input.IntentExactTier {
			return false
		}
	default:
		return false
	}
	return d.Binding == Binding{
		RecordID:    input.RecordID,
		Revision:    input.Revision,
		PayloadHash: input.PayloadHash,
		RiskHash:    input.RiskHash,
		Mode:        input.Mode,
		BatchID:     input.BatchID,
		Payment:     input.Payment,
	}
}

func validPreparation(input Input) bool {
	return input.RecordID != "" &&
		input.Revision > 0 &&
		input.PayloadHash != ([32]byte{}) &&
		input.RiskHash != ([32]byte{}) &&
		!input.Now.IsZero() &&
		validPayment(input.Payment)
}

func validPayment(payment chain.Payment) bool {
	if err := payment.ChainID.Validate(); err != nil {
		return false
	}
	if payment.From.IsZero() || payment.To.IsZero() || payment.From == payment.To {
		return false
	}
	if payment.Asset == "" || payment.Amount.IsZero() {
		return false
	}
	if strings.EqualFold(payment.Asset, "ETH") {
		return payment.Token.IsZero()
	}
	return !payment.Token.IsZero()
}

func evaluateManual(payment chain.Payment, wallet *Wallet) Decision {
	if wallet == nil || !wallet.Connected {
		return deny(ModeUnavailable)
	}
	if wallet.Account != payment.From {
		return deny(AccountMismatch)
	}
	if wallet.ChainID != payment.ChainID {
		return deny(ChainMismatch)
	}
	return Decision{Outcome: NeedsWalletApproval}
}

func evaluateManualBatch(input Input) Decision {
	if input.BatchID == "" {
		return deny(BatchInvalid)
	}
	if len(input.BatchMembers) < MinBatchMembers || len(input.BatchMembers) > MaxBatchMembers {
		return deny(BatchInvalid)
	}
	if w := evaluateManual(input.Payment, input.Wallet); w.Outcome == Denied {
		return w
	}

	seen := make(map[string]struct{}, len(input.BatchMembers))
	foundSelf := false
	for _, m := range input.BatchMembers {
		if m.RecordID == "" || m.Revision == 0 || m.PayloadHash == ([32]byte{}) || m.RiskHash == ([32]byte{}) {
			return deny(BatchInvalid)
		}
		if !m.ManualOnly {
			return deny(BatchInvalid)
		}
		if _, dup := seen[m.RecordID]; dup {
			return deny(BatchInvalid)
		}
		seen[m.RecordID] = struct{}{}

		if !validPayment(m.Payment) {
			return deny(BatchInvalid)
		}
		if m.Payment.From != input.Payment.From {
			return deny(AccountMismatch)
		}
		if m.Payment.ChainID != input.Payment.ChainID {
			return deny(ChainMismatch)
		}
		if !m.IntentMatched {
			return deny(IntentUnmatched)
		}
		if !m.RiskConfirmed {
			return deny(RiskUnconfirmed)
		}
		if !m.ContactUnchanged {
			return deny(ContactChanged)
		}
		if m.RecordID == input.RecordID && m.Revision == input.Revision {
			foundSelf = true
		}
	}
	if !foundSelf {
		return deny(BatchInvalid)
	}
	return Decision{Outcome: NeedsBatchApproval}
}

func evaluateDelegated(input Input) Decision {
	if !input.IntentExactTier {
		return deny(IntentNotExact)
	}
	grant := input.Grant
	if grant == nil {
		return deny(GrantMissing)
	}
	if !grant.Active || grant.ID == "" || grant.BlockNumber == 0 {
		return deny(GrantInactive)
	}
	if !grant.Onchain {
		return deny(GrantNotOnchain)
	}
	if grant.SessionSigner.IsZero() || input.LocalSessionSigner.IsZero() || grant.SessionSigner != input.LocalSessionSigner {
		return deny(SignerMismatch)
	}
	if grant.Account != input.Payment.From {
		return deny(AccountMismatch)
	}
	if grant.ChainID != input.Payment.ChainID {
		return deny(ChainMismatch)
	}
	if !sameAsset(grant.Asset, grant.Token, input.Payment) {
		return deny(AssetMismatch)
	}
	if grant.CheckedAt.IsZero() || grant.CheckedAt.After(input.Now) || input.Now.Sub(grant.CheckedAt) > maxGrantAge {
		return deny(GrantStale)
	}
	if grant.Start.IsZero() || grant.Expiry.IsZero() || !grant.Start.Before(grant.Expiry) {
		return deny(GrantInactive)
	}
	if input.Now.Before(grant.Start) {
		return deny(GrantNotStarted)
	}
	if !input.Now.Before(grant.Expiry) {
		return deny(GrantExpired)
	}
	if len(grant.Recipients) == 0 || !slices.Contains(grant.Recipients, input.Payment.To) {
		return deny(RecipientRestricted)
	}
	if grant.PerPayment.IsZero() || grant.PerTransaction.IsZero() {
		return deny(GrantLimitExceeded)
	}
	if grant.PerTransaction.Cmp(grant.PerPayment) > 0 {
		return deny(GrantLimitExceeded)
	}
	if input.Payment.Amount.Cmp(grant.PerTransaction) > 0 {
		return deny(GrantLimitExceeded)
	}
	if grant.Remaining.Cmp(input.Payment.Amount) < 0 {
		return deny(GrantLimitExceeded)
	}
	return Decision{Outcome: GrantEligible}
}

func sameAsset(symbol string, token core.Address, payment chain.Payment) bool {
	return strings.EqualFold(symbol, payment.Asset) && token == payment.Token
}

func deny(reason Reason) Decision {
	return Decision{Outcome: Denied, Reason: reason}
}
