// Package thread coordinates per-conversation privacy screening, handle vault
// state, explicit UI promotion, execution-time decryption (Resolver), and atomic
// SQLite persistence behind one per-conversation mutex with snapshot/restore
// rollback on any failure.
package thread

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"accesslayer/internal/core"
	"accesslayer/internal/privacy/screen"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
)

// PrivacyMode explicitly governs screening, amount hiding, and chain-read redaction
// instead of ad-hoc hosted boolean checks.
type PrivacyMode string

const (
	// ModeHostedStrict applies to remote or remote-forwarding model endpoints:
	// privacy layer ON (PII detector on, typed/chain/balance [AMT_N] masking, no block numbers).
	ModeHostedStrict PrivacyMode = "hosted_strict"
	// ModeLocalStandard is the loopback default with the privacy layer OFF:
	// R4 secret hard-block + Trusted/External provenance isolation, exact amounts, block numbers allowed.
	ModeLocalStandard PrivacyMode = "local_standard"
	// ModeLocalStrict is loopback with the privacy layer ON: identical redaction contract to
	// ModeHostedStrict (PII detector on, typed/chain/balance [AMT_N] masking, no block numbers).
	ModeLocalStrict PrivacyMode = "local_strict"
)

// DeterminePrivacyMode derives the active PrivacyMode from destination locality and user settings.
func DeterminePrivacyMode(isRemoteOrForwarding, localChatsStrict bool) PrivacyMode {
	if isRemoteOrForwarding {
		return ModeHostedStrict
	}
	if localChatsStrict {
		return ModeLocalStrict
	}
	return ModeLocalStandard
}

// Valid reports whether m is a recognized PrivacyMode.
func (m PrivacyMode) Valid() bool {
	return m == ModeHostedStrict || m == ModeLocalStandard || m == ModeLocalStrict
}

// IsHosted reports whether outputs may leave the user's machine to a remote model provider.
func (m PrivacyMode) IsHosted() bool { return m == ModeHostedStrict }

// UsesDetector reports whether the local PII detector pass runs on user and private external text.
func (m PrivacyMode) UsesDetector() bool { return m == ModeHostedStrict || m == ModeLocalStrict }

// MasksAmounts reports whether typed, chain, and balance amounts are hidden behind [AMT_N] handles.
// When the privacy layer is ON (hosted or local strict), amounts are always redacted identically.
func (m PrivacyMode) MasksAmounts() bool { return m == ModeHostedStrict || m == ModeLocalStrict }

// OmitsBlockNumber reports whether chain read results omit block numbers to prevent re-identification.
func (m PrivacyMode) OmitsBlockNumber() bool { return m == ModeHostedStrict || m == ModeLocalStrict }

// RoundsBalances is retained for compatibility; balance digits are no longer sent when amounts are masked.
func (m PrivacyMode) RoundsBalances() bool { return false }

// ErrNilStore is returned when Open is called without a Store.
var ErrNilStore = errors.New("thread: store is required")

var (
	// ErrDetectorUnavailable is returned when detection is required and no detector is set.
	ErrDetectorUnavailable = errors.New("thread: local privacy detector is unavailable")
	// ErrDetectorFailed is returned when the detector fails or proposes an invalid span.
	// The text being screened is released to no one.
	ErrDetectorFailed = errors.New("thread: local privacy detector failed")
)

// Detector proposes private spans in already screened texts. It returns one span list
// per text, with byte offsets into that text.
type Detector interface {
	Detect(ctx context.Context, texts []string) ([][]screen.Detection, error)
}

// Config configures a per-conversation Coordinator.
type Config struct {
	// Mode selects the explicit PrivacyMode for this conversation coordinator.
	// When empty, it is inferred from TypedAmounts / RequireDetector for backward compatibility.
	Mode PrivacyMode
	// Clock optionally supplies wall-clock timestamps (defaults to time.Now).
	Clock func() time.Time
	// ExcludedAddresses lists token registry contract addresses that stay out of the vault.
	ExcludedAddresses []core.Address
	// KnownAddress optionally supplements vault-tracked addresses for private-key checks.
	KnownAddress func(core.Address) bool
	// ExtraSecrets optionally returns configured credential literals: user text containing one
	// is blocked, and external or model text has them scrubbed.
	ExtraSecrets func() []string
	// Contacts optionally supplies saved address-book contacts for lookalike checks during PromoteExternal.
	Contacts func(ctx context.Context) ([]vault.Contact, error)
	// Detector optionally finds private mentions in screened free text. It runs only after
	// the deterministic screen, so it never sees a secret or a raw address.
	Detector Detector
	// RequireDetector makes user and private external screening calls fail with
	// ErrDetectorUnavailable when Detector is nil, so no text leaves without detection.
	RequireDetector bool
	// Policy is the app-side rule set applied to detector spans.
	Policy screen.DetectionPolicy
	// SavedLabels optionally returns saved contact labels with their contact IDs, addresses,
	// and Global Vault EntityIDs. In user-authored text every unique match is masked directly
	// as [CONTACT_N] (and ambiguous mentions are reported in UserResult.AmbiguousLabels).
	SavedLabels func(ctx context.Context) ([]screen.SavedLabel, error)
	// LabelChoices holds the user's answers, in Go, to which saved contact an ambiguous
	// mention means: vault.NormalizeAlias of the mention to a contact ID, or "" for someone
	// else. Choosing a candidate emits [CONTACT_N]; choosing "" emits [PERSON_N].
	LabelChoices map[string]string
	// TypedAmounts optionally finds the typed amounts of screened user text, with their
	// bindings. After the label and detector pass, ScreenNewUserTurn records each in the vault
	// in every mode, and replaces its digits with the trusted [AMT_N] handle only when the
	// mode masks amounts. In a mode without masking an amount the vault cannot keep is left
	// out, and each new record is marked as held for its bindings only, so it does not change
	// the outbound checks (GuardedEntries). Nil records nothing.
	TypedAmounts func(text string) []screen.TypedAmount
	// RememberedAmount optionally binds one bare number of screened user text to the payment
	// asset memory gives (DA-125, Proposed) when TypedAmounts finds none. payeeAddress gives
	// the address behind a [CONTACT_N] or [ADDR_N] handle of the text, so the asset follows the
	// same handles that the model sees. Only a mode that masks amounts asks it, and the vault
	// records the amount with no asset: UserResult names the asset for this turn only. Nil
	// binds nothing.
	RememberedAmount func(text string, payeeAddress func(handle string) (string, bool)) (screen.TypedAmount, bool)
	// KnownName optionally reports whether a [NAME_N] handle names an ENS name of this
	// conversation, so a model reply may keep it.
	KnownName func(handle string) bool
	// HostVerdict optionally reports what the URL gate says of a host. A reply that names a
	// flagged host shows it disguised with a note.
	HostVerdict func(host string) HostVerdict
}

// HostVerdict is the URL gate's view of a host that a reply names: Site is false when the
// name has no public suffix, as Solidity's msg.sender or block.timestamp, so it is no site.
type HostVerdict struct {
	Site, Trusted, Flagged bool
}

// Coordinator guards one conversation's vault, screening pipeline, and persisted
// vault_entries state behind a per-conversation mutex.
type Coordinator struct {
	mu             sync.Mutex
	conversationID string
	store          *store.Store
	vault          *vault.Vault
	cfg            Config
	mode           PrivacyMode
	// outsideHosts are the sites that outside text (pages, documents, search results, pasted
	// text) named, true when one mention was disguised as in "site[.]example"; userHosts are
	// the sites the user's own typed messages named. Both hold hosts in lower case and are
	// persisted in conversation_hosts so they survive across turns and restarts.
	outsideHosts map[string]bool
	userHosts    map[string]bool
	// walletChanged says the last wallet bind moved [MY_WALLET] to another address than the
	// conversation had bound before: the user switched accounts since an earlier turn.
	walletChanged bool
}

