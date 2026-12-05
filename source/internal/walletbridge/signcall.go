package walletbridge

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/decode"
	"accesslayer/internal/core"
)

const maxVenueLabelLen = 24

// The registry.Role values this package acts on. This package may not import the
// registry, so signcall_test.go checks these copies against it.
const (
	roleWETH   = "weth"
	roleStETH  = "steth"
	roleWstETH = "wsteth"
)

// roleTokens are the fixed names the page shows for a call target that is itself a
// token, by its role: it wraps into WETH, stakes into stETH or wstETH, or unwraps WETH.
var roleTokens = map[string]TokenLabel{
	roleWETH:   {Symbol: "WETH", Decimals: 18},
	roleStETH:  {Symbol: "stETH", Decimals: 18},
	roleWstETH: {Symbol: "wstETH", Decimals: 18},
}

// ErrInvalidSignCallRequest indicates a typed DeFi call request failed Go validation.
var ErrInvalidSignCallRequest = errors.New("walletbridge: invalid sign call request")

// TokenView names one token field of a CallView. Address is a typed field and
// must match the calldata. Symbol and Decimals are display metadata, which
// StartSignCall takes from the request's Labels by Address.
type TokenView struct {
	Address  string `json:"address"` // strict EIP-55 token contract
	Symbol   string `json:"symbol"`
	Decimals uint8  `json:"decimals"`
}

// CallView describes one DeFi call to the bridge page. The typed fields mirror
// decode.DefiCall: strict EIP-55 addresses, canonical unsigned decimal strings,
// and nothing set for a field the kind does not carry. They are cross-checked
// against the calldata in Go (via chain/decode) and independently in plain
// TypeScript inside the bridge page. Venue, VenueContract and the token symbols
// and decimals are display metadata: StartSignCall fills them from the
// request's Labels, keyed by the addresses it decoded.
type CallView struct {
	Kind   string `json:"kind"`            // a decode.DefiKind
	Target string `json:"target"`          // the contract the wallet calls
	Venue  string `json:"venue,omitempty"` // e.g. "Uniswap v3"; empty for the WETH and staking kinds
	// VenueContract is the protocol contract that Venue names: the spender of an
	// approve, and the target of a swap or an Aave call. A revoke of an unlisted
	// spender has neither.
	VenueContract string `json:"venueContract,omitempty"`

	Token    TokenView `json:"token,omitzero"` // approved token, Aave reserve asset, or the stETH a wrap spends
	TokenIn  TokenView `json:"tokenIn,omitzero"`
	TokenOut TokenView `json:"tokenOut,omitzero"`

	Spender    string `json:"spender,omitempty"`
	Recipient  string `json:"recipient,omitempty"`  // swap recipient, or the Aave withdraw "to"
	OnBehalfOf string `json:"onBehalfOf,omitempty"` // Aave supply, borrow, and repay

	Amount    string `json:"amount,omitempty"` // empty when Max is set
	AmountIn  string `json:"amountIn,omitempty"`
	AmountOut string `json:"amountOut,omitempty"`
	MinOut    string `json:"minOut,omitempty"`
	MaxIn     string `json:"maxIn,omitempty"`

	Fee      uint32 `json:"fee,omitempty"`             // Uniswap v3 fee tier, in hundredths of a basis point
	Deadline uint64 `json:"deadline,omitempty,string"` // Unix seconds, as a decimal string in JSON
	Max      bool   `json:"max,omitempty"`             // the whole Aave balance or debt

	// Lighter holds the integer arguments of a Lighter L1CoreMessaging call (DA-96), as
	// canonical decimal strings in Lighter's own units.
	Lighter LighterView `json:"lighter,omitzero"`
	// Flash holds the plan of a flash_arbitrage call (DA-107) as canonical decimal strings.
	Flash FlashView `json:"flash,omitzero"`
	// CCTP holds the burn terms of a Circle CCTP forwarding burn, as canonical decimal strings.
	CCTP CCTPView `json:"cctp,omitzero"`
	// Position holds the fields of a Uniswap V3 liquidity call (DA-113) as canonical
	// decimal strings: token amounts in base units, ticks as signed integers.
	Position PositionView `json:"position,omitzero"`
}

