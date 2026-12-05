package registry

import (
	_ "embed"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"sync"
)

// The record script (scripts/record-protocol-sites.py) writes the site list from DefiLlama's
// protocol list: the live Ethereum protocols with an HTTPS site.
//
//go:embed sites/protocols.json
var siteList []byte

// Site is a protocol and its official site, as DefiLlama lists it.
type Site struct {
	Slug     string
	Name     string
	Category string
	// URL is the site's root, such as https://fluid.io/.
	URL    *url.URL
	GitHub []string
}

type siteFile struct {
	Source     string `json:"source"`
	RecordedAt string `json:"recorded_at"`
	Protocols  []struct {
		Slug     string   `json:"slug"`
		Name     string   `json:"name"`
		Category string   `json:"category"`
		Site     string   `json:"site"`
		GitHub   []string `json:"github"`
	} `json:"protocols"`
}

var (
	siteSlugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	siteOrgRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}$`)
	siteHostRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)

	sitesOnce sync.Once
	sites     []Site
	sitesErr  error
)

// Sites returns the embedded site list.
func Sites() ([]Site, error) {
	sitesOnce.Do(func() { sites, sitesErr = parseSites(siteList) })
	return sites, sitesErr
}

func parseSites(data []byte) ([]Site, error) {
	var file siteFile
	if err := decodeStrict(data, &file); err != nil {
		return nil, fmt.Errorf("registry: site list: %w", err)
	}
	if len(file.Protocols) == 0 {
		return nil, errors.New("registry: site list is empty")
	}
	out := make([]Site, 0, len(file.Protocols))
	seen := make(map[string]bool, len(file.Protocols))
	for _, p := range file.Protocols {
		if !siteSlugRe.MatchString(p.Slug) || seen[p.Slug] {
			return nil, fmt.Errorf("registry: site list: bad or repeated slug %q", p.Slug)
		}
		seen[p.Slug] = true
		if p.Name == "" || len(p.Name) > 80 || len(p.Category) > 40 {
			return nil, fmt.Errorf("registry: site list: bad name or category of %s", p.Slug)
		}
		u, err := url.Parse(p.Site)
		if err != nil || u.Scheme != "https" || u.Path != "/" || u.RawQuery != "" || u.Fragment != "" ||
			u.User != nil || u.Port() != "" || !siteHostRe.MatchString(u.Host) {
			return nil, fmt.Errorf("registry: site list: %s has a site that is not https://host/", p.Slug)
		}
		for _, org := range p.GitHub {
			if !siteOrgRe.MatchString(org) {
				return nil, fmt.Errorf("registry: site list: %s has a bad GitHub organization %q", p.Slug, org)
			}
		}
		out = append(out, Site{Slug: p.Slug, Name: p.Name, Category: p.Category, URL: u, GitHub: p.GitHub})
	}
	return out, nil
}

// FindSites returns up to limit protocols whose slug or name is name, or starts with name as
// a whole word ("fluid" finds Fluid DEX and Fluid Lending, not FluidTokens). Exact matches
// come first.
func FindSites(list []Site, name string, limit int) []Site {
	key := siteKey(name)
	if key == "" {
		return nil
	}
	var exact, prefix []Site
	for _, s := range list {
		slug, title := siteKey(s.Slug), siteKey(s.Name)
		switch {
		case slug == key || title == key:
			exact = append(exact, s)
		case strings.HasPrefix(slug, key+" ") || strings.HasPrefix(title, key+" "):
			prefix = append(prefix, s)
		}
	}
	out := append(exact, prefix...)
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// siteKey lowercases s and turns every run of characters that are not letters or digits into
// one space.
func siteKey(s string) string {
	var b strings.Builder
	space := false
	for _, r := range strings.ToLower(s) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			if space && b.Len() > 0 {
				b.WriteByte(' ')
			}
			b.WriteRune(r)
			space = false
			continue
		}
		space = true
	}
	return b.String()
}
