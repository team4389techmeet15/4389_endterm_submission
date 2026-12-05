package thread

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"accesslayer/internal/core"
	"accesslayer/internal/privacy/screen"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"

	"golang.org/x/text/unicode/norm"
)

var (
	// ErrUntrustedHandle is returned when a handle belongs to a trust class or kind not
	// permitted for the requested capability (for example [EXT_ADDR_N] or [PERSON_N]).
	ErrUntrustedHandle = errors.New("resolver: untrusted or disallowed handle")
	// ErrWalletChanged is returned when the connected wallet changed or disconnected since binding.
	ErrWalletChanged = errors.New("resolver: active wallet changed or disconnected")
	// ErrContactChanged is returned when a saved contact was deleted or its address changed since binding.
	ErrContactChanged = errors.New("resolver: saved contact changed or was deleted")
	// ErrSelfTransfer is returned when a payment recipient resolves to the user's own wallet.
	ErrSelfTransfer = errors.New("resolver: payment recipient cannot be your own wallet")
	// ErrExternalAmount is returned when a payment path receives a raw external chain [AMT_N].
	ErrExternalAmount = errors.New("resolver: external chain amount cannot be used as payment amount")
	// ErrAssetMismatch is returned when a resolved [AMT_N] carries a different asset than requested.
	ErrAssetMismatch = errors.New("resolver: amount handle asset does not match requested asset")
	// ErrEgressBlocked is returned when outbound text leaks a secret, handle, session value, or Global Vault entity.
	ErrEgressBlocked = errors.New("resolver: outbound egress blocked by privacy guard")
	// ErrContactsUnavailable is returned when the saved contacts for the lookalike check
	// cannot be read, so the check fails closed instead of passing on a short list.
	ErrContactsUnavailable = errors.New("resolver: saved contacts could not be read for the lookalike check")
)

// ResolverConfig configures a capability-typed execution-time Resolver.
type ResolverConfig struct {
	// ActiveWallet optionally overrides store.GetWalletState for live wallet checks.
	ActiveWallet func(ctx context.Context) (core.Address, bool, error)
	// ExpectedWallet optionally pins the wallet address captured at turn start (TOCTOU guard).
	ExpectedWallet core.Address
	// PinWallet, when true, requires the active wallet to match ExpectedWallet even when
	// ExpectedWallet is zero (meaning no wallet was connected at turn start).
	PinWallet bool
	// ExtraSecrets returns configured credential literals (API keys, private URLs) to block on egress.
	ExtraSecrets func() []string
	// ExtraProtected returns additional literal strings (such as typed ENS names or raw spans) to block on egress.
	ExtraProtected func() []string
	// LookupENS optionally resolves a [NAME_N] handle to its normalized ENS name.
	LookupENS func(ctx context.Context, handle string) (string, error)
}

// Resolver is the unified execution-time decryptor used by tool handlers.
// Every method enforces trust-class, live-state, and lookalike invariants before returning
// decrypted values to Go execution code.
type Resolver struct {
	coord *Coordinator
	cfg   ResolverConfig
}

// Resolver constructs a capability-typed execution-time Resolver bound to c.
func (c *Coordinator) Resolver(cfg ResolverConfig) *Resolver {
	return &Resolver{coord: c, cfg: cfg}
}

// ResolvedRecipient is the verified output of ResolvePaymentRecipient.
type ResolvedRecipient struct {
	Ref          vault.TrustedRef
	Address      core.Address
	Kind         vault.Kind
	ContactID    string
	EntityID     vault.EntityID
	DisplayLabel string
}

// ResolvedAmount is the verified output of ResolveAmount.
type ResolvedAmount struct {
	Handle     string
	Decimal    string // normalized decimal digits (commas stripped, no symbol)
	Display    string // original canonical value stored in the vault
	Asset      string // asset symbol if present in value or AmountMeta
	Decimals   uint8
	BaseUnits  *big.Int // exact integer base units when decimals known / parseable
	TrustClass vault.TrustClass
	Meta       vault.AmountMeta
}

