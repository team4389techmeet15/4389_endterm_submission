# goliteparse

Read PDFs and images from Go, on every OS Go supports, with no cgo, no native library and
no helper process. It runs [LiteParse](https://github.com/run-llama/liteparse) compiled to
WebAssembly with [wazero](https://wazero.io), and OCR with LiteParse's ocria-nano models.

```go
models, _ := goliteparse.ModelsBundle()
r, err := goliteparse.New(ctx, goliteparse.Options{Models: models})
if err != nil {
	return err
}
defer r.Close(ctx)

doc, err := r.Read(ctx, pdfOrImageBytes, goliteparse.ReadOptions{OCR: true})
for _, p := range doc.Pages {
	fmt.Println(p.Number, len(p.TextLayer), len(p.OCR))
}
```

## Two readings, never merged

Each PDF page comes back with two independent readings:

- `TextLayer`: the text embedded in the PDF, read with OCR off.
- `OCR`: OCR of the rendered page alone.

An image has the OCR reading only. A caller that needs one value compares the two itself.
To confirm a value that one reading got wrong, read a page again on its own, for example at a
higher DPI: `ReadOptions{OCR: true, DPI: 300, Pages: []int{2}}`.
A PDF can show one number and carry another in its text layer (white text, a remapped font),
and a merged reading would hide that.

LiteParse drops invisible text (render mode 3) on pages where visible text dominates, so a
value hidden that way never reaches `TextLayer`.

## Isolation

The module runs with no file system, no network, no arguments and no environment. It sees
only the bytes passed to `Read`. Each reader has a memory limit (`Options.MemoryLimitMB`,
default 2048), and a call stops when its context ends. A trap drops the instance; the next
call starts a fresh one.

## Performance

`go run ./cmd/glp-bench` reads the synthetic invoices of `fixture` (see `bench/`). On an M-series
Mac, compiling the module takes about 7.5 s once per process, and OCR about 8.5 s per page at
150 DPI. Without OCR, a text-layer read of a 2-page PDF takes about 1.2 s.

## Building the module

`scripts/build-wasm.sh` rebuilds `wasm/goliteparse.wasm.gz` from `rust/`:

1. vendors LiteParse 2.21.2 from crates.io (checksum pinned) and applies
   `rust/patches/liteparse-wasi.patch`, which drops reqwest on wasm32;
2. builds the `wasm32-wasip1` reactor with SIMD;
3. rewrites PDFium's legacy exception handling as exnref with binaryen's `wasm-opt`, because
   wazero supports only exnref;
4. records the sha256 of the module and compresses it.

Needs `rustup target add wasm32-wasip1` and binaryen. `scripts/fetch-models.sh` rebuilds the
model bundle from the pinned ocria-nano files.

The module ships gzip-compressed (8 MB instead of 25 MB) so the repository stays small and
`go get` works without Git LFS. `New` decompresses it in memory and checks its hash.

## License

Apache-2.0. See `NOTICE` for the components inside the module and the model bundle.
