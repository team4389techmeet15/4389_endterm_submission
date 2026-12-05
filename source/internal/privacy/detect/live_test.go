package detect

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"os"
	"strconv"
	"testing"

	"accesslayer/internal/egress"
)

type nopJournal struct{}

func (nopJournal) BeginEgressAttempt(context.Context, egress.AttemptRecord) error { return nil }
func (nopJournal) FinishEgressAttempt(context.Context, string, egress.Outcome, int64) error {
	return nil
}

// TestLiveHelper runs this client against a running detector, when DETECTOR_LIVE_PORT, its
// DETECTOR_LIVE_KEY and DETECTOR_LIVE_FIXTURE (scripts/detector/export_mobile.py) are set. It is
// how the mobile detector (mobile/native/src/detector.rs) is checked against this client.
func TestLiveHelper(t *testing.T) {
	portStr, keyHex, fixture := os.Getenv("DETECTOR_LIVE_PORT"), os.Getenv("DETECTOR_LIVE_KEY"), os.Getenv("DETECTOR_LIVE_FIXTURE")
	if portStr == "" {
		t.Skip("no live detector")
	}
	port, _ := strconv.Atoi(portStr)
	ep, err := egress.NewDetectorEndpoint(uint16(port), nopJournal{})
	if err != nil {
		t.Fatal(err)
	}
	key, _ := hex.DecodeString(keyHex)
	c, err := New(ep, key)
	if err != nil {
		t.Fatal(err)
	}
	if st, err := c.Check(context.Background()); err != nil {
		t.Fatalf("check: %v (%+v)", err, st)
	}
	var fx []struct {
		Text  string `json:"text"`
		Spans []struct {
			Start, End int
			Label      string
		} `json:"spans"`
	}
	raw, err := os.ReadFile(fixture)
	if err != nil || json.Unmarshal(raw, &fx) != nil {
		t.Fatal("fixture")
	}
	texts := make([]string, len(fx))
	for i, f := range fx {
		texts[i] = f.Text
	}
	got, err := c.Detect(context.Background(), texts)
	if err != nil {
		t.Fatal(err)
	}
	same, total := 0, 0
	for i, f := range fx {
		offsets := runeOffsets(f.Text)
		for _, w := range f.Spans {
			total++
			for _, g := range got[i] {
				if g.Start == offsets[w.Start] && g.End == offsets[w.End] {
					same++
					break
				}
			}
		}
	}
	t.Logf("spans found at the same byte offsets: %d of %d", same, total)
	if same < total*95/100 {
		t.Fatalf("only %d of %d spans match", same, total)
	}

	// A wrong key is refused before any text is sent.
	bad, _ := New(ep, make([]byte, 32))
	if _, err := bad.Check(context.Background()); err != ErrAuth {
		t.Fatalf("wrong key: %v", err)
	}
}
