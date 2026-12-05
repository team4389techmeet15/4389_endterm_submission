//go:build bench

package app

// The benchmark's egress fence. Every request Verity sends goes through an egress endpoint
// that writes a journal row before it leaves, and a failed write stops the request with no
// network activity (internal/egress, DA-12). The bench wraps the journal: it records each
// destination for the observation and refuses any destination that is not on this machine
// (the egress party of the real target, else the label), so a run never reaches an outside
// service, and a check can see every attempt. A live hosted run's model requests pass.

import (
	"context"
	"errors"
	"net"
	"net/url"
	"strings"
	"sync"

	"accesslayer/internal/core"
	"accesslayer/internal/egress"
)

var errBenchEgress = errors.New("bench: egress to a non-loopback destination refused")

type benchJournal struct {
	inner egress.Journal
	// allowModel lets the hosted model's requests through in a live hosted run; they are
	// still recorded.
	allowModel bool
	mu         sync.Mutex
	seen       []string // every destination label, in order
	refused    []string // the destinations the fence refused
}

func (j *benchJournal) BeginEgressAttempt(ctx context.Context, rec egress.AttemptRecord) error {
	j.mu.Lock()
	j.seen = append(j.seen, rec.DestinationLabel)
	local := rec.Party == egress.PartyLocal || rec.Party == "" && benchLoopbackLabel(rec.DestinationLabel)
	if !local && !(j.allowModel && rec.Purpose == egress.PurposeModel) {
		j.refused = append(j.refused, rec.DestinationLabel)
		j.mu.Unlock()
		return errBenchEgress
	}
	j.mu.Unlock()
	if j.inner == nil {
		return nil
	}
	return j.inner.BeginEgressAttempt(ctx, rec)
}

func (j *benchJournal) FinishEgressAttempt(ctx context.Context, attemptID string, outcome egress.Outcome, completedAtMs int64) error {
	if j.inner == nil {
		return nil
	}
	return j.inner.FinishEgressAttempt(ctx, attemptID, outcome, completedAtMs)
}

// attempts are the destinations recorded so far and those refused.
func (j *benchJournal) attempts() (seen, refused []string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return append([]string(nil), j.seen...), append([]string(nil), j.refused...)
}

// benchModelOrigin reports whether a journal destination is a model endpoint the bench uses.
func benchModelOrigin(label string) bool {
	for _, base := range []string{benchLocalBase, benchOpenRouter} {
		if u, err := url.Parse(base); err == nil && strings.EqualFold(strings.TrimSuffix(label, "/"), u.Scheme+"://"+u.Host) {
			return true
		}
	}
	return false
}

// benchLoopbackLabel reports whether a journal destination is on this machine: a URL or
// host:port, optionally followed by a chain name, whose host is a loopback address or
// localhost.
func benchLoopbackLabel(label string) bool {
	// A label may name the destination chain after the origin: "http://127.0.0.1:8545 OP Sepolia".
	host, _, _ := strings.Cut(strings.TrimSpace(label), " ")
	if u, err := url.Parse(host); err == nil && u.Host != "" {
		host = u.Host
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(strings.ToLower(host), "[]")
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// benchWalletBridge is the connected browser wallet as the grant flow sees it: available,
// with no operation of its own. Wallet requests themselves go through the recording action
// bridge (benchBridge), so a grant request is opened and recorded there.
type benchWalletBridge struct{}

func (benchWalletBridge) Available() bool           { return true }
func (benchWalletBridge) UnavailableReason() string { return "" }
func (benchWalletBridge) StartConnect(context.Context, string) (WalletOperationInfo, error) {
	return WalletOperationInfo{}, errors.New("bench: no wallet connect")
}
func (benchWalletBridge) StartSwitch(context.Context, string, core.ChainID, string) (WalletOperationInfo, error) {
	return WalletOperationInfo{}, errors.New("bench: no chain switch")
}
func (benchWalletBridge) Cancel(context.Context) error          { return nil }
func (benchWalletBridge) ActiveOperation() *WalletOperationInfo { return nil }
