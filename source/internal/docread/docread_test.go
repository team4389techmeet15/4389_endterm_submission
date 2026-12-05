package docread

import (
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"testing"
	"time"
)

func pngBombHeader(w, h uint32) []byte {
	sig := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:4], w)
	binary.BigEndian.PutUint32(ihdr[4:8], h)
	ihdr[8] = 8
	ihdr[9] = 2
	chunk := make([]byte, 4+4+len(ihdr)+4)
	binary.BigEndian.PutUint32(chunk[0:4], uint32(len(ihdr)))
	copy(chunk[4:8], "IHDR")
	copy(chunk[8:8+len(ihdr)], ihdr)
	binary.BigEndian.PutUint32(chunk[8+len(ihdr):], crc32.ChecksumIEEE(chunk[4:8+len(ihdr)]))
	return append(sig, chunk...)
}

// TOB-33: docread enforces an explicit 512 MiB WASM memory cap, rejects oversized image
// headers before pixel decoding or WASM execution, and honors expired contexts immediately.
func TestReaderGuardsMemoryCapImageBombsAndDeadlines(t *testing.T) {
	if MaxMemoryMB != 512 {
		t.Fatalf("MaxMemoryMB = %d, want 512", MaxMemoryMB)
	}
	var r Reader
	t.Cleanup(func() { _ = r.Close(context.Background()) })

	bomb := pngBombHeader(16_000, 16_000)
	if _, err := r.ReadEnhancedImage(context.Background(), bomb, 2); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("ReadEnhancedImage(bomb) = %v, want ErrTooLarge", err)
	}
	if _, err := r.ReadTextLayer(context.Background(), bomb); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("ReadTextLayer(bomb) = %v, want ErrTooLarge", err)
	}
	if _, err := r.ReadOCR(context.Background(), bomb, nil, 1); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("ReadOCR(bomb) = %v, want ErrTooLarge", err)
	}

	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if _, err := r.ReadTextLayer(expired, []byte("%PDF-1.4\n")); !errors.Is(err, ErrTimeout) {
		t.Fatalf("ReadTextLayer(expired) = %v, want ErrTimeout", err)
	}
	if _, err := r.ReadPage(expired, []byte("%PDF-1.4\n"), 1, 220); !errors.Is(err, ErrTimeout) {
		t.Fatalf("ReadPage(expired) = %v, want ErrTimeout", err)
	}
	if _, err := r.ReadEnhancedImage(expired, bomb, 2); !errors.Is(err, ErrTimeout) {
		t.Fatalf("ReadEnhancedImage(expired) = %v, want ErrTimeout", err)
	}
}