// WalletChanged reports whether this turn's wallet bind moved [MY_WALLET] to a different
// account than earlier turns of the conversation used. The handle stays [MY_WALLET], so
// without this a model cannot tell that earlier results were for another account.
func (c *Coordinator) WalletChanged() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.walletChanged
}

// Open hydrates a conversation's persisted vault state from SQLite and returns
// a thread-safe Coordinator ready to screen turns and persist handle state.
func Open(ctx context.Context, st *store.Store, conversationID string, cfg Config) (*Coordinator, error) {
	if st == nil {
		return nil, ErrNilStore
	}
	if conversationID == "" {
		return nil, vault.ErrInvalidConversationID
	}
	if ctx == nil {
		ctx = context.Background()
	}

	nextSeq, rows, err := st.LoadVaultEntries(ctx, conversationID)
	if err != nil {
		return nil, fmt.Errorf("thread: load vault entries: %w", err)
	}
	entries := make([]vault.Entry, 0, len(rows))
	for _, r := range rows {
		entries = append(entries, vault.Entry{
			SeqNum:         r.SeqNum,
			Handle:         r.Handle,
			TrustClass:     vault.TrustClass(r.TrustClass),
			Kind:           vault.Kind(r.Kind),
			CanonicalValue: r.CanonicalValue,
			DisplayLabel:   r.DisplayLabel,
			EntityID:       vault.EntityID(r.EntityID),
			SourceOrigin:   vault.SourceOrigin(r.SourceOrigin),
			AmountMeta:     r.AmountMeta,
			TurnSeq:        r.TurnSeq,
			ContactID:      r.ContactID,
			CreatedAtMs:    r.CreatedAtMs,
		})
	}
	v, err := vault.Load(conversationID, nextSeq, entries)
	if err != nil {
		return nil, fmt.Errorf("thread: hydrate vault: %w", err)
	}
	if len(cfg.ExcludedAddresses) > 0 {
		v.ExcludeAddresses(cfg.ExcludedAddresses...)
	}

	mode := cfg.Mode
	if !mode.Valid() {
		switch {
		case cfg.TypedAmounts != nil:
			mode = ModeHostedStrict
		case cfg.RequireDetector:
			mode = ModeLocalStrict
		default:
			mode = ModeLocalStandard
		}
	}

	userHosts, outsideHosts, err := st.LoadConversationHosts(ctx, conversationID)
	if err != nil {
		return nil, fmt.Errorf("thread: load conversation hosts: %w", err)
	}

	return &Coordinator{
		conversationID: conversationID,
		store:          st,
		vault:          v,
		cfg:            cfg,
		mode:           mode,
		outsideHosts:   outsideHosts,
		userHosts:      userHosts,
	}, nil
}

// ConversationID returns the conversation identifier owned by this Coordinator.
func (c *Coordinator) ConversationID() string {
	return c.conversationID
}

// Mode returns the active PrivacyMode of this Coordinator.
func (c *Coordinator) Mode() PrivacyMode {
	return c.mode
}

// BindWallet binds or updates [MY_WALLET] for the conversation and persists it atomically.
func (c *Coordinator) BindWallet(ctx context.Context, addr core.Address, turnSeq int) (vault.TrustedRef, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	var entityID vault.EntityID
	if ent, err := c.store.SyncWalletEntity(ctx, addr, c.nowMs()); err == nil && ent.Kind == store.GlobalKindWallet {
		entityID = vault.EntityID(ent.ID)
	}

	snap := c.vault.Snapshot()
	prev, had := c.vault.WalletAddress()
	ref, err := c.vault.BindWalletEntity(addr, entityID, vault.OriginUser, turnSeq, c.nowMs())
	if err != nil {
		return vault.TrustedRef{}, err
	}
	if err := c.persistVaultLocked(ctx); err != nil {
		_ = c.vault.Restore(snap)
		return vault.TrustedRef{}, err
	}
	c.walletChanged = had && prev != addr
	return ref, nil
}

// RegisterTrustedContact registers a saved address-book contact in the vault and persists it.
func (c *Coordinator) RegisterTrustedContact(ctx context.Context, addr core.Address, contactID string, turnSeq int) (vault.TrustedRef, error) {
	return c.RegisterContactEntity(ctx, addr, contactID, "", "", vault.OriginContactBook, turnSeq)
}

// RegisterContactEntity registers a saved contact linked to Global Vault metadata and persists it.
func (c *Coordinator) RegisterContactEntity(ctx context.Context, addr core.Address, contactID string, entityID vault.EntityID, displayLabel string, origin vault.SourceOrigin, turnSeq int) (vault.TrustedRef, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	if entityID == "" {
		if ent, err := c.store.GetGlobalEntityByAddress(ctx, addr.Checksum()); err == nil && ent.Kind == store.GlobalKindContact {
			entityID = vault.EntityID(ent.ID)
			if displayLabel == "" {
				displayLabel = ent.Label
			}
		}
	}

	snap := c.vault.Snapshot()
	ref, err := c.vault.RegisterContactEntity(addr, contactID, entityID, displayLabel, origin, turnSeq, c.nowMs())
	if err != nil {
		return vault.TrustedRef{}, err
	}
	if err := c.persistVaultLocked(ctx); err != nil {
		_ = c.vault.Restore(snap)
		return vault.TrustedRef{}, err
	}
	return ref, nil
}

// RegisterENSName registers a user-typed normalized .eth ENS name as [NAME_N] and persists it.
func (c *Coordinator) RegisterENSName(ctx context.Context, turnSeq int, name string) (vault.TrustedRef, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	snap := c.vault.Snapshot()
	ref, err := c.vault.RegisterENSName(name, turnSeq, c.nowMs())
	if err != nil {
		return vault.TrustedRef{}, err
	}
	if err := c.persistChangedLocked(ctx, snap); err != nil {
		_ = c.vault.Restore(snap)
		return vault.TrustedRef{}, err
	}
	return ref, nil
}

// RegisterStandingAmount projects/registers a standing Global Vault amount (ent_a*) as a
// trusted [AMT_N] handle in this session and persists it.
func (c *Coordinator) RegisterStandingAmount(ctx context.Context, turnSeq int, display string, entityID vault.EntityID, displayLabel string, meta vault.AmountMeta, origin vault.SourceOrigin) (vault.TrustedRef, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	snap := c.vault.Snapshot()
	ref, err := c.vault.RegisterStandingAmount(display, entityID, displayLabel, meta, origin, turnSeq, c.nowMs())
	if err != nil {
		return vault.TrustedRef{}, err
	}
	if err := c.persistChangedLocked(ctx, snap); err != nil {
		_ = c.vault.Restore(snap)
		return vault.TrustedRef{}, err
	}
	return ref, nil
}

// RegisterDerivedAmount registers a symbolic calculator derived [AMT_N] handle and persists it.
func (c *Coordinator) RegisterDerivedAmount(ctx context.Context, turnSeq int, display string, meta vault.AmountMeta) (vault.DerivedAmountRef, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	snap := c.vault.Snapshot()
	ref, err := c.vault.RegisterDerivedAmount(display, meta, turnSeq, c.nowMs())
	if err != nil {
		return vault.DerivedAmountRef{}, err
	}
	if err := c.persistVaultLocked(ctx); err != nil {
		_ = c.vault.Restore(snap)
		return vault.DerivedAmountRef{}, err
	}
	return ref, nil
}

// LookupDerivedAmountHandle looks up a derived [AMT_N] handle strictly within TrustDerived.
func (c *Coordinator) LookupDerivedAmountHandle(handle string) (vault.DerivedAmountRef, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.vault.LookupDerivedAmountHandle(handle)
}

