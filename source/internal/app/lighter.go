package app

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"strings"

	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/turn"
)

// Lighter testnet trading (DA-96). Reads go to Lighter's testnet API through egress
// purpose lighter, a fixed third-party service (turn.EgressService). Every write is a
// lighter_* call draft (action_lighter.go): a Sepolia transaction to the pinned
// L1CoreMessaging contract that the user approves on the review card and sends from their
// own wallet. The app holds no Lighter key.
const (
	lighterMarketsTool = "lighter_markets"
	lighterAccountTool = "lighter_get_account"
)

// Lighter's testnet USDC: its asset index and decimals (GET /api/v1/assetDetails, checked
// 2026-11-29). A withdrawal checks the account's own asset list names the same index.
const (
	lighterUSDCAsset    = 3
	lighterUSDCDecimals = 6
	lighterFaucetURL    = "https://testnet.app.lighter.xyz"
	// lighterNotFound is the code Lighter answers for an address with no account.
	lighterNotFound = 21100
)

var (
	// lighter_markets takes zero arguments and fetches a static public market list, so it
	// sends no user or model-controlled data (EgressNone). lighter_get_account sends the
	// user's L1 wallet address to Lighter's API and stays guarded as EgressService.
	lighterMarketsSpec = turn.Spec{Egress: turn.EgressNone}
	lighterAccountSpec = turn.Spec{Reads: turn.ReadsPrivate, Egress: turn.EgressService}
)

// lighterTools are the Lighter reads of a turn on Sepolia; the account read only with a wallet.
func (s *toolScope) lighterTools(withWallet bool) turn.Catalog {
	tools := turn.Catalog{
		turnTool{
			name: lighterMarketsTool, spec: lighterMarketsSpec, api: s.api,
			description: "List the perpetual markets of Lighter's testnet exchange with their mark price, size and price decimals, and minimum size. Lighter is a test network: nothing on it has value.",
			schema:      schema(``, ``), execute: s.lighterMarkets,
		},
	}
	if !withWallet {
		return tools
	}
	return append(tools, turnTool{
		name: lighterAccountTool, spec: lighterAccountSpec, api: s.api,
		description: "Read the user's own Lighter testnet account: collateral, available balance and open positions. " +
			"An account exists only after the user took test funds from Lighter's testnet faucet.",
		schema: schema(``, ``), execute: s.lighterAccount,
	})
}

// lighterMarket is one perpetual market of GET /api/v1/orderBookDetails.
type lighterMarket struct {
	Symbol        string `json:"symbol"`
	MarketID      uint64 `json:"market_id"`
	MarketType    string `json:"market_type"`
	Status        string `json:"status"`
	SizeDecimals  uint8  `json:"size_decimals"`
	PriceDecimals uint8  `json:"price_decimals"`
	MinBaseAmount string `json:"min_base_amount"`
	MinQuote      string `json:"min_quote_amount"`
	MarkPrice     string `json:"mark_price"`
}

// lighterAccountRow is one account of GET /api/v1/account.
type lighterAccountRow struct {
	Index            uint64 `json:"index"`
	L1Address        string `json:"l1_address"`
	Collateral       string `json:"collateral"`
	AvailableBalance string `json:"available_balance"`
	Positions        []struct {
		Symbol        string `json:"symbol"`
		Sign          int    `json:"sign"`
		Position      string `json:"position"`
		AvgEntryPrice string `json:"avg_entry_price"`
		PositionValue string `json:"position_value"`
		UnrealizedPnL string `json:"unrealized_pnl"`
		OpenOrders    int    `json:"open_order_count"`
	} `json:"positions"`
	Assets []struct {
		Symbol  string `json:"symbol"`
		AssetID uint64 `json:"asset_id"`
	} `json:"assets"`
}

var errLighterUnavailable = networkBusy("Lighter's testnet API did not answer. Try again later.")

// readLighter sends one allow-listed GET to Lighter's testnet API, over Tor when Tor is on.
func (a *API) readLighter(ctx context.Context, path string) (*egress.Response, error) {
	tor, err := a.torFor(ctx, a.snapshotAtUse(ctx), egress.ClassPublicHTTPS)
	if err != nil {
		return nil, err
	}
	ep, err := egress.NewLighterEndpoint(egress.LighterEndpointConfig{Journal: a.journal, TorSOCKS: tor})
	if err != nil {
		return nil, err
	}
	defer ep.Close()
	return ep.Get(ctx, path)
}

