package app

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/turn"
	"accesslayer/internal/urlgate"
)

// protocol_lookup finds a protocol's official site in the pinned DefiLlama list
// (docs/design/contract-calls.md, section 3.4). It sends nothing: the list is embedded, so the
// name the model writes never leaves the app. Each site, its llms.txt and its GitHub
// organizations come back as [EXT_URL_N] handles that web_fetch_page may read in this turn.
const protocolLookupTool = "protocol_lookup"

const maxProtocolMatches = 6

var protocolSpec = turn.Spec{Reads: turn.ReadsNothing, Egress: turn.EgressNone}

var errProtocolUnknown = deniedError{code: "protocol_unknown",
	message: "No live Ethereum protocol of that name is in the pinned DefiLlama list. Try its plain name, such as Lido or Fluid."}

func (s *toolScope) protocolTool() turnTool {
	return turnTool{
		name: protocolLookupTool, spec: protocolSpec, api: s.api,
		description: "Find a DeFi protocol's official site in the app's pinned DefiLlama list. Returns [EXT_URL_N] handles for its site, its llms.txt and its GitHub organizations, which web_fetch_page can read. Read contract addresses only from these pages.",
		schema:      schema(`"name":{"type":"string","maxLength":40,"pattern":"^[A-Za-z0-9][A-Za-z0-9 .-]+$"}`, `"name"`),
		execute:     s.lookupProtocol,
	}
}

type protocolMatch struct {
	Name     string   `json:"name"`
	Category string   `json:"category,omitempty"`
	Site     string   `json:"site"`
	LLMsTxt  string   `json:"llms_txt,omitempty"`
	GitHub   []string `json:"github,omitempty"`
}

func (s *toolScope) lookupProtocol(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	var args struct{ Name string }
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	list, err := registry.Sites()
	if err != nil {
		return nil, err
	}
	found := registry.FindSites(list, args.Name, maxProtocolMatches)
	if len(found) == 0 {
		return nil, errProtocolUnknown
	}
	// Protocols of one team often share a site; each site gets one handle.
	handles := map[string]string{}
	link := func(raw string) (string, error) {
		if h, ok := handles[raw]; ok {
			return h, nil
		}
		h, err := s.discoverURL(ctx, raw)
		handles[raw] = h
		return h, err
	}
	out := make([]protocolMatch, 0, len(found))
	for _, site := range found {
		// Names and categories are DefiLlama's text, so they are web text.
		name, err := s.out.webText(ctx, site.Name)
		if err != nil {
			return nil, err
		}
		category, err := s.out.webText(ctx, site.Category)
		if err != nil {
			return nil, err
		}
		m := protocolMatch{Name: name, Category: category}
		if m.Site, err = link(site.URL.String()); err != nil {
			return nil, err
		}
		if m.Site == "" {
			continue
		}
		if m.LLMsTxt, err = link(site.URL.JoinPath("llms.txt").String()); err != nil {
			return nil, err
		}
		for _, org := range site.GitHub {
			h, err := link("https://github.com/" + org)
			if err != nil {
				return nil, err
			}
			if h != "" {
				m.GitHub = append(m.GitHub, h)
			}
		}
		out = append(out, m)
	}
	if len(out) == 0 {
		return nil, errProtocolUnknown
	}
	return json.Marshal(struct {
		Protocols []protocolMatch `json:"protocols"`
	}{out})
}

// sharedHosts are registrable domains where unrelated people publish under one domain. A
// link there counts as a protocol's site only on the exact host the pinned list names.
var sharedHosts = map[string]bool{
	"github.com": true, "github.io": true, "gitlab.com": true, "gitbook.io": true, "medium.com": true,
	"substack.com": true, "mirror.xyz": true, "notion.site": true, "notion.so": true, "x.com": true,
	"twitter.com": true, "t.me": true, "discord.gg": true, "discord.com": true, "youtube.com": true,
	"google.com": true, "linktr.ee": true, "vercel.app": true, "netlify.app": true, "pages.dev": true,
}

// userContentSites are pinned sites whose own host publishes pages of anyone: a profile or
// a project page there is not the protocol's. A link on them is never an official-site link.
var userContentSites = map[string]bool{
	"zora.co": true, "giveth.io": true, "juicebox.money": true, "binance.com": true, "coinbase.com": true,
}

// officialSiteLink reports whether target, a link found in a fetched page, is on the
// official site of a protocol in the pinned list (DA-66): an HTTPS URL whose registrable
// domain is the domain of a pinned site, or, on a shared host, whose host is a pinned site's
// host. A site of userContentSites never counts. Such a link may be read like a search
// result; a link to any other site may not (agent harness section 8.2).
func officialSiteLink(ctx context.Context, gate *urlgate.Gate, target string) bool {
	u, err := url.Parse(target)
	if err != nil || u.Scheme != "https" {
		return false
	}
	v, err := gate.Check(ctx, target)
	if err != nil || !v.Fetchable || v.Domain == "" || userContentSites[v.Domain] {
		return false
	}
	sites, err := registry.Sites()
	if err != nil {
		return false
	}
	for _, site := range sites {
		host := site.URL.Hostname()
		if host == v.Host {
			return true
		}
		if !sharedHosts[v.Domain] && (host == v.Domain || strings.HasSuffix(host, "."+v.Domain)) {
			return true
		}
	}
	return false
}