// ResolveDerivedAmount resolves a compile-time DerivedAmountRef under the coordinator lock.
func (c *Coordinator) ResolveDerivedAmount(ref vault.DerivedAmountRef) (vault.Entry, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.vault.ResolveDerivedAmount(ref)
}

// ProjectEntity loads entityID from global_entities and projects it into this conversation's
// session handle table (wallet -> [MY_WALLET], contact -> [CONTACT_N], standing amount -> [AMT_N]).
func (c *Coordinator) ProjectEntity(ctx context.Context, entityID vault.EntityID, turnSeq int) (vault.TrustedRef, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ge, err := c.store.GetGlobalEntity(ctx, string(entityID))
	if err != nil {
		return vault.TrustedRef{}, err
	}
	contactID := ge.ID
	if ge.Kind == store.GlobalKindContact {
		if contacts, cErr := c.store.ListContacts(ctx); cErr == nil {
			for _, ct := range contacts {
				if ct.Address == ge.CanonicalValue || store.GlobalContactEntityID(ct.ID) == ge.ID {
					contactID = ct.ID
					break
				}
			}
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	snap := c.vault.Snapshot()
	ref, err := c.vault.ProjectEntity(vault.GlobalEntity{
		ID:             vault.EntityID(ge.ID),
		Kind:           string(ge.Kind),
		Label:          ge.Label,
		CanonicalValue: ge.CanonicalValue,
		GenericRole:    ge.GenericRole,
		MetaJSON:       ge.MetaJSON,
		ContactID:      contactID,
	}, turnSeq, c.nowMs())
	if err != nil {
		return vault.TrustedRef{}, err
	}
	if err := c.persistChangedLocked(ctx, snap); err != nil {
		_ = c.vault.Restore(snap)
		return vault.TrustedRef{}, err
	}
	return ref, nil
}

// CanonicalizeForMemory rewrites durable session handles in text into canonical {{ent_*}}
// placeholders for future Global Memory storage, refusing secrets, [EXT_*], aliases, and
// session-only handles without a Global Vault EntityID.
func (c *Coordinator) CanonicalizeForMemory(ctx context.Context, text string) (string, []vault.EntityID, error) {
	if screen.ContainsSecret(text) || screen.ContainsExtraSecret(text, c.getExtraSecrets()) {
		return "", nil, fmt.Errorf("%w: text contains secret material", vault.ErrUntrustedForMemory)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.vault.CanonicalizeForMemory(text)
}

// RegisterUserDeclaredTxHash validates a transaction hash entered in the dedicated
// "Look up transaction" UI field, registers a trusted [TX_N] handle, and persists it.
func (c *Coordinator) RegisterUserDeclaredTxHash(ctx context.Context, turnSeq int, rawHash string) (vault.TrustedRef, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	knownAddr := c.combinedKnownAddressLocked()
	canonical, err := screen.ParseUserDeclaredTxHashWithKnown(rawHash, knownAddr)
	if err != nil {
		return vault.TrustedRef{}, err
	}

	snap := c.vault.Snapshot()
	ref, err := c.vault.RegisterTrustedTx(canonical, turnSeq, c.nowMs())
	if err != nil {
		_ = c.vault.Restore(snap)
		return vault.TrustedRef{}, err
	}
	if err := c.persistVaultLocked(ctx); err != nil {
		_ = c.vault.Restore(snap)
		return vault.TrustedRef{}, err
	}
	return ref, nil
}

// UserTurn holds the options of ScreenNewUserTurn.
type UserTurn struct {
	// Wallet, when not zero, binds [MY_WALLET] in the same snapshot as the screen, so a
	// screen that fails or stops for a contact choice keeps no wallet row either.
	Wallet core.Address
	// AskFirst stops before the detector when an ambiguous mention has no valid answer in
	// Config.LabelChoices, or when a choice names no ambiguous mention of the text.
	AskFirst bool
	// PriorContext is an optional short, already-screened context line from the previous
	// turn (such as the assistant's question) prepended only to the detector input so
	// context-dependent private numbers like "502718" are recognized (F2).
	PriorContext string
	// PastedAddress reports whether an address of the text came from pasted text and is not
	// the saved address of a contact the user's own words name (screen.UserOptions).
	PastedAddress func(core.Address) bool
	// PastedURL reports whether a URL of the text came only from pasted text
	// (screen.UserOptions.PastedURL).
	PastedURL func(string) bool
	// PastedAmount reports whether the digits of a typed amount came only from pasted text
	// (DA-135), so the vault preserves pasted provenance across turns.
	PastedAmount func(string) bool
	// TypedPart and PastedPart, when PastedPart is not empty, split the raw text into what the
	// user typed and what they pasted: sites of the pasted part count as named by outside
	// text, not by the user.
	TypedPart, PastedPart string
}

// ScreenNewUserTurn screens the raw text of a new user message under the per-conversation
// lock. With AskFirst, a text whose ambiguous names the choices do not settle returns only
// UserResult.AmbiguousLabels: the vault rolls back, no detector is called and nothing is
// persisted.
func (c *Coordinator) ScreenNewUserTurn(ctx context.Context, turnSeq int, rawText string, opts UserTurn) (screen.UserResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	snap := c.vault.Snapshot()
	var err error
	if !opts.Wallet.IsZero() {
		var walletEntityID vault.EntityID
		if ent, wErr := c.store.SyncWalletEntity(ctx, opts.Wallet, c.nowMs()); wErr == nil && ent.Kind == store.GlobalKindWallet {
			walletEntityID = vault.EntityID(ent.ID)
		}
		prev, had := c.vault.WalletAddress()
		if _, err = c.vault.BindWalletEntity(opts.Wallet, walletEntityID, vault.OriginUser, turnSeq, c.nowMs()); err == nil {
			c.walletChanged = had && prev != opts.Wallet
		}
	}

	var savedLabels []screen.SavedLabel
	var contactByAddr func(core.Address) (screen.SavedLabel, bool)
	if err == nil && c.cfg.SavedLabels != nil {
		savedLabels, err = c.cfg.SavedLabels(ctx)
		if err == nil && len(savedLabels) > 0 {
			byAddr := make(map[core.Address]screen.SavedLabel, len(savedLabels))
			for _, sl := range savedLabels {
				if !sl.Address.IsZero() {
					byAddr[sl.Address] = sl
				}
			}
			if len(byAddr) > 0 {
				contactByAddr = func(a core.Address) (screen.SavedLabel, bool) {
					sl, ok := byAddr[a]
					return sl, ok
				}
			}
		}
	}

	var res screen.UserResult
	if err == nil {
		res, err = screen.ScreenUserInput(c.vault, rawText, screen.UserOptions{
			TurnSeq: turnSeq,
			NowMs:   c.nowMs(),
			KnownLocalTx: func(canonicalTxHash string) (bool, error) {
				return c.store.KnownReceiptTxHash(ctx, canonicalTxHash)
			},
			KnownAddress:      c.cfg.KnownAddress,
			ContactByAddress:  contactByAddr,
			ExcludedAddresses: c.cfg.ExcludedAddresses,
			ExtraSecrets:      c.getExtraSecrets(),
			PastedAddress:     opts.PastedAddress,
			PastedURL:         opts.PastedURL,
		})
	}
	if err == nil {
		var out []string
		var maps [][]int
		beforeLabels := res.Text
		if c.cfg.Detector == nil && c.cfg.RequireDetector {
			err = ErrDetectorUnavailable
		}
		if err == nil && len(savedLabels) > 0 {
			res.AmbiguousLabels = screen.AmbiguousLabelMentions(beforeLabels, savedLabels)
		}
		if err == nil && opts.AskFirst && !choicesSettle(res.AmbiguousLabels, c.cfg.LabelChoices) {
			_ = c.vault.Restore(snap)
			return screen.UserResult{AmbiguousLabels: res.AmbiguousLabels}, nil
		}
		if err == nil {
			var prefixes []string
			if opts.PriorContext != "" {
				prefixes = []string{opts.PriorContext}
			}
			out, maps, err = c.detectManyMapLocked(ctx, []string{res.Text}, prefixes, turnSeq, true, savedLabels)
		}
		if err == nil {
			text, step := out[0], maps[0]
			switch {
			case c.cfg.TypedAmounts == nil:
			case c.mode.MasksAmounts():
				var toDetected []int
				var refs []vault.TrustedRef
				amounts, remembered := c.typedAmounts(text)
				// The vault keeps no asset for a remembered amount: memory gave the asset, not
				// the user's text, and a later turn may follow another saved asset.
				var rememberedAsset string
				if remembered {
					rememberedAsset, amounts[0].Asset = amounts[0].Asset, ""
				}
				if opts.PastedAmount != nil {
					for i := range amounts {
						amounts[i].Pasted = opts.PastedAmount(text[amounts[i].Start:amounts[i].End])
					}
				}
				text, toDetected, refs, err = screen.MaskTypedAmounts(c.vault, text, amounts, turnSeq, c.nowMs())
				if err == nil {
					step = composeMap(step, toDetected)
					// The screen names the one amount memory gave its asset for this turn only.
					if remembered && len(refs) == 1 {
						res.RememberedAmount, res.RememberedAsset = refs[0].Handle(), rememberedAsset
					}
				}
			default:
				// Here a record only carries bindings, so an amount the vault cannot keep, such
				// as one longer than 64 bytes, is left out and the text goes on as before.
				for _, a := range c.cfg.TypedAmounts(text) {
					if opts.PastedAmount != nil {
						a.Pasted = opts.PastedAmount(text[a.Start:a.End])
					}
					_, _ = screen.RecordTypedAmounts(c.vault, text, []screen.TypedAmount{a}, true, turnSeq, c.nowMs())
				}
			}
			res.Text = text
			res.Aliases = aliasesIn(res.Text)
			res.Spans = screen.SpansThrough(c.vault, res, step)
			res = screen.Through(res, step)
		}
	}
	if err != nil {
		_ = c.vault.Restore(snap)
		return screen.UserResult{}, err
	}
	if err := c.persistChangedLocked(ctx, snap); err != nil {
		_ = c.vault.Restore(snap)
		return screen.UserResult{}, err
	}
	if opts.PastedPart != "" {
		if err := c.noteHostsLocked(ctx, opts.TypedPart, true, false); err != nil {
			return screen.UserResult{}, err
		}
		if err := c.noteHostsLocked(ctx, opts.PastedPart, false, true); err != nil {
			return screen.UserResult{}, err
		}
	} else {
		if err := c.noteHostsLocked(ctx, rawText, true, false); err != nil {
			return screen.UserResult{}, err
		}
	}
	return res, nil
}

// choicesSettle reports whether choices answer every ambiguous mention, with "" or one of
// its candidates, and name no other mention.
func choicesSettle(ambiguous []screen.LabelAmbiguity, choices map[string]string) bool {
	norms := map[string]bool{}
	for _, a := range ambiguous {
		id, ok := choices[a.Norm]
		if !ok || id != "" && !slices.ContainsFunc(a.Candidates, func(c screen.SavedLabel) bool { return c.ID == id }) {
			return false
		}
		norms[a.Norm] = true
	}
	for norm := range choices {
		if !norms[norm] {
			return false
		}
	}
	return true
}

// ScreenWebText screens public web search results and fetched web pages:
//   - Scrubs secrets and configured credentials to [REDACTED_SECRET].
//   - Defuses forged brackets including [NAME_N].
//   - Vaults 0x addresses and URLs as [EXT_ADDR_N] / [EXT_URL_N] with OriginWeb and
//     ZERO deduplication against [MY_WALLET] or global_entities.
//   - Runs prompt-injection heuristics.
//   - Does NOT invoke the PII detector (redefiner) so public docs/EIPs/names stay readable.
func (c *Coordinator) ScreenWebText(ctx context.Context, turnSeq int, rawText string) (screen.ExternalResult, error) {
	return c.screenWebText(ctx, turnSeq, rawText, false)
}

// RescreenWebText re-screens already-screened web text (stored pages or chunk seams) with
// full web-screening rules while preserving verified external handles and redaction markers.
func (c *Coordinator) RescreenWebText(ctx context.Context, turnSeq int, text string) (screen.ExternalResult, error) {
	return c.screenWebText(ctx, turnSeq, text, true)
}

func (c *Coordinator) screenWebText(ctx context.Context, turnSeq int, rawText string, preserve bool) (screen.ExternalResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	snap := c.vault.Snapshot()
	res, err := screen.ScreenExternalText(c.vault, rawText, screen.ExternalOptions{
		TurnSeq:                turnSeq,
		NowMs:                  c.nowMs(),
		Origin:                 vault.OriginWeb,
		KnownAddress:           c.cfg.KnownAddress,
		ExcludedAddresses:      c.cfg.ExcludedAddresses,
		ExtraSecrets:           c.getExtraSecrets(),
		KnownTx:                nil,
		PreserveScreenedTokens: preserve,
	})
	if err != nil {
		_ = c.vault.Restore(snap)
		return screen.ExternalResult{}, err
	}
	if err := c.persistChangedLocked(ctx, snap); err != nil {
		_ = c.vault.Restore(snap)
		return screen.ExternalResult{}, err
	}
	if err := c.noteHostsLocked(ctx, rawText, false, false); err != nil {
		return screen.ExternalResult{}, err
	}
	return res, nil
}

// RescreenPrivateExternalText re-screens already-screened private external text (such as
// cross-chunk document seams) with full secret scrub, external handle masking, and PII
// detection while preserving verified external/alias handles and redaction markers.
func (c *Coordinator) RescreenPrivateExternalText(ctx context.Context, turnSeq int, text string, knownTx func(string) (bool, error)) (screen.ExternalResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	snap := c.vault.Snapshot()
	opts := screen.ExternalOptions{
		TurnSeq:                turnSeq,
		NowMs:                  c.nowMs(),
		Origin:                 vault.OriginWeb,
		KnownAddress:           c.cfg.KnownAddress,
		ExcludedAddresses:      c.cfg.ExcludedAddresses,
		ExtraSecrets:           c.getExtraSecrets(),
		KnownTx:                knownTx,
		PreserveScreenedTokens: true,
	}
	res, err := screen.ScreenExternalText(c.vault, text, opts)
	if err == nil {
		res.Text, res.Aliases, err = c.detectTextLocked(ctx, res.Text, turnSeq)
	}
	if err != nil {
		_ = c.vault.Restore(snap)
		return screen.ExternalResult{}, err
	}
	if err := c.persistChangedLocked(ctx, snap); err != nil {
		_ = c.vault.Restore(snap)
		return screen.ExternalResult{}, err
	}
	if err := c.noteHostsLocked(ctx, text, false, false); err != nil {
		return screen.ExternalResult{}, err
	}
	return res, nil
}

// ScreenPrivateExternalText screens private untrusted external free text (attachments, JSON
// payloads, private notes): full secret scrub + [EXT_*] zero-dedup + PII detector when active.
func (c *Coordinator) ScreenPrivateExternalText(ctx context.Context, turnSeq int, rawText string, knownTx func(string) (bool, error)) (screen.ExternalResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	snap := c.vault.Snapshot()
	opts := screen.ExternalOptions{
		TurnSeq:           turnSeq,
		NowMs:             c.nowMs(),
		Origin:            vault.OriginWeb,
		KnownAddress:      c.cfg.KnownAddress,
		ExcludedAddresses: c.cfg.ExcludedAddresses,
		ExtraSecrets:      c.getExtraSecrets(),
		KnownTx:           knownTx,
	}
	var res screen.ExternalResult
	var err error
	if strs, rebuild, ok := screen.ParseJSONStrings(rawText); ok {
		res, err = c.screenJSONLocked(ctx, strs, rebuild, opts)
	} else {
		res, err = screen.ScreenExternalText(c.vault, rawText, opts)
		if err == nil {
			res.Text, res.Aliases, err = c.detectTextLocked(ctx, res.Text, turnSeq)
		}
	}
	if err != nil {
		_ = c.vault.Restore(snap)
		return screen.ExternalResult{}, err
	}
	if err := c.persistChangedLocked(ctx, snap); err != nil {
		_ = c.vault.Restore(snap)
		return screen.ExternalResult{}, err
	}
	if err := c.noteHostsLocked(ctx, rawText, false, false); err != nil {
		return screen.ExternalResult{}, err
	}
	return res, nil
}

// ScreenPrivatePlainText is ScreenPrivateExternalText for private text that is never read as
// JSON, such as a memory note: the detector reads every word, where the JSON path would skip
// object keys.
func (c *Coordinator) ScreenPrivatePlainText(ctx context.Context, turnSeq int, rawText string) (screen.ExternalResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	snap := c.vault.Snapshot()
	res, err := screen.ScreenExternalText(c.vault, rawText, screen.ExternalOptions{
		TurnSeq:           turnSeq,
		NowMs:             c.nowMs(),
		Origin:            vault.OriginWeb,
		KnownAddress:      c.cfg.KnownAddress,
		ExcludedAddresses: c.cfg.ExcludedAddresses,
		ExtraSecrets:      c.getExtraSecrets(),
	})
	if err == nil {
		res.Text, res.Aliases, err = c.detectTextLocked(ctx, res.Text, turnSeq)
	}
	if err != nil {
		_ = c.vault.Restore(snap)
		return screen.ExternalResult{}, err
	}
	if err := c.persistChangedLocked(ctx, snap); err != nil {
		_ = c.vault.Restore(snap)
		return screen.ExternalResult{}, err
	}
	if err := c.noteHostsLocked(ctx, rawText, false, false); err != nil {
		return screen.ExternalResult{}, err
	}
	return res, nil
}

// ScreenExternalText delegates to ScreenPrivateExternalText for backward compatibility.
// Public web search/fetch callers should use ScreenWebText, and structured chain reads
// should use ScreenChainAddress / ScreenChainTxHash.
func (c *Coordinator) ScreenExternalText(ctx context.Context, turnSeq int, rawText string, knownTx func(string) (bool, error)) (screen.ExternalResult, error) {
	return c.ScreenPrivateExternalText(ctx, turnSeq, rawText, knownTx)
}

// ScreenChainAddress maps a verified on-chain address for structured chain read outputs:
//   - Excluded registry contract -> checksummed address (stays visible as public protocol)
//   - Active session [MY_WALLET] -> "[MY_WALLET]"
//   - Already-bound session [CONTACT_N] -> "[CONTACT_N]"
//   - Any other address -> isolated "[EXT_ADDR_N]" with OriginChainRead
func (c *Coordinator) ScreenChainAddress(ctx context.Context, turnSeq int, addr core.Address) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.vault.IsRegistryContract(addr) {
		return addr.Checksum(), nil
	}
	if wAddr, ok := c.vault.WalletAddress(); ok && wAddr == addr {
		return vault.MyWalletHandle, nil
	}
	if ref, ok := c.vault.LookupContactByAddress(addr); ok {
		return ref.Handle(), nil
	}

	snap := c.vault.Snapshot()
	ref, err := c.vault.RegisterExternalAddressWithOrigin(addr, vault.OriginChainRead, turnSeq, c.nowMs())
	if err != nil {
		_ = c.vault.Restore(snap)
		return "", err
	}
	if err := c.persistChangedLocked(ctx, snap); err != nil {
		_ = c.vault.Restore(snap)
		return "", err
	}
	return ref.Handle(), nil
}

// ScreenChainTxHash maps a verified on-chain transaction hash from a structured chain read:
// if already registered as a trusted [TX_N] in this session it preserves [TX_N], otherwise
// it mints/reuses an external [EXT_TX_N] with OriginChainRead.
func (c *Coordinator) ScreenChainTxHash(ctx context.Context, turnSeq int, txHash string) (string, vault.TrustClass, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	if ref, ok := c.vault.LookupTrustedTxByHash(txHash); ok {
		return ref.Handle(), vault.TrustTrusted, nil
	}
	snap := c.vault.Snapshot()
	ref, err := c.vault.RegisterExternalTxWithOrigin(txHash, vault.OriginChainRead, turnSeq, c.nowMs())
	if err != nil {
		_ = c.vault.Restore(snap)
		return "", "", err
	}
	if err := c.persistChangedLocked(ctx, snap); err != nil {
		_ = c.vault.Restore(snap)
		return "", "", err
	}
	return ref.Handle(), vault.TrustExternal, nil
}

// ScreenModelReply validates handles and sanitizes outgoing model-generated text,
// persisting any external handles minted for raw model-emitted values.
func (c *Coordinator) ScreenModelReply(ctx context.Context, turnSeq int, rawText string) (screen.ModelOutputResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	snap := c.vault.Snapshot()
	res, err := screen.ScreenModelOutput(c.vault, rawText, screen.ModelOutputOptions{
		TurnSeq:           turnSeq,
		NowMs:             c.nowMs(),
		KnownAddress:      c.cfg.KnownAddress,
		ExcludedAddresses: c.cfg.ExcludedAddresses,
		ExtraSecrets:      c.getExtraSecrets(),
		KnownName:         c.cfg.KnownName,
		SiteState:         c.siteStateLocked,
	})
	if err != nil {
		_ = c.vault.Restore(snap)
		return screen.ModelOutputResult{}, err
	}
	if err := c.persistChangedLocked(ctx, snap); err != nil {
		_ = c.vault.Restore(snap)
		return screen.ModelOutputResult{}, err
	}
	return res, nil
}

// noteHostsLocked records and persists the sites that text names: every site of the user's
// own text, and the sites outside text names without a real http or https link (or also with
// a scheme when includeSchemed is true, for pasted text). A linked site in web/doc text
// becomes an [EXT_URL_N] handle and goes through the link rules instead.
func (c *Coordinator) noteHostsLocked(ctx context.Context, text string, user, includeSchemed bool) error {
	var batch []store.ConversationHost
	for _, m := range screen.HostMentions(text) {
		switch {
		case user:
			if c.userHosts == nil {
				c.userHosts = map[string]bool{}
			}
			if !c.userHosts[m.Host] {
				c.userHosts[m.Host] = true
				batch = append(batch, store.ConversationHost{Host: m.Host, Source: "user"})
			}
		case includeSchemed || !m.HasScheme(text):
			if c.outsideHosts == nil {
				c.outsideHosts = map[string]bool{}
			}
			prev, existed := c.outsideHosts[m.Host]
			next := prev || m.Disguised
			if !existed || next != prev {
				c.outsideHosts[m.Host] = next
				batch = append(batch, store.ConversationHost{Host: m.Host, Source: "outside", Disguised: next})
			}
		}
	}
	if len(batch) == 0 || c.store == nil {
		return nil
	}
	return c.store.RecordConversationHosts(ctx, c.conversationID, batch, c.nowMs())
}

// siteStateLocked reports, for a site a model reply names, whether outside text named it
// without a link, the user did not, and the URL gate does not trust it (unverified), and
// whether the gate's phishing lists flag it (flagged).
func (c *Coordinator) siteStateLocked(host string) (unverified, flagged bool) {
	v := HostVerdict{Site: true}
	if c.cfg.HostVerdict != nil {
		v = c.cfg.HostVerdict(host)
	}
	if !v.Site {
		return false, false
	}
	_, named := c.outsideHosts[host]
	return named && !c.userHosts[host] && !v.Trusted, v.Flagged
}

// HostTrustState reports, for a URL host revealed to the user on screen, whether the host
// is trusted (either named by the user in this conversation or trusted by the URL gate) and
// whether the URL gate's phishing lists flag it.
func (c *Coordinator) HostTrustState(host string) (trusted, flagged bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	host = screen.NormalizeHost(host)
	if host == "" {
		return false, false
	}
	v := HostVerdict{Site: true}
	if c.cfg.HostVerdict != nil {
		v = c.cfg.HostVerdict(host)
	}
	if v.Flagged {
		return false, true
	}
	return c.userHosts[host] || v.Trusted, false
}

// NamedInOutsideText reports whether outside text named host without a link while the user's
// own messages did not name it (named), and whether one such mention was disguised.
func (c *Coordinator) NamedInOutsideText(host string) (named, disguised bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	host = screen.NormalizeHost(host)
	disguised, named = c.outsideHosts[host]
	if c.userHosts[host] {
		return false, false
	}
	return named, disguised
}

// ChainAmountItem holds one exact chain amount display string with optional structured metadata.
type ChainAmountItem struct {
	Display string
	Meta    vault.AmountMeta
}

// RegisterChainAmount issues one fresh external [AMT_N] handle with OriginChainRead and meta.
func (c *Coordinator) RegisterChainAmount(ctx context.Context, turnSeq int, display string, meta vault.AmountMeta) (vault.ExternalRef, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	snap := c.vault.Snapshot()
	ref, err := c.vault.RegisterExternalAmountWithMeta(display, meta, vault.OriginChainRead, turnSeq, c.nowMs())
	if err != nil {
		_ = c.vault.Restore(snap)
		return vault.ExternalRef{}, err
	}
	if err := c.persistVaultLocked(ctx); err != nil {
		_ = c.vault.Restore(snap)
		return vault.ExternalRef{}, err
	}
	return ref, nil
}

// RegisterAmountsWithMeta issues one fresh external [AMT_N] handle per item with OriginChainRead.
func (c *Coordinator) RegisterAmountsWithMeta(ctx context.Context, turnSeq int, items []ChainAmountItem) ([]string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	snap := c.vault.Snapshot()
	handles := make([]string, len(items))
	for i, item := range items {
		ref, err := c.vault.RegisterExternalAmountWithMeta(item.Display, item.Meta, vault.OriginChainRead, turnSeq, c.nowMs())
		if err != nil {
			_ = c.vault.Restore(snap)
			return nil, err
		}
		handles[i] = ref.Handle()
	}
	if err := c.persistChangedLocked(ctx, snap); err != nil {
		_ = c.vault.Restore(snap)
		return nil, err
	}
	return handles, nil
}

// RegisterAmounts issues one external [AMT_N] handle for each exact amount display string,
// such as "250.12 USDC", and persists them together. On any error it keeps none of them.
func (c *Coordinator) RegisterAmounts(ctx context.Context, turnSeq int, displays []string) ([]string, error) {
	items := make([]ChainAmountItem, len(displays))
	for i, d := range displays {
		items[i] = ChainAmountItem{Display: d, Meta: vault.AmountMeta{Origin: "chain_read"}}
	}
	return c.RegisterAmountsWithMeta(ctx, turnSeq, items)
}

// RegisterTypedAmount issues the trusted [AMT_N] handle for amount digits that Go writes
// into model text, such as the amount of an open draft, and persists it. Equal digits reuse
// the handle the conversation already holds.
func (c *Coordinator) RegisterTypedAmount(ctx context.Context, turnSeq int, digits string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	snap := c.vault.Snapshot()
	ref, err := c.vault.RegisterTypedAmount(digits, turnSeq, c.nowMs())
	if err != nil {
		return "", err
	}
	if err := c.persistVaultLocked(ctx); err != nil {
		_ = c.vault.Restore(snap)
		return "", err
	}
	return ref.Handle(), nil
}

// ExactText writes back the digits behind every trusted user-typed [AMT_N] handle in text,
// so Go parsers read what the user typed. A chain amount and an unknown handle stay as they are.
// The result is for Go only and never goes to a model.
func (c *Coordinator) ExactText(text string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return vault.AmountHandleRe.ReplaceAllStringFunc(text, func(h string) string {
		e, ok := c.vault.Entry(h)
		if !ok || e.Kind != vault.KindAmount || e.TrustClass != vault.TrustTrusted {
			return h
		}
		return e.CanonicalValue
	})
}

// LookupAlias returns the vault entry behind an alias handle such as [PERSON_N].
func (c *Coordinator) LookupAlias(handle string) (vault.Entry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.vault.LookupAlias(handle)
}

// HasExternalAddress reports whether addr was recorded as an untrusted [EXT_ADDR_N] entry
// in this conversation (for example from a document or web page), even if later typed,
// pasted, or promoted (G1/G2).
func (c *Coordinator) HasExternalAddress(addr core.Address) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.vault.HasExternalAddress(addr)
}

// Entry returns the entry behind any handle from memory, for local display only. It reads
// no store and mints no reference, so it grants no authority.
func (c *Coordinator) Entry(handle string) (vault.Entry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.vault.Entry(handle)
}

func (c *Coordinator) detectTextLocked(ctx context.Context, text string, turnSeq int) (string, []string, error) {
	out, err := c.detectManyLocked(ctx, []string{text}, nil, turnSeq)
	if err != nil {
		return "", nil, err
	}
	return out[0], aliasesIn(out[0]), nil
}

func (c *Coordinator) screenJSONLocked(ctx context.Context, strs []screen.JSONString, rebuild func([]string) (string, error), opts screen.ExternalOptions) (screen.ExternalResult, error) {
	var res screen.ExternalResult
	gated := make([]string, len(strs))
	for i, s := range strs {
		if s.Value == "" {
			continue
		}
		r, err := screen.ScreenExternalText(c.vault, s.Value, opts)
		if err != nil {
			return screen.ExternalResult{}, err
		}
		gated[i] = r.Text
		res.ExternalHandles = append(res.ExternalHandles, r.ExternalHandles...)
		res.RedactedSecrets += r.RedactedSecrets
		res.RedactedShorts += r.RedactedShorts
		res.InjectionFindings = append(res.InjectionFindings, r.InjectionFindings...)
	}
	var idx []int
	var inputs, prefixes []string
	for i, s := range strs {
		eligible := screen.DetectableJSONValue(gated[i])
		prefix := ""
		if s.IsKey {
			eligible = screen.DetectableJSONKey(gated[i])
		} else if s.KeyIndex >= 0 {
			prefix = gated[s.KeyIndex] + ": "
		}
		if eligible {
			idx = append(idx, i)
			inputs = append(inputs, gated[i])
			prefixes = append(prefixes, prefix)
		}
	}
	out, err := c.detectManyLocked(ctx, inputs, prefixes, opts.TurnSeq)
	if err != nil {
		return screen.ExternalResult{}, err
	}
	for k, i := range idx {
		gated[i] = out[k]
	}
	if res.Text, err = rebuild(gated); err != nil {
		return screen.ExternalResult{}, err
	}
	res.Aliases = aliasesIn(res.Text)
	return res, nil
}

func (c *Coordinator) detectManyLocked(ctx context.Context, texts, prefixes []string, turnSeq int) ([]string, error) {
	var saved []screen.SavedLabel
	if c.cfg.SavedLabels != nil {
		var err error
		if saved, err = c.cfg.SavedLabels(ctx); err != nil {
			return nil, err
		}
	}
	out, _, err := c.detectManyMapLocked(ctx, texts, prefixes, turnSeq, false, saved)
	return out, err
}

// detectWindowBytes and detectWindowOverlap split long texts (such as multi-page OCR
// documents) into paragraph-aligned windows for the 0.8B sequence tagger so recall does
// not degrade on long inputs while keeping boundary entities covered.
const (
	detectWindowBytes   = 2048
	detectWindowOverlap = 256
)

type detectWindow struct {
	textIdx int
	offset  int
	shift   int
	input   string
}

func splitDetectWindows(textIdx int, prefix, text string) []detectWindow {
	if len(prefix)+len(text) <= detectWindowBytes {
		return []detectWindow{{textIdx: textIdx, offset: 0, shift: len(prefix), input: prefix + text}}
	}
	var out []detectWindow
	step := detectWindowBytes - detectWindowOverlap
	if step < 256 {
		step = 256
	}
	for pos := 0; pos < len(text); {
		end := min(len(text), pos+detectWindowBytes)
		if end < len(text) {
			// Prefer breaking on a newline or space near the end of the window.
			if nl := strings.LastIndexByte(text[pos:end], '\n'); nl >= detectWindowBytes/2 {
				end = pos + nl + 1
			} else if sp := strings.LastIndexByte(text[pos:end], ' '); sp >= detectWindowBytes/2 {
				end = pos + sp + 1
			}
			for end > pos && !utf8.RuneStart(text[end]) {
				end--
			}
		}
		if end <= pos {
			break
		}
		wPrefix := ""
		if pos == 0 {
			wPrefix = prefix
		}
		out = append(out, detectWindow{
			textIdx: textIdx,
			offset:  pos,
			shift:   len(wPrefix),
			input:   wPrefix + text[pos:end],
		})
		if end >= len(text) {
			break
		}
		next := end - detectWindowOverlap
		if next <= pos {
			next = pos + step
		}
		for next < len(text) && !utf8.RuneStart(text[next]) {
			next++
		}
		pos = next
	}
	return out
}

func (c *Coordinator) knownPersonNamesLocked() []string {
	var names []string
	for _, e := range c.vault.Snapshot().Entries {
		if e.TrustClass == vault.TrustAlias && e.Kind == vault.KindPerson {
			if e.DisplayLabel != "" {
				names = append(names, e.DisplayLabel)
			} else if e.CanonicalValue != "" {
				names = append(names, e.CanonicalValue)
			}
		}
	}
	return names
}

func (c *Coordinator) detectManyMapLocked(ctx context.Context, texts, prefixes []string, turnSeq int, user bool, saved []screen.SavedLabel) ([]string, [][]int, error) {
	maps := make([][]int, len(texts))
	for i, t := range texts {
		maps[i] = identityMap(len(t))
	}
	if c.cfg.Detector == nil && c.cfg.RequireDetector {
		return nil, nil, ErrDetectorUnavailable
	}
	// In the modes that mask personal data, Go masks email addresses, phone numbers, IBANs and
	// card numbers itself, before the saved labels and the detector's spans, so they never
	// depend on the detector.
	contacts := c.mode.UsesDetector()
	if c.cfg.Detector == nil && (!user || len(saved) == 0) && !contacts {
		return texts, maps, nil
	}
	labelSpans := func(text string) []screen.Detection {
		var out []screen.Detection
		if contacts {
			out = screen.GoPrivateDetections(text)
		}
		if user {
			return append(out, screen.ChosenLabelDetections(text, saved, c.cfg.LabelChoices)...)
		}
		if c.cfg.Detector == nil {
			// Without the detector, private external text keeps its saved names as before.
			return out
		}
		labels := make([]string, len(saved))
		for i, l := range saved {
			labels[i] = l.Label
		}
		return append(out, screen.SavedLabelDetections(text, labels)...)
	}
	var knownPersons []string
	if c.cfg.Policy.Propagate {
		knownPersons = c.knownPersonNamesLocked()
	}
	out := make([]string, len(texts))
	if c.cfg.Detector == nil {
		for i, t := range texts {
			first := labelSpans(t)
			if len(knownPersons) > 0 {
				first = append(first, screen.KnownPersonDetections(t, knownPersons, c.cfg.Policy.PublicTerm)...)
			}
			if len(first) == 0 {
				out[i] = t
				continue
			}
			masked, _, m, err := screen.ApplyDetectionsMap(c.vault, t, first, nil, c.cfg.Policy, turnSeq, c.nowMs())
			if err != nil {
				return nil, nil, err
			}
			out[i], maps[i] = masked, m
		}
		return out, maps, nil
	}
	var windows []detectWindow
	var batch []string
	activeIdx := make(map[int]bool, len(texts))
	for i, t := range texts {
		out[i] = t
		if strings.TrimSpace(t) == "" {
			continue
		}
		p := ""
		if prefixes != nil {
			p = prefixes[i]
		}
		activeIdx[i] = true
		for _, w := range splitDetectWindows(i, p, t) {
			windows = append(windows, w)
			batch = append(batch, w.input)
		}
	}
	if len(batch) == 0 {
		return out, maps, nil
	}
	found, err := c.cfg.Detector.Detect(ctx, batch)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrDetectorFailed, err)
	}
	if len(found) != len(batch) {
		return nil, nil, fmt.Errorf("%w: %d results for %d texts", ErrDetectorFailed, len(found), len(batch))
	}
	perText := make([][]screen.Detection, len(texts))
	for k, w := range windows {
		for _, d := range found[k] {
			if d.End <= w.shift {
				continue
			}
			d.Start = max(d.Start, w.shift) - w.shift + w.offset
			d.End = d.End - w.shift + w.offset
			if d.End > len(texts[w.textIdx]) {
				d.End = len(texts[w.textIdx])
			}
			if d.End > d.Start {
				perText[w.textIdx] = append(perText[w.textIdx], d)
			}
		}
	}
	for i := range texts {
		if !activeIdx[i] {
			continue
		}
		first := append(labelSpans(texts[i]), screen.ReferenceCodeDetections(texts[i])...)
		if len(knownPersons) > 0 {
			first = append(first, screen.KnownPersonDetections(texts[i], knownPersons, c.cfg.Policy.PublicTerm)...)
		}
		masked, _, m, err := screen.ApplyDetectionsMap(c.vault, texts[i], first, perText[i], c.cfg.Policy, turnSeq, c.nowMs())
		if err != nil {
			return nil, nil, fmt.Errorf("%w: %w", ErrDetectorFailed, err)
		}
		out[i], maps[i] = masked, m
	}
	return out, maps, nil
}

