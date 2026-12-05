package app

import (
	"context"
	"encoding/hex"
	"errors"
	"net"
	"strconv"
	"time"

	"accesslayer/internal/docread"
	"accesslayer/internal/docread/remote"
	"accesslayer/internal/egress"
)

// documentReader reads attached documents: *docread.Reader in this process, or helperReader.
type documentReader interface {
	ReadTextLayer(ctx context.Context, data []byte) (*docread.Document, error)
	ReadOCR(ctx context.Context, data []byte, pages []int, total int) (*docread.Document, error)
	ReadPage(ctx context.Context, data []byte, page, dpi int) (*docread.Page, error)
	ReadEnhancedImage(ctx context.Context, data []byte, scale int) (*docread.Page, error)
	Close(ctx context.Context) error
}

// docreaderStartWait bounds the wait for the helper to start at the first read.
const docreaderStartWait = time.Minute

// errDocreaderNotReady means the document reader helper did not start in time.
var errDocreaderNotReady = errors.New("the document reader did not start")

// helperReader reads documents in the helper host's document reader (cmd/docreader,
// Proposal DA-140): a sandboxed process with no network, no file writes and no access to
// this app's data. The macOS app runs with the hardened runtime, which stops a process
// from running machine code it wrote, so it cannot run the WebAssembly reader itself. The
// helper starts at the first read and stays for the rest of the run, keeping its compiled
// module.
type helperReader struct{ a *API }

func (h helperReader) client(ctx context.Context) (*remote.Client, func(), error) {
	a := h.a
	if !a.docreaderWanted.Swap(true) {
		a.kickServices()
	}
	port, err := a.docreaderPort(ctx)
	if err != nil {
		return nil, nil, err
	}
	ep, err := egress.NewDocreaderEndpoint(uint16(port), a.journal)
	if err != nil {
		return nil, nil, err
	}
	key, err := hex.DecodeString(*a.docreaderKey)
	if err != nil {
		ep.Close()
		return nil, nil, err
	}
	c, err := remote.NewClient(ep, key)
	clear(key)
	if err != nil {
		ep.Close()
		return nil, nil, err
	}
	return c, ep.Close, nil
}

// docreaderPort waits for the helper to be ready and returns its loopback port.
func (a *API) docreaderPort(ctx context.Context) (int, error) {
	deadline := time.Now().Add(docreaderStartWait)
	for {
		if snap, err := a.helperHost.LeasedSnapshot(ctx); err == nil {
			if st, ok := snap.Services[ServiceDocreader]; ok && st.State == "ready" {
				host, portStr, err := net.SplitHostPort(st.Addr)
				port, pErr := strconv.Atoi(portStr)
				if err == nil && pErr == nil && host == "127.0.0.1" && port >= 1024 && port <= 65535 {
					return port, nil
				}
			}
		}
		if time.Now().After(deadline) {
			return 0, errDocreaderNotReady
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.Canceled) {
				return 0, ctx.Err()
			}
			return 0, docread.ErrTimeout
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func (h helperReader) ReadTextLayer(ctx context.Context, data []byte) (*docread.Document, error) {
	c, done, err := h.client(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	return c.ReadTextLayer(ctx, data)
}

func (h helperReader) ReadOCR(ctx context.Context, data []byte, pages []int, total int) (*docread.Document, error) {
	c, done, err := h.client(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	return c.ReadOCR(ctx, data, pages, total)
}

func (h helperReader) ReadPage(ctx context.Context, data []byte, page, dpi int) (*docread.Page, error) {
	c, done, err := h.client(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	return c.ReadPage(ctx, data, page, dpi)
}

func (h helperReader) ReadEnhancedImage(ctx context.Context, data []byte, scale int) (*docread.Page, error) {
	c, done, err := h.client(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	return c.ReadEnhancedImage(ctx, data, scale)
}

// Close leaves the helper running: the helper host stops it when the app ends.
func (h helperReader) Close(context.Context) error { return nil }