// PositionView mirrors decode.PositionCall for the page. A field the kind does not carry
// is empty; the ticks are set for a mint only.
type PositionView struct {
	TokenID   string `json:"tokenId,omitempty"`
	Liquidity string `json:"liquidity,omitempty"`
	Amount0   string `json:"amount0,omitempty"`
	Amount1   string `json:"amount1,omitempty"`
	Min0      string `json:"min0,omitempty"`
	Min1      string `json:"min1,omitempty"`
	Lower     string `json:"lower,omitempty"`
	Upper     string `json:"upper,omitempty"`
}

// CCTPView mirrors decode.CCTPCall for the page: the destination domain, the most that
// Circle keeps in USDC base units, and the finality threshold.
type CCTPView struct {
	Domain   string `json:"domain,omitempty"`
	MaxFee   string `json:"maxFee,omitempty"`
	Finality string `json:"finality,omitempty"`
}

// FlashView mirrors decode.FlashCall for the page. Source is always "uniswap": only a
// Uniswap V3 pool lends.
type FlashView struct {
	Source    string `json:"source,omitempty"`
	LoanFee   string `json:"loanFee,omitempty"`
	BuyFee    string `json:"buyFee,omitempty"`
	SellFee   string `json:"sellFee,omitempty"`
	MinMid    string `json:"minMid,omitempty"`
	MinProfit string `json:"minProfit,omitempty"`
}

// roleFlashReceiver names the sender's own flash receiver in the page's role table. The
// receiver is derived per owner, so the page cannot pin it; Go derives it (decode.FlashReceiver).
const roleFlashReceiver = "flash_receiver"

// LighterView mirrors decode.LighterCall for the page. Every field is set for the kinds
// that carry it, including a zero, and empty otherwise.
type LighterView struct {
	Account   string `json:"account,omitempty"`
	Market    string `json:"market,omitempty"`
	Base      string `json:"base,omitempty"`
	Price     string `json:"price,omitempty"`
	Side      string `json:"side,omitempty"`      // "buy" or "sell"
	OrderType string `json:"orderType,omitempty"` // "limit" or "market"
	Asset     string `json:"asset,omitempty"`
	Route     string `json:"route,omitempty"`
}

// TokenLabel is the registry entry of one token contract that the page shows.
type TokenLabel struct {
	Symbol   string
	Decimals uint8
}

// Labels resolves what the bridge page shows for the contracts of a decoded
// call, from the caller's pinned token and protocol registries. This package
// may not import the registries (internal/archtest), so the caller supplies
// the lookup.
type Labels interface {
	// Token returns the registry entry of a listed token contract.
	Token(core.Address) (TokenLabel, bool)
	// Protocol returns the name of a pinned protocol contract that a call
	// targets or approves: a swap router, the lending pool, or wstETH.
	Protocol(core.Address) (string, bool)
}

// SignCallRequest is the typed request for a single DeFi call via eth_sendTransaction.
type SignCallRequest struct {
	From     string
	To       string
	ChainID  core.ChainID
	ValueWei core.Wei
	Data     []byte
	// Call holds the typed fields the caller expects. Its display metadata may be
	// left empty; any that is set must equal what Labels returns.
	Call CallView
	// Targets is required. StartSignCall decodes the calldata by the role of its
	// target with it, and the page receives the roles of the call's addresses.
	Targets decode.Targets
	// GasLimit is required: the simulated gas limit, MinCallGasLimit to MaxCallGasLimit.
	GasLimit uint64
	// TokenDecimals is required. It holds decimals() read at the review head for every
	// token of the call, and nothing else, and each entry must equal the Labels entry.
	TokenDecimals map[core.Address]uint8
	// CheckTargets is required. StartSignCall calls it with the call that it decoded
	// itself from the bytes the browser will receive, and refuses the request when it is
	// nil or returns an error. The caller checks there that the target, the tokens and
	// the spender are pinned registry contracts, which this package cannot know.
	CheckTargets func(decode.DefiCall) error
	// Labels is required. StartSignCall asks it for every contract of the call it
	// decoded and refuses the request when it does not know one.
	Labels Labels
	// BeforeOpen persists the operation ID before the browser receives its token.
	BeforeOpen func(context.Context, Operation) error
	// Step, when set, marks the call as one step of calls sent one at a time, so the page
	// says which step it is. The zero value marks a call that stands alone.
	Step SignCallStep
}

