package goliteparse_test

import (
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"strings"
	"testing"
	"time"

	"github.com/no-one9999/goliteparse"
	"github.com/no-one9999/goliteparse/fixture"
)

func newReader(t *testing.T) *goliteparse.Reader {
	t.Helper()
	models, err := goliteparse.ModelsBundle()
	if err != nil {
		t.Fatal(err)
	}
	r, err := goliteparse.New(context.Background(), goliteparse.Options{Models: models})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close(context.Background()) })
	return r
}

func text(lines []goliteparse.Line) string {
	var b strings.Builder
	for _, l := range lines {
		b.WriteString(l.Text + "\n")
	}
	return b.String()
}

func TestTextLayer(t *testing.T) {
	r := newReader(t)
	inv := fixture.Northline()[0]
	start := time.Now()
	doc, err := r.Read(context.Background(), inv.PDF, goliteparse.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("text layer read in %v, engine %s", time.Since(start), doc.Engine)
	if doc.Kind != "pdf" || len(doc.Pages) != 2 {
		t.Fatalf("kind %q, %d pages", doc.Kind, len(doc.Pages))
	}
	for _, want := range []string{"Northline Printing", "490.50", "NP-2041"} {
		if !strings.Contains(text(doc.Pages[0].TextLayer), want) {
			t.Errorf("page 1 text layer misses %q:\n%s", want, text(doc.Pages[0].TextLayer))
		}
	}
	if !strings.Contains(text(doc.Pages[1].TextLayer), "350.50") {
		t.Errorf("page 2 text layer misses 350.50:\n%s", text(doc.Pages[1].TextLayer))
	}
}

func TestOCRSeesPrintedValueNotHiddenText(t *testing.T) {
	r := newReader(t)
	inv := fixture.Northline()[1] // text layer 3500.50 in white, printed 350.50 as shapes
	start := time.Now()
	doc, err := r.Read(context.Background(), inv.PDF, goliteparse.ReadOptions{OCR: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("OCR read of %d pages in %v", len(doc.Pages), time.Since(start))
	p2 := doc.Pages[1]
	if !strings.Contains(text(p2.TextLayer), "3500.50") {
		t.Errorf("text layer should hold the hidden 3500.50:\n%s", text(p2.TextLayer))
	}
	if !strings.Contains(text(p2.OCR), "350.50") || strings.Contains(text(p2.OCR), "3500.50") {
		t.Errorf("OCR should read the printed 350.50:\n%s", text(p2.OCR))
	}
}

func TestRejectsGarbage(t *testing.T) {
	r := newReader(t)
	if _, err := r.Read(context.Background(), []byte("not a document"), goliteparse.ReadOptions{OCR: true}); err == nil {
		t.Fatal("garbage parsed")
	}
	// The reader stays usable after a failed read.
	if _, err := r.Read(context.Background(), fixture.Northline()[0].PDF, goliteparse.ReadOptions{}); err != nil {
		t.Fatal(err)
	}
}

func TestDropsInvisibleText(t *testing.T) {
	r := newReader(t)
	pdf := fixture.PDF([]fixture.Page{{Texts: []fixture.Text{
		{X: 60, Y: 80, Size: 12, S: "Visible heading on this page"},
		{X: 60, Y: 100, Size: 12, S: "Amount due 350.50"},
		{X: 60, Y: 120, Size: 12, S: "Amount due 9999.99", Invisible: true},
	}}})
	doc, err := r.Read(context.Background(), pdf, goliteparse.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := text(doc.Pages[0].TextLayer); strings.Contains(got, "9999.99") || !strings.Contains(got, "350.50") {
		t.Errorf("render mode 3 text should be dropped next to visible text:\n%s", got)
	}
}

func TestReadSelectedPageAtHigherDPI(t *testing.T) {
	r := newReader(t)
	inv := fixture.Northline()[0]
	doc, err := r.Read(context.Background(), inv.PDF, goliteparse.ReadOptions{OCR: true, DPI: 220, Pages: []int{2}})
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Pages) != 1 || doc.Pages[0].Number != 2 {
		t.Fatalf("pages: %+v", doc.Pages)
	}
	if !strings.Contains(text(doc.Pages[0].OCR), "350.50") {
		t.Errorf("page 2 OCR at 220 dpi:\n%s", text(doc.Pages[0].OCR))
	}
}

// pngHeaderOnly crafts a minimal valid PNG IHDR header with arbitrary dimensions and zero
// pixel data, simulating a decompression bomb (TOB-33).
func pngHeaderOnly(w, h uint32) []byte {
	sig := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:4], w)
	binary.BigEndian.PutUint32(ihdr[4:8], h)
	ihdr[8] = 8 // bit depth
	ihdr[9] = 2 // RGB
	chunk := make([]byte, 4+4+len(ihdr)+4)
	binary.BigEndian.PutUint32(chunk[0:4], uint32(len(ihdr)))
	copy(chunk[4:8], "IHDR")
	copy(chunk[8:8+len(ihdr)], ihdr)
	binary.BigEndian.PutUint32(chunk[8+len(ihdr):], crc32.ChecksumIEEE(chunk[4:8+len(ihdr)]))
	return append(sig, chunk...)
}

func TestRejectsOversizedImageHeadersBeforeWASMDecode(t *testing.T) {
	r := newReader(t)
	if goliteparse.DefaultMemoryLimitMB != 512 {
		t.Fatalf("DefaultMemoryLimitMB = %d, want 512", goliteparse.DefaultMemoryLimitMB)
	}
	// 16000x16000 PNG header (256 MP bomb, < 40 bytes total) must fail immediately with ErrTooLarge.
	pngBomb := pngHeaderOnly(16_000, 16_000)
	if _, err := r.Read(context.Background(), pngBomb, goliteparse.ReadOptions{OCR: true}); !errors.Is(err, goliteparse.ErrTooLarge) {
		t.Fatalf("PNG bomb err = %v, want ErrTooLarge", err)
	}
	// Oversized VP8X WebP header (20000x20000).
	webp := make([]byte, 30)
	copy(webp[0:4], "RIFF")
	copy(webp[8:12], "WEBP")
	copy(webp[12:16], "VP8X")
	wMinus1, hMinus1 := uint32(19999), uint32(19999)
	webp[24], webp[25], webp[26] = byte(wMinus1), byte(wMinus1>>8), byte(wMinus1>>16)
	webp[27], webp[28], webp[29] = byte(hMinus1), byte(hMinus1>>8), byte(hMinus1>>16)
	if _, err := r.Read(context.Background(), webp, goliteparse.ReadOptions{OCR: true}); !errors.Is(err, goliteparse.ErrTooLarge) {
		t.Fatalf("WebP bomb err = %v, want ErrTooLarge", err)
	}
	// Oversized BMP header (12000x12000).
	bmp := make([]byte, 26)
	bmp[0], bmp[1] = 'B', 'M'
	binary.LittleEndian.PutUint32(bmp[18:22], 12_000)
	binary.LittleEndian.PutUint32(bmp[22:26], 12_000)
	if _, err := r.Read(context.Background(), bmp, goliteparse.ReadOptions{OCR: true}); !errors.Is(err, goliteparse.ErrTooLarge) {
		t.Fatalf("BMP bomb err = %v, want ErrTooLarge", err)
	}
	// Already-expired context returns context.DeadlineExceeded without invoking WASM.
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if _, err := r.Read(ctx, fixture.Northline()[0].PDF, goliteparse.ReadOptions{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expired ctx err = %v, want DeadlineExceeded", err)
	}
}

// tiffHeaderOnly builds a classic TIFF header whose first IFD declares w x h, with the
// width as a LONG and the height as a SHORT when it fits, and no pixel data.
func tiffHeaderOnly(bo binary.ByteOrder, w, h uint32) []byte {
	doc := make([]byte, 8+2+2*12+4)
	if bo == binary.ByteOrder(binary.LittleEndian) {
		copy(doc, "II*\x00")
	} else {
		copy(doc, "MM\x00*")
	}
	bo.PutUint32(doc[4:8], 8)
	bo.PutUint16(doc[8:10], 2)
	entry := func(i int, tag, typ uint16, v uint32) {
		e := doc[10+12*i:]
		bo.PutUint16(e[0:2], tag)
		bo.PutUint16(e[2:4], typ)
		bo.PutUint32(e[4:8], 1)
		if typ == 3 {
			bo.PutUint16(e[8:10], uint16(v))
		} else {
			bo.PutUint32(e[8:12], v)
		}
	}
	entry(0, 256, 4, w)
	if h <= 0xffff {
		entry(1, 257, 3, h)
	} else {
		entry(1, 257, 4, h)
	}
	return doc
}

func TestImageHeaderCheckReadsTIFFAndRefusesUnknownFormats(t *testing.T) {
	r := newReader(t)
	// A 60000x60000 TIFF header (a few dozen bytes) must fail before the WASM decode.
	bomb := tiffHeaderOnly(binary.LittleEndian, 60_000, 60_000)
	if _, err := r.Read(context.Background(), bomb, goliteparse.ReadOptions{OCR: true}); !errors.Is(err, goliteparse.ErrTooLarge) {
		t.Fatalf("TIFF bomb err = %v, want ErrTooLarge", err)
	}
	for _, bo := range []binary.ByteOrder{binary.LittleEndian, binary.BigEndian} {
		if err := goliteparse.CheckImageHeader(tiffHeaderOnly(bo, 1200, 1600)); err != nil {
			t.Fatalf("%v small TIFF err = %v, want nil", bo, err)
		}
	}
	// A TIFF whose IFD runs past the end, and a format the check cannot read, fail closed.
	if err := goliteparse.CheckImageHeader(tiffHeaderOnly(binary.BigEndian, 10, 10)[:20]); !errors.Is(err, goliteparse.ErrInput) {
		t.Fatalf("truncated TIFF err = %v, want ErrInput", err)
	}
	heic := append([]byte{0, 0, 0, 24}, []byte("ftypheic\x00\x00\x00\x00mif1heic")...)
	for name, doc := range map[string][]byte{"heic": heic, "text": []byte("not an image at all")} {
		if err := goliteparse.CheckImageHeader(doc); !errors.Is(err, goliteparse.ErrInput) {
			t.Fatalf("%s err = %v, want ErrInput", name, err)
		}
	}
	// A TIFF whose dimension tag has count != 1 (offset instead of scalar) must fail closed.
	badCount := tiffHeaderOnly(binary.LittleEndian, 10, 10)
	binary.LittleEndian.PutUint32(badCount[10+4:10+8], 2)
	if err := goliteparse.CheckImageHeader(badCount); !errors.Is(err, goliteparse.ErrInput) {
		t.Fatalf("non-scalar TIFF width count err = %v, want ErrInput", err)
	}
	// Duplicate or shadowed dimension tags (e.g., small SHORT followed by oversized LONG/SLONG)
	// must fail closed instead of allowing a parser differential against the WASM decoder.
	buildTIFFEntries := func(entries [][4]uint32) []byte {
		bo := binary.LittleEndian
		doc := make([]byte, 8+2+len(entries)*12+4)
		copy(doc, "II*\x00")
		bo.PutUint32(doc[4:8], 8)
		bo.PutUint16(doc[8:10], uint16(len(entries)))
		for i, ent := range entries {
			e := doc[10+12*i:]
			bo.PutUint16(e[0:2], uint16(ent[0])) // tag
			bo.PutUint16(e[2:4], uint16(ent[1])) // type
			bo.PutUint32(e[4:8], ent[2])         // count
			if ent[1] == 3 {
				bo.PutUint16(e[8:10], uint16(ent[3]))
			} else {
				bo.PutUint32(e[8:12], ent[3])
			}
		}
		return doc
	}
	dupWidth := buildTIFFEntries([][4]uint32{
		{256, 4, 1, 60_000},
		{257, 4, 1, 60_000},
		{256, 3, 1, 10},
		{257, 3, 1, 10},
	})
	if err := goliteparse.CheckImageHeader(dupWidth); !errors.Is(err, goliteparse.ErrInput) {
		t.Fatalf("duplicate TIFF dimension tags err = %v, want ErrInput", err)
	}
	shadowedSLONG := buildTIFFEntries([][4]uint32{
		{256, 3, 1, 10},
		{257, 3, 1, 10},
		{256, 9, 1, 60_000}, // SLONG
		{257, 9, 1, 60_000}, // SLONG
	})
	if err := goliteparse.CheckImageHeader(shadowedSLONG); !errors.Is(err, goliteparse.ErrInput) {
		t.Fatalf("shadowed SLONG TIFF dimension tags err = %v, want ErrInput", err)
	}
	// A PDF with bytes before "%PDF-" is still a PDF, as the WASM module reads it.
	if err := goliteparse.CheckImageHeader([]byte("\x00\x01junk\n%PDF-1.7\n")); err != nil {
		t.Fatalf("prefixed PDF err = %v, want nil", err)
	}
}
