package app

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/egress"
)

type memSlot struct{ v []byte }

func (s *memSlot) Load(context.Context) ([]byte, error) { return append([]byte(nil), s.v...), nil }
func (s *memSlot) Save(_ context.Context, v []byte) error {
	s.v = append([]byte(nil), v...)
	return nil
}
func (s *memSlot) Delete(context.Context) error { s.v = nil; return nil }

// fakeParse answers like LlamaParse v2: the upload returns a pending job, the first read
// says it is running, the next completed, and the expanded read holds the result.
type fakeParse struct {
	status  int
	reads   int
	uploads []string
	result  string
}

func (f *fakeParse) Upload(_ context.Context, key []byte, fileName, contentType string, data, config []byte) (*egress.Response, error) {
	f.uploads = append(f.uploads, string(key)+" "+fileName+" "+contentType+" "+string(config))
	return &egress.Response{StatusCode: f.code(), Body: []byte(`{"id":"pjb-1","status":"PENDING"}`)}, nil
}

func (f *fakeParse) Job(_ context.Context, _ []byte, id, expand string) (*egress.Response, error) {
	if expand != "" {
		return &egress.Response{StatusCode: 200, Body: []byte(f.result)}, nil
	}
	f.reads++
	status := "RUNNING"
	if f.reads > 1 {
		status = "COMPLETED"
	}
	return &egress.Response{StatusCode: 200, Body: []byte(`{"job":{"id":"` + id + `","status":"` + status + `"}}`)}, nil
}

func (f *fakeParse) code() int {
	if f.status != 0 {
		return f.status
	}
	return 200
}

func TestParseWithMapsItemsAndText(t *testing.T) {
	parsePoll = time.Millisecond
	defer func() { parsePoll = 2 * time.Second }()
	f := &fakeParse{result: `{"job":{"id":"pjb-1","status":"COMPLETED"},
		"items":{"pages":[
			{"page_number":1,"page_width":612,"page_height":792,"success":true,"items":[
				{"type":"heading","value":"Invoice 42","md":"# Invoice 42","bbox":[{"x":10,"y":20,"w":100,"h":12,"confidence":0.97}]},
				{"type":"table","md":"| To | Amount |\n| 0xAb84 | 1.5 ETH |","bbox":[{"x":10,"y":40,"w":300,"h":30}]}]},
			{"page_number":3,"success":false,"error":"timeout"}]},
		"text":{"pages":[{"page_number":1,"text":"ignored"},{"page_number":2,"text":"Pay by Friday\n\nThanks"}]}}`}
	a := &API{parseKeys: &memSlot{}}
	doc, err := a.parseWith(context.Background(), f, []byte("llx-key12345"), "pdf", "document_1.pdf", "application/pdf", []byte("%PDF-1"))
	if err != nil {
		t.Fatal(err)
	}
	if len(f.uploads) != 1 || !strings.Contains(f.uploads[0], `document_1.pdf application/pdf`) ||
		!strings.Contains(f.uploads[0], `"disable_cache":true`) || !strings.Contains(f.uploads[0], `"max_pages":20`) {
		t.Fatalf("upload %v", f.uploads)
	}
	if f.reads != 2 || doc.Kind != "pdf" || len(doc.Pages) != 2 || !strings.HasPrefix(doc.Engine, "LlamaParse") {
		t.Fatalf("doc %+v after %d reads", doc, f.reads)
	}
	p1 := doc.Pages[0]
	if p1.Number != 1 || p1.Width != 612 || len(p1.OCR) != 3 || p1.OCR[0].Text != "Invoice 42" || p1.OCR[0].Confidence != 0.97 || p1.OCR[0].Y != 20 {
		t.Fatalf("page 1 %+v", p1)
	}
	if p1.OCR[2].Text != "| 0xAb84 | 1.5 ETH |" || p1.OCR[2].Y != 40 || len(p1.TextLayer) != 0 {
		t.Fatalf("table lines %+v", p1.OCR)
	}
	if p2 := doc.Pages[1]; p2.Number != 2 || len(p2.OCR) != 2 || p2.OCR[1].Text != "Thanks" {
		t.Fatalf("page 2 from text %+v", p2)
	}
}

// A refused key is forgotten, so the next attach asks for a new one.
func TestParseRefusedKeyIsForgotten(t *testing.T) {
	slot := &memSlot{v: []byte("llx-old")}
	a := &API{parseKeys: slot}
	_, err := a.parseWith(context.Background(), &fakeParse{status: http.StatusUnauthorized}, []byte("llx-old"), "pdf", "document_1.pdf", "application/pdf", []byte("%PDF-1"))
	if !errors.Is(err, errParseKey) || slot.v != nil {
		t.Fatalf("err %v, key %q", err, slot.v)
	}
}

// Nothing is uploaded without the user's yes, and the key is asked for once and kept.
func TestRemoteDocumentAsksFirst(t *testing.T) {
	p := &mockPrompter{}
	a := &API{parseKeys: &memSlot{}, prompter: p}
	if _, err := a.readRemoteDocument(context.Background(), []byte("%PDF-1.7 hello")); !errors.Is(err, errParseDeclined) {
		t.Fatalf("declined: %v", err)
	}
	c := p.lastConfirm()
	if !strings.Contains(c.Message, "leaves your phone") || !strings.Contains(c.Detail, "document_1.pdf") || c.ConfirmLabel != "Send to LlamaParse" {
		t.Fatalf("dialog %+v", c)
	}
	if len(p.secretReqs) != 0 {
		t.Fatal("the key was asked for before the yes")
	}

	p.secretOK, p.secretBytes = true, []byte("  llx-new-key  ")
	key, err := a.parseKey(context.Background())
	if err != nil || string(key) != "llx-new-key" {
		t.Fatalf("key %q %v", key, err)
	}
	if saved, _ := a.parseKeys.Load(context.Background()); string(saved) != "llx-new-key" {
		t.Fatalf("saved %q", saved)
	}
	if _, err := a.parseKey(context.Background()); err != nil || len(p.secretReqs) != 1 {
		t.Fatalf("asked %d times", len(p.secretReqs))
	}
}

func TestRemoteFileNames(t *testing.T) {
	for in, want := range map[string]string{
		"%PDF-1.7":            "document_1.pdf application/pdf",
		"\x89PNG\r\n\x1a\nxx": "document_1.png image/png",
		"\xFF\xD8\xFFxxxx":    "document_1.jpg image/jpeg",
		"plain text":          " ",
	} {
		_, name, ct := remoteFileOf([]byte(in))
		if name+" "+ct != want {
			t.Errorf("%q: %s %s", in, name, ct)
		}
	}
}
