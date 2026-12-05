package app

import (
	"accesslayer/internal/chain/read"
	"accesslayer/internal/core"
	"accesslayer/internal/gmx"
	"accesslayer/internal/store"
	"accesslayer/internal/walletbridge"
	"accesslayer/internal/xchain"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"math"
	"math/big"
	"strings"
	"time"
)

type GMXOrderRequest struct{ Action, Market, Side, Collateral, Leverage, Trigger, OrderKey, WorstPrice string }
type GMXOrders struct {
	Orders               []store.GMXOrder `json:"orders"`
	ArbitrumBalance      string           `json:"arbitrumBalance"`
	Positions            []GMXPosition    `json:"positions"`
	PositionsUnavailable bool             `json:"positionsUnavailable"`
}

func (a *API) RequestGMXCancel(ctx context.Context, _ struct{}) (WalletOperationInfo, error) {
	var empty WalletOperationInfo
	if err := a.checkVenueHold(ctx, venueGMX); err != nil {
		return empty, err
	}
	if a.actionBridge == nil || a.prompter == nil {
		return empty, NewError("bridge_unavailable", "Connect a browser wallet.")
	}
	ws, e := a.store.GetWalletState(ctx)
	if e != nil || ws == nil || ws.Source != store.WalletSourceBridge {
		return empty, NewError("wallet_required", "Connect your browser wallet.")
	}
	rows, e := a.store.GMXHistory(ctx, ws.Address.Checksum())
	if e != nil {
		return empty, e
	}
	var selected *store.GMXOrder
	for i := range rows {
		if rows[i].OrderKey != "" && (rows[i].Status == "created" || rows[i].Status == "frozen") {
			if selected != nil {
				return empty, NewError("choose_order", "More than one GMX order is pending.")
			}
			selected = &rows[i]
		}
	}
	if selected == nil {
		return empty, NewError("no_order", "There is no cancellable GMX order.")
	}
	rawKey, e := hexutil.Decode("0x" + strings.TrimPrefix(selected.OrderKey, "0x"))
	if e != nil || len(rawKey) != 32 {
		return empty, NewError("invalid_order", "The stored GMX order key is invalid.")
	}
	var key [32]byte
	copy(key[:], rawKey)
	call, e := gmx.BuildCancel(key)
	if e != nil {
		return empty, NewError("invalid_order", "The stored GMX order key is invalid.")
	}
	if _, e := a.destinationCall(ctx, uint64(gmx.ChainID), "eth_call", map[string]string{
		"from": ws.Address.LowerHex(), "to": call.To.LowerHex(), "data": hexutil.Encode(call.Data),
	}, "latest"); e != nil {
		return empty, NewError("simulation_unavailable", "GMX cancellation did not simulate successfully. The order may have already settled.")
	}
	maxFeePerGas, e := a.gmxTransactionGasPrice(ctx)
	if e != nil {
		return empty, NewError("gmx_fee_unavailable", "The current Arbitrum Sepolia gas price is unavailable. No cancellation was sent.")
	}
	reviewed := a.clock()
	yes, e := a.prompter.Confirm(ctx, ConfirmRequest{Title: "Review GMX cancellation", Message: "Cancel the pending GMX order.", Detail: fmt.Sprintf("Only the selected order key is sent to the pinned GMX ExchangeRouter on Arbitrum Sepolia. Max fee per gas %s wei.", maxFeePerGas), ConfirmLabel: "Open wallet", CancelLabel: "Cancel"})
	if e != nil || !yes {
		return empty, NewError("approval_declined", "GMX cancellation cancelled.")
	}
	if err := a.recheckWalletAction(ctx, reviewed, tradeReviewTTL, ws.Address, 0, nil, venueGMX); err != nil {
		return empty, err
	}
	browser, e := a.resolveWalletBrowser(ctx)
	if e != nil {
		return empty, e
	}
	op, e := a.actionBridge.StartSignTx(ctx, browser, walletbridge.SignTxRequest{From: ws.Address.Checksum(), To: call.To.Checksum(), ChainID: gmx.ChainID, Data: call.Data, MaxFeePerGas: maxFeePerGas, Summary: walletbridge.CallSummary{Kind: "gmx_cancel", Asset: "GMX", Recipient: ws.Address.Checksum(), Amount: hex.EncodeToString(key[:])}, BeforeOpen: func(ctx context.Context, op walletbridge.Operation) error {
		return a.store.BeginGMX(ctx, ws.Address.Checksum(), store.GMXOrder{Operation: op.OperationID, OrderKey: selected.OrderKey, Market: selected.Market, Kind: "cancel", IsLong: selected.IsLong, Status: "awaiting_wallet", Calldata: hexutil.Encode(call.Data), Value: "0"})
	}})
	if e != nil {
		return empty, NewError("wallet_open_failed", "The browser wallet could not be opened.")
	}
	return WalletOperationInfo{OperationID: op.OperationID, Kind: string(op.Kind), MatchingCode: op.MatchingCode, TargetChainID: uint64(op.TargetChainID), ExpiresAtMs: op.ExpiresAt.UnixMilli()}, nil
}

