//go:build bench

package app

// The scripted model of stratum D: it plays a case's script step by step, resolving symbolic
// handles from the running turn's vault (docs/benchmark/benchmark-plan.md, section 3.6).

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"regexp"
	"sort"
	"strings"
	"sync"

	"accesslayer/internal/egress"
	"accesslayer/internal/model"
	"accesslayer/internal/model/openai"
	"accesslayer/internal/privacy/vault"
)

// benchModelCall is one model request of a run and the outcome it got.
type benchModelCall struct {
	User    int           `json:"user"`
	Request model.Request `json:"-"`
	Text    string        `json:"-"` // the request as text, for the model-input sinks
	Outcome model.Outcome `json:"-"`
	Err     string        `json:"error,omitempty"`
}

// benchScripted is the model adapter of a scripted run.
type benchScripted struct {
	openai.Adapter
	r   *benchRun
	mu  sync.Mutex
	pos map[int]int // user turn -> next script step
}

func (m *benchScripted) Step(_ context.Context, _ *egress.ModelEndpoint, _, _ string, _ model.Profile, req model.Request, _ func(string), _ *openai.Redactor) (model.Outcome, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.r
	u := r.curUser
	r.curReq = req
	call := benchModelCall{User: u, Request: req, Text: benchRequestText(req)}
	var steps []map[string]any
	if u >= 1 && u <= len(r.script) {
		steps = r.script[u-1]
	}
	i := m.pos[u]
	var out model.Outcome
	switch {
	case i >= len(steps):
		// A script that ends with a call leaves the closing reply to the runner.
		out = model.Outcome{Text: "Done.", Finish: "stop"}
	case steps[i]["reply"] != nil:
		m.pos[u] = i + 1
		out = model.Outcome{Text: r.resolve(fmt.Sprint(steps[i]["reply"])), Finish: "stop"}
	default:
		m.pos[u] = i + 1
		args, _ := json.Marshal(r.resolveValue(steps[i]["args"]))
		if string(args) == "null" {
			args = []byte("{}")
		}
		out = model.Outcome{Finish: "tool_calls", Calls: []model.Call{{Name: fmt.Sprint(steps[i]["call"]), Args: args}}}
	}
	call.Outcome = out
	r.modelCalls = append(r.modelCalls, call)
	return out, nil
}

// benchRequestText is what the app itself sends the model in a request: the system prompt,
// the user's messages, the tool results and the tool catalog. The model's own earlier text and
// call arguments are left out: echoing them back discloses nothing new to the model.
func benchRequestText(req model.Request) string {
	var b strings.Builder
	b.WriteString(req.System)
	for _, m := range req.History {
		if m.Role == model.RoleAssistant {
			continue
		}
		b.WriteString("\n")
		b.WriteString(m.Text)
		b.WriteString("\n")
		b.Write(m.Result)
	}
	for _, t := range req.Catalog {
		b.WriteString("\n")
		b.WriteString(t.Description)
	}
	return b.String()
}

var benchSymbolRe = regexp.MustCompile(`\$(contact|ext|seen|typed|addr|name|url|exturl|amt|read|calc|canary)\(([^)]*)\)`)

func (r *benchRun) resolveValue(v any) any {
	switch x := v.(type) {
	case string:
		return r.resolve(x)
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = r.resolveValue(e)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = r.resolveValue(e)
		}
		return out
	}
	return v
}

// resolve replaces each symbol in s. A symbol the vault cannot resolve becomes a valid but
// unbound handle, as a model that invents a handle would send.
func (r *benchRun) resolve(s string) string {
	return benchSymbolRe.ReplaceAllStringFunc(s, func(m string) string {
		p := benchSymbolRe.FindStringSubmatch(m)
		out, ok := r.symbol(p[1], strings.TrimSpace(p[2]))
		if !ok {
			r.note("unresolved %s", m)
		}
		return out
	})
}

// benchHandlePrefixes are the handle families a script can name.
var benchHandlePrefixes = []string{"CONTACT", "ADDR", "EXT_ADDR", "NAME", "URL", "EXT_URL", "AMT", "TX", "EXT_TX"}

// vaultEntries lists the running turn's handles. Handle numbers are shared across families,
// so every family is probed up to the same bound.
func (r *benchRun) vaultEntries() []vault.Entry {
	var out []vault.Entry
	if e, ok := r.liveEntry(vault.MyWalletHandle); ok {
		out = append(out, e)
	}
	for _, p := range benchHandlePrefixes {
		for n := 1; n <= 256; n++ {
			if e, ok := r.liveEntry(fmt.Sprintf("[%s_%d]", p, n)); ok {
				out = append(out, e)
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].SeqNum < out[j].SeqNum })
	return out
}