// ResolveReadAccount resolves a read-only account handle ([MY_WALLET], [CONTACT_N], or [ADDR_N]).
// It verifies live wallet state for [MY_WALLET], checks contact snapshot consistency for [CONTACT_N],
// and rejects [PERSON_N], [EXT_ADDR_N], and unknown handles.
func (r *Resolver) ResolveReadAccount(ctx context.Context, handle string) (core.Address, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if handle == vault.MyWalletHandle {
		ref, ok := r.coord.LookupTrustedHandle(vault.MyWalletHandle)
		if !ok {
			return core.Address{}, ErrWalletChanged
		}
		entry, err := r.coord.ResolveTrusted(ref)
		if err != nil {
			return core.Address{}, ErrWalletChanged
		}
		vaultAddr, err := entry.Address()
		if err != nil {
			return core.Address{}, ErrWalletChanged
		}
		liveAddr, hasWallet, err := r.activeWallet(ctx)
		if err != nil {
			return core.Address{}, err
		}
		if !hasWallet || liveAddr != vaultAddr {
			return core.Address{}, ErrWalletChanged
		}
		if (r.cfg.PinWallet || !r.cfg.ExpectedWallet.IsZero()) && liveAddr != r.cfg.ExpectedWallet {
			return core.Address{}, ErrWalletChanged
		}
		return liveAddr, nil
	}

	ref, ok := r.coord.LookupTrustedHandle(handle)
	if !ok {
		return core.Address{}, fmt.Errorf("%w: %s", ErrUntrustedHandle, handle)
	}
	entry, err := r.coord.ResolveTrusted(ref)
	if err != nil {
		return core.Address{}, fmt.Errorf("%w: %v", ErrUntrustedHandle, err)
	}
	if entry.Kind != vault.KindContact && entry.Kind != vault.KindAddress {
		return core.Address{}, fmt.Errorf("%w: kind %s is not a readable account", ErrUntrustedHandle, entry.Kind)
	}
	addr, err := entry.Address()
	if err != nil {
		return core.Address{}, err
	}
	if entry.Kind == vault.KindContact {
		if err := r.verifyContactConsistent(ctx, entry, addr); err != nil {
			return core.Address{}, err
		}
	}
	return addr, nil
}

// ResolvePaymentRecipient strictly resolves a payable TrustedRef ([CONTACT_N] or [ADDR_N]).
// It refuses [EXT_ADDR_N], [PERSON_N], [MY_WALLET], self-transfers, excluded registry
// contracts, deleted/mutated contacts, and address-poisoning lookalikes.
func (r *Resolver) ResolvePaymentRecipient(ctx context.Context, handle string) (ResolvedRecipient, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if handle == vault.MyWalletHandle {
		return ResolvedRecipient{}, ErrSelfTransfer
	}
	ref, ok := r.coord.LookupTrustedHandle(handle)
	if !ok {
		return ResolvedRecipient{}, fmt.Errorf("%w: %s", ErrUntrustedHandle, handle)
	}
	entry, err := r.coord.ResolveTrusted(ref)
	if err != nil {
		return ResolvedRecipient{}, fmt.Errorf("%w: %v", ErrUntrustedHandle, err)
	}
	if entry.Kind != vault.KindContact && entry.Kind != vault.KindAddress {
		if entry.Kind == vault.KindWallet {
			return ResolvedRecipient{}, ErrSelfTransfer
		}
		return ResolvedRecipient{}, fmt.Errorf("%w: kind %s is not a payable recipient", ErrUntrustedHandle, entry.Kind)
	}
	addr, err := entry.Address()
	if err != nil {
		return ResolvedRecipient{}, err
	}
	if r.coord.isExcluded(addr) {
		return ResolvedRecipient{}, vault.ErrExcludedAddress
	}
	// Refuse self-transfer against live wallet and bound [MY_WALLET].
	if wAddr, ok := r.coord.walletAddress(); ok && wAddr == addr {
		return ResolvedRecipient{}, ErrSelfTransfer
	}
	if liveAddr, hasWallet, err := r.activeWallet(ctx); err != nil {
		return ResolvedRecipient{}, err
	} else if hasWallet && liveAddr == addr {
		return ResolvedRecipient{}, ErrSelfTransfer
	}

	if entry.Kind == vault.KindContact {
		if err := r.verifyContactConsistent(ctx, entry, addr); err != nil {
			return ResolvedRecipient{}, err
		}
	}

	// Run FindLookalikeContact against all saved contacts (contacts table + global_entities).
	contacts, err := r.allSavedContacts(ctx)
	if err != nil {
		return ResolvedRecipient{}, err
	}
	if lookalike, found := vault.FindLookalikeContact(addr, contacts); found {
		return ResolvedRecipient{}, fmt.Errorf("%w: resembles contact %s", vault.ErrLookalikeAddress, lookalike.Label)
	}

	return ResolvedRecipient{
		Ref:          ref,
		Address:      addr,
		Kind:         entry.Kind,
		ContactID:    entry.ContactID,
		EntityID:     entry.EntityID,
		DisplayLabel: entry.DisplayLabel,
	}, nil
}

