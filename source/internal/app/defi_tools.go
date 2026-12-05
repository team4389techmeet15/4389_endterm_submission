package app

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"

	"accesslayer/internal/core"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

// DeFi tools for chat (DA-84 to DA-95): reads at a verified block and the local card tools.
// Every action that moves funds is a draft_action call draft (call_drafts.go, Proposal
// DA-98); no tool here opens the wallet.

const (
	// numberArgument is a decimal or an [AMT_N] reference of this conversation.
	numberArgument  = `{"type":"string","pattern":"^(\\[AMT_[1-9][0-9]*\\]|(0|[1-9][0-9]*)(\\.[0-9]+)?)$","maxLength":64}`
	destArgument    = `{"type":"string","enum":["Base Sepolia","OP Sepolia","Arbitrum Sepolia"]}`
	feeTierArgument = `{"type":"string","enum":["0.01","0.05","0.3","1"]}`
)

var (
	amountRefRe  = regexp.MustCompile(`^\[AMT_[1-9][0-9]*\]$`)
	plainDecimal = regexp.MustCompile(`^(0|[1-9][0-9]*)(\.[0-9]+)?$`)
)

// defiTools lists the DeFi reads and actions. hasRPC says a network is active, and
// hasWallet says a wallet is connected or watched.
func (s *toolScope) defiTools(hasRPC, hasWallet bool) turn.Catalog {
	tools := s.cardTools()
	if !hasRPC || !hasWallet {
		return tools
	}
	if s.rpcProfile.ChainID == 0 || s.rpcProfile.ChainID == core.Sepolia {
		tools = append(tools, turnTool{
			name: "morpho_action", spec: draftSpec, api: s.api, savesDraft: true,
			description: "Draft a Morpho action on Sepolia. target is a vault or market key." + healthConditionWords,
			schema: schema(`"action":{"type":"string","enum":["vault_deposit","vault_withdraw","supply","withdraw","collateral_supply","collateral_withdraw","borrow","repay"]},`+
				`"target":{"type":"string","maxLength":60},"amount":`+numberArgument+`,"all":{"type":"boolean"},`+
				`"health_op":{"type":"string","enum":["gt","gte","lt","lte"]},"health_factor":`+healthFactorArgument, `"action","target"`),
			extract: s.extractMorphoFields,
			execute: s.morphoActionTool,
		})
	}
	tools = append(tools, s.defiReadToolDef())
	if s.api == nil || s.api.prompter != nil {
		tools = append(tools,
			turnTool{
				name: "watch_alert_ack", spec: watchAckSpec, api: s.api,
				description: "Acknowledge one open watcher alert by number after a native dialog; unlocks held venues.",
				schema:      schema(`"alert_id":{"type":"string","pattern":"^[1-9][0-9]{0,9}$"}`, `"alert_id"`),
				extract:     s.extractWatchAckFields,
				execute:     s.watchAckTool,
			},
			turnTool{
				name: "watch_expect", spec: watchAckSpec, api: s.api,
				description: "Watch for an expected incoming payment (add: token, optional amount, from [ADDR_N]/[CONTACT_N], note, within_hours, chain) or cancel by id. List with defi_read watch_expected.",
				schema: schema(`"action":{"type":"string","enum":["add","cancel"]},"token":{"type":"string","maxLength":24},"amount":`+amountArgument+`,`+
					`"from":{"type":"string","pattern":"^\\[(?:ADDR|CONTACT)_[1-9][0-9]*\\]$","maxLength":24},"note":{"type":"string","maxLength":120},"within_hours":{"type":"integer"},`+
					`"chain":{"type":"string","enum":["sepolia","arbitrum"]},"id":{"type":"string","pattern":"^[1-9][0-9]{0,9}$"}`, `"action"`),
				extract: s.extractWatchExpectFields,
				execute: s.watchExpectTool,
			},
		)
	}
	return tools
}

