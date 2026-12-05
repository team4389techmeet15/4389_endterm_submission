package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"accesslayer/internal/docread"
	"accesslayer/internal/egress"
	"accesslayer/internal/secrets"
)

// Documents on mobile (Proposal DA-121, docs/design/mobile.md, section 5). The phone cannot
// run the LiteParse reader at a usable speed, so an attached document is read by LlamaParse
// with the user's own API key. Before every upload a native dialog says that the document
// leaves the phone and what LlamaParse sees; nothing is sent without that yes. The file goes
// under a neutral name, with LlamaParse's cache off, through Tor when it is on and the egress
// journal. The text that comes back is stored as the document's reading and is outside text
// like any other reading: the screen, read_document and the turn rules are unchanged.

// SecretSlot keeps one secret outside the main Keychain service, whose unreferenced items
// startup prunes.
type SecretSlot interface {
	// Load returns nil and no error when nothing is saved.
	Load(ctx context.Context) ([]byte, error)
	Save(ctx context.Context, value []byte) error
	Delete(ctx context.Context) error
}

const (
	// parseTier is LlamaParse's balanced tier.
	parseTier = "cost_effective"
)

// parsePoll is the pause between job reads; LlamaParse's own examples poll every 2 s.
var parsePoll = 2 * time.Second

var (
	errParseDeclined = errors.New("the user kept the document on the phone")
	errParseNoKey    = errors.New("no LlamaParse API key")
	errParseKey      = errors.New("LlamaParse refused the API key")
	errParseFailed   = errors.New("LlamaParse could not read the document")
)

// parseFailure is the message a document shows when LlamaParse did not read it.
func parseFailure(err error) string {
	switch {
	case errors.Is(err, errParseDeclined):
		return "The document stayed on your phone, so it was not read."
	case errors.Is(err, errParseNoKey):
		return "Reading documents on the phone needs your LlamaParse API key. Attach the document again to enter it."
	case errors.Is(err, errParseKey):
		return "LlamaParse did not accept the API key, so it was removed. Attach the document again to enter a new one."
	case errors.Is(err, errTorNotReady):
		return "Tor is not ready yet, so the document was not sent. Try again in a moment."
	case errors.Is(err, docread.ErrTimeout):
		return "LlamaParse took too long to read the document."
	}
	return "LlamaParse could not read the document."
}

// readRemoteDocument asks the user, then has LlamaParse read data.
func (a *API) readRemoteDocument(ctx context.Context, data []byte) (*docread.Document, error) {
	kind, fileName, contentType := remoteFileOf(data)
	if kind == "" {
		return nil, docread.ErrUnreadable
	}
	if a.prompter == nil {
		return nil, errParseDeclined
	}
	yes, err := a.prompter.Confirm(ctx, ConfirmRequest{
		Title:   "Send this document to LlamaParse?",
		Message: "This document leaves your phone and goes to LlamaParse, which reads it for the app.",
		Detail: "LlamaParse receives the whole file, named " + fileName + " instead of its own name, and reads all of its text. " +
			"The app asks it not to keep the file in its cache. LlamaParse sees your IP address unless Tor is on. " +
			"The text it returns is treated as outside text, as any document is.",
		ConfirmLabel: "Send to LlamaParse",
		CancelLabel:  "Keep on phone",
	})
	if err != nil {
		return nil, err
	}
	if !yes {
		return nil, errParseDeclined
	}
	key, err := a.parseKey(ctx)
	if err != nil {
		return nil, err
	}
	defer secrets.Wipe(key)
	tor, err := a.torSOCKS(ctx, a.serviceSnapshot(ctx))
	if err != nil {
		return nil, err
	}
	ep, err := egress.NewParseEndpoint(egress.ParseEndpointConfig{Journal: a.journal, TorSOCKS: tor})
	if err != nil {
		return nil, err
	}
	defer ep.Close()
	return a.parseWith(ctx, ep, key, kind, fileName, contentType, data)
}

// parseEndpoint is the part of egress.ParseEndpoint parseWith uses.
type parseEndpoint interface {
	Upload(ctx context.Context, key []byte, fileName, contentType string, data, configuration []byte) (*egress.Response, error)
	Job(ctx context.Context, key []byte, jobID, expand string) (*egress.Response, error)
}

