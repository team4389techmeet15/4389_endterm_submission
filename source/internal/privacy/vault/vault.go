// Package vault implements the per-conversation privacy handle vault with
// compile-time trust isolation (TrustedRef vs ExternalRef vs DerivedAmountRef)
// and a single global monotonic sequence counter across all kinds and trust classes.
package vault

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"accesslayer/internal/core"
)

// MyWalletHandle is the fixed trusted handle for the user's connected wallet address.
const MyWalletHandle = "[MY_WALLET]"

// TrustClass separates trusted user/contact/wallet handles, untrusted external handles,
// redaction aliases, and derived symbolic calculation amounts.
type TrustClass string

const (
	TrustTrusted  TrustClass = "trusted"
	TrustExternal TrustClass = "external"
	// TrustAlias marks a redaction alias such as [PERSON_N]. An alias stands for a
	// mention, not a binding: it never resolves as a trusted or external reference.
	TrustAlias TrustClass = "alias"
	// TrustDerived marks a symbolic calculator result [AMT_N] derived from trusted
	// or verified inputs. Only KindAmount may carry TrustDerived.
	TrustDerived TrustClass = "derived"
)

// Valid reports whether t is a recognized trust class.
func (t TrustClass) Valid() bool {
	return t == TrustTrusted || t == TrustExternal || t == TrustAlias || t == TrustDerived
}

// EntityID identifies a durable entity in global_entities (for example "ent_c_..." or "ent_a_...").
type EntityID string

// Valid reports whether id satisfies the global_entities primary key contract.
func (id EntityID) Valid() bool {
	return strings.HasPrefix(string(id), "ent_") && len(id) >= 8 && len(id) <= 64
}

// SourceOrigin records how a vault entry entered the session.
type SourceOrigin string

const (
	OriginUser         SourceOrigin = "user"
	OriginContactBook  SourceOrigin = "contact_book"
	OriginChainRead    SourceOrigin = "chain_read"
	OriginWeb          SourceOrigin = "web"
	OriginCalc         SourceOrigin = "calc"
	OriginGlobalMemory SourceOrigin = "global_memory"
)

// Valid reports whether o is a recognized source origin.
func (o SourceOrigin) Valid() bool {
	switch o {
	case OriginUser, OriginContactBook, OriginChainRead, OriginWeb, OriginCalc, OriginGlobalMemory:
		return true
	default:
		return false
	}
}

// AmountMeta carries structured metadata for KindAmount entries.
type AmountMeta struct {
	Asset     string   `json:"asset,omitempty"`
	Decimals  uint8    `json:"decimals,omitempty"`
	BaseUnits string   `json:"base_units,omitempty"`
	Origin    string   `json:"origin,omitempty"` // "typed", "chain_read", "standing", "derived"
	Expr      string   `json:"expr,omitempty"`
	Inputs    []string `json:"inputs,omitempty"`
	// The bindings of a typed amount: what the user literally typed with these digits in the
	// conversation (spec 7.2 rule 2). TypedAssets are the asset symbols typed directly after
	// them, and TypedFiat the fiat tags of a sign typed directly before them. Each list is
	// sorted and holds a value once.
	TypedAssets []string `json:"typed_assets,omitempty"`
	TypedFiat   []string `json:"typed_fiat,omitempty"`
	// BindingsOnly marks a typed amount that the screen recorded only to carry its bindings,
	// in a mode where the model sees the digits. The outbound checks skip such a record.
	BindingsOnly bool `json:"bindings_only,omitempty"`
	// Pasted marks an amount that entered the vault only from pasted text (DA-135) and has not
	// yet been typed by the user in a later turn.
	Pasted bool `json:"pasted,omitempty"`
}

// TypedBinding is what the user typed with the digits of one amount: Asset is the asset symbol
// directly after them and Fiat the fiat tag of a sign directly before them. Both empty means
// no binding. Pasted marks digits that came only from pasted text.
type TypedBinding struct {
	Asset, Fiat string
	Pasted      bool
}

// Encode serializes m to compact JSON, returning "" when m is completely empty.
func (m AmountMeta) Encode() (string, error) {
	if m.Asset == "" && m.Decimals == 0 && m.BaseUnits == "" && m.Origin == "" && m.Expr == "" && len(m.Inputs) == 0 &&
		len(m.TypedAssets) == 0 && len(m.TypedFiat) == 0 && !m.BindingsOnly && !m.Pasted {
		return "", nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "", fmt.Errorf("%w: amount_meta marshal: %v", ErrInvalidValue, err)
	}
	return string(b), nil
}

// ParseAmountMeta parses a JSON-encoded AmountMeta string. Empty string returns zero meta.
func ParseAmountMeta(raw string) (AmountMeta, error) {
	if strings.TrimSpace(raw) == "" {
		return AmountMeta{}, nil
	}
	var m AmountMeta
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return AmountMeta{}, fmt.Errorf("%w: invalid amount_meta JSON: %v", ErrInvalidValue, err)
	}
	return m, nil
}

// GlobalEntity is the pure-Go projection of a global_entities row used by ProjectEntity.
type GlobalEntity struct {
	ID             EntityID
	Kind           string // "wallet", "contact", "amount"
	Label          string
	CanonicalValue string
	GenericRole    string
	MetaJSON       string
	// ContactID optionally carries the contacts table ID when projecting a contact.
	ContactID string
}

// Kind classifies the value stored behind a vault handle.
type Kind string

const (
	KindWallet  Kind = "wallet"
	KindAddress Kind = "address"
	KindContact Kind = "contact"
	KindENSName Kind = "ens_name"
	KindTx      Kind = "tx"
	KindURL     Kind = "url"
	// KindAmount holds one amount behind an [AMT_N] handle.
	// - TrustTrusted (entity_id == ""): digits typed by user ("1,000.50")
	// - TrustTrusted (entity_id != ""): standing Global Vault amount ("1200 USDC")
	// - TrustExternal: exact display form of a chain amount ("250.12 USDC"); never payable
	// - TrustDerived: exact derived calculator amount ("125.06 USDC"); payable when verified
	KindAmount Kind = "amount"
	// KindZkAddress is a Railgun 0zk address (DA-52): [ZK_ADDR_N] or [EXT_ZK_ADDR_N].
	KindZkAddress Kind = "zk_address"

	// Alias kinds name private mentions that the local detector finds in free text.
	KindPerson    Kind = "person"
	KindEmail     Kind = "email"
	KindPhone     Kind = "phone"
	KindStreet    Kind = "street_address"
	KindAccountID Kind = "account_id"
	KindOrderID   Kind = "order_id"
)

var (
	// typedAmountRe is the digits of a typed amount, with the separators as typed.
	typedAmountRe = regexp.MustCompile(`^[0-9]+(?:[.,][0-9]+)*$`)
	// displayAmountRe is the exact display form of a chain, standing, or derived amount:
	// a trimmed decimal and an asset symbol.
	displayAmountRe = regexp.MustCompile(`^(?:0|[1-9][0-9]*)(?:\.[0-9]*[1-9])? [A-Za-z][A-Za-z0-9]{0,15}$`)
)

var aliasPrefix = map[Kind]string{
	KindPerson: "PERSON", KindEmail: "EMAIL", KindPhone: "PHONE", KindStreet: "STREET",
	KindAccountID: "ACCOUNT", KindOrderID: "ORDER",
}

// Valid reports whether k is a supported vault handle kind.
func (k Kind) Valid() bool {
	switch k {
	case KindWallet, KindAddress, KindContact, KindENSName, KindTx, KindURL, KindAmount, KindZkAddress:
		return true
	default:
		return k.IsAlias()
	}
}

// IsAlias reports whether k is a redaction alias kind.
func (k Kind) IsAlias() bool {
	_, ok := aliasPrefix[k]
	return ok
}

// KeepsValue reports whether a kind keeps its canonical value in persistent storage.
// Unbound person names keep their normalized value; every other alias is redaction-only
// and persists as a value-free record of the issued handle.
func (k Kind) KeepsValue() bool {
	return !k.IsAlias() || k == KindPerson
}

// Names reports whether an alias of kind k can stand for an unbound person mention.
func (k Kind) Names() bool {
	return k == KindPerson
}

// NamingAlias returns the existing [PERSON_N] alias for a normalized value.
func (v *Vault) NamingAlias(value string) (string, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if h, ok := v.byKey[lookupKey{trustClass: TrustAlias, kind: KindPerson, canonicalValue: value}]; ok {
		return h, true
	}
	return "", false
}

// NormalizeAlias returns the comparison form of a mention: NFC, lower case, with inner
// whitespace collapsed. Two mentions with the same form share one alias. Lowering can
// leave text that NFC changes again, so the steps repeat until the form is stable; a
// mention that does not settle returns "" and is refused.
func NormalizeAlias(surface string) string {
	cur := surface
	for range 4 {
		next := strings.ToLower(strings.Join(strings.Fields(norm.NFC.String(cur)), " "))
		if next == cur {
			return cur
		}
		cur = next
	}
	return ""
}