func (s *toolScope) defiReadToolDef() turnTool {
	if s.rpcProfile.ChainID == core.Anvil {
		return turnTool{
			name: "defi_read", spec: readSpec, api: s.api,
			description: "Read one DeFi record or state: ETH/USD price, flash history/status/quote, contract watcher alerts/status/activity/expected, or Uniswap V3 liquidity/pool state or quote.",
			schema: schema(`"what":{"type":"string","enum":["eth_price","flash_history","flash_status","flash_quote","watch_alerts","watch_status","watch_activity","watch_expected","liquidity_positions","liquidity_history","pool_state","pool_quote"]},`+
				`"fee_tier":`+feeTierArgument+`,"asset":{"type":"string","enum":["ETH","WETH","USDC"]},"amount":`+numberArgument+`,"source":{"type":"string","enum":["auto","uniswap"]}`, `"what"`),
			execute: s.defiReadTool,
		}
	}
	return turnTool{
		name: "defi_read", spec: readSpec, api: s.api,
		description: "Read one DeFi state: ETH/USD price, flash (history/status/quote), bridge/destination balance, GMX (orders/positions/health), watcher (alerts/status/activity/expected), Morpho (vaults/markets/positions/history/my_vaults/liquidations), or Uniswap V3 (liquidity/pool_state/pool_quote).",
		schema: schema(`"what":{"type":"string","enum":["eth_price","flash_history","flash_status","flash_quote","bridge_history","destination_balance",`+
			`"gmx_orders","gmx_positions","gmx_health","watch_alerts","watch_status","watch_activity","watch_expected","morpho_vaults","morpho_markets","morpho_positions","morpho_history","morpho_my_vaults","morpho_liquidations","liquidity_positions","liquidity_history","pool_state","pool_quote"]},`+
			`"destination":`+destArgument+`,"fee_tier":`+feeTierArgument+`,"asset":{"type":"string","enum":["ETH","WETH","USDC"]},"amount":`+numberArgument+
			`,"source":{"type":"string","enum":["auto","uniswap"]}`, `"what"`),
		execute: s.defiReadTool,
	}
}

func (s *toolScope) watchExpectTool(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	if s.windowTainted() {
		return nil, deniedError{
			code:    "watch_expect_tainted",
			message: "Outside text entered an earlier message of this chat, so expected payments cannot be changed here. Start a new chat to add or cancel an expected payment.",
		}
	}
	var args struct {
		Action      string `json:"action"`
		Token       string `json:"token"`
		Amount      string `json:"amount"`
		From        string `json:"from"`
		Note        string `json:"note"`
		WithinHours int    `json:"within_hours"`
		Chain       string `json:"chain"`
		ID          string `json:"id"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, turn.RecoverableError{Code: "invalid_arguments", Data: "Provide action add or cancel."}
	}
	if args.Action == "cancel" {
		id, err := strconv.ParseInt(args.ID, 10, 64)
		if err != nil || id <= 0 {
			return nil, turn.RecoverableError{Code: "invalid_arguments", Data: "Provide id from `expected payments`."}
		}
		if err := s.api.cancelWatchExpectation(ctx, id, true); err != nil {
			var decl declinedError
			if errors.As(err, &decl) {
				return nil, err
			}
			var apiErr *APIError
			if !errors.As(err, &apiErr) {
				return nil, err
			}
			return nil, readFailure(err)
		}
		return json.Marshal(map[string]int64{"cancelled": id})
	}
	req := WatchExpectRequest{Token: strings.TrimSpace(args.Token), Note: strings.TrimSpace(args.Note), WithinHours: args.WithinHours}
	if req.Token == "" {
		return nil, turn.RecoverableError{Code: "invalid_arguments", Data: "Provide token, such as USDC or ETH."}
	}
	if args.Chain == "arbitrum" {
		req.ChainID = watchArbitrumChain
	}
	if strings.TrimSpace(args.Amount) != "" {
		amt, err := s.defiNumber(ctx, args.Amount)
		if err != nil {
			return nil, err
		}
		req.Amount = amt
	}
	if f := strings.TrimSpace(args.From); f != "" {
		if !trustedSenderHandleRe.MatchString(f) || s.privacy == nil {
			return nil, turn.RecoverableError{Code: "invalid_sender", Data: "Copy the sender's [ADDR_N] or [CONTACT_N] handle from the user's message or contacts."}
		}
		addr, err := s.resolver().ResolveReadAccount(ctx, f)
		if err != nil {
			return nil, turn.RecoverableError{Code: "invalid_sender", Data: "Copy the sender's [ADDR_N] or [CONTACT_N] handle from the user's message or contacts."}
		}
		req.From = addr.Checksum()
	}
	if aliasRE.MatchString(req.Note) && s.privacy != nil {
		if label, err := s.resolver().ResolveNameLabel(req.Note); err == nil {
			req.Note = label
		}
	}
	e, err := s.api.addWatchExpectation(ctx, req, true)
	if err != nil {
		var decl declinedError
		if errors.As(err, &decl) {
			return nil, err
		}
		var apiErr *APIError
		if !errors.As(err, &apiErr) {
			return nil, err
		}
		return nil, readFailure(err)
	}
	return s.expectationFacts(ctx, "expectation", []store.WatchExpectation{e})
}

var (
	trustedSenderHandleRe = regexp.MustCompile(`^\[(?:ADDR|CONTACT)_[1-9][0-9]*\]$`)
	aliasRE               = regexp.MustCompile(`^\[PERSON_[1-9][0-9]*\]$`)
)

// watchAckSpec changes only local alert state, after a native dialog.
var watchAckSpec = turn.Spec{Reads: turn.ReadsPrivate, Effect: turn.EffectLocalWrite}

func (s *toolScope) watchAckTool(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	var args struct {
		AlertID string `json:"alert_id"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, turn.RecoverableError{Code: "invalid_arguments", Data: "Provide alert_id."}
	}
	id, err := strconv.ParseInt(args.AlertID, 10, 64)
	if err != nil || id <= 0 {
		return nil, turn.RecoverableError{Code: "invalid_arguments", Data: "Provide alert_id as a positive number."}
	}
	if err := s.api.ackWatchAlert(ctx, id, true); err != nil {
		var apiErr *APIError
		if !errors.As(err, &apiErr) {
			return nil, err
		}
		if apiErr.Code == "canceled" {
			return nil, declinedError{message: "The user declined to acknowledge the alert."}
		}
		return nil, readFailure(err)
	}
	return json.Marshal(map[string]int64{"acknowledged": id})
}