// parseWith uploads data, waits for the job and maps its result.
func (a *API) parseWith(ctx context.Context, ep parseEndpoint, key []byte, kind, fileName, contentType string, data []byte) (*docread.Document, error) {
	ctx, cancel := context.WithTimeout(ctx, docread.MaxTimeout)
	defer cancel()
	config, _ := json.Marshal(map[string]any{
		"tier": parseTier, "version": "latest", "disable_cache": true,
		"page_ranges": map[string]int{"max_pages": docread.MaxPages},
	})
	resp, err := ep.Upload(ctx, key, fileName, contentType, data, config)
	if err != nil {
		return nil, a.parseErr(ctx, err)
	}
	if err := a.checkParseStatus(ctx, resp); err != nil {
		return nil, err
	}
	var job parseJob
	if json.Unmarshal(resp.Body, &job) != nil {
		return nil, errParseFailed
	}
	id := job.id()
	for status := job.status(); status != "COMPLETED"; status = job.status() {
		if status == "FAILED" || status == "CANCELLED" {
			return nil, errParseFailed
		}
		select {
		case <-ctx.Done():
			return nil, docread.ErrTimeout
		case <-time.After(parsePoll):
		}
		resp, err := ep.Job(ctx, key, id, "")
		if err != nil {
			return nil, a.parseErr(ctx, err)
		}
		if err := a.checkParseStatus(ctx, resp); err != nil {
			return nil, err
		}
		job = parseJob{}
		if json.Unmarshal(resp.Body, &job) != nil {
			return nil, errParseFailed
		}
	}
	resp, err = ep.Job(ctx, key, id, egress.ParseExpand)
	if err != nil {
		return nil, a.parseErr(ctx, err)
	}
	if err := a.checkParseStatus(ctx, resp); err != nil {
		return nil, err
	}
	return parseResult(resp.Body, kind)
}

func (a *API) parseErr(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return docread.ErrTimeout
	}
	return errParseFailed
}

// checkParseStatus turns a refused key into errParseKey, and forgets that key.
func (a *API) checkParseStatus(ctx context.Context, resp *egress.Response) error {
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		if a.parseKeys != nil {
			_ = a.parseKeys.Delete(ctx)
		}
		return errParseKey
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		return errParseFailed
	}
	return nil
}

// parseKey returns the saved key, or asks for one in a native secure field and saves it.
func (a *API) parseKey(ctx context.Context) ([]byte, error) {
	if a.parseKeys == nil {
		return nil, errParseNoKey
	}
	key, err := a.parseKeys.Load(ctx)
	if err != nil {
		return nil, err
	}
	if len(key) > 0 {
		return key, nil
	}
	key, ok, err := a.prompter.ReadSecret(ctx, SecretPromptRequest{
		Title:        "LlamaParse API key",
		Message:      "Documents on the phone are read by LlamaParse with your own API key, from cloud.llamaindex.ai. The key stays in the Keychain.",
		Placeholder:  "llx-…",
		ConfirmLabel: "Save",
		CancelLabel:  "Cancel",
	})
	if err != nil {
		return nil, err
	}
	key = []byte(strings.TrimSpace(string(key)))
	if !ok || len(key) == 0 {
		return nil, errParseNoKey
	}
	if err := a.parseKeys.Save(ctx, key); err != nil {
		secrets.Wipe(key)
		return nil, err
	}
	return key, nil
}

// remoteFileOf names the upload by the file's kind, never by its own name.
func remoteFileOf(data []byte) (kind, fileName, contentType string) {
	head := data[:min(len(data), 16)]
	switch sniffDocumentKind("", data) {
	case "pdf":
		return "pdf", "document_1.pdf", "application/pdf"
	case "image":
		switch {
		case strings.HasPrefix(string(head), "\x89PNG"):
			return "image", "document_1.png", "image/png"
		case len(head) >= 3 && head[0] == 0xFF && head[1] == 0xD8:
			return "image", "document_1.jpg", "image/jpeg"
		case strings.HasPrefix(string(head), "RIFF"):
			return "image", "document_1.webp", "image/webp"
		case strings.HasPrefix(string(head), "II*") || strings.HasPrefix(string(head), "MM\x00*"):
			return "image", "document_1.tiff", "image/tiff"
		default:
			return "image", "document_1.heic", "image/heic"
		}
	}
	return "", "", ""
}