var (
	// ErrInvalidConversationID is returned when a vault is constructed without a conversation ID.
	ErrInvalidConversationID = errors.New("vault: conversation ID is required")
	// ErrInvalidRef is returned when an unminted, zero, or cross-conversation handle ref is used.
	ErrInvalidRef = errors.New("vault: invalid handle reference")
	// ErrUnknownHandle is returned when a handle does not exist in the vault.
	ErrUnknownHandle = errors.New("vault: unknown handle")
	// ErrWrongTrustClass is returned when a handle belongs to the opposite trust class.
	ErrWrongTrustClass = errors.New("vault: handle belongs to wrong trust class")
	// ErrWrongKind is returned when an operation does not support the entry's kind.
	ErrWrongKind = errors.New("vault: wrong handle kind")
	// ErrExcludedAddress is returned when a token registry contract address is offered to the vault.
	ErrExcludedAddress = errors.New("vault: address is excluded as a token registry contract")
	// ErrLookalikeAddress is returned when an address resembles an existing saved contact (address poisoning).
	ErrLookalikeAddress = errors.New("vault: address is a lookalike of an existing saved contact")
	// ErrInvalidValue is returned when a canonical value fails validation.
	ErrInvalidValue = errors.New("vault: invalid canonical value")
	// ErrInvalidSnapshot is returned when Restore or Load receives malformed or inconsistent state.
	ErrInvalidSnapshot = errors.New("vault: invalid snapshot state")
	// ErrPromotionReasonRequired is returned when PromoteToTrusted lacks an explicit UI reason.
	ErrPromotionReasonRequired = errors.New("vault: explicit UI promotion reason is required")
	// ErrUntrustedForMemory is returned when CanonicalizeForMemory encounters an external,
	// unknown, redaction-marker, or unlinked handle that cannot enter Global Memory.
	ErrUntrustedForMemory = errors.New("vault: text contains handle or marker not eligible for global memory")
)

// TrustedRef is a compile-time isolated reference to a trusted vault entry.
// Unexported fields ensure only package vault can mint a valid TrustedRef.
type TrustedRef struct {
	conversationID string
	handle         string
	kind           Kind
	seqNum         int
	minted         bool
}

// Handle returns the canonical bracketed handle text (for example "[ADDR_1]" or "[MY_WALLET]").
func (r TrustedRef) Handle() string { return r.handle }

// Kind returns the entry kind behind this trusted reference.
func (r TrustedRef) Kind() Kind { return r.kind }

// SeqNum returns the globally monotonic sequence number allocated to this entry.
func (r TrustedRef) SeqNum() int { return r.seqNum }

// IsZero reports whether r is unminted.
func (r TrustedRef) IsZero() bool { return !r.minted }

// ExternalRef is a compile-time isolated reference to an untrusted external vault entry.
// Unexported fields ensure only package vault can mint a valid ExternalRef.
type ExternalRef struct {
	conversationID string
	handle         string
	kind           Kind
	seqNum         int
	minted         bool
}

// Handle returns the canonical bracketed handle text (for example "[EXT_ADDR_2]").
func (r ExternalRef) Handle() string { return r.handle }

// Kind returns the entry kind behind this external reference.
func (r ExternalRef) Kind() Kind { return r.kind }

// SeqNum returns the globally monotonic sequence number allocated to this entry.
func (r ExternalRef) SeqNum() int { return r.seqNum }

// IsZero reports whether r is unminted.
func (r ExternalRef) IsZero() bool { return !r.minted }

// DerivedAmountRef is a compile-time isolated reference to a derived symbolic amount [AMT_N].
// Unexported fields ensure only package vault can mint a valid DerivedAmountRef.
type DerivedAmountRef struct {
	conversationID string
	handle         string
	seqNum         int
	minted         bool
}

// Handle returns the canonical bracketed handle text (for example "[AMT_4]").
func (r DerivedAmountRef) Handle() string { return r.handle }

// Kind always returns KindAmount for a minted DerivedAmountRef.
func (r DerivedAmountRef) Kind() Kind {
	if !r.minted {
		return ""
	}
	return KindAmount
}

// SeqNum returns the globally monotonic sequence number allocated to this entry.
func (r DerivedAmountRef) SeqNum() int { return r.seqNum }

// IsZero reports whether r is unminted.
func (r DerivedAmountRef) IsZero() bool { return !r.minted }

// Entry is an immutable view of a stored vault entry returned to trusted Go code.
type Entry struct {
	SeqNum         int
	Handle         string
	TrustClass     TrustClass
	Kind           Kind
	CanonicalValue string
	DisplayLabel   string
	EntityID       EntityID
	SourceOrigin   SourceOrigin
	AmountMeta     string
	TurnSeq        int
	ContactID      string
	CreatedAtMs    int64
}

// Address parses CanonicalValue as a core.Address for wallet, address, and contact entries.
func (e Entry) Address() (core.Address, error) {
	if e.Kind != KindWallet && e.Kind != KindAddress && e.Kind != KindContact {
		return core.Address{}, ErrWrongKind
	}
	return core.ParseAddress(e.CanonicalValue)
}

// ParsedAmountMeta decodes Entry.AmountMeta into AmountMeta.
func (e Entry) ParsedAmountMeta() (AmountMeta, error) {
	return ParseAmountMeta(e.AmountMeta)
}

// Contact represents a saved address-book entry used for lookalike poisoning checks.
type Contact struct {
	ID       string
	EntityID EntityID
	Label    string
	Address  core.Address
}

// UIPromotion carries explicit UI-only parameters for converting an ExternalRef
// into a new TrustedRef. Model tool handlers must never construct this request.
type UIPromotion struct {
	// Reason identifies the explicit user UI action that approved promotion (required).
	Reason string
	// TargetKind optionally specifies KindContact or KindAddress when promoting an external address.
	// Defaults to the external entry's kind when empty.
	TargetKind Kind
	// ContactID is required when TargetKind is KindContact.
	ContactID string
	// EntityID optionally links the promoted entry to a durable global_entities row.
	EntityID EntityID
	// DisplayLabel optionally pins a local display label (such as a saved contact name).
	DisplayLabel string
	// SourceOrigin optionally sets provenance on the promoted entry (defaults to OriginUser or OriginContactBook).
	SourceOrigin SourceOrigin
	// ExistingContacts are checked for address-poisoning lookalikes before promoting an address.
	ExistingContacts []Contact
	// TurnSeq binds the newly promoted trusted entry to the active turn sequence.
	TurnSeq int
	// NowMs records creation time for a newly minted entry.
	NowMs int64
}

// Snapshot is an immutable deep copy of a Vault's handle table and sequence counter.
type Snapshot struct {
	ConversationID string
	NextSeq        int
	Entries        []Entry
}

type lookupKey struct {
	trustClass     TrustClass
	kind           Kind
	canonicalValue string
}

// Vault owns the handle mapping for a single conversation.
type Vault struct {
	conversationID string

	mu       sync.Mutex
	nextSeq  int
	byHandle map[string]*Entry
	byKey    map[lookupKey]string
	byEntity map[EntityID]string
	wallet   string // canonical handle "[MY_WALLET]" if bound
	excluded map[core.Address]struct{}
}

// New constructs an empty conversation vault starting at sequence 1.
func New(conversationID string) (*Vault, error) {
	if strings.TrimSpace(conversationID) == "" {
		return nil, ErrInvalidConversationID
	}
	return &Vault{
		conversationID: conversationID,
		nextSeq:        1,
		byHandle:       make(map[string]*Entry),
		byKey:          make(map[lookupKey]string),
		byEntity:       make(map[EntityID]string),
		excluded:       make(map[core.Address]struct{}),
	}, nil
}

// Load reconstructs a Vault from persisted entries, failing closed on any invariant violation.
func Load(conversationID string, nextSeq int, entries []Entry) (*Vault, error) {
	v, err := New(conversationID)
	if err != nil {
		return nil, err
	}
	snap := Snapshot{
		ConversationID: conversationID,
		NextSeq:        nextSeq,
		Entries:        entries,
	}
	if err := v.Restore(snap); err != nil {
		return nil, err
	}
	return v, nil
}

// ConversationID returns the owning conversation's identifier.
func (v *Vault) ConversationID() string {
	return v.conversationID
}

// ExcludeAddresses registers token registry contract addresses that must stay
// out of the vault so they are never vaulted as user recipients.
func (v *Vault) ExcludeAddresses(addrs ...core.Address) {
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, a := range addrs {
		v.excluded[a] = struct{}{}
	}
}

// IsRegistryContract reports whether addr is registered as an excluded token registry contract.
func (v *Vault) IsRegistryContract(addr core.Address) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	_, ok := v.excluded[addr]
	return ok
}

// IsLookalikeAddress reports whether candidate is a distinct address from existing
// that shares both the first 6 characters ("0x" plus 4 hex chars) and last 4 hex chars.
func IsLookalikeAddress(candidate, existing core.Address) bool {
	if candidate == existing {
		return false
	}
	c := candidate.LowerHex()
	e := existing.LowerHex()
	return c[:6] == e[:6] && c[len(c)-4:] == e[len(e)-4:]
}

// FindLookalikeContact checks candidate against contacts for address-poisoning lookalikes.
// Exact matches to an existing saved contact are never treated as lookalikes.
func FindLookalikeContact(candidate core.Address, contacts []Contact) (Contact, bool) {
	for _, c := range contacts {
		if c.Address == candidate {
			return Contact{}, false
		}
	}
	for _, c := range contacts {
		if IsLookalikeAddress(candidate, c.Address) {
			return c, true
		}
	}
	return Contact{}, false
}

// BindWallet binds or updates the fixed trusted [MY_WALLET] handle for the connected wallet.
func (v *Vault) BindWallet(addr core.Address, turnSeq int, nowMs int64) (TrustedRef, error) {
	return v.BindWalletEntity(addr, "", OriginUser, turnSeq, nowMs)
}

