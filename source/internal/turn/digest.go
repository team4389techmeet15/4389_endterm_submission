package turn

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strconv"
	"sync"

	"accesslayer/internal/model"
)

// maxPrefixConversations bounds the conversations whose last request the engine keeps.
const maxPrefixConversations = 64

// EncodeRequest is the canonical encoding of what a request asks the model: the system
// prompt, the catalog as Catalog.Bytes encodes it, then each history message in order, each
// part length-prefixed as in ConfigHash. The catalog comes before the history, so a request
// that extends an earlier one starts with the earlier one's bytes. It leaves out the model
// ID, the stream flag and the output cap, which do not change the prompt.
func EncodeRequest(req model.Request) ([]byte, error) {
	enc, _, err := encodeRequest(req)
	return enc, err
}

// encodeRequest also returns the message boundaries: the length of the encoding after the
// system prompt and the catalog, then after each history message.
func encodeRequest(req model.Request) ([]byte, []int, error) {
	catBytes, err := toolBytes(req.Catalog)
	if err != nil {
		return nil, nil, err
	}
	var enc []byte
	enc = appendPart(enc, []byte(req.System))
	enc = appendPart(enc, catBytes)
	bounds := make([]int, 0, len(req.History)+1)
	bounds = append(bounds, len(enc))
	var m []byte
	for _, msg := range req.History {
		m = appendPart(m[:0], []byte(msg.Role))
		m = appendPart(m, []byte(msg.Text))
		m = appendPart(m, strconv.AppendInt(nil, int64(len(msg.Calls)), 10))
		for _, c := range msg.Calls {
			m = appendPart(m, []byte(c.ID))
			m = appendPart(m, []byte(c.Name))
			m = appendPart(m, c.Args)
		}
		m = appendPart(m, []byte(msg.CallID))
		m = appendPart(m, msg.Result)
		enc = appendPart(enc, m)
		bounds = append(bounds, len(enc))
	}
	return enc, bounds, nil
}

func appendPart(b, part []byte) []byte {
	b = strconv.AppendInt(b, int64(len(part)), 10)
	b = append(b, ':')
	b = append(b, part...)
	return append(b, '|')
}

// RequestShape is a request's canonical encoding measured for diagnostics: its length, its
// SHA-256, and the digest of the encoding up to each message boundary.
type RequestShape struct {
	Bytes int
	// Digest is the hex SHA-256 of the encoding.
	Digest string
	bounds []boundary
}

type boundary struct {
	end int
	sum [sha256.Size]byte
}

// ShapeRequest measures the canonical encoding of req (EncodeRequest).
func ShapeRequest(req model.Request) (RequestShape, error) {
	enc, ends, err := encodeRequest(req)
	if err != nil {
		return RequestShape{}, err
	}
	h := sha256.New()
	shape := RequestShape{Bytes: len(enc), bounds: make([]boundary, len(ends))}
	start := 0
	for i, end := range ends {
		_, _ = h.Write(enc[start:end])
		h.Sum(shape.bounds[i].sum[:0])
		shape.bounds[i].end, start = end, end
	}
	shape.Digest = hex.EncodeToString(h.Sum(nil))
	return shape, nil
}

// Prefix compares s with prev, the request before it, at message boundaries. reused is the
// number of leading bytes the two encodings share up to the last boundary they share.
// extends says prev is a full prefix of s; otherwise breakIndex is the index of the first
// history message of s that differs from prev, or 0 when the system prompt or the catalog
// differs.
func (s RequestShape) Prefix(prev RequestShape) (reused, breakIndex int, extends bool) {
	k := 0
	for k < len(prev.bounds) && k < len(s.bounds) && prev.bounds[k] == s.bounds[k] {
		k++
	}
	if k > 0 {
		reused = s.bounds[k-1].end
	}
	if k == len(prev.bounds) {
		return reused, 0, true
	}
	return reused, max(k-1, 0), false
}

// prefixCache holds the shape of the last request of each conversation, at most
// maxPrefixConversations of them, dropping the one stored longest ago.
type prefixCache struct {
	mu    sync.Mutex
	last  map[string]RequestShape
	order []string
}

// swap stores cur as the last request of conversation conv and returns the one it replaces.
// An empty conv stores nothing.
func (c *prefixCache) swap(conv string, cur RequestShape) (RequestShape, bool) {
	if conv == "" {
		return RequestShape{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.last == nil {
		c.last = make(map[string]RequestShape)
	}
	prev, ok := c.last[conv]
	if ok {
		c.order = slices.DeleteFunc(c.order, func(k string) bool { return k == conv })
	}
	c.order = append(c.order, conv)
	c.last[conv] = cur
	if len(c.order) > maxPrefixConversations {
		delete(c.last, c.order[0])
		c.order = slices.Delete(c.order, 0, 1)
	}
	return prev, ok
}