// defiArgs holds the parsed arguments for defi_read.
type defiArgs struct {
	What        string `json:"what"`
	Asset       string `json:"asset"`
	Amount      string `json:"amount"`
	Destination string `json:"destination"`
	FeeTier     string `json:"fee_tier"`
	Source      string `json:"source"`
}

func parseDefiArgs(raw json.RawMessage) (defiArgs, error) {
	var a defiArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return defiArgs{}, turn.RecoverableError{Code: "invalid_arguments", Data: "The arguments are not valid JSON for this tool."}
	}
	return a, nil
}

// defiNumber returns the decimal behind a number argument: an [AMT_N] reference of this
// conversation, or a plain decimal. An empty argument stays empty.
func (s *toolScope) defiNumber(ctx context.Context, raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	switch {
	case raw == "":
		return "", nil
	case amountRefRe.MatchString(raw):
		if s.privacy == nil {
			return "", turn.RecoverableError{Code: "amount_unknown", Data: "Copy an amount reference exactly from the conversation."}
		}
		resolved, err := s.resolver().ResolveAmount(ctx, raw, "", 0, true)
		switch {
		case err == nil:
			if resolved.TrustClass != vault.TrustTrusted && s.out != nil && s.api != nil && s.api.store != nil {
				if err := s.out.chargeCalcProbe(ctx, s.api.store); err != nil {
					return "", err
				}
			}
			return resolved.Decimal, nil
		case errors.Is(err, thread.ErrExternalAmount):
			return "", turn.RecoverableError{Code: "amount_not_typed", Data: "A payment amount must be a reference to an amount the user typed or derived in this conversation."}
		default:
			return "", turn.RecoverableError{Code: "amount_unknown", Data: "Copy an amount reference exactly from the conversation."}
		}
	case plainDecimal.MatchString(raw):
		// A hosted model may pass a plain number only when the user's message shows it as
		// is (a bare "cap to 50" the screen did not hide), so it reveals nothing new.
		if !s.out.plainNumberAllowed(typedVisibly(s.screened, raw)) {
			return "", turn.RecoverableError{Code: "amount_not_typed", Data: "Use an [AMT_N] reference, or a number exactly as the user typed it."}
		}
		return raw, nil
	}
	return "", turn.RecoverableError{Code: "invalid_arguments", Data: "Write a number as a plain decimal or copy an amount reference."}
}

// typedVisibly reports whether text shows number as a standalone decimal value, not part
// of a longer number, handle, date, or identifier. Equivalent canonical forms ("1,000" vs
// "1000", "1.50" vs "1.5") and endpoints of a two-number range ("100-200") match.
func typedVisibly(text, number string) bool {
	want, ok := canonicalPlainDecimal(number)
	if !ok {
		return false
	}
	isTokenBound := func(c byte) bool {
		return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '.' || c == '_' || c == '['
	}
	for i := 0; i < len(text); {
		if text[i] < '0' || text[i] > '9' {
			i++
			continue
		}
		start := i
		end := scanVisibleNumber(text, start)
		i = end

		before, after := byte(' '), byte(' ')
		if start > 0 {
			before = text[start-1]
		}
		if end < len(text) {
			after = text[end]
			// A sentence's full stop ("cap to 50.") is not a decimal point.
			if after == '.' && (end+1 == len(text) || text[end+1] < '0' || text[end+1] > '9') {
				after = ' '
			}
		}
		if isTokenBound(before) || isTokenBound(after) {
			continue
		}
		// Reject malformed comma groupings such as "0,500", "1000,500", or "1,234,56".
		if before == ',' && start >= 2 && text[start-2] >= '0' && text[start-2] <= '9' {
			continue
		}
		if after == ',' && end+1 < len(text) && text[end+1] >= '0' && text[end+1] <= '9' {
			continue
		}
		if before == '-' && !isRightEndpointOfRange(text, start, end) {
			continue
		}
		if before == '$' && start >= 2 && text[start-2] == '-' && !isRightEndpointOfRange(text, start-1, end) {
			continue
		}
		if after == '-' && !isLeftEndpointOfRange(text, start, end) {
			continue
		}
		if got, ok := canonicalPlainDecimal(text[start:end]); ok && got == want {
			return true
		}
	}
	return false
}

