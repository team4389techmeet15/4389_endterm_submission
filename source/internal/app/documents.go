package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/docfields"
	"accesslayer/internal/docread"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

// activeDocRead tracks one background document read started by AttachDocument.
type activeDocRead struct {
	convID string
	cancel context.CancelFunc
	done   chan struct{}
}

// DocumentPicker opens the OS file dialog for one PDF or image and returns its bytes. The
// shell reads the file; Go never opens a user path (docs/design/document-ingestion.md).
type DocumentPicker interface {
	// PickDocument returns ok false when the user cancels.
	PickDocument(ctx context.Context) (doc PickedDocument, ok bool, err error)
}

// PickedDocument is a file the user selected.
type PickedDocument struct {
	// Name is the file name without a directory. It stays on this device.
	Name string
	Data []byte
}

// storedDocument is one attached document with both readings, kept as JSON in the app
// data directory. Its text never leaves the device unscreened.
type storedDocument struct {
	ID             string `json:"id"`
	ConversationID string `json:"conversationId"`
	// TurnID is the turn the document was sent with, or "" while it is only attached.
	TurnID    string `json:"turnId,omitempty"`
	Name      string `json:"name"`
	SHA256    string `json:"sha256"`
	SizeBytes int    `json:"sizeBytes"`
	Kind      string `json:"kind"`
	// State is "attached" until the message that sends the document is sent, "reading"
	// while it is read, then "read" or "failed". A document saved before states existed
	// has none and was read when attached.
	State     string         `json:"state,omitempty"`
	ReadError string         `json:"readError,omitempty"`
	Engine    string         `json:"engine"`
	Pages     []docread.Page `json:"pages"`
	// BlankOCRPages are the pages that OCR read and found no text on. The reader gives an
	// empty OCR both for such a page and for one OCR never read, so it is kept here
	// (unseenTextLines). A document saved before this field has none.
	BlankOCRPages []int `json:"blankOcrPages,omitempty"`
	// Rereads are later OCR readings of single pages, taken to settle a value that the
	// first pass left unresolved. They never replace the first pass.
	Rereads     []storedReread `json:"rereads,omitempty"`
	ReadMs      int64          `json:"readMs"`
	CreatedAtMs int64          `json:"createdAtMs"`
}

// storedReread is one more OCR reading of one page.
type storedReread struct {
	Page   int            `json:"page"`
	Source string         `json:"source"`
	OCR    []docread.Line `json:"ocr"`
}

// maxRereads bounds the extra OCR readings of one page, and maxDocumentRereads caps total
// extra OCR readings across all pages of a document (TOB-33).
const (
	maxRereads         = 3
	maxDocumentRereads = 12
)

// documentReadTimeout bounds one full attached-document read pass (initial read + rereads).
var documentReadTimeout = docread.MaxTimeout

var documentIDRe = regexp.MustCompile(`^doc_[0-9a-f]{32}$`)

const maxDocumentsPerMessage = 5

// maxPlainTextBytes caps attached .txt and .md files read directly as UTF-8.
const maxPlainTextBytes = 2 << 20

const (
	documentAttached = "attached"
	documentReading  = "reading"
	documentRead     = "read"
	documentFailed   = "failed"
)

// sniffDocumentKind names a file by its bytes (and extension for plain text/Markdown):
// "pdf", "image" (PNG or JPEG only — HEIC is transcoded to PNG in the macOS picker),
// "text" (valid UTF-8 .txt or .md without NUL bytes), or "" for anything else.
func sniffDocumentKind(name string, data []byte) string {
	if len(data) == 0 {
		return ""
	}
	head := data[:min(len(data), 1024)]
	switch {
	case bytes.Contains(head, []byte("%PDF-")):
		return "pdf"
	case bytes.HasPrefix(head, []byte("\x89PNG\r\n\x1a\n")),
		bytes.HasPrefix(head, []byte{0xFF, 0xD8, 0xFF}):
		return "image"
	}
	ext := strings.ToLower(filepath.Ext(strings.TrimSpace(name)))
	if (ext == ".txt" || ext == ".md") && len(data) <= maxPlainTextBytes && isValidPlainText(data) {
		return "text"
	}
	return ""
}

func isValidPlainText(data []byte) bool {
	if len(data) == 0 || bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data) {
		return false
	}
	return true
}

// sanitizePlainText strips invisible/bidi formatting controls and non-whitespace control
// characters so hidden Unicode instructions cannot smuggle past visual review, while keeping
// Markdown as inert plain text.
func sanitizePlainText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return r
		case r < 0x20 || r == 0x7f:
			return -1
		case r == 0xFEFF || (r >= 0x200B && r <= 0x200F) || (r >= 0x202A && r <= 0x202E) || (r >= 0x2060 && r <= 0x206F):
			return -1
		case unicode.Is(unicode.Cf, r):
			return -1
		}
		return r
	}, s)
}

const plainTextLinesPerPage = 80

// readPlainTextDocument splits a UTF-8 .txt or .md file into bounded pages with no OCR.
func readPlainTextDocument(data []byte) []docread.Page {
	clean := sanitizePlainText(string(data))
	rawLines := strings.Split(clean, "\n")
	var pages []docread.Page
	var cur []docread.Line
	flush := func() {
		if len(cur) == 0 && len(pages) > 0 {
			return
		}
		pages = append(pages, docread.Page{
			Number:    len(pages) + 1,
			Width:     612,
			Height:    float64(max(len(cur), 1) * 16),
			TextLayer: cur,
		})
		cur = nil
	}
	for _, raw := range rawLines {
		trimmed := strings.TrimRight(raw, " \t")
		if trimmed == "" {
			continue
		}
		if len(cur) >= plainTextLinesPerPage {
			if len(pages)+1 >= docread.MaxPages {
				break
			}
			flush()
		}
		cur = append(cur, docread.Line{
			Text:       trimmed,
			X:          0,
			Y:          float64(len(cur) * 14),
			Width:      600,
			Height:     12,
			Confidence: 1,
		})
	}
	if len(cur) > 0 || len(pages) == 0 {
		flush()
	}
	return pages
}

// The attached file waits as <id>.src until it is read, then it is deleted.
func (a *API) saveDocumentSource(id string, data []byte) error {
	dir, err := a.documentsDir()
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, id+".src"), data, 0o600)
}