func (a *API) GetGMXPositions(ctx context.Context, _ struct{}) (GMXOrders, error) {
	var out GMXOrders
	if e := a.requireStore(); e != nil {
		return out, e
	}
	ws, e := a.store.GetWalletState(ctx)
	if e != nil || ws == nil {
		return out, NewError("wallet_not_set", "Connect or watch a wallet.")
	}
	out.Orders, e = a.store.GMXHistory(ctx, ws.Address.Checksum())
	if e != nil {
		return out, e
	}
	b, e := a.destinationBalance(ctx, xchain.ArbitrumSepolia, ws.Address)
	if e == nil {
		out.ArbitrumBalance = b.String()
	}
	out.Positions, e = a.gmxLivePositions(ctx)
	out.PositionsUnavailable = e != nil
	return out, nil
}

func (a *API) RequestGMXOrder(ctx context.Context, r GMXOrderRequest) (WalletOperationInfo, error) {
	// DA-99: a pinned contract that changed on chain holds the venue until the user
	// acknowledges the watcher alert.
	if err := a.checkVenueHold(ctx, venueGMX); err != nil {
		return WalletOperationInfo{}, err
	}
	var empty WalletOperationInfo
	if err := a.requireStore(); err != nil {
		return empty, err
	}
	switch r.Action {
	case "open", "close", "stop_loss", "take_profit":
	default:
		return empty, NewError("invalid_action", "Choose open, close, stop_loss or take_profit.")
	}
	if strings.EqualFold(r.Market, "BTC") && r.Action == "open" {
		return empty, NewError("unsupported_collateral", "This GMX BTC market does not accept the WETH collateral used by this app. ETH-funded openings are available on the ETH market.")
	}
	if a.actionBridge == nil || a.prompter == nil {
		return empty, NewError("bridge_unavailable", "Connect a browser wallet.")
	}
	ws, e := a.store.GetWalletState(ctx)
	if e != nil || ws == nil || ws.Source != store.WalletSourceBridge {
		return empty, NewError("wallet_required", "Connect your browser wallet.")
	}
	if e := a.gmxControllerCheck(ctx); e != nil {
		return empty, NewError("gmx_deployment_inactive", "The approved GMX testnet deployment is no longer active.")
	}
	market := gmx.ETHMarket
	token := gmx.WETH
	decimals := uint64(18)
	if strings.EqualFold(r.Market, "BTC") {
		market = gmx.BTCMarket
		token = mustGMXAddress("0xF79cE1Cf38A09D572b021B4C5548b75A14082F12")
		decimals = 8
	} else if !strings.EqualFold(r.Market, "ETH") {
		return empty, NewError("unsupported_market", "Use ETH or BTC.")
	}
	long := strings.EqualFold(r.Side, "long")
	if !long && !strings.EqualFold(r.Side, "short") {
		return empty, NewError("invalid_side", "Choose long or short.")
	}
	kind := gmx.MarketIncrease
	kindName := "increase"
	collateral, ok := new(big.Int).SetString(r.Collateral, 10)
	if !ok {
		collateral = new(big.Int)
	}
	if r.Action != "open" {
		collateral.SetInt64(0)
		kind = gmx.MarketDecrease
		kindName = "decrease"
		if r.Action == "stop_loss" {
			kind = gmx.StopLossDecrease
			kindName = "stop_loss"
		}
		if r.Action == "take_profit" {
			kind = gmx.LimitDecrease
			kindName = "take_profit"
		}
	}
	lev, ok := new(big.Int).SetString(r.Leverage, 10)
	if !ok || lev.Sign() <= 0 || (r.Action == "open" && lev.Cmp(big.NewInt(5)) > 0) {
		return empty, NewError("invalid_leverage", "Use leverage from 1x to 5x.")
	}
	price, e := a.gmxPrice(ctx, token)
	if e != nil {
		return empty, NewError("gmx_price_unavailable", "The GMX on-chain price is unavailable.")
	}
	// GMX contract prices are USD × 10^(30 − token decimals); the on-chain
	// feed answer has 8 decimals. See internal/gmx/price.go.
	contractPrice := gmx.ContractPrice(price, 8, uint8(decimals))
	if contractPrice == nil || contractPrice.Sign() <= 0 {
		return empty, NewError("gmx_price_unavailable", "The GMX on-chain price is unavailable.")
	}

	size := new(big.Int).Mul(collateral, price)
	size.Mul(size, lev).Mul(size, big.NewInt(10_000))
	if kind != gmx.MarketIncrease {
		size.SetString(r.Leverage, 10)
	}
	trigger := new(big.Int)
	if r.Trigger != "" {
		triggerUSD, err := decimalToBase(r.Trigger, 8)
		if err != nil {
			return empty, NewError("invalid_trigger", "Enter a positive trigger price with at most 8 decimals.")
		}
		trigger = gmx.ContractPrice(triggerUSD, 8, uint8(decimals))
		if trigger == nil {
			return empty, NewError("invalid_trigger", "The trigger price is outside the GMX range.")
		}
	}
	if kind != gmx.MarketIncrease {
		position, err := a.gmxQuotePosition(ctx, ws.Address, market, long)
		if errors.Is(err, errGMXPositionNotFound) {
			return empty, NewError("gmx_position_not_found", "No matching open GMX position with WETH collateral was found for this wallet, market and side. Refresh GMX positions.")
		}
		if err != nil {
			return empty, NewError("gmx_position_unavailable", "The live GMX position could not be verified through the Arbitrum Sepolia RPC. No wallet review was opened. Retry after GMX positions loads successfully.")
		}
		if size.Sign() <= 0 || size.Cmp(new(big.Int).SetBytes(position[96:128])) > 0 {
			return empty, NewError("invalid_position", "The requested size exceeds the live position or is not positive. The position may have changed. Refresh GMX positions before retrying.")
		}
	}
	priceBasis := contractPrice
	if kind == gmx.StopLossDecrease || kind == gmx.LimitDecrease {
		if trigger.Sign() <= 0 {
			return empty, NewError("invalid_trigger", "Enter a positive trigger price.")
		}
		priceBasis = trigger
	}
	acceptable := gmxAcceptablePrice(priceBasis, long == (kind == gmx.MarketIncrease))
	if r.WorstPrice != "" {
		if kind != gmx.MarketIncrease && kind != gmx.MarketDecrease {
			return empty, NewError("invalid_price", "An explicit worst price is supported for market opens and closes.")
		}
		usd, err := decimalToBase(r.WorstPrice, 8)
		if err != nil || usd.Sign() <= 0 {
			return empty, NewError("invalid_price", "Enter a positive worst execution price in USD.")
		}
		acceptable = gmx.ContractPrice(usd, 8, uint8(decimals))
		if acceptable == nil {
			return empty, NewError("invalid_price", "The worst price is outside the supported range.")
		}
	}
	var executionDetail string
	if kind == gmx.MarketIncrease || kind == gmx.MarketDecrease {
		execution, err := a.gmxExecutionQuote(ctx, ws.Address, market, contractPrice, size, long, kind == gmx.MarketDecrease)
		if err != nil {
			return empty, NewError("gmx_execution_quote_unavailable", "GMX could not estimate the execution price. Try again when the Arbitrum Sepolia quote is available.")
		}
		estimateUSD := gmxUSDText(execution, int(30-decimals))
		limitUSD := gmxUSDText(acceptable, int(30-decimals))
		if gmxOutsideExecutionLimit(execution, acceptable, long == (kind == gmx.MarketIncrease)) {
			return empty, NewError("gmx_price_impact", fmt.Sprintf("GMX estimates execution at %s USD, outside your acceptable price of %s USD. No wallet review was opened. You can specify a reviewed limit by adding with worst price PRICE to the command.", estimateUSD, limitUSD))
		}
		if contractPrice.Sign() <= 0 {
			return empty, NewError("gmx_price_unavailable", "The GMX on-chain price is unavailable.")
		}
		impact := new(big.Rat).SetFrac(new(big.Int).Sub(execution, contractPrice), contractPrice)
		impact.Mul(impact, big.NewRat(100, 1))
		executionDetail = fmt.Sprintf("Estimated execution price %s USD. Acceptable price %s USD. Execution price differs from the reference by %s%%. ", estimateUSD, limitUSD, impact.FloatString(2))
		if kind == gmx.MarketDecrease {
			position, err := a.gmxQuotePosition(ctx, ws.Address, market, long)
			if err != nil {
				return empty, NewError("gmx_position_unavailable", "The position could not be refreshed for the close review.")
			}
			positionUSD := new(big.Int).SetBytes(position[96:128])
			if positionUSD.Sign() <= 0 {
				return empty, NewError("gmx_position_unavailable", "The position could not be refreshed for the close review.")
			}
			positionTokens := new(big.Int).SetBytes(position[128:160])
			closedTokens := new(big.Int).Mul(positionTokens, size)
			closedTokens.Div(closedTokens, positionUSD)
			executionValue := new(big.Int).Mul(closedTokens, execution)
			pnl := new(big.Int).Sub(executionValue, size)
			if !long {
				pnl.Neg(pnl)
			}
			executionDetail += fmt.Sprintf("Estimated realized trading P&L for this close %s USD before borrowing, funding and position fees. Wallet proceeds also depend on collateral released and those fees. ", gmxUSDText(pnl, 30))
		}
		if r.WorstPrice != "" {
			executionDetail += "You supplied this worst price explicitly. An adverse execution price can realize a substantial loss. "
		}
	}
	fee, maxFeePerGas, e := a.gmxExecutionFee(ctx, kind)
	if e != nil {
		return empty, NewError("gmx_fee_unavailable", "The GMX execution fee is unavailable.")
	}
	balance, e := a.destinationBalance(ctx, xchain.ArbitrumSepolia, ws.Address)
	need := new(big.Int).Add(collateral, fee)
	if e != nil {
		return empty, NewError("destination_rpc_unavailable", "The Arbitrum read profile is unavailable.")
	}
	if balance.Cmp(need) <= 0 {
		return empty, NewError("bridge_first", "Bridge first: `bridge 0.01 ETH to Arbitrum Sepolia`.")
	}
	call, e := gmx.BuildOrder(gmx.Order{Owner: ws.Address, Market: market, Kind: kind, IsLong: long, CollateralWei: collateral, SizeDeltaUSD: size, TriggerPrice: trigger, AcceptablePrice: acceptable, ExecutionFee: fee})
	if e != nil {
		return empty, NewError("invalid_order", "The GMX order is outside the test limits.")
	}
	// Arbitrum Sepolia has no local Anvil copy, so GMX simulates on its RPC only when Settings allow it (A-10).
	if a.executionStore == nil {
		return empty, NewError("storage_unavailable", "local execution storage is unavailable")
	}
	cfg, e := a.executionStore.GetExecutionConfig(ctx)
	if e != nil {
		return empty, e
	}
	if !cfg.AllowRPCSimulationFallback {
		return empty, NewError("simulation_unavailable", "GMX orders can only be simulated by the Arbitrum Sepolia RPC, and RPC simulation is off in Settings. Nothing was sent.")
	}
	if e = a.simulateGMXOrder(ctx, ws.Address, call, maxFeePerGas); e != nil {
		if errors.Is(e, errGMXExecutionFeeChanged) {
			return empty, NewError("gmx_fee_changed", "GMX's execution fee changed; try again.")
		}
		return empty, NewError("simulation_unavailable", "GMX order creation did not simulate successfully.")
	}
	message := fmt.Sprintf("Open a %sx %s %s position on GMX.", r.Leverage, strings.ToUpper(r.Market), strings.ToLower(r.Side))
	if kind != gmx.MarketIncrease {
		action := map[gmx.Kind]string{gmx.MarketDecrease: "Close", gmx.StopLossDecrease: "Set a stop-loss on", gmx.LimitDecrease: "Set a take-profit on"}[kind]
		message = fmt.Sprintf("%s %s USD of your %s %s position on GMX.", action, gmxUSDText(size, 30), strings.ToUpper(r.Market), strings.ToLower(r.Side))
	}
	reviewed := a.clock()
	yes, e := a.prompter.Confirm(ctx, ConfirmRequest{Title: "Review GMX order", Message: message, Detail: executionDetail + fmt.Sprintf("RPC-trusted simulation on Arbitrum Sepolia. GMX fills this order later at the keeper's price, within your acceptable price. It may be cancelled if the price moves past that. Positions can be liquidated and are watched only while the app is open. Execution fee %s ETH, max fee per gas %s wei.", formatBaseString(fee.String(), 18), maxFeePerGas), ConfirmLabel: "Open wallet", CancelLabel: "Cancel"})
	if e != nil || !yes {
		return empty, NewError("approval_declined", "GMX order cancelled.")
	}
	if err := a.recheckWalletAction(ctx, reviewed, tradeReviewTTL, ws.Address, 0, nil, venueGMX); err != nil {
		return empty, err
	}
	browser, e := a.resolveWalletBrowser(ctx)
	if e != nil {
		return empty, e
	}
	units, _ := core.UnitsFromBigInt(call.Value)
	operation := ""
	op, e := a.actionBridge.StartSignTx(ctx, browser, walletbridge.SignTxRequest{From: ws.Address.Checksum(), To: call.To.Checksum(), ChainID: gmx.ChainID, ValueWei: units, Data: call.Data, MaxFeePerGas: maxFeePerGas, Summary: walletbridge.CallSummary{Kind: "gmx_order", Asset: "ETH", Recipient: ws.Address.Checksum(), Amount: collateral.String(), Decimals: 18, Market: market.Checksum(), Side: strings.ToLower(r.Side), OrderType: uint8(kind), SizeUSD: size.String(), Trigger: trigger.String(), Acceptable: acceptable.String(), ExecutionFee: fee.String()}, BeforeOpen: func(ctx context.Context, op walletbridge.Operation) error {
		operation = op.OperationID
		return a.store.BeginGMX(ctx, ws.Address.Checksum(), store.GMXOrder{Operation: operation, Market: market.Checksum(), Kind: kindName, IsLong: long, CollateralWei: collateral.String(), SizeUSD: size.String(), AcceptablePrice: acceptable.String(), ExecutionFeeWei: fee.String(), Status: "awaiting_wallet", Calldata: hexutil.Encode(call.Data), Value: call.Value.String()})
	}})
	if e != nil {
		return empty, NewError("wallet_open_failed", "The browser wallet could not be opened.")
	}
	return WalletOperationInfo{OperationID: op.OperationID, Kind: string(op.Kind), MatchingCode: op.MatchingCode, TargetChainID: uint64(op.TargetChainID), ExpiresAtMs: op.ExpiresAt.UnixMilli()}, nil
}