func scanVisibleNumber(text string, start int) int {
	j := start
	for j < len(text) && text[j] >= '0' && text[j] <= '9' {
		j++
	}
	intLen := j - start
	// Thousands commas are only valid after 1-3 leading digits not starting with '0'.
	if intLen >= 1 && intLen <= 3 && text[start] != '0' {
		for j+4 <= len(text) && text[j] == ',' &&
			text[j+1] >= '0' && text[j+1] <= '9' &&
			text[j+2] >= '0' && text[j+2] <= '9' &&
			text[j+3] >= '0' && text[j+3] <= '9' &&
			(j+4 == len(text) || text[j+4] < '0' || text[j+4] > '9') {
			j += 4
		}
	}
	if j+1 < len(text) && text[j] == '.' && text[j+1] >= '0' && text[j+1] <= '9' {
		j += 2
		for j < len(text) && text[j] >= '0' && text[j] <= '9' {
			j++
		}
	}
	return j
}

// isLeftEndpointOfRange reports whether text[start:end] is followed by a single hyphen and
// a second standalone number ("100-200", "1,800-$2,200"), rejecting multi-hyphen dates
// ("2026-01-15"), negative signs ("-$100-$200"), and dotted versions ("1-2.3.4").
func isLeftEndpointOfRange(text string, start, end int) bool {
	if start > 0 && text[start-1] == '-' {
		return false
	}
	if start >= 2 && text[start-1] == '$' && text[start-2] == '-' {
		return false
	}
	r := end + 1
	if r < len(text) && text[r] == '$' {
		r++
	}
	if r >= len(text) || text[r] < '0' || text[r] > '9' {
		return false
	}
	rEnd := scanVisibleNumber(text, r)
	if _, ok := canonicalPlainDecimal(text[r:rEnd]); !ok {
		return false
	}
	if rEnd < len(text) {
		after := text[rEnd]
		if after == '-' || after == '_' || (after >= 'a' && after <= 'z') || (after >= 'A' && after <= 'Z') {
			return false
		}
		if (after == '.' || after == ',') && rEnd+1 < len(text) && text[rEnd+1] >= '0' && text[rEnd+1] <= '9' {
			return false
		}
	}
	return true
}

// isRightEndpointOfRange reports whether text[start:end] is preceded by a standalone number
// and a single hyphen ("100-200", "$1,800-$2,200"), rejecting "-50", "-$100-$200", "INV-50",
// dotted versions ("1.2.3-50"), and multi-hyphen dates/chains.
func isRightEndpointOfRange(text string, start, end int) bool {
	if end < len(text) && text[end] == '-' {
		return false
	}
	l := start - 1 // points at '-'
	if l <= 0 || text[l-1] < '0' || text[l-1] > '9' {
		return false
	}
	j := l - 1
	for j > 0 && ((text[j-1] >= '0' && text[j-1] <= '9') || text[j-1] == '.' || text[j-1] == ',') {
		j--
	}
	// Validate the left token as a single valid plain decimal (rejects "1.2.3", "0,500", "01").
	if scanVisibleNumber(text, j) != l {
		return false
	}
	if _, ok := canonicalPlainDecimal(text[j:l]); !ok {
		return false
	}
	if j > 0 && text[j-1] == '$' {
		j--
	}
	if j > 0 {
		prev := text[j-1]
		if prev == '-' || prev == '_' || prev == '[' || prev == '.' || prev == ',' ||
			(prev >= 'a' && prev <= 'z') || (prev >= 'A' && prev <= 'Z') || (prev >= '0' && prev <= '9') {
			return false
		}
	}
	return true
}