func composeMap(before, step []int) []int {
	out := make([]int, len(step))
	for i, p := range step {
		out[i] = before[p]
	}
	return out
}

func identityMap(n int) []int {
	m := make([]int, n+1)
	for i := range m {
		m[i] = i
	}
	return m
}

func aliasesIn(text string) []string {
	return screen.AliasHandles(text)
}

// PromoteExternal executes an explicit UI-only promotion from an ExternalRef to a new
// TrustedRef, running address-poisoning lookalike checks against all saved contacts
// (Config.Contacts + global_entities contacts + contacts table) and rolling back cleanly
// on refusal or persistence failure.
func (c *Coordinator) PromoteExternal(ctx context.Context, ref vault.ExternalRef, promo vault.UIPromotion) (vault.TrustedRef, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	merged := make([]vault.Contact, 0, len(promo.ExistingContacts)+8)
	merged = append(merged, promo.ExistingContacts...)
	if c.cfg.Contacts != nil {
		saved, err := c.cfg.Contacts(ctx)
		if err != nil {
			return vault.TrustedRef{}, fmt.Errorf("thread: load saved contacts for promotion: %w", err)
		}
		merged = append(merged, saved...)
	}
	if globalContacts, err := c.store.ListGlobalEntities(ctx, store.GlobalKindContact); err == nil {
		for _, ge := range globalContacts {
			if addr, aErr := core.ParseAddress(ge.CanonicalValue); aErr == nil {
				merged = append(merged, vault.Contact{
					ID:       ge.ID,
					EntityID: vault.EntityID(ge.ID),
					Label:    ge.Label,
					Address:  addr,
				})
			}
		}
	}
	if tableContacts, err := c.store.ListContacts(ctx); err == nil {
		for _, tc := range tableContacts {
			if addr, aErr := core.ParseAddress(tc.Address); aErr == nil {
				merged = append(merged, vault.Contact{
					ID:       tc.ID,
					EntityID: vault.EntityID(store.GlobalContactEntityID(tc.ID)),
					Label:    tc.Label,
					Address:  addr,
				})
			}
		}
	}
	promo.ExistingContacts = merged
	if promo.NowMs == 0 {
		promo.NowMs = c.nowMs()
	}

	snap := c.vault.Snapshot()
	trustedRef, err := c.vault.PromoteToTrusted(ref, promo)
	if err != nil {
		_ = c.vault.Restore(snap)
		return vault.TrustedRef{}, err
	}
	if err := c.persistVaultLocked(ctx); err != nil {
		_ = c.vault.Restore(snap)
		return vault.TrustedRef{}, err
	}
	return trustedRef, nil
}