// ResolveENSName resolves a [NAME_N] handle via session vault (KindENSName), LookupENS callback,
// or store.LookupENSName.
func (r *Resolver) ResolveENSName(ctx context.Context, handle string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if !vault.NameHandleFullRe.MatchString(handle) {
		return "", fmt.Errorf("%w: %s is not a valid [NAME_N] handle", ErrUntrustedHandle, handle)
	}
	if ref, ok := r.coord.LookupTrustedHandle(handle); ok {
		if entry, err := r.coord.ResolveTrusted(ref); err == nil && entry.Kind == vault.KindENSName {
			return entry.CanonicalValue, nil
		}
	}
	if r.cfg.LookupENS != nil {
		if name, err := r.cfg.LookupENS(ctx, handle); err == nil && name != "" {
			return name, nil
		}
	}
	ensRec, err := r.coord.store.LookupENSName(ctx, r.coord.conversationID, handle)
	if err != nil {
		return "", fmt.Errorf("%w: %v", vault.ErrUnknownHandle, err)
	}
	return ensRec.Name, nil
}

var (
	resolverPlainDecimalRe = regexp.MustCompile(`^(?:0|[1-9][0-9]*)(?:\.[0-9]+)?$`)
	resolverCommaGroupedRe = regexp.MustCompile(`^[0-9]{1,3}(?:,[0-9]{3})+(?:\.[0-9]+)?$`)
)

// ResolveAmount resolves an [AMT_N] handle to exact decimal, big.Int base units, trust class,
// and AmountMeta. When paymentOnly is true, only TrustTrusted and TrustDerived are accepted;
// raw TrustExternal chain amounts are rejected with ErrExternalAmount.
func (r *Resolver) ResolveAmount(ctx context.Context, handle string, asset string, decimals uint8, paymentOnly bool) (ResolvedAmount, error) {
	if !vault.AmountHandleFullRe.MatchString(handle) {
		return ResolvedAmount{}, fmt.Errorf("%w: %s is not a valid [AMT_N] handle", ErrUntrustedHandle, handle)
	}
	entry, ok := r.coord.Entry(handle)
	if !ok || entry.Kind != vault.KindAmount {
		return ResolvedAmount{}, fmt.Errorf("%w: %s", vault.ErrUnknownHandle, handle)
	}
	if paymentOnly && entry.TrustClass != vault.TrustTrusted && entry.TrustClass != vault.TrustDerived {
		return ResolvedAmount{}, fmt.Errorf("%w: %s has trust_class %s", ErrExternalAmount, handle, entry.TrustClass)
	}
	meta, err := entry.ParsedAmountMeta()
	if err != nil {
		return ResolvedAmount{}, err
	}
	// Document- and note-derived calc_eval amounts stay untrusted for direct payment drafts;
	// they must go through offer_external_payment + native confirmation before entering a draft.
	if paymentOnly && entry.TrustClass == vault.TrustDerived && (meta.Origin == "calc_document" || meta.Origin == "calc_note") {
		return ResolvedAmount{}, fmt.Errorf("%w: %s has origin %s", ErrExternalAmount, handle, meta.Origin)
	}

	numPart, embeddedAsset, hasSpace := strings.Cut(entry.CanonicalValue, " ")
	resolvedAsset := ""
	if hasSpace {
		resolvedAsset = strings.TrimSpace(embeddedAsset)
	}
	if resolvedAsset == "" {
		resolvedAsset = strings.TrimSpace(meta.Asset)
	}
	if asset != "" && resolvedAsset != "" && !strings.EqualFold(asset, resolvedAsset) {
		return ResolvedAmount{}, fmt.Errorf("%w: handle has %s, requested %s", ErrAssetMismatch, resolvedAsset, asset)
	}
	if resolvedAsset == "" {
		resolvedAsset = asset
	}

	normalizedDecimal := numPart
	if resolverCommaGroupedRe.MatchString(numPart) {
		normalizedDecimal = strings.ReplaceAll(numPart, ",", "")
	}

	effectiveDecimals := decimals
	if effectiveDecimals == 0 && meta.Decimals > 0 {
		effectiveDecimals = meta.Decimals
	}

	var baseUnits *big.Int
	if meta.BaseUnits != "" && (decimals == 0 || meta.Decimals == decimals) {
		if parsed, ok := new(big.Int).SetString(meta.BaseUnits, 10); ok && parsed.Sign() >= 0 {
			baseUnits = parsed
		}
	}
	if baseUnits == nil && resolverPlainDecimalRe.MatchString(normalizedDecimal) &&
		(effectiveDecimals > 0 || !strings.Contains(normalizedDecimal, ".")) {
		parsed, err := decimalToBaseUnits(normalizedDecimal, effectiveDecimals)
		if err != nil {
			return ResolvedAmount{}, err
		}
		baseUnits = parsed
	}

	return ResolvedAmount{
		Handle:     handle,
		Decimal:    normalizedDecimal,
		Display:    entry.CanonicalValue,
		Asset:      resolvedAsset,
		Decimals:   effectiveDecimals,
		BaseUnits:  baseUnits,
		TrustClass: entry.TrustClass,
		Meta:       meta,
	}, nil
}