// SignCallStep is the place of a call among calls sent one at a time: Index counts from
// 1 to Count, and Count is MinBatchCalls to MaxBatchCalls.
type SignCallStep struct {
	Index int `json:"index"`
	Count int `json:"count"`
}

type sessionSignCall struct {
	From     string   `json:"from"`
	To       string   `json:"to"`
	ValueHex string   `json:"valueHex"`
	DataHex  string   `json:"dataHex"`
	GasHex   string   `json:"gasHex"`
	View     CallView `json:"view"`
	// Roles maps each address of the call that holds a registry role to that role. The
	// page picks its selector table by the role of the target.
	Roles map[string]string `json:"roles"`
	// Tokens maps each token of the call to the decimals read at the review head.
	Tokens map[string]uint8 `json:"tokens"`
	Step   *SignCallStep    `json:"step,omitempty"`
}

// StartSignCall validates a typed single DeFi call request (EIP-55 addresses,
// Sepolia/Anvil chain, calldata decoded by the role of its target and equal to
// every typed field of the CallView, proceeds to the sender only, a deadline
// after the bridge clock, the caller's registry check, a bounded gas hint, and
// head decimals equal to the registry's) and opens the bridge. The page shows
// display metadata that the request's Labels gave for the decoded addresses,
// never metadata copied from the request.
func (b *Bridge) StartSignCall(ctx context.Context, browserBundleID string, req SignCallRequest) (Operation, error) {
	fromAddr, payload, err := validateSignCallRequest(req, b.clock())
	if err != nil {
		return Operation{}, err
	}
	return b.startOperation(ctx, browserBundleID, KindSignCall, req.ChainID, "", fromAddr, opPayload{signCall: payload}, req.BeforeOpen)
}

// TypedCallView renders the typed fields of a decoded call in the text form a
// CallView carries, with no display metadata.
func TypedCallView(c decode.DefiCall) CallView {
	v := CallView{
		Kind:       string(c.Kind),
		Target:     addressText(c.Target),
		Token:      TokenView{Address: addressText(c.Token)},
		TokenIn:    TokenView{Address: addressText(c.TokenIn)},
		TokenOut:   TokenView{Address: addressText(c.TokenOut)},
		Spender:    addressText(c.Spender),
		Recipient:  addressText(c.Recipient),
		OnBehalfOf: addressText(c.OnBehalfOf),
		Amount:     unitsText(c.Amount),
		AmountIn:   unitsText(c.AmountIn),
		AmountOut:  unitsText(c.AmountOut),
		MinOut:     unitsText(c.MinOut),
		MaxIn:      unitsText(c.MaxIn),
		Fee:        c.Fee,
		Deadline:   c.Deadline,
		Max:        c.Max,
	}
	if c.Kind == decode.KindERC20Approve {
		// A revoke states its zero amount instead of leaving the field out.
		v.Amount = c.Amount.String()
	}
	v.Lighter = lighterView(c)
	if c.Kind == decode.KindFlashArbitrage {
		n := func(v uint32) string { return strconv.FormatUint(uint64(v), 10) }
		f := c.Flash
		// decode.FlashRun accepts only a Uniswap V3 lender.
		v.Flash = FlashView{Source: "uniswap", LoanFee: n(f.LoanFee), BuyFee: n(f.BuyFee), SellFee: n(f.SellFee), MinMid: f.MinMid.String(), MinProfit: f.MinProfit.String()}
	}
	if pc := c.Position; pc != (decode.PositionCall{}) {
		v.Position = PositionView{TokenID: unitsText(pc.TokenID), Liquidity: unitsText(pc.Liquidity), Amount0: unitsText(pc.Amount0),
			Amount1: unitsText(pc.Amount1), Min0: unitsText(pc.Min0), Min1: unitsText(pc.Min1)}
		if c.Kind == decode.KindV3Mint {
			v.Position.Lower, v.Position.Upper = strconv.Itoa(int(pc.Lower)), strconv.Itoa(int(pc.Upper))
		}
	}
	if c.Kind == decode.KindCCTPBurnWithHook {
		v.CCTP = CCTPView{Domain: strconv.FormatUint(uint64(c.CCTP.Domain), 10), MaxFee: c.CCTP.MaxFee.String(),
			Finality: strconv.FormatUint(uint64(c.CCTP.Finality), 10)}
	}
	return v
}