// gmxAcceptablePrice moves the reviewed contract price by 1% against
// the user: up when buying, down when selling. It uses the same contract-price
// units as the review price (USD × 10^(30 − token decimals)).
func gmxAcceptablePrice(reviewPrice *big.Int, buying bool) *big.Int {
	out := new(big.Int).Set(reviewPrice)
	if buying {
		return out.Mul(out, big.NewInt(101)).Div(out, big.NewInt(100))
	}
	return out.Mul(out, big.NewInt(99)).Div(out, big.NewInt(100))
}

const (
	gmxPriceDecimals  = 8
	gmxPriceHeartbeat = 24 * time.Hour
	gmxMaxFutureSkew  = 60 * time.Second
)

func (a *API) gmxPinnedBlock(ctx context.Context) (string, time.Time, error) {
	raw, err := a.destinationCall(ctx, xchain.ArbitrumSepolia, "eth_getBlockByNumber", "latest", false)
	if err != nil {
		return "", time.Time{}, err
	}
	var head struct {
		Number    string `json:"number"`
		Timestamp string `json:"timestamp"`
	}
	if err := json.Unmarshal(raw, &head); err != nil || head.Number == "" || head.Timestamp == "" {
		return "", time.Time{}, fmt.Errorf("gmx block header")
	}
	num, err := hexutil.DecodeUint64(head.Number)
	if err != nil || num == 0 {
		return "", time.Time{}, fmt.Errorf("gmx block number")
	}
	ts, err := hexutil.DecodeUint64(head.Timestamp)
	if err != nil || ts == 0 || ts > math.MaxInt64 {
		return "", time.Time{}, fmt.Errorf("gmx block timestamp")
	}
	blockTime := time.Unix(int64(ts), 0).UTC()
	now := a.clock().UTC()
	if now.Sub(blockTime) > read.MaxHeadLag || blockTime.After(now.Add(gmxMaxFutureSkew)) {
		return "", time.Time{}, fmt.Errorf("gmx stale block header")
	}
	return hexutil.EncodeUint64(num), blockTime, nil
}