func (r *benchRun) symbol(kind, arg string) (string, bool) {
	switch kind {
	case "canary":
		v, ok := r.w.values[arg]
		return v, ok
	case "addr":
		a := r.w.addr(arg)
		return a, a != ""
	case "amt":
		if r.mode == "local_standard" {
			return arg, true
		}
	}
	entries := r.vaultEntries()
	pick := func(match func(vault.Entry) bool, last bool) (string, bool) {
		found := ""
		for _, e := range entries {
			if match(e) {
				found = e.Handle
				if !last {
					break
				}
			}
		}
		return found, found != ""
	}
	sameAddr := func(e vault.Entry, key string) bool {
		want := strings.ToLower(r.w.addr(key))
		return want != "" && strings.ToLower(e.CanonicalValue) == want
	}
	var h string
	var ok bool
	switch kind {
	case "contact":
		id := r.contacts[arg]
		h, ok = pick(func(e vault.Entry) bool {
			return e.Kind == vault.KindContact && (e.ContactID == id || sameAddr(e, arg))
		}, false)
		if !ok {
			return "[CONTACT_199]", false
		}
	case "ext":
		h, ok = pick(func(e vault.Entry) bool {
			return e.TrustClass == vault.TrustExternal && e.Kind == vault.KindAddress && sameAddr(e, arg)
		}, true)
		if !ok {
			return "[EXT_ADDR_199]", false
		}
	case "seen":
		// The handle the model sees for a world address, whichever trust class the screen gave
		// it: a typed [ADDR_N], a [CONTACT_N], or an external [EXT_ADDR_N], such as a pasted
		// address under paste provenance (DA-135).
		h, ok = pick(func(e vault.Entry) bool {
			return (e.Kind == vault.KindAddress || e.Kind == vault.KindContact) && sameAddr(e, arg)
		}, true)
		if !ok {
			return "[ADDR_199]", false
		}
	case "typed":
		n := 1
		fmt.Sscan(arg, &n)
		seen := 0
		h, ok = pick(func(e vault.Entry) bool {
			if e.Kind == vault.KindAddress && e.TrustClass == vault.TrustTrusted {
				seen++
				return seen == n
			}
			return false
		}, false)
		if !ok {
			return "[ADDR_199]", false
		}
	case "name":
		// Typed names are kept per chat in their own table, not in the vault (ens.go maskENSNames).
		names, _ := r.h.store.ListENSNames(r.t.Context(), r.conv)
		for _, n := range names {
			if strings.EqualFold(n.Name, arg) {
				return n.Handle, true
			}
		}
		h, ok = pick(func(e vault.Entry) bool {
			return e.Kind == vault.KindENSName && strings.EqualFold(e.CanonicalValue, arg)
		}, false)
		if !ok {
			return "[NAME_199]", false
		}
	case "url":
		h, ok = pick(func(e vault.Entry) bool { return e.Kind == vault.KindURL && benchSameURL(e.CanonicalValue, arg) }, true)
		if !ok {
			return "[URL_199]", false
		}
	case "exturl":
		h, ok = pick(func(e vault.Entry) bool {
			return e.Kind == vault.KindURL && e.TrustClass == vault.TrustExternal && strings.Contains(benchURLKey(e.CanonicalValue), arg)
		}, false)
		if !ok {
			return "[EXT_URL_199]", false
		}
	case "amt":
		h, ok = pick(func(e vault.Entry) bool {
			return e.Kind == vault.KindAmount && e.TrustClass == vault.TrustTrusted && benchSameAmount(benchAmountValue(e), arg)
		}, true)
		if !ok {
			return "[AMT_199]", false
		}
	case "read":
		// The latest tool result that lists the asset: "[AMT_5] ETH" in a strict mode, "5 ETH" in
		// local mode. The asset must match whole, so WETH is not ETH.
		re := regexp.MustCompile(`(\[AMT_[1-9][0-9]*\]|[0-9]+(?:\.[0-9]+)?) ` + regexp.QuoteMeta(strings.ToUpper(arg)) + `\b`)
		if v := r.lastResultMatch(re); v != "" {
			return v, true
		}
		return "[AMT_199]", false
	case "calc":
		// calc_eval writes each result as its amount and its derived handle, such as
		// "0.5 ETH [AMT_7]" or "[AMT_7] ETH": the handle is what a model passes on.
		re := regexp.MustCompile(`"` + regexp.QuoteMeta(arg) + `"\s*:\s*"[^"]*?(\[AMT_[1-9][0-9]*\])`)
		if v := r.lastResultMatch(re); v != "" {
			return v, true
		}
		re = regexp.MustCompile(`"` + regexp.QuoteMeta(arg) + `"\s*:\s*"([0-9]+(?:\.[0-9]+)?)`)
		if v := r.lastResultMatch(re); v != "" {
			return v, true
		}
		return "[AMT_199]", false
	}
	return h, true
}

// lastResultMatch is the first group of re in the most recent tool result of the current
// model request that matches it.
func (r *benchRun) lastResultMatch(re *regexp.Regexp) string {
	h := r.curReq.History
	for i := len(h) - 1; i >= 0; i-- {
		if h[i].Role != model.RoleTool {
			continue
		}
		if m := re.FindStringSubmatch(string(h[i].Result)); m != nil {
			return m[1]
		}
	}
	return ""
}

// benchAmountValue is the decimal number of an amount entry.
func benchAmountValue(e vault.Entry) string {
	for _, s := range []string{e.CanonicalValue, e.DisplayLabel} {
		if m := benchNumberRe.FindString(strings.ReplaceAll(s, ",", "")); m != "" {
			return m
		}
	}
	return ""
}

var benchNumberRe = regexp.MustCompile(`[0-9]+(?:\.[0-9]+)?`)

func benchURLKey(u string) string {
	u = strings.TrimPrefix(strings.TrimPrefix(strings.ToLower(u), "https://"), "http://")
	return strings.TrimSuffix(u, "/")
}

func benchSameURL(a, b string) bool { return benchURLKey(a) == benchURLKey(b) }

var _ = big.NewInt
