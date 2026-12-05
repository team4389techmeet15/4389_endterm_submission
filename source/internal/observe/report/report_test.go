package report

import (
	"testing"

	"accesslayer/internal/turntrace"
)

func TestPercentilesAreTheNearestRank(t *testing.T) {
	cases := []struct {
		values   []int64
		p50, p95 int64
	}{
		{[]int64{7}, 7, 7},
		{[]int64{10, 1, 9, 2, 8, 3, 7, 4, 6, 5}, 5, 10},
		{[]int64{1, 2, 3, 4}, 2, 4},
		{[]int64{5, 5, 100}, 5, 100},
	}
	for _, c := range cases {
		p := percentiles(c.values)
		if p.N != len(c.values) || *p.P50 != c.p50 || *p.P95 != c.p95 {
			t.Errorf("percentiles(%v) = n %d p50 %d p95 %d, want %d %d", c.values, p.N, *p.P50, *p.P95, c.p50, c.p95)
		}
	}
	if p := percentiles(nil); p.N != 0 || p.P50 != nil || p.P95 != nil {
		t.Errorf("percentiles(nil) = %+v", p)
	}
}

// The tag table of spec Section 7.5, first match wins, with the cache row before the harness
// row: an unexpected prefix break keeps its class harness and gets the tag cache.
func TestTagTable(t *testing.T) {
	cases := []struct {
		e    ClusterEntry
		want string
	}{
		{ClusterEntry{ClusterKey: ClusterKey{Code: "TOOL_FAILED"}, Class: turntrace.ClassHarness}, TagHarness},
		{ClusterEntry{ClusterKey: ClusterKey{Code: turntrace.CodePrefixBreak}, Class: turntrace.ClassHarness}, TagCache},
		{ClusterEntry{ClusterKey: ClusterKey{Code: turntrace.CodeConfigUnverified}, Class: turntrace.ClassHarness}, TagHarness},
		{ClusterEntry{ClusterKey: ClusterKey{Code: "provider_unavailable"}, Class: turntrace.ClassProvider}, TagProvider},
		{ClusterEntry{ClusterKey: ClusterKey{Code: "invalid_arguments"}, Class: turntrace.ClassModel, Turns: 3, ModelIDs: 2}, TagToolSchema},
		{ClusterEntry{ClusterKey: ClusterKey{Code: "invalid_arguments"}, Class: turntrace.ClassModel, Turns: 3, ModelIDs: 1}, TagModel},
		{ClusterEntry{ClusterKey: ClusterKey{Code: "invalid_arguments"}, Class: turntrace.ClassModel, Turns: 2, ModelIDs: 2}, TagModel},
		{ClusterEntry{ClusterKey: ClusterKey{Code: "repeated_call"}, Class: turntrace.ClassModel}, TagLoop},
		{ClusterEntry{ClusterKey: ClusterKey{Code: "tool_paused"}, Class: turntrace.ClassModel}, TagLoop},
		{ClusterEntry{ClusterKey: ClusterKey{Code: "too_many_calls"}, Class: turntrace.ClassModel}, TagLoop},
		{ClusterEntry{ClusterKey: ClusterKey{Code: "budget_ended"}, Class: turntrace.ClassModel}, TagLoop},
		{ClusterEntry{ClusterKey: ClusterKey{Code: "BUDGET_ENDED"}, Class: turntrace.ClassModel}, TagModel},
		{ClusterEntry{ClusterKey: ClusterKey{Code: "explain_only"}, Class: turntrace.ClassPolicy}, TagPolicy},
		{ClusterEntry{ClusterKey: ClusterKey{Code: "rpc_failed"}, Class: turntrace.ClassTool}, TagTool},
		{ClusterEntry{ClusterKey: ClusterKey{Code: "user_declined"}, Class: turntrace.ClassUser}, TagUser},
		{ClusterEntry{ClusterKey: ClusterKey{Code: "stopped"}, Class: turntrace.ClassUser}, TagUser},
	}
	for _, c := range cases {
		if got := tag(c.e); got != c.want {
			t.Errorf("tag(%+v) = %q, want %q", c.e, got, c.want)
		}
	}
}

func TestCapLines(t *testing.T) {
	head := []string{"head"}
	items := []string{"aaaa", "bbbb", "cccc", "dddd"}
	if got := capLines(100, head, items); got != "head\naaaa\nbbbb\ncccc\ndddd\n" {
		t.Fatalf("all fit: %q", got)
	}
	got := capLines(22, head, items)
	if got != "head\naaaa\ntruncated=3\n" {
		t.Fatalf("capped: %q (%d bytes)", got, len(got))
	}
}
