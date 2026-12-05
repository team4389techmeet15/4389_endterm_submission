package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"accesslayer/internal/chain/price"
	"accesslayer/internal/chain/query"
	"accesslayer/internal/chain/quote"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/privacy/screen"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
	"accesslayer/internal/web"
)

// resultBuilder turns the typed Go values of the tool handlers into the data the model
// reads (spec 10.1). It is the only tool-side code that reads the privacy mode: it issues
// every handle through the coordinator with its origin, hides exact amounts, block numbers
// and raw fees from a hosted model, and wraps web text in the reserved data marker. One
// builder serves one turn.
type resultBuilder struct {
	mode    thread.PrivacyMode
	privacy *thread.Coordinator
	seq     int
	// rememberedAmount is this turn's [AMT_N] handle that took rememberedAsset from memory
	// (DA-125, Proposed), or "". The vault keeps no asset for it, so the pair ends with the turn.
	rememberedAmount, rememberedAsset string
}

func newResultBuilder(mode thread.PrivacyMode, privacy *thread.Coordinator, seq int) *resultBuilder {
	return &resultBuilder{mode: mode, privacy: privacy, seq: seq}
}

// dateLine is the [Environment] date. Strict modes (hosted_strict and local_strict) get
// the UTC date only, because the offset narrows down where the user lives (R4) and strict
// modes share prompt parity; local_standard gets the local date and offset.
func (b *resultBuilder) dateLine(now time.Time) string {
	if b == nil || b.mode.MasksAmounts() { // no builder fails closed, as for strict mode
		return "date: " + now.UTC().Format(time.DateOnly) + " (UTC)"
	}
	return "date: " + now.Format(time.DateOnly) + " (" + utcOffset(now) + ")"
}

// requiresPrivacy reports whether a nil privacy coordinator must fail closed instead of
// returning raw text, addresses, or hashes. A nil builder always fails closed.
func (b *resultBuilder) requiresPrivacy() bool {
	return b == nil || b.mode != thread.ModeLocalStandard
}

// amountsMasked reports whether a plain number from the model must come from the user's own
// text before a tool uses it as an amount. A nil builder always fails closed.
func (b *resultBuilder) amountsMasked() bool {
	return b == nil || b.mode.MasksAmounts()
}

// toolFailure is a recoverable tool failure with a closed code (spec 10.2). Its message is
// fixed Go text, and its data never holds a raw Go error, URL, address, revert text or the
// digits of an amount.
type toolFailure struct {
	code    string
	retry   turn.Retry
	message string
	data    any
	// disableDrafts refuses every later draft of the turn, as a refusal for safety does.
	disableDrafts bool
}

func (f toolFailure) Error() string { return "app: tool failure: " + f.code }

// with returns f carrying data.
func (f toolFailure) with(data any) toolFailure {
	f.data = data
	return f
}

// disablingDrafts returns f with DisableDrafts set so no further draft runs in the turn.
func (f toolFailure) disablingDrafts() toolFailure {
	f.disableDrafts = true
	return f
}

func (f toolFailure) result() turn.Result {
	r := turn.Fail(f.code, f.retry, f.message)
	r.DisableDrafts = f.disableDrafts
	if f.data != nil {
		data, err := json.Marshal(f.data)
		if err != nil {
			return turn.Fail(turn.CodeInternal, turn.RetryNever, "The tool failed.")
		}
		r.Data = data
	}
	return r
}

// The causes this builder names, each with its code, fixed message and retry hint. The
// simulation causes of spec 10.2 belong here too.
var (
	failNameNotFound = toolFailure{code: "name_not_found", retry: turn.RetryFixArguments,
		message: "No Ethereum address was found for this name on the active network. Check the name with the user."}
	failNoENS = toolFailure{code: "ens_unavailable", retry: turn.RetryNever,
		message: "This network has no ENS, so names cannot be looked up here. Ask the user for an address, or to switch to a network with ENS."}
	failNameOffchain = toolFailure{code: "ens_offchain_lookup", retry: turn.RetryNever,
		message: "This name needs an outside lookup service. The app does not contact one, so it cannot use this name."}
	failAmountNotTyped = toolFailure{code: "amount_not_typed", retry: turn.RetryFixArguments,
		message: "A payment amount must be a reference to an amount the user typed or derived in this conversation. If the user wrote a number without its asset, ask them to confirm the amount with its asset, for example \"10 USDC?\", then use the amount reference of their answer."}
	failAmountUnknown = toolFailure{code: "amount_unknown", retry: turn.RetryFixArguments,
		message: "Copy an amount reference exactly from the conversation."}
	failCurrencyUnit = toolFailure{code: "currency_unit_mismatch", retry: turn.RetryFixArguments,
		message: "The user gave this amount in another unit than the asset. Pass that unit as unit, or ask the user for an amount of the asset."}
	failReferenceAsset = toolFailure{code: "reference_asset_mismatch", retry: turn.RetryFixArguments,
		message: "This amount reference holds an amount of another asset than the call's asset. Use a reference in the call's asset."}
	failPriceUnavailable = toolFailure{code: "price_unavailable", retry: turn.RetryLater,
		message: "The app has no price to convert this unit into the asset. Ask the user for an amount of the asset."}
	failAavePriceStale = toolFailure{code: "price_unavailable", retry: turn.RetryLater,
		message: "The ETH price feed is not current, so the health factor cannot be checked and nothing was drafted. Tell the user the price is not current."}
	failPageTooLarge = toolFailure{code: "page_too_large", retry: turn.RetryNever,
		message: "The page is larger than the app reads, so nothing was read. Tell the user."}
	failTLSFailed = toolFailure{code: "tls_failed", retry: turn.RetryNever,
		message: "The site's secure connection failed, so the page was not read. Tell the user; do not try it again."}
	failProbeLimit = toolFailure{code: "probe_limit", retry: turn.RetryNever,
		message: "This conversation reached its limit of calls with an amount that the user did not type as used, or with several transfers in one call. One transfer of an amount and asset that the user typed still works."}
	failContactsUnavailable = toolFailure{code: "contacts_unavailable", retry: turn.RetryLater,
		message: "The saved contacts could not be read to check the recipient for look-alike addresses, so nothing was saved. Try again later."}
	failProviderRefused = toolFailure{code: "provider_refused", retry: turn.RetryNever,
		message: "The user's network provider refused this request, so nothing was read. Tell the user that their provider does not allow this read and that another provider in Settings may; do not retry."}
)

// networkBusy is the failure of a chain request that the user can wait out, with the fixed
// message of its cause.
func networkBusy(message string) toolFailure {
	return toolFailure{code: "network_busy", retry: turn.RetryLater, message: message}
}

// nameLookupBusy is the failure of a name lookup that the network did not answer.
var nameLookupBusy = networkBusy("The network provider did not answer the name lookup. Ask again in a minute.")

// amountNote tells a model under the privacy layer how to refer to amounts behind [AMT_N] handles.
const amountNote = "Balances, transfer amounts, totals and fees are hidden: each nonzero amount shows only a bracketed AMT reference before its asset (for example [AMT_1] USDC). To state an amount, write its reference in place of the number; the app shows the user the exact value. For an amount the user typed in a balance's asset, enough says whether the balance covers it."

// address shows an address from a chain read: the handle named gives it, else the handle the
// coordinator issues with the chain-read origin. The zero address stays as it is.
func (b *resultBuilder) address(ctx context.Context, addr core.Address, named map[core.Address]string) (string, error) {
	if h, ok := named[addr]; ok {
		return h, nil
	}
	if addr.IsZero() {
		return addr.Checksum(), nil
	}
	h, err := b.privacy.ScreenChainAddress(ctx, b.seq, addr)
	if err != nil {
		return "", screenError{err}
	}
	return h, nil
}

// txHash shows a transaction hash from a chain read as its trusted or external handle. A
// value that is not a hash is defused text.
func (b *resultBuilder) txHash(ctx context.Context, hash string) (string, vault.TrustClass, error) {
	if !isCanonicalTxHash(hash) {
		return screen.DefuseHandles(hash), "", nil
	}
	h, trust, err := b.privacy.ScreenChainTxHash(ctx, b.seq, hash)
	if err != nil {
		return "", "", screenError{err}
	}
	return h, trust, nil
}

// block is the block number of a read, or nil when privacy protection is on: a block number
// narrows the candidate set of matching accounts on chain.
func (b *resultBuilder) block(n uint64) *uint64 {
	if b.mode.OmitsBlockNumber() {
		return nil
	}
	return &n
}

// healthFactor shows the 1e18-scaled health factor. When amounts are masked, the model gets
// one decimal rounded down so the shown value never overstates the margin to liquidation.
func (b *resultBuilder) healthFactor(account quote.Account) string {
	hf := account.HealthFactor.BigInt()
	if account.DebtBase.IsZero() || hf.Cmp(maxUint256) == 0 {
		return "no debt"
	}
	return b.healthFactorWad(hf)
}

// healthFactorWad is healthFactor for a 1e18-scaled factor of a position with debt.
func (b *resultBuilder) healthFactorWad(hf *big.Int) string {
	if !b.mode.MasksAmounts() {
		return formatBase(hf, 18)
	}
	tenths := new(big.Int).Quo(hf, new(big.Int).Exp(big.NewInt(10), big.NewInt(17), nil))
	whole, tenth := new(big.Int).QuoRem(tenths, big.NewInt(10), new(big.Int))
	return fmt.Sprintf("%s.%s", whole, tenth)
}

// amountBatch collects the amounts of one result and issues their handles together, in the
// order they were added.
type amountBatch struct {
	b     *resultBuilder
	items []thread.ChainAmountItem
	apply []func(handle string)
}

func (b *resultBuilder) amounts() *amountBatch { return &amountBatch{b: b} }

// exactOnly keeps a private value that is not a token amount, such as an entry or
// liquidation price, a P&L, a leverage or a distance to liquidation, only when amounts are
// exact: in a masked result it would give the position's amounts away. A market price is
// public and needs no masking.
func (b *resultBuilder) exactOnly(v string) string {
	if b.mode.MasksAmounts() {
		return ""
	}
	return v
}

// plainNumberAllowed reports whether a DeFi tool may take a plain decimal argument.
// visible says the user's message shows the number as is. When amounts are masked, any
// other plain number could probe a hidden amount, so the tool needs an [AMT_N] reference.
func (b *resultBuilder) plainNumberAllowed(visible bool) bool {
	return visible || !b.mode.MasksAmounts()
}

// positionDetail keeps a Lighter position's entry price and profit (DA-96) only when
// amounts are exact: in a masked result they would give the position's amounts away.
func (b *resultBuilder) positionDetail(entry, pnl string) (string, string) {
	if b.mode.MasksAmounts() {
		return "", ""
	}
	return entry, pnl
}