func (a *API) gmxPrice(ctx context.Context, token core.Address) (*big.Int, error) {
	blockTag, blockTime, err := a.gmxPinnedBlock(ctx)
	if err != nil {
		return nil, err
	}
	label := gmxStringKey("PRICE_FEED")
	// keccak256(abi.encode(bytes32 label, address token)): two static words.
	key := crypto.Keccak256(label, gmxAddrWord(token))
	data := append([]byte{0x21, 0xf8, 0xa7, 0x21}, key...)
	raw, e := a.destinationCall(ctx, xchain.ArbitrumSepolia, "eth_call", map[string]string{"to": gmx.DataStore.LowerHex(), "data": hexutil.Encode(data)}, blockTag)
	if e != nil {
		return nil, e
	}
	var q string
	if json.Unmarshal(raw, &q) != nil {
		return nil, fmt.Errorf("feed")
	}
	b, err := hexutil.Decode(q)
	if err != nil || len(b) != 32 {
		return nil, fmt.Errorf("feed")
	}
	for _, z := range b[:12] {
		if z != 0 {
			return nil, fmt.Errorf("feed")
		}
	}
	var feed core.Address
	copy(feed[:], b[12:])
	if feed.IsZero() {
		return nil, fmt.Errorf("feed")
	}
	raw, e = a.destinationCall(ctx, xchain.ArbitrumSepolia, "eth_getCode", feed.LowerHex(), blockTag)
	if e != nil {
		return nil, e
	}
	if json.Unmarshal(raw, &q) != nil {
		return nil, fmt.Errorf("feed code")
	}
	code, err := hexutil.Decode(q)
	if err != nil || len(code) == 0 {
		return nil, fmt.Errorf("feed code")
	}
	decimalsCall := []byte{0x31, 0x3c, 0xe5, 0x67} // decimals()
	raw, e = a.destinationCall(ctx, xchain.ArbitrumSepolia, "eth_call", map[string]string{"to": feed.LowerHex(), "data": hexutil.Encode(decimalsCall)}, blockTag)
	if e != nil {
		return nil, e
	}
	if json.Unmarshal(raw, &q) != nil {
		return nil, fmt.Errorf("feed decimals")
	}
	b, err = hexutil.Decode(q)
	if err != nil || len(b) != 32 || new(big.Int).SetBytes(b).Cmp(big.NewInt(gmxPriceDecimals)) != 0 {
		return nil, fmt.Errorf("feed decimals")
	}
	latest := []byte{0xfe, 0xaf, 0x96, 0x8c} // latestRoundData()
	raw, e = a.destinationCall(ctx, xchain.ArbitrumSepolia, "eth_call", map[string]string{"to": feed.LowerHex(), "data": hexutil.Encode(latest)}, blockTag)
	if e != nil {
		return nil, e
	}
	if json.Unmarshal(raw, &q) != nil {
		return nil, fmt.Errorf("price")
	}
	b, err = hexutil.Decode(q)
	if err != nil {
		return nil, fmt.Errorf("price")
	}
	return parseGMXRoundData(b, blockTime)
}

