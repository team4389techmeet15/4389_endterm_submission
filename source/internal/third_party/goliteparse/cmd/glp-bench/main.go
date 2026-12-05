// Command glp-bench measures the reader on the synthetic Northline invoices: whether each
// printed value is read exactly by each reading, time per page, and peak memory.
//
//	go run ./cmd/glp-bench [-interp] [-dpi 150] [-runs 3] [-json out.json]
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"log"
	"math/rand/v2"
	"os"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/no-one9999/goliteparse"
	"github.com/no-one9999/goliteparse/fixture"
)

type result struct {
	Case       string            `json:"case"`
	Pages      int               `json:"pages"`
	MsPerPage  float64           `json:"ms_per_page"`
	OCRFound   map[string]bool   `json:"ocr_found"`
	TextFound  map[string]bool   `json:"text_layer_found"`
	OCRValue   map[string]string `json:"ocr_value_near_label,omitempty"`
	CER        float64           `json:"ocr_cer_vs_text_layer"`
	OCRLines   int               `json:"ocr_lines"`
	MeanConf   float64           `json:"ocr_mean_confidence"`
	ColdMs     float64           `json:"first_call_ms"`
	WarmMsMean float64           `json:"warm_call_ms_mean"`
}

func main() {
	interp := flag.Bool("interp", false, "use the wazero interpreter instead of the compiler")
	dpi := flag.Int("dpi", 150, "render DPI for OCR")
	runs := flag.Int("runs", 3, "warm runs per case")
	jsonOut := flag.String("json", "", "write results as JSON to this file")
	flag.Parse()
	ctx := context.Background()

	models, err := goliteparse.ModelsBundle()
	if err != nil {
		log.Fatal(err)
	}
	t0 := time.Now()
	r, err := goliteparse.New(ctx, goliteparse.Options{Models: models, Interpreter: *interp})
	if err != nil {
		log.Fatal(err)
	}
	defer r.Close(ctx)
	compile := time.Since(t0)

	type input struct {
		name string
		data []byte
		inv  fixture.Invoice
	}
	var inputs []input
	invoices := fixture.Northline()
	for _, inv := range invoices {
		inputs = append(inputs, input{inv.Name, inv.PDF, inv})
	}
	// Photos: each page of the clean invoice rendered, scaled down, noised and saved as JPEG.
	clean := invoices[0]
	doc, err := r.Read(ctx, clean.PDF, goliteparse.ReadOptions{Renders: true, DPI: 200})
	if err != nil {
		log.Fatal(err)
	}
	for _, p := range doc.Pages {
		photo, err := degrade(p.Render, int64(p.Number))
		if err != nil {
			log.Fatal(err)
		}
		inputs = append(inputs, input{fmt.Sprintf("northline-photo-page%d", p.Number), photo, clean})
	}

	var results []result
	for _, in := range inputs {
		opts := goliteparse.ReadOptions{OCR: true, DPI: *dpi}
		start := time.Now()
		d, err := r.Read(ctx, in.data, opts)
		if err != nil {
			log.Fatalf("%s: %v", in.name, err)
		}
		cold := time.Since(start)
		var warm time.Duration
		for i := 0; i < *runs; i++ {
			s := time.Now()
			if _, err := r.Read(ctx, in.data, opts); err != nil {
				log.Fatalf("%s: %v", in.name, err)
			}
			warm += time.Since(s)
		}
		warmMean := warm / time.Duration(max(*runs, 1))
		res := score(in.name, d, in.inv)
		res.ColdMs = ms(cold)
		res.WarmMsMean = ms(warmMean)
		res.MsPerPage = ms(warmMean) / float64(max(len(d.Pages), 1))
		results = append(results, res)
	}

	var ru syscall.Rusage
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
	peak := float64(ru.Maxrss) / (1 << 20) // bytes on darwin
	if runtime.GOOS == "linux" {
		peak = float64(ru.Maxrss) / (1 << 10) // KiB on linux
	}

	engine := "wazero compiler"
	if *interp {
		engine = "wazero interpreter"
	}
	fmt.Printf("# goliteparse OCR benchmark\n\n%s, %s/%s, %d CPUs, DPI %d, module compile %.0f ms, peak RSS %.0f MB\n\n",
		engine, runtime.GOOS, runtime.GOARCH, runtime.NumCPU(), *dpi, ms(compile), peak)
	fmt.Println("| Case | Pages | ms/page (warm) | first call ms | OCR fields exact | text-layer fields exact | OCR CER vs text layer | mean conf |")
	fmt.Println("|---|---|---|---|---|---|---|---|")
	for _, r := range results {
		fmt.Printf("| %s | %d | %.0f | %.0f | %s | %s | %s | %.2f |\n", r.Case, r.Pages, r.MsPerPage, r.ColdMs,
			tally(r.OCRFound), tally(r.TextFound), cer(r), r.MeanConf)
	}
	fmt.Println()
	for _, r := range results {
		var miss []string
		for k, ok := range r.OCRFound {
			if !ok {
				miss = append(miss, k)
			}
		}
		sort.Strings(miss)
		if len(miss) > 0 {
			fmt.Printf("- %s: OCR missed %s\n", r.Case, strings.Join(miss, ", "))
		}
		if v := r.OCRValue["amount_due"]; v != "" {
			fmt.Printf("- %s: OCR reads amount due as %q\n", r.Case, v)
		}
	}
	if *jsonOut != "" {
		b, _ := json.MarshalIndent(map[string]any{"engine": engine, "dpi": *dpi, "compile_ms": ms(compile), "peak_rss_mb": peak, "results": results}, "", "  ")
		if err := os.WriteFile(*jsonOut, b, 0o644); err != nil {
			log.Fatal(err)
		}
	}
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

func tally(m map[string]bool) string {
	if len(m) == 0 {
		return "n/a"
	}
	n := 0
	for _, ok := range m {
		if ok {
			n++
		}
	}
	return fmt.Sprintf("%d/%d", n, len(m))
}

func cer(r result) string {
	if r.CER < 0 {
		return "n/a"
	}
	return fmt.Sprintf("%.1f%%", r.CER*100)
}

// score checks each printed value against each reading. A value counts as read when one
// line holds it as a whole token.
func score(name string, d *goliteparse.Document, inv fixture.Invoice) result {
	res := result{Case: name, Pages: len(d.Pages), OCRFound: map[string]bool{}, TextFound: map[string]bool{}, OCRValue: map[string]string{}, CER: -1}
	var ocr, text []goliteparse.Line
	for _, p := range d.Pages {
		ocr = append(ocr, p.OCR...)
		text = append(text, p.TextLayer...)
	}
	isPhoto := strings.Contains(name, "photo")
	wanted := map[string]string{}
	for k, v := range inv.Fields {
		wanted[k] = v
	}
	for _, ph := range inv.Phrases {
		wanted["phrase:"+ph] = ph
	}
	if isPhoto {
		// A photo of one page holds only that page's values.
		page := strings.TrimPrefix(name[strings.LastIndex(name, "page"):], "page")
		onPage1 := map[string]bool{"subtotal": true, "tax": true, "phrase:Tax 9%": true}
		onPage2 := map[string]bool{"deposit": true, "amount_due": true, "phrase:Amount due": true, "phrase:Deposit paid": true}
		for k := range wanted {
			if (page == "1" && onPage2[k]) || (page == "2" && onPage1[k]) {
				delete(wanted, k)
			}
		}
	}
	for k, v := range wanted {
		res.OCRFound[k] = contains(ocr, v)
		if !isPhoto {
			tv := v
			if alt, ok := inv.TextLayer[k]; ok {
				tv = alt
			}
			res.TextFound[k] = contains(text, tv)
		}
	}
	res.OCRValue["amount_due"] = nearLabel(ocr, "Amount due")
	var conf float64
	for _, l := range ocr {
		conf += l.Confidence
	}
	res.OCRLines = len(ocr)
	if len(ocr) > 0 {
		res.MeanConf = conf / float64(len(ocr))
	}
	if !isPhoto && len(inv.TextLayer) == 0 && len(text) > 0 {
		a, b := joined(text), joined(ocr)
		res.CER = float64(levenshtein([]rune(a), []rune(b))) / float64(max(len([]rune(a)), 1))
	}
	return res
}

func contains(lines []goliteparse.Line, v string) bool {
	for _, l := range lines {
		for _, tok := range strings.Fields(l.Text) {
			if strings.Trim(tok, ",;:()") == v || strings.TrimPrefix(strings.Trim(tok, ",;:()"), "-") == strings.TrimPrefix(v, "-") {
				return true
			}
		}
		if strings.Contains(v, " ") && strings.Contains(l.Text, v) {
			return true
		}
	}
	return false
}

// nearLabel returns the last token of the OCR line nearest to the right of the label on
// the same baseline.
func nearLabel(lines []goliteparse.Line, label string) string {
	for _, l := range lines {
		if !strings.Contains(l.Text, label) {
			continue
		}
		if f := strings.Fields(l.Text); len(f) > 0 && strings.ContainsAny(f[len(f)-1], "0123456789") {
			return f[len(f)-1]
		}
		best, bestDx := "", 1e9
		for _, o := range lines {
			if o.X > l.X+l.Width-1 && abs(o.Y-l.Y) < l.Height && o.X-l.X < bestDx {
				best, bestDx = o.Text, o.X-l.X
			}
		}
		return best
	}
	return ""
}

func abs(f float64) float64 {
	if f < 0 {
		return -f
	}
	return f
}

func joined(lines []goliteparse.Line) string {
	var b strings.Builder
	for _, l := range lines {
		b.WriteString(strings.Join(strings.Fields(l.Text), " "))
		b.WriteByte(' ')
	}
	return strings.TrimSpace(b.String())
}

func levenshtein(a, b []rune) int {
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}

// degrade turns a page render into a phone-photo-like JPEG: 75% scale, a slight warm
// tint, sensor noise, and quality 55.
func degrade(pngBytes []byte, seed int64) ([]byte, error) {
	src, err := png.Decode(bytes.NewReader(pngBytes))
	if err != nil {
		return nil, err
	}
	b := src.Bounds()
	w, h := b.Dx()*3/4, b.Dy()*3/4
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	rng := rand.New(rand.NewPCG(uint64(seed), 7))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			r, g, bl, _ := src.At(b.Min.X+x*4/3, b.Min.Y+y*4/3).RGBA()
			n := int(rng.NormFloat64() * 10)
			clamp := func(v int) uint8 { return uint8(max(0, min(255, v))) }
			dst.Set(x, y, color.RGBA{clamp(int(r>>8) - 6 + n), clamp(int(g>>8) - 10 + n), clamp(int(bl>>8) - 22 + n), 255})
		}
	}
	var out bytes.Buffer
	if err := jpeg.Encode(&out, dst, &jpeg.Options{Quality: 55}); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}