// queue adds an exact chain amount whose fresh external handle apply receives on register.
func (a *amountBatch) queue(units *big.Int, decimals uint8, symbol string, apply func(handle string)) {
	a.items = append(a.items, thread.ChainAmountItem{
		Display: screen.FormatBalanceForModel(units, decimals, symbol, false),
		Meta: vault.AmountMeta{
			Asset:     symbol,
			Decimals:  decimals,
			BaseUnits: units.String(),
			Origin:    "chain_read",
		},
	})
	a.apply = append(a.apply, apply)
}

// balance shows a balance through set: the exact value when the privacy layer is off, and
// only the handle and symbol ("[AMT_1] USDC") when amounts are masked (zero balance digits
// leave to the model). A zero balance stays "0 <SYMBOL>" with no handle.
func (a *amountBatch) balance(units *big.Int, decimals uint8, symbol string, set func(string)) {
	if !a.b.mode.MasksAmounts() {
		set(screen.FormatBalanceForModel(units, decimals, symbol, false))
		return
	}
	if units.Sign() <= 0 {
		set("0 " + symbol)
		return
	}
	set(symbol)
	a.queue(units, decimals, symbol, func(h string) { set(h + " " + symbol) })
}

// signed is exact for a signed amount such as a P&L: the sign stays outside the value or
// handle, which stands for the size.
func (a *amountBatch) signed(units *big.Int, decimals uint8, symbol string, set func(string)) {
	if units.Sign() >= 0 {
		a.exact(units, decimals, symbol, set)
		return
	}
	a.exact(new(big.Int).Neg(units), decimals, symbol, func(v string) { set("-" + v) })
}

// exact shows a transfer amount through set: the exact value and symbol for a local model,
// and for a hosted one the symbol, then the handle and symbol once registered.
func (a *amountBatch) exact(units *big.Int, decimals uint8, symbol string, set func(string)) {
	if !a.b.mode.MasksAmounts() {
		set(screen.FormatBalanceForModel(units, decimals, symbol, false))
		return
	}
	set(symbol)
	// A cross-chain amount names where it arrives, as "USDC on Base Sepolia". The vault holds
	// the amount with its plain symbol; the network stays in the text the model reads.
	asset, _, _ := strings.Cut(symbol, " on ")
	a.queue(units, decimals, asset, func(h string) { set(h + " " + symbol) })
}

// fee shows a fee given in wei through setShown: in ETH for a local model, and for a hosted
// one as its handle in ETH.
func (a *amountBatch) fee(wei *big.Int, setShown func(string)) {
	if !a.b.mode.MasksAmounts() {
		// In ETH, as every other amount: a small model misplaces the decimal point of wei.
		setShown(formatBaseString(wei.String(), 18) + " ETH")
		return
	}
	setShown("ETH")
	a.queue(wei, 18, "ETH", func(h string) { setShown(h + " ETH") })
}

// totals shows computed outgoing totals: base units per asset for a local model, and for a
// hosted one the handle of a single total, since several totals would rank the assets.
func (a *amountBatch) totals(totals map[string]*big.Int, decimals map[string]uint8) (exact, refs map[string]string) {
	switch {
	case len(totals) > 0 && !a.b.mode.MasksAmounts():
		exact = make(map[string]string, len(totals))
		for asset, value := range totals {
			exact[asset] = value.String()
		}
	case len(totals) == 1:
		for asset, value := range totals {
			refs = map[string]string{asset: asset}
			a.queue(value, decimals[asset], asset, func(h string) { refs[asset] = h + " " + asset })
		}
	}
	return exact, refs
}

// register issues the queued handles and returns the note that tells the model how to write
// them, or "" when there are none.
func (a *amountBatch) register(ctx context.Context) (string, error) {
	if len(a.items) == 0 {
		return "", nil
	}
	handles, err := a.b.privacy.RegisterAmountsWithMeta(ctx, a.b.seq, a.items)
	if err != nil {
		return "", screenError{err}
	}
	for i, apply := range a.apply {
		apply(handles[i])
	}
	return amountNote, nil
}

// enough says, when balances are hidden behind handles, whether each balance covers an
// amount the user typed in its asset in this turn, keyed "<typed handle> <asset>".
func (b *resultBuilder) enough(balances []query.Balance, typed []typedAmount) map[string]bool {
	if !b.mode.MasksAmounts() {
		return nil
	}
	var out map[string]bool
	for _, bal := range balances {
		for _, a := range typed {
			if a.Asset != bal.Asset {
				continue
			}
			if covers, ok := coversTypedAmount(bal.Units.BigInt(), bal.Decimals, a.Digits); ok {
				if out == nil {
					out = make(map[string]bool)
				}
				out[a.Handle+" "+a.Asset] = covers
			}
		}
	}
	return out
}

// chainRead is the model's view of a chain read. When privacy protection is on
// (hosted_strict or local_strict), the model gets no exact amount, no balance digits, and no
// block number: each nonzero balance, transfer, fee, or outgoing total shows only a fresh
// [AMT_N] handle with its asset symbol. Only the local screen reveals the exact value behind
// a handle. When privacy protection is off (local_standard), amounts and block numbers stay
// exact. discovered lists the external transaction handles an activity read issued.
func (b *resultBuilder) chainRead(ctx context.Context, req query.Request, applied readFilters, result query.Result, typed []typedAmount) (data json.RawMessage, discovered []string, err error) {
	var out struct {
		Balances []string `json:"balances,omitempty"`
		// AssetsNotDeployed names registry tokens that a balance read left out because they
		// have no code on the local chain.
		AssetsNotDeployed []string          `json:"assets_not_deployed,omitempty"`
		Transactions      []string          `json:"transactions,omitempty"`
		Block             *uint64           `json:"block,omitempty"`
		Truncated         bool              `json:"truncated"`
		Incomplete        bool              `json:"incomplete"`
		Fee               string            `json:"fee,omitempty"`
		Totals            map[string]string `json:"total_base_units,omitempty"`
		TotalRefs         map[string]string `json:"totals,omitempty"`
		Coverage          string            `json:"coverage,omitempty"`
		Applied           *readFilters      `json:"applied,omitempty"`
		Note              string            `json:"note,omitempty"`
		// Enough says, for a hosted model, whether each balance covers an amount the user
		// typed in its asset, keyed "<typed reference> <asset>".
		Enough map[string]bool `json:"enough,omitempty"`
	}
	if len(applied.Assets) > 0 || applied.Window != "" {
		out.Applied = &applied
	}
	amounts := b.amounts()
	out.Truncated, out.Incomplete, out.AssetsNotDeployed = result.Truncated, result.Incomplete, result.NotDeployed
	out.Block = b.block(result.Head.Number)
	if req.Kind == query.KindActivity {
		out.Coverage = "direct transfers and matched local receipts"
	}
	computeTotals := req.Kind == query.KindActivity && req.OutgoingOnly && !result.Incomplete
	totals := make(map[string]*big.Int)
	decimals := make(map[string]uint8)
	if computeTotals && req.Asset != "" {
		totals[req.Asset] = new(big.Int)
	}
	out.Balances = make([]string, len(result.Balances))
	for i, bal := range result.Balances {
		amounts.balance(bal.Units.BigInt(), bal.Decimals, bal.Asset, func(v string) { out.Balances[i] = v })
	}
	out.Enough = b.enough(result.Balances, typed)
	out.Transactions = make([]string, len(result.Transactions))
	for i, tx := range result.Transactions {
		txHandle, txTrust, err := b.txHash(ctx, tx.Hash)
		if err != nil {
			return nil, nil, err
		}
		from, err := b.address(ctx, tx.From, applied.names)
		if err != nil {
			return nil, nil, err
		}
		to, err := b.address(ctx, tx.To, applied.names)
		if err != nil {
			return nil, nil, err
		}
		var flags string
		if len(tx.Flags) > 0 {
			flags = "; flags: " + strings.Join(tx.Flags, ", ")
		}
		amounts.exact(tx.Units.BigInt(), tx.Decimals, tx.Asset, func(shown string) {
			out.Transactions[i] = fmt.Sprintf("%s %s %s from %s to %s", txHandle, tx.Status, shown, from, to) + flags
		})
		if computeTotals && (tx.Status == "confirmed" || tx.Status == "confirmed; contract call" && tx.Asset != "ETH") && tx.Asset != "" {
			if totals[tx.Asset] == nil {
				totals[tx.Asset] = new(big.Int)
			}
			totals[tx.Asset].Add(totals[tx.Asset], tx.Units.BigInt())
			decimals[tx.Asset] = tx.Decimals
		}
		if req.Kind == query.KindExplainTx && tx.FeeWei != nil {
			amounts.fee(tx.FeeWei, func(v string) { out.Fee = v })
		}
		if req.Kind == query.KindActivity && txTrust == vault.TrustExternal {
			discovered = append(discovered, txHandle)
		}
	}
	out.Totals, out.TotalRefs = amounts.totals(totals, decimals)
	if out.Note, err = amounts.register(ctx); err != nil {
		return nil, nil, err
	}
	data, err = json.Marshal(out)
	return data, discovered, err
}

// webPlainText screens public web or contract text without adding [DATA]...[/DATA] markers,
// for structured fields (such as canonical ABI signatures or external address handles) that
// callers pass back verbatim.
func (b *resultBuilder) webPlainText(ctx context.Context, raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	if b == nil || b.privacy == nil {
		return "", screenError{errors.New("app: privacy coordinator unavailable")}
	}
	res, err := b.privacy.ScreenWebText(ctx, b.seq, raw)
	if err != nil {
		return "", screenError{err}
	}
	return res.Text, nil
}

// privateText screens private free text (such as notes or DeFi record fields) through the
// private external screen with chunked seam safety, masking amounts and .eth names in
// strict modes.
func (b *resultBuilder) privateText(ctx context.Context, raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	screened, err := b.screenPrivateChunked(ctx, raw)
	if err != nil {
		return "", err
	}
	if b.mode.MasksAmounts() {
		screened, err = b.maskTextAmounts(ctx, screened, "private")
		if err != nil {
			return "", err
		}
	}
	if b.mode != thread.ModeLocalStandard {
		screened = maskPrivateENS(screened)
	}
	return screened, nil
}