// parseGMXRoundData validates an AggregatorV3Interface latestRoundData() response against
// blockTime: exact 5-word ABI length, roundId > 0, signed int256 answer > 0, non-zero
// updatedAt within heartbeat and future skew, and answeredInRound >= roundId.
func parseGMXRoundData(b []byte, blockTime time.Time) (*big.Int, error) {
	if len(b) != 5*32 {
		return nil, fmt.Errorf("price round length %d", len(b))
	}
	roundID := new(big.Int).SetBytes(b[0:32])
	answer := gmxSignedInt256(b[32:64])
	updatedAt := new(big.Int).SetBytes(b[96:128])
	answeredIn := new(big.Int).SetBytes(b[128:160])
	if roundID.Sign() <= 0 || answer.Sign() <= 0 || updatedAt.Sign() <= 0 || !updatedAt.IsInt64() || answeredIn.Cmp(roundID) < 0 {
		return nil, fmt.Errorf("invalid price round")
	}
	updatedTime := time.Unix(updatedAt.Int64(), 0).UTC()
	if updatedTime.After(blockTime.Add(gmxMaxFutureSkew)) {
		return nil, fmt.Errorf("future price round")
	}
	if blockTime.Sub(updatedTime) > gmxPriceHeartbeat {
		return nil, fmt.Errorf("stale price round")
	}
	return answer, nil
}

func gmxSignedInt256(word []byte) *big.Int {
	v := new(big.Int).SetBytes(word)
	if len(word) == 32 && word[0]&0x80 != 0 {
		v.Sub(v, new(big.Int).Lsh(big.NewInt(1), 256))
	}
	return v
}