func (a *API) loadDocumentSource(id string) ([]byte, error) {
	dir, err := a.documentsDir()
	if err != nil {
		return nil, err
	}
	return os.ReadFile(filepath.Join(dir, id+".src"))
}

func (a *API) removeDocumentSource(id string) {
	if dir, err := a.documentsDir(); err == nil {
		_ = os.Remove(filepath.Join(dir, id+".src"))
	}
}

// readAttachedDocument reads an attached document: its text layer, OCR where needed,
// and re-reads of what stays unsettled. When ctx is canceled (for example by Stop or
// RemoveDocument), it returns (d, true) without failing the document or deleting its
// waiting .src file so the read stays cleanly cancellable/retryable.
func (a *API) readAttachedDocument(ctx context.Context, d storedDocument) (storedDocument, bool) {
	if d.State != documentAttached && d.State != documentReading {
		return d, false
	}
	start := a.clock()
	fail := func(msg string) (storedDocument, bool) {
		d.State, d.ReadError, d.ReadMs = documentFailed, msg, a.clock().Sub(start).Milliseconds()
		a.removeDocumentSource(d.ID)
		return d, false
	}
	data, err := a.loadDocumentSource(d.ID)
	if err != nil {
		return fail("The file is no longer available. Attach it again.")
	}
	if d.Kind == "text" {
		d.Engine = "utf8-text"
		d.Pages = readPlainTextDocument(data)
		d.State, d.ReadError, d.ReadMs = documentRead, "", a.clock().Sub(start).Milliseconds()
		a.removeDocumentSource(d.ID)
		return d, false
	}
	docCtx, cancel := context.WithTimeout(ctx, documentReadTimeout)
	defer cancel()
	var doc *docread.Document
	var blank []int
	if a.parseKeys != nil {
		doc, err = a.readRemoteDocument(ctx, data)
	} else {
		doc, blank, err = a.readDocument(docCtx, data)
	}
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return d, true
	}
	if a.parseKeys != nil && err != nil && !errors.Is(err, docread.ErrUnreadable) {
		return fail(parseFailure(err))
	}
	switch {
	case errors.Is(err, docread.ErrTooLarge):
		return fail("The file is larger than 20 MB or its image dimensions exceed the safe limit.")
	case errors.Is(err, docread.ErrUnreadable):
		return fail("The file is not a PDF, PNG, JPEG, or text file that can be read.")
	case errors.Is(err, docread.ErrTimeout):
		return fail("Reading the file took too long. Try a shorter document or fewer pages.")
	case err != nil:
		return fail("The file could not be read.")
	}
	d.Kind, d.Engine, d.Pages, d.BlankOCRPages = doc.Kind, doc.Engine, doc.Pages, blank
	for i := range d.Pages {
		d.Pages[i].Render = nil
	}
	if a.parseKeys == nil {
		d.Rereads = a.rereadUnsettled(docCtx, data, d)
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return d, true
	}
	d.State, d.ReadError, d.ReadMs = documentRead, "", a.clock().Sub(start).Milliseconds()
	a.removeDocumentSource(d.ID)
	return d, false
}

