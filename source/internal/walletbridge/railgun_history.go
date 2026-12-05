package walletbridge

import (
	"regexp"
	"slices"
	"strings"

	"accesslayer/internal/core"
)

// Private transaction history (DA-80, Proposed). The background engine decrypts the
// wallet's history with the viewing key it already holds; Go checks every field before
// the window sees it. Memo text is never passed on: it is written by the sender, so it is
// untrusted text, and the UI has no need for it.

// Railgun history categories, as the engine names them.
const (
	RailgunHistoryShield          = "shield"
	RailgunHistoryUnshield        = "unshield"
	RailgunHistoryTransferSend    = "transfer_send"
	RailgunHistoryTransferReceive = "transfer_receive"
	RailgunHistoryUnknown         = "unknown"
)

// Kinds of one amount inside a history item.
const (
	RailgunAmountReceive  = "receive"
	RailgunAmountSend     = "send"
	RailgunAmountUnshield = "unshield"
	RailgunAmountChange   = "change"
	RailgunAmountFee      = "fee"
)

const (
	maxRailgunHistoryItems   = 500
	maxRailgunHistoryAmounts = 32
)

// RailgunHistoryAmount is one token amount of a history item.
type RailgunHistoryAmount struct {
	Kind   string
	Token  core.Address
	Amount core.Units
	// Counterparty is the other side when the engine knows it: a 0zk address for a
	// private transfer, or a 0x address for an unshield. Empty otherwise.
	Counterparty string
	// POIValid reports whether the amount has a valid Proof of Innocence for the
	// aggregator's active lists.
	POIValid bool
}

// RailgunHistoryItem is one private transaction of the wallet.
type RailgunHistoryItem struct {
	TxID        string // 0x and 64 lowercase hex
	BlockNumber uint64 // 0 when unknown
	Timestamp   int64  // Unix seconds, 0 when unknown
	Category    string
	Amounts     []RailgunHistoryAmount
}

type railgunHistoryAmountWire struct {
	Kind         string `json:"kind"`
	Token        string `json:"token"`
	AmountHex    string `json:"amountHex"`
	Counterparty string `json:"counterparty"`
	POIValid     bool   `json:"poiValid"`
}

type railgunHistoryWire struct {
	TxID        string                     `json:"txid"`
	BlockNumber *uint64                    `json:"blockNumber"`
	Timestamp   *int64                     `json:"timestamp"`
	Category    string                     `json:"category"`
	Amounts     []railgunHistoryAmountWire `json:"amounts"`
}

var (
	railgunTxIDRe       = regexp.MustCompile(`^(0x)?[0-9a-fA-F]{64}$`)
	railgunHistoryKinds = []string{RailgunHistoryShield, RailgunHistoryUnshield, RailgunHistoryTransferSend, RailgunHistoryTransferReceive, RailgunHistoryUnknown}
	railgunAmountKinds  = []string{RailgunAmountReceive, RailgunAmountSend, RailgunAmountUnshield, RailgunAmountChange, RailgunAmountFee}
)

// maxHistoryTimestamp refuses timestamps far in the future (year 2200).
const maxHistoryTimestamp = 7258118400

// parseRailgunHistory checks the engine's history. Any bad field refuses the whole reply,
// so a page that misbehaves shows nothing rather than a partly made-up history.
func parseRailgunHistory(in []railgunHistoryWire) ([]RailgunHistoryItem, bool) {
	if len(in) > maxRailgunHistoryItems {
		return nil, false
	}
	out := make([]RailgunHistoryItem, 0, len(in))
	seen := map[string]bool{}
	for _, w := range in {
		if !railgunTxIDRe.MatchString(w.TxID) || !slices.Contains(railgunHistoryKinds, w.Category) || len(w.Amounts) > maxRailgunHistoryAmounts {
			return nil, false
		}
		item := RailgunHistoryItem{TxID: "0x" + strings.ToLower(strings.TrimPrefix(w.TxID, "0x")), Category: w.Category}
		if seen[item.TxID] {
			return nil, false
		}
		seen[item.TxID] = true
		if w.BlockNumber != nil {
			item.BlockNumber = *w.BlockNumber
		}
		if w.Timestamp != nil {
			if *w.Timestamp < 0 || *w.Timestamp > maxHistoryTimestamp {
				return nil, false
			}
			item.Timestamp = *w.Timestamp
		}
		for _, a := range w.Amounts {
			tok, err := core.ParseAddress(a.Token)
			amt, ok := parseHexUnits(a.AmountHex)
			if err != nil || !ok || !slices.Contains(railgunAmountKinds, a.Kind) {
				return nil, false
			}
			cp, ok := railgunCounterparty(a.Counterparty)
			if !ok {
				return nil, false
			}
			item.Amounts = append(item.Amounts, RailgunHistoryAmount{Kind: a.Kind, Token: tok, Amount: amt, Counterparty: cp, POIValid: a.POIValid})
		}
		out = append(out, item)
	}
	// Newest first; unknown blocks last.
	slices.SortStableFunc(out, func(a, b RailgunHistoryItem) int {
		switch {
		case a.BlockNumber == b.BlockNumber:
			return 0
		case a.BlockNumber == 0:
			return 1
		case b.BlockNumber == 0:
			return -1
		case a.BlockNumber > b.BlockNumber:
			return -1
		}
		return 1
	})
	return out, true
}

// railgunCounterparty accepts an empty value, a Sepolia (or any-chain) 0zk address, or a
// 0x address, and returns it in canonical form. A well-formed 0zk address of another chain
// is a sender's own encoding, so it is dropped ("") instead of refusing the history.
func railgunCounterparty(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	switch {
	case raw == "":
		return "", true
	case strings.HasPrefix(raw, "0zk"):
		zk, err := core.ParseZkAddress(raw)
		if err != nil {
			return "", false
		}
		if zk.ChainID != 0 && zk.ChainID != core.Sepolia {
			return "", true
		}
		return zk.Raw, true
	default:
		a, err := core.ParseAddress(raw)
		if err != nil {
			return "", false
		}
		return a.Checksum(), true
	}
}