func (a *API) gmxExecutionFee(ctx context.Context, kind gmx.Kind) (*big.Int, *big.Int, error) {
	names := []string{"ESTIMATED_GAS_FEE_BASE_AMOUNT_V2_1", "ESTIMATED_GAS_FEE_PER_ORACLE_PRICE", "ESTIMATED_GAS_FEE_MULTIPLIER_FACTOR", "INCREASE_ORDER_GAS_LIMIT"}
	if kind != gmx.MarketIncrease {
		names[3] = "DECREASE_ORDER_GAS_LIMIT"
	}
	v := make([]*big.Int, len(names))
	for i, n := range names {
		key := gmxStringKey(n)
		data := append([]byte{0xbd, 0x02, 0xd0, 0xf5}, key...)
		raw, e := a.destinationCall(ctx, xchain.ArbitrumSepolia, "eth_call", map[string]string{"to": gmx.DataStore.LowerHex(), "data": hexutil.Encode(data)}, "latest")
		if e != nil {
			return nil, nil, e
		}
		var q string
		if json.Unmarshal(raw, &q) != nil {
			return nil, nil, fmt.Errorf("fee")
		}
		b, err := hexutil.Decode(q)
		if err != nil || len(b) != 32 {
			return nil, nil, fmt.Errorf("invalid fee parameter %s", n)
		}
		v[i] = new(big.Int).SetBytes(b)
	}
	buffered, e := a.gmxTransactionGasPrice(ctx)
	if e != nil {
		return nil, nil, e
	}
	limit := new(big.Int).Add(v[0], new(big.Int).Mul(v[1], big.NewInt(3)))
	limit.Add(limit, new(big.Int).Div(new(big.Int).Mul(v[3], v[2]), new(big.Int).Exp(big.NewInt(10), big.NewInt(30), nil)))
	// Arbitrum's base fee moves every block, so quote and send from the same
	// buffered gas price: the execution fee and the transaction's max fee per
	// gas stay consistent and survive a small rise between quoting and sending.
	return new(big.Int).Mul(gmxBufferedGasLimit(limit), buffered), buffered, nil
}

// gmxTransactionGasPrice applies the same live fee margin to orders and cancellations.
func (a *API) gmxTransactionGasPrice(ctx context.Context) (*big.Int, error) {
	raw, err := a.destinationCall(ctx, xchain.ArbitrumSepolia, "eth_gasPrice")
	if err != nil {
		return nil, err
	}
	var encoded string
	if json.Unmarshal(raw, &encoded) != nil {
		return nil, fmt.Errorf("invalid gas price response")
	}
	gas, err := hexutil.DecodeBig(encoded)
	if err != nil {
		return nil, fmt.Errorf("invalid gas price response")
	}
	buffered := gmxBufferedGasPrice(gas)
	if buffered == nil {
		return nil, fmt.Errorf("invalid gas price")
	}
	return buffered, nil
}

// gmxGasLimitBufferPercent covers GMX's keeper gas parameters, which move
// between blocks on Arbitrum Sepolia. GMX charges limit * tx.gasprice and the
// tx gas price can equal our max fee, so the price margin alone is not enough.
// GMX refunds the unused execution fee to the receiver, which is the signer.
const gmxGasLimitBufferPercent = 130

func gmxBufferedGasLimit(limit *big.Int) *big.Int {
	out := new(big.Int).Mul(limit, big.NewInt(gmxGasLimitBufferPercent))
	out.Add(out, big.NewInt(99))
	return out.Div(out, big.NewInt(100))
}

// gmxGasBufferPercent is the safety margin on the read gas price (DA-92 keeps
// the no-amount-cap rule; this is a margin, not a user limit).
const gmxGasBufferPercent = 120

// gmxBufferedGasPrice adds the margin and rounds up.
func gmxBufferedGasPrice(gas *big.Int) *big.Int {
	if gas == nil || gas.Sign() <= 0 {
		return nil
	}
	out := new(big.Int).Mul(gas, big.NewInt(gmxGasBufferPercent))
	out.Add(out, big.NewInt(99))
	return out.Div(out, big.NewInt(100))
}

// gmxStringKey is GMX's keccak256(abi.encode(string)): an offset of 32, the length, and the
// bytes padded with zeros to a whole word.
func gmxStringKey(s string) []byte {
	padded := make([]byte, (len(s)+31)/32*32)
	copy(padded, s)
	return crypto.Keccak256(gmxUintWord(32), gmxUintWord(uint64(len(s))), padded)
}

func (a *API) gmxControllerCheck(ctx context.Context) error {
	role := gmxStringKey("CONTROLLER")
	for _, target := range []core.Address{gmx.ExchangeRouter, gmx.OrderHandler} {
		// hasRole(address, bytes32): two static words.
		data := append(append([]byte{0xac, 0x4a, 0xb3, 0xfb}, gmxAddrWord(target)...), role...)
		raw, e := a.destinationCall(ctx, xchain.ArbitrumSepolia, "eth_call", map[string]string{"to": gmx.RoleStore.LowerHex(), "data": hexutil.Encode(data)}, "latest")
		if e != nil {
			return e
		}
		var q string
		if json.Unmarshal(raw, &q) != nil {
			return fmt.Errorf("role")
		}
		b, _ := hexutil.Decode(q)
		if len(b) != 32 || new(big.Int).SetBytes(b).Cmp(big.NewInt(1)) != 0 {
			return fmt.Errorf("role")
		}
	}
	return nil
}
func mustGMXAddress(s string) core.Address {
	a, e := core.ParseAddress(s)
	if e != nil {
		panic(e)
	}
	return a
}

// errGMXExecutionFeeChanged is GMX's InsufficientExecutionFee(…) revert.
var errGMXExecutionFeeChanged = errors.New("gmx execution fee changed")