func (a *API) documentsDir() (string, error) {
	if a.host == nil {
		return "", NewError("documents_unavailable", "Documents need the app data directory.")
	}
	dir, err := a.host.DataDir()
	if err != nil {
		return "", err
	}
	dir = filepath.Join(dir, "documents")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

func storedDocumentToRecord(doc storedDocument) (store.DocumentRecord, error) {
	pages := doc.Pages
	if pages == nil {
		pages = []docread.Page{}
	}
	blank := doc.BlankOCRPages
	if blank == nil {
		blank = []int{}
	}
	rereads := doc.Rereads
	if rereads == nil {
		rereads = []storedReread{}
	}
	pagesJSON, err := json.Marshal(pages)
	if err != nil {
		return store.DocumentRecord{}, err
	}
	blankJSON, err := json.Marshal(blank)
	if err != nil {
		return store.DocumentRecord{}, err
	}
	rereadsJSON, err := json.Marshal(rereads)
	if err != nil {
		return store.DocumentRecord{}, err
	}
	state := doc.State
	if state == "" {
		state = documentRead
	}
	return store.DocumentRecord{
		ID:                doc.ID,
		ConversationID:    doc.ConversationID,
		TurnID:            doc.TurnID,
		Name:              doc.Name,
		SHA256:            doc.SHA256,
		SizeBytes:         doc.SizeBytes,
		Kind:              doc.Kind,
		State:             state,
		ReadError:         doc.ReadError,
		Engine:            doc.Engine,
		PagesJSON:         string(pagesJSON),
		BlankOCRPagesJSON: string(blankJSON),
		RereadsJSON:       string(rereadsJSON),
		ReadMs:            doc.ReadMs,
		CreatedAtMs:       doc.CreatedAtMs,
	}, nil
}

func recordToStoredDocument(rec store.DocumentRecord) (storedDocument, error) {
	d := storedDocument{
		ID:             rec.ID,
		ConversationID: rec.ConversationID,
		TurnID:         rec.TurnID,
		Name:           rec.Name,
		SHA256:         rec.SHA256,
		SizeBytes:      rec.SizeBytes,
		Kind:           rec.Kind,
		State:          rec.State,
		ReadError:      rec.ReadError,
		Engine:         rec.Engine,
		ReadMs:         rec.ReadMs,
		CreatedAtMs:    rec.CreatedAtMs,
	}
	if rec.PagesJSON != "" && rec.PagesJSON != "[]" {
		if err := json.Unmarshal([]byte(rec.PagesJSON), &d.Pages); err != nil {
			return storedDocument{}, err
		}
	}
	if rec.BlankOCRPagesJSON != "" && rec.BlankOCRPagesJSON != "[]" {
		if err := json.Unmarshal([]byte(rec.BlankOCRPagesJSON), &d.BlankOCRPages); err != nil {
			return storedDocument{}, err
		}
	}
	if rec.RereadsJSON != "" && rec.RereadsJSON != "[]" {
		if err := json.Unmarshal([]byte(rec.RereadsJSON), &d.Rereads); err != nil {
			return storedDocument{}, err
		}
	}
	return d, nil
}

func (a *API) saveDocument(doc storedDocument) error {
	if a.store == nil {
		return NewError("storage_unavailable", "Documents need local storage.")
	}
	rec, err := storedDocumentToRecord(doc)
	if err != nil {
		return err
	}
	return a.store.SaveDocument(context.Background(), rec)
}

func (a *API) loadLegacyDocumentFile(id string) (storedDocument, bool) {
	dir, err := a.documentsDir()
	if err != nil {
		return storedDocument{}, false
	}
	path := filepath.Join(dir, id+".json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return storedDocument{}, false
	}
	var doc storedDocument
	if err := json.Unmarshal(raw, &doc); err != nil || doc.ID != id {
		return storedDocument{}, false
	}
	if a.store != nil {
		if err := a.saveDocument(doc); err == nil {
			_ = os.Remove(path)
		}
	}
	return doc, true
}

func (a *API) loadDocument(id string) (storedDocument, error) {
	if !documentIDRe.MatchString(id) {
		return storedDocument{}, NewError("not_found", "document not found")
	}
	if a.store != nil {
		rec, err := a.store.GetDocument(context.Background(), id)
		if err == nil {
			doc, uErr := recordToStoredDocument(rec)
			if uErr != nil {
				return storedDocument{}, NewError("not_found", "document not found")
			}
			return doc, nil
		}
		if !errors.Is(err, store.ErrNotFound) {
			return storedDocument{}, err
		}
	}
	if doc, ok := a.loadLegacyDocumentFile(id); ok {
		return doc, nil
	}
	return storedDocument{}, NewError("not_found", "document not found")
}

func (a *API) listDocuments(convID string) ([]storedDocument, error) {
	if a.store == nil {
		return nil, NewError("storage_unavailable", "Documents need local storage.")
	}
	recs, err := a.store.ListDocuments(context.Background(), convID)
	if err != nil {
		return nil, err
	}
	docs := make([]storedDocument, 0, len(recs))
	seen := make(map[string]bool, len(recs))
	for _, rec := range recs {
		if d, uErr := recordToStoredDocument(rec); uErr == nil {
			docs = append(docs, d)
			seen[d.ID] = true
		}
	}
	// Transparently migrate any legacy flat-file JSON documents for this conversation.
	if dir, dErr := a.documentsDir(); dErr == nil {
		if entries, rErr := os.ReadDir(dir); rErr == nil {
			for _, e := range entries {
				id, ok := strings.CutSuffix(e.Name(), ".json")
				if !ok || !documentIDRe.MatchString(id) || seen[id] {
					continue
				}
				if d, ok := a.loadLegacyDocumentFile(id); ok && d.ConversationID == convID {
					docs = append(docs, d)
					seen[d.ID] = true
				}
			}
		}
	}
	slices.SortFunc(docs, func(x, y storedDocument) int {
		if x.CreatedAtMs != y.CreatedAtMs {
			return int(x.CreatedAtMs - y.CreatedAtMs)
		}
		return strings.Compare(x.ID, y.ID)
	})
	return docs, nil
}

// startBackgroundDocumentRead begins reading an attached PDF/image immediately in the
// background while the user composes their message.
func (a *API) startBackgroundDocumentRead(d storedDocument) {
	parent := a.lifetime
	if parent == nil {
		parent = context.Background()
	}
	readCtx, cancel := context.WithCancel(parent)
	active := &activeDocRead{convID: d.ConversationID, cancel: cancel, done: make(chan struct{})}
	a.docReadsMu.Lock()
	if a.docReads == nil {
		a.docReads = make(map[string]*activeDocRead)
	}
	a.docReads[d.ID] = active
	a.docReadsMu.Unlock()

	go func() {
		defer func() {
			cancel()
			a.docReadsMu.Lock()
			if a.docReads[d.ID] == active {
				delete(a.docReads, d.ID)
			}
			a.docReadsMu.Unlock()
			close(active.done)
		}()
		res, canceled := a.readAttachedDocument(readCtx, d)
		if canceled || readCtx.Err() != nil {
			return
		}
		// Reload so we keep TurnID if the user already pressed Send while reading ran.
		cur, err := a.loadDocument(d.ID)
		if err != nil {
			return
		}
		cur.Kind = res.Kind
		cur.Engine = res.Engine
		cur.Pages = res.Pages
		cur.BlankOCRPages = res.BlankOCRPages
		cur.Rereads = res.Rereads
		cur.State = res.State
		cur.ReadError = res.ReadError
		cur.ReadMs = res.ReadMs
		if err := a.saveDocument(cur); err != nil {
			cur.State, cur.ReadError = documentFailed, "The reading could not be saved."
		}
		if a.notifier != nil {
			a.notifier.Notify(Notice{Kind: "document.read", Payload: DocumentReadNotice{Document: documentView(cur)}})
		}
	}()
}

func (a *API) activeDocumentRead(id string) *activeDocRead {
	a.docReadsMu.Lock()
	defer a.docReadsMu.Unlock()
	return a.docReads[id]
}

func (a *API) cancelDocumentRead(id string) {
	a.docReadsMu.Lock()
	active := a.docReads[id]
	a.docReadsMu.Unlock()
	if active != nil {
		active.cancel()
		<-active.done
	}
}

func (a *API) cancelConversationDocumentReads(convID string) {
	a.docReadsMu.Lock()
	var list []*activeDocRead
	for _, r := range a.docReads {
		if r.convID == convID {
			list = append(list, r)
		}
	}
	a.docReadsMu.Unlock()
	for _, r := range list {
		r.cancel()
	}
	for _, r := range list {
		<-r.done
	}
}

func (a *API) cancelAllDocumentReads() {
	a.docReadsMu.Lock()
	list := make([]*activeDocRead, 0, len(a.docReads))
	for _, r := range a.docReads {
		list = append(list, r)
	}
	a.docReadsMu.Unlock()
	for _, r := range list {
		r.cancel()
	}
	for _, r := range list {
		<-r.done
	}
}

// cleanupConversationDocuments cancels in-flight reads and deletes all disk artifacts
// (.src and any legacy .json files) for convID. SQLite rows cascade via DeleteConversation.
func (a *API) cleanupConversationDocuments(ctx context.Context, convID string) {
	a.cancelConversationDocumentReads(convID)
	var ids []string
	if a.store != nil {
		if list, err := a.store.ListDocumentIDs(ctx, convID); err == nil {
			ids = list
		}
	}
	dir, err := a.documentsDir()
	if err != nil {
		return
	}
	for _, id := range ids {
		_ = os.Remove(filepath.Join(dir, id+".src"))
		_ = os.Remove(filepath.Join(dir, id+".json"))
	}
	// Also sweep any legacy JSON files belonging to convID not yet imported to SQLite.
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || !documentIDRe.MatchString(id) {
			continue
		}
		raw, rErr := os.ReadFile(filepath.Join(dir, e.Name()))
		if rErr != nil {
			continue
		}
		var doc storedDocument
		if json.Unmarshal(raw, &doc) == nil && doc.ConversationID == convID {
			_ = os.Remove(filepath.Join(dir, id+".json"))
			_ = os.Remove(filepath.Join(dir, id+".src"))
		}
	}
}