// TouchTrusted updates the current-turn binding on a trusted handle and persists it.
func (c *Coordinator) TouchTrusted(ctx context.Context, ref vault.TrustedRef, turnSeq int) error {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	snap := c.vault.Snapshot()
	if err := c.vault.TouchTrusted(ref, turnSeq); err != nil {
		return err
	}
	if err := c.persistVaultLocked(ctx); err != nil {
		_ = c.vault.Restore(snap)
		return err
	}
	return nil
}

// Checkpoint atomically persists the current in-memory vault state to SQLite.
func (c *Coordinator) Checkpoint(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.persistVaultLocked(ctx)
}

// ResolveTrusted resolves a compile-time TrustedRef under the coordinator lock.
func (c *Coordinator) ResolveTrusted(ref vault.TrustedRef) (vault.Entry, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.vault.ResolveTrusted(ref)
}

// LookupTypedAddress returns the [ADDR_N] of an address the user typed in this conversation.
func (c *Coordinator) LookupTypedAddress(addr core.Address) (vault.TrustedRef, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.vault.LookupTypedAddress(addr)
}

// LookupTrustedHandle looks up a bracketed handle strictly in the trusted class.
func (c *Coordinator) LookupTrustedHandle(handle string) (vault.TrustedRef, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.vault.LookupTrustedHandle(handle)
}

