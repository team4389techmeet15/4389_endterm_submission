package docread

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"testing"

	"github.com/no-one9999/goliteparse"
)

func encodePNG(t *testing.T, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode: %v", err)
	}
	return buf.Bytes()
}

// gifWithFrame writes a GIF whose logical screen is screenW x screenH and whose one frame
// is frameW x frameH: the header passes the size checks while the decoded image is empty,
// which once divided by zero in ReadEnhancedImage.
func gifWithFrame(screenW, screenH, frameW, frameH uint16) []byte {
	b := []byte("GIF89a")
	b = append(b, byte(screenW), byte(screenW>>8), byte(screenH), byte(screenH>>8))
	b = append(b, 0x80, 0, 0) // global color table of 2 entries
	b = append(b, 0, 0, 0, 255, 255, 255)
	b = append(b, 0x2c, 0, 0, 0, 0, byte(frameW), byte(frameW>>8), byte(frameH), byte(frameH>>8), 0)
	b = append(b, 2, 1, 0x2c, 0) // LZW minimum code size 2: a clear code, then end of data
	return append(b, 0x3b)
}

// The enhancer refuses a crafted photo before decoding its pixels, and a damaged file
// never panics the app (VHA-020).
func TestDecodeBoundedRefusesBombsAndEmptyImages(t *testing.T) {
	for name, tc := range map[string]struct {
		data []byte
		want error
	}{
		"zero size png":        {pngBombHeader(0, 0), ErrCannotEnhance},
		"zero width png":       {pngBombHeader(0, 10), ErrCannotEnhance},
		"over the side cap":    {pngBombHeader(uint32(goliteparse.MaxImageSide)+1, 10), ErrTooLarge},
		"over the pixel cap":   {pngBombHeader(6500, 6000), ErrTooLarge},
		"header only":          {pngBombHeader(100, 100), ErrCannotEnhance},
		"not an image":         {[]byte("%PDF-1.4"), ErrCannotEnhance},
		"empty":                {nil, ErrCannotEnhance},
		"gif with empty frame": {gifWithFrame(4, 4, 0, 0), ErrCannotEnhance},
	} {
		t.Run(name, func(t *testing.T) {
			img, err := decodeBounded(tc.data)
			if img != nil {
				t.Fatalf("decoded %v", img.Bounds())
			}
			if err == nil {
				t.Fatal("no error")
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}

	small := image.NewRGBA(image.Rect(0, 0, 3, 2))
	img, err := decodeBounded(encodePNG(t, small))
	if err != nil || img.Bounds().Dx() != 3 || img.Bounds().Dy() != 2 {
		t.Fatalf("small photo: %v, %v", img, err)
	}
}

func TestReadEnhancedImageRefusesEmptyImageWithoutPanic(t *testing.T) {
	var r Reader
	t.Cleanup(func() { _ = r.Close(context.Background()) })
	for _, data := range [][]byte{pngBombHeader(0, 0), gifWithFrame(4, 4, 0, 0)} {
		for _, scale := range []int{0, 1, 4} {
			if _, err := r.ReadEnhancedImage(context.Background(), data, scale); err == nil {
				t.Fatalf("scale %d: no error", scale)
			}
		}
	}
	if _, err := r.ReadEnhancedImage(context.Background(), make([]byte, MaxBytes+1), 2); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("oversized file: %v", err)
	}
}

func TestCheckSize(t *testing.T) {
	for _, tc := range []struct {
		w, h int
		want error
	}{
		{1, 1, nil}, {maxEnhancedSide, maxEnhancedSide, nil}, {0, 5, ErrCannotEnhance}, {5, 0, ErrCannotEnhance},
		{-1, 5, ErrCannotEnhance}, {goliteparse.MaxImageSide + 1, 1, ErrTooLarge}, {maxEnhancedSide + 1, maxEnhancedSide, ErrTooLarge},
	} {
		if got := checkSize(tc.w, tc.h); !errors.Is(got, tc.want) {
			t.Errorf("checkSize(%d, %d) = %v, want %v", tc.w, tc.h, got, tc.want)
		}
	}
}

// enhance scales by the factor, converts to gray, and stretches contrast to the full range.
func TestEnhanceScalesAndStretchesContrast(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 100, 2))
	for x := 0; x < 100; x++ {
		v := uint8(100 + x)
		src.Set(x, 0, color.RGBA{v, v, v, 255})
		src.Set(x, 1, color.RGBA{v, v, v, 255})
	}
	out := enhance(src, 3)
	if out.Bounds().Dx() != 300 || out.Bounds().Dy() != 6 {
		t.Fatalf("bounds = %v, want 300x6", out.Bounds())
	}
	lo, hi := uint8(255), uint8(0)
	for _, v := range out.Pix {
		lo, hi = min(lo, v), max(hi, v)
	}
	if lo != 0 || hi != 255 {
		t.Fatalf("contrast range = %d..%d, want 0..255", lo, hi)
	}
	flat := image.NewGray(image.Rect(0, 0, 2, 2))
	if got := enhance(flat, 1); got.Bounds().Dx() != 2 {
		t.Fatalf("flat image bounds = %v", got.Bounds())
	}
}

func TestClamp(t *testing.T) {
	if clamp(-1, 0, 5) != 0 || clamp(9, 0, 5) != 5 || clamp(3, 0, 5) != 3 {
		t.Fatal("clamp")
	}
}