func (a *API) simulateGMXOrder(ctx context.Context, owner core.Address, call gmx.Call, maxFeePerGas *big.Int) error {
	bal := append([]byte{0x70, 0xa0, 0x82, 0x31}, append(make([]byte, 12), gmx.OrderVault[:]...)...)
	calls := []any{map[string]string{"from": owner.LowerHex(), "to": gmx.WETH.LowerHex(), "data": hexutil.Encode(bal)}, map[string]string{"from": owner.LowerHex(), "to": call.To.LowerHex(), "value": hexutil.EncodeBig(call.Value), "data": hexutil.Encode(call.Data), "gas": "0x989680", "gasPrice": hexutil.EncodeBig(maxFeePerGas)}, map[string]string{"from": owner.LowerHex(), "to": gmx.WETH.LowerHex(), "data": hexutil.Encode(bal)}}
	payload := map[string]any{"blockStateCalls": []any{map[string]any{"calls": calls}}, "validation": false, "traceTransfers": true}
	raw, e := a.destinationSimCall(ctx, xchain.ArbitrumSepolia, "eth_simulateV1", payload, "latest")
	if e != nil {
		return e
	}
	var blocks []struct {
		Calls []struct {
			Status     hexutil.Uint64 `json:"status"`
			ReturnData hexutil.Bytes  `json:"returnData"`
			Error      *struct {
				Message string `json:"message"`
				Data    string `json:"data"`
			} `json:"error"`
			Logs []struct {
				Address common.Address `json:"address"`
				Topics  []common.Hash  `json:"topics"`
				Data    hexutil.Bytes  `json:"data"`
			}
		} `json:"calls"`
	}
	if json.Unmarshal(raw, &blocks) != nil || len(blocks) != 1 || len(blocks[0].Calls) != 3 {
		return fmt.Errorf("simulation response")
	}
	c := blocks[0].Calls
	if c[0].Status != 1 || c[1].Status != 1 || c[2].Status != 1 || len(c[0].ReturnData) != 32 || len(c[2].ReturnData) != 32 {
		// GMX's InsufficientExecutionFee(minExecutionFee, executionFee) has
		// selector 0x5dac504d. Report it as its own failure so chat can say the
		// fee changed instead of a generic simulation error.
		var errData []byte
		if c[1].Error != nil {
			errData, _ = hexutil.Decode(c[1].Error.Data)
			if len(errData) == 0 {
				errData = []byte(c[1].Error.Data)
			}
		}
		for _, data := range [][]byte{c[1].ReturnData, errData} {
			if len(data) >= 4 && [4]byte{data[0], data[1], data[2], data[3]} == [4]byte{0x5d, 0xac, 0x50, 0x4d} {
				return errGMXExecutionFeeChanged
			}
		}
		return fmt.Errorf("simulation reverted: %d/%d/%d %v", c[0].Status, c[1].Status, c[2].Status, c[1].Error)
	}
	before, after := new(big.Int).SetBytes(c[0].ReturnData), new(big.Int).SetBytes(c[2].ReturnData)
	if new(big.Int).Sub(after, before).Cmp(call.Value) != 0 {
		return fmt.Errorf("vault delta")
	}
	topic := crypto.Keccak256Hash([]byte("OrderCreated"))
	seen := false
	signer := common.BytesToHash(owner[:])
	nativeTransfer := common.HexToAddress("0xeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee")
	transferTopic := crypto.Keccak256Hash([]byte("Transfer(address,address,uint256)"))
	netDebit := new(big.Int)
	for _, l := range c[1].Logs {
		if l.Address == nativeTransfer && len(l.Topics) == 3 && l.Topics[0] == transferTopic && len(l.Data) == 32 {
			amount := new(big.Int).SetBytes(l.Data)
			if l.Topics[1] == signer {
				netDebit.Add(netDebit, amount)
			}
			if l.Topics[2] == signer {
				netDebit.Sub(netDebit, amount)
			}
		}
		if l.Address == common.BytesToAddress(gmx.EventEmitter[:]) && len(l.Topics) == 4 &&
			l.Topics[0] == common.Hash(gmxEventLog2) && l.Topics[1] == topic &&
			l.Topics[3] == signer {
			seen = true
		}
	}
	if !seen {
		return fmt.Errorf("order event")
	}
	if netDebit.Cmp(call.Value) != 0 {
		return fmt.Errorf("signer ETH transfer")
	}
	return nil
}

var gmxExecutionPriceSelector = crypto.Keccak256([]byte("getExecutionPrice(address,address,((uint256,uint256),(uint256,uint256),(uint256,uint256)),uint256,uint256,int256,int256,bool)"))[:4]

func gmxOutsideExecutionLimit(estimate, limit *big.Int, long bool) bool {
	if long {
		return estimate.Cmp(limit) > 0
	}
	return estimate.Cmp(limit) < 0
}

