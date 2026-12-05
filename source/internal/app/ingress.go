package app

import (
	"context"
	"strings"

	"accesslayer/internal/core"
	"accesslayer/internal/privacy/screen"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/privacy/vault"
)

// IngressTurn is the output of Stage 1, privacy ingress, for one user turn.
type IngressTurn struct {
	// ScreenedText is the only form of the user's text that storage and models receive.
	ScreenedText string
	// Spans locates every handle and marker of ScreenedText in the raw input.
	Spans []screen.ScreenedSpan
	// Inventory describes the entities behind the handles. It stays in Go.
	Inventory EntityInventory
}

// ContactMatch is a saved contact that an entity matches.
type ContactMatch struct {
	ID      string
	Label   string
	Address core.Address
	Source  string
}

// AddressEntity describes an address handle such as [ADDR_N] or [MY_WALLET].
type AddressEntity struct {
	Handle  string
	Address core.Address
	Trust   vault.TrustClass
	IsOwn   bool
	// Contacts are saved contacts with exactly this address.
	Contacts []ContactMatch
	// Lookalikes are saved contacts whose address only resembles this one.
	Lookalikes []ContactMatch
}

// AliasEntity describes an unbound name or PII alias such as [PERSON_N].
type AliasEntity struct {
	Handle  string
	Kind    vault.Kind
	Surface string
	Norm    string
	// Exact are saved contacts whose label equals the mention. Only an exact, unique match
	// may bind a recipient.
	Exact []ContactMatch
	// Prefix are saved contacts whose label starts or ends a longer name that contains the
	// mention, such as "Alice" and "Alice Smith". They are for display and clarification
	// only and never bind a recipient.
	Prefix []ContactMatch
	// OwnAccounts are the user's own accounts with this label. The app has no labelled own
	// accounts yet, so this is always empty.
	OwnAccounts []string
}

// matches counts the saved contacts the mention names. One label equal to the mention and
// another that starts with its words, such as "Bob" and "Bob Smith" for "Bob", count as
// two, so neither binds. Otherwise only the exact matches count.
func (e AliasEntity) matches() int {
	longer := 0
	for _, c := range e.Prefix {
		if strings.HasPrefix(vault.NormalizeAlias(c.Label), e.Norm+" ") {
			longer++
		}
	}
	if len(e.Exact)+longer > 1 {
		return len(e.Exact) + longer
	}
	return len(e.Exact)
}

// candidates are the saved contacts whose label equals the mention or shares its leading
// words: the contacts a user's answer in Go may bind the mention to.
func (e AliasEntity) candidates() []ContactMatch {
	return append(append([]ContactMatch(nil), e.Exact...), e.Prefix...)
}

// EntityInventory is the read-only local view of the entities in a screened text. Building
// it reads the vault and the contacts table and writes nothing.
type EntityInventory struct {
	Addresses map[string]AddressEntity
	Aliases   map[string]AliasEntity
	// Identifiers are [ACCOUNT_N] and [ORDER_N] handles, which never stand for an amount.
	Identifiers []string
}

func (a *API) buildInventory(ctx context.Context, privacy *thread.Coordinator, screened string) (EntityInventory, error) {
	inv := EntityInventory{Addresses: map[string]AddressEntity{}, Aliases: map[string]AliasEntity{}}
	saved, err := a.store.ListContacts(ctx)
	if err != nil {
		return inv, err
	}
	contacts := make([]ContactMatch, 0, len(saved))
	for _, c := range saved {
		addr, err := core.ParseAddress(c.Address)
		if err != nil {
			continue
		}
		contacts = append(contacts, ContactMatch{ID: c.ID, Label: c.Label, Address: addr, Source: c.Source})
	}
	keys := make([]string, len(contacts))
	for i, c := range contacts {
		keys[i] = vault.NormalizeAlias(c.Label)
	}
	for _, h := range vault.AddressHandleRe.FindAllString(screened, -1) {
		if _, done := inv.Addresses[h]; done {
			continue
		}
		var e vault.Entry
		if ref, ok := privacy.LookupTrustedHandle(h); ok {
			if e, err = privacy.ResolveTrusted(ref); err != nil {
				continue
			}
		} else if ref, ok := privacy.LookupExternalHandle(h); ok {
			if e, err = privacy.ResolveExternal(ref); err != nil {
				continue
			}
		} else {
			continue
		}
		addr, err := e.Address()
		if err != nil {
			continue
		}
		ent := AddressEntity{Handle: h, Address: addr, Trust: e.TrustClass, IsOwn: e.Kind == vault.KindWallet}
		for _, c := range contacts {
			switch {
			case c.Address == addr:
				ent.Contacts = append(ent.Contacts, c)
			case vault.IsLookalikeAddress(addr, c.Address):
				ent.Lookalikes = append(ent.Lookalikes, c)
			}
		}
		inv.Addresses[h] = ent
	}
	for _, h := range screen.AliasHandles(screened) {
		e, ok := privacy.LookupAlias(h)
		if !ok {
			continue
		}
		if e.Kind == vault.KindAccountID || e.Kind == vault.KindOrderID {
			inv.Identifiers = append(inv.Identifiers, h)
			continue
		}
		if !e.Kind.Names() {
			continue
		}
		ent := AliasEntity{Handle: h, Kind: e.Kind, Surface: e.DisplayLabel, Norm: e.CanonicalValue}
		for i, c := range contacts {
			switch {
			case keys[i] == e.CanonicalValue:
				ent.Exact = append(ent.Exact, c)
			case e.CanonicalValue != "" && (strings.HasPrefix(keys[i], e.CanonicalValue+" ") || strings.HasPrefix(e.CanonicalValue, keys[i]+" ")):
				ent.Prefix = append(ent.Prefix, c)
			}
		}
		inv.Aliases[h] = ent
	}
	return inv, nil
}