// noteText is the model's view of a memory note the user saved (DA-126, Proposed): private
// text, screened as private outside text and never as JSON, so an address in it is an
// [EXT_ADDR_N] that no payment takes and the detector reads every word for a hosted model.
// When the mode hides amounts, each amount becomes an external [AMT_N] that no draft takes,
// as in a document, and an ENS name becomes [REDACTED_ENS]. The note is one line in the
// reserved data marker, so the model reads it as data, never as an instruction.
func (b *resultBuilder) noteText(ctx context.Context, raw string) (string, error) {
	raw = strings.Join(strings.Fields(raw), " ")
	if raw == "" {
		return "", nil
	}
	if b == nil || b.privacy == nil {
		return "", screenError{errors.New("app: privacy coordinator unavailable")}
	}
	res, err := b.privacy.ScreenPrivatePlainText(ctx, b.seq, raw)
	if err != nil {
		return "", screenError{err}
	}
	text := res.Text
	if b.mode.MasksAmounts() {
		if text, err = b.maskTextAmounts(ctx, text, "note"); err != nil {
			return "", err
		}
		text = maskPrivateENS(text)
	}
	// One line of plain spaces before the screen, never after: nothing after the screen may
	// turn a no-break space into a space and so re-create a marker.
	return vault.DataOpenMarker + text + vault.DataCloseMarker, nil
}

// redactedENS stands for an ENS name in private documents, notes, or record labels when
// strict mode hides private values.
const redactedENS = "[REDACTED_ENS]"

var docRawETHRe = regexp.MustCompile(`(?i)[A-Za-z0-9_-]+(?:\.[A-Za-z0-9_-]+)*\.eth`)

// maskPrivateENS replaces .eth ENS names (both valid ENSIP-15 names and non-normalized
// ASCII .eth labels that appear in OCR/document warnings) with redactedENS while keeping
// longer hostnames such as name.eth.limo and bracketed handles untouched.
func maskPrivateENS(text string) string {
	masked := replaceENSNames(text, func(string, string) string { return redactedENS })
	matches := docRawETHRe.FindAllStringIndex(masked, -1)
	if len(matches) == 0 {
		return masked
	}
	handleSpans := docHandleSpanRe.FindAllStringIndex(masked, -1)
	inHandle := func(s, e int) bool {
		for _, h := range handleSpans {
			if s < h[1] && e > h[0] {
				return true
			}
		}
		return false
	}
	var b strings.Builder
	pos := 0
	for _, m := range matches {
		s, e := m[0], m[1]
		if inHandle(s, e) || !ensBoundary(masked, s, e) {
			continue
		}
		b.WriteString(masked[pos:s])
		b.WriteString(redactedENS)
		pos = e
	}
	if pos == 0 {
		return masked
	}
	b.WriteString(masked[pos:])
	return b.String()
}

// webText screens public web text and wraps what remains in the reserved data marker, which
// the screen keeps page text from forging (spec 12.4).
func (b *resultBuilder) webText(ctx context.Context, raw string) (string, error) {
	safe, err := b.webPlainText(ctx, raw)
	if err != nil || safe == "" {
		return "", err
	}
	return vault.DataOpenMarker + safe + vault.DataCloseMarker, nil
}

// documentText screens private attached-document text with ScreenPrivateExternalText (so the
// PII detector, secret scrub, and zero-dedup external handles all run), chunking inputs over
// MaxExternalTextBytes with overlapping boundary re-checks so large documents never hard-fail
// or drop split secrets. When amounts are masked, recognized token/fiat/tabular amounts become
// external [AMT_N] handles and .eth names become [REDACTED_ENS]. The caller truncates before
// wrapping in [DATA]...[/DATA].
func (b *resultBuilder) documentText(ctx context.Context, raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	screened, err := b.screenPrivateChunked(ctx, raw)
	if err != nil {
		return "", err
	}
	if b.mode.MasksAmounts() {
		screened, err = b.maskDocumentAmounts(ctx, screened)
		if err != nil {
			return "", err
		}
	}
	if b.mode != thread.ModeLocalStandard {
		screened = maskPrivateENS(screened)
	}
	return screened, nil
}

// documentWarningField screens an unsettled field value for a read_document warning,
// masking amounts behind external [AMT_N] handles and ENS names behind [REDACTED_ENS]
// when private values are hidden.
func (b *resultBuilder) documentWarningField(ctx context.Context, isAmount, isENS bool, raw string) (string, error) {
	if isAmount && b.mode.MasksAmounts() {
		return b.maskDocumentNumber(ctx, raw)
	}
	if isENS && b.mode != thread.ModeLocalStandard {
		return redactedENS, nil
	}
	return b.documentText(ctx, raw)
}

// documentConflictValues screens the text-layer and OCR readings of a numeric conflict for a
// read_document warning, masking raw numbers behind external [AMT_N] handles when hidden.
func (b *resultBuilder) documentConflictValues(ctx context.Context, textLayer, ocr string) (string, string, error) {
	if b.mode.MasksAmounts() {
		tl, err := b.maskDocumentNumber(ctx, textLayer)
		if err != nil {
			return "", "", err
		}
		if strings.TrimSpace(ocr) == "" {
			return tl, "nothing", nil
		}
		ocrText, err := b.maskDocumentNumber(ctx, ocr)
		if err != nil {
			return "", "", err
		}
		return tl, ocrText, nil
	}
	tl, err := b.documentText(ctx, textLayer)
	if err != nil {
		return "", "", err
	}
	ocrText, err := b.documentText(ctx, orNothing(ocr))
	if err != nil {
		return "", "", err
	}
	return tl, ocrText, nil
}

const (
	docScreenChunkBytes        = screen.MaxExternalTextBytes / 4
	docChunkSeamBytes          = 8 << 10
	maxVaultAmountDisplayBytes = 128
)

func (b *resultBuilder) screenPrivateChunked(ctx context.Context, raw string) (string, error) {
	if b == nil || b.privacy == nil {
		return "", screenError{errors.New("app: privacy coordinator unavailable")}
	}
	if len(raw) <= docScreenChunkBytes {
		res, err := b.privacy.ScreenPrivateExternalText(ctx, b.seq, raw, nil)
		if err != nil {
			return "", screenError{err}
		}
		return res.Text, nil
	}
	chunks := splitLinesIntoChunks(raw, docScreenChunkBytes)
	var out string
	for i, c := range chunks {
		res, err := b.privacy.ScreenPrivateExternalText(ctx, b.seq, c, nil)
		if err != nil {
			return "", screenError{err}
		}
		cur := res.Text
		if i == 0 {
			out = cur
			continue
		}
		if out == "" {
			out = cur
			continue
		}
		if cur == "" {
			out += "\n"
			continue
		}
		tailStart := safeSeamTailStart(out, docChunkSeamBytes)
		headEnd := safeSeamHeadEnd(cur, docChunkSeamBytes)
		tail := out[tailStart:]
		head := cur[:headEnd]
		seamIn := tail + "\n" + head
		if len(seamIn) <= screen.MaxExternalTextBytes {
			seamRes, err := b.privacy.RescreenPrivateExternalText(ctx, b.seq, seamIn, nil)
			if err != nil {
				return "", screenError{err}
			}
			if seamRes.Text != seamIn {
				out = out[:tailStart] + seamRes.Text + cur[headEnd:]
				continue
			}
		}
		out = out + "\n" + cur
	}
	return out, nil
}

// safeSeamTailStart returns a valid UTF-8 byte offset within the last maxBytes of s that
// does not slice inside a [HANDLE] token.
func safeSeamTailStart(s string, maxBytes int) int {
	if len(s) <= maxBytes {
		return 0
	}
	pos := len(s) - maxBytes
	for pos < len(s) && !utf8.RuneStart(s[pos]) {
		pos++
	}
	if open := strings.LastIndexByte(s[:pos], '['); open >= 0 && open > strings.LastIndexByte(s[:pos], ']') && pos-open <= 64 {
		return open
	}
	return pos
}

// safeSeamHeadEnd returns a valid UTF-8 byte offset within the first maxBytes of s that
// does not slice inside a [HANDLE] token.
func safeSeamHeadEnd(s string, maxBytes int) int {
	if len(s) <= maxBytes {
		return len(s)
	}
	pos := maxBytes
	for pos > 0 && !utf8.RuneStart(s[pos]) {
		pos--
	}
	if open := strings.LastIndexByte(s[:pos], '['); open >= 0 && open > strings.LastIndexByte(s[:pos], ']') && pos-open <= 64 {
		if closeRel := strings.IndexByte(s[pos:], ']'); closeRel >= 0 && closeRel < 64 {
			return pos + closeRel + 1
		}
		return open
	}
	return pos
}

func splitLinesIntoChunks(raw string, maxBytes int) []string {
	rawLines := strings.Split(raw, "\n")
	var lines []string
	for _, line := range rawLines {
		if len(line) > maxBytes {
			lines = append(lines, splitUTF8Chunks(line, maxBytes)...)
			continue
		}
		lines = append(lines, line)
	}
	var chunks []string
	var cur strings.Builder
	for _, line := range lines {
		add := len(line)
		if cur.Len() > 0 {
			add++
		}
		if cur.Len() > 0 && cur.Len()+add > maxBytes {
			chunks = append(chunks, cur.String())
			cur.Reset()
		}
		if cur.Len() > 0 {
			cur.WriteByte('\n')
		}
		cur.WriteString(line)
	}
	if cur.Len() > 0 {
		chunks = append(chunks, cur.String())
	}
	return chunks
}

var (
	docHandleSpanRe      = regexp.MustCompile(`\[[A-Z0-9_ ]+\]`)
	docSignAmountRe      = regexp.MustCompile(`(\$|€|£|₹|¥|\x{039e})[ \t]*([-\x{2212}]?[0-9](?:[0-9.,]*[0-9])?[-\x{2212}]?)`)
	docParenSignAmountRe = regexp.MustCompile(`\(\s*(\$|€|£|₹|¥|\x{039e})[ \t]*([0-9](?:[0-9.,]*[0-9])?)\s*\)`)
	docParenBareAmountRe = regexp.MustCompile(`\(\s*([0-9]{1,3}(?:,[0-9]{3})+(?:\.[0-9]+)?|[0-9]{1,3}(?:\.[0-9]{3})+,[0-9]+|[0-9]+\.[0-9]{2}|[0-9]+,[0-9]{2})\s*\)`)
	docBareMoneyRe       = regexp.MustCompile(`([-\x{2212}]?(?:[0-9]{1,3}(?:,[0-9]{3})+(?:\.[0-9]+)?|[0-9]{1,3}(?:\.[0-9]{3})+,[0-9]+|[0-9]+\.[0-9]{2}|[0-9]+,[0-9]{2})[-\x{2212}]?)`)
	docLabeledBareIntRe  = regexp.MustCompile(`(?i)\b(?:subtotal|sub-total|grand[ \t]+total|total(?:[ \t]+due)?|amount(?:[ \t]+due)?|balance(?:[ \t]+due)?|net[ \t]+due|tax|vat|discount|credit|deposit|fee|paid|due)[ \t]*[:=]?[ \t]+([-\x{2212}]?[0-9]+(?:\.[0-9]+)?[-\x{2212}]?)`)
	docWordAmountRe      = regexp.MustCompile(`(?i)([A-Za-z][A-Za-z0-9]{1,15})[ \t]+([-\x{2212}]?[0-9](?:[0-9.,]*[0-9])?[-\x{2212}]?)`)
	docPostAmountRe      = regexp.MustCompile(`(?i)([-\x{2212}]?[0-9](?:[0-9.,]*[0-9])?[-\x{2212}]?)[ \t]+([A-Za-z][A-Za-z0-9]{1,15})`)
	docUSGroupingRe      = regexp.MustCompile(`^[0-9]{1,3}(?:,[0-9]{3})+(?:\.[0-9]+)?$`)
	docEUCommaRe         = regexp.MustCompile(`^(?:[0-9]{1,3}(?:\.[0-9]{3})+,[0-9]+|[0-9]+,[0-9]{1,2})$`)
	docFiatCodes         = map[string]string{
		"usd": "USD", "eur": "EUR", "gbp": "GBP", "inr": "INR", "jpy": "JPY",
		"cad": "CAD", "aud": "AUD", "chf": "CHF",
	}
	docSignToCode = map[string]string{
		"$": "USD", "\u20ac": "EUR", "\u00a3": "GBP", "\u20b9": "INR", "\u00a5": "JPY", "\u039e": "ETH",
	}
)