func lighterView(c decode.DefiCall) LighterView {
	l := c.Lighter
	n := func(v uint64) string { return strconv.FormatUint(v, 10) }
	switch c.Kind {
	case decode.KindLighterCreateOrder:
		side, kind := "buy", "limit"
		if l.IsAsk == 1 {
			side = "sell"
		}
		if l.OrderType == decode.LighterOrderMarket {
			kind = "market"
		}
		return LighterView{Account: n(l.AccountIndex), Market: n(l.MarketIndex), Base: n(l.BaseAmount), Price: n(l.Price), Side: side, OrderType: kind}
	case decode.KindLighterCancelAll:
		return LighterView{Account: n(l.AccountIndex)}
	case decode.KindLighterWithdraw:
		return LighterView{Account: n(l.AccountIndex), Asset: n(l.AssetIndex), Route: n(uint64(l.RouteType)), Base: n(l.BaseAmount)}
	}
	return LighterView{}
}

// ValidateSignCall runs the bridge's own checks on a sign_call request at now.
// The benchmark uses it to see a faulty request fail where the bridge would refuse it.
func ValidateSignCall(req SignCallRequest, now time.Time) error {
	_, _, err := validateSignCallRequest(req, now)
	return err
}

func validateSignCallRequest(req SignCallRequest, now time.Time) (core.Address, *sessionSignCall, error) {
	refuse := func(err error) (core.Address, *sessionSignCall, error) {
		return core.Address{}, nil, fmt.Errorf("%w: %w", ErrInvalidSignCallRequest, err)
	}
	if err := req.ChainID.Validate(); err != nil {
		return refuse(err)
	}
	fromAddr, err := parseStrictEIP55(req.From)
	if err != nil || fromAddr.IsZero() {
		return refuse(errors.New("invalid EIP-55 sender address"))
	}
	c, err := checkTypedCall(callChecks{req.ChainID, fromAddr, req.Targets, req.CheckTargets, req.Labels, now}, req.To, req.ValueWei, req.Data, req.Call)
	if err != nil {
		return refuse(err)
	}
	gasHex, err := gasHintHex(req.GasLimit)
	if err != nil {
		return refuse(err)
	}
	tokens, err := checkTokenDecimals(callTokens(req.Targets, c.decoded), req.Labels, req.TokenDecimals)
	if err != nil {
		return refuse(err)
	}
	var step *SignCallStep
	if req.Step != (SignCallStep{}) {
		if req.Step.Count < MinBatchCalls || req.Step.Count > MaxBatchCalls || req.Step.Index < 1 || req.Step.Index > req.Step.Count {
			return refuse(fmt.Errorf("step %d of %d", req.Step.Index, req.Step.Count))
		}
		step = &SignCallStep{Index: req.Step.Index, Count: req.Step.Count}
	}
	roles := map[string]string{}
	addRoles(roles, c.decoded, req.Targets)
	return fromAddr, &sessionSignCall{
		From:     fromAddr.Checksum(),
		To:       c.to.Checksum(),
		ValueHex: unitsToHex(c.value),
		DataHex:  "0x" + hex.EncodeToString(c.data),
		GasHex:   gasHex,
		View:     c.view,
		Roles:    roles,
		Tokens:   tokens,
		Step:     step,
	}, nil
}

// callChecks holds what every typed call of one request is checked with.
type callChecks struct {
	chainID      core.ChainID
	from         core.Address
	targets      decode.Targets
	checkTargets func(decode.DefiCall) error
	labels       Labels
	now          time.Time
}

