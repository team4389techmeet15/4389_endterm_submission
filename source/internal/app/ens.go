package app

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"accesslayer/internal/chain/ens"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/execution"
	"accesslayer/internal/privacy/screen"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

// warnENSNotReverse marks a payment to an ENS name whose address does not name it back as
// its primary name. The user ticks it on the card before the wallet opens.
const warnENSNotReverse = "ens_not_reverse"

var ensWarningText = map[string]string{
	warnENSNotReverse: "This name's address does not name it back as its primary name. Check the address with the recipient.",
}

var (
	// ensCandidate finds text that may be a .eth name: labels of letters, marks, digits,
	// hyphens, underscores and emoji (symbols outside ASCII, skin-tone modifiers and the
	// zero-width joiner). maskENSNames checks the characters around it and the ENSIP-15
	// rule of ens.Normalize before it masks one.
	ensCandidate = regexp.MustCompile(`[\p{L}\p{M}\p{N}\p{So}\x{1F3FB}-\x{1F3FF}\x{200D}_-]+(?:\.[\p{L}\p{M}\p{N}\p{So}\x{1F3FB}-\x{1F3FF}\x{200D}_-]+)*\.(?i:eth)`)
)

// maskENSNames assigns handles in memory. StartTurn persists the new rows with the
// accepted turn, so abandoning a contact question retains none of its names.
func maskENSNames(convID, text string, saved []store.ENSName) (masked string, typed []string, added []store.ENSName, mentioned map[string]string) {
	handles := make(map[string]string, len(saved))
	for _, n := range saved {
		handles[n.Name] = n.Handle
	}
	mentioned = make(map[string]string)
	masked = replaceENSNames(screen.DefuseNameHandles(text), func(raw, name string) string {
		handle := handles[name]
		if handle == "" {
			handle = fmt.Sprintf("[NAME_%d]", len(handles)+1)
			handles[name] = handle
			added = append(added, store.ENSName{ConversationID: convID, Handle: handle, Name: name})
		}
		typed = append(typed, raw)
		mentioned[handle] = name
		return handle
	})
	return masked, typed, added, mentioned
}

func replaceENSNames(text string, replace func(raw, name string) string) string {
	var b strings.Builder
	pos := 0
	for _, m := range ensCandidate.FindAllStringIndex(text, -1) {
		start, end := m[0], m[1]
		if !ensBoundary(text, start, end) {
			continue
		}
		name, err := ens.Normalize(text[start:end])
		if err != nil {
			continue
		}
		b.WriteString(text[pos:start])
		b.WriteString(replace(text[start:end], name))
		pos = end
	}
	if pos == 0 {
		return text
	}
	b.WriteString(text[pos:])
	return b.String()
}

// ensBoundary rejects a candidate inside a longer token: a word, an email address, a URL
// path or a longer host name such as name.eth.limo. A mention such as @name.eth is a name,
// and so is a name that a sentence goes on after, as in "name.eth.Thanks".
//
// ENSIP-15 allows many characters that ensCandidate does not match, such as "$", "€", the
// dash variants and the ignored zero-width characters. A candidate preceded by one of them
// would be the tail of a longer name, so a name must follow whitespace, the start of the
// text or an opening bracket or quote that ENSIP-15 refuses. A candidate that fails the
// rule stays text, and no other name is resolved in its place.
func ensBoundary(text string, start, end int) bool {
	if start > 0 {
		r, size := utf8.DecodeLastRuneInString(text[:start])
		switch {
		case r == '@':
			// After a word, @ starts the domain of an email address.
			if before, _ := utf8.DecodeLastRuneInString(text[:start-size]); start > size && !unicode.IsSpace(before) && !strings.ContainsRune(ensOpeners, before) {
				return false
			}
		case !unicode.IsSpace(r) && !strings.ContainsRune(ensOpeners, r):
			return false
		}
	}
	if end < len(text) {
		r, size := utf8.DecodeRuneInString(text[end:])
		if !unicode.IsSpace(r) && !strings.ContainsRune(ensClosers, r) {
			return false
		}
		if r == '.' && end+size < len(text) {
			// A lower-case letter or a digit goes on a host name; an upper-case letter starts a sentence.
			if next, _ := utf8.DecodeRuneInString(text[end+size:]); unicode.IsLower(next) || unicode.IsDigit(next) {
				return false
			}
		}
	}
	return true
}

// ensOpeners may come right before a name, and ensClosers right after one. ENSIP-15
// refuses every opener, so none can be part of a longer name.
const (
	ensOpeners = "([{\"<“«"
	ensClosers = ".,;:!?)]}\">'’”»"
)

