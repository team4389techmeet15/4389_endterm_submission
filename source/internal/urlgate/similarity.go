package urlgate

import (
	"bytes"
	"errors"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/text/unicode/norm"
)

var (
	defaultConf     *confusables
	defaultConfOnce sync.Once
)

// defaultConfusables parses the embedded UTS #39 snapshot once.
func defaultConfusables() *confusables {
	defaultConfOnce.Do(func() {
		c, err := parseConfusables(embeddedConfusables)
		if err != nil {
			panic("urlgate: embedded confusables: " + err.Error())
		}
		defaultConf = c
	})
	return defaultConf
}

// confusables maps characters to their UTS #39 prototypes.
type confusables struct {
	m map[rune]string
}

func parseConfusables(data []byte) (*confusables, error) {
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	c := &confusables{m: map[rune]string{}}
	for _, raw := range strings.Split(string(data), "\n") {
		line := raw
		if i := strings.Index(line, "#"); i >= 0 {
			line = line[:i]
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		f := strings.Split(line, ";")
		if len(f) < 2 {
			continue
		}
		src, err := strconv.ParseUint(strings.TrimSpace(f[0]), 16, 32)
		if err != nil {
			return nil, err
		}
		var b strings.Builder
		for _, cp := range strings.Fields(f[1]) {
			v, err := strconv.ParseUint(cp, 16, 32)
			if err != nil {
				return nil, err
			}
			b.WriteRune(rune(v))
		}
		c.m[rune(src)] = b.String()
	}
	if len(c.m) == 0 {
		return nil, errors.New("confusables data is empty")
	}
	return c, nil
}

// skeleton per UTS #39: NFD, map each char to its prototype, NFD. Lowercased
// afterwards because domains are case-insensitive while some prototypes are
// uppercase ("0" -> "O"). The data maps "m" -> "rn", so `rnetamask` and
// `metamask` share a skeleton.
func (c *confusables) skeleton(s string) string {
	var b strings.Builder
	for _, r := range norm.NFD.String(s) {
		if p, ok := c.m[r]; ok {
			b.WriteString(p)
		} else {
			b.WriteRune(r)
		}
	}
	return strings.ToLower(norm.NFD.String(b.String()))
}

// osaDistance is the optimal-string-alignment Damerau-Levenshtein distance
// over runes: insertions, deletions, substitutions and adjacent
// transpositions. With limit >= 0 it returns limit+1 as soon as the distance
// must exceed it; a negative limit means no limit.
func osaDistance(a, b string, limit int) int {
	if a == b {
		return 0
	}
	ra, rb := []rune(a), []rune(b)
	la, lb := len(ra), len(rb)
	if limit >= 0 && abs(la-lb) > limit {
		return limit + 1
	}
	var prev2 []int
	prev := make([]int, lb+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= la; i++ {
		cur := make([]int, lb+1)
		cur[0] = i
		lowest := cur[0]
		for j := 1; j <= lb; j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			v := min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
			if i > 1 && j > 1 && ra[i-1] == rb[j-2] && ra[i-2] == rb[j-1] {
				v = min(v, prev2[j-2]+1)
			}
			cur[j] = v
			lowest = min(lowest, v)
		}
		if limit >= 0 && lowest > limit {
			return limit + 1
		}
		prev2, prev = prev, cur
	}
	return prev[lb]
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}