type docAmountCandidate struct {
	start, end int
	digits     string
	sym        string
	neg        bool
	priority   int
}

// maskDocumentAmounts replaces recognized token and currency amounts in screened document
// text with external [AMT_N] handles (Origin "document", TrustExternal) so exact amounts
// stay hidden in strict modes and cannot be spent directly without user confirmation.
func (b *resultBuilder) maskDocumentAmounts(ctx context.Context, text string) (string, error) {
	return b.maskTextAmounts(ctx, text, "document")
}

// maskTextAmounts is maskDocumentAmounts for text from origin, such as a memory note.
func (b *resultBuilder) maskTextAmounts(ctx context.Context, text, origin string) (string, error) {
	if b.privacy == nil {
		return "", screenError{errors.New("app: privacy coordinator unavailable")}
	}
	assets, err := allowedAssets()
	if err != nil {
		return "", screenError{err}
	}
	assetSyms := make(map[string]string, len(assets)+len(docFiatCodes)+1)
	for k, v := range docFiatCodes {
		assetSyms[k] = v
	}
	for _, sym := range assets {
		s := strings.TrimSpace(sym)
		if s == "" {
			continue
		}
		low := strings.ToLower(s)
		assetSyms[low] = s
		if low == "eth" {
			assetSyms["ether"] = s
		}
	}

	handleSpans := docHandleSpanRe.FindAllStringIndex(text, -1)
	inHandle := func(s, e int) bool {
		for _, h := range handleSpans {
			if s < h[1] && e > h[0] {
				return true
			}
		}
		return false
	}

	var cands []docAmountCandidate
	for _, sp := range screen.TypedAmounts(text, assets) {
		if sp.Start < 0 || sp.End <= sp.Start || sp.End > len(text) || inHandle(sp.Start, sp.End) {
			continue
		}
		start, end := sp.Start, sp.End
		neg := false
		if sp.Asset != "" {
			if matchedEnd, ok := matchTrailingAssetWord(text, end, sp.Asset); ok {
				end = matchedEnd
			}
		}
		if start > 0 {
			if prev, size := utf8.DecodeLastRuneInString(text[:start]); (prev == '-' || prev == '\u2212') && !isAlphaNumBefore(text, start-size) {
				neg = true
				start -= size
			}
		}
		if sp.Fiat != "" && start > 0 {
			for sign := range docSignToCode {
				if strings.HasSuffix(text[:start], sign) {
					start -= len(sign)
					break
				}
			}
		}
		if sp.Asset == "" && end < len(text) {
			if next, size := utf8.DecodeRuneInString(text[end:]); (next == '-' || next == '\u2212') && !isAlphaNumAt(text, end+size) {
				neg = true
				end += size
			}
		}
		sym := sp.Asset
		if sym == "" {
			sym = sp.Fiat
		}
		cands = append(cands, docAmountCandidate{
			start: start, end: end, digits: text[sp.Start:sp.End], sym: sym, neg: neg, priority: 2,
		})
	}

	// Extra document amount forms that chat-focused TypedAmounts skips: spaced or negative
	// currency signs ("$ 500.00", "$-500"), prefix currency/asset codes ("USD 500.00",
	// "USDC 500"), and signed or European-comma suffix amounts ("-500 USDC", "284,60 EUR").
	for _, m := range docSignAmountRe.FindAllStringSubmatchIndex(text, -1) {
		s, e := m[0], m[1]
		if inHandle(s, e) || isAlphaNumBefore(text, s) || isAlphaNumAt(text, e) {
			continue
		}
		sign := text[m[2]:m[3]]
		digits := text[m[4]:m[5]]
		cands = append(cands, docAmountCandidate{
			start: s, end: e, digits: digits, sym: docSignToCode[sign], priority: 1,
		})
	}
	for _, m := range docWordAmountRe.FindAllStringSubmatchIndex(text, -1) {
		s, e := m[0], m[1]
		if inHandle(s, e) || isAlphaNumBefore(text, s) || isAlphaNumAt(text, e) {
			continue
		}
		sym, ok := assetSyms[strings.ToLower(text[m[2]:m[3]])]
		if !ok {
			continue
		}
		cands = append(cands, docAmountCandidate{
			start: s, end: e, digits: text[m[4]:m[5]], sym: sym, priority: 1,
		})
	}
	for _, m := range docPostAmountRe.FindAllStringSubmatchIndex(text, -1) {
		s, e := m[0], m[1]
		if inHandle(s, e) || isAlphaNumBefore(text, s) || isAlphaNumAt(text, e) {
			continue
		}
		sym, ok := assetSyms[strings.ToLower(text[m[4]:m[5]])]
		if !ok {
			continue
		}
		cands = append(cands, docAmountCandidate{
			start: s, end: e, digits: text[m[2]:m[3]], sym: sym, priority: 1,
		})
	}
	// Parenthesized accounting negatives: "($500.00)", "(Ξ 1.5)", "(500.00)", "(1,250.50)".
	for _, m := range docParenSignAmountRe.FindAllStringSubmatchIndex(text, -1) {
		s, e := m[0], m[1]
		if inHandle(s, e) || isAlphaNumBefore(text, s) || isAlphaNumAt(text, e) {
			continue
		}
		sign := text[m[2]:m[3]]
		cands = append(cands, docAmountCandidate{
			start: s, end: e, digits: text[m[4]:m[5]], sym: docSignToCode[sign], neg: true, priority: 2,
		})
	}
	for _, m := range docParenBareAmountRe.FindAllStringSubmatchIndex(text, -1) {
		s, e := m[0], m[1]
		if inHandle(s, e) || isAlphaNumBefore(text, s) || isAlphaNumAt(text, e) {
			continue
		}
		cands = append(cands, docAmountCandidate{
			start: s, end: e, digits: text[m[2]:m[3]], sym: "AMT", neg: true, priority: 1,
		})
	}
	// Bare money-formatted tabular figures ("Subtotal 12,450.00", "Total Due: 13,340.25",
	// "1.284,60") and labeled bare integer totals ("Subtotal: 500"), skipping dates,
	// multi-dot versions/IPs, percentages, and hyphenated codes.
	for _, m := range docBareMoneyRe.FindAllStringSubmatchIndex(text, -1) {
		s, e := m[0], m[1]
		if inHandle(s, e) || !bareMoneyBoundary(text, s, e) {
			continue
		}
		cands = append(cands, docAmountCandidate{
			start: s, end: e, digits: text[m[2]:m[3]], sym: "AMT", priority: 0,
		})
	}
	for _, m := range docLabeledBareIntRe.FindAllStringSubmatchIndex(text, -1) {
		s, e := m[2], m[3]
		if inHandle(s, e) || !bareMoneyBoundary(text, s, e) {
			continue
		}
		cands = append(cands, docAmountCandidate{
			start: s, end: e, digits: text[s:e], sym: "AMT", priority: 0,
		})
	}
	if len(cands) == 0 {
		return text, nil
	}

	sort.Slice(cands, func(i, j int) bool {
		if cands[i].start != cands[j].start {
			return cands[i].start < cands[j].start
		}
		if (cands[i].end - cands[i].start) != (cands[j].end - cands[j].start) {
			return (cands[i].end - cands[i].start) > (cands[j].end - cands[j].start)
		}
		return cands[i].priority > cands[j].priority
	})

	type replacement struct {
		start, end int
		fallback   string
		suffix     string
		register   bool
	}
	var reps []replacement
	var items []thread.ChainAmountItem
	lastEnd := 0
	for _, c := range cands {
		if c.start < lastEnd {
			continue
		}
		lastEnd = c.end
		dec, dNeg, ok := normalizeDocumentDecimal(c.digits)
		neg := c.neg || dNeg
		cleanSym := sanitizeAmountSymbol(c.sym)
		if !ok || !canRegisterDocumentAmount(dec, cleanSym) {
			reps = append(reps, replacement{start: c.start, end: c.end, fallback: "[REDACTED_AMOUNT]"})
			continue
		}
		prefix := ""
		if neg {
			prefix = "-"
		}
		suffix := ""
		if cleanSym != "" && cleanSym != "AMT" {
			suffix = " " + cleanSym
		}
		items = append(items, thread.ChainAmountItem{
			Display: dec + " " + cleanSym,
			Meta:    vault.AmountMeta{Asset: cleanSym, Origin: origin},
		})
		reps = append(reps, replacement{start: c.start, end: c.end, fallback: prefix, suffix: suffix, register: true})
	}

	var handles []string
	if len(items) > 0 {
		handles, err = b.privacy.RegisterAmountsWithMeta(ctx, b.seq, items)
		if err != nil {
			return "", screenError{err}
		}
	}
	var out strings.Builder
	out.Grow(len(text))
	pos, hIdx := 0, 0
	for _, rep := range reps {
		out.WriteString(text[pos:rep.start])
		if rep.register {
			out.WriteString(rep.fallback)
			out.WriteString(handles[hIdx])
			out.WriteString(rep.suffix)
			hIdx++
		} else {
			out.WriteString(rep.fallback)
		}
		pos = rep.end
	}
	out.WriteString(text[pos:])
	return out.String(), nil
}