// ResolveTxHash resolves a [TX_N] (trusted) or [EXT_TX_N] (external) handle to its 32-byte hash
// and canonical lowercase 0x string.
func (r *Resolver) ResolveTxHash(ctx context.Context, handle string) ([32]byte, string, error) {
	var entry vault.Entry
	var err error
	if ref, ok := r.coord.LookupTrustedHandle(handle); ok {
		entry, err = r.coord.ResolveTrusted(ref)
	} else if ref, ok := r.coord.LookupExternalHandle(handle); ok {
		entry, err = r.coord.ResolveExternal(ref)
	} else {
		return [32]byte{}, "", fmt.Errorf("%w: %s", vault.ErrUnknownHandle, handle)
	}
	if err != nil {
		return [32]byte{}, "", err
	}
	if entry.Kind != vault.KindTx {
		return [32]byte{}, "", fmt.Errorf("%w: %s is %s, not tx", ErrUntrustedHandle, handle, entry.Kind)
	}
	raw, err := hex.DecodeString(strings.TrimPrefix(entry.CanonicalValue, "0x"))
	if err != nil || len(raw) != 32 {
		return [32]byte{}, "", fmt.Errorf("%w: invalid tx hash bytes", vault.ErrInvalidValue)
	}
	var out [32]byte
	copy(out[:], raw)
	return out, entry.CanonicalValue, nil
}

// ResolveLiquidationTarget resolves the borrower of a liquidation: an address the user
// typed ([ADDR_N]), a saved contact ([CONTACT_N]), or an address read from chain data
// ([EXT_ADDR_N], such as a borrower in a liquidation scan). A liquidation pays Morpho, not
// the borrower, and the native review shows the full address, so an external address is
// allowed here and nowhere a payment goes. [MY_WALLET] and [PERSON_N] are refused.
func (r *Resolver) ResolveLiquidationTarget(ctx context.Context, handle string) (core.Address, error) {
	if handle == vault.MyWalletHandle {
		return core.Address{}, fmt.Errorf("%w: %s", ErrUntrustedHandle, handle)
	}
	if ref, ok := r.coord.LookupExternalHandle(handle); ok {
		entry, err := r.coord.ResolveExternal(ref)
		if err != nil {
			return core.Address{}, err
		}
		if entry.Kind != vault.KindAddress {
			return core.Address{}, fmt.Errorf("%w: %s is %s, not an address", ErrUntrustedHandle, handle, entry.Kind)
		}
		return entry.Address()
	}
	return r.ResolveReadAccount(ctx, handle)
}

