package app

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/flash"
	"accesslayer/internal/store"
	"accesslayer/internal/trade/venue"
	"accesslayer/internal/walletbridge"
	"github.com/ethereum/go-ethereum/common/hexutil"
)

type FlashArbRequest struct{ Token, Amount, Source string }
type FlashOpportunity struct {
	ChainID                                                 core.ChainID `json:"chainId"`
	Profitable                                              bool         `json:"profitable"`
	Source                                                  string       `json:"source"`
	LoanFee, Token, Amount, QuoteMid, QuoteFinal, NetProfit string
	LoanFeeTier, BuyFee, SellFee                            uint32
	Block                                                   uint64 `json:"block"`
	Message                                                 string `json:"message"`
}
type flashCandidate struct {
	source          string
	loanFeeTier     uint32
	loanFee         *big.Int
	buy, sell       registry.V3Pool
	mid, final, net *big.Int
}

func readTokenBalance(ctx context.Context, p *read.ReadPass, token, owner core.Address) (*big.Int, error) {
	data := append([]byte{0x70, 0xa0, 0x82, 0x31}, append(make([]byte, 12), owner[:]...)...)
	out, err := p.CallContract(ctx, token, data)
	if err != nil {
		return nil, err
	}
	if len(out) != 32 {
		return nil, errors.New("token balance malformed")
	}
	return new(big.Int).SetBytes(out), nil
}

func findFlash(ctx context.Context, p *read.ReadPass, v registry.V3TradeVenue, d flash.Deployment, token core.Address, amount *big.Int, source string) (flashCandidate, error) {
	other := d.WETH9
	if token == d.WETH9 {
		other = d.USDC
	}
	var best flashCandidate
	// Only Uniswap V3 pools lend; source is "auto" or "uniswap".
	allow := func(s string) bool { return source == "" || source == "auto" || source == s }
	for _, buy := range v.Pools {
		q1, e := venue.ReadQuote(ctx, p, v, buy, token, other, amount)
		if e != nil {
			continue
		}
		for _, sell := range v.Pools {
			if sell.Fee == buy.Fee {
				continue
			}
			q2, e := venue.ReadQuote(ctx, p, v, sell, other, token, q1.AmountOut)
			if e != nil {
				continue
			}
			consider := func(s string, tier uint32, fee *big.Int) {
				net := new(big.Int).Sub(new(big.Int).Sub(q2.AmountOut, amount), fee)
				if best.net == nil || net.Cmp(best.net) > 0 {
					best = flashCandidate{s, tier, new(big.Int).Set(fee), buy, sell, new(big.Int).Set(q1.AmountOut), new(big.Int).Set(q2.AmountOut), net}
				}
			}
			if allow("uniswap") {
				for _, loan := range v.Pools {
					if loan.Fee == buy.Fee || loan.Fee == sell.Fee {
						continue
					}
					bal, e := readTokenBalance(ctx, p, token, loan.Address)
					if e != nil || bal.Cmp(amount) < 0 {
						continue
					}
					fee := new(big.Int).Add(new(big.Int).Mul(amount, new(big.Int).SetUint64(uint64(loan.Fee))), big.NewInt(999999))
					fee.Div(fee, big.NewInt(1000000))
					consider("uniswap", loan.Fee, fee)
				}
			}
		}
	}
	if best.net == nil {
		return best, errors.New("no eligible liquidity source")
	}
	return best, nil
}