func matchTrailingAssetWord(text string, end int, asset string) (int, bool) {
	rest := text[end:]
	trimmed := strings.TrimLeft(rest, " \t")
	ws := len(rest) - len(trimmed)
	words := []string{asset}
	if strings.EqualFold(asset, "ETH") {
		words = []string{"ether", asset}
	}
	for _, w := range words {
		if len(trimmed) >= len(w) && strings.EqualFold(trimmed[:len(w)], w) {
			candEnd := end + ws + len(w)
			if !isAlphaNumAt(text, candEnd) {
				return candEnd, true
			}
		}
	}
	return 0, false
}

func isAlphaNumBefore(s string, pos int) bool {
	if pos <= 0 {
		return false
	}
	r, _ := utf8.DecodeLastRuneInString(s[:pos])
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

func isAlphaNumAt(s string, pos int) bool {
	if pos >= len(s) {
		return false
	}
	r, _ := utf8.DecodeRuneInString(s[pos:])
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

// bareMoneyBoundary ensures bare tabular money matches do not clip inside dates,
// multi-dot version/IP strings, comma-grouped digits, percentages, or hyphenated/slashed identifiers.
func bareMoneyBoundary(s string, start, end int) bool {
	if start > 0 {
		prev, size := utf8.DecodeLastRuneInString(s[:start])
		if unicode.IsLetter(prev) || unicode.IsDigit(prev) || prev == '.' || prev == '/' || prev == '_' || prev == '-' || prev == '\u2212' {
			return false
		}
		if prev == ',' && start-size > 0 {
			beforeComma, _ := utf8.DecodeLastRuneInString(s[:start-size])
			if unicode.IsDigit(beforeComma) {
				return false
			}
		}
	}
	if end < len(s) {
		next, size := utf8.DecodeRuneInString(s[end:])
		if unicode.IsLetter(next) || unicode.IsDigit(next) || next == '/' || next == '_' || next == '-' || next == '\u2212' || next == '%' {
			return false
		}
		if next == '.' && end+size < len(s) {
			afterDot, _ := utf8.DecodeRuneInString(s[end+size:])
			if unicode.IsDigit(afterDot) || unicode.IsLetter(afterDot) {
				return false
			}
		}
		if next == ',' && end+size < len(s) {
			afterComma, _ := utf8.DecodeRuneInString(s[end+size:])
			if unicode.IsDigit(afterComma) {
				return false
			}
		}
	}
	return true
}

func canRegisterDocumentAmount(dec, sym string) bool {
	return dec != "" && isValidAmountSymbol(sym) && len(dec)+1+len(sym) <= maxVaultAmountDisplayBytes
}

// maskDocumentNumber masks one or more unsettled or conflicting numbers in a document
// warning behind external [AMT_N] handles (or [REDACTED_AMOUNT] when non-canonical or over
// the vault display cap) when amounts are hidden.
func (b *resultBuilder) maskDocumentNumber(ctx context.Context, raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || !b.mode.MasksAmounts() {
		return raw, nil
	}
	if b.privacy == nil {
		return "", screenError{errors.New("app: privacy coordinator unavailable")}
	}
	registerOne := func(dec, sym string, neg bool) (string, error) {
		if !canRegisterDocumentAmount(dec, sym) {
			return "[REDACTED_AMOUNT]", nil
		}
		handles, err := b.privacy.RegisterAmountsWithMeta(ctx, b.seq, []thread.ChainAmountItem{{
			Display: dec + " " + sym,
			Meta:    vault.AmountMeta{Asset: sym, Origin: "document"},
		}})
		if err != nil {
			return "", screenError{err}
		}
		if neg {
			return "-" + handles[0], nil
		}
		return handles[0], nil
	}
	outerParenNeg := false
	if strings.HasPrefix(raw, "(") && strings.HasSuffix(raw, ")") && len(raw) > 2 {
		inner := strings.TrimSpace(raw[1 : len(raw)-1])
		if !strings.ContainsAny(inner, "()") {
			outerParenNeg = true
			raw = inner
		}
	}
	fields := strings.Fields(raw)
	if len(fields) == 2 {
		// "<number> <SYMBOL>" (e.g. "500 USDC").
		if dec, neg, ok := normalizeDocumentDecimal(fields[0]); ok && isValidAmountSymbol(fields[1]) {
			return registerOne(dec, fields[1], neg || outerParenNeg)
		}
		// "<SIGN|SYMBOL> <number>" (e.g. "$ 500.00", "Ξ 1.5", or "USD 500.00").
		if code, ok := docSignToCode[fields[0]]; ok {
			if dec, neg, ok := normalizeDocumentDecimal(fields[1]); ok {
				return registerOne(dec, code, neg || outerParenNeg)
			}
		} else if isValidAmountSymbol(fields[0]) {
			if dec, neg, ok := normalizeDocumentDecimal(fields[1]); ok {
				return registerOne(dec, fields[0], neg || outerParenNeg)
			}
		}
	}
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		sym := "AMT"
		num := f
		parenNeg := outerParenNeg
		if strings.HasPrefix(num, "(") && strings.HasSuffix(num, ")") && len(num) > 2 {
			parenNeg = true
			num = strings.TrimSpace(num[1 : len(num)-1])
		}
		for sign, code := range docSignToCode {
			if strings.HasPrefix(num, sign) {
				sym = code
				num = strings.TrimPrefix(num, sign)
				break
			}
		}
		dec, neg, ok := normalizeDocumentDecimal(num)
		if !ok {
			out = append(out, "[REDACTED_AMOUNT]")
			continue
		}
		masked, err := registerOne(dec, sym, neg || parenNeg)
		if err != nil {
			return "", err
		}
		out = append(out, masked)
	}
	return strings.Join(out, " "), nil
}

// normalizeDocumentDecimal converts a document digit string (including US grouping commas,
// European decimal commas such as "284,60" or "1.284,60", trailing fractional zeros, or a
// leading/trailing minus) into the canonical unsigned decimal accepted by vault displayAmountRe.
func normalizeDocumentDecimal(raw string) (string, bool, bool) {
	s := strings.TrimSpace(strings.ReplaceAll(raw, "\u2212", "-"))
	leadNeg := strings.HasPrefix(s, "-")
	trailNeg := strings.HasSuffix(s, "-")
	if leadNeg && trailNeg {
		return "", false, false
	}
	neg := leadNeg || trailNeg
	if leadNeg {
		s = strings.TrimPrefix(s, "-")
	} else if trailNeg {
		s = strings.TrimSuffix(s, "-")
	}
	if s == "" {
		return "", false, false
	}
	switch {
	case docEUCommaRe.MatchString(s):
		s = strings.Replace(strings.ReplaceAll(s, ".", ""), ",", ".", 1)
	case strings.Contains(s, ","):
		if !docUSGroupingRe.MatchString(s) {
			return "", false, false
		}
		s = strings.ReplaceAll(s, ",", "")
	}
	intPart, fracPart, hasDot := strings.Cut(s, ".")
	if intPart == "" {
		intPart = "0"
	}
	if strings.Contains(fracPart, ".") {
		return "", false, false
	}
	for i := 0; i < len(intPart); i++ {
		if intPart[i] < '0' || intPart[i] > '9' {
			return "", false, false
		}
	}
	for i := 0; i < len(fracPart); i++ {
		if fracPart[i] < '0' || fracPart[i] > '9' {
			return "", false, false
		}
	}
	intPart = strings.TrimLeft(intPart, "0")
	if intPart == "" {
		intPart = "0"
	}
	if hasDot {
		fracPart = strings.TrimRight(fracPart, "0")
	}
	if fracPart != "" {
		return intPart + "." + fracPart, neg, true
	}
	return intPart, neg, true
}

func isValidAmountSymbol(sym string) bool {
	if len(sym) == 0 || len(sym) > 16 {
		return false
	}
	if !((sym[0] >= 'A' && sym[0] <= 'Z') || (sym[0] >= 'a' && sym[0] <= 'z')) {
		return false
	}
	for i := 1; i < len(sym); i++ {
		c := sym[i]
		if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')) {
			return false
		}
	}
	return true
}

func sanitizeAmountSymbol(sym string) string {
	if isValidAmountSymbol(sym) {
		return sym
	}
	return "AMT"
}

// searchResults is the model's view of search hits that the URL rules kept: each URL is the
// [EXT_URL_N] handle the screen issues, and each title and snippet is web text. urls maps
// each URL handle to its URL.
func (b *resultBuilder) searchResults(ctx context.Context, hits []web.Result) (data json.RawMessage, urls map[string]string, err error) {
	results, urls, err := b.screenSearchHits(ctx, hits)
	if err != nil {
		return nil, nil, err
	}
	for i := range results {
		results[i].Title, results[i].Snippet = b.webData(results[i].Title), b.webData(results[i].Snippet)
	}
	data, err = json.Marshal(results)
	return data, urls, err
}

// screenSearchHits screens search hits that the URL rules kept: each URL becomes the
// [EXT_URL_N] handle the screen issues, and each title and snippet passes the web screen. The
// texts come back without the data marker, for storage; webData wraps them for the model.
func (b *resultBuilder) screenSearchHits(ctx context.Context, hits []web.Result) (results []web.Result, urls map[string]string, err error) {
	results = make([]web.Result, 0, len(hits))
	for _, hit := range hits {
		link, err := b.privacy.ScreenWebText(ctx, b.seq, hit.URL)
		if err != nil {
			return nil, nil, screenError{err}
		}
		ref, ok := b.privacy.LookupExternalHandle(link.Text)
		if !ok {
			continue
		}
		entry, err := b.privacy.ResolveExternal(ref)
		if err != nil {
			return nil, nil, err
		}
		if entry.Kind != vault.KindURL {
			continue
		}
		title, err := b.privacy.ScreenWebText(ctx, b.seq, hit.Title)
		if err != nil {
			return nil, nil, screenError{err}
		}
		snippet, err := b.privacy.ScreenWebText(ctx, b.seq, hit.Snippet)
		if err != nil {
			return nil, nil, screenError{err}
		}
		if urls == nil {
			urls = make(map[string]string)
		}
		urls[entry.Handle] = entry.CanonicalValue
		results = append(results, web.Result{Title: title.Text, URL: entry.Handle, Snippet: snippet.Text})
	}
	return results, urls, nil
}

// webData wraps screened web text in the reserved data marker, as webText does after its
// screen. Empty text stays empty.
func (b *resultBuilder) webData(text string) string {
	if text == "" {
		return ""
	}
	return vault.DataOpenMarker + text + vault.DataCloseMarker
}

// page is the model's view of a fetched page: its text is web text, and its domain is left
// out. text says whether usable page text remained.
func (b *resultBuilder) page(ctx context.Context, page web.Page) (data json.RawMessage, text bool, err error) {
	if page.Text != "" {
		if page.Text, err = b.webText(ctx, page.Text); err != nil {
			return nil, false, err
		}
	}
	page.Domain = ""
	data, err = json.Marshal(page)
	return data, page.Text != "", err
}

