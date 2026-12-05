package app

import (
	"context"
	"fmt"
	"math/big"
	"strings"

	"accesslayer/internal/calc"
	"accesslayer/internal/core"
)

// ReceiptDocument is a receipt's public facts, formatted for a shell that lays the receipt out
// itself (the macOS PDF). It holds the private note only when the caller left it on the view
// (the user opted in), and leaves out the simulator's
// log findings, which are diagnostics for the app, not facts of the payment.
type ReceiptDocument struct {
	Network     string        `json:"network"`
	Chain       string        `json:"chain"`
	Status      string        `json:"status"`
	Successful  bool          `json:"successful"`
	FromLabel   string        `json:"fromLabel"`
	FromAddress string        `json:"fromAddress"`
	ToLabel     string        `json:"toLabel"`
	ToAddress   string        `json:"toAddress"`
	Lines       []ReceiptLine `json:"lines"`
	Total       string        `json:"total,omitempty"`
	Block       string        `json:"block"`
	Gas         string        `json:"gas"`
	Confirms    string        `json:"confirmations"`
	PaidBy      string        `json:"paidBy"`
	TxHash      string        `json:"txHash"`
	Note        string        `json:"note,omitempty"`
	Footer      string        `json:"footer"`
}

// ReceiptLine is one row of the receipt's description and amount table.
type ReceiptLine struct {
	Description string `json:"description"`
	Amount      string `json:"amount"`
}

// receiptOpener is a shell that lays a receipt out itself and opens it for the user to save
// (macOS: Preview, as the app may write no user file, DA-31).
type receiptOpener interface {
	OpenReceipt(ctx context.Context, name string, doc ReceiptDocument) (bool, error)
}

func receiptDocument(r receiptView) ReceiptDocument {
	successful := receiptSuccessful(r)
	doc := ReceiptDocument{
		Network: r.ChainID.Name(), Chain: fmt.Sprintf("CHAIN %d", uint64(r.ChainID)), Successful: successful,
		Status: "Succeeded", Block: "Unavailable", Gas: "Unavailable", Confirms: "Unavailable", PaidBy: "Your wallet", TxHash: r.TxHash, Note: r.PrivateNote,
		Footer: "VERIFY THIS HASH ON A " + strings.ToUpper(r.ChainID.Name()) + " BLOCK EXPLORER",
	}
	if !successful {
		doc.Status = "Not completed"
		if r.Status != "" {
			doc.Status = strings.ToUpper(r.Status[:1]) + r.Status[1:]
		}
		if r.Outcome == "cancelled_in_wallet" || r.Outcome == "replaced_by_other" {
			doc.Status = "Replaced"
		}
	}
	if d := r.Details; d != nil {
		doc.FromLabel, doc.FromAddress = "Your wallet", d.From
		if d.Allowance || d.GrantID != "" {
			doc.PaidBy = "Delegate key"
		}
		for _, leg := range d.Legs {
			desc := "Transaction"
			if d.Transfer {
				desc = "Transfer"
			}
			if len(d.Legs) > 1 {
				desc += " to " + receiptName(leg)
			}
			amount := leg.Amount + " " + leg.Asset
			if !successful {
				amount = "Requested " + amount
			}
			doc.Lines = append(doc.Lines, ReceiptLine{Description: desc, Amount: amount})
		}
		switch len(d.Legs) {
		case 0:
		case 1:
			doc.ToLabel, doc.ToAddress = receiptName(d.Legs[0]), d.Legs[0].To
		default:
			doc.ToLabel = fmt.Sprintf("%d recipients", len(d.Legs))
		}
		if fee, err := core.ParseWei(r.ActualFeeWei); err == nil && successful && len(d.Legs) == 1 && d.Transfer && d.Legs[0].Asset == "ETH" {
			if amount, ok := calc.ParseBaseUnits(d.Legs[0].Amount, 18); ok {
				if total, err := core.FormatETHBigInt(new(big.Int).Add(amount, fee.BigInt())); err == nil {
					doc.Total = total + " ETH"
				}
			}
		}
	}
	if fee, err := core.ParseWei(r.ActualFeeWei); err == nil {
		doc.Lines = append(doc.Lines, ReceiptLine{Description: "Network fee", Amount: core.FormatETH(fee) + " ETH"})
	}
	if r.BlockNumber > 0 {
		doc.Block, doc.Confirms = "#"+groupThousands(r.BlockNumber), fmt.Sprint(r.Confirmations)
	}
	if price, ok := new(big.Int).SetString(r.EffectiveGasPriceWei, 10); ok {
		doc.Gas = formatBase(price, 9) + " gwei"
	}
	return doc
}

func receiptSuccessful(r receiptView) bool {
	return (r.Status == "succeeded" || r.Status == "confirmed") && r.Outcome != "cancelled_in_wallet" && r.Outcome != "replaced_by_other"
}

// receiptName is a leg's recipient name, or its address shortened as the app shows it.
func receiptName(leg reviewLegView) string {
	if leg.Name != "" {
		return leg.Name
	}
	if len(leg.To) > 10 {
		return leg.To[:6] + "…" + leg.To[len(leg.To)-4:]
	}
	return leg.To
}

func groupThousands(n uint64) string {
	s := fmt.Sprint(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}
