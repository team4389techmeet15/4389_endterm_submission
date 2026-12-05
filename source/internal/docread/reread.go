//go:build !mobile

package docread

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	_ "image/gif" // decoders for photos
	"image/jpeg"
	"image/png"
	"time"

	"github.com/no-one9999/goliteparse"
)

// ErrCannotEnhance reports an image format that the enhancer cannot decode, such as HEIC.
var ErrCannotEnhance = errors.New("docread: image format cannot be enhanced")

// maxEnhancedSide bounds the longest side of an enhanced image, in pixels.
const maxEnhancedSide = 6000

// maxEnhanceSourcePixels bounds the pixels of a photo that the enhancer decodes in the
// app's own process. Enhancing helps a small or blurred photo; a larger one gains nothing
// from scaling, and decoding it whole would cost hundreds of megabytes.
const maxEnhanceSourcePixels = maxEnhancedSide * maxEnhancedSide

// ReadPage reads the OCR of one PDF page again at the given DPI.
func (d *Reader) ReadPage(ctx context.Context, data []byte, page, dpi int) (*Page, error) {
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
	ctx, cancel := context.WithTimeout(ctx, 2*PageTimeout)
	defer cancel()
	doc, err := d.r.Read(ctx, data, goliteparse.ReadOptions{OCR: true, DPI: dpi, Pages: []int{page}})
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, ErrTimeout
		}
		return nil, mapError(err)
	}
	for i := range doc.Pages {
		if doc.Pages[i].Number == page {
			return &doc.Pages[i], nil
		}
	}
	return nil, ErrUnreadable
}

// ReadEnhancedImage reads a photo again after scaling it up by scale, converting it to
// grayscale and stretching its contrast. Line boxes come back in the original's points.
func (d *Reader) ReadEnhancedImage(ctx context.Context, data []byte, scale int) (*Page, error) {
	if len(data) > MaxBytes {
		return nil, ErrTooLarge
	}
	if err := ctx.Err(); err != nil {
		return nil, mapError(err)
	}
	img, err := decodeBounded(data)
	if err != nil {
		return nil, err
	}
	b := img.Bounds()
	if scale < 1 || max(b.Dx(), b.Dy())*scale > maxEnhancedSide {
		scale = max(1, maxEnhancedSide/max(b.Dx(), b.Dy()))
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, enhance(img, scale)); err != nil {
		return nil, err
	}
	if err := d.init(context.WithoutCancel(ctx)); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(scale)*PageTimeout)
	defer cancel()
	doc, err := d.r.Read(ctx, buf.Bytes(), goliteparse.ReadOptions{OCR: true})
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, ErrTimeout
		}
		return nil, mapError(err)
	}
	if len(doc.Pages) != 1 {
		return nil, ErrUnreadable
	}
	p := doc.Pages[0]
	f := float64(scale)
	p.Width, p.Height = p.Width/f, p.Height/f
	for i := range p.OCR {
		l := &p.OCR[i]
		l.X, l.Y, l.Width, l.Height = l.X/f, l.Y/f, l.Width/f, l.Height/f
	}
	return &p, nil
}

// decodeBounded decodes a photo in the app's process only after its header passes the
// size checks (TOB-33, VHA-020): an empty image, a side over MaxImageSide, or more than
// maxEnhanceSourcePixels pixels is refused before any pixel is decoded. The
// decoded bounds are checked again, since a GIF frame or a damaged file may decode to
// other bounds than its header states, and a decoder panic on a crafted file is an
// unreadable image, never a crash of the app.
func decodeBounded(data []byte) (img image.Image, err error) {
	defer func() {
		if recover() != nil {
			img, err = nil, ErrCannotEnhance
		}
	}()
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, ErrCannotEnhance
	}
	if err := checkSize(cfg.Width, cfg.Height); err != nil {
		return nil, err
	}
	img, _, err = image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, ErrCannotEnhance
	}
	if b := img.Bounds(); checkSize(b.Dx(), b.Dy()) != nil {
		return nil, checkSize(b.Dx(), b.Dy())
	}
	return img, nil
}

// checkSize refuses an empty image as unreadable and one over the enhancer's limits as
// too large.
func checkSize(w, h int) error {
	switch {
	case w <= 0 || h <= 0:
		return ErrCannotEnhance
	case w > goliteparse.MaxImageSide || h > goliteparse.MaxImageSide ||
		int64(w)*int64(h) > min(int64(goliteparse.MaxImagePixels), maxEnhanceSourcePixels):
		return ErrTooLarge
	}
	return nil
}

// enhance scales img up by scale with bilinear sampling, converts it to grayscale, and
// stretches the 1st to 99th percentile of brightness to the full range.
func enhance(img image.Image, scale int) *image.Gray {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	gray := image.NewGray(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			gray.SetGray(x, y, color.GrayModel.Convert(img.At(b.Min.X+x, b.Min.Y+y)).(color.Gray))
		}
	}
	var hist [256]int
	for _, v := range gray.Pix {
		hist[v]++
	}
	lo, hi, acc, n := 0, 255, 0, len(gray.Pix)
	for v := 0; v < 256; v++ {
		if acc += hist[v]; acc >= n/100 {
			lo = v
			break
		}
	}
	acc = 0
	for v := 255; v >= 0; v-- {
		if acc += hist[v]; acc >= n/100 {
			hi = v
			break
		}
	}
	if hi <= lo {
		lo, hi = 0, 255
	}
	out := image.NewGray(image.Rect(0, 0, w*scale, h*scale))
	for y := 0; y < h*scale; y++ {
		fy := (float64(y)+0.5)/float64(scale) - 0.5
		y0 := clamp(int(fy), 0, h-1)
		y1 := clamp(y0+1, 0, h-1)
		ty := fy - float64(y0)
		for x := 0; x < w*scale; x++ {
			fx := (float64(x)+0.5)/float64(scale) - 0.5
			x0 := clamp(int(fx), 0, w-1)
			x1 := clamp(x0+1, 0, w-1)
			tx := fx - float64(x0)
			v := (1-ty)*((1-tx)*float64(gray.GrayAt(x0, y0).Y)+tx*float64(gray.GrayAt(x1, y0).Y)) +
				ty*((1-tx)*float64(gray.GrayAt(x0, y1).Y)+tx*float64(gray.GrayAt(x1, y1).Y))
			s := (v - float64(lo)) * 255 / float64(hi-lo)
			out.SetGray(x, y, color.Gray{Y: uint8(clamp(int(s+0.5), 0, 255))})
		}
	}
	return out
}

func clamp(v, lo, hi int) int { return min(max(v, lo), hi) }

var _ = jpeg.Decode // registers the JPEG decoder for image.Decode