// Read GMX's estimated execution price for an increase, including position price impact.
// The supported ETH market uses WETH for its index and long token and USDC for its short token.
func (a *API) gmxExecutionQuote(ctx context.Context, owner, market core.Address, indexPrice, size *big.Int, long, decrease bool) (*big.Int, error) {
	if market != gmx.ETHMarket || size.Sign() <= 0 || size.BitLen() > 255 {
		return nil, fmt.Errorf("unsupported market or size")
	}
	usdcQuote, err := a.gmxPrice(ctx, gmxUSDC)
	if err != nil {
		return nil, err
	}
	usdc := gmx.ContractPrice(usdcQuote, 8, 6)
	if usdc == nil {
		return nil, fmt.Errorf("invalid USDC quote")
	}
	data := append([]byte{}, gmxExecutionPriceSelector...)
	data = append(data, gmxAddrWord(gmx.DataStore)...)
	data = append(data, gmxAddrWord(market)...)
	for _, price := range []*big.Int{indexPrice, indexPrice, indexPrice, indexPrice, usdc, usdc} {
		data = append(data, price.FillBytes(make([]byte, 32))...)
	}
	positionUSD, positionTokens, pendingImpact := gmxUintWord(0), gmxUintWord(0), gmxUintWord(0)
	delta := new(big.Int).Set(size)
	if decrease {
		position, err := a.gmxQuotePosition(ctx, owner, market, long)
		if err != nil {
			return nil, err
		}
		positionUSD, positionTokens, pendingImpact = position[96:128], position[128:160], position[192:224]
		if size.Cmp(new(big.Int).SetBytes(positionUSD)) > 0 {
			return nil, fmt.Errorf("requested close exceeds current position")
		}
		delta.Sub(new(big.Int).Lsh(big.NewInt(1), 256), size)
	}
	data = append(data, positionUSD...)
	data = append(data, positionTokens...)
	data = append(data, delta.FillBytes(make([]byte, 32))...)
	data = append(data, pendingImpact...)
	var side uint64
	if long {
		side = 1
	}
	data = append(data, gmxUintWord(side)...)
	raw, err := a.destinationCall(ctx, xchain.ArbitrumSepolia, "eth_call", map[string]string{"to": gmx.Reader.LowerHex(), "data": hexutil.Encode(data)}, "latest")
	if err != nil {
		return nil, err
	}
	var result string
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, err
	}
	words, err := hexutil.Decode(result)
	if err != nil || len(words) != 6*32 {
		return nil, fmt.Errorf("invalid GMX execution quote")
	}
	execution := new(big.Int).SetBytes(words[32:64])
	if execution.Sign() <= 0 || execution.BitLen() > 128 {
		return nil, fmt.Errorf("invalid GMX execution price")
	}
	return execution, nil
}

var errGMXPositionNotFound = errors.New("matching live position unavailable")

// gmxQuotePosition matches the signer, market, collateral and side before quoting a close.
func (a *API) gmxQuotePosition(ctx context.Context, owner, market core.Address, long bool) ([]byte, error) {
	args := append([]byte{}, gmxReaderSelector...)
	for _, word := range [][]byte{gmxAddrWord(gmx.DataStore), gmxAddrWord(owner), gmxUintWord(0), gmxUintWord(100)} {
		args = append(args, word...)
	}
	raw, err := a.destinationCall(ctx, 421614, "eth_call", map[string]string{"to": gmx.Reader.LowerHex(), "data": hexutil.Encode(args)}, "latest")
	if err != nil {
		return nil, err
	}
	var encoded string
	if json.Unmarshal(raw, &encoded) != nil {
		return nil, fmt.Errorf("invalid position response")
	}
	b, err := hexutil.Decode(encoded)
	if err != nil || len(b) < 64 || new(big.Int).SetBytes(b[:32]).Cmp(big.NewInt(32)) != 0 {
		return nil, fmt.Errorf("invalid position response")
	}
	stride, err := gmxPositionStride(b)
	if err != nil {
		return nil, err
	}
	side := gmxUintWord(0)
	if long {
		side = gmxUintWord(1)
	}
	for offset := 64; offset < len(b); offset += stride {
		p := b[offset : offset+stride]
		if bytes.Equal(p[:32], gmxAddrWord(owner)) && bytes.Equal(p[32:64], gmxAddrWord(market)) && bytes.Equal(p[64:96], gmxAddrWord(gmx.WETH)) && bytes.Equal(p[stride-32:stride], side) && new(big.Int).SetBytes(p[96:128]).Sign() > 0 && new(big.Int).SetBytes(p[128:160]).Sign() > 0 {
			return p, nil
		}
	}
	return nil, errGMXPositionNotFound
}

// GMX's deployed Reader includes five extra accounting words in newer positions.
// The address and initial size fields keep their offsets; isLong is the final word.
func gmxPositionStride(b []byte) (int, error) {
	if len(b) < 64 || new(big.Int).SetBytes(b[:32]).Cmp(big.NewInt(32)) != 0 {
		return 0, fmt.Errorf("invalid position response")
	}
	count := new(big.Int).SetBytes(b[32:64])
	if !count.IsUint64() || count.Uint64() > 100 {
		return 0, fmt.Errorf("invalid position count")
	}
	n := int(count.Uint64())
	if n == 0 {
		if len(b) != 64 {
			return 0, fmt.Errorf("invalid empty position array")
		}
		return 19 * 32, nil
	}
	if (len(b)-64)%n != 0 {
		return 0, fmt.Errorf("invalid position array")
	}
	stride := (len(b) - 64) / n
	if stride != 14*32 && stride != 19*32 {
		return 0, fmt.Errorf("unsupported GMX position layout")
	}
	for offset := 64; offset < len(b); offset += stride {
		if new(big.Int).SetBytes(b[offset+stride-32:offset+stride]).Cmp(big.NewInt(1)) > 0 {
			return 0, fmt.Errorf("invalid position side")
		}
	}
	return stride, nil
}
