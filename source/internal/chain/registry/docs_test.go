package registry

import (
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"accesslayer/internal/core"
)

// TestDocsNameTheListedTokens keeps the "Networks & assets" rows of the README and the
// desktop specification equal to the token lists, so a doc never names a token the
// registry dropped or misses one it added.
func TestDocsNameTheListedTokens(t *testing.T) {
	symbol := regexp.MustCompile("`([A-Za-z]{2,6})`")
	for _, path := range []string{"../../../README.md", "../../../docs/design/access-layer-desktop.md"} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var row string
		for line := range strings.SplitSeq(string(data), "\n") {
			if strings.HasPrefix(line, "| Networks & assets |") {
				row = line
				break
			}
		}
		if row == "" {
			t.Fatalf("%s has no Networks & assets row", path)
		}
		for _, chainID := range []core.ChainID{core.Sepolia, core.Anvil} {
			key := "(`" + strconv.FormatUint(uint64(chainID), 10) + "`:"
			_, after, ok := strings.Cut(row, key)
			if !ok {
				t.Fatalf("%s names no token list for chain %d", path, chainID)
			}
			group, _, _ := strings.Cut(after, ")")
			var named []string
			for _, m := range symbol.FindAllStringSubmatch(group, -1) {
				named = append(named, m[1])
			}
			reg, err := Load(chainID)
			if err != nil {
				t.Fatal(err)
			}
			var listed []string
			for _, tok := range reg.Tokens() {
				listed = append(listed, tok.Symbol)
			}
			slices.Sort(named)
			slices.Sort(listed)
			if !slices.Equal(named, listed) {
				t.Errorf("%s names %v for chain %d, the token list has %v", path, named, chainID, listed)
			}
		}
	}
}