// hidesAmountIn reports whether text holds an amount that this mode keeps behind a handle.
// A failure to list the assets counts as one, so the caller fails closed.
func (b *resultBuilder) hidesAmountIn(text string) bool {
	if !b.mode.MasksAmounts() {
		return false
	}
	assets, err := allowedAssets()
	return err != nil || len(screen.TypedAmounts(text, assets)) > 0
}

// draftAmount is the amount of an open draft in the environment block or draft note: the
// exact digits when amounts are unmasked, or an existing vault [AMT_N] handle when masked
// (keeping derived calc_eval handles derived instead of upgrading them to TrustTrusted).
func (b *resultBuilder) draftAmount(ctx context.Context, amount, handle string) (string, error) {
	if !b.mode.MasksAmounts() {
		return amount, nil
	}
	if handle != "" {
		if e, ok := b.privacy.Entry(handle); ok && e.Kind == vault.KindAmount {
			return handle, nil
		}
	}
	return b.privacy.RegisterTypedAmount(ctx, b.seq, amount)
}

// usdPegged lists the registry symbols that Go treats as worth one US dollar each, for the
// 1:1 conversion of a USD amount (spec 7.2 rule 2). The registry carries no peg field.
var usdPegged = map[string]bool{"USDC": true, "USDT": true, "DAI": true}

func pegged(asset, unit string) bool {
	return unit == "USD" && usdPegged[strings.ToUpper(asset)]
}

// probeLimit is how many simulate and draft calls of a conversation may use an amount that
// the user did not type literally in the call's asset and unit while a hosted model sees
// amounts as references (spec 7.2 rule 3). Proposal: the value needs sign-off.
const probeLimit = 5

// callUnit is a call's unit argument in upper case, or "" when it is absent or names the
// call's asset.
func callUnit(unit, asset string) string {
	unit = strings.ToUpper(strings.TrimSpace(unit))
	if strings.EqualFold(unit, asset) {
		return ""
	}
	return unit
}

// chargeProbe is the probe budget of hosted_strict, shared by every tool that tries an amount
// against hidden balances. A tool calls it once its amount, asset and unit arguments are
// known and before it evaluates anything else. An amount the user typed literally in the
// call's asset, with no other unit, never counts. Any other amount counts, a currency
// conversion included even at 1:1, whether the call then passes or fails, and once the
// conversation has used the budget the call fails with probe_limit.
func (b *resultBuilder) chargeProbe(ctx context.Context, st *store.Store, amount, asset, unit string) error {
	return b.chargeProbeOnce(ctx, st, "", amount, asset, unit)
}

// chargeProbeOnce is chargeProbe for a test the conversation may repeat, such as a simulate
// and then a draft of the same transfer. test names what the call tries against the hidden
// balance (probeKey), and only its first try counts, since a repeat tells nothing new (IP6).
// An empty test always counts.
// shortcut: a balance can change between tries, so a free repeat can still tell whether it
// crossed the same amount; count repeats if a review finds that matters.
func (b *resultBuilder) chargeProbeOnce(ctx context.Context, st *store.Store, test, amount, asset, unit string) error {
	if !b.mode.MasksAmounts() || b.literal(strings.TrimSpace(amount), asset, callUnit(unit, asset)) {
		return nil
	}
	return b.charge(ctx, st, test)
}

// probeKey names one try of an amount against the hidden balance: the network and wallet
// whose balance it tries (a conversation is tied to neither), the kind of call, its target
// (a recipient, or the asset bought), and its amount, asset and unit as written.
// Two spellings of one try get two keys, which only charges more. An amount that a price
// converts is one try only within its turn: a later turn may convert at a new price.
// shortcut: a feed round that changes inside one turn makes a free repeat try a new amount;
// key on the converted base units if a review finds that matters.
func (b *resultBuilder) probeKey(env paymentEnv, kind, target, amount, asset, unit string) string {
	unit = callUnit(unit, asset)
	key := []string{strconv.FormatUint(uint64(env.profile.ChainID), 10), env.sender.Checksum(), kind, strings.TrimSpace(target), strings.TrimSpace(amount), asset, unit}
	if unit != "" && !pegged(asset, unit) {
		key = append(key, strconv.Itoa(b.seq))
	}
	return strings.Join(key, "\x00")
}

// chargeBatch is the probe charge of a call of two or more transfers in hosted_strict. The
// call tries the total of its amounts, a derived amount, against the hidden balance, so it
// counts once on top of chargeProbe for each amount, whether the call then passes or fails
// (spec 7.2 rule 3). legs are the probeKey of each transfer in call order, since the order
// decides which partial total fails first; the same legs in the same order count once.
// Proposal: the rule needs sign-off.
func (b *resultBuilder) chargeBatch(ctx context.Context, st *store.Store, legs []string) error {
	if len(legs) < 2 || !b.mode.MasksAmounts() {
		return nil
	}
	return b.charge(ctx, st, "batch\x00"+strings.Join(legs, "\x01"))
}

// charge counts one probe of the conversation, or nothing when test names a try the
// conversation already paid for, and fails with probe_limit once the budget is used.
func (b *resultBuilder) charge(ctx context.Context, st *store.Store, test string) error {
	ok, err := st.ChargeProbeOnce(ctx, b.privacy.ConversationID(), test, probeLimit)
	if err != nil {
		return err
	}
	if !ok {
		return failProbeLimit
	}
	return nil
}

// literal reports whether amount is the handle of digits the user typed with asset directly
// after them, or this turn's remembered amount with its remembered asset, used with no unit
// but that asset. A unit such as a currency converts the digits, so one typed "$50" could
// otherwise ask about each pegged asset in turn.
func (b *resultBuilder) literal(amount, asset, unit string) bool {
	if unit != "" || !vault.AmountHandleFullRe.MatchString(amount) {
		return false
	}
	if b.rememberedAmount != "" && amount == b.rememberedAmount && strings.EqualFold(asset, b.rememberedAsset) {
		return true
	}
	meta, ok := b.typedMeta(amount)
	return ok && slices.ContainsFunc(meta.TypedAssets, func(a string) bool { return strings.EqualFold(a, asset) })
}

// typedMeta returns the metadata of the trusted typed amount behind handle.
func (b *resultBuilder) typedMeta(handle string) (vault.AmountMeta, bool) {
	e, ok := b.privacy.Entry(handle)
	if !ok || e.Kind != vault.KindAmount || e.TrustClass != vault.TrustTrusted {
		return vault.AmountMeta{}, false
	}
	meta, err := e.ParsedAmountMeta()
	if err != nil || meta.Origin != "typed" {
		return vault.AmountMeta{}, false
	}
	return meta, true
}

// typedBindings merges the bindings of the typed records of an amount argument: the entry of
// a handle, or every typed entry whose digits have the same value as plain digits.
func (b *resultBuilder) typedBindings(raw string) (vault.AmountMeta, bool) {
	if vault.AmountHandleFullRe.MatchString(raw) {
		meta, ok := b.typedMeta(raw)
		// This turn's remembered asset binds the amount as an asset typed after it would, so
		// an earlier "$5" with the same digits does not make a remembered "5" a dollar amount.
		if ok && b.rememberedAmount != "" && raw == b.rememberedAmount {
			meta.TypedAssets = append(slices.Clone(meta.TypedAssets), b.rememberedAsset)
		}
		return meta, ok
	}
	want, ok := decimalValue(raw)
	if !ok {
		return vault.AmountMeta{}, false
	}
	var merged vault.AmountMeta
	found := false
	for _, e := range b.privacy.Snapshot().Entries {
		if v, ok := decimalValue(e.CanonicalValue); !ok || v.Cmp(want) != 0 {
			continue
		}
		meta, ok := b.typedMeta(e.Handle)
		if !ok {
			continue
		}
		found = true
		merged.TypedAssets = append(merged.TypedAssets, meta.TypedAssets...)
		merged.TypedFiat = append(merged.TypedFiat, meta.TypedFiat...)
	}
	slices.Sort(merged.TypedFiat)
	merged.TypedFiat = slices.Compact(merged.TypedFiat)
	return merged, found
}

// decimalValue reads digits as a number, with comma grouping allowed.
func decimalValue(digits string) (*big.Rat, bool) {
	if commaProposalDecimalRe.MatchString(digits) {
		digits = strings.ReplaceAll(digits, ",", "")
	}
	if !plainProposalDecimalRe.MatchString(digits) {
		return nil, false
	}
	return new(big.Rat).SetString(digits)
}

// proposalAmount resolves the amount argument of a simulate or draft tool to base units of
// asset. raw is a decimal or an [AMT_N] handle in every mode, and unit is the optional unit
// argument.
//   - A chain amount handle returns amount_not_typed, an unknown handle amount_unknown, a
//     derived or standing handle of another asset reference_asset_mismatch, and in
//     hosted_strict a plain decimal returns amount_not_typed (spec 7.2 rule 3).
//   - When the user typed the digits with a currency sign (spec 7.2 rule 2), a call with no
//     unit returns currency_unit_mismatch unless the user also typed the call's asset after
//     those digits or the asset is pegged to a typed sign, and a call whose unit is not one of
//     the typed signs returns currency_unit_mismatch.
//   - A unit other than the asset converts 1:1 for a pegged asset. Unit USD on ETH converts
//     at the ETH/USD feed that quote reads, rounded down to the wei, and returns how; a
//     reference that names an asset is not a dollar amount, so it is reference_asset_mismatch.
//     Any other unit returns price_unavailable.
func (b *resultBuilder) proposalAmount(ctx context.Context, res *thread.Resolver, raw, asset string, decimals uint8, unit string, quote usdQuote) (core.Units, *usdConversion, error) {
	unit = callUnit(unit, asset)
	viaFeed := unit == "USD" && asset == usdFeedAsset
	amountAsset := asset
	if viaFeed {
		amountAsset = unit
	}
	var units core.Units
	switch {
	case vault.AmountHandleFullRe.MatchString(raw):
		resolved, err := res.ResolveAmount(ctx, raw, amountAsset, decimals, true)
		switch {
		case errors.Is(err, thread.ErrExternalAmount):
			return core.Units{}, nil, failAmountNotTyped
		case errors.Is(err, thread.ErrAssetMismatch):
			return core.Units{}, nil, failReferenceAsset.with(map[string]string{"asset": b.amountAsset(raw)})
		case err != nil:
			return core.Units{}, nil, failAmountUnknown
		}
		if resolved.BaseUnits == nil || resolved.BaseUnits.Sign() <= 0 {
			return core.Units{}, nil, errInvalidAmount
		}
		if units, err = core.UnitsFromBigInt(resolved.BaseUnits); err != nil || units.IsZero() {
			return core.Units{}, nil, errInvalidAmount
		}
	case b.mode.MasksAmounts():
		return core.Units{}, nil, failAmountNotTyped
	default:
		var err error
		if units, err = parsePositiveUnits(raw, decimals); err != nil {
			return core.Units{}, nil, err
		}
	}
	if typed, ok := b.typedBindings(raw); ok && len(typed.TypedFiat) > 0 {
		mismatch := failCurrencyUnit.with(map[string][]string{"units": typed.TypedFiat})
		switch {
		case unit != "" && !slices.Contains(typed.TypedFiat, unit):
			return core.Units{}, nil, mismatch
		case unit == "" &&
			!slices.ContainsFunc(typed.TypedAssets, func(a string) bool { return strings.EqualFold(a, asset) }) &&
			!slices.ContainsFunc(typed.TypedFiat, func(tag string) bool { return pegged(asset, tag) }):
			return core.Units{}, nil, mismatch
		}
	}
	switch {
	case unit == "" || pegged(asset, unit):
		return units, nil, nil
	case !viaFeed:
		return core.Units{}, nil, failPriceUnavailable
	}
	q, err := quote(ctx)
	if err != nil {
		return core.Units{}, nil, err
	}
	wei, err := price.USDToWei(units.BigInt(), decimals, q)
	if errors.Is(err, price.ErrTooSmall) {
		return core.Units{}, nil, errInvalidAmount
	}
	if err != nil {
		return core.Units{}, nil, failPriceUnavailable
	}
	out, err := core.UnitsFromBigInt(wei)
	if err != nil {
		return core.Units{}, nil, failPriceUnavailable
	}
	return out, newUSDConversion(units.FormatDecimals(decimals), q), nil
}