// BindWalletEntity binds or updates [MY_WALLET] with an optional Global Vault entity link.
func (v *Vault) BindWalletEntity(addr core.Address, entityID EntityID, origin SourceOrigin, turnSeq int, nowMs int64) (TrustedRef, error) {
	if addr.IsZero() {
		return TrustedRef{}, fmt.Errorf("%w: wallet address cannot be zero", ErrInvalidValue)
	}
	if turnSeq < 0 {
		return TrustedRef{}, fmt.Errorf("%w: negative turn_seq", ErrInvalidValue)
	}
	if entityID != "" && !entityID.Valid() {
		return TrustedRef{}, fmt.Errorf("%w: invalid entity_id %q", ErrInvalidValue, entityID)
	}
	if origin == "" {
		origin = OriginUser
	}
	if !origin.Valid() {
		return TrustedRef{}, fmt.Errorf("%w: invalid source_origin %q", ErrInvalidValue, origin)
	}

	v.mu.Lock()
	defer v.mu.Unlock()

	if _, excluded := v.excluded[addr]; excluded {
		return TrustedRef{}, ErrExcludedAddress
	}

	canonical := addr.Checksum()
	if v.wallet != "" {
		existing := v.byHandle[v.wallet]
		if existing != nil {
			oldKey := lookupKey{trustClass: TrustTrusted, kind: KindWallet, canonicalValue: existing.CanonicalValue}
			delete(v.byKey, oldKey)
			changedAddr := existing.CanonicalValue != canonical
			if existing.EntityID != "" && (changedAddr || (entityID != "" && existing.EntityID != entityID)) {
				delete(v.byEntity, existing.EntityID)
				existing.EntityID = ""
			}
			existing.CanonicalValue = canonical
			if entityID != "" {
				existing.EntityID = entityID
				v.byEntity[entityID] = existing.Handle
			}
			if existing.DisplayLabel == "" {
				existing.DisplayLabel = "your wallet"
			}
			if turnSeq > existing.TurnSeq {
				existing.TurnSeq = turnSeq
			}
			v.byKey[lookupKey{trustClass: TrustTrusted, kind: KindWallet, canonicalValue: canonical}] = existing.Handle
			return v.mintTrusted(existing), nil
		}
	}

	seq := v.nextSeq
	v.nextSeq++
	e := &Entry{
		SeqNum:         seq,
		Handle:         MyWalletHandle,
		TrustClass:     TrustTrusted,
		Kind:           KindWallet,
		CanonicalValue: canonical,
		DisplayLabel:   "your wallet",
		EntityID:       entityID,
		SourceOrigin:   origin,
		TurnSeq:        turnSeq,
		CreatedAtMs:    nowMs,
	}
	v.byHandle[e.Handle] = e
	v.byKey[lookupKey{trustClass: TrustTrusted, kind: KindWallet, canonicalValue: canonical}] = e.Handle
	if entityID != "" {
		v.byEntity[entityID] = e.Handle
	}
	v.wallet = e.Handle
	return v.mintTrusted(e), nil
}

// WalletAddress returns the bound [MY_WALLET] address if set.
func (v *Vault) WalletAddress() (core.Address, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.wallet == "" {
		return core.Address{}, false
	}
	e := v.byHandle[v.wallet]
	if e == nil {
		return core.Address{}, false
	}
	addr, err := core.ParseAddress(e.CanonicalValue)
	if err != nil {
		return core.Address{}, false
	}
	return addr, true
}

// RegisterTrustedAddress issues or reuses a trusted handle for an address from user input.
// If addr matches the bound [MY_WALLET] address, [MY_WALLET] is returned.
func (v *Vault) RegisterTrustedAddress(addr core.Address, turnSeq int, nowMs int64) (TrustedRef, error) {
	if turnSeq < 0 {
		return TrustedRef{}, fmt.Errorf("%w: negative turn_seq", ErrInvalidValue)
	}
	v.mu.Lock()
	defer v.mu.Unlock()

	if _, excluded := v.excluded[addr]; excluded {
		return TrustedRef{}, ErrExcludedAddress
	}

	canonical := addr.Checksum()
	if v.wallet != "" {
		if w := v.byHandle[v.wallet]; w != nil && w.CanonicalValue == canonical {
			if turnSeq > w.TurnSeq {
				w.TurnSeq = turnSeq
			}
			return v.mintTrusted(w), nil
		}
	}

	e := v.registerLocked(TrustTrusted, KindAddress, canonical, "", "", OriginUser, "", turnSeq, "", nowMs)
	return v.mintTrusted(e), nil
}

// RegisterTrustedContact issues or reuses a trusted [CONTACT_N] handle bound to contactID.
func (v *Vault) RegisterTrustedContact(addr core.Address, contactID string, turnSeq int, nowMs int64) (TrustedRef, error) {
	return v.RegisterContactEntity(addr, contactID, "", "", OriginContactBook, turnSeq, nowMs)
}

// RegisterContactEntity issues or reuses a trusted [CONTACT_N] handle linked to a Global Vault
// contact entity with a pinned display label and explicit provenance.
func (v *Vault) RegisterContactEntity(addr core.Address, contactID string, entityID EntityID, displayLabel string, origin SourceOrigin, turnSeq int, nowMs int64) (TrustedRef, error) {
	contactID = strings.TrimSpace(contactID)
	if contactID == "" && entityID == "" {
		return TrustedRef{}, fmt.Errorf("%w: contact ID or entity ID is required", ErrInvalidValue)
	}
	if contactID == "" {
		contactID = string(entityID)
	}
	if entityID != "" && !entityID.Valid() {
		return TrustedRef{}, fmt.Errorf("%w: invalid entity_id %q", ErrInvalidValue, entityID)
	}
	if origin == "" {
		origin = OriginContactBook
	}
	if !origin.Valid() {
		return TrustedRef{}, fmt.Errorf("%w: invalid source_origin %q", ErrInvalidValue, origin)
	}
	if turnSeq < 0 {
		return TrustedRef{}, fmt.Errorf("%w: negative turn_seq", ErrInvalidValue)
	}
	displayLabel = strings.Join(strings.Fields(norm.NFC.String(displayLabel)), " ")

	v.mu.Lock()
	defer v.mu.Unlock()

	if _, excluded := v.excluded[addr]; excluded {
		return TrustedRef{}, ErrExcludedAddress
	}

	canonical := addr.Checksum()
	if entityID != "" {
		if h, ok := v.byEntity[entityID]; ok {
			if existing := v.byHandle[h]; existing != nil && existing.Kind == KindContact && existing.CanonicalValue == canonical {
				if turnSeq > existing.TurnSeq {
					existing.TurnSeq = turnSeq
				}
				existing.ContactID = contactID
				if displayLabel != "" {
					existing.DisplayLabel = displayLabel
				}
				return v.mintTrusted(existing), nil
			}
		}
	}

	e := v.registerLocked(TrustTrusted, KindContact, canonical, displayLabel, entityID, origin, "", turnSeq, contactID, nowMs)
	// A contact saved again for the same address gets a new ID, entity ID, and label:
	// the handle follows it, stale entity index entries are removed, and drafts made under
	// the old contact ID still fail their dispatch check.
	contactChanged := e.ContactID != contactID
	e.ContactID = contactID
	if displayLabel != "" {
		e.DisplayLabel = displayLabel
	} else if contactChanged {
		e.DisplayLabel = ""
	}
	if e.EntityID != "" && (e.EntityID != entityID && (entityID != "" || contactChanged)) {
		delete(v.byEntity, e.EntityID)
		e.EntityID = ""
	}
	if entityID != "" {
		e.EntityID = entityID
		v.byEntity[entityID] = e.Handle
	}
	return v.mintTrusted(e), nil
}

// RegisterENSName issues or reuses a trusted [NAME_N] handle for a normalized .eth ENS name.
func (v *Vault) RegisterENSName(name string, turnSeq int, nowMs int64) (TrustedRef, error) {
	if turnSeq < 0 {
		return TrustedRef{}, fmt.Errorf("%w: negative turn_seq", ErrInvalidValue)
	}
	canonical, err := canonicalizeENSName(name)
	if err != nil {
		return TrustedRef{}, err
	}
	v.mu.Lock()
	defer v.mu.Unlock()

	e := v.registerLocked(TrustTrusted, KindENSName, canonical, canonical, "", OriginUser, "", turnSeq, "", nowMs)
	return v.mintTrusted(e), nil
}

// RegisterTrustedTx issues or reuses a trusted [TX_N] handle for a known or user-declared tx hash.
func (v *Vault) RegisterTrustedTx(txHash string, turnSeq int, nowMs int64) (TrustedRef, error) {
	if turnSeq < 0 {
		return TrustedRef{}, fmt.Errorf("%w: negative turn_seq", ErrInvalidValue)
	}
	canonical, err := canonicalizeTxHash(txHash)
	if err != nil {
		return TrustedRef{}, err
	}
	v.mu.Lock()
	defer v.mu.Unlock()

	e := v.registerLocked(TrustTrusted, KindTx, canonical, "", "", OriginUser, "", turnSeq, "", nowMs)
	return v.mintTrusted(e), nil
}

// RegisterTrustedURL issues or reuses a trusted [URL_N] handle for a user-typed URL.
func (v *Vault) RegisterTrustedURL(rawURL string, turnSeq int, nowMs int64) (TrustedRef, error) {
	if turnSeq < 0 {
		return TrustedRef{}, fmt.Errorf("%w: negative turn_seq", ErrInvalidValue)
	}
	canonical, err := canonicalizeURL(rawURL)
	if err != nil {
		return TrustedRef{}, err
	}
	v.mu.Lock()
	defer v.mu.Unlock()

	e := v.registerLocked(TrustTrusted, KindURL, canonical, "", "", OriginUser, "", turnSeq, "", nowMs)
	return v.mintTrusted(e), nil
}

