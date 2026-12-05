package app

import (
	"context"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"time"

	"accesslayer/internal/core"
)

// maxStatementRows bounds one statement request.
const maxStatementRows = 2000

// DownloadStatementRequest names the rows of the Transactions table on screen: watcher
// activity by ID and app payments by transaction hash.
type DownloadStatementRequest struct {
	WatchIDs   []int64  `json:"watchIds"`
	PaymentTxs []string `json:"paymentTxs"`
}

// statementRow is one transaction of a statement, built from stored facts only.
type statementRow struct {
	at                       int64
	kind, status, amount     string
	party, address, fee, net string
	hash                     string
}

// DownloadStatement opens a statement of the named rows as a PDF. Like a receipt it uses
// only stored facts: the request names rows, never their content.
func (a *API) DownloadStatement(ctx context.Context, req DownloadStatementRequest) (DownloadPaymentReceiptResponse, error) {
	out := DownloadPaymentReceiptResponse{}
	if n := len(req.WatchIDs) + len(req.PaymentTxs); n == 0 || n > maxStatementRows {
		return out, NewError("invalid_request", fmt.Sprintf("Choose between 1 and %d transactions.", maxStatementRows))
	}
	if a.receiptSaver == nil {
		return out, NewError("receipt_save_unavailable", "Statement downloads are unavailable in this build.")
	}
	rows, err := a.statementRows(ctx, req)
	if err != nil {
		return out, err
	}
	if len(rows) == 0 {
		return out, NewError("statement_empty", "None of these transactions are stored any more. Reload the list and try again.")
	}
	name := "verity-statement-" + time.UnixMilli(rows[0].at).Format("2006-01-02") + ".pdf"
	out.Saved, err = a.receiptSaver.SaveReceipt(ctx, name, statementText(rows))
	if err != nil {
		return out, NewError("receipt_save_failed", "The statement could not be opened. Try again.")
	}
	// The macOS shell opens the PDF in Preview, where the user saves it (DA-31).
	_, opens := a.receiptSaver.(receiptOpener)
	out.OpenedInPreview = out.Saved && opens
	return out, nil
}

func (a *API) statementRows(ctx context.Context, req DownloadStatementRequest) ([]statementRow, error) {
	var rows []statementRow
	if len(req.WatchIDs) > 0 {
		owner, err := a.watchOwner(ctx)
		if err != nil {
			return nil, err
		}
		activity, err := a.store.ListWatchActivity(ctx, owner, maxStatementRows)
		if err != nil {
			return nil, err
		}
		want := make(map[int64]bool, len(req.WatchIDs))
		for _, id := range req.WatchIDs {
			want[id] = true
		}
		// A token transfer's fee sits on its transaction row, which the table folds into it.
		fees := map[string]string{}
		for _, r := range activity {
			if r.Kind == "tx_sent" && r.FeeWei != "" {
				fees[fmt.Sprintf("%d|%s", r.ChainID, strings.ToLower(r.TxHash))] = r.FeeWei
			}
		}
		for _, r := range activity {
			if !want[r.ID] {
				continue
			}
			v := activityAsset(r)
			row := statementRow{at: r.CreatedMs, kind: "Received", status: "Confirmed", party: r.Label, address: r.Counterparty,
				net: core.ChainID(r.ChainID).Name(), hash: r.TxHash, amount: baseUnits(r.Amount, v.Decimals) + " " + v.Symbol}
			if strings.HasSuffix(r.Kind, "_sent") {
				key := fmt.Sprintf("%d|%s", r.ChainID, strings.ToLower(r.TxHash))
				row.kind, row.fee = "Sent", ethFee(fees[key])
				delete(fees, key)
			}
			if !r.OK {
				row.status = "Failed"
			} else if r.Flag != "" {
				row.status = "Flagged"
			}
			rows = append(rows, row)
		}
	}
	if len(req.PaymentTxs) > 0 {
		paid, err := a.statementPayments(ctx, req.PaymentTxs)
		if err != nil {
			return nil, err
		}
		rows = append(rows, paid...)
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].at > rows[j].at })
	return rows, nil
}

// statementPayments are the app's own payments on the active network, as GetMemory lists them.
func (a *API) statementPayments(ctx context.Context, hashes []string) ([]statementRow, error) {
	want := make(map[string]bool, len(hashes))
	for _, h := range hashes {
		want[strings.ToLower(h)] = true
	}
	memory, err := a.GetMemory(ctx, GetMemoryRequest{})
	if err != nil {
		return nil, err
	}
	net := ""
	if settings, err := a.store.GetSettings(ctx); err == nil && settings.ActiveRPCID != "" {
		if profile, err := a.store.GetRPCProfile(ctx, settings.ActiveRPCID); err == nil {
			net = profile.ChainID.Name()
		}
	}
	fees := map[string]string{}
	if payments, err := a.ListPayments(ctx, ListPaymentsRequest{}); err == nil {
		for _, r := range payments.Receipts {
			fees[strings.ToLower(r.TxHash)] = r.ActualFeeWei
		}
	}
	var rows []statementRow
	for _, p := range memory.RecentPayments {
		hash := strings.ToLower(p.TxHash)
		if hash == "" || !want[hash] {
			continue
		}
		delete(want, hash)
		status := p.State
		if status == "confirmed" {
			status = "Confirmed"
		}
		rows = append(rows, statementRow{at: p.CreatedMs, kind: "Sent", status: status, amount: p.Amount + " " + p.Asset,
			party: p.Label, address: p.To, fee: ethFee(fees[hash]), net: net, hash: p.TxHash})
	}
	return rows, nil
}

// statementText lays the rows out as the plain text the shell turns into a PDF.
func statementText(rows []statementRow) string {
	first, last := time.UnixMilli(rows[len(rows)-1].at), time.UnixMilli(rows[0].at)
	lines := []string{"Verity", "TRANSACTION STATEMENT", "",
		fmt.Sprintf("%d transactions, %s to %s", len(rows), first.Format("02-01-2006"), last.Format("02-01-2006"))}
	for _, r := range rows {
		lines = append(lines, "", time.UnixMilli(r.at).Format("02-01-2006 15:04")+" · "+r.kind+" · "+r.status)
		party := r.address
		if r.party != "" {
			party = r.party + " (" + r.address + ")"
		}
		dir := "from"
		if r.kind == "Sent" {
			dir = "to"
		}
		if party != "" {
			lines = append(lines, r.amount+" "+dir+" "+party)
		} else {
			lines = append(lines, r.amount)
		}
		if r.fee != "" {
			lines = append(lines, "Network fee: "+r.fee)
		}
		if r.net != "" {
			lines = append(lines, "Network: "+r.net)
		}
		lines = append(lines, "Transaction: "+r.hash)
	}
	return strings.Join(lines, "\n")
}

// baseUnits formats an integer amount with its token decimals, or returns it unchanged.
func baseUnits(raw string, decimals int) string {
	v, ok := new(big.Int).SetString(raw, 10)
	if !ok || decimals < 0 || decimals > 255 {
		return raw
	}
	u, err := core.UnitsFromBigInt(v)
	if err != nil {
		return raw
	}
	return u.FormatDecimals(uint8(decimals))
}

func ethFee(wei string) string {
	if wei == "" {
		return ""
	}
	return baseUnits(wei, 18) + " ETH"
}