func canonicalPlainDecimal(raw string) (string, bool) {
	s := strings.ReplaceAll(strings.TrimSpace(raw), ",", "")
	if s == "" {
		return "", false
	}
	dot := -1
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '.' {
			if dot >= 0 {
				return "", false
			}
			dot = i
		} else if c < '0' || c > '9' {
			return "", false
		}
	}
	intPart, fracPart := s, ""
	if dot >= 0 {
		intPart, fracPart = s[:dot], s[dot+1:]
		if intPart == "" || fracPart == "" {
			return "", false
		}
	}
	// Reject leading-zero identifiers/months like "0050" or "01".
	if len(intPart) > 1 && intPart[0] == '0' {
		return "", false
	}
	fracPart = strings.TrimRight(fracPart, "0")
	if fracPart == "" {
		return intPart, true
	}
	return intPart + "." + fracPart, true
}

// needNumber is defiNumber for a required argument.
func (s *toolScope) needNumber(ctx context.Context, raw, field string) (string, error) {
	v, err := s.defiNumber(ctx, raw)
	if err == nil && v == "" {
		err = turn.RecoverableError{Code: "invalid_arguments", Data: "Provide " + field + "."}
	}
	return v, err
}

// readFailure keeps the typed error code or uses read_unavailable for a network or store failure.
func readFailure(err error) error {
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Code != "" {
		return recoverableAPI(apiErr)
	}
	return turn.RecoverableError{Code: "read_unavailable", Retry: turn.RetryLater}
}

func (s *toolScope) defiReadTool(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	a, err := parseDefiArgs(raw)
	if err != nil {
		return nil, err
	}
	switch a.What {
	case "eth_price":
		turn.MarkPublicRead(ctx)
		return s.ethPriceFacts(ctx)
	case "flash_history":
		return s.flashHistoryFacts(ctx)
	case "flash_status":
		return s.flashStatusFacts(ctx)
	case "flash_quote":
		if a.Asset == "ETH" {
			return nil, turn.RecoverableError{Code: "invalid_arguments", Data: "A flash quote borrows USDC or WETH."}
		}
		amount, err := s.defiNumber(ctx, a.Amount)
		if err != nil {
			return nil, err
		}
		if !amountRefRe.MatchString(strings.TrimSpace(a.Amount)) {
			turn.MarkPublicRead(ctx)
		}
		return s.flashQuoteFacts(ctx, a.Asset, amount, a.Source)
	case "bridge_history":
		return s.bridgeHistoryFacts(ctx)
	case "destination_balance":
		if a.Destination == "" {
			return nil, turn.RecoverableError{Code: "invalid_arguments", Data: "Provide destination."}
		}
		return s.destinationBalanceFacts(ctx, a.Destination)
	case "gmx_orders":
		return s.gmxOrderFacts(ctx)
	case "gmx_positions":
		return s.gmxPositionFacts(ctx, false)
	case "gmx_health":
		return s.gmxPositionFacts(ctx, true)
	case "watch_alerts":
		return s.watchAlertFacts(ctx)
	case "watch_status":
		return s.watchStatusFacts(ctx)
	case "watch_activity":
		return s.watchActivityFacts(ctx)
	case "watch_expected":
		list, err := s.api.listWatchExpectations(ctx)
		if err != nil {
			return nil, readFailure(err)
		}
		return s.expectationFacts(ctx, "expected", list[:min(10, len(list))])
	case "morpho_vaults", "morpho_markets", "morpho_positions", "morpho_my_vaults":
		return s.morphoFacts(ctx, strings.TrimPrefix(a.What, "morpho_"))
	case "morpho_history":
		return s.morphoHistoryFacts(ctx)
	case "morpho_liquidations":
		return s.morphoLiquidationFacts(ctx)
	case "liquidity_positions":
		return s.liquidityPositions(ctx)
	case "liquidity_history":
		return s.liquidityHistoryFacts(ctx)
	case "pool_state", "pool_quote":
		if a.FeeTier == "" {
			return nil, turn.RecoverableError{Code: "invalid_arguments", Data: "Provide fee_tier."}
		}
		if a.What == "pool_state" {
			turn.MarkPublicRead(ctx)
			return s.poolStateFacts(ctx, a.FeeTier)
		}
		if a.Asset == "" {
			return nil, turn.RecoverableError{Code: "invalid_arguments", Data: "Provide asset to sell."}
		}
		amount, err := s.needNumber(ctx, a.Amount, "amount")
		if err != nil {
			return nil, err
		}
		if !amountRefRe.MatchString(strings.TrimSpace(a.Amount)) {
			turn.MarkPublicRead(ctx)
		}
		return s.poolQuoteFacts(ctx, a.FeeTier, a.Asset, amount)
	}
	return nil, turn.RecoverableError{Code: "invalid_arguments", Data: "Choose a supported read."}
}