// checkedCall is one typed call that decoded by its target, pays its proceeds to the
// sender, passed the caller's registry check, matches its view, and carries the labels
// the page shows.
type checkedCall struct {
	to      core.Address
	value   core.Wei
	data    []byte
	decoded decode.DefiCall
	view    CallView
}

func checkTypedCall(k callChecks, toRaw string, value core.Wei, rawData []byte, call CallView) (checkedCall, error) {
	// Targets, CheckTargets and Labels are caller code. They run between the decode and
	// the encoding for the page, so the bytes are copied once and only the copy is used.
	data := bytes.Clone(rawData)
	toAddr, err := parseStrictEIP55(toRaw)
	if err != nil || toAddr.IsZero() {
		return checkedCall{}, errors.New("invalid EIP-55 target address")
	}
	if k.targets == nil {
		return checkedCall{}, errors.New("missing registry targets")
	}
	decoded, err := decode.DecodeCall(chain.Payload{ChainID: k.chainID, From: k.from, To: toAddr, Value: value, Data: data}, k.targets)
	if err != nil {
		return checkedCall{}, err
	}
	if err := decode.CheckOwnProceeds(decoded, k.from); err != nil {
		return checkedCall{}, err
	}
	if decoded.Deadline != 0 && decoded.Deadline <= uint64(max(k.now.Unix(), 0)) {
		return checkedCall{}, errors.New("swap deadline has passed")
	}
	if k.checkTargets == nil {
		return checkedCall{}, errors.New("missing registry target check")
	}
	if err := k.checkTargets(decoded); err != nil {
		return checkedCall{}, err
	}
	view := TypedCallView(decoded)
	if typedFields(call) != view {
		return checkedCall{}, errors.New("call view does not match decoded calldata")
	}
	if k.labels == nil {
		return checkedCall{}, errors.New("missing registry display lookup")
	}
	if err := labelCall(&view, decoded, k.labels, k.targets); err != nil {
		return checkedCall{}, err
	}
	if !metadataAgrees(call, view) {
		return checkedCall{}, errors.New("display metadata differs from the registry lookup")
	}
	return checkedCall{to: toAddr, value: value, data: data, decoded: decoded, view: view}, nil
}

// typedFields returns v without its display metadata.
func typedFields(v CallView) CallView {
	v.Venue, v.VenueContract = "", ""
	v.Token = TokenView{Address: v.Token.Address}
	v.TokenIn = TokenView{Address: v.TokenIn.Address}
	v.TokenOut = TokenView{Address: v.TokenOut.Address}
	return v
}

// targetToken reports whether the call acts on its target as a token that the page
// names by role: a WETH wrap or unwrap, or a Lido stake or wrap.
func targetToken(c decode.DefiCall) bool {
	switch c.Kind {
	case decode.KindWETHDeposit, decode.KindWETHWithdraw, decode.KindLidoSubmit, decode.KindLidoStakeWrap, decode.KindWstETHWrap, decode.KindWstETHUnwrap:
		return true
	}
	return false
}

// labelCall fills the display metadata of view from the lookup, keyed by the
// addresses of the decoded call: the symbol and decimals of every token it
// carries, and the name of the protocol contract it approves or targets. It
// refuses a contract the lookup does not know or a label the page cannot show.
func labelCall(view *CallView, c decode.DefiCall, labels Labels, targets decode.Targets) error {
	for _, field := range []struct {
		addr core.Address
		dst  *TokenView
	}{{c.Token, &view.Token}, {c.TokenIn, &view.TokenIn}, {c.TokenOut, &view.TokenOut}} {
		if field.addr.IsZero() {
			continue
		}
		label, ok := labels.Token(field.addr)
		if !ok {
			return errors.New("token is not in the registry display lookup")
		}
		if !validAssetSymbol(label.Symbol) || strings.EqualFold(label.Symbol, "ETH") || label.Decimals > maxTokenDecimals {
			return errors.New("registry display lookup gave an invalid token symbol or decimals")
		}
		field.dst.Symbol, field.dst.Decimals = label.Symbol, label.Decimals
	}
	switch {
	case targetToken(c):
		role, ok := targets.Role(c.Target)
		want, named := roleTokens[string(role)]
		label, listed := labels.Token(c.Target)
		if !ok || !named || !targets.IsToken(c.Target) || !listed || label != want {
			return fmt.Errorf("target is not the registry %s token", c.Kind)
		}
		return nil
	case c.Kind == decode.KindRocketPoolDeposit, c.Kind == decode.KindFlashDeploy, c.Kind == decode.KindFlashArbitrage:
		// The flash calls name their contract on the page: the pinned deployer, or the
		// sender's own receiver.
		return nil
	}
	contract := c.Target
	if c.Kind == decode.KindERC20Approve {
		contract = c.Spender
	}
	name, ok := labels.Protocol(contract)
	if !ok {
		if c.Kind == decode.KindERC20Approve && c.Amount.IsZero() {
			// A revoke may name any spender: the page shows its address instead.
			return nil
		}
		return errors.New("protocol contract is not in the registry display lookup")
	}
	if !validVenueLabel(name) {
		return errors.New("registry display lookup gave an invalid protocol name")
	}
	view.Venue, view.VenueContract = name, contract.Checksum()
	return nil
}

