//go:build mobile

package docread

// The mobile build (Proposal DA-123) reads documents with LlamaParse (DA-121), so it leaves out the
// on-device reader: goliteparse's WebAssembly module, its OCR model and the wazero runtime. This
// file keeps the package's API: the types and limits that stored documents use, and a Reader that
// reads nothing.

import (
	"context"
	"errors"
	"time"
)

// Limits for one document, as in the desktop build.
const (
	MaxBytes    = 20 << 20
	MaxPages    = 20
	PageTimeout = 90 * time.Second
	MaxTimeout  = 15 * time.Minute
)

// Document, Page and Line are goliteparse's types, field for field and tag for tag, so a
// stored document reads the same in both builds.
type Document struct {
	Kind   string `json:"kind"`
	Pages  []Page `json:"pages"`
	Engine string `json:"engine"`
}

type Page struct {
	Number    int     `json:"number"`
	Width     float64 `json:"width"`
	Height    float64 `json:"height"`
	TextLayer []Line  `json:"text_layer"`
	OCR       []Line  `json:"ocr"`
	Render    []byte  `json:"render,omitempty"`
}

type Line struct {
	Text       string  `json:"text"`
	X          float64 `json:"x"`
	Y          float64 `json:"y"`
	Width      float64 `json:"width"`
	Height     float64 `json:"height"`
	Confidence float64 `json:"confidence"`
}

var (
	ErrTooLarge      = errors.New("docread: document too large")
	ErrUnreadable    = errors.New("docread: unreadable document")
	ErrTimeout       = errors.New("docread: reading took too long")
	ErrCannotEnhance = errors.New("docread: image format cannot be enhanced")
)

// Reader reads nothing in the mobile build.
type Reader struct{}

func (d *Reader) ReadTextLayer(context.Context, []byte) (*Document, error) {
	return nil, ErrUnreadable
}

func (d *Reader) ReadOCR(context.Context, []byte, []int, int) (*Document, error) {
	return nil, ErrUnreadable
}

func (d *Reader) ReadPage(context.Context, []byte, int, int) (*Page, error) {
	return nil, ErrUnreadable
}

func (d *Reader) ReadEnhancedImage(context.Context, []byte, int) (*Page, error) {
	return nil, ErrCannotEnhance
}

func (d *Reader) Close(context.Context) error { return nil }
