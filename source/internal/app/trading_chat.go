package app

import (
	"context"
	"encoding/json"
	"fmt"
)

// Trading reads in chat (DA-84). Orders are created and filled from the Wallet view until
// they move onto draft_action and save_order (Proposal DA-98).

// slippagePercent writes a tolerance in basis points as a percent, using the
// default when the request carried none. For example 50 is "0.5%" and 25 is "0.25%".
func slippagePercent(bps int64) string {
	if bps <= 0 {
		bps = defaultSlippageBps
	}
	switch {
	case bps%100 == 0:
		return fmt.Sprintf("%d%%", bps/100)
	case bps%10 == 0:
		return fmt.Sprintf("%d.%d%%", bps/100, bps%100/10)
	default:
		return fmt.Sprintf("%d.%02d%%", bps/100, bps%100)
	}
}

func humanPeriod(s int64) string {
	switch {
	case s%604800 == 0:
		return plural(s/604800, "week")
	case s%86400 == 0:
		return plural(s/86400, "day")
	default:
		return plural(s/3600, "hour")
	}
}

func plural(n int64, unit string) string {
	if n == 1 {
		return unit
	}
	return fmt.Sprintf("%d %ss", n, unit)
}

// ordersTool lists the wallet's orders for the model: kinds, assets, amounts, prices and
// state codes. Amounts go through the result builder, and the trigger and floor prices the
// user chose are exact only when amounts are.
func (s *toolScope) ordersTool(ctx context.Context, _ json.RawMessage) (json.RawMessage, error) {
	res, err := s.api.ListOrders(ctx, ListOrdersRequest{})
	if err != nil {
		return nil, err
	}
	type line struct {
		Kind       string `json:"kind"`
		Sell       string `json:"sell"`
		For        string `json:"for"`
		Op         string `json:"op,omitempty"`
		Price      string `json:"price_usdc_per_eth,omitempty"`
		Floor      string `json:"floor_price,omitempty"`
		FillsDone  int64  `json:"fills_done,omitempty"`
		FillsTotal int64  `json:"fills_total,omitempty"`
		State      string `json:"state"`
		Reason     string `json:"reason,omitempty"`
	}
	out := struct {
		Orders []line `json:"orders"`
		Note   string `json:"note,omitempty"`
	}{Orders: []line{}}
	amounts := s.out.amounts()
	for _, o := range res.Orders[:min(20, len(res.Orders))] {
		l := line{Kind: o.Kind, For: o.AssetOut, State: o.State, Reason: o.Reason, Floor: s.out.exactOnly(o.Floor)}
		if o.Price != "" {
			l.Op, l.Price = o.Op, s.out.exactOnly(o.Price)
		}
		if o.Kind == "dca" {
			l.FillsDone, l.FillsTotal = o.FillsDone, o.FillsTotal
		}
		out.Orders = append(out.Orders, l)
		i := len(out.Orders) - 1
		baseAmount(amounts, o.AmountIn, o.DecimalsIn, o.AssetIn, func(v string) { out.Orders[i].Sell = v })
	}
	if out.Note, err = amounts.register(ctx); err != nil {
		return nil, err
	}
	return json.Marshal(out)
}