// metadataAgrees reports whether every piece of display metadata that the
// caller set equals what the lookup gave. Unset metadata is filled from the lookup.
func metadataAgrees(req, view CallView) bool {
	for _, pair := range [][2]TokenView{{req.Token, view.Token}, {req.TokenIn, view.TokenIn}, {req.TokenOut, view.TokenOut}} {
		if (pair[0].Symbol != "" || pair[0].Decimals != 0) && pair[0] != pair[1] {
			return false
		}
	}
	return (req.Venue == "" || req.Venue == view.Venue) && (req.VenueContract == "" || req.VenueContract == view.VenueContract)
}

// callTokens lists the tokens of the calls once each: every token field they carry, and
// a target that is a listed token.
func callTokens(targets decode.Targets, calls ...decode.DefiCall) []core.Address {
	var out []core.Address
	add := func(a core.Address) {
		for _, seen := range out {
			if seen == a {
				return
			}
		}
		out = append(out, a)
	}
	for _, c := range calls {
		for _, a := range []core.Address{c.Token, c.TokenIn, c.TokenOut} {
			if !a.IsZero() {
				add(a)
			}
		}
		if targets.IsToken(c.Target) {
			add(c.Target)
		}
	}
	return out
}

// checkTokenDecimals requires the head decimals of exactly these tokens, each equal to
// the registry's, and returns the page's token table.
func checkTokenDecimals(tokens []core.Address, labels Labels, decimals map[core.Address]uint8) (map[string]uint8, error) {
	if len(decimals) != len(tokens) {
		return nil, fmt.Errorf("token decimals cover %d tokens, the calls have %d", len(decimals), len(tokens))
	}
	out := make(map[string]uint8, len(tokens))
	for _, token := range tokens {
		got, ok := decimals[token]
		if !ok {
			return nil, fmt.Errorf("no head decimals for token %s", token.Checksum())
		}
		label, listed := labels.Token(token)
		if !listed || label.Decimals != got {
			return nil, fmt.Errorf("token %s has %d decimals at the head, the registry says %d", token.Checksum(), got, label.Decimals)
		}
		out[token.Checksum()] = got
	}
	return out, nil
}

// addRoles maps every address of the call that holds a registry role to that role.
func addRoles(out map[string]string, c decode.DefiCall, targets decode.Targets) {
	for _, a := range []core.Address{c.Target, c.Token, c.TokenIn, c.TokenOut, c.Spender} {
		if role, ok := targets.Role(a); ok && !a.IsZero() {
			out[a.Checksum()] = string(role)
		}
	}
	if c.Kind == decode.KindFlashArbitrage {
		out[c.Target.Checksum()] = roleFlashReceiver
	}
}

func addressText(a core.Address) string {
	if a.IsZero() {
		return ""
	}
	return a.Checksum()
}

func unitsText(u core.Units) string {
	if u.IsZero() {
		return ""
	}
	return u.String()
}

func validVenueLabel(s string) bool {
	if len(s) == 0 || len(s) > maxVenueLabelLen || s[0] == ' ' || s[len(s)-1] == ' ' {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= '0' && c <= '9') || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == ' ' || c == '.' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}
