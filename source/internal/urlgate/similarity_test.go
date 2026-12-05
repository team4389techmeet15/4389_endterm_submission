package urlgate

import "testing"

func TestOSADistance(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"uniswap", "uniswap", 0},
		{"uniswap", "uniwsap", 1}, // transposition
		{"uniswap", "unswap", 1},
		{"uniswap", "uniswapp", 1},
		{"uniswap", "unixwap", 1},
		{"ca", "abc", 3}, // OSA, not unrestricted Damerau (which gives 2)
		{"", "abc", 3},
		{"уniswap", "uniswap", 1}, // runes, not bytes
	}
	for _, c := range cases {
		if got := osaDistance(c.a, c.b, -1); got != c.want {
			t.Errorf("osaDistance(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

func TestOSADistanceLimit(t *testing.T) {
	if got := osaDistance("uniswap", "pancakeswap", 2); got != 3 {
		t.Fatalf("got %d, want 3", got)
	}
}

func TestSkeleton(t *testing.T) {
	c := defaultConfusables()
	same := [][2]string{
		{"uniswаp", "uniswap"}, // Cyrillic а
		{"rnetamask", "metamask"},
		{"0pensea", "opensea"},
	}
	for _, p := range same {
		if c.skeleton(p[0]) != c.skeleton(p[1]) {
			t.Errorf("skeleton(%q) != skeleton(%q)", p[0], p[1])
		}
	}
	if c.skeleton("uniswap") == c.skeleton("unixwap") {
		t.Error("uniswap and unixwap must differ")
	}
}

func TestConfusablesEmptyIsError(t *testing.T) {
	if _, err := parseConfusables([]byte("# only comments\n")); err == nil {
		t.Fatal("want error for empty data")
	}
}