// AttachDocument opens the OS file dialog, reads the chosen file locally (reusing any
// existing reading for the same SHA-256 in this conversation, reading .txt/.md immediately,
// and starting cancellable background OCR for PDFs and images), and returns the document.
func (a *API) AttachDocument(ctx context.Context, req AttachDocumentRequest) (AttachDocumentResponse, error) {
	if err := a.requireStore(); err != nil {
		return AttachDocumentResponse{}, err
	}
	if a.documentPicker == nil {
		return AttachDocumentResponse{}, NewError("documents_unavailable", "This build cannot open files.")
	}
	convID := strings.TrimSpace(req.ConversationID)
	if _, err := a.store.GetConversation(ctx, convID); err != nil {
		return AttachDocumentResponse{}, NewError("not_found", "conversation not found")
	}
	picked, ok, err := a.documentPicker.PickDocument(ctx)
	if err != nil {
		return AttachDocumentResponse{}, err
	}
	if !ok {
		return AttachDocumentResponse{Canceled: true}, nil
	}
	if len(picked.Data) > docread.MaxBytes {
		return AttachDocumentResponse{}, NewError("document_too_large", "The file is larger than 20 MB.")
	}
	kind := sniffDocumentKind(picked.Name, picked.Data)
	if kind == "" {
		return AttachDocumentResponse{}, NewError("document_unreadable", "The file is not a PDF, PNG, JPEG, or UTF-8 text (.txt, .md) file that can be read.")
	}
	id, err := newOpaqueID("doc_")
	if err != nil {
		return AttachDocumentResponse{}, err
	}
	sum := sha256.Sum256(picked.Data)
	shaHex := hex.EncodeToString(sum[:])
	stored := storedDocument{
		ID: id, ConversationID: convID, Name: cleanFileName(picked.Name), SHA256: shaHex,
		SizeBytes: len(picked.Data), Kind: kind, State: documentReading, CreatedAtMs: a.clock().UnixMilli(),
	}
	// Reuse a completed reading of the exact same file in this conversation (no repeat OCR).
	if prevRec, found, fErr := a.store.FindReadDocumentBySHA256(ctx, convID, shaHex); fErr == nil && found {
		if prev, uErr := recordToStoredDocument(prevRec); uErr == nil {
			stored.Kind = prev.Kind
			stored.Engine = prev.Engine
			stored.Pages = prev.Pages
			stored.BlankOCRPages = prev.BlankOCRPages
			stored.Rereads = prev.Rereads
			stored.State = documentRead
			stored.ReadMs = 0
			if err := a.saveDocument(stored); err != nil {
				return AttachDocumentResponse{}, err
			}
			view := documentView(stored)
			return AttachDocumentResponse{Document: &view}, nil
		}
	}
	// Plain text (.txt / .md) reads synchronously in Go with zero OCR.
	if kind == "text" {
		start := a.clock()
		stored.Engine = "utf8-text"
		stored.Pages = readPlainTextDocument(picked.Data)
		stored.State = documentRead
		stored.ReadMs = a.clock().Sub(start).Milliseconds()
		if err := a.saveDocument(stored); err != nil {
			return AttachDocumentResponse{}, err
		}
		view := documentView(stored)
		return AttachDocumentResponse{Document: &view}, nil
	}
	// PDF and image files start reading immediately in the background so the first reply isn't blocked.
	if err := a.saveDocumentSource(id, picked.Data); err != nil {
		return AttachDocumentResponse{}, err
	}
	if err := a.saveDocument(stored); err != nil {
		a.removeDocumentSource(id)
		return AttachDocumentResponse{}, err
	}
	a.startBackgroundDocumentRead(stored)
	view := documentView(stored)
	return AttachDocumentResponse{Document: &view}, nil
}

// ListDocuments returns the documents of a conversation, oldest first.
func (a *API) ListDocuments(ctx context.Context, req ListDocumentsRequest) (ListDocumentsResponse, error) {
	docs, err := a.listDocuments(strings.TrimSpace(req.ConversationID))
	if err != nil {
		return ListDocumentsResponse{}, err
	}
	out := ListDocumentsResponse{Documents: []DocumentView{}}
	for _, d := range docs {
		out.Documents = append(out.Documents, documentView(d))
	}
	return out, nil
}

// GetDocument returns both readings of each page and the places where they disagree.
func (a *API) GetDocument(ctx context.Context, req GetDocumentRequest) (DocumentDetail, error) {
	doc, err := a.loadDocument(strings.TrimSpace(req.ID))
	if err != nil {
		return DocumentDetail{}, err
	}
	detail := DocumentDetail{Document: documentView(doc), Pages: []DocumentPageView{}}
	for _, p := range doc.Pages {
		detail.Pages = append(detail.Pages, DocumentPageView{
			Number: p.Number, TextLayer: lineViews(p.TextLayer), OCR: lineViews(p.OCR),
			Conflicts: pageConflictsWith(p, pageRereads(doc, p.Number)),
			Fields:    resolutionViews(pageResolutions(doc, p)),
		})
	}
	return detail, nil
}