// nameHandle returns the [NAME_N] handle of a typed name in a conversation, so a record
// can hold the handle instead of the name.
func (a *API) nameHandle(ctx context.Context, convID, name string) (string, error) {
	names, err := a.store.ListENSNames(ctx, convID)
	if err != nil {
		return "", err
	}
	for _, n := range names {
		if n.Name == name {
			return n.Handle, nil
		}
	}
	return "", store.ErrNotFound
}

// knownENSName reports whether a [NAME_N] handle names an ENS name of the conversation. The
// reply screen calls it after the request that started the turn has returned, so it reads
// under the app's lifetime.
func (a *API) knownENSName(convID string) func(string) bool {
	return func(handle string) bool {
		_, err := a.store.LookupENSName(a.lifetime, convID, handle)
		return err == nil
	}
}

// nameBindings returns the turn's records of the conversation's [NAME_N] handles, each with
// its name. The names of screened, the turn's text, come first, then the others, newest
// first, up to maxNameBindingRecords. The turn stores the records, the screen shows each
// recorded handle as its name (revealText), and a reply of the turn keeps only recorded
// handles, so no reply shows a handle without its name.
func nameBindings(names []store.ENSName, screened string) []store.AliasBinding {
	names = slices.Clone(names)
	inText := map[string]bool{}
	for _, h := range vault.NameHandleRe.FindAllString(screened, -1) {
		inText[h] = true
	}
	// ListENSNames lists the oldest first.
	slices.Reverse(names)
	slices.SortStableFunc(names, func(x, y store.ENSName) int {
		switch {
		case inText[x.Handle] == inText[y.Handle]:
			return 0
		case inText[x.Handle]:
			return -1
		}
		return 1
	})
	if len(names) > maxNameBindingRecords {
		names = names[:maxNameBindingRecords]
	}
	out := make([]store.AliasBinding, len(names))
	for i, n := range names {
		out[i] = store.AliasBinding{Alias: n.Handle, Surface: n.Name}
	}
	return out
}

// nameRecord is a proposal recipient that the user named with an ENS name: the name, its
// handle in the text, the [ADDR_N] handle bound to the address it resolved to at the pinned
// head, and whether that address names it back.
type nameRecord struct {
	name, handle, addrHandle string
	address                  core.Address
	pointsBack               bool
}

// resolveName resolves a [NAME_N] handle on the network of profile when a tool runs (spec
// 10.3), through the pinned Universal Resolver (DA-50), and records the lookup
// (ens_lookups). An unknown handle, or a name with no resolver or no address, fails with
// name_not_found, an offchain name with ens_offchain_lookup, and a lookup the network does
// not answer with network_busy.
func (s *toolScope) resolveName(ctx context.Context, handle string, profile store.RPCProfile) (*nameRecord, error) {
	name, err := s.resolver().ResolveENSName(ctx, handle)
	if err != nil {
		return nil, failNameNotFound
	}
	rt, err := s.api.openChainAtProfile(ctx, profile.ChainID, &profile)
	if err != nil {
		return nil, err
	}
	defer rt.close()
	res, head, err := resolveENSHead(ctx, rt, name)
	switch {
	case errors.Is(err, ens.ErrOffchainLookup):
		return nil, failNameOffchain
	case errors.Is(err, ens.ErrNoAddress), errors.Is(err, ens.ErrNoResolver), errors.Is(err, ens.ErrInvalidName):
		return nil, failNameNotFound
	case errors.Is(err, ens.ErrNoENS):
		return nil, failNoENS
	case err != nil:
		logCause("ens lookup", err)
		return nil, nameLookupBusy
	}
	if err := s.api.store.SaveENSLookup(ctx, store.ENSLookup{
		ConversationID: s.privacy.ConversationID(), TurnSeq: s.seq, Name: name, Address: res.Address,
		ChainID: uint64(profile.ChainID), BlockNumber: head.Number, PointsBack: res.PointsBack, ResolvedAtMs: s.api.clock().UnixMilli(),
	}); err != nil {
		return nil, err
	}
	return &nameRecord{name: name, handle: handle, address: res.Address, pointsBack: res.PointsBack}, nil
}

// resolveNameRecipient resolves a [NAME_N] recipient (resolveName), binds its address to a
// trusted [ADDR_N] handle, and returns that handle and the name record. When a proposal's
// recipient name fails to resolve or requires offchain lookup, drafts are disabled for the
// rest of the turn so the model cannot fall back to paying another address from the prompt.
func (s *toolScope) resolveNameRecipient(ctx context.Context, handle string, profile store.RPCProfile) (string, *nameRecord, error) {
	rec, err := s.resolveName(ctx, handle, profile)
	if err != nil {
		var tf toolFailure
		if errors.As(err, &tf) && (tf.code == failNameNotFound.code || tf.code == failNameOffchain.code || tf.code == failNoENS.code) {
			return "", nil, tf.disablingDrafts()
		}
		return "", nil, err
	}
	if rec.addrHandle, err = s.bindNameAddress(ctx, rec.address); err != nil {
		return "", nil, err
	}
	return rec.addrHandle, rec, nil
}