// RegisterExternalAddress issues or reuses an isolated external [EXT_ADDR_N] handle.
// It never checks or deduplicates against trusted handles or [MY_WALLET].
func (v *Vault) RegisterExternalAddress(addr core.Address, turnSeq int, nowMs int64) (ExternalRef, error) {
	return v.RegisterExternalAddressWithOrigin(addr, OriginWeb, turnSeq, nowMs)
}

// RegisterExternalAddressWithOrigin issues or reuses an isolated external [EXT_ADDR_N] handle
// with explicit provenance (OriginWeb or OriginChainRead).
func (v *Vault) RegisterExternalAddressWithOrigin(addr core.Address, origin SourceOrigin, turnSeq int, nowMs int64) (ExternalRef, error) {
	if turnSeq < 0 {
		return ExternalRef{}, fmt.Errorf("%w: negative turn_seq", ErrInvalidValue)
	}
	if origin == "" {
		origin = OriginWeb
	}
	if !origin.Valid() {
		return ExternalRef{}, fmt.Errorf("%w: invalid source_origin %q", ErrInvalidValue, origin)
	}
	v.mu.Lock()
	defer v.mu.Unlock()

	if _, excluded := v.excluded[addr]; excluded {
		return ExternalRef{}, ErrExcludedAddress
	}

	e := v.registerLocked(TrustExternal, KindAddress, addr.Checksum(), "", "", origin, "", turnSeq, "", nowMs)
	return v.mintExternal(e), nil
}