func (a *API) FindFlashArb(ctx context.Context, req FlashArbRequest) (FlashOpportunity, error) {
	return a.findFlashAPI(ctx, req, false)
}
func (a *API) findFlashAPI(ctx context.Context, req FlashArbRequest, requireWallet bool) (FlashOpportunity, error) {
	var out FlashOpportunity
	if err := a.requireStore(); err != nil {
		return out, err
	}
	ws, err := a.store.GetWalletState(ctx)
	if err != nil {
		return out, err
	}
	if ws == nil {
		return out, NewError("wallet_not_set", "Connect or watch a wallet.")
	}
	profile, err := a.flashProfile(ctx)
	if err != nil {
		return out, err
	}
	if requireWallet && (ws.Source != store.WalletSourceBridge || ws.ReportedChainID == nil || core.ChainID(*ws.ReportedChainID) != profile.ChainID) {
		return out, NewError("wallet_required", "Connect your browser wallet on "+profile.ChainID.Name()+".")
	}
	amount, ok := new(big.Int).SetString(strings.TrimSpace(req.Amount), 10)
	if !ok || amount.Sign() <= 0 {
		return out, NewError("invalid_amount", "Enter a positive base-unit amount.")
	}
	d, _ := flash.Sepolia(core.Sepolia)
	token := d.USDC
	if strings.EqualFold(req.Token, "WETH") {
		token = d.WETH9
	} else if !strings.EqualFold(req.Token, "USDC") {
		return out, NewError("unsupported_token", "Choose USDC or WETH.")
	}
	source := strings.ToLower(strings.TrimSpace(req.Source))
	if source == "" {
		source = "auto"
	}
	if source != "auto" && source != "uniswap" {
		return out, NewError("unsupported_source", "Flash loans come from Uniswap V3 pools only. Choose auto or Uniswap.")
	}
	rt, err := a.openFlash(ctx, profile.ChainID)
	if err != nil {
		return out, paymentError(err)
	}
	defer rt.close()
	// Flash uses the same pinned deployment on a verified Sepolia fork.
	reg, err := registry.Load(core.Sepolia)
	if err != nil {
		return out, err
	}
	v, ok := reg.V3TradeVenue()
	if !ok {
		return out, NewError("venue_unavailable", "Uniswap V3 is unavailable.")
	}
	var c flashCandidate
	head, err := rt.reader.RunPass(ctx, func(ctx context.Context, p *read.ReadPass) error {
		var e error
		c, e = findFlash(ctx, p, v, d, token, amount, source)
		return e
	})
	if err != nil {
		return out, NewError("no_opportunity", err.Error())
	}
	out = FlashOpportunity{ChainID: profile.ChainID, Profitable: c.net.Sign() > 0, Source: c.source, LoanFee: c.loanFee.String(), Token: strings.ToUpper(req.Token), Amount: amount.String(), QuoteMid: c.mid.String(), QuoteFinal: c.final.String(), NetProfit: c.net.String(), LoanFeeTier: c.loanFeeTier, BuyFee: c.buy.Fee, SellFee: c.sell.Fee, Block: head.Number}
	if !out.Profitable {
		out.Message = fmt.Sprintf("No opportunity at block %d.", head.Number)
	}
	return out, nil
}

