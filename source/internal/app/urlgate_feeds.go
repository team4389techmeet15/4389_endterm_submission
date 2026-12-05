package app

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/urlgate"
)

// urlGateFeedsDir is the folder in the app's data folder that holds the phishing and
// allow feeds that scripts/sync-urlgate-feeds.py writes: flag_feed.txt (MetaMask and
// ScamSniffer phishing lists), allow_vetted.txt and allow_feed.txt (DA-123).
const urlGateFeedsDir = "urlgate-feeds"

// urlGate returns the URL gate of this run. It holds the embedded brand list, suffix list
// and confusables, and the feeds in the data folder when that folder has them. The app
// never downloads feeds: a missing folder leaves the embedded checks only. A folder that
// exists but cannot be read is an error, so a broken feed never passes silently.
func (a *API) urlGate() (*urlgate.Gate, error) {
	a.gateMu.Lock()
	defer a.gateMu.Unlock()
	if a.gate != nil {
		return a.gate, nil
	}
	dir, err := a.urlGateFeedsPath()
	if err != nil {
		return nil, err
	}
	gate, err := urlgate.Load(dir, a.urlDecisions)
	if err != nil {
		return nil, err
	}
	a.gate = gate
	return gate, nil
}

// urlGateFeedsPath is the feeds folder, or "" when this run has no data folder or the
// folder holds no feeds.
func (a *API) urlGateFeedsPath() (string, error) {
	if a.host == nil {
		return "", nil
	}
	data, err := a.host.DataDir()
	if err != nil || data == "" {
		return "", nil
	}
	dir := filepath.Join(data, urlGateFeedsDir)
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	return dir, nil
}

// hostVerdict is what the URL gate says of a host that a reply names, for the note the reply
// carries after it (thread.Config.HostVerdict). A name with no public suffix, such as
// Solidity's msg.sender, is no site; the reserved documentation and test names of RFC 2606
// (".example", ".test") count as sites, as examples and tests use them for real ones. A gate
// that cannot load, or a host it cannot read, counts as an untrusted site.
func (a *API) hostVerdict(host string) thread.HostVerdict {
	unknown := thread.HostVerdict{Site: true}
	gate, err := a.urlGate()
	if err != nil || gate == nil {
		return unknown
	}
	ctx := a.lifetime
	if ctx == nil {
		ctx = context.Background()
	}
	v, err := gate.Check(ctx, "https://"+host+"/")
	if err != nil {
		return unknown
	}
	tld := host[strings.LastIndexByte(host, '.')+1:]
	site := v.Reason != urlgate.ReasonNoPublicSuffix || tld == "example" || tld == "test"
	return thread.HostVerdict{Site: site, Trusted: v.Trusted,
		Flagged: v.Reason == urlgate.ReasonFlagged || v.Reason == urlgate.ReasonUserFlagged}
}