// RegisterTrustedZkAddress issues or reuses a trusted [ZK_ADDR_N] handle for a 0zk
// address the user typed (DA-52).
func (v *Vault) RegisterTrustedZkAddress(addr core.ZkAddress, turnSeq int, nowMs int64) (TrustedRef, error) {
	if turnSeq < 0 {
		return TrustedRef{}, fmt.Errorf("%w: negative turn_seq", ErrInvalidValue)
	}
	if _, err := core.ParseZkAddress(addr.Raw); err != nil {
		return TrustedRef{}, fmt.Errorf("%w: %w", ErrInvalidValue, err)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	e := v.registerLocked(TrustTrusted, KindZkAddress, addr.Raw, "", "", OriginUser, "", turnSeq, "", nowMs)
	return v.mintTrusted(e), nil
}

// RegisterExternalZkAddress issues or reuses an isolated external [EXT_ZK_ADDR_N] handle.
func (v *Vault) RegisterExternalZkAddress(addr core.ZkAddress, turnSeq int, nowMs int64) (ExternalRef, error) {
	if turnSeq < 0 {
		return ExternalRef{}, fmt.Errorf("%w: negative turn_seq", ErrInvalidValue)
	}
	if _, err := core.ParseZkAddress(addr.Raw); err != nil {
		return ExternalRef{}, fmt.Errorf("%w: %w", ErrInvalidValue, err)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	e := v.registerLocked(TrustExternal, KindZkAddress, addr.Raw, "", "", OriginWeb, "", turnSeq, "", nowMs)
	return v.mintExternal(e), nil
}

// RegisterExternalTx issues or reuses an isolated external [EXT_TX_N] handle.
func (v *Vault) RegisterExternalTx(txHash string, turnSeq int, nowMs int64) (ExternalRef, error) {
	return v.RegisterExternalTxWithOrigin(txHash, OriginChainRead, turnSeq, nowMs)
}

// RegisterExternalTxWithOrigin issues or reuses an isolated external [EXT_TX_N] handle
// with explicit provenance.
func (v *Vault) RegisterExternalTxWithOrigin(txHash string, origin SourceOrigin, turnSeq int, nowMs int64) (ExternalRef, error) {
	if turnSeq < 0 {
		return ExternalRef{}, fmt.Errorf("%w: negative turn_seq", ErrInvalidValue)
	}
	if origin == "" {
		origin = OriginChainRead
	}
	if !origin.Valid() {
		return ExternalRef{}, fmt.Errorf("%w: invalid source_origin %q", ErrInvalidValue, origin)
	}
	canonical, err := canonicalizeTxHash(txHash)
	if err != nil {
		return ExternalRef{}, err
	}
	v.mu.Lock()
	defer v.mu.Unlock()

	e := v.registerLocked(TrustExternal, KindTx, canonical, "", "", origin, "", turnSeq, "", nowMs)
	return v.mintExternal(e), nil
}

// RegisterExternalURL issues or reuses an isolated external [EXT_URL_N] handle.
func (v *Vault) RegisterExternalURL(rawURL string, turnSeq int, nowMs int64) (ExternalRef, error) {
	return v.RegisterExternalURLWithOrigin(rawURL, OriginWeb, turnSeq, nowMs)
}

// RegisterExternalURLWithOrigin issues or reuses an isolated external [EXT_URL_N] handle
// with explicit provenance.
func (v *Vault) RegisterExternalURLWithOrigin(rawURL string, origin SourceOrigin, turnSeq int, nowMs int64) (ExternalRef, error) {
	if turnSeq < 0 {
		return ExternalRef{}, fmt.Errorf("%w: negative turn_seq", ErrInvalidValue)
	}
	if origin == "" {
		origin = OriginWeb
	}
	if !origin.Valid() {
		return ExternalRef{}, fmt.Errorf("%w: invalid source_origin %q", ErrInvalidValue, origin)
	}
	canonical, err := canonicalizeURL(rawURL)
	if err != nil {
		return ExternalRef{}, err
	}
	v.mu.Lock()
	defer v.mu.Unlock()

	e := v.registerLocked(TrustExternal, KindURL, canonical, "", "", origin, "", turnSeq, "", nowMs)
	return v.mintExternal(e), nil
}

// RegisterTypedAmount issues the trusted [AMT_N] handle for the digits of an amount the user
// typed. Equal digits keep one handle for the whole conversation, so an open draft and an
// older user message that pass the screen on every turn do not grow the vault.
func (v *Vault) RegisterTypedAmount(digits string, turnSeq int, nowMs int64) (TrustedRef, error) {
	if turnSeq < 0 {
		return TrustedRef{}, fmt.Errorf("%w: negative turn_seq", ErrInvalidValue)
	}
	if err := validateAmountValue(TrustTrusted, "", digits); err != nil {
		return TrustedRef{}, fmt.Errorf("%w: %v", ErrInvalidValue, err)
	}
	metaJSON, err := (AmountMeta{Origin: "typed"}).Encode()
	if err != nil {
		return TrustedRef{}, err
	}
	v.mu.Lock()
	defer v.mu.Unlock()

	e := v.registerLocked(TrustTrusted, KindAmount, digits, "", "", OriginUser, metaJSON, turnSeq, "", nowMs)
	return v.mintTrusted(e), nil
}

// RecordTypedAmount is RegisterTypedAmount for digits the user typed in a message: it also
// adds b to the bindings of the digits, so equal digits keep one handle and gain bindings.
// bindingsOnly marks a new record as held only for its bindings (AmountMeta.BindingsOnly);
// a record made without it, whose digits a model sees as a handle, never keeps the mark.
func (v *Vault) RecordTypedAmount(digits string, b TypedBinding, bindingsOnly bool, turnSeq int, nowMs int64) (TrustedRef, error) {
	v.mu.Lock()
	_, existed := v.byKey[lookupKey{trustClass: TrustTrusted, kind: KindAmount, canonicalValue: digits}]
	v.mu.Unlock()
	ref, err := v.RegisterTypedAmount(digits, turnSeq, nowMs)
	if err != nil {
		return TrustedRef{}, err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	e := v.byHandle[ref.Handle()]
	meta, err := ParseAmountMeta(e.AmountMeta)
	if err != nil {
		return TrustedRef{}, err
	}
	if meta.Origin != "typed" {
		return ref, nil
	}
	meta.TypedAssets = addBinding(meta.TypedAssets, b.Asset)
	meta.TypedFiat = addBinding(meta.TypedFiat, b.Fiat)
	switch {
	case !bindingsOnly:
		meta.BindingsOnly = false
	case !existed:
		meta.BindingsOnly = true
	}
	// A newly pasted amount stays marked pasted across turns until the user types it directly.
	switch {
	case !b.Pasted:
		meta.Pasted = false
	case !existed:
		meta.Pasted = true
	}
	if e.AmountMeta, err = meta.Encode(); err != nil {
		return TrustedRef{}, err
	}
	return ref, nil
}

// addBinding adds value to the sorted set list, unless it is empty or already there.
func addBinding(list []string, value string) []string {
	if value == "" {
		return list
	}
	i, found := slices.BinarySearch(list, value)
	if found {
		return list
	}
	return slices.Insert(list, i, value)
}

// RegisterStandingAmount issues or reuses a trusted [AMT_N] handle backed by a Global Vault
// standing amount entity (ent_a*). Standing amounts reuse by entityID within one conversation
// and mint independent handles across conversations for cross-session unlinkability.
func (v *Vault) RegisterStandingAmount(display string, entityID EntityID, displayLabel string, meta AmountMeta, origin SourceOrigin, turnSeq int, nowMs int64) (TrustedRef, error) {
	if !entityID.Valid() {
		return TrustedRef{}, fmt.Errorf("%w: standing amount requires valid entity_id", ErrInvalidValue)
	}
	if turnSeq < 0 {
		return TrustedRef{}, fmt.Errorf("%w: negative turn_seq", ErrInvalidValue)
	}
	if origin == "" {
		origin = OriginGlobalMemory
	}
	if !origin.Valid() {
		return TrustedRef{}, fmt.Errorf("%w: invalid source_origin %q", ErrInvalidValue, origin)
	}
	if err := validateAmountValue(TrustTrusted, entityID, display); err != nil {
		return TrustedRef{}, fmt.Errorf("%w: %v", ErrInvalidValue, err)
	}
	if meta.Origin == "" {
		meta.Origin = "standing"
	}
	metaJSON, err := meta.Encode()
	if err != nil {
		return TrustedRef{}, err
	}
	displayLabel = strings.Join(strings.Fields(norm.NFC.String(displayLabel)), " ")

	v.mu.Lock()
	defer v.mu.Unlock()

	if h, ok := v.byEntity[entityID]; ok {
		if existing := v.byHandle[h]; existing != nil && existing.Kind == KindAmount && existing.TrustClass == TrustTrusted {
			if turnSeq > existing.TurnSeq {
				existing.TurnSeq = turnSeq
			}
			return v.mintTrusted(existing), nil
		}
	}

	seq := v.nextSeq
	v.nextSeq++
	e := &Entry{
		SeqNum:         seq,
		Handle:         formatHandle(TrustTrusted, KindAmount, seq),
		TrustClass:     TrustTrusted,
		Kind:           KindAmount,
		CanonicalValue: display,
		DisplayLabel:   displayLabel,
		EntityID:       entityID,
		SourceOrigin:   origin,
		AmountMeta:     metaJSON,
		TurnSeq:        turnSeq,
		CreatedAtMs:    nowMs,
	}
	v.byHandle[e.Handle] = e
	v.byEntity[entityID] = e.Handle
	return v.mintTrusted(e), nil
}

// RegisterDerivedAmount issues a fresh derived [AMT_N] handle (TrustDerived, OriginCalc)
// for a symbolic calculator result. Each derivation gets its own fresh handle.
func (v *Vault) RegisterDerivedAmount(display string, meta AmountMeta, turnSeq int, nowMs int64) (DerivedAmountRef, error) {
	if turnSeq < 0 {
		return DerivedAmountRef{}, fmt.Errorf("%w: negative turn_seq", ErrInvalidValue)
	}
	if err := validateAmountValue(TrustDerived, "", display); err != nil {
		return DerivedAmountRef{}, fmt.Errorf("%w: %v", ErrInvalidValue, err)
	}
	if meta.Origin == "" {
		meta.Origin = "derived"
	}
	metaJSON, err := meta.Encode()
	if err != nil {
		return DerivedAmountRef{}, err
	}

	v.mu.Lock()
	defer v.mu.Unlock()

	seq := v.nextSeq
	v.nextSeq++
	e := &Entry{
		SeqNum:         seq,
		Handle:         formatHandle(TrustDerived, KindAmount, seq),
		TrustClass:     TrustDerived,
		Kind:           KindAmount,
		CanonicalValue: display,
		SourceOrigin:   OriginCalc,
		AmountMeta:     metaJSON,
		TurnSeq:        turnSeq,
		CreatedAtMs:    nowMs,
	}
	v.byHandle[e.Handle] = e
	return v.mintDerived(e), nil
}

// RegisterExternalAmount issues a new external [AMT_N] handle for the exact display form of
// a chain amount. Each call issues a fresh handle, so two handles never show that two chain
// amounts are equal.
func (v *Vault) RegisterExternalAmount(display string, turnSeq int, nowMs int64) (ExternalRef, error) {
	return v.RegisterExternalAmountWithMeta(display, AmountMeta{Origin: "chain_read"}, OriginChainRead, turnSeq, nowMs)
}

// RegisterExternalAmountWithMeta issues a fresh external [AMT_N] handle with explicit
// structured AmountMeta and provenance.
func (v *Vault) RegisterExternalAmountWithMeta(display string, meta AmountMeta, origin SourceOrigin, turnSeq int, nowMs int64) (ExternalRef, error) {
	if turnSeq < 0 {
		return ExternalRef{}, fmt.Errorf("%w: negative turn_seq", ErrInvalidValue)
	}
	if origin == "" {
		origin = OriginChainRead
	}
	if !origin.Valid() {
		return ExternalRef{}, fmt.Errorf("%w: invalid source_origin %q", ErrInvalidValue, origin)
	}
	if err := validateAmountValue(TrustExternal, "", display); err != nil {
		return ExternalRef{}, fmt.Errorf("%w: %v", ErrInvalidValue, err)
	}
	if meta.Origin == "" {
		meta.Origin = "chain_read"
	}
	metaJSON, err := meta.Encode()
	if err != nil {
		return ExternalRef{}, err
	}

	v.mu.Lock()
	defer v.mu.Unlock()

	seq := v.nextSeq
	v.nextSeq++
	e := &Entry{
		SeqNum:         seq,
		Handle:         formatHandle(TrustExternal, KindAmount, seq),
		TrustClass:     TrustExternal,
		Kind:           KindAmount,
		CanonicalValue: display,
		SourceOrigin:   origin,
		AmountMeta:     metaJSON,
		TurnSeq:        turnSeq,
		CreatedAtMs:    nowMs,
	}
	v.byHandle[e.Handle] = e
	return v.mintExternal(e), nil
}

// ProjectEntity projects a durable Global Vault entity (wallet, contact, or standing amount)
// into this session's handle table, reusing an existing session handle for ent.ID when present
// and otherwise minting a fresh session-local handle.
func (v *Vault) ProjectEntity(ent GlobalEntity, turnSeq int, nowMs int64) (TrustedRef, error) {
	if !ent.ID.Valid() {
		return TrustedRef{}, fmt.Errorf("%w: invalid entity_id %q", ErrInvalidValue, ent.ID)
	}
	switch ent.Kind {
	case "wallet":
		addr, err := core.ParseAddress(ent.CanonicalValue)
		if err != nil {
			return TrustedRef{}, fmt.Errorf("%w: %v", ErrInvalidValue, err)
		}
		return v.BindWalletEntity(addr, ent.ID, OriginGlobalMemory, turnSeq, nowMs)
	case "contact":
		addr, err := core.ParseAddress(ent.CanonicalValue)
		if err != nil {
			return TrustedRef{}, fmt.Errorf("%w: %v", ErrInvalidValue, err)
		}
		cid := ent.ContactID
		if cid == "" {
			cid = string(ent.ID)
		}
		return v.RegisterContactEntity(addr, cid, ent.ID, ent.Label, OriginGlobalMemory, turnSeq, nowMs)
	case "amount":
		meta, err := ParseAmountMeta(ent.MetaJSON)
		if err != nil {
			return TrustedRef{}, err
		}
		if meta.Origin == "" {
			meta.Origin = "standing"
		}
		return v.RegisterStandingAmount(ent.CanonicalValue, ent.ID, ent.Label, meta, OriginGlobalMemory, turnSeq, nowMs)
	default:
		return TrustedRef{}, fmt.Errorf("%w: unsupported global entity kind %q", ErrWrongKind, ent.Kind)
	}
}

// CanonicalizeForMemory rewrites durable session handles ([MY_WALLET], [CONTACT_N],
// standing [AMT_N] linked to a Global Vault EntityID) into canonical {{ent_*}} tokens
// and returns the rewritten text and ordered unique EntityIDs referenced.
// It fails closed with ErrUntrustedForMemory on any [EXT_*] handle, system marker,
// unknown handle, alias, or session-only handle without an EntityID.
func (v *Vault) CanonicalizeForMemory(text string) (string, []EntityID, error) {
	if SystemMarkerRe.MatchString(text) {
		return "", nil, fmt.Errorf("%w: system marker not allowed", ErrUntrustedForMemory)
	}

	v.mu.Lock()
	defer v.mu.Unlock()

	matches := ModelHandleRe.FindAllStringIndex(text, -1)
	if len(matches) == 0 {
		return text, nil, nil
	}

	var b strings.Builder
	b.Grow(len(text))
	var ids []EntityID
	seen := make(map[EntityID]bool)
	pos := 0

	for _, m := range matches {
		tok := text[m[0]:m[1]]
		e, ok := v.byHandle[tok]
		if !ok {
			return "", nil, fmt.Errorf("%w: unknown handle %s", ErrUntrustedForMemory, tok)
		}
		if e.TrustClass != TrustTrusted {
			return "", nil, fmt.Errorf("%w: handle %s has trust_class %s", ErrUntrustedForMemory, tok, e.TrustClass)
		}
		if !e.EntityID.Valid() {
			return "", nil, fmt.Errorf("%w: handle %s has no global entity_id", ErrUntrustedForMemory, tok)
		}
		b.WriteString(text[pos:m[0]])
		b.WriteString("{{")
		b.WriteString(string(e.EntityID))
		b.WriteString("}}")
		if !seen[e.EntityID] {
			seen[e.EntityID] = true
			ids = append(ids, e.EntityID)
		}
		pos = m[1]
	}
	b.WriteString(text[pos:])
	return b.String(), ids, nil
}

// LookupByEntityID returns the session vault entry already projected for entityID, if any.
func (v *Vault) LookupByEntityID(entityID EntityID) (Entry, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	h, ok := v.byEntity[entityID]
	if !ok {
		return Entry{}, false
	}
	e, ok := v.byHandle[h]
	if !ok {
		return Entry{}, false
	}
	return *e, true
}

// LookupContactByAddress returns the session-bound [CONTACT_N] TrustedRef for addr, if any.
func (v *Vault) LookupContactByAddress(addr core.Address) (TrustedRef, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	h, ok := v.byKey[lookupKey{trustClass: TrustTrusted, kind: KindContact, canonicalValue: addr.Checksum()}]
	if !ok {
		return TrustedRef{}, false
	}
	e, ok := v.byHandle[h]
	if !ok || e.TrustClass != TrustTrusted || e.Kind != KindContact {
		return TrustedRef{}, false
	}
	return v.mintTrusted(e), true
}

// LookupTypedAddress returns the session-bound [ADDR_N] TrustedRef for addr, if the user
// typed it in this conversation.
func (v *Vault) LookupTypedAddress(addr core.Address) (TrustedRef, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	h, ok := v.byKey[lookupKey{trustClass: TrustTrusted, kind: KindAddress, canonicalValue: addr.Checksum()}]
	if !ok {
		return TrustedRef{}, false
	}
	e, ok := v.byHandle[h]
	if !ok || e.TrustClass != TrustTrusted || e.Kind != KindAddress {
		return TrustedRef{}, false
	}
	return v.mintTrusted(e), true
}

// LookupTrustedTxByHash returns the session-bound [TX_N] TrustedRef for txHash, if any.
func (v *Vault) LookupTrustedTxByHash(txHash string) (TrustedRef, bool) {
	canonical, err := canonicalizeTxHash(txHash)
	if err != nil {
		return TrustedRef{}, false
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	h, ok := v.byKey[lookupKey{trustClass: TrustTrusted, kind: KindTx, canonicalValue: canonical}]
	if !ok {
		return TrustedRef{}, false
	}
	e, ok := v.byHandle[h]
	if !ok || e.TrustClass != TrustTrusted || e.Kind != KindTx {
		return TrustedRef{}, false
	}
	return v.mintTrusted(e), true
}

func (v *Vault) registerLocked(
	trust TrustClass,
	kind Kind,
	canonical string,
	displayLabel string,
	entityID EntityID,
	origin SourceOrigin,
	amountMeta string,
	turnSeq int,
	contactID string,
	nowMs int64,
) *Entry {
	key := lookupKey{trustClass: trust, kind: kind, canonicalValue: canonical}
	if handle, ok := v.byKey[key]; ok {
		existing := v.byHandle[handle]
		if turnSeq > existing.TurnSeq {
			existing.TurnSeq = turnSeq
		}
		if contactID != "" && existing.ContactID == "" {
			existing.ContactID = contactID
		}
		if displayLabel != "" && existing.DisplayLabel == "" {
			existing.DisplayLabel = displayLabel
		}
		if entityID != "" && existing.EntityID == "" {
			existing.EntityID = entityID
			v.byEntity[entityID] = existing.Handle
		}
		if amountMeta != "" && existing.AmountMeta == "" {
			existing.AmountMeta = amountMeta
		}
		return existing
	}

	seq := v.nextSeq
	v.nextSeq++
	handle := formatHandle(trust, kind, seq)
	e := &Entry{
		SeqNum:         seq,
		Handle:         handle,
		TrustClass:     trust,
		Kind:           kind,
		CanonicalValue: canonical,
		DisplayLabel:   displayLabel,
		EntityID:       entityID,
		SourceOrigin:   origin,
		AmountMeta:     amountMeta,
		TurnSeq:        turnSeq,
		ContactID:      contactID,
		CreatedAtMs:    nowMs,
	}
	v.byHandle[handle] = e
	v.byKey[key] = handle
	if entityID != "" {
		v.byEntity[entityID] = handle
	}
	return e
}

// aliasDigest computes a conversation-scoped irreversible digest for redaction-only aliases
// (EMAIL, PHONE, STREET, ACCOUNT_ID, ORDER_ID) so identical mentions reuse one handle across
// turns without storing raw PII in vault_entries (F4).
func aliasDigest(conversationID string, kind Kind, normalized string) string {
	h := sha256.New()
	h.Write([]byte(conversationID))
	h.Write([]byte{0})
	h.Write([]byte(kind))
	h.Write([]byte{0})
	h.Write([]byte(normalized))
	return "h:" + hex.EncodeToString(h.Sum(nil))
}

// RegisterAlias issues or reuses the alias handle for a private mention of kind. The same
// normalized mention keeps one alias for the whole conversation: KindPerson keeps its
// normalized value and display surface, while redaction-only aliases deduplicate via an
// irreversible conversation-salted SHA-256 digest in DisplayLabel (F4).
func (v *Vault) RegisterAlias(kind Kind, surface string, turnSeq int, nowMs int64) (string, error) {
	if !kind.IsAlias() {
		return "", ErrWrongKind
	}
	value := NormalizeAlias(surface)
	if kind == KindEmail {
		// An email has no spaces; a scan can break one across lines at the @.
		value = strings.Join(strings.Fields(value), "")
	}
	if value == "" || len(value) > 512 {
		return "", fmt.Errorf("%w: alias value must be 1 to 512 bytes", ErrInvalidValue)
	}
	if turnSeq < 0 {
		return "", fmt.Errorf("%w: negative turn_seq", ErrInvalidValue)
	}
	display := ""
	canonical := value
	if kind == KindPerson {
		display = strings.Join(strings.Fields(norm.NFC.String(surface)), " ")
	} else {
		// Use the salted digest as both dedup key and persisted DisplayLabel so the
		// canonical_value column stays empty in SQLite while handles stay stable across turns.
		digest := aliasDigest(v.conversationID, kind, value)
		canonical = digest
		display = digest
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	e := v.registerLocked(TrustAlias, kind, canonical, display, "", OriginUser, "", turnSeq, "", nowMs)
	return e.Handle, nil
}

// HasExternalAddress reports whether addr has been recorded as an untrusted [EXT_ADDR_N]
// entry in this conversation (from an attached document, web page, or chain read), even if
// the user later typed, pasted, or promoted the same address (G1/G2).
func (v *Vault) HasExternalAddress(addr core.Address) bool {
	if addr.IsZero() {
		return false
	}
	want := addr.Checksum()
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, e := range v.byHandle {
		if e.TrustClass == TrustExternal && e.Kind == KindAddress && e.CanonicalValue == want {
			return true
		}
	}
	return false
}

// LookupAlias returns the entry behind an alias handle. The value is empty when the alias
// is redaction-only and was loaded from storage.
func (v *Vault) LookupAlias(handle string) (Entry, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	e, ok := v.byHandle[handle]
	if !ok || e.TrustClass != TrustAlias {
		return Entry{}, false
	}
	return *e, true
}

// LookupTrustedHandle looks up a bracketed handle strictly within the trusted class.
// External, derived, alias, and unknown handles always return (zero, false).
func (v *Vault) LookupTrustedHandle(handle string) (TrustedRef, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()

	e, ok := v.byHandle[handle]
	if !ok || e.TrustClass != TrustTrusted {
		return TrustedRef{}, false
	}
	return v.mintTrusted(e), true
}

// ResolveTrusted resolves a compile-time TrustedRef to its canonical entry.
// It fails closed on unminted refs, cross-conversation refs, or non-trusted entries.
func (v *Vault) ResolveTrusted(ref TrustedRef) (Entry, error) {
	if !ref.minted || ref.conversationID != v.conversationID {
		return Entry{}, ErrInvalidRef
	}
	v.mu.Lock()
	defer v.mu.Unlock()

	e, ok := v.byHandle[ref.handle]
	if !ok {
		return Entry{}, ErrUnknownHandle
	}
	if e.TrustClass != TrustTrusted {
		return Entry{}, ErrWrongTrustClass
	}
	if e.SeqNum != ref.seqNum || e.Kind != ref.kind {
		return Entry{}, ErrInvalidRef
	}
	return *e, nil
}

// LookupExternalHandle looks up a bracketed handle strictly within the external class.
// Trusted, derived, alias, and unknown handles always return (zero, false).
func (v *Vault) LookupExternalHandle(handle string) (ExternalRef, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()

	e, ok := v.byHandle[handle]
	if !ok || e.TrustClass != TrustExternal {
		return ExternalRef{}, false
	}
	return v.mintExternal(e), true
}

// ResolveExternal resolves a compile-time ExternalRef to its canonical entry.
// It fails closed on unminted refs, cross-conversation refs, or non-external entries.
func (v *Vault) ResolveExternal(ref ExternalRef) (Entry, error) {
	if !ref.minted || ref.conversationID != v.conversationID {
		return Entry{}, ErrInvalidRef
	}
	v.mu.Lock()
	defer v.mu.Unlock()

	e, ok := v.byHandle[ref.handle]
	if !ok {
		return Entry{}, ErrUnknownHandle
	}
	if e.TrustClass != TrustExternal {
		return Entry{}, ErrWrongTrustClass
	}
	if e.SeqNum != ref.seqNum || e.Kind != ref.kind {
		return Entry{}, ErrInvalidRef
	}
	return *e, nil
}

// LookupDerivedAmountHandle looks up a bracketed handle strictly within the derived class.
func (v *Vault) LookupDerivedAmountHandle(handle string) (DerivedAmountRef, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()

	e, ok := v.byHandle[handle]
	if !ok || e.TrustClass != TrustDerived || e.Kind != KindAmount {
		return DerivedAmountRef{}, false
	}
	return v.mintDerived(e), true
}

// ResolveDerivedAmount resolves a compile-time DerivedAmountRef to its canonical entry.
func (v *Vault) ResolveDerivedAmount(ref DerivedAmountRef) (Entry, error) {
	if !ref.minted || ref.conversationID != v.conversationID {
		return Entry{}, ErrInvalidRef
	}
	v.mu.Lock()
	defer v.mu.Unlock()

	e, ok := v.byHandle[ref.handle]
	if !ok {
		return Entry{}, ErrUnknownHandle
	}
	if e.TrustClass != TrustDerived || e.Kind != KindAmount {
		return Entry{}, ErrWrongTrustClass
	}
	if e.SeqNum != ref.seqNum {
		return Entry{}, ErrInvalidRef
	}
	return *e, nil
}

// Entry returns the entry behind any handle, for local display and span labelling only.
// It mints no reference, so it grants no authority.
func (v *Vault) Entry(handle string) (Entry, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	e, ok := v.byHandle[handle]
	if !ok {
		return Entry{}, false
	}
	return *e, true
}

// HasHandle reports whether handle is currently registered in any trust class.
func (v *Vault) HasHandle(handle string) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	_, ok := v.byHandle[handle]
	return ok
}

// TouchTrusted updates a trusted entry's current-turn binding sequence number.
func (v *Vault) TouchTrusted(ref TrustedRef, turnSeq int) error {
	if !ref.minted || ref.conversationID != v.conversationID {
		return ErrInvalidRef
	}
	if turnSeq < 0 {
		return fmt.Errorf("%w: negative turn_seq", ErrInvalidValue)
	}
	v.mu.Lock()
	defer v.mu.Unlock()

	e, ok := v.byHandle[ref.handle]
	if !ok {
		return ErrUnknownHandle
	}
	if e.TrustClass != TrustTrusted {
		return ErrWrongTrustClass
	}
	if e.SeqNum != ref.seqNum || e.Kind != ref.kind {
		return ErrInvalidRef
	}
	if turnSeq > e.TurnSeq {
		e.TurnSeq = turnSeq
	}
	return nil
}

// PromoteToTrusted converts an ExternalRef into a new TrustedRef via an explicit UI
// promotion action. The original external entry stays intact for transcript history.
// Address promotions run an address-poisoning lookalike check against existing contacts.
func (v *Vault) PromoteToTrusted(ref ExternalRef, promo UIPromotion) (TrustedRef, error) {
	if strings.TrimSpace(promo.Reason) == "" {
		return TrustedRef{}, ErrPromotionReasonRequired
	}
	if !ref.minted || ref.conversationID != v.conversationID {
		return TrustedRef{}, ErrInvalidRef
	}
	if promo.TurnSeq < 0 {
		return TrustedRef{}, fmt.Errorf("%w: negative turn_seq", ErrInvalidValue)
	}
	if promo.EntityID != "" && !promo.EntityID.Valid() {
		return TrustedRef{}, fmt.Errorf("%w: invalid entity_id %q", ErrInvalidValue, promo.EntityID)
	}

	v.mu.Lock()
	defer v.mu.Unlock()

	ext, ok := v.byHandle[ref.handle]
	if !ok {
		return TrustedRef{}, ErrUnknownHandle
	}
	if ext.TrustClass != TrustExternal {
		return TrustedRef{}, ErrWrongTrustClass
	}
	if ext.SeqNum != ref.seqNum || ext.Kind != ref.kind {
		return TrustedRef{}, ErrInvalidRef
	}

	switch ext.Kind {
	case KindAddress:
		addr, err := core.ParseAddress(ext.CanonicalValue)
		if err != nil {
			return TrustedRef{}, fmt.Errorf("%w: %v", ErrInvalidValue, err)
		}
		if _, excluded := v.excluded[addr]; excluded {
			return TrustedRef{}, ErrExcludedAddress
		}
		targetKind := promo.TargetKind
		if targetKind == "" {
			targetKind = KindAddress
		}
		if targetKind != KindAddress && targetKind != KindContact {
			return TrustedRef{}, ErrWrongKind
		}
		contactID := strings.TrimSpace(promo.ContactID)
		if targetKind == KindContact && contactID == "" && promo.EntityID == "" {
			return TrustedRef{}, fmt.Errorf("%w: contact ID is required when promoting to contact", ErrInvalidValue)
		}
		if targetKind == KindContact && contactID == "" {
			contactID = string(promo.EntityID)
		}

		// Combine caller-supplied saved contacts with any contacts already vaulted in this conversation.
		allContacts := make([]Contact, 0, len(promo.ExistingContacts)+4)
		allContacts = append(allContacts, promo.ExistingContacts...)
		for _, e := range v.byHandle {
			if e.TrustClass == TrustTrusted && e.Kind == KindContact {
				if cAddr, cErr := core.ParseAddress(e.CanonicalValue); cErr == nil {
					allContacts = append(allContacts, Contact{
						ID:       e.ContactID,
						EntityID: e.EntityID,
						Label:    e.DisplayLabel,
						Address:  cAddr,
					})
				}
			}
		}
		if lookalike, found := FindLookalikeContact(addr, allContacts); found {
			return TrustedRef{}, fmt.Errorf("%w: resembles contact %s", ErrLookalikeAddress, lookalike.ID)
		}

		if targetKind == KindAddress && v.wallet != "" {
			if w := v.byHandle[v.wallet]; w != nil && w.CanonicalValue == addr.Checksum() {
				if promo.TurnSeq > w.TurnSeq {
					w.TurnSeq = promo.TurnSeq
				}
				return v.mintTrusted(w), nil
			}
		}
		origin := promo.SourceOrigin
		if origin == "" {
			if targetKind == KindContact {
				origin = OriginContactBook
			} else {
				origin = OriginUser
			}
		}
		if !origin.Valid() {
			return TrustedRef{}, fmt.Errorf("%w: invalid source_origin %q", ErrInvalidValue, origin)
		}
		displayLabel := strings.Join(strings.Fields(norm.NFC.String(promo.DisplayLabel)), " ")
		e := v.registerLocked(TrustTrusted, targetKind, addr.Checksum(), displayLabel, promo.EntityID, origin, "", promo.TurnSeq, contactID, promo.NowMs)
		return v.mintTrusted(e), nil

	case KindTx:
		if promo.TargetKind != "" && promo.TargetKind != KindTx {
			return TrustedRef{}, ErrWrongKind
		}
		e := v.registerLocked(TrustTrusted, KindTx, ext.CanonicalValue, "", "", OriginUser, "", promo.TurnSeq, "", promo.NowMs)
		return v.mintTrusted(e), nil

	case KindURL:
		if promo.TargetKind != "" && promo.TargetKind != KindURL {
			return TrustedRef{}, ErrWrongKind
		}
		e := v.registerLocked(TrustTrusted, KindURL, ext.CanonicalValue, "", "", OriginUser, "", promo.TurnSeq, "", promo.NowMs)
		return v.mintTrusted(e), nil

	default:
		return TrustedRef{}, ErrWrongKind
	}
}

// KnownAddresses returns all trusted Ethereum addresses currently stored in the vault
// (bound wallet, trusted addresses, and saved contacts) for secret-derivation checks.
func (v *Vault) KnownAddresses() []core.Address {
	v.mu.Lock()
	defer v.mu.Unlock()

	seen := make(map[core.Address]struct{})
	var out []core.Address
	for _, e := range v.byHandle {
		if e.TrustClass != TrustTrusted {
			continue
		}
		if e.Kind != KindWallet && e.Kind != KindAddress && e.Kind != KindContact {
			continue
		}
		addr, err := core.ParseAddress(e.CanonicalValue)
		if err != nil {
			continue
		}
		if _, ok := seen[addr]; !ok {
			seen[addr] = struct{}{}
			out = append(out, addr)
		}
	}
	return out
}

// Snapshot returns a sorted deep copy of the vault's handle state for rollback or persistence.
func (v *Vault) Snapshot() Snapshot {
	v.mu.Lock()
	defer v.mu.Unlock()

	entries := make([]Entry, 0, len(v.byHandle))
	for _, e := range v.byHandle {
		entries = append(entries, *e)
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].SeqNum < entries[j].SeqNum
	})
	return Snapshot{
		ConversationID: v.conversationID,
		NextSeq:        v.nextSeq,
		Entries:        entries,
	}
}

// Restore validates snap fail-closed and atomically replaces the vault's in-memory state.
// Static excluded registry contract addresses are preserved across Restore.
func (v *Vault) Restore(snap Snapshot) error {
	if snap.ConversationID != v.conversationID {
		return fmt.Errorf("%w: conversation ID mismatch", ErrInvalidSnapshot)
	}
	if snap.NextSeq < 1 {
		return fmt.Errorf("%w: nextSeq must be >= 1", ErrInvalidSnapshot)
	}

	byHandle := make(map[string]*Entry, len(snap.Entries))
	byKey := make(map[lookupKey]string, len(snap.Entries))
	byEntity := make(map[EntityID]string, len(snap.Entries))
	seenSeq := make(map[int]struct{}, len(snap.Entries))
	walletHandle := ""

	for _, raw := range snap.Entries {
		e := raw
		if e.SourceOrigin == "" {
			e.SourceOrigin = OriginUser
		}
		if e.SeqNum < 1 || e.SeqNum >= snap.NextSeq {
			return fmt.Errorf("%w: seq_num %d out of range [1, %d)", ErrInvalidSnapshot, e.SeqNum, snap.NextSeq)
		}
		if !e.TrustClass.Valid() || !e.Kind.Valid() || !e.SourceOrigin.Valid() {
			return fmt.Errorf("%w: invalid trust_class, kind, or source_origin at seq %d", ErrInvalidSnapshot, e.SeqNum)
		}
		if e.EntityID != "" && !e.EntityID.Valid() {
			return fmt.Errorf("%w: invalid entity_id %q at seq %d", ErrInvalidSnapshot, e.EntityID, e.SeqNum)
		}
		if e.AmountMeta != "" && !json.Valid([]byte(e.AmountMeta)) {
			return fmt.Errorf("%w: invalid amount_meta JSON at seq %d", ErrInvalidSnapshot, e.SeqNum)
		}
		if e.TurnSeq < 0 {
			return fmt.Errorf("%w: negative turn_seq at seq %d", ErrInvalidSnapshot, e.SeqNum)
		}
		if _, dup := seenSeq[e.SeqNum]; dup {
			return fmt.Errorf("%w: duplicate seq_num %d", ErrInvalidSnapshot, e.SeqNum)
		}
		seenSeq[e.SeqNum] = struct{}{}

		expectedHandle, err := validateAndExpectedHandle(e.TrustClass, e.Kind, e.SeqNum)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidSnapshot, err)
		}
		if e.Handle != expectedHandle {
			return fmt.Errorf("%w: handle %q does not match expected %q", ErrInvalidSnapshot, e.Handle, expectedHandle)
		}
		if _, dup := byHandle[e.Handle]; dup {
			return fmt.Errorf("%w: duplicate handle %q", ErrInvalidSnapshot, e.Handle)
		}
		if err := validateCanonicalValue(e.TrustClass, e.Kind, e.EntityID, e.CanonicalValue); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidSnapshot, err)
		}
		if e.Kind == KindWallet {
			walletHandle = e.Handle
		}

		copyEntry := e
		byHandle[e.Handle] = &copyEntry
		if e.EntityID != "" {
			if prev, ok := byEntity[e.EntityID]; !ok || byHandle[prev].SeqNum > e.SeqNum {
				byEntity[e.EntityID] = e.Handle
			}
		}
		if e.CanonicalValue != "" && (e.Kind != KindAmount || (e.TrustClass == TrustTrusted && e.EntityID == "")) {
			key := lookupKey{trustClass: e.TrustClass, kind: e.Kind, canonicalValue: e.CanonicalValue}
			if h, ok := byKey[key]; !ok || byHandle[h].SeqNum > e.SeqNum {
				byKey[key] = e.Handle
			}
		} else if e.TrustClass == TrustAlias && !e.Kind.KeepsValue() && strings.HasPrefix(e.DisplayLabel, "h:") {
			key := lookupKey{trustClass: e.TrustClass, kind: e.Kind, canonicalValue: e.DisplayLabel}
			if h, ok := byKey[key]; !ok || byHandle[h].SeqNum > e.SeqNum {
				byKey[key] = e.Handle
			}
		}
	}

	v.mu.Lock()
	defer v.mu.Unlock()
	v.nextSeq = snap.NextSeq
	v.byHandle = byHandle
	v.byKey = byKey
	v.byEntity = byEntity
	v.wallet = walletHandle
	return nil
}

