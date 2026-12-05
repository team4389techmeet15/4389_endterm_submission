package app

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"accesslayer/internal/privacy/vault"
)

// ContextProvider adds one read-only section to the [Environment] block of each later turn.
// Its method set holds standard-library types only, so a module can satisfy it without
// importing internal/app or internal/turn. Go treats the section as untrusted text.
//
// A section must hold no private value. Go drops a section in which it finds one that it
// cannot replace with a handle: an ENS name, or an amount when the mode hides amounts.
// ctx ends after contextProviderTimeout, and a section that comes later is dropped.
type ContextProvider interface {
	ContextSection(ctx context.Context, conversationID string) (string, error)
}

// maxContextSectionBytes bounds one provider section, before and after screening. A longer
// section is left out whole.
const maxContextSectionBytes = 512

// contextProviderTimeout bounds one provider call, which runs in SendChat while the
// conversation's turn slot is held.
const contextProviderTimeout = time.Second

// contextLabelRe is the shape of a section label: lowercase words.
var contextLabelRe = regexp.MustCompile(`^[a-z](?:[a-z ]{0,22}[a-z])?$`)

// environmentLabels are the labels of the block's fixed lines.
var environmentLabels = map[string]bool{"date": true, "network": true, "wallet": true, "drafts": true, "explain only": true, "flags": true, "documents": true, "pages": true, "preferences": true, "contact_assets": true}

var errContextProvider = errors.New("app: a context provider needs a provider and a new lowercase label")

type contextSource struct {
	label    string
	provider ContextProvider
}

// RegisterContextProvider adds p's section, under label, to the [Environment] block of every
// later turn, after the fixed lines and the sections registered before it. It is a package
// function so that *API exports only the IPC methods of api_methods.golden (DA-03).
func RegisterContextProvider(a *API, label string, p ContextProvider) error {
	if a == nil || p == nil || !contextLabelRe.MatchString(label) || environmentLabels[label] {
		return errContextProvider
	}
	a.contextMu.Lock()
	defer a.contextMu.Unlock()
	for _, s := range a.contextSources {
		if s.label == label {
			return errContextProvider
		}
	}
	a.contextSources = append(a.contextSources, contextSource{label: label, provider: p})
	return nil
}

// environment builds the turn's [Environment] block from what catalog and loadDialog
// loaded and the conversation's Explain only switch. The turn stores it and sends it after
// the screened user text, so no screen defuses it. The fixed lines hold handles, plain
// symbols, draft references and draft amounts, never a time of day, place, address, URL or
// name. A draft amount is exact digits for a local model and an [AMT_N] handle for a hosted
// one (spec 7.2).
func (s *toolScope) environment(ctx context.Context, conversationID string) string {
	now := s.api.clock()
	network := "not configured"
	if s.rpcProfile.ID != "" {
		network = s.rpcProfile.ChainID.Name() + "; assets: " + strings.Join(s.assets, ", ")
	}
	wallet := "none"
	if s.hasWallet {
		wallet = vault.MyWalletHandle
		if s.privacy != nil && s.privacy.WalletChanged() {
			wallet += " (the user switched to another account since the last message: earlier results in this chat were for the previous account, so read again and never compare them as one account's history)"
		}
	}
	drafts := "none"
	if len(s.drafts) > 0 {
		drafts = strings.Join(s.drafts, "; ")
	}
	explainOnly := "off"
	if s.explainOnly {
		explainOnly = "on"
	}
	lines := []string{
		vault.EnvironmentMarker,
		s.out.dateLine(now),
		"network: " + network,
		"wallet: " + wallet,
		"drafts: " + drafts,
		"explain only: " + explainOnly,
		conversationFlagsLine(s.convPrivate, s.convUntrusted),
	}
	// Call drafts that reached dispatch and their chain state.
	if len(s.recent) > 0 {
		lines = append(lines, "recent actions: "+strings.Join(s.recent, "; "))
	}
	// Attached documents by number, kind and state; the model reads one with read_document.
	if docs := s.documentsLine(conversationID); docs != "" {
		lines = append(lines, "documents: "+docs)
	}
	if s.webTools {
		// Page handles only, no page text: a turn that reads no page stays untainted.
		pages := "none"
		if handles := s.pageHandles(ctx, conversationID); len(handles) > 0 {
			pages = strings.Join(handles, ", ")
		}
		lines = append(lines, "pages: "+pages)
	}
	if prefs, err := s.api.store.GetPreferences(ctx); err != nil {
		logCause("memory preferences", err)
	} else if line := preferencesLine(prefs); line != "" {
		lines = append(lines, line)
	}
	if line := s.contactAssetsLine(ctx); line != "" {
		lines = append(lines, line)
	}
	if line := s.amountAssetsLine(); line != "" {
		lines = append(lines, line)
	}
	if line := s.listedContractsLine(); line != "" {
		lines = append(lines, line)
	}
	if line := s.savedNotesLine(ctx); line != "" {
		lines = append(lines, line)
	}
	s.api.contextMu.Lock()
	sources := slices.Clone(s.api.contextSources)
	s.api.contextMu.Unlock()
	for _, src := range sources {
		if section, ok := s.contextSection(ctx, conversationID, src.provider); ok {
			lines = append(lines, src.label+": "+section)
		}
	}
	return strings.Join(lines, "\n")
}

// conversationFlagsLine renders the fixed [Environment] flags line from sticky conversation
// state.
func conversationFlagsLine(convPrivate, convUntrusted bool) string {
	switch {
	case convPrivate && convUntrusted:
		return "flags: private, untrusted"
	case convPrivate:
		return "flags: private"
	case convUntrusted:
		return "flags: untrusted"
	default:
		return "flags: none"
	}
}

// utcOffset names the clock's offset from UTC, such as UTC+05:30, without a zone name.
func utcOffset(t time.Time) string {
	_, off := t.Zone()
	sign := '+'
	if off < 0 {
		sign, off = '-', -off
	}
	return fmt.Sprintf("UTC%c%02d:%02d", sign, off/3600, off%3600/60)
}

// contextSection is one provider's section on one line, screened as private untrusted
// text: forged handles and reserved markers are defused, raw values become external
// handles, and the detector runs when it is on. A provider error or timeout, a failed
// screen, a section over maxContextSectionBytes, or a private value the screen leaves in
// place leaves the section out.
func (s *toolScope) contextSection(ctx context.Context, conversationID string, p ContextProvider) (string, bool) {
	pctx, cancel := context.WithTimeout(ctx, contextProviderTimeout)
	raw, err := p.ContextSection(pctx, conversationID)
	late := pctx.Err() != nil
	cancel()
	if err != nil || late || len(raw) > maxContextSectionBytes {
		return "", false
	}
	// One line of plain spaces, so a section cannot start a line that reads as a fixed line.
	// It happens before the screen: nothing after the screen may re-create a marker or a
	// handle, as turning a no-break space into a space would.
	text := strings.Join(strings.Fields(raw), " ")
	if text == "" {
		return "", false
	}
	res, err := s.privacy.ScreenPrivateExternalText(ctx, s.seq, text, nil)
	if err != nil || res.Text == "" || len(res.Text) > maxContextSectionBytes || s.holdsUnmaskedValue(res.Text) {
		return "", false
	}
	return res.Text, true
}

// holdsUnmaskedValue reports a private value that the external screen does not put behind
// a handle: an ENS name, or an amount when the mode hides amounts from the model.
func (s *toolScope) holdsUnmaskedValue(text string) bool {
	found := false
	replaceENSNames(text, func(raw, _ string) string {
		found = true
		return raw
	})
	return found || s.out.hidesAmountIn(text)
}
