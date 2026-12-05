package remote

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"accesslayer/internal/docread"
)

type fakeReader struct{ got []string }

func (f *fakeReader) ReadTextLayer(_ context.Context, data []byte) (*docread.Document, error) {
	f.got = append(f.got, "text:"+string(data))
	if string(data) == "bad" {
		return nil, docread.ErrUnreadable
	}
	return &docread.Document{Kind: "pdf", Pages: []docread.Page{{Number: 1, TextLayer: []docread.Line{{Text: "Total 42", Confidence: 1}}, Render: []byte("png")}}}, nil
}

func (f *fakeReader) ReadOCR(_ context.Context, data []byte, pages []int, total int) (*docread.Document, error) {
	f.got = append(f.got, "ocr")
	return &docread.Document{Kind: "pdf", Pages: []docread.Page{{Number: pages[0]}}}, nil
}

func (f *fakeReader) ReadPage(_ context.Context, _ []byte, page, dpi int) (*docread.Page, error) {
	return &docread.Page{Number: page, Width: float64(dpi)}, nil
}

func (f *fakeReader) ReadEnhancedImage(context.Context, []byte, int) (*docread.Page, error) {
	return nil, docread.ErrCannotEnhance
}

// memPoster sends requests to a Server in memory, with the Host header the helper expects.
type memPoster struct {
	s    *Server
	host string
}

func (m memPoster) Post(_ context.Context, path string, body []byte) (int, []byte, error) {
	r := httptest.NewRequest(http.MethodPost, "http://"+m.host+path, bytes.NewReader(body))
	r.Host = m.host
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	m.s.ServeHTTP(w, r)
	return w.Code, w.Body.Bytes(), nil
}

func key(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }

func TestRoundTrip(t *testing.T) {
	fr := &fakeReader{}
	s := NewServer(key(1), fr, 50123)
	c, err := NewClient(memPoster{s, "127.0.0.1:50123"}, key(1))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	doc, err := c.ReadTextLayer(ctx, []byte("%PDF"))
	if err != nil || doc.Pages[0].TextLayer[0].Text != "Total 42" || doc.Pages[0].Render != nil {
		t.Fatalf("text layer %+v %v", doc, err)
	}
	if doc, err := c.ReadOCR(ctx, []byte("%PDF"), []int{3}, 4); err != nil || doc.Pages[0].Number != 3 {
		t.Fatalf("ocr %+v %v", doc, err)
	}
	if p, err := c.ReadPage(ctx, []byte("%PDF"), 2, 300); err != nil || p.Number != 2 || p.Width != 300 {
		t.Fatalf("page %+v %v", p, err)
	}
	if _, err := c.ReadEnhancedImage(ctx, []byte("x"), 2); !errors.Is(err, docread.ErrCannotEnhance) {
		t.Fatalf("enhanced: %v", err)
	}
	if _, err := c.ReadTextLayer(ctx, []byte("bad")); !errors.Is(err, docread.ErrUnreadable) {
		t.Fatalf("unreadable: %v", err)
	}
	if _, err := c.ReadTextLayer(ctx, make([]byte, docread.MaxBytes+1)); !errors.Is(err, docread.ErrTooLarge) {
		t.Fatalf("too large: %v", err)
	}
}

// A helper without the key cannot pass the challenge, and one with it never reads a
// document that comes without the key, with a used nonce, or to another port.
func TestAuthentication(t *testing.T) {
	fr := &fakeReader{}
	s := NewServer(key(1), fr, 50123)
	impostor, _ := NewClient(memPoster{NewServer(key(2), fr, 50123), "127.0.0.1:50123"}, key(1))
	if _, err := impostor.ReadTextLayer(context.Background(), []byte("%PDF")); !errors.Is(err, ErrAuth) {
		t.Fatalf("impostor helper: %v", err)
	}
	wrong, _ := NewClient(memPoster{s, "127.0.0.1:50123"}, key(2))
	if _, err := wrong.ReadTextLayer(context.Background(), []byte("%PDF")); err == nil {
		t.Fatal("a client without the key was served")
	}
	other, _ := NewClient(memPoster{s, "127.0.0.1:9999"}, key(1))
	if _, err := other.ReadTextLayer(context.Background(), []byte("%PDF")); err == nil {
		t.Fatal("a request for another host was served")
	}
	if len(fr.got) != 0 {
		t.Fatalf("the reader read %v", fr.got)
	}
	// A nonce works once.
	n := s.newNonce()
	if !s.takeNonce(n) || s.takeNonce(n) {
		t.Fatal("a nonce was taken twice")
	}
}