func (v *Vault) mintTrusted(e *Entry) TrustedRef {
	return TrustedRef{
		conversationID: v.conversationID,
		handle:         e.Handle,
		kind:           e.Kind,
		seqNum:         e.SeqNum,
		minted:         true,
	}
}

func (v *Vault) mintExternal(e *Entry) ExternalRef {
	return ExternalRef{
		conversationID: v.conversationID,
		handle:         e.Handle,
		kind:           e.Kind,
		seqNum:         e.SeqNum,
		minted:         true,
	}
}

func (v *Vault) mintDerived(e *Entry) DerivedAmountRef {
	return DerivedAmountRef{
		conversationID: v.conversationID,
		handle:         e.Handle,
		seqNum:         e.SeqNum,
		minted:         true,
	}
}

func formatHandle(trust TrustClass, kind Kind, seq int) string {
	if trust == TrustTrusted && kind == KindWallet {
		return MyWalletHandle
	}
	num := strconv.Itoa(seq)
	if kind == KindAmount && (trust == TrustTrusted || trust == TrustExternal || trust == TrustDerived) {
		return "[AMT_" + num + "]"
	}
	if trust == TrustAlias {
		if prefix, ok := aliasPrefix[kind]; ok {
			return "[" + prefix + "_" + num + "]"
		}
		return ""
	}
	if trust == TrustTrusted {
		switch kind {
		case KindAddress:
			return "[ADDR_" + num + "]"
		case KindContact:
			return "[CONTACT_" + num + "]"
		case KindENSName:
			return "[NAME_" + num + "]"
		case KindTx:
			return "[TX_" + num + "]"
		case KindURL:
			return "[URL_" + num + "]"
		case KindZkAddress:
			return "[ZK_ADDR_" + num + "]"
		}
	}
	if trust == TrustExternal {
		switch kind {
		case KindAddress:
			return "[EXT_ADDR_" + num + "]"
		case KindTx:
			return "[EXT_TX_" + num + "]"
		case KindURL:
			return "[EXT_URL_" + num + "]"
		case KindZkAddress:
			return "[EXT_ZK_ADDR_" + num + "]"
		}
	}
	return ""
}