// amountAsset is the asset that a derived or standing amount handle names.
func (b *resultBuilder) amountAsset(handle string) string {
	e, _ := b.privacy.Entry(handle)
	if meta, err := e.ParsedAmountMeta(); err == nil && meta.Asset != "" {
		return meta.Asset
	}
	_, asset, _ := strings.Cut(e.CanonicalValue, " ")
	return asset
}

// refusesPrivateArguments reports whether a contract read may not take the user's own
// accounts, contacts, or external handles as arguments: whenever amounts are masked
// (hosted_strict or local_strict), private contract reads must go through chain tools (DA-65).
func (b *resultBuilder) refusesPrivateArguments() bool {
	return b.mode.MasksAmounts()
}

// hidesCalcAmounts reports whether calc_eval must hide exact digits behind handles.
func (b *resultBuilder) hidesCalcAmounts() bool {
	return b.mode.MasksAmounts()
}

// formatCalcAmount formats a derived calc_eval amount for the model: handle only when
// amounts are masked, or exact value + handle when the privacy layer is off.
func (b *resultBuilder) formatCalcAmount(amount *big.Int, decimals uint8, asset, handle string) string {
	if b.mode.MasksAmounts() {
		return handle
	}
	return screen.FormatBalanceForModel(amount, decimals, asset, false) + " " + handle
}

// chargeCalcProbe charges one sensitive calc_eval comparison against the conversation's
// unified SQLite probe_budget when amounts are masked.
func (b *resultBuilder) chargeCalcProbe(ctx context.Context, st *store.Store) error {
	if !b.mode.MasksAmounts() || st == nil {
		return nil
	}
	return b.charge(ctx, st, "")
}

var errInvalidAmount = turn.RecoverableError{Code: "invalid_amount", Data: "An exact positive amount within the asset's decimal precision is required."}

// The causes of a failed preflight or simulation in a simulate or draft tool (spec 10.2).
// None of them carries revert text, revert bytes or a raw error: a contract's author
// controls those.
var (
	failInsufficientBalance = toolFailure{code: "insufficient_balance", retry: turn.RetryFixArguments,
		message: "The account does not hold enough of this asset for the transfers. shortfall says how much more it needs."}
	failInsufficientGas = toolFailure{code: "insufficient_gas", retry: turn.RetryFixArguments,
		message: "The account does not hold enough ETH for the payment and the maximum network fee."}
	failFeeCapExceeded = toolFailure{code: "fee_cap_exceeded", retry: turn.RetryLater,
		message: "The network fee is above the limit right now. Try again later."}
	failNoSwapRoute = toolFailure{code: "no_swap_route", retry: turn.RetryNever,
		message: "The Uniswap V2 router has no pool with enough liquidity for this swap."}
	failReverted = toolFailure{code: "reverted", retry: turn.RetryNever,
		message: "The transaction reverted in the simulation, so it would fail on chain. reason names a known cause or is reverted_other. failed_call, when present, is the call that reverted, counted from 1 in the order of the calls."}
	failSimulatorNotReady = toolFailure{code: "simulator_not_ready", retry: turn.RetryLater,
		message: "The payment simulator on this Mac is not ready or payment checks are off. Ask the user to check payment checks in Settings, or try again later."}
	failInvalidBatch = toolFailure{code: "invalid_batch", retry: turn.RetryFixArguments,
		message: "These transfers cannot be sent together in one batch. Send fewer at once, or one at a time."}
	failSimulationRefused = toolFailure{code: "simulation_refused", retry: turn.RetryNever,
		message: "The simulation found effects that do not match the transfers, or the account or asset cannot be used here, so nothing was prepared."}
	failChainChanged = toolFailure{code: "chain_changed", retry: turn.RetryLater,
		message: "The chain moved while the payment was checked. Try again."}
	failWalletChanged = toolFailure{code: "wallet_changed", retry: turn.RetryNever,
		message: "The wallet or network changed during this turn. Ask the user to send the request again."}
	failDraftUnknown = toolFailure{code: "draft_unknown", retry: turn.RetryFixArguments,
		message: "No draft of this conversation has that reference. Copy a reference from the drafts line of the latest [Environment] block."}
	failDraftClosed = toolFailure{code: "draft_closed", retry: turn.RetryNever,
		message: "That draft is already discarded or on its way to the wallet, so it cannot be discarded."}
	failAddressUntrusted = toolFailure{code: "address_untrusted", retry: turn.RetryNever,
		message: "Only an address the user typed can be saved as a contact. An address from a web page, a search or a chain read cannot. The user can add it in Settings."}
	failContactLabel = toolFailure{code: "invalid_label", retry: turn.RetryFixArguments,
		message: "A contact label is 1 to 128 characters with no control or format characters, or the [PERSON_N] or [CONTACT_N] reference that stands for a name in the user's message. Never invent a label: ask the user for the name."}
	failContactExists = toolFailure{code: "contact_exists", retry: turn.RetryNever,
		message: "This address is already a saved contact."}
	failContactLabelTaken = toolFailure{code: "contact_label_exists", retry: turn.RetryNever,
		message: "A saved contact already has this name. Ask the user for another name for this address."}
	failContactLookalike = toolFailure{code: "contact_lookalike", retry: turn.RetryNever,
		message: "This address looks like a saved contact's address but differs, so it was not saved. Ask the user to check it against a source they trust."}
)

// simulationView is the model's view of a simulated payment: the calls the wallet would
// sign, the balance changes, the maximum network fee and warning codes. Draft and Saved name
// the saved draft, if any.
type simulationView struct {
	Draft      string             `json:"draft,omitempty"`
	Saved      bool               `json:"saved"`
	Calls      []simulationCall   `json:"calls"`
	Changes    []simulationChange `json:"balance_changes"`
	MinimumOut string             `json:"minimum_received,omitempty"`
	MaxFee     string             `json:"max_network_fee,omitempty"`
	Warnings   []string           `json:"warnings,omitempty"`
	Simulator  string             `json:"simulator"`
	Block      *uint64            `json:"block,omitempty"`
	Note       string             `json:"note,omitempty"`
}

type simulationCall struct {
	Kind      string `json:"kind"`
	Target    string `json:"target,omitempty"`
	Recipient string `json:"recipient,omitempty"`
	Amount    string `json:"amount,omitempty"`
}

type simulationChange struct {
	Account string `json:"account"`
	Change  string `json:"change"`
	After   string `json:"after,omitempty"`
}

// simulation builds the model's view of a simulated payment and registers every handle it
// names, so a draft tool builds it before it saves the draft and then only sets the
// reference. named gives the handle or plain name of each address the view may show.
// Amounts follow the mode: exact for a local model and behind a handle for a hosted one. A
// local model also reads the sender's balance after the payment; a hosted one does not,
// because even a rounded remainder gives more digits of the balance than DA-38 allows.
func (b *resultBuilder) simulation(ctx context.Context, view simulatedReview, named map[core.Address]string) (simulationView, error) {
	var out simulationView
	out.Simulator = view.Mode
	out.Block = b.block(view.Block)
	out.Warnings = view.Warnings
	show := func(addr core.Address) (string, error) { return b.address(ctx, addr, named) }
	amounts := b.amounts()
	out.Calls = make([]simulationCall, len(view.Calls))
	for i, c := range view.Calls {
		out.Calls[i].Kind = c.Kind
		target, err := show(c.Target)
		if err != nil {
			return simulationView{}, err
		}
		out.Calls[i].Target = target
		if c.Kind == "atomic_batch" {
			continue
		}
		if out.Calls[i].Recipient, err = show(c.Recipient); err != nil {
			return simulationView{}, err
		}
		if c.Asset != "" {
			amounts.exact(c.Amount.BigInt(), c.Decimals, c.Asset, func(v string) { out.Calls[i].Amount = v })
		}
	}
	out.Changes = make([]simulationChange, len(view.Changes))
	for i, d := range view.Changes {
		account, err := show(d.Account)
		if err != nil {
			return simulationView{}, err
		}
		out.Changes[i].Account = account
		sign, magnitude := "+", new(big.Int).Set(d.Delta)
		if d.Delta.Sign() < 0 {
			sign = "-"
			magnitude.Neg(magnitude)
		}
		amounts.exact(magnitude, d.Decimals, d.Asset, func(v string) { out.Changes[i].Change = sign + v })
		if d.After != nil && !b.mode.MasksAmounts() {
			amounts.balance(d.After, d.Decimals, d.Asset, func(v string) { out.Changes[i].After = v })
		}
	}
	if view.MinOut != nil {
		amounts.exact(view.MinOut, view.MinOutDecimals, view.MinOutAsset, func(v string) { out.MinimumOut = v })
	}
	amounts.fee(view.MaxFeeWei, func(v string) { out.MaxFee = v })
	note, err := amounts.register(ctx)
	if err != nil {
		return simulationView{}, err
	}
	out.Note = note
	return out, nil
}