// bindNameAddress returns the trusted handle of addr: its existing trusted handle, or a new
// [ADDR_N] promoted from the external handle that the screen gives the address.
func (s *toolScope) bindNameAddress(ctx context.Context, addr core.Address) (string, error) {
	for _, e := range s.privacy.Snapshot().Entries {
		if e.TrustClass != vault.TrustTrusted {
			continue
		}
		if a, err := e.Address(); err == nil && a == addr {
			return e.Handle, nil
		}
	}
	res, err := s.privacy.ScreenWebText(ctx, s.seq, addr.Checksum())
	if err != nil {
		return "", err
	}
	if len(res.ExternalHandles) != 1 {
		return "", turn.RecoverableError{Code: "ens_bad_address", DisableProposals: true, Data: "This name points to a contract address that cannot receive a payment here."}
	}
	ref, err := s.privacy.PromoteExternal(ctx, res.ExternalHandles[0], vault.UIPromotion{Reason: "user-typed ENS name", TargetKind: vault.KindAddress, TurnSeq: s.seq})
	if err != nil {
		return "", err
	}
	e, err := s.privacy.ResolveTrusted(ref)
	if err != nil {
		return "", err
	}
	return e.Handle, nil
}

// annotateName records the name on a payment to its address. The name's address counts as
// a typed address that no contact vouches for, so the proposal is never exact, and a name
// that does not point back gets the warning the user must tick.
func annotateName(p *admittedPayment, rec *nameRecord) {
	if rec == nil {
		return
	}
	p.ENSName, p.NameHandle, p.NameAddress, p.NamePointsBack = rec.name, rec.handle, rec.addrHandle, rec.pointsBack
	if p.Payment == nil || p.Payment.To != rec.address {
		return
	}
	p.Proposal.Name = rec.name
	if !rec.pointsBack && !slices.Contains(p.Proposal.Warnings, warnENSNotReverse) {
		p.Proposal.Warnings = append(p.Proposal.Warnings, warnENSNotReverse)
	}
	if p.Proposal.Tier == "exact" {
		p.Proposal.Tier = "reviewed"
	}
	p.LocalExact = false
}

// resolveENSAt resolves a name through the pinned Universal Resolver in one read pass of rt.
func resolveENSAt(ctx context.Context, rt *chainRuntime, name string) (ens.Result, error) {
	res, _, err := resolveENSHead(ctx, rt, name)
	return res, err
}

// resolveENSHead is resolveENSAt that also returns the head the pass read.
func resolveENSHead(ctx context.Context, rt *chainRuntime, name string) (ens.Result, read.Head, error) {
	protocols, err := registry.LoadProtocols(rt.registry.ChainID)
	if err != nil {
		return ens.Result{}, read.Head{}, ens.ErrNoResolver
	}
	var res ens.Result
	head, err := rt.reader.RunPass(ctx, func(ctx context.Context, pass *read.ReadPass) error {
		var err error
		res, err = ens.Resolve(ctx, nameLookupCaller{pass}, protocols.ENSUniversalResolver, name)
		return err
	})
	return res, head, err
}

// nameLookupCaller marks each resolver call as a request that carries the typed name, so
// the record says which RPC requests sent it. The pass's head reads stay unmarked.
type nameLookupCaller struct{ pass *read.ReadPass }

func (c nameLookupCaller) CallContract(ctx context.Context, to core.Address, data []byte) ([]byte, error) {
	return c.pass.CallContract(egress.WithNameLookup(ctx), to, data)
}

// ensResolverFor resolves a name again at dispatch. A name that no longer resolves counts
// as a changed review.
func ensResolverFor(rt *chainRuntime) func(context.Context, string) (core.Address, error) {
	return func(ctx context.Context, name string) (core.Address, error) {
		res, err := resolveENSAt(ctx, rt, name)
		if errors.Is(err, ens.ErrNoAddress) || errors.Is(err, ens.ErrOffchainLookup) || errors.Is(err, ens.ErrNoResolver) || errors.Is(err, ens.ErrInvalidName) ||
			errors.Is(err, ens.ErrNoENS) {
			return core.Address{}, execution.ErrReviewChanged
		}
		return res.Address, err
	}
}