// lighterGet reads one allow-listed path of Lighter's testnet API into out. It returns
// Lighter's own JSON code; out is filled only for code 200.
func (a *API) lighterGet(ctx context.Context, path string, out any) (int, error) {
	resp, err := a.lighterRead(ctx, path)
	if errors.Is(err, errTorNotReady) {
		return 0, err
	}
	if err != nil {
		logCause("lighter read", err)
		return 0, errLighterUnavailable
	}
	var head struct {
		Code int `json:"code"`
	}
	if json.Unmarshal(resp.Body, &head) != nil {
		return 0, errLighterUnavailable
	}
	if head.Code != 200 || resp.StatusCode != 200 {
		return head.Code, nil
	}
	if err := json.Unmarshal(resp.Body, out); err != nil {
		return 0, errLighterUnavailable
	}
	return head.Code, nil
}

func (a *API) lighterMarketList(ctx context.Context) ([]lighterMarket, error) {
	var body struct {
		Markets []lighterMarket `json:"order_book_details"`
	}
	code, err := a.lighterGet(ctx, "/api/v1/orderBookDetails", &body)
	if err != nil {
		return nil, err
	}
	if code != 200 {
		return nil, errLighterUnavailable
	}
	var out []lighterMarket
	for _, m := range body.Markets {
		if m.MarketType == "perp" && m.Status == "active" {
			out = append(out, m)
		}
	}
	return out, nil
}

// lighterAccountOf reads the Lighter account whose L1 owner is wallet. It refuses an
// answer that names another owner.
func (a *API) lighterAccountOf(ctx context.Context, wallet core.Address) (lighterAccountRow, error) {
	var body struct {
		Accounts []lighterAccountRow `json:"accounts"`
	}
	code, err := a.lighterGet(ctx, "/api/v1/account?by=l1_address&value="+wallet.Checksum(), &body)
	if err != nil {
		return lighterAccountRow{}, err
	}
	if code == lighterNotFound || (code == 200 && len(body.Accounts) == 0) {
		return lighterAccountRow{}, turn.RecoverableError{
			Code: "lighter_no_account", DisableProposals: true, Data: map[string]string{"faucet": lighterFaucetURL},
		}
	}
	if code != 200 || len(body.Accounts) != 1 || !strings.EqualFold(body.Accounts[0].L1Address, wallet.Checksum()) {
		return lighterAccountRow{}, errLighterUnavailable
	}
	return body.Accounts[0], nil
}

// lighterCheckContract requires that Lighter still names the pinned L1CoreMessaging
// contract. A testnet reset redeploys it, and the pinned list then needs a new record.
func (a *API) lighterCheckContract(ctx context.Context, pinned core.Address) error {
	var body struct {
		Contracts []struct {
			Name    string `json:"name"`
			Address string `json:"address"`
		} `json:"contract_addresses"`
	}
	code, err := a.lighterGet(ctx, "/api/v1/layer1BasicInfo", &body)
	if err != nil {
		return err
	}
	if code != 200 {
		return errLighterUnavailable
	}
	for _, c := range body.Contracts {
		if c.Name == "L1CoreMessagingContract" && strings.EqualFold(c.Address, pinned.Checksum()) {
			return nil
		}
	}
	// Lighter may have reset its testnet; the pinned list then needs a new record.
	return turn.RecoverableError{Code: "lighter_contract_changed", DisableProposals: true}
}

func (s *toolScope) lighterMarkets(ctx context.Context, _ json.RawMessage) (json.RawMessage, error) {
	markets, err := s.api.lighterMarketList(ctx)
	if err != nil {
		return nil, err
	}
	type row struct {
		Market        string `json:"market"`
		MarkPrice     string `json:"mark_price_usdc"`
		SizeDecimals  uint8  `json:"size_decimals"`
		PriceDecimals uint8  `json:"price_decimals"`
		MinSize       string `json:"min_size"`
		MinNotional   string `json:"min_notional_usdc"`
	}
	out := struct {
		Network string `json:"network"`
		Markets []row  `json:"markets"`
	}{Network: "Lighter testnet (settles on Sepolia)", Markets: []row{}}
	for _, m := range markets {
		out.Markets = append(out.Markets, row{m.Symbol, m.MarkPrice, m.SizeDecimals, m.PriceDecimals, m.MinBaseAmount, m.MinQuote})
	}
	return json.Marshal(out)
}