// ResolveNameLabel returns the text the user typed behind a [PERSON_N] alias, for a label
// the user chose that the detector took for a person's name, such as a Morpho vault name
// ("create a vault named ORION"). It is shown in the native review before anything is
// signed. Any other handle is refused.
func (r *Resolver) ResolveNameLabel(handle string) (string, error) {
	entry, ok := r.coord.LookupAlias(handle)
	if !ok || entry.Kind != vault.KindPerson {
		return "", fmt.Errorf("%w: %s", ErrUntrustedHandle, handle)
	}
	if label := strings.TrimSpace(entry.DisplayLabel); label != "" {
		return label, nil
	}
	return strings.TrimSpace(entry.CanonicalValue), nil
}

// ResolveFetchURL resolves a [URL_N] (trusted) or [EXT_URL_N] (external) handle to its canonical URL
// and trust class.
func (r *Resolver) ResolveFetchURL(ctx context.Context, handle string) (string, vault.TrustClass, error) {
	var entry vault.Entry
	var err error
	if ref, ok := r.coord.LookupTrustedHandle(handle); ok {
		entry, err = r.coord.ResolveTrusted(ref)
	} else if ref, ok := r.coord.LookupExternalHandle(handle); ok {
		entry, err = r.coord.ResolveExternal(ref)
	} else {
		return "", "", fmt.Errorf("%w: %s", vault.ErrUnknownHandle, handle)
	}
	if err != nil {
		return "", "", err
	}
	if entry.Kind != vault.KindURL {
		return "", "", fmt.Errorf("%w: %s is %s, not url", ErrUntrustedHandle, handle, entry.Kind)
	}
	return entry.CanonicalValue, entry.TrustClass, nil
}

