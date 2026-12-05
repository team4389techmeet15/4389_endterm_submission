//go:build !mobile

// Package docread reads attached PDFs and images. It runs LiteParse compiled to
// WebAssembly through goliteparse and wazero, inside the app process, with no file
// system, no network and a fixed memory limit. It is the only package that imports
// goliteparse or wazero (internal/archtest).
//
// Every PDF page has two readings that are never merged: the embedded text layer, and
// OCR of the rendered page. An image has the OCR reading only.
package docread

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/no-one9999/goliteparse"
)

// Limits for one document.
const (
	MaxBytes = 20 << 20
	MaxPages = 20
	// MaxMemoryMB caps the WASM linear memory allocated by goliteparse (TOB-33).
	MaxMemoryMB uint32 = 512
	// PageTimeout is the time one page may take, OCR included; a dense form page takes
	// about a minute on a laptop. A read may take MaxTimeout at most.
	PageTimeout = 90 * time.Second
	MaxTimeout  = 15 * time.Minute
	dpi         = 150
)

// Line, Page and Document are the reader's output types.
type (
	Line     = goliteparse.Line
	Page     = goliteparse.Page
	Document = goliteparse.Document
)

var (
	// ErrTooLarge reports an input above MaxBytes.
	ErrTooLarge = errors.New("docread: document too large")
	// ErrUnreadable reports an input the reader cannot parse.
	ErrUnreadable = errors.New("docread: unreadable document")
	// ErrTimeout reports a read that did not finish in time.
	ErrTimeout = errors.New("docread: reading took too long")
)

// Reader reads documents. The zero value is ready; the module compiles on first use.
type Reader struct {
	once sync.Once
	r    *goliteparse.Reader
	err  error
}

func (d *Reader) init(ctx context.Context) error {
	d.once.Do(func() {
		models, err := goliteparse.ModelsBundle()
		if err != nil {
			d.err = err
			return
		}
		d.r, d.err = goliteparse.New(ctx, goliteparse.Options{
			Models:        models,
			MemoryLimitMB: MaxMemoryMB,
			MaxInputBytes: MaxBytes,
		})
	})
	return d.err
}

// ReadTextLayer returns the embedded text of every PDF page, up to MaxPages, with OCR off.
// It is fast: about a second for a whole document. An image comes back with one empty page.
func (d *Reader) ReadTextLayer(ctx context.Context, data []byte) (*Document, error) {
	if len(data) > MaxBytes {
		return nil, ErrTooLarge
	}
	if err := ctx.Err(); err != nil {
		return nil, mapError(err)
	}
	if err := goliteparse.CheckImageHeader(data); err != nil {
		return nil, mapError(err)
	}
	if err := d.init(context.WithoutCancel(ctx)); err != nil {
		return nil, err
	}
	doc, err := d.r.Read(ctx, data, goliteparse.ReadOptions{MaxPages: MaxPages})
	if err != nil {
		return nil, mapError(err)
	}
	return doc, nil
}

// ReadOCR returns the OCR reading of the given 1-based pages; nil pages means every page.
// The deadline grows with the number of pages, up to MaxTimeout.
func (d *Reader) ReadOCR(ctx context.Context, data []byte, pages []int, total int) (*Document, error) {
	if len(data) > MaxBytes {
		return nil, ErrTooLarge
	}
	if err := ctx.Err(); err != nil {
		return nil, mapError(err)
	}
	if err := goliteparse.CheckImageHeader(data); err != nil {
		return nil, mapError(err)
	}
	if err := d.init(context.WithoutCancel(ctx)); err != nil {
		return nil, err
	}
	n := len(pages)
	if pages == nil {
		n = total
	}
	ctx, cancel := context.WithTimeout(ctx, min(MaxTimeout, PageTimeout*time.Duration(max(n, 1))))
	defer cancel()
	doc, err := d.r.Read(ctx, data, goliteparse.ReadOptions{OCR: true, DPI: dpi, MaxPages: MaxPages, Pages: pages})
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return nil, ErrTimeout
	}
	if err != nil {
		return nil, mapError(err)
	}
	return doc, nil
}

func mapError(err error) error {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return ErrTimeout
	case errors.Is(err, goliteparse.ErrTooLarge):
		return ErrTooLarge
	case errors.Is(err, goliteparse.ErrInput):
		return ErrUnreadable
	}
	return err
}

// Close releases the module.
func (d *Reader) Close(ctx context.Context) error {
	if d.r == nil {
		return nil
	}
	return d.r.Close(ctx)
}