// ResolveExternal resolves a compile-time ExternalRef under the coordinator lock.
func (c *Coordinator) ResolveExternal(ref vault.ExternalRef) (vault.Entry, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.vault.ResolveExternal(ref)
}

// LookupExternalHandle looks up a bracketed handle strictly in the external class.
func (c *Coordinator) LookupExternalHandle(handle string) (vault.ExternalRef, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.vault.LookupExternalHandle(handle)
}

// Snapshot returns an immutable copy of the current vault state.
func (c *Coordinator) Snapshot() vault.Snapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.vault.Snapshot()
}

// GuardedEntries returns the vault entries whose values the outbound checks protect: every
// entry but a typed amount that the screen marked as held for its bindings only, in a mode
// where the model sees the digits. Recording such an amount must not change web egress (spec
// 8.3). The mark is stored state, so this reads no privacy mode.
func (c *Coordinator) GuardedEntries() []vault.Entry {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.DeleteFunc(c.vault.Snapshot().Entries, func(e vault.Entry) bool {
		if e.Kind != vault.KindAmount || e.TrustClass != vault.TrustTrusted {
			return false
		}
		meta, err := e.ParsedAmountMeta()
		return err == nil && meta.BindingsOnly
	})
}

func (c *Coordinator) persistChangedLocked(ctx context.Context, before vault.Snapshot) error {
	after := c.vault.Snapshot()
	if after.NextSeq == before.NextSeq && slices.Equal(after.Entries, before.Entries) {
		return nil
	}
	return c.persistVaultLocked(ctx)
}