func (s *toolScope) lighterAccount(ctx context.Context, _ json.RawMessage) (json.RawMessage, error) {
	if !s.hasWallet {
		return nil, failWalletChanged
	}
	acct, err := s.api.lighterAccountOf(ctx, s.wallet)
	if err != nil {
		return nil, err
	}
	markets, err := s.api.lighterMarketList(ctx)
	if err != nil {
		return nil, err
	}
	sizeDecimals := map[string]uint8{}
	for _, m := range markets {
		sizeDecimals[m.Symbol] = m.SizeDecimals
	}
	type position struct {
		Market     string `json:"market"`
		Side       string `json:"side"`
		Size       string `json:"size"`
		Value      string `json:"value"`
		EntryPrice string `json:"entry_price_usdc,omitempty"`
		PnL        string `json:"unrealized_pnl_usdc,omitempty"`
		OpenOrders int    `json:"open_orders"`
	}
	out := struct {
		Network    string     `json:"network"`
		Collateral string     `json:"collateral"`
		Available  string     `json:"available"`
		Positions  []position `json:"positions"`
		Note       string     `json:"note,omitempty"`
	}{Network: "Lighter testnet", Positions: []position{}}
	batch := s.out.amounts()
	usdc := func(raw string, set func(string)) error {
		u, err := lighterUnits(raw, lighterUSDCDecimals)
		if err != nil {
			return errLighterUnavailable
		}
		batch.balance(u, lighterUSDCDecimals, "USDC", set)
		return nil
	}
	if err := usdc(acct.Collateral, func(v string) { out.Collateral = v }); err != nil {
		return nil, err
	}
	if err := usdc(acct.AvailableBalance, func(v string) { out.Available = v }); err != nil {
		return nil, err
	}
	for _, p := range acct.Positions {
		dec, ok := sizeDecimals[p.Symbol]
		size, err := lighterUnits(p.Position, dec)
		if !ok || err != nil || size.Sign() == 0 {
			continue
		}
		row := position{Market: p.Symbol, Side: "long", OpenOrders: p.OpenOrders}
		if p.Sign < 0 {
			row.Side = "short"
		}
		out.Positions = append(out.Positions, row)
		i := len(out.Positions) - 1
		batch.balance(size, dec, p.Symbol, func(v string) { out.Positions[i].Size = v })
		if err := usdc(p.PositionValue, func(v string) { out.Positions[i].Value = v }); err != nil {
			return nil, err
		}
		out.Positions[i].EntryPrice, out.Positions[i].PnL = s.out.positionDetail(p.AvgEntryPrice, p.UnrealizedPnL)
	}
	note, err := batch.register(ctx)
	if err != nil {
		return nil, err
	}
	out.Note = note
	return json.Marshal(out)
}

// lighterUnits parses a Lighter decimal string into non-negative base units. A sign is
// dropped: Lighter states a position's direction in its own sign field.
func lighterUnits(raw string, decimals uint8) (*big.Int, error) {
	whole, frac, _ := strings.Cut(strings.TrimPrefix(raw, "-"), ".")
	frac = strings.TrimRight(frac, "0")
	if whole == "" || len(frac) > int(decimals) {
		return nil, errors.New("lighter: malformed decimal")
	}
	v, ok := new(big.Int).SetString(whole+frac+strings.Repeat("0", int(decimals)-len(frac)), 10)
	if !ok || v.Sign() < 0 {
		return nil, errors.New("lighter: malformed decimal")
	}
	return v, nil
}

// lighterOrderBounds checks the market's minimum size and minimum notional value.
func lighterOrderBounds(m lighterMarket, size, price *big.Int) error {
	minSize, err1 := lighterUnits(m.MinBaseAmount, m.SizeDecimals)
	minQuote, err2 := lighterUnits(m.MinQuote, lighterUSDCDecimals)
	shift := int64(m.SizeDecimals) + int64(m.PriceDecimals) - lighterUSDCDecimals
	if err1 != nil || err2 != nil || shift < 0 {
		return errLighterUnavailable
	}
	if size.Cmp(minSize) < 0 {
		return turn.RecoverableError{Code: "lighter_size_too_small", Data: map[string]string{"market": m.Symbol, "min_size": m.MinBaseAmount}}
	}
	// size * price is in 10^-(size+price decimals) USDC; scale the minimum the same way.
	scaled := new(big.Int).Mul(minQuote, new(big.Int).Exp(big.NewInt(10), big.NewInt(shift), nil))
	if new(big.Int).Mul(size, price).Cmp(scaled) < 0 {
		return turn.RecoverableError{Code: "lighter_notional_too_small", Data: map[string]string{"market": m.Symbol, "min_notional_usdc": m.MinQuote}}
	}
	return nil
}
