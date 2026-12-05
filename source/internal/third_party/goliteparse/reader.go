// Package goliteparse reads PDFs and images with LiteParse compiled to WebAssembly and
// run by wazero. It needs no cgo, no native library and no helper process, so one build
// works on every OS that Go supports.
//
// The module runs with no file system, no network and no wall clock: it sees only the
// bytes passed to Read. Each call has a memory limit and stops when its context ends.
package goliteparse

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"math"
	"sync"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
)

// The module ships gzip-compressed (about 8 MB instead of 25 MB). The pinned hash is of
// the uncompressed module.
//
//go:embed wasm/goliteparse.wasm.gz
var moduleGzip []byte

//go:embed wasm/goliteparse.wasm.sha256
var moduleSHA256 string

// maxModuleBytes bounds the decompressed module.
const maxModuleBytes = 64 << 20

func loadModule() ([]byte, error) {
	zr, err := gzip.NewReader(bytes.NewReader(moduleGzip))
	if err != nil {
		return nil, fmt.Errorf("%w: embedded module: %v", ErrModule, err)
	}
	wasm, err := io.ReadAll(io.LimitReader(zr, maxModuleBytes+1))
	if err != nil || len(wasm) > maxModuleBytes {
		return nil, fmt.Errorf("%w: embedded module does not decompress", ErrModule)
	}
	sum := sha256.Sum256(wasm)
	if hex.EncodeToString(sum[:]) != string(bytes.TrimSpace([]byte(moduleSHA256))) {
		return nil, fmt.Errorf("%w: embedded module hash mismatch", ErrModule)
	}
	return wasm, nil
}

var (
	// ErrInput reports a document the reader cannot parse.
	ErrInput = errors.New("goliteparse: unreadable document")
	// ErrTooLarge reports an input above Options.MaxInputBytes.
	ErrTooLarge = errors.New("goliteparse: document too large")
	// ErrModule reports a module that does not match its pinned hash or traps.
	ErrModule = errors.New("goliteparse: module failure")
	// ErrClosed reports a Reader used after Close.
	ErrClosed = errors.New("goliteparse: reader closed")
)

// Limits applied before a document enters the WASM module.
const (
	// DefaultMemoryLimitMB caps WASM linear memory when Options.MemoryLimitMB is zero (TOB-33).
	DefaultMemoryLimitMB uint32 = 512
	// MaxImageSide and MaxImagePixels reject decompression bombs from image headers before decoding pixels.
	MaxImageSide   = 10_000
	MaxImagePixels = 40_000_000
)

// Options configures a Reader.
type Options struct {
	// Models is the ocria-nano model bundle (ModelsBundle). Without it, OCR is unavailable
	// and Read with OCR returns ErrInput.
	Models []byte
	// MemoryLimitMB caps the module's linear memory. Zero means DefaultMemoryLimitMB (512).
	MemoryLimitMB uint32
	// MaxInputBytes rejects larger inputs before the module sees them. Zero means 20 MB.
	MaxInputBytes int
	// Interpreter runs the module without compiling it to machine code. It is slower, and
	// needed only where the process may not map executable memory.
	Interpreter bool
}

// Reader parses documents. It is safe for concurrent use; calls run one at a time.
type Reader struct {
	mu       sync.Mutex
	opts     Options
	runtime  wazero.Runtime
	compiled wazero.CompiledModule
	inst     api.Module
	closed   bool
}

// compiledModules is shared by every Reader in the process, so the ~23 MiB module is
// compiled once, not once per Reader (each app API and test made one).
var compiledModules = wazero.NewCompilationCache()

// New checks the embedded module against its pinned hash and compiles it once per process.
func New(ctx context.Context, opts Options) (*Reader, error) {
	moduleWasm, err := loadModule()
	if err != nil {
		return nil, err
	}
	if opts.MemoryLimitMB == 0 {
		opts.MemoryLimitMB = DefaultMemoryLimitMB
	}
	if opts.MaxInputBytes == 0 {
		opts.MaxInputBytes = 20 << 20
	}
	cfg := wazero.NewRuntimeConfigCompiler()
	if opts.Interpreter {
		cfg = wazero.NewRuntimeConfigInterpreter()
	}
	cfg = cfg.
		WithCoreFeatures(api.CoreFeaturesV2 | experimental.CoreFeaturesExceptionHandling).
		WithMemoryLimitPages(opts.MemoryLimitMB * 16). // 64 KiB pages
		WithCloseOnContextDone(true).
		WithCompilationCache(compiledModules)
	rt := wazero.NewRuntimeWithConfig(ctx, cfg)
	if _, err := wasi_snapshot_preview1.Instantiate(ctx, rt); err != nil {
		rt.Close(ctx)
		return nil, fmt.Errorf("%w: wasi: %v", ErrModule, err)
	}
	compiled, err := rt.CompileModule(ctx, moduleWasm)
	if err != nil {
		rt.Close(ctx)
		return nil, fmt.Errorf("%w: compile: %v", ErrModule, err)
	}
	return &Reader{opts: opts, runtime: rt, compiled: compiled}, nil
}

