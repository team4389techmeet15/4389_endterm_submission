// Package report builds the list, cluster and diff reports of cmd/inspect and renders them,
// and the trace of one turn, as text, as brief text and as JSON
// (docs/design/observability-replay.md, Sections 7.1, 7.3, 7.5 and 7.6).
//
// Every report is built from turntrace.TurnTrace values, so each string it prints already
// passed the token rule, a closed list or the catalog rule of the trace. The renderers sort
// everything that comes from a map, and print no time of the run, so one database gives the
// same bytes on every run.
package report

import (
	"cmp"
	"encoding/json"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"

	ostore "accesslayer/internal/observe/store"
	"accesslayer/internal/turntrace"
)

var _ turntrace.Source = (*ostore.Reader)(nil)

// SchemaVersion is the version of every JSON object that cmd/inspect prints.
const SchemaVersion = 1

// Kinds of the JSON objects of this package.
const (
	KindList       = "turn_list"
	KindStep       = "turn_step"
	KindCluster    = "cluster_report"
	KindTurnDiff   = "turn_diff"
	KindCohortDiff = "cohort_diff"
)

// Byte caps of the brief form.
const (
	// BriefCap is the cap of show, replay and diff.
	BriefCap = 2048
	// BriefListCap is the cap of list and cluster.
	BriefListCap = 4096
)

// WriteJSON writes v as one line of JSON. encoding/json writes struct fields in their order
// and map keys sorted.
func WriteJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

// capLines joins the head lines and then as many items as fit in max bytes. When an item
// does not fit, the output ends with a line "truncated=<n>" that counts the items left out.
func capLines(max int, head, items []string) string {
	size := 0
	for _, l := range append(slices.Clip(head), items...) {
		size += len(l) + 1
	}
	var b strings.Builder
	if size <= max {
		for _, l := range append(slices.Clip(head), items...) {
			b.WriteString(l)
			b.WriteByte('\n')
		}
		return b.String()
	}
	all := append(slices.Clip(head), items...)
	reserve := len("truncated=") + len(strconv.Itoa(len(all))) + 1
	kept := 0
	for _, l := range all {
		if b.Len()+len(l)+1+reserve > max {
			break
		}
		b.WriteString(l)
		b.WriteByte('\n')
		kept++
	}
	b.WriteString("truncated=" + strconv.Itoa(len(all)-kept) + "\n")
	return b.String()
}

// dash prints an unknown value.
const dash = "-"

func optInt[T int | int64](p *T) string {
	if p == nil {
		return dash
	}
	return strconv.FormatInt(int64(*p), 10)
}

func optBool(p *bool, yes, no string) string {
	switch {
	case p == nil:
		return dash
	case *p:
		return yes
	}
	return no
}

func orDash(s string) string {
	if s == "" {
		return dash
	}
	return s
}

// shortHash is the first 12 digits of a config hash, as the Trace tab shows it.
func shortHash(h string) string {
	if len(h) == 64 {
		return h[:12]
	}
	return orDash(h)
}

func ratio(p *float64) string {
	if p == nil {
		return dash
	}
	return strconv.FormatFloat(*p, 'f', -1, 64)
}

func percent(p *float64) string {
	if p == nil {
		return dash
	}
	return strconv.FormatFloat(*p*100, 'f', 1, 64) + "%"
}

// maxShapeKeys bounds the keys an argument shape prints, so one line stays short.
const maxShapeKeys = 8

// shapeText prints an argument shape: each key that the schema defines with its class, in
// key order, then the count of keys it does not define.
func shapeText(s turntrace.ArgsShape) string {
	if s.NotAnObject {
		return "not_an_object"
	}
	keys := slices.Sorted(maps.Keys(s.Keys))
	parts := make([]string, 0, min(len(keys), maxShapeKeys)+2)
	for i, k := range keys {
		if i == maxShapeKeys {
			parts = append(parts, "+"+strconv.Itoa(len(keys)-maxShapeKeys)+" keys")
			break
		}
		parts = append(parts, k+":"+s.Keys[k])
	}
	if s.UnknownKeys > 0 {
		parts = append(parts, "+"+strconv.Itoa(s.UnknownKeys)+" unknown")
	}
	return "{" + strings.Join(parts, ",") + "}"
}

// signalRef prints a signal as code@step:tool, code@step, or code for a signal of the turn.
func signalRef(s turntrace.Signal) string {
	out := s.Code
	if s.Step != nil {
		out += "@" + strconv.Itoa(*s.Step)
	}
	if s.Tool != "" {
		out += ":" + s.Tool
	}
	return out
}

// countsText prints a count map in key order as "key n, key n".
func countsText(m map[string]int, sep string) string {
	if len(m) == 0 {
		return dash
	}
	parts := make([]string, 0, len(m))
	for _, k := range slices.Sorted(maps.Keys(m)) {
		parts = append(parts, k+sep+strconv.Itoa(m[k]))
	}
	return strings.Join(parts, ", ")
}

func sortedBy[T any, K cmp.Ordered](s []T, key func(T) K) {
	slices.SortStableFunc(s, func(a, b T) int { return cmp.Compare(key(a), key(b)) })
}

// columnWidths is the widest cell of each column.
func columnWidths(rows [][]string) []int {
	var w []int
	for _, r := range rows {
		for i, c := range r {
			if i >= len(w) {
				w = append(w, 0)
			}
			w[i] = max(w[i], len(c))
		}
	}
	return w
}

// writeTable writes rows with left-aligned columns two spaces apart, each row indented.
func writeTable(b *strings.Builder, pad string, rows [][]string) {
	w := columnWidths(rows)
	for _, r := range rows {
		b.WriteString(pad)
		for i, c := range r {
			if i == len(r)-1 {
				b.WriteString(c)
				break
			}
			b.WriteString(c + strings.Repeat(" ", w[i]-len(c)+2))
		}
		b.WriteByte('\n')
	}
}