func (c *Coordinator) persistVaultLocked(ctx context.Context) error {
	snap := c.vault.Snapshot()
	rows := make([]store.VaultEntry, 0, len(snap.Entries))
	for _, e := range snap.Entries {
		if !e.Kind.KeepsValue() {
			e.CanonicalValue = ""
		}
		origin := store.VaultSourceOrigin(e.SourceOrigin)
		if origin == "" {
			origin = store.VaultOriginUser
		}
		rows = append(rows, store.VaultEntry{
			ConversationID: c.conversationID,
			SeqNum:         e.SeqNum,
			Handle:         e.Handle,
			TrustClass:     store.VaultTrustClass(e.TrustClass),
			Kind:           store.VaultEntryKind(e.Kind),
			CanonicalValue: e.CanonicalValue,
			DisplayLabel:   e.DisplayLabel,
			EntityID:       string(e.EntityID),
			SourceOrigin:   origin,
			AmountMeta:     e.AmountMeta,
			TurnSeq:        e.TurnSeq,
			ContactID:      e.ContactID,
			CreatedAtMs:    e.CreatedAtMs,
		})
	}
	return c.store.SaveVaultState(ctx, c.conversationID, snap.NextSeq, rows)
}

func (c *Coordinator) nowMs() int64 {
	if c.cfg.Clock != nil {
		return c.cfg.Clock().UnixMilli()
	}
	return time.Now().UnixMilli()
}