// RemoveDocument cancels any in-flight read and deletes a document that no message has sent yet.
func (a *API) RemoveDocument(ctx context.Context, req GetDocumentRequest) (struct{}, error) {
	doc, err := a.loadDocument(strings.TrimSpace(req.ID))
	if err != nil {
		return struct{}{}, err
	}
	if doc.TurnID != "" {
		return struct{}{}, NewError("document_sent", "A document that a message sent stays with that message.")
	}
	a.cancelDocumentRead(doc.ID)
	a.removeDocumentSource(doc.ID)
	if dir, dErr := a.documentsDir(); dErr == nil {
		_ = os.Remove(filepath.Join(dir, doc.ID+".json"))
	}
	if a.store != nil {
		if err := a.store.DeleteDocument(ctx, doc.ID); err != nil {
			return struct{}{}, err
		}
	}
	return struct{}{}, nil
}

// pendingDocuments checks that every id is an unsent document of the conversation.
func (a *API) pendingDocuments(convID string, ids []string) ([]storedDocument, error) {
	if len(ids) > maxDocumentsPerMessage {
		return nil, NewError("invalid_params", "A message can send at most 5 documents.")
	}
	var docs []storedDocument
	for _, id := range ids {
		doc, err := a.loadDocument(id)
		if err != nil || doc.ConversationID != convID || doc.TurnID != "" || slices.ContainsFunc(docs, func(d storedDocument) bool { return d.ID == id }) {
			return nil, NewError("invalid_params", "An attached document is not available for this message.")
		}
		docs = append(docs, doc)
	}
	return docs, nil
}

func documentState(d storedDocument) string {
	if d.State == "" {
		return documentRead
	}
	return d.State
}

func documentView(d storedDocument) DocumentView {
	conflicts, problems := 0, 0
	for _, p := range d.Pages {
		conflicts += len(pageConflictsWith(p, pageRereads(d, p.Number)))
		for _, r := range pageResolutions(d, p) {
			if r.Status != "resolved" {
				problems++
			}
		}
	}
	unread := unreadValues(d)
	return DocumentView{
		ID: d.ID, ConversationID: d.ConversationID, TurnID: d.TurnID, Name: d.Name, Kind: d.Kind,
		Pages: len(d.Pages), SizeBytes: d.SizeBytes, SHA256Prefix: d.SHA256[:12], ReadMs: d.ReadMs,
		CreatedAtMs: d.CreatedAtMs, Conflicts: conflicts, FieldProblems: problems, Rereads: len(d.Rereads), Engine: d.Engine,
		NeedsClearerCopy: len(unread) > 0, Unread: unread, State: documentState(d), ReadError: d.ReadError,
	}
}

var kindWords = map[docfields.Kind]string{
	docfields.KindAddress: "an address", docfields.KindTxHash: "a transaction hash", docfields.KindENS: "an ENS name",
	docfields.KindAmount: "an amount", docfields.KindChainID: "a chain ID", docfields.KindDate: "a date",
}

// unreadValues lists, after every re-read, what a document still leaves unsettled: a value
// no reading gives validly, a value only one reading gives, and a number the text layer
// and OCR of the page read differently. Each line names the page and the value as read.
func unreadValues(d storedDocument) []string {
	out := []string{}
	for _, p := range d.Pages {
		for _, r := range pageResolutions(d, p) {
			if r.Status == "resolved" {
				continue
			}
			raw := r.Seen[0].Raw
			switch {
			case r.Status == "unresolved":
				out = append(out, fmt.Sprintf("page %d: %s could not be read (%s)", p.Number, kindWords[r.Kind], raw))
			case r.Seen[0].Source == "text layer":
				out = append(out, fmt.Sprintf("page %d: %s %s is in the file's text but not visible on the page", p.Number, kindWords[r.Kind], raw))
			default:
				out = append(out, fmt.Sprintf("page %d: %s %s was read only once", p.Number, kindWords[r.Kind], raw))
			}
		}
		for _, c := range pageConflictsWith(p, pageRereads(d, p.Number)) {
			out = append(out, fmt.Sprintf("page %d: %s in the file's text reads as %s on the page", p.Number, c.TextLayer, orNothing(c.OCR)))
		}
	}
	return out
}

func orNothing(s string) string {
	if strings.TrimSpace(s) == "" {
		return "nothing"
	}
	return s
}

func lineViews(lines []docread.Line) []DocumentLineView {
	out := []DocumentLineView{}
	for _, l := range lines {
		out = append(out, DocumentLineView{Text: l.Text, X: l.X, Y: l.Y, Width: l.Width, Height: l.Height, Confidence: l.Confidence})
	}
	return out
}

// numberTokenRe matches one whole token that is a number, such as "350.50", "1,500.00",
// "-140.00", "15.50-" (a credit) or "9%", but not "A5", "NP-2041" or "0x5aAe…".
var numberTokenRe = regexp.MustCompile(`^(-?)([0-9]{1,3}(?:,[0-9]{3})+(?:\.[0-9]+)?|[0-9]+(?:\.[0-9]+)?)(-?)%?$`)

// numbers returns the standalone numbers of a line without grouping commas. A leading or
// trailing minus, including U+2212, makes the number negative: a sign that one reading
// drops is a disagreement too.
func numbers(text string) []string {
	var out []string
	// "1 284,60": a space groups thousands only in front of a decimal comma.
	text = spacedGroupsRe.ReplaceAllStringFunc(text, func(m string) string { return strings.ReplaceAll(m, " ", "") })
	for _, tok := range strings.Fields(strings.ReplaceAll(text, "\u2212", "-")) {
		tok = strings.Trim(tok, "()[]$€£:;")
		if m := decimalCommaRe.FindStringSubmatch(tok); m != nil && !(m[1] != "" && m[3] != "") {
			// "1.284,60" and "284,60": a decimal comma, read as 1284.60 and 284.60.
			n := strings.Replace(strings.ReplaceAll(m[2], ".", ""), ",", ".", 1)
			if m[1] != "" || m[3] != "" {
				n = "-" + n
			}
			out = append(out, n)
			continue
		}
		m := numberTokenRe.FindStringSubmatch(strings.Trim(tok, ","))
		if m == nil || (m[1] != "" && m[3] != "") {
			continue
		}
		n := strings.ReplaceAll(m[2], ",", "")
		if m[1] != "" || m[3] != "" {
			n = "-" + n
		}
		out = append(out, n)
	}
	return out
}