// parseJob reads both job shapes: the upload's, with id and status at the top, and the
// job read's, with them under "job".
type parseJob struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Job    *struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	} `json:"job"`
}

func (j parseJob) id() string {
	if j.Job != nil {
		return j.Job.ID
	}
	return j.ID
}

func (j parseJob) status() string {
	if j.Job != nil {
		return j.Job.Status
	}
	return j.Status
}

type parseBox struct {
	X, Y, W, H float64
	Confidence *float64 `json:"confidence"`
}

type parseItem struct {
	Type  string     `json:"type"`
	Value string     `json:"value"`
	MD    string     `json:"md"`
	BBox  []parseBox `json:"bbox"`
}

// parseResult maps LlamaParse's pages to the reader's pages. Each item becomes lines at its
// box; a page without items falls back to its plain text, line by line, without boxes. The
// reading is stored as the page's OCR reading: LlamaParse read the page, the PDF's own
// text layer was not read on the phone.
func parseResult(body []byte, kind string) (*docread.Document, error) {
	var res struct {
		Text *struct {
			Pages []struct {
				PageNumber int    `json:"page_number"`
				Text       string `json:"text"`
			} `json:"pages"`
		} `json:"text"`
		Items *struct {
			Pages []struct {
				PageNumber int         `json:"page_number"`
				PageWidth  float64     `json:"page_width"`
				PageHeight float64     `json:"page_height"`
				Items      []parseItem `json:"items"`
				Success    *bool       `json:"success"`
			} `json:"pages"`
		} `json:"items"`
	}
	if json.Unmarshal(body, &res) != nil {
		return nil, errParseFailed
	}
	pages := map[int]*docread.Page{}
	var order []int
	page := func(n int) *docread.Page {
		if p, ok := pages[n]; ok {
			return p
		}
		p := &docread.Page{Number: n}
		pages[n] = p
		order = append(order, n)
		return p
	}
	if res.Items != nil {
		for _, ip := range res.Items.Pages {
			if ip.PageNumber < 1 || ip.PageNumber > docread.MaxPages || (ip.Success != nil && !*ip.Success) {
				continue
			}
			p := page(ip.PageNumber)
			p.Width, p.Height = ip.PageWidth, ip.PageHeight
			for _, it := range ip.Items {
				text := it.Value
				if text == "" || it.Type == "table" || it.Type == "list" {
					text = it.MD
				}
				lines := nonEmptyLines(text)
				for i, l := range lines {
					line := docread.Line{Text: l, Confidence: 1}
					if len(it.BBox) > 0 {
						b := it.BBox[0]
						if len(it.BBox) == len(lines) {
							b = it.BBox[i]
						}
						line.X, line.Y, line.Width, line.Height = b.X, b.Y, b.W, b.H
						if b.Confidence != nil && *b.Confidence >= 0 && *b.Confidence <= 1 {
							line.Confidence = *b.Confidence
						}
					}
					p.OCR = append(p.OCR, line)
				}
			}
		}
	}
	if res.Text != nil {
		for _, tp := range res.Text.Pages {
			if tp.PageNumber < 1 || tp.PageNumber > docread.MaxPages {
				continue
			}
			if p, ok := pages[tp.PageNumber]; ok && len(p.OCR) > 0 {
				continue
			}
			p := page(tp.PageNumber)
			for _, l := range nonEmptyLines(tp.Text) {
				p.OCR = append(p.OCR, docread.Line{Text: l, Confidence: 1})
			}
		}
	}
	if len(order) == 0 {
		return nil, errParseFailed
	}
	doc := &docread.Document{Kind: kind, Engine: "LlamaParse v2 (" + parseTier + ")"}
	for n := 1; n <= docread.MaxPages; n++ {
		if p, ok := pages[n]; ok {
			doc.Pages = append(doc.Pages, *p)
		}
	}
	return doc, nil
}

func nonEmptyLines(s string) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}
