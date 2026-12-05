package core

import (
	"context"
	"strings"
	"testing"
)

func TestScopeIsCarriedByContextAndValidated(t *testing.T) {
	if got := ScopeFrom(context.Background()); got != "" {
		t.Fatalf("scope outside any scope = %q", got)
	}
	var none context.Context
	if got := ScopeFrom(none); got != "" {
		t.Fatalf("scope of a nil context = %q", got)
	}
	ctx := WithScope(context.Background(), "turn_abc-1")
	if got := ScopeFrom(ctx); got != "turn_abc-1" {
		t.Fatalf("scope = %q", got)
	}
	// A correlation id on the same context is independent of the scope.
	ctx = WithRef(ctx, "corr1")
	if ScopeFrom(ctx) != "turn_abc-1" || RefOf(ctx) != "corr1" {
		t.Fatalf("scope %q, ref %q", ScopeFrom(ctx), RefOf(ctx))
	}
	// An inner scope replaces the outer one.
	if got := ScopeFrom(WithScope(ctx, "turn_inner")); got != "turn_inner" {
		t.Fatalf("inner scope = %q", got)
	}
	// An unsafe id clears the scope instead of keeping the parent's.
	for _, bad := range []string{"", "turn x", "turn/x", "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed?key=1", strings.Repeat("a", 65), "é"} {
		if got := ScopeFrom(WithScope(ctx, bad)); got != "" {
			t.Errorf("WithScope(%q) kept scope %q", bad, got)
		}
		if ValidScope(bad) {
			t.Errorf("ValidScope(%q) = true", bad)
		}
	}
	if !ValidScope(strings.Repeat("a", 64)) {
		t.Fatal("a 64-byte id is valid")
	}
}