var (
	// decimalCommaRe matches an amount with a decimal comma: "284,60", "1.284,60", "15,50-".
	decimalCommaRe = regexp.MustCompile(`^(-?)([0-9]{1,3}(?:\.[0-9]{3})+,[0-9]{2}|[0-9]+,[0-9]{2})(-?)$`)
	spacedGroupsRe = regexp.MustCompile(`\b[0-9]{1,3}(?: [0-9]{3})+,[0-9]{2}\b`)
)

// pageConflicts lists the numbers that the text layer and OCR read differently at the
// same place on a page (RNS-16), using only the first OCR pass.
func pageConflicts(p docread.Page) []DocumentConflictView { return pageConflictsWith(p, nil) }

// pageConflictsWith lists the numbers that the text layer and OCR read differently at the
// same place, across the first OCR pass and the re-reads of the page.
//
// A text-layer number is confirmed when any OCR reading has exactly that number on a line
// that overlaps its line: a re-read at a higher DPI may read what the first pass misread,
// such as a dropped minus. A number that only the text layer has is never confirmed, as
// with hidden text that the page does not show. An OCR number that the text layer lacks at
// that place counts only when every OCR reading has it. Each number is checked against
// every overlapping line, so a row that one reading splits in two still matches. Text
// outside the page box is skipped, and a page without a text layer has none.
func pageConflictsWith(p docread.Page, rereads [][]docread.Line) []DocumentConflictView {
	out := []DocumentConflictView{}
	if len(p.TextLayer) == 0 || len(p.OCR) == 0 {
		return out
	}
	readings := append([][]docread.Line{p.OCR}, rereads...)
	seen := map[string]bool{}
	add := func(textNum, ocrNums string, y float64) {
		key := textNum + "|" + ocrNums
		if !seen[key] {
			seen[key] = true
			out = append(out, DocumentConflictView{Page: p.Number, TextLayer: textNum, OCR: ocrNums, Y: y})
		}
	}
	near := func(l docread.Line, others []docread.Line) []string {
		var nums []string
		for _, o := range others {
			if overlaps(l, o) {
				nums = append(nums, numbers(o.Text)...)
			}
		}
		return nums
	}
	var flagged []docread.Line
	for _, t := range p.TextLayer {
		if !onPage(t, p) {
			// Text outside the page box, such as a rotated margin label, is never on screen.
			continue
		}
		var read []string
		for _, r := range readings {
			for _, n := range near(t, r) {
				if !slices.Contains(read, n) {
					read = append(read, n)
				}
			}
		}
		own := numbers(t.Text)
		// What OCR reads there instead: its numbers that the text line does not hold.
		var instead []string
		for _, n := range read {
			if !slices.Contains(own, n) {
				instead = append(instead, n)
			}
		}
		for _, n := range own {
			if !slices.Contains(read, n) {
				add(n, strings.Join(instead, " "), t.Y)
				flagged = append(flagged, t)
			}
		}
	}
	for _, o := range p.OCR {
		// The other side of a disagreement already reported for an overlapping line.
		if slices.ContainsFunc(flagged, func(t docread.Line) bool { return overlaps(o, t) }) {
			continue
		}
		text := near(o, p.TextLayer)
		for _, n := range numbers(o.Text) {
			if len(text) == 0 || slices.Contains(text, n) {
				continue
			}
			stable := true
			for _, r := range rereads {
				found := false
				for _, l := range r {
					if overlaps(o, l) && slices.Contains(numbers(l.Text), n) {
						found = true
					}
				}
				stable = stable && found
			}
			if stable {
				add(strings.Join(text, " "), n, o.Y)
			}
		}
	}
	return out
}

// pageRereads returns the OCR lines of every re-read of a page.
func pageRereads(d storedDocument, page int) [][]docread.Line {
	var out [][]docread.Line
	for _, r := range d.Rereads {
		if r.Page == page {
			out = append(out, r.OCR)
		}
	}
	return out
}

// pageUnsettled reports a page that a re-read might settle: a value it does not resolve,
// or a number that its readings disagree on.
func pageUnsettled(d storedDocument, p docread.Page) bool {
	if len(pageConflictsWith(p, pageRereads(d, p.Number))) > 0 {
		return true
	}
	return slices.ContainsFunc(pageResolutions(d, p), func(r docfields.Resolution) bool { return r.Status != "resolved" })
}

// onPage reports a line whose box lies on the page.
func onPage(l docread.Line, p docread.Page) bool {
	if p.Width <= 0 || p.Height <= 0 {
		return true
	}
	return l.X >= -1 && l.Y >= -1 && l.X+l.Width <= p.Width+1 && l.Y+l.Height <= p.Height+1
}

var (
	tokenSymbolsOnce sync.Once
	tokenSymbols     []string
)

// documentTokens lists the token symbols of every supported chain, for token amounts.
func documentTokens() []string {
	tokenSymbolsOnce.Do(func() {
		for _, id := range []core.ChainID{core.Sepolia, core.Anvil} {
			reg, err := registry.Load(id)
			if err != nil {
				continue
			}
			for _, t := range reg.Tokens() {
				if !slices.Contains(tokenSymbols, t.Symbol) {
					tokenSymbols = append(tokenSymbols, t.Symbol)
				}
			}
		}
	})
	return tokenSymbols
}

func fieldLines(lines []docread.Line) []docfields.Line {
	out := make([]docfields.Line, len(lines))
	for i, l := range lines {
		out[i] = docfields.Line{Text: l.Text, X: l.X, Y: l.Y, Width: l.Width, Height: l.Height}
	}
	return out
}

// minTextLayerChars is the embedded text below which a PDF page counts as a scan.
const minTextLayerChars = 40

// moneyRe matches a number written like an amount: two decimals, as in 443.58, or
// thousands separators, as in 2,676.
var moneyRe = regexp.MustCompile(`^-?(?:[0-9]+\.[0-9]{2}|[0-9]{1,3}(?:,[0-9]{3})+(?:\.[0-9]+)?)-?$`)