// CheckOutboundEgress inspects outbound text (such as web search queries or fetch URLs) and
// blocks with ErrEgressBlocked if it contains:
//   - Any secret or configured credential literal
//   - Any bracketed vault/system handle ([CONTACT_1], [MY_WALLET], [AMT_1], etc.)
//   - Any session Trusted or Alias canonical value / display label (excluding URLs)
//   - Any Global Vault entity address or label from global_entities / contacts (even if not used in this session)
//   - Any caller-provided ExtraProtected string
func (r *Resolver) CheckOutboundEgress(ctx context.Context, text string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	var extraSecrets []string
	if r.coord != nil {
		extraSecrets = r.coord.getExtraSecrets()
	}
	if r.cfg.ExtraSecrets != nil {
		extraSecrets = append(append([]string(nil), extraSecrets...), r.cfg.ExtraSecrets()...)
	}
	folded := foldForEgress(text)
	if screen.ContainsExtraSecret(text, extraSecrets) ||
		(folded != text && screen.ContainsExtraSecret(folded, extraSecrets)) ||
		screen.ContainsSecret(text) ||
		(folded != text && screen.ContainsSecret(folded)) {
		return fmt.Errorf("%w: secret detected", ErrEgressBlocked)
	}
	if vault.ContainsHandleLike(text) || (folded != text && vault.ContainsHandleLike(folded)) {
		return fmt.Errorf("%w: vault handle detected", ErrEgressBlocked)
	}

	lowers := []string{strings.ToLower(text)}
	if foldedLower := strings.ToLower(folded); foldedLower != lowers[0] {
		lowers = append(lowers, foldedLower)
	}
	hasHexOrValue := func(valLower string) bool {
		for _, cand := range lowers {
			if containsHexOrValue(cand, valLower) {
				return true
			}
		}
		return false
	}
	hasWholePhrase := func(valLower string) bool {
		for _, cand := range lowers {
			if containsWholePhrase(cand, valLower) {
				return true
			}
		}
		return false
	}
	hasSubstring := func(valLower string) bool {
		for _, cand := range lowers {
			if strings.Contains(cand, valLower) {
				return true
			}
		}
		return false
	}

	if r.coord != nil {
		// 1. Check session vault entries (trusted, derived, and naming aliases; excluding URLs).
		for _, e := range r.coord.GuardedEntries() {
			if e.TrustClass == vault.TrustExternal || e.Kind == vault.KindURL {
				continue
			}
			if len(e.CanonicalValue) >= 3 {
				valLower := strings.ToLower(e.CanonicalValue)
				switch e.Kind {
				case vault.KindWallet, vault.KindContact, vault.KindAddress, vault.KindZkAddress, vault.KindTx:
					if hasHexOrValue(valLower) {
						return fmt.Errorf("%w: session value leaked", ErrEgressBlocked)
					}
				default:
					if !screen.IsPublicTerm(e.CanonicalValue) && hasWholePhrase(valLower) {
						return fmt.Errorf("%w: session value leaked", ErrEgressBlocked)
					}
				}
			}
			if e.Kind != vault.KindWallet && len(e.DisplayLabel) >= 3 && !screen.IsPublicTerm(e.DisplayLabel) && hasWholePhrase(strings.ToLower(e.DisplayLabel)) {
				return fmt.Errorf("%w: session label leaked", ErrEgressBlocked)
			}
		}

		if r.coord.store != nil {
			// 2. Check ALL Global Vault entities (addresses, standing amounts, and contact labels)
			// even if never referenced in the current conversation. Fail closed on store error.
			entities, err := r.coord.store.ListGlobalEntities(ctx, "")
			if err != nil {
				return fmt.Errorf("%w: could not read global vault: %v", ErrEgressBlocked, err)
			}
			for _, ge := range entities {
				if len(ge.CanonicalValue) >= 3 {
					valLower := strings.ToLower(ge.CanonicalValue)
					if ge.Kind == store.GlobalKindAmount {
						if hasWholePhrase(valLower) {
							return fmt.Errorf("%w: global entity value leaked", ErrEgressBlocked)
						}
					} else if hasHexOrValue(valLower) {
						return fmt.Errorf("%w: global entity value leaked", ErrEgressBlocked)
					}
				}
				// For wallets, "My Wallet" is a generic default label; block addresses above and
				// block non-public contact/amount labels on word boundary.
				if ge.Kind == store.GlobalKindContact && len(ge.Label) >= 3 && !screen.IsPublicTerm(ge.Label) {
					if hasWholePhrase(strings.ToLower(ge.Label)) {
						return fmt.Errorf("%w: global contact label leaked", ErrEgressBlocked)
					}
				}
			}

			// 3. Also check contacts table directly in case a row predates global_entities sync.
			contacts, err := r.coord.store.ListContacts(ctx)
			if err != nil {
				return fmt.Errorf("%w: could not read contacts: %v", ErrEgressBlocked, err)
			}
			for _, ct := range contacts {
				if len(ct.Address) >= 42 && hasHexOrValue(strings.ToLower(ct.Address)) {
					return fmt.Errorf("%w: contact address leaked", ErrEgressBlocked)
				}
				if len(ct.Label) >= 3 && !screen.IsPublicTerm(ct.Label) && hasWholePhrase(strings.ToLower(ct.Label)) {
					return fmt.Errorf("%w: contact label leaked", ErrEgressBlocked)
				}
			}
		}
	}

	// 4. Caller-supplied extra protected strings (e.g., typed ENS names, raw spans).
	if r.cfg.ExtraProtected != nil {
		for _, val := range r.cfg.ExtraProtected() {
			if len(val) < 3 {
				continue
			}
			valLower := strings.ToLower(val)
			if len(val) >= 20 {
				if hasHexOrValue(valLower) || hasSubstring(valLower) {
					return fmt.Errorf("%w: protected span leaked", ErrEgressBlocked)
				}
			} else if hasWholePhrase(valLower) {
				return fmt.Errorf("%w: protected span leaked", ErrEgressBlocked)
			}
		}
	}

	return nil
}

