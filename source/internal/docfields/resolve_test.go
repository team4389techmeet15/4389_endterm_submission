package docfields

import "testing"

const (
	good    = "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed"
	other   = "0xfB6916095ca1df60bB79Ce92cE3Ea74c37c5d359"
	misread = "0x5aAeb6053F3E94C9b9A09£33669435E7Ef1BeAed"
	lower   = "0x5aaeb6053f3e94c9b9a09f33669435e7ef1beaed"
)

func page(lines ...string) []Field {
	var ls []Line
	for i, l := range lines {
		ls = append(ls, Line{Text: l, X: 50, Y: float64(100 + i*20), Width: 400, Height: 10})
	}
	return Extract(ls, tokens)
}

func byRaw(rs []Resolution) map[string]Resolution {
	m := map[string]Resolution{}
	for _, r := range rs {
		m[r.Seen[0].Raw] = r
	}
	return m
}

func TestResolve(t *testing.T) {
	text := func(ls ...string) Reading { return Reading{Source: "text layer", TextLayer: true, Fields: page(ls...)} }
	ocr := func(src string, ls ...string) Reading { return Reading{Source: src, Fields: page(ls...)} }
	cases := []struct {
		name     string
		readings []Reading
		want     map[string]string // first raw reading -> status
		count    int
	}{
		{"pdf agrees", []Reading{text(good), ocr("OCR", good)}, map[string]string{good: "resolved"}, 1},
		// White text over the printed address: the hidden one is only in the text layer.
		{"pdf hidden address", []Reading{text(other, good), ocr("OCR", good)}, map[string]string{good: "resolved", other: "unconfirmed"}, 2},
		{"pdf misread, re-read fixes it", []Reading{text(good), ocr("OCR", misread), ocr("OCR at 220 dpi", good)}, map[string]string{good: "resolved"}, 1},
		// OCR reads only a look-alike ("£" for "f"): it still shows the text layer's value.
		{"pdf look-alike misread", []Reading{text(good), ocr("OCR", misread)}, map[string]string{good: "resolved"}, 1},
		// OCR reads a different character there: nothing confirms the text layer.
		{"pdf misread never fixed", []Reading{text(good), ocr("OCR", "0x5aAeb6053F3E94C9b9A09x33669435E7Ef1BeAed")}, map[string]string{good: "unconfirmed"}, 1},
		{"photo one reading", []Reading{ocr("OCR", good)}, map[string]string{good: "unconfirmed"}, 1},
		{"photo two readings", []Reading{ocr("OCR", good), ocr("OCR 2x", lower)}, map[string]string{good: "resolved"}, 1},
		{"photo misread", []Reading{ocr("OCR", misread)}, map[string]string{misread: "unresolved"}, 1},
		{"photo misread then two good reads", []Reading{ocr("OCR", misread), ocr("OCR 2x", good), ocr("OCR 3x", good)}, map[string]string{good: "resolved"}, 1},
		{"list of addresses", []Reading{text("holders", good, other), ocr("OCR", "holders", good, other)}, map[string]string{good: "resolved", other: "resolved"}, 2},
	}
	for _, c := range cases {
		rs := Resolve(c.readings)
		got := byRaw(rs)
		for raw, st := range c.want {
			if got[raw].Status != st {
				t.Errorf("%s: %s is %s (%s), want %s", c.name, raw, got[raw].Status, got[raw].Evidence, st)
			}
		}
		if len(rs) != c.count {
			t.Errorf("%s: %d values, want %d: %+v", c.name, len(rs), c.count, rs)
		}
	}
}

// When a re-read gets right what earlier readings misread, the misreads join that value
// instead of standing as a value of their own.
func TestMisreadsJoinTheResolvedValue(t *testing.T) {
	rs := Resolve([]Reading{
		{Source: "OCR", Fields: page(misread)},
		{Source: "OCR enhanced 2x", Fields: page(misread)},
		{Source: "OCR enhanced 3x", Fields: page(good)},
		{Source: "OCR at 300 dpi", Fields: page(good)},
	})
	var resolved, unresolved int
	for _, r := range rs {
		switch r.Status {
		case "resolved":
			resolved++
			if r.Value != lower || len(r.Seen) != 4 {
				t.Errorf("resolved: %+v", r)
			}
		case "unresolved":
			unresolved++
		}
	}
	if resolved != 1 || unresolved != 0 {
		t.Errorf("resolutions: %+v", rs)
	}
}