// hasMoney reports text-layer lines that hold a number written like an amount.
func hasMoney(lines []docread.Line) bool {
	for _, l := range lines {
		for _, n := range numbers(l.Text) {
			if moneyRe.MatchString(n) {
				return true
			}
		}
	}
	return false
}

// ocrEveryPageUpTo is the page count up to which every page of a PDF gets OCR. A short
// document such as an invoice is compared with what its pages show in full, so a text
// layer that the page does not show (white or covered text) is always caught.
const ocrEveryPageUpTo = 3

// paymentWordRe matches text-layer words about money or a transfer, which OCR of the
// page must confirm: a currency, a payment verb, or an account or wallet word.
var paymentWordRe = regexp.MustCompile(`(?i)(?:[$€£¥₹]|\b(?:usd|usdc|usdt|dai|eur|gbp|inr|eth|weth|wei|gwei|btc|pay|pays|paid|payment|payable|send|sent|transfer|wire|deposit|withdraw|approve|sign|invoice|amount|total|balance|due|account|wallet|address|iban|swift|routing|beneficiary|recipient)\b)`)

// textLayerNeedsOCR reports a PDF page whose text layer OCR must confirm: little or no
// embedded text (a scan), any number, a currency or payment word, a token symbol, or a
// value with a fixed format such as an address.
func textLayerNeedsOCR(p docread.Page, tokens []string) bool {
	chars := 0
	for _, l := range p.TextLayer {
		chars += len(strings.TrimSpace(l.Text))
	}
	if chars < minTextLayerChars || hasMoney(p.TextLayer) {
		return true
	}
	for _, l := range p.TextLayer {
		if strings.ContainsAny(l.Text, "0123456789") || paymentWordRe.MatchString(l.Text) {
			return true
		}
		for _, f := range strings.FieldsFunc(l.Text, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
			if slices.ContainsFunc(tokens, func(sym string) bool { return strings.EqualFold(sym, f) }) {
				return true
			}
		}
	}
	return slices.ContainsFunc(docfields.Extract(fieldLines(p.TextLayer), tokens), docfields.Resolvable)
}

// readDocument reads the text layer first and runs OCR on every page of a PDF (up to
// docread.MaxPages) and on images, so hidden white/covered text on any page — including
// pages past page 3 — is always visually checked against OCR.
func (a *API) readDocument(ctx context.Context, data []byte) (*docread.Document, []int, error) {
	doc, err := a.docs.ReadTextLayer(ctx, data)
	if err != nil {
		return nil, nil, err
	}
	var pages []int
	if doc.Kind == "pdf" {
		pages = make([]int, 0, len(doc.Pages))
		for _, p := range doc.Pages {
			pages = append(pages, p.Number)
		}
		if len(pages) == 0 {
			return doc, nil, nil
		}
	}
	ocr, err := a.docs.ReadOCR(ctx, data, pages, len(doc.Pages))
	if err != nil {
		return nil, nil, err
	}
	// blank lists the pages OCR read and found no text on (storedDocument.BlankOCRPages).
	var blank []int
	for _, o := range ocr.Pages {
		for i := range doc.Pages {
			if doc.Pages[i].Number == o.Number {
				doc.Pages[i].OCR = o.OCR
				if len(o.OCR) == 0 {
					blank = append(blank, o.Number)
				}
			}
		}
	}
	if doc.Kind == "image" {
		doc.Pages = ocr.Pages
	}
	return doc, blank, nil
}

// pageReadings lists every reading of a page for docfields.Resolve: for plain text (.txt/.md)
// the sanitized UTF-8 text is authoritative; for PDFs/images it includes the visible text
// layer (without unseenTextLines), the first OCR pass, and each re-read of the page.
func pageReadings(d storedDocument, p docread.Page) []docfields.Reading {
	tokens := documentTokens()
	if d.Kind == "text" {
		fields := docfields.Extract(fieldLines(p.TextLayer), tokens)
		return []docfields.Reading{
			{Source: "text file", TextLayer: true, Fields: fields},
			{Source: "UTF-8 text", Fields: fields},
		}
	}
	var out []docfields.Reading
	if len(p.TextLayer) > 0 {
		unseen := unseenTextLines(d, p)
		visible := slices.DeleteFunc(visiblePageLines(p.TextLayer, p), func(l docread.Line) bool {
			return slices.Contains(unseen, l)
		})
		out = append(out, docfields.Reading{Source: "text layer", TextLayer: true, Fields: docfields.Extract(fieldLines(visible), tokens)})
	}
	out = append(out, docfields.Reading{Source: "OCR", Fields: docfields.Extract(fieldLines(p.OCR), tokens)})
	for _, r := range d.Rereads {
		if r.Page == p.Number {
			out = append(out, docfields.Reading{Source: r.Source, Fields: docfields.Extract(fieldLines(r.OCR), tokens)})
		}
	}
	return out
}

func pageResolutions(d storedDocument, p docread.Page) []docfields.Resolution {
	return docfields.Resolve(pageReadings(d, p))
}

// ocrNumbersSignature summarizes all standalone numbers seen in one OCR pass so
// rereadUnsettledWith can detect when a higher-DPI pass repeats the exact same reading.
func ocrNumbersSignature(lines []docread.Line) string {
	var b strings.Builder
	for _, l := range lines {
		nums := numbers(l.Text)
		if len(nums) == 0 {
			continue
		}
		b.WriteString(strings.Join(nums, ","))
		b.WriteByte('|')
	}
	return b.String()
}

// rereadUnsettled reads a page again, at most maxRereads times, while it has a value that
// is not resolved or a number its readings disagree on: a PDF page at a higher DPI (a
// sharper, larger render), a photo scaled up with its contrast stretched.
// A re-read adds evidence; it never edits a reading.
func (a *API) rereadUnsettled(ctx context.Context, data []byte, d storedDocument) []storedReread {
	return rereadUnsettledWith(ctx, d,
		func(ctx context.Context, page, dpi int) (*docread.Page, error) {
			return a.docs.ReadPage(ctx, data, page, dpi)
		},
		func(ctx context.Context, scale int) (*docread.Page, error) {
			return a.docs.ReadEnhancedImage(ctx, data, scale)
		},
	)
}