func validateAndExpectedHandle(trust TrustClass, kind Kind, seq int) (string, error) {
	if trust == TrustExternal && (kind == KindWallet || kind == KindContact || kind == KindENSName) {
		return "", fmt.Errorf("external entries cannot have kind %s", kind)
	}
	if trust == TrustDerived && kind != KindAmount {
		return "", fmt.Errorf("derived entries must have kind %s, got %s", KindAmount, kind)
	}
	if (trust == TrustAlias) != kind.IsAlias() {
		return "", fmt.Errorf("trust class %s cannot have kind %s", trust, kind)
	}
	h := formatHandle(trust, kind, seq)
	if h == "" {
		return "", fmt.Errorf("unsupported trust=%s kind=%s", trust, kind)
	}
	return h, nil
}

func validateCanonicalValue(trust TrustClass, kind Kind, entityID EntityID, val string) error {
	switch kind {
	case KindWallet, KindAddress, KindContact:
		addr, err := core.ParseAddress(val)
		if err != nil {
			return fmt.Errorf("invalid address canonical value: %w", err)
		}
		if kind == KindWallet && addr.IsZero() {
			return errors.New("wallet canonical address cannot be zero")
		}
		if val != addr.Checksum() {
			return errors.New("address canonical value must be EIP-55 checksummed")
		}
		return nil
	case KindENSName:
		canon, err := canonicalizeENSName(val)
		if err != nil {
			return err
		}
		if val != canon {
			return errors.New("ens_name canonical value must be lowercase normalized")
		}
		return nil
	case KindTx:
		canon, err := canonicalizeTxHash(val)
		if err != nil {
			return err
		}
		if val != canon {
			return errors.New("tx hash canonical value must be lowercase 0x-prefixed")
		}
		return nil
	case KindURL:
		_, err := canonicalizeURL(val)
		return err
	case KindAmount:
		return validateAmountValue(trust, entityID, val)
	case KindZkAddress:
		_, err := core.ParseZkAddress(val)
		return err
	default:
		if !kind.IsAlias() {
			return ErrWrongKind
		}
		if val == "" && !kind.KeepsValue() {
			return nil
		}
		if val == "" || len(val) > 512 || val != NormalizeAlias(val) {
			return errors.New("alias canonical value must be a normalized mention")
		}
		return nil
	}
}