// Close releases the runtime.
func (r *Reader) Close(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	return r.runtime.Close(ctx)
}

// Read parses one PDF or image. The format is detected from the bytes.
func (r *Reader) Read(ctx context.Context, doc []byte, opts ReadOptions) (*Document, error) {
	if len(doc) == 0 {
		return nil, ErrInput
	}
	if len(doc) > r.opts.MaxInputBytes {
		return nil, ErrTooLarge
	}
	if err := CheckImageHeader(doc); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if opts.DPI == 0 {
		opts.DPI = 150
	}
	if opts.MaxPages == 0 {
		opts.MaxPages = 20
	}
	if opts.OCR && len(r.opts.Models) == 0 {
		return nil, fmt.Errorf("%w: OCR requested without models", ErrInput)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, ErrClosed
	}
	inst, err := r.instance(ctx)
	if err != nil {
		return nil, err
	}
	pages := opts.Pages
	if pages == nil {
		pages = []int{}
	}
	req, _ := json.Marshal(map[string]any{"ocr": opts.OCR, "renders": opts.Renders, "dpi": opts.DPI, "max_pages": opts.MaxPages, "pages": pages})
	out, err := call(ctx, inst, "glp_read", doc, req)
	if err != nil {
		// A trap or a canceled context can leave the instance in any state: drop it.
		r.drop(ctx)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	var res struct {
		Error string    `json:"error"`
		Doc   *Document `json:"document"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		r.drop(ctx)
		return nil, fmt.Errorf("%w: result: %v", ErrModule, err)
	}
	if res.Error != "" || res.Doc == nil {
		return nil, fmt.Errorf("%w: %s", ErrInput, res.Error)
	}
	return res.Doc, nil
}

// instance returns the live module, instantiating it and loading the models when needed.
func (r *Reader) instance(ctx context.Context) (api.Module, error) {
	if r.inst != nil {
		return r.inst, nil
	}
	// No file system, no args and no environment are mounted. The module frees its
	// input buffers itself.
	cfg := wazero.NewModuleConfig().WithName("").WithStartFunctions("_initialize")
	inst, err := r.runtime.InstantiateModule(ctx, r.compiled, cfg)
	if err != nil {
		return nil, fmt.Errorf("%w: instantiate: %v", ErrModule, err)
	}
	if len(r.opts.Models) > 0 {
		out, err := call(ctx, inst, "glp_load_models", r.opts.Models, nil)
		if err == nil && len(bytes.TrimSpace(out)) > 0 && string(bytes.TrimSpace(out)) != "ok" {
			err = fmt.Errorf("%w: models: %s", ErrModule, out)
		}
		if err != nil {
			inst.Close(ctx)
			return nil, err
		}
	}
	r.inst = inst
	return inst, nil
}

func (r *Reader) drop(ctx context.Context) {
	if r.inst != nil {
		r.inst.Close(ctx)
		r.inst = nil
	}
}

// call copies a and b into module memory, calls fn(aPtr, aLen, bPtr, bLen) -> u64 packed
// (ptr<<32 | len), copies the result out and frees every buffer.
func call(ctx context.Context, m api.Module, fn string, a, b []byte) ([]byte, error) {
	alloc, free, f := m.ExportedFunction("glp_alloc"), m.ExportedFunction("glp_free"), m.ExportedFunction(fn)
	if alloc == nil || free == nil || f == nil {
		return nil, fmt.Errorf("%w: missing export %s", ErrModule, fn)
	}
	put := func(p []byte) (uint64, error) {
		if len(p) == 0 {
			return 0, nil
		}
		res, err := alloc.Call(ctx, uint64(len(p)))
		if err != nil || res[0] == 0 {
			return 0, fmt.Errorf("%w: alloc %d bytes: %v", ErrModule, len(p), err)
		}
		if !m.Memory().Write(uint32(res[0]), p) {
			return 0, fmt.Errorf("%w: write out of range", ErrModule)
		}
		return res[0], nil
	}
	ap, err := put(a)
	if err != nil {
		return nil, err
	}
	bp, err := put(b)
	if err != nil {
		return nil, err
	}
	res, err := f.Call(ctx, ap, uint64(len(a)), bp, uint64(len(b)))
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %v", ErrModule, fn, err)
	}
	ptr, n := uint32(res[0]>>32), uint32(res[0])
	view, ok := m.Memory().Read(ptr, n)
	if !ok {
		return nil, fmt.Errorf("%w: result out of range", ErrModule)
	}
	out := bytes.Clone(view)
	_, _ = free.Call(ctx, uint64(ptr), uint64(n))
	return out, nil
}

// CheckImageHeader reads only the header of a non-PDF image input and rejects oversized
// dimensions before the WASM module initializes or decodes pixels (TOB-33). An image whose
// dimensions it cannot read is refused, so no format reaches the decoder unchecked.
func CheckImageHeader(doc []byte) error {
	// The same PDF test as the WASM module's read: "%PDF-" in the first 1024 bytes.
	if bytes.Contains(doc[:min(len(doc), 1024)], []byte("%PDF-")) {
		return nil
	}
	if cfg, _, err := image.DecodeConfig(bytes.NewReader(doc)); err == nil {
		return checkDimensions(cfg.Width, cfg.Height)
	}
	if w, h, ok := sniffWebPDimensions(doc); ok {
		return checkDimensions(w, h)
	}
	if w, h, ok := sniffBMPDimensions(doc); ok {
		return checkDimensions(w, h)
	}
	if w, h, ok := sniffTIFFDimensions(doc); ok {
		return checkDimensions(w, h)
	}
	return fmt.Errorf("%w: image format or dimensions not recognized", ErrInput)
}

func checkDimensions(w, h int) error {
	if w <= 0 || h <= 0 {
		return fmt.Errorf("%w: invalid image dimensions %dx%d", ErrInput, w, h)
	}
	if w > MaxImageSide || h > MaxImageSide || int64(w)*int64(h) > MaxImagePixels {
		return fmt.Errorf("%w: image dimensions %dx%d exceed limit", ErrTooLarge, w, h)
	}
	return nil
}

func sniffWebPDimensions(doc []byte) (int, int, bool) {
	if len(doc) < 30 || string(doc[0:4]) != "RIFF" || string(doc[8:12]) != "WEBP" {
		return 0, 0, false
	}
	switch string(doc[12:16]) {
	case "VP8 ":
		if len(doc) < 30 || doc[23] != 0x9d || doc[24] != 0x01 || doc[25] != 0x2a {
			return 0, 0, false
		}
		w := int(binary.LittleEndian.Uint16(doc[26:28]) & 0x3fff)
		h := int(binary.LittleEndian.Uint16(doc[28:30]) & 0x3fff)
		return w, h, true
	case "VP8L":
		if len(doc) < 25 || doc[20] != 0x2f {
			return 0, 0, false
		}
		bits := binary.LittleEndian.Uint32(doc[21:25])
		w := int(bits&0x3fff) + 1
		h := int((bits>>14)&0x3fff) + 1
		return w, h, true
	case "VP8X":
		if len(doc) < 30 {
			return 0, 0, false
		}
		w := int(uint32(doc[24])|uint32(doc[25])<<8|uint32(doc[26])<<16) + 1
		h := int(uint32(doc[27])|uint32(doc[28])<<8|uint32(doc[29])<<16) + 1
		return w, h, true
	default:
		return 0, 0, false
	}
}

// sniffTIFFDimensions reads ImageWidth (256) and ImageLength (257) from the first IFD of a
// classic TIFF, the image the decoder reads.
// shortcut: BigTIFF (magic 43) is refused as unrecognized; add it if users attach BigTIFF scans.
func sniffTIFFDimensions(doc []byte) (int, int, bool) {
	if len(doc) < 8 {
		return 0, 0, false
	}
	var bo binary.ByteOrder
	switch string(doc[0:4]) {
	case "II*\x00":
		bo = binary.LittleEndian
	case "MM\x00*":
		bo = binary.BigEndian
	default:
		return 0, 0, false
	}
	off := uint64(bo.Uint32(doc[4:8]))
	if off < 8 || off+2 > uint64(len(doc)) {
		return 0, 0, false
	}
	n := uint64(bo.Uint16(doc[off:]))
	var (
		w, h         int
		seenW, seenH bool
	)
	for i := uint64(0); i < n; i++ {
		e := off + 2 + 12*i
		if e+12 > uint64(len(doc)) {
			return 0, 0, false
		}
		tag := bo.Uint16(doc[e:])
		if tag != 256 && tag != 257 {
			continue
		}
		if bo.Uint32(doc[e+4:]) != 1 { // scalar dimension tags require count == 1
			return 0, 0, false
		}
		var v uint64
		switch bo.Uint16(doc[e+2:]) { // field type
		case 3: // SHORT
			v = uint64(bo.Uint16(doc[e+8:]))
		case 4: // LONG
			v = uint64(bo.Uint32(doc[e+8:]))
		default:
			return 0, 0, false
		}
		if v > uint64(math.MaxInt) {
			return 0, 0, false
		}
		switch tag {
		case 256:
			if seenW {
				return 0, 0, false
			}
			w, seenW = int(v), true
		case 257:
			if seenH {
				return 0, 0, false
			}
			h, seenH = int(v), true
		}
	}
	return w, h, seenW && seenH
}

func sniffBMPDimensions(doc []byte) (int, int, bool) {
	if len(doc) < 26 || doc[0] != 'B' || doc[1] != 'M' {
		return 0, 0, false
	}
	w := int(int32(binary.LittleEndian.Uint32(doc[18:22])))
	h := int(int32(binary.LittleEndian.Uint32(doc[22:26])))
	if h < 0 {
		h = -h
	}
	return w, h, true
}