func TestResolveAmounts(t *testing.T) {
	once := Resolve([]Reading{{Source: "OCR", Fields: page("350.50 USDC")}})
	if once[0].Status != "unconfirmed" {
		t.Errorf("one OCR reading of an amount: %+v", once)
	}
	twice := Resolve([]Reading{{Source: "OCR", Fields: page("350.50 USDC")}, {Source: "OCR 2x", Fields: page("350.50 USDC")}})
	if twice[0].Status != "resolved" || twice[0].Value != "350.50" {
		t.Errorf("two OCR readings of an amount: %+v", twice)
	}
}

func TestTextLayerConfirmedByLookAlikeOCR(t *testing.T) {
	const hash = "0x88df016429689c079f3b2f6ad39fa052532c56795b733da78a91ebe6a713944b"
	rs := Resolve([]Reading{
		{Source: "text layer", TextLayer: true, Fields: page(hash)},
		{Source: "OCR", Fields: page("0x88df016429689c079£3b2f6ad39fa052532c56795b733da78a9lebe6a713944b")},
		{Source: "OCR at 300 dpi", Fields: page("0x88df016429689c079f3b2f6ad39fa052532c56795b733da78a9lebe6a713944b")},
	})
	if len(rs) != 1 || rs[0].Status != "resolved" || rs[0].Value != hash {
		t.Fatalf("hash = %+v", rs)
	}
}

func TestLookAlikeNeverConfirmsADifferentValue(t *testing.T) {
	const hash = "0x88df016429689c079f3b2f6ad39fa052532c56795b733da78a91ebe6a713944b"
	for name, ocr := range map[string]string{
		// A valid hex digit where the text layer has another: a different hash on the page.
		"valid digit": "0x88df016429689c079f3b2f6ad39fa052532c56795b733da78a97ebe6a713944b",
		// "l" where the text layer has "e": not look-alikes.
		"other letter": "0x88df016429689c079f3b2f6ad39fa052532c56795b733da78a91lbe6a713944b",
	} {
		rs := Resolve([]Reading{
			{Source: "text layer", TextLayer: true, Fields: page(hash)},
			{Source: "OCR", Fields: page(ocr)},
		})
		for _, r := range rs {
			if r.Status == "resolved" {
				t.Errorf("%s: resolved %+v", name, r)
			}
		}
	}
	// Without a text layer, look-alike OCR readings settle nothing.
	rs := Resolve([]Reading{
		{Source: "OCR", Fields: page("0x88df016429689c079f3b2f6ad39fa052532c56795b733da78a9lebe6a713944b")},
		{Source: "OCR enhanced 2x", Fields: page("0x88df016429689c079f3b2f6ad39fa052532c56795b733da78a9lebe6a713944b")},
	})
	if len(rs) != 1 || rs[0].Status != "unresolved" {
		t.Fatalf("photo hash = %+v", rs)
	}
}

// An OCR "O" stands for "0"; it must never confirm a text-layer "D", a different hex digit.
func TestOCROLetterDoesNotConfirmHexD(t *testing.T) {
	const textLayer = "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAeD"
	rs := Resolve([]Reading{
		{Source: "text layer", TextLayer: true, Fields: page(textLayer)},
		{Source: "OCR", Fields: page("0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAeO")},
	})
	for _, r := range rs {
		if r.Status == "resolved" {
			t.Fatalf("OCR O confirmed a text-layer D: %+v", r)
		}
	}
	if looksAlike("O", "D") || looksAlike("o", "D") {
		t.Error("O and D are look-alikes")
	}
	if !looksAlike("O", "0") || !looksAlike("o", "0") {
		t.Error("O no longer reads as 0")
	}
}
