package app

import "testing"

// The holder is the caller of the chain-opening helper, with closure suffixes removed.
func TestChainHolderNamesTheCaller(t *testing.T) {
	if got := openChainForTest(); got != "TestChainHolderNamesTheCaller" {
		t.Fatalf("holder = %q", got)
	}
	if got := func() string { return openChainForTest() }(); got != "TestChainHolderNamesTheCaller" {
		t.Fatalf("holder from a closure = %q", got)
	}
}

func openChainForTest() string { return chainHolder() }
