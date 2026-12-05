package app

import (
	"context"
	"fmt"
	"math/big"
	"strings"

	"accesslayer/internal/calc"
	"accesslayer/internal/core"
)

// ReceiptSaver writes a core-built receipt through a native local-file Save dialog.
type ReceiptSaver interface {
	SaveReceipt(context.Context, string, string) (bool, error)
}

// DownloadPaymentReceiptRequest names a tracked payment. The local private note goes on the
// receipt only when the user ticks the box for it (A-13: the note never leaves the machine
// unless the user exports it themselves).
type DownloadPaymentReceiptRequest struct {
	ID                 string `json:"id"`
	IncludePrivateNote bool   `json:"includePrivateNote,omitempty"`
}

type DownloadPaymentReceiptResponse struct {
	Saved bool `json:"saved"`
	// OpenedInPreview is set when the shell opened the receipt for the user to save
	// themselves (macOS: the app has no permission to write user files, DA-31).
	OpenedInPreview bool `json:"openedInPreview,omitempty"`
}

// DownloadPaymentReceipt exports stored public facts, never caller-supplied receipt content,
// and the stored private note only when the request opts in.
func (a *API) DownloadPaymentReceipt(ctx context.Context, req DownloadPaymentReceiptRequest) (DownloadPaymentReceiptResponse, error) {
	out := DownloadPaymentReceiptResponse{}
	payments, err := a.ListPayments(ctx, ListPaymentsRequest{})
	if err != nil {
		return out, err
	}
	for _, receipt := range payments.Receipts {
		if receipt.ReviewID != req.ID {
			continue
		}
		if a.receiptSaver == nil {
			return out, NewError("receipt_save_unavailable", "Receipt downloads are unavailable in this build.")
		}
		hash := strings.TrimPrefix(receipt.TxHash, "0x")
		if len(hash) > 12 {
			hash = hash[:12]
		}
		if hash == "" || strings.IndexFunc(hash, func(r rune) bool { return !strings.ContainsRune("0123456789abcdefABCDEF", r) }) >= 0 {
			return out, NewError("receipt_unavailable", "This receipt has no verified transaction hash.")
		}
		if !req.IncludePrivateNote {
			receipt.PrivateNote = ""
		}
		name := "verity-receipt-" + hash + ".pdf"
		if opener, ok := a.receiptSaver.(receiptOpener); ok {
			out.Saved, err = opener.OpenReceipt(ctx, name, receiptDocument(receipt))
			out.OpenedInPreview = out.Saved
		} else {
			out.Saved, err = a.receiptSaver.SaveReceipt(ctx, name, paymentReceiptText(receipt))
		}
		if err != nil {
			return out, NewError("receipt_save_failed", "The receipt could not be saved. Choose a writable local folder and try again.")
		}
		return out, nil
	}
	return out, NewError("receipt_unavailable", "A tracked receipt is not available for this payment yet.")
}

// paymentReceiptText includes only transaction facts that may appear on the downloaded receipt,
// and the private note when the caller left it on the view.
func paymentReceiptText(r receiptView) string {
	successful := receiptSuccessful(r)
	lines := []string{"Verity", "PAYMENT RECEIPT", "", "Network: " + r.ChainID.Name(), "Status: " + r.Status}
	if d := r.Details; d != nil {
		lines = append(lines, "", "From: "+d.From)
		for _, leg := range d.Legs {
			amount := leg.Amount + " " + leg.Asset
			if !successful {
				amount = "Requested: " + amount
			}
			lines = append(lines, "", amount, "To: "+leg.To)
			if leg.Name != "" {
				lines = append(lines, "Recipient: "+leg.Name)
			}
		}
		if d.Allowance || d.GrantID != "" {
			lines = append(lines, "Paid by: Delegate key")
		} else {
			lines = append(lines, "Paid by: Your wallet")
		}
		if successful && len(d.Legs) == 1 && d.Transfer && d.Legs[0].Asset == "ETH" {
			if amount, ok := calc.ParseBaseUnits(d.Legs[0].Amount, 18); ok {
				if fee, err := core.ParseWei(r.ActualFeeWei); err == nil {
					if total, err := core.FormatETHBigInt(new(big.Int).Add(amount, fee.BigInt())); err == nil {
						lines = append(lines, "", "Total: "+total+" ETH")
					}
				}
			}
		}
	}
	if fee, err := core.ParseWei(r.ActualFeeWei); err == nil {
		lines = append(lines, "Network fee: "+core.FormatETH(fee)+" ETH")
	}
	lines = append(lines, "", "Transaction hash:", r.TxHash)
	if r.BlockNumber > 0 {
		lines = append(lines, fmt.Sprintf("Block: %d", r.BlockNumber), fmt.Sprintf("Confirmations: %d", r.Confirmations))
	}
	if r.EffectiveGasPriceWei != "" {
		lines = append(lines, "Effective gas price: "+r.EffectiveGasPriceWei+" wei")
	}
	if r.Outcome != "" {
		lines = append(lines, "Outcome: "+r.Outcome)
	}
	if r.ReplacedBy != "" {
		lines = append(lines, "Replacement: "+r.ReplacedBy)
	}
	lines = append(lines, r.LogFindings...)
	if r.PrivateNote != "" {
		lines = append(lines, "", "Private note: "+r.PrivateNote)
	}
	return strings.Join(append(lines, "", "Verify the transaction hash on a block explorer for this network."), "\n")
}