func rereadUnsettledWith(
	ctx context.Context,
	d storedDocument,
	readPage func(ctx context.Context, page, dpi int) (*docread.Page, error),
	readEnhanced func(ctx context.Context, scale int) (*docread.Page, error),
) []storedReread {
	type method struct {
		source string
		read   func() (*docread.Page, error)
	}
	total := 0
	for _, p := range d.Pages {
		if ctx.Err() != nil || total >= maxDocumentRereads {
			break
		}
		pdfMethods := []method{
			{"OCR at 220 dpi", func() (*docread.Page, error) { return readPage(ctx, p.Number, 220) }},
			{"OCR at 300 dpi", func() (*docread.Page, error) { return readPage(ctx, p.Number, 300) }},
			{"OCR at 400 dpi", func() (*docread.Page, error) { return readPage(ctx, p.Number, 400) }},
		}
		imageMethods := []method{
			{"OCR of the photo enhanced 2x", func() (*docread.Page, error) { return readEnhanced(ctx, 2) }},
			{"OCR of the photo enhanced 3x", func() (*docread.Page, error) { return readEnhanced(ctx, 3) }},
			{"OCR of the photo enhanced 4x", func() (*docread.Page, error) { return readEnhanced(ctx, 4) }},
		}
		methods := pdfMethods
		if d.Kind == "image" {
			methods = imageMethods
		}
		prevSig := ocrNumbersSignature(p.OCR)
		for _, m := range methods[:min(maxRereads, len(methods))] {
			if ctx.Err() != nil || total >= maxDocumentRereads || !pageUnsettled(d, p) {
				break
			}
			total++
			page, err := m.read()
			if err != nil {
				if errors.Is(err, docread.ErrTimeout) || ctx.Err() != nil {
					return d.Rereads
				}
				break
			}
			d.Rereads = append(d.Rereads, storedReread{Page: p.Number, Source: m.source, OCR: page.OCR})
			// On a PDF whose higher-DPI OCR pass yields the exact same numbers as the prior
			// pass and leaves no unresolved fields (only a stable text-vs-OCR conflict such
			// as hidden white text), stop immediately instead of burning 300/400 DPI passes.
			sig := ocrNumbersSignature(page.OCR)
			if d.Kind == "pdf" && sig != "" && sig == prevSig &&
				!slices.ContainsFunc(pageResolutions(d, p), func(r docfields.Resolution) bool { return r.Status != "resolved" }) {
				break
			}
			prevSig = sig
		}
	}
	return d.Rereads
}

func resolutionViews(rs []docfields.Resolution) []DocumentFieldView {
	out := []DocumentFieldView{}
	for _, r := range rs {
		v := DocumentFieldView{Kind: string(r.Kind), Token: r.Token, Value: r.Value, Status: r.Status,
			Evidence: r.Evidence, Readings: []DocumentFieldReading{}}
		for _, s := range r.Seen {
			v.Readings = append(v.Readings, DocumentFieldReading{Source: s.Source, Raw: s.Raw, Value: s.Value, Problem: s.Problem})
		}
		out = append(out, v)
	}
	return out
}

// overlaps reports two boxes that share a baseline band and some horizontal extent.
func overlaps(a, b docread.Line) bool {
	ay, by := a.Y+a.Height/2, b.Y+b.Height/2
	band := max(a.Height, b.Height) * 0.6
	return abs64(ay-by) <= band && a.X < b.X+b.Width && b.X < a.X+a.Width
}

func abs64(f float64) float64 {
	if f < 0 {
		return -f
	}
	return f
}

// cleanFileName keeps the base name, without control characters, at most 120 bytes.
func cleanFileName(name string) string {
	name = filepath.Base(strings.ReplaceAll(name, `\`, "/"))
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, name)
	for len(name) > 120 {
		_, size := utf8.DecodeLastRuneInString(name)
		name = name[:len(name)-size]
	}
	if name == "" || name == "." || name == "/" {
		return "document"
	}
	return name
}

// readSentDocuments ensures every document a message sends has finished reading before
// the model runs: reusing any reading already finished on Attach, awaiting any in-flight
// background read, or falling back to a direct read. If ctx is canceled (Stop), it stops
// waiting without failing the document or deleting its source file.
func (a *API) readSentDocuments(ctx context.Context, sink turn.Sink, docs []storedDocument) ([]storedDocument, []string) {
	var read []storedDocument
	var failed []string
	for i, d := range docs {
		if latest, err := a.loadDocument(d.ID); err == nil {
			d = latest
		}
		if st := documentState(d); st == documentRead {
			read = append(read, d)
			continue
		} else if st == documentFailed {
			failed = append(failed, d.Name)
			continue
		}
		label := "Reading " + d.Name
		if len(docs) > 1 {
			label = fmt.Sprintf("Reading %s (%d of %d)", d.Name, i+1, len(docs))
		}
		sink.Step(documentStepKind, label)
		if active := a.activeDocumentRead(d.ID); active != nil {
			select {
			case <-active.done:
			case <-ctx.Done():
				return read, failed
			}
			if latest, err := a.loadDocument(d.ID); err == nil {
				d = latest
			}
		}
		if st := documentState(d); st == documentAttached || st == documentReading {
			var canceled bool
			d, canceled = a.readAttachedDocument(ctx, d)
			if canceled {
				return read, failed
			}
			if err := a.saveDocument(d); err != nil {
				d.State, d.ReadError = documentFailed, "The reading could not be saved."
			}
			if a.notifier != nil {
				a.notifier.Notify(Notice{Kind: "document.read", Payload: DocumentReadNotice{Document: documentView(d)}})
			}
		}
		if documentState(d) == documentRead {
			read = append(read, d)
		} else {
			failed = append(failed, d.Name)
		}
	}
	return read, failed
}

// documentStepKind labels the turn step shown while a sent document is read.
const documentStepKind = "document"

// sentDocuments lists the conversation's documents that messages sent and that were read.
func (a *API) sentDocuments(convID string) []storedDocument {
	docs, err := a.listDocuments(convID)
	if err != nil {
		return nil
	}
	var out []storedDocument
	for _, d := range docs {
		if d.TurnID != "" && documentState(d) == documentRead {
			out = append(out, d)
		}
	}
	return out
}
