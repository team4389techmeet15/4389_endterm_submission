package goliteparse

// Document is what the reader found in one input. A PDF has a text-layer reading and an
// OCR reading for each page; an image has an OCR reading only. The two readings are never
// merged: a caller that needs one value compares them itself.
type Document struct {
	// Kind is "pdf" or "image".
	Kind  string `json:"kind"`
	Pages []Page `json:"pages"`
	// Engine names the LiteParse and OCR versions inside the module.
	Engine string `json:"engine"`
}

// Page is one page of a document. Coordinates are PDF points from the top-left corner.
type Page struct {
	// Number is 1-based.
	Number int     `json:"number"`
	Width  float64 `json:"width"`
	Height float64 `json:"height"`
	// TextLayer holds the lines embedded in the PDF, read with OCR off. It is empty for
	// an image and for a scanned page.
	TextLayer []Line `json:"text_layer"`
	// OCR holds the lines recognized on the rendered page alone, without the text layer.
	// It is empty when OCR was not requested.
	OCR []Line `json:"ocr"`
	// Render is the page as PNG at the requested DPI, or nil when not requested.
	Render []byte `json:"render,omitempty"`
}

// Line is one line of text with its box.
type Line struct {
	Text   string  `json:"text"`
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	Width  float64 `json:"width"`
	Height float64 `json:"height"`
	// Confidence is in [0, 1]. A text-layer line has confidence 1.
	Confidence float64 `json:"confidence"`
}

// ReadOptions selects what one Read call produces.
type ReadOptions struct {
	// OCR runs OCR on each rendered page. A PDF without OCR yields its text layer only;
	// an image without OCR yields nothing.
	OCR bool
	// Renders returns each page as PNG.
	Renders bool
	// DPI is the render resolution for OCR and renders. Zero means 150.
	DPI int
	// MaxPages stops after this many pages. Zero means 20.
	MaxPages int
	// Pages selects 1-based PDF pages to read, for example to read one page again at a
	// higher DPI. Empty means every page up to MaxPages. An image has one page.
	Pages []int
}