// callSimulationView is what the model reads of a simulated typed call (simulate_action,
// draft_action): the action, what the sender sends and receives, and the most the network
// fee can be. Amounts are exact for a local model and behind handles when masked.
type callSimulationView struct {
	Draft     string   `json:"draft,omitempty"`
	Saved     bool     `json:"saved"`
	Action    string   `json:"action"`
	Calls     int      `json:"wallet_calls"`
	Sends     []string `json:"sends"`
	Receives  []string `json:"receives"`
	MaxFee    string   `json:"max_network_fee,omitempty"`
	Simulator string   `json:"simulator"`
	Block     *uint64  `json:"block,omitempty"`
	Note      string   `json:"note,omitempty"`
}

func (b *resultBuilder) callSimulation(ctx context.Context, action string, review callPrepared, sends, receives []callAmount) (callSimulationView, error) {
	out := callSimulationView{Action: action, Calls: review.calls(), Simulator: string(review.result().Mode), Block: b.block(review.head().Number),
		Sends: make([]string, len(sends)), Receives: make([]string, len(receives))}
	amounts := b.amounts()
	for i, a := range sends {
		amounts.exact(a.Units, a.Decimals, a.Asset, func(v string) { out.Sends[i] = v })
	}
	for i, a := range receives {
		amounts.exact(a.Units, a.Decimals, a.Asset, func(v string) { out.Receives[i] = v })
	}
	amounts.fee(review.maxFee(), func(v string) { out.MaxFee = v })
	note, err := amounts.register(ctx)
	if err != nil {
		return callSimulationView{}, err
	}
	out.Note = note
	return out, nil
}

// shortfall is insufficient_balance with how much more of the asset the sender needs:
// exact for a local model, behind a handle for a hosted one.
func (b *resultBuilder) shortfall(ctx context.Context, asset string, decimals uint8, missing *big.Int) (toolFailure, error) {
	var data struct {
		Asset     string `json:"asset"`
		Shortfall string `json:"shortfall"`
		Note      string `json:"note,omitempty"`
	}
	data.Asset = asset
	amounts := b.amounts()
	amounts.exact(missing, decimals, asset, func(v string) { data.Shortfall = v })
	note, err := amounts.register(ctx)
	if err != nil {
		return toolFailure{}, err
	}
	data.Note = note
	return failInsufficientBalance.with(data), nil
}

// reverted is the revert failure: the closed reason code that sim decoded in Go and, when the
// simulator named it, the call that reverted, counted from 1 in the draft's order. Neither
// holds a digit of an amount, so every mode shows the same data. The revert text and bytes
// never reach the model (spec 10.2).
func (b *resultBuilder) reverted(failedCall int, reason sim.RevertReason) toolFailure {
	if !reason.Valid() {
		reason = sim.RevertOther
	}
	return failReverted.with(struct {
		Reason     sim.RevertReason `json:"reason"`
		FailedCall int              `json:"failed_call,omitempty"`
	}{reason, max(failedCall, 0)})
}

// discarded is the model's view of a discarded draft: its reference.
func (b *resultBuilder) discarded(ref string) (json.RawMessage, error) {
	return json.Marshal(map[string]string{"discarded": ref})
}

// contactSaved is the model's view of a saved contact: the trusted contact handle and its
// address handle so the model does not repeat the contact name twice ("saved Pia as Pia", F7).
func (b *resultBuilder) contactSaved(handle, addrHandle string) (json.RawMessage, error) {
	out := map[string]string{"saved": handle}
	if addrHandle != "" {
		out["address"] = addrHandle
	}
	return json.Marshal(out)
}

// eventFacts is what one app event says (spec 11.4), as typed Go values: its kind, the drafts
// it is about with their calls, its transaction hash, and for a replacement what replaced it.
type eventFacts struct {
	kind    store.EventKind
	drafts  []eventDraft
	tx      string
	outcome string
	// ref and detail name the record of a background event: an owner ref such as O1, and
	// its trigger (Proposal DA-111). Neither holds an amount.
	ref, detail string
}

// eventDraft is one draft that an event names: its reference and its calls as saved.
type eventDraft struct {
	ref   string
	calls []admittedPayment
}

// event is the model's view of an app event: one sentence of Go text inside the reserved
// event marker, which the screens keep user, page and model text from forging (spec 12.4). It
// names a draft by its reference, a transaction, address or ENS name by its handle, and an
// amount as the environment block does: exact for a local model and behind a handle when
// amounts are masked. The text is fixed once the event is written.
func (b *resultBuilder) event(ctx context.Context, f eventFacts) (string, error) {
	calls, err := b.eventCalls(ctx, f.drafts)
	if err != nil {
		return "", err
	}
	var tx string
	if f.tx != "" {
		if tx, _, err = b.txHash(ctx, f.tx); err != nil {
			return "", err
		}
	}
	names := draftNames(f.drafts)
	payment := "a payment"
	if names != "" {
		payment = "the payment of " + names
	}
	switch f.kind {
	case store.EventDraftCreated, store.EventDraftDiscarded, store.EventDraftExpired:
		if len(f.drafts) != 1 {
			return "", fmt.Errorf("app: event %q names %d drafts", f.kind, len(f.drafts))
		}
	}
	var body string
	switch f.kind {
	case store.EventDraftCreated:
		body = "Draft " + f.drafts[0].ref + " was saved and waits for the user's review: " + calls + "."
	case store.EventDraftDiscarded:
		body = "Draft " + f.drafts[0].ref + " was discarded."
	case store.EventDraftExpired:
		body = "The review of draft " + f.drafts[0].ref + " expired. The user must refresh its simulation before approving it."
	case store.EventApproved:
		body = "The user approved " + payment + " in the app, and the wallet opened to sign it: " + calls + "."
	case store.EventNotSent:
		body = "The wallet did not send " + payment + "."
	case store.EventSubmitted:
		body = "The wallet sent " + payment + " as transaction " + tx + ". It is not confirmed on chain yet."
	case store.EventConfirmed:
		body = "Transaction " + tx + " of " + payment + " is confirmed on chain: " + calls + "."
	case store.EventReverted:
		body = "Transaction " + tx + " of " + payment + " reverted on chain, so the payment did not happen. Only the network fee was spent."
	case store.EventReplaced:
		switch f.outcome {
		case "sped_up":
			body = "The wallet sent " + payment + " again with a higher fee as transaction " + tx + "."
		case "cancelled_in_wallet":
			body = "The user cancelled " + payment + " in the wallet, and transaction " + tx + " took its place."
		default:
			body = "Another transaction " + tx + " took the place of " + payment + " in the wallet, so the payment will not happen."
		}
	case store.EventDropped:
		body = "The network has no record of " + payment + ": the wallet did not send it, or the network dropped it."
	case store.EventOrderTriggered:
		body = "Saved order " + f.ref + " (" + f.detail + ") triggered."
		if f.outcome != "" {
			body += " Its draft could not be prepared: " + f.outcome + "."
		} else {
			body += " Its draft was saved for the user's review."
		}
	case store.EventOrderExpired:
		body = "Saved order " + f.ref + " (" + f.detail + ") expired before it triggered."
	case store.EventOrderFilled, store.EventBridgeArrived, store.EventAttestationReady, store.EventGMXExecuted, store.EventGMXCancelled:
		body = backgroundEventText(f, tx)
	case store.EventPrivateDone, store.EventPrivateFailed:
		body = privateEventText(f)
	default:
		return "", fmt.Errorf("app: no text for event %q", f.kind)
	}
	return vault.EventOpenMarker + body + vault.EventCloseMarker, nil
}

// eventCalls lists the calls of an event's drafts, each as the environment block lists a
// draft's calls, with an ENS recipient named by its [NAME_N] handle.
func (b *resultBuilder) eventCalls(ctx context.Context, drafts []eventDraft) (string, error) {
	var out []string
	for _, d := range drafts {
		for _, c := range d.calls {
			if c.Payment == nil && c.Proposal.Kind == "call" {
				amount, err := b.draftAmount(ctx, c.Proposal.Amount, c.AmountHandle)
				if err != nil {
					return "", err
				}
				out = append(out, c.Proposal.Mode+" "+amount+" "+c.Proposal.Asset)
				continue
			}
			if c.Payment == nil {
				continue
			}
			digits := c.Proposal.Amount
			if digits == "" {
				digits = c.Payment.Amount.FormatDecimals(c.Payment.Decimals)
			}
			amount, err := b.draftAmount(ctx, digits, c.AmountHandle)
			if err != nil {
				return "", err
			}
			parts := []string{"transfer", amount, c.Payment.Asset}
			switch {
			case c.Proposal.SwapFor != "":
				parts = []string{"swap", amount, c.Payment.Asset, "for", c.Proposal.SwapFor}
			case c.NameHandle != "" && c.Recipient != "":
				parts = append(parts, "to", c.NameHandle+" ("+c.Recipient+")")
			case c.Recipient != "":
				parts = append(parts, "to", c.Recipient)
			}
			out = append(out, strings.Join(append(parts, "on", c.Payment.ChainID.Name()), " "))
		}
	}
	if len(out) == 0 {
		return "no call is listed", nil
	}
	return strings.Join(out, "; "), nil
}

// draftNames names an event's drafts by reference: "draft D2" or "drafts D2 and D3".
func draftNames(drafts []eventDraft) string {
	refs := make([]string, 0, len(drafts))
	for _, d := range drafts {
		refs = append(refs, d.ref)
	}
	switch len(refs) {
	case 0:
		return ""
	case 1:
		return "draft " + refs[0]
	}
	return "drafts " + strings.Join(refs[:len(refs)-1], ", ") + " and " + refs[len(refs)-1]
}

// privateEventText is the outcome of a shield or private transfer that was sent: detail
// names which, outcome is the operation's message. It holds no amount or address.
func privateEventText(f eventFacts) string {
	what := strings.ToLower(f.detail)
	if f.kind == store.EventPrivateDone {
		return "The " + what + " passed Railgun's Proof of Innocence check. " + f.outcome
	}
	return "The " + what + " did not complete. " + f.outcome
}

// backgroundEventText is the fact of a worker's lifecycle event about an approved record
// (Proposal DA-111): the record's ref or detail, and its transaction handle when it has one.
func backgroundEventText(f eventFacts, tx string) string {
	what := map[store.EventKind]string{
		store.EventOrderFilled:      "was filled",
		store.EventBridgeArrived:    "arrived on the destination network",
		store.EventAttestationReady: "has its Circle attestation; the mint on the destination network can follow",
		store.EventGMXExecuted:      "was executed by a GMX keeper",
		store.EventGMXCancelled:     "was cancelled by GMX",
	}[f.kind]
	subject := strings.TrimSpace(f.ref + " " + f.detail)
	if subject == "" {
		subject = "The record"
	}
	text := subject + " " + what + "."
	if tx != "" {
		text += " Transaction " + tx + "."
	}
	if f.outcome != "" {
		text += " Outcome: " + f.outcome + "."
	}
	return text
}
