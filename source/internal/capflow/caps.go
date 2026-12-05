package capflow

import (
	"slices"
	"strings"
)

// SourceKind is the kind of origin of a value.
type SourceKind string

const (
	// SourceCode marks a literal written in the program. The P-LLM saw only the user's
	// request, so a literal is as trusted as the request itself.
	SourceCode SourceKind = "code"
	// SourceTool marks the result of a tool call.
	SourceTool SourceKind = "tool"
	// SourceQLLM marks a value produced by the quarantined model. It is added next to the
	// sources of the Q-LLM's input, so model output never looks purely trusted when the
	// model read untrusted text.
	SourceQLLM SourceKind = "qllm"
)

// Source is one origin of a value.
type Source struct {
	Kind SourceKind
	// Name is the tool name for SourceTool and empty otherwise.
	Name string
	// Trusted says the origin is controlled by the user: the request, the user's own
	// address book, the user's own balances. Web pages, documents, chain data written by
	// others and token metadata are untrusted.
	Trusted bool
	// Control marks a source that influenced the value only through control flow: a
	// branch condition, a loop iterable, or the choice between operands. It counts for
	// trust and readers like any source; policies that ask where the bytes of a value
	// came from (Caps.DataOnlyCode) ignore it.
	Control bool
}

func (s Source) String() string {
	t := "untrusted"
	if s.Trusted {
		t = "trusted"
	}
	if s.Control {
		t += ",control"
	}
	if s.Name != "" {
		return string(s.Kind) + ":" + s.Name + "(" + t + ")"
	}
	return string(s.Kind) + "(" + t + ")"
}

func sourceLess(a, b Source) int {
	if c := strings.Compare(string(a.Kind), string(b.Kind)); c != 0 {
		return c
	}
	if c := strings.Compare(a.Name, b.Name); c != 0 {
		return c
	}
	if a.Trusted != b.Trusted {
		if !a.Trusted {
			return -1
		}
		return 1
	}
	if a.Control != b.Control {
		if !a.Control {
			return -1
		}
		return 1
	}
	return 0
}

// Caps is the capability set of one value: where it came from and who may read it.
// The zero Caps has no sources and is readable by everyone. Caps is immutable.
type Caps struct {
	sources []Source // sorted, unique
	// restricted is false when every principal may read the value. When true, only the
	// principals in readers may read it.
	restricted bool
	readers    []string // sorted, unique; meaningful only when restricted
}

// Public is the Caps of a value with no sources that everyone may read.
var Public = Caps{}

// CodeCaps is the Caps of a program literal.
var CodeCaps = Caps{sources: []Source{{Kind: SourceCode, Trusted: true}}}

// NewCaps returns Caps with the given sources. readers nil means public; a non-nil slice,
// even empty, restricts reading to the listed principals.
func NewCaps(sources []Source, readers []string) Caps {
	c := Caps{sources: normSources(sources)}
	if readers != nil {
		c.restricted = true
		c.readers = normStrings(readers)
	}
	return c
}

func normSources(in []Source) []Source {
	if len(in) == 0 {
		return nil
	}
	out := slices.Clone(in)
	slices.SortFunc(out, sourceLess)
	return slices.CompactFunc(out, func(a, b Source) bool { return sourceLess(a, b) == 0 })
}

func normStrings(in []string) []string {
	out := slices.Clone(in)
	slices.Sort(out)
	out = slices.Compact(out)
	if out == nil {
		out = []string{}
	}
	return out
}

// Union returns the Caps of a value derived from both c and o: the union of sources and
// the intersection of readers.
func (c Caps) Union(o Caps) Caps {
	if len(o.sources) == 0 && !o.restricted {
		return c
	}
	if len(c.sources) == 0 && !c.restricted {
		return o
	}
	out := Caps{sources: normSources(append(slices.Clone(c.sources), o.sources...))}
	switch {
	case c.restricted && o.restricted:
		out.restricted = true
		out.readers = []string{}
		for _, r := range c.readers {
			if _, ok := slices.BinarySearch(o.readers, r); ok {
				out.readers = append(out.readers, r)
			}
		}
	case c.restricted:
		out.restricted, out.readers = true, c.readers
	case o.restricted:
		out.restricted, out.readers = true, o.readers
	}
	return out
}

// Sources returns a copy of the sources.
func (c Caps) Sources() []Source { return slices.Clone(c.sources) }

// Trusted reports whether every source is trusted. A value with no sources is trusted.
func (c Caps) Trusted() bool {
	for _, s := range c.sources {
		if !s.Trusted {
			return false
		}
	}
	return true
}

// Untrusted returns the untrusted sources.
func (c Caps) Untrusted() []Source {
	var out []Source
	for _, s := range c.sources {
		if !s.Trusted {
			out = append(out, s)
		}
	}
	return out
}

// HasKind reports whether some source has kind k.
func (c Caps) HasKind(k SourceKind) bool {
	for _, s := range c.sources {
		if s.Kind == k {
			return true
		}
	}
	return false
}

// AsControl returns c with every source marked as a control dependency.
func (c Caps) AsControl() Caps {
	if len(c.sources) == 0 {
		return c
	}
	out := c
	out.sources = make([]Source, len(c.sources))
	for i, s := range c.sources {
		s.Control = true
		out.sources[i] = s
	}
	out.sources = normSources(out.sources)
	return out
}

// DataSources returns the sources that supplied the value's content, leaving out
// control dependencies.
func (c Caps) DataSources() []Source {
	var out []Source
	for _, s := range c.sources {
		if !s.Control {
			out = append(out, s)
		}
	}
	return out
}

// DataOnlyCode reports whether the value's content comes from program literals alone,
// whatever conditions led to it. A value with no data source counts as code.
func (c Caps) DataOnlyCode() bool {
	for _, s := range c.DataSources() {
		if s.Kind != SourceCode {
			return false
		}
	}
	return true
}

// OnlyCode reports whether every source, data or control, is a program literal.
func (c Caps) OnlyCode() bool {
	if len(c.sources) == 0 {
		return false
	}
	for _, s := range c.sources {
		if s.Kind != SourceCode {
			return false
		}
	}
	return true
}

// Public reports whether everyone may read the value.
func (c Caps) Public() bool { return !c.restricted }

// Readers returns the allowed readers and whether reading is restricted.
func (c Caps) Readers() ([]string, bool) { return slices.Clone(c.readers), c.restricted }

// CanRead reports whether principal may read the value. The user may always read.
func (c Caps) CanRead(principal string) bool {
	if !c.restricted || principal == PrincipalUser {
		return true
	}
	_, ok := slices.BinarySearch(c.readers, principal)
	return ok
}

// PrincipalUser is the user of the app, who may read every value.
const PrincipalUser = "user"

// String renders the Caps for logs and confirmation prompts. It never holds a value.
func (c Caps) String() string {
	var b strings.Builder
	b.WriteString("sources=[")
	for i, s := range c.sources {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(s.String())
	}
	b.WriteString("] readers=")
	if !c.restricted {
		b.WriteString("public")
	} else {
		b.WriteString("[" + strings.Join(c.readers, ",") + "]")
	}
	return b.String()
}