func (a *API) RequestFlashArb(ctx context.Context, req FlashArbRequest) (WalletOperationInfo, error) {
	// DA-99: a pinned contract that changed on chain holds the venue until the user
	// acknowledges the watcher alert.
	if err := a.checkVenueHold(ctx, venueFlash, venueUniswap); err != nil {
		return WalletOperationInfo{}, err
	}
	var empty WalletOperationInfo
	opp, err := a.findFlashAPI(ctx, req, true)
	if err != nil {
		return empty, err
	}
	if !opp.Profitable {
		return empty, NewError("no_opportunity", opp.Message)
	}
	ws, err := a.store.GetWalletState(ctx)
	if err != nil || ws == nil || ws.ReportedChainID == nil || core.ChainID(*ws.ReportedChainID) != opp.ChainID {
		return empty, NewError("wallet_required", "Reconnect the wallet on the reviewed network.")
	}
	d, _ := flash.Sepolia(core.Sepolia)
	token := d.USDC
	if strings.EqualFold(req.Token, "WETH") {
		token = d.WETH9
	}
	amount, _ := new(big.Int).SetString(opp.Amount, 10)
	mid, _ := new(big.Int).SetString(opp.QuoteMid, 10)
	net, _ := new(big.Int).SetString(opp.NetProfit, 10)
	mid.Mul(mid, big.NewInt(995))
	mid.Div(mid, big.NewInt(1000))
	minProfit := new(big.Int).Div(net, big.NewInt(2))
	if minProfit.Sign() == 0 {
		minProfit.SetInt64(1)
	}
	if opp.Source != "uniswap" {
		return empty, NewError("unsupported_source", "Flash loans come from Uniswap V3 pools only.")
	}
	plan := flash.Plan{Source: flash.Uniswap, LoanFee: opp.LoanFeeTier, BorrowToken: token, Amount: amount, BuyFee: opp.BuyFee, SellFee: opp.SellFee, MinMid: mid, MinProfit: minProfit, Deadline: uint64(a.now().Add(10 * time.Minute).Unix())}
	receiver, _ := flash.Create2Address(ws.Address, flash.CreationCode())
	rt, err := a.openFlash(ctx, opp.ChainID)
	if err != nil {
		return empty, paymentError(err)
	}
	defer rt.close()
	head, err := rt.reader.RunPass(ctx, func(ctx context.Context, p *read.ReadPass) error {
		code, e := p.Code(ctx, receiver)
		if e != nil {
			return e
		}
		if !bytesEqual(code, flash.ExpectedRuntime(ws.Address)) {
			return NewError("receiver_missing", "Say set up flash loans first.")
		}
		return nil
	})
	if err != nil {
		return empty, err
	}
	client, simNote, err := a.tradeSimClient(ctx, rt, head)
	if err != nil {
		return empty, err
	}
	res, err := sim.SimulateFlashArb(ctx, client, head, ws.Address, receiver, plan, opp.ChainID)
	if err != nil {
		return empty, NewError("simulation_reverted", "The arbitrage did not preserve its reviewed profit in simulation.")
	}
	reviewed := a.clock()
	profile := rt.profile
	rt.close()
	yes, err := a.prompter.Confirm(ctx, ConfirmRequest{Title: "Review flash arbitrage", Message: fmt.Sprintf("On %s, borrow %s %s from %s, buy on the %.2g%% pool and sell on the %.2g%% pool. The transaction reverts unless you receive at least %s base units.", opp.ChainID.Name(), formatBaseString(amount.String(), map[bool]uint8{true: 6, false: 18}[token == d.USDC]), strings.ToUpper(req.Token), opp.Source, float64(opp.BuyFee)/10000, float64(opp.SellFee)/10000, minProfit), Detail: fmt.Sprintf("%s at block %d. Simulated profit %s base units. Maximum network fee %s ETH.", simNote, head.Number, res.AmountOut, formatBaseString(res.Fees.MaxTotalFeeWei.String(), 18)), ConfirmLabel: "Open wallet", CancelLabel: "Cancel"})
	if err != nil || !yes {
		return empty, NewError("approval_declined", "Flash arbitrage cancelled.")
	}
	if err := a.recheckWalletAction(ctx, reviewed, tradeReviewTTL, ws.Address, opp.ChainID, &profile, venueFlash, venueUniswap); err != nil {
		return empty, err
	}
	call, _ := flash.BuildRun(opp.ChainID, receiver, plan, uint64(a.now().Unix()))
	browser, err := a.resolveWalletBrowser(ctx)
	if err != nil {
		return empty, err
	}
	var operation string
	op, err := a.actionBridge.StartSignTx(ctx, browser, walletbridge.SignTxRequest{From: ws.Address.Checksum(), To: receiver.Checksum(), ChainID: opp.ChainID, Data: call.Data, Summary: walletbridge.CallSummary{Kind: "flash_arb", Asset: strings.ToUpper(req.Token), Token: token.Checksum(), Amount: amount.String(), Decimals: map[bool]uint8{true: 6, false: 18}[token == d.USDC], Recipient: ws.Address.Checksum(), Receiver: receiver.Checksum(), Source: opp.Source, LoanFee: opp.LoanFeeTier, BuyFee: opp.BuyFee, SellFee: opp.SellFee, MinProfit: minProfit.String()}, BeforeOpen: func(ctx context.Context, op walletbridge.Operation) error {
		operation = op.OperationID
		return a.store.BeginFlash(ctx, ws.Address.Checksum(), store.FlashRun{ChainID: opp.ChainID, Operation: operation, Kind: "arb", Source: opp.Source, LoanFeeTier: opp.LoanFeeTier, LoanFee: opp.LoanFee, Token: strings.ToUpper(req.Token), Amount: amount.String(), BuyFee: opp.BuyFee, SellFee: opp.SellFee, MinProfit: minProfit.String(), QuotedProfit: opp.NetProfit, Status: "awaiting_wallet", Receiver: receiver.Checksum(), Calldata: hexutil.Encode(call.Data)})
	}})
	if err != nil {
		if operation != "" {
			_, _ = a.store.UpdateFlash(ctx, operation, "awaiting_wallet", "open_failed", "", "")
		}
		return empty, NewError("wallet_open_failed", "The browser wallet could not be opened.")
	}
	return WalletOperationInfo{OperationID: op.OperationID, Kind: string(op.Kind), MatchingCode: op.MatchingCode, TargetChainID: uint64(op.TargetChainID), ExpiresAtMs: op.ExpiresAt.UnixMilli()}, nil
}

func bytesEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