// foldForEgress strips invisible format/bidi/combining runes and folds fullwidth and
// mathematical alphanumeric forms to ASCII so obfuscated handles, addresses, labels, and
// secrets cannot bypass outbound egress screening (VHA-022).
func foldForEgress(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Mn, r) {
			continue
		}
		switch {
		case r >= 0xff01 && r <= 0xff5e:
			b.WriteRune(r - 0xfee0)
		case r == 0x3000:
			b.WriteByte(' ')
		case r >= 0x1d400 && r <= 0x1d7ff:
			if f := []rune(norm.NFKC.String(string(r))); len(f) == 1 && f[0] < utf8.RuneSelf {
				b.WriteRune(f[0])
			} else {
				b.WriteRune(r)
			}
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// containsHexOrValue reports whether lower contains valLower, and for 0x-prefixed hex
// addresses/hashes also checks the bare unprefixed hex body so known wallet or contact
// addresses cannot be exfiltrated without their 0x prefix.
func containsHexOrValue(lower, valLower string) bool {
	if strings.Contains(lower, valLower) {
		return true
	}
	if strings.HasPrefix(valLower, "0x") && len(valLower) >= 42 {
		return strings.Contains(lower, valLower[2:])
	}
	return false
}

func (r *Resolver) activeWallet(ctx context.Context) (core.Address, bool, error) {
	if r.cfg.ActiveWallet != nil {
		return r.cfg.ActiveWallet(ctx)
	}
	ws, err := r.coord.store.GetWalletState(ctx)
	if err != nil {
		return core.Address{}, false, err
	}
	if ws == nil {
		return core.Address{}, false, nil
	}
	return ws.Address, true, nil
}

func (r *Resolver) verifyContactConsistent(ctx context.Context, entry vault.Entry, addr core.Address) error {
	if entry.EntityID.Valid() {
		ge, err := r.coord.store.GetGlobalEntity(ctx, string(entry.EntityID))
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return ErrContactChanged
			}
			return err
		}
		if ge.Kind != store.GlobalKindContact || ge.CanonicalValue != addr.Checksum() {
			return ErrContactChanged
		}
		return nil
	}
	if entry.ContactID != "" {
		contacts, err := r.coord.store.ListContacts(ctx)
		if err != nil {
			return err
		}
		for _, c := range contacts {
			if c.ID == entry.ContactID {
				if c.Address != addr.Checksum() {
					return ErrContactChanged
				}
				return nil
			}
		}
		return ErrContactChanged
	}
	return nil
}

func (r *Resolver) allSavedContacts(ctx context.Context) ([]vault.Contact, error) {
	var out []vault.Contact
	seen := make(map[core.Address]bool)
	globalContacts, err := r.coord.store.ListGlobalEntities(ctx, store.GlobalKindContact)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrContactsUnavailable, err)
	}
	for _, ge := range globalContacts {
		if a, aErr := core.ParseAddress(ge.CanonicalValue); aErr == nil && !seen[a] {
			seen[a] = true
			out = append(out, vault.Contact{
				ID:       ge.ID,
				EntityID: vault.EntityID(ge.ID),
				Label:    ge.Label,
				Address:  a,
			})
		}
	}
	contacts, err := r.coord.store.ListContacts(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrContactsUnavailable, err)
	}
	for _, c := range contacts {
		if a, aErr := core.ParseAddress(c.Address); aErr == nil && !seen[a] {
			seen[a] = true
			out = append(out, vault.Contact{
				ID:       c.ID,
				EntityID: vault.EntityID(store.GlobalContactEntityID(c.ID)),
				Label:    c.Label,
				Address:  a,
			})
		}
	}
	return out, nil
}

func (c *Coordinator) isExcluded(addr core.Address) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.vault.IsRegistryContract(addr)
}

func (c *Coordinator) walletAddress() (core.Address, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.vault.WalletAddress()
}

func decimalToBaseUnits(dec string, decimals uint8) (*big.Int, error) {
	whole, frac, _ := strings.Cut(dec, ".")
	if len(frac) > int(decimals) {
		// Trim trailing zeros beyond decimals; refuse precision loss on non-zero excess digits.
		trimmed := strings.TrimRight(frac, "0")
		if len(trimmed) > int(decimals) {
			return nil, fmt.Errorf("%w: amount %q exceeds %d decimals", vault.ErrInvalidValue, dec, decimals)
		}
		frac = trimmed
	}
	padded := whole + frac + strings.Repeat("0", int(decimals)-len(frac))
	out, ok := new(big.Int).SetString(padded, 10)
	if !ok || out.Sign() < 0 {
		return nil, fmt.Errorf("%w: invalid decimal %q", vault.ErrInvalidValue, dec)
	}
	return out, nil
}

// containsWholePhrase reports whether needle appears in haystack at word boundaries
// (both already lowercased).
func containsWholePhrase(haystack, needle string) bool {
	if needle == "" {
		return false
	}
	for from := 0; from <= len(haystack)-len(needle); {
		i := strings.Index(haystack[from:], needle)
		if i < 0 {
			return false
		}
		a := from + i
		b := a + len(needle)
		from = a + 1
		if a > 0 {
			r, _ := utf8.DecodeLastRuneInString(haystack[:a])
			if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
				continue
			}
		}
		if b < len(haystack) {
			r, _ := utf8.DecodeRuneInString(haystack[b:])
			if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
				continue
			}
		}
		return true
	}
	return false
}
