package web

import "context"

// Filter turns a fetched page into the text the model may see. It is a
// black-box seam: later implementations may strip instructions or summarize.
type Filter interface {
	Clean(ctx context.Context, page Page) (string, error)
}

// PassThrough is a Filter that returns the page text unchanged.
type PassThrough struct{}

// Clean returns page.Text.
func (PassThrough) Clean(_ context.Context, page Page) (string, error) { return page.Text, nil }