func validateAmountValue(trust TrustClass, entityID EntityID, val string) error {
	switch trust {
	case TrustTrusted:
		if entityID != "" {
			if len(val) > 128 || !displayAmountRe.MatchString(val) {
				return errors.New("standing amount must be a trimmed decimal and a symbol, at most 128 bytes")
			}
			return nil
		}
		if len(val) > 64 || !typedAmountRe.MatchString(val) {
			return errors.New("typed amount must be digits with . or , separators, at most 64 bytes")
		}
	case TrustExternal:
		if len(val) > 128 || !displayAmountRe.MatchString(val) {
			return errors.New("chain amount must be a trimmed decimal and a symbol, at most 128 bytes")
		}
	case TrustDerived:
		if len(val) > 128 || (!displayAmountRe.MatchString(val) && !typedAmountRe.MatchString(val)) {
			return errors.New("derived amount must be a trimmed decimal (optionally with symbol), at most 128 bytes")
		}
	default:
		return fmt.Errorf("trust class %s cannot hold an amount", trust)
	}
	return nil
}

func canonicalizeENSName(raw string) (string, error) {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if trimmed == "" || len(trimmed) > 255 || !strings.HasSuffix(trimmed, ".eth") {
		return "", fmt.Errorf("%w: ens_name must end with .eth and be <= 255 bytes", ErrInvalidValue)
	}
	for _, r := range trimmed {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return "", fmt.Errorf("%w: ens_name contains whitespace or control characters", ErrInvalidValue)
		}
	}
	return trimmed, nil
}

func canonicalizeTxHash(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(trimmed, "0x") || strings.HasPrefix(trimmed, "0X") {
		trimmed = trimmed[2:]
	}
	if len(trimmed) != 64 {
		return "", fmt.Errorf("%w: tx hash must be 64 hex characters", ErrInvalidValue)
	}
	allZero := true
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return "", fmt.Errorf("%w: tx hash contains non-hex character", ErrInvalidValue)
		}
		if c != '0' {
			allZero = false
		}
	}
	if allZero {
		return "", fmt.Errorf("%w: tx hash cannot be all zeros", ErrInvalidValue)
	}
	return "0x" + strings.ToLower(trimmed), nil
}

func canonicalizeURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > 4096 {
		return "", fmt.Errorf("%w: url must be non-empty and <= 4096 bytes", ErrInvalidValue)
	}
	low := strings.ToLower(trimmed)
	if !strings.HasPrefix(low, "http://") && !strings.HasPrefix(low, "https://") {
		return "", fmt.Errorf("%w: url must start with http:// or https://", ErrInvalidValue)
	}
	for _, r := range trimmed {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return "", fmt.Errorf("%w: url contains whitespace or control characters", ErrInvalidValue)
		}
	}
	return trimmed, nil
}