func (c *Coordinator) getExtraSecrets() []string {
	if c.cfg.ExtraSecrets != nil {
		return c.cfg.ExtraSecrets()
	}
	return nil
}

func (c *Coordinator) combinedKnownAddressLocked() func(core.Address) bool {
	known := make(map[core.Address]struct{})
	for _, a := range c.vault.KnownAddresses() {
		known[a] = struct{}{}
	}
	return func(addr core.Address) bool {
		if _, ok := known[addr]; ok {
			return true
		}
		if c.cfg.KnownAddress != nil {
			return c.cfg.KnownAddress(addr)
		}
		return false
	}
}

// typedAmounts finds the typed amounts of screened user text with cfg.TypedAmounts, and when
// there are none, the one bare number cfg.RememberedAmount binds to a remembered asset, which
// remembered reports.
func (c *Coordinator) typedAmounts(text string) (amounts []screen.TypedAmount, remembered bool) {
	typed := c.cfg.TypedAmounts(text)
	if len(typed) == 0 && c.cfg.RememberedAmount != nil {
		if r, ok := c.cfg.RememberedAmount(text, c.payeeAddress); ok {
			return []screen.TypedAmount{r}, true
		}
	}
	return typed, false
}

// payeeAddress is the address behind a trusted [CONTACT_N] or [ADDR_N] handle of this
// conversation's vault.
func (c *Coordinator) payeeAddress(handle string) (string, bool) {
	if !vault.TrustedAddressHandleRe.MatchString(handle) || vault.TrustedAddressHandleRe.FindString(handle) != handle {
		return "", false
	}
	e, ok := c.vault.Entry(handle)
	if !ok || e.TrustClass != vault.TrustTrusted || (e.Kind != vault.KindContact && e.Kind != vault.KindAddress) {
		return "", false
	}
	return e.CanonicalValue, true
}
