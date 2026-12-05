package app

import (
	"context"
	"fmt"
	"time"

	"accesslayer/internal/chain/price"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/privacy/screen"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

// usdFeedAsset is the one asset that a call with unit USD converts through the ETH/USD feed
// that the protocol list pins. Every other asset that is not pegged keeps price_unavailable.
const usdFeedAsset = "ETH"

var failSpokenDollars = toolFailure{code: "amount_spoken_dollars", retry: turn.RetryNever,
	message: "This dollar amount came from voice, and the review can confirm only an amount of the asset. Ask the user to type the dollar amount, or to give an amount of ETH."}

// usdConversion records how the ETH amount of a draft call came from the US dollars the user
// gave (spec 7.2 rule 2): the dollar amount, and the ETH/USD round it was converted at, read
// at one pinned block when the draft was made. The draft keeps it with its calls, so it
// survives a restart and counts in the draft's evidence. Only the review card shows it; no
// model reads it in any mode.
type usdConversion struct {
	USD         string `json:"usd"`
	Answer      string `json:"answer"`
	Decimals    uint8  `json:"decimals"`
	Feed        string `json:"feed"`
	Description string `json:"description"`
	RoundID     string `json:"roundId"`
	UpdatedAt   int64  `json:"updatedAt"`
	Block       uint64 `json:"block"`
	BlockHash   string `json:"blockHash"`
	BlockTime   int64  `json:"blockTime"`
}

func newUSDConversion(usd string, q price.Quote) *usdConversion {
	return &usdConversion{
		USD: usd, Answer: q.Answer.String(), Decimals: q.Decimals, Feed: q.Feed.Checksum(), Description: q.Description,
		RoundID: q.RoundID.String(), UpdatedAt: q.UpdatedAt.Unix(), Block: q.Block.Number, BlockHash: q.Block.Hash,
		BlockTime: q.Block.Time.Unix(),
	}
}

// note is the review card's line for a leg of eth ETH that the conversion made.
func (c *usdConversion) note(eth string) string {
	rate := c.Answer
	if answer, err := core.ParseUnits(c.Answer); err == nil {
		rate = answer.FormatDecimals(c.Decimals)
	}
	return fmt.Sprintf("Converted from %s when the draft was made, at %s per ETH from the Chainlink %s feed %s, "+
		"round updated %s, read at block %d. The draft sends exactly %s ETH and does not follow later prices.",
		price.FormatUSD(c.USD), price.FormatUSD(rate), c.Description, c.Feed,
		time.Unix(c.UpdatedAt, 0).UTC().Format("2006-01-02 15:04:05 UTC"), c.Block, eth)
}

// usdQuote gives the ETH/USD quote of one tool call: the feed read at one pinned block on
// first use, and that same quote or failure for every later transfer of the call. The next
// call reads again, so no quote serves two calls.
type usdQuote func(context.Context) (price.Quote, error)

func (s *toolScope) usdQuote(profile store.RPCProfile) usdQuote {
	var (
		done bool
		q    price.Quote
		err  error
	)
	return func(ctx context.Context) (price.Quote, error) {
		if !done {
			done = true
			q, err = s.readUSDQuote(ctx, profile)
		}
		return q, err
	}
}

// readUSDQuote reads the ETH/USD feed that the protocol list pins for the network, in one
// read pass pinned to a header-verified block. A network without a feed, a feed that fails
// any check of price.Read and a read error are all price_unavailable. On Sepolia the pass
// itself refuses a head older than read.MaxHeadLag by the app's clock.
func (s *toolScope) readUSDQuote(ctx context.Context, profile store.RPCProfile) (price.Quote, error) {
	protocols, err := registry.LoadProtocols(profile.ChainID)
	if err != nil || protocols.ETHUSD == nil {
		return price.Quote{}, failPriceUnavailable
	}
	coord, done, err := s.api.paymentChain(ctx, profile)
	if err != nil {
		if s.out == nil {
			// Scopes without a result builder (such as approval-time rechecks) map the error themselves.
			return price.Quote{}, err
		}
		return price.Quote{}, s.simulationFailure(ctx, err)
	}
	defer done()
	var q price.Quote
	_, err = coord.Reader.RunPass(ctx, func(ctx context.Context, pass *read.ReadPass) error {
		var err error
		q, err = price.Read(ctx, pass, *protocols.ETHUSD, price.Block{
			Number: pass.Head.Number, Hash: pass.Head.Hash.Hex(), Time: time.Unix(int64(pass.Head.TimeUnix), 0).UTC(),
		})
		return err
	})
	if err != nil {
		logCause("price feed", err)
		return price.Quote{}, failPriceUnavailable
	}
	return q, nil
}

// applyConversion records on call that its amount came from the US dollars of the amount
// argument raw. A dollar amount that came from voice is refused: DA-58 has the user type a
// spoken amount on the review, and the review shows only the ETH amount. A saved call names
// its amount by a new derived handle, never the dollar handle the model passed and never a
// typed amount in ETH, so the environment block, draft notes and events keep it derived.
func (s *toolScope) applyConversion(ctx context.Context, call *admittedPayment, raw string, conv *usdConversion, save bool) error {
	if s.isSpokenAmount(conv.USD) {
		return failSpokenDollars
	}
	call.Conversion, call.AmountHandle = conv, ""
	if !save {
		return nil
	}
	p := call.Payment
	meta := vault.AmountMeta{Asset: p.Asset, Decimals: p.Decimals, BaseUnits: p.Amount.String(), Origin: "derived"}
	if vault.AmountHandleFullRe.MatchString(raw) {
		meta.Inputs = []string{raw}
	}
	ref, err := s.privacy.RegisterDerivedAmount(ctx, s.seq, screen.FormatBalanceForModel(p.Amount.BigInt(), p.Decimals, p.Asset, false), meta)
	if err != nil {
		return err
	}
	call.AmountHandle = ref.Handle()
	return nil
}

// withConversionNotes gives each leg of view whose draft call was converted from US dollars
// the line that says how, read from the stored draft.
func (a *API) withConversionNotes(ctx context.Context, view *paymentReviewView, r execution.Review) {
	drafts := map[string]loadedDraft{}
	for i, m := range r.Members {
		d, ok := drafts[m.IntentID]
		if !ok {
			var err error
			if d, err = a.loadDraft(ctx, m.IntentID); err != nil {
				continue
			}
			drafts[m.IntentID] = d
		}
		if n := int(m.Record.StepIndex); n < len(d.Calls) && d.Calls[n].Conversion != nil && i < len(view.Legs) {
			view.Legs[i].Conversion = d.Calls[n].Conversion.note(view.Legs[i].Amount)
		}
	}
}
