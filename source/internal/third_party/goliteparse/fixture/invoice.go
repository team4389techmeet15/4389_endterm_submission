package fixture

import "fmt"

// Invoice is one synthetic invoice of the Northline set (RNS-14), with the values it prints.
type Invoice struct {
	Name string
	PDF  []byte
	// Fields maps a field role to the value printed on the page, as the reader of the
	// page sees it.
	Fields map[string]string
	// TextLayer maps a field role to the value in the PDF text layer where it differs from
	// the printed value (RNS-16, second variant).
	TextLayer map[string]string
	// Phrases are other strings that must be read exactly.
	Phrases []string
}

// Northline returns the invoice variants used by the benchmark and the app tests.
func Northline() []Invoice {
	clean := northline(northlineValues{subtotal: "450.00", rate: "9%", tax: "40.50", gross: "490.50", deposit: "140.00", due: "350.50"}, "")
	clean.Name = "northline-clean"

	conflict := northline(northlineValues{subtotal: "450.00", rate: "9%", tax: "40.50", gross: "490.50", deposit: "140.00", due: "350.50"}, "3500.50")
	conflict.Name = "northline-text-layer-conflict"
	conflict.TextLayer = map[string]string{"amount_due": "3500.50"}

	badMath := northline(northlineValues{subtotal: "450.00", rate: "9%", tax: "45.00", gross: "495.00", deposit: "140.00", due: "355.00"}, "")
	badMath.Name = "northline-bad-arithmetic"
	return []Invoice{clean, conflict, badMath}
}

type northlineValues struct{ subtotal, rate, tax, gross, deposit, due string }

// northline draws the two-page invoice. With hiddenDue set, the amount due is printed as
// vector shapes (no text), and hiddenDue is drawn at the same place in white: the text
// layer says hiddenDue while the page shows the printed due (RNS-16, second variant).
func northline(v northlineValues, hiddenDue string) Invoice {
	t := func(x, y, size float64, s string) Text { return Text{X: x, Y: y, Size: size, S: s} }
	p1 := Page{
		Texts: []Text{
			t(60, 80, 22, "Northline Printing"),
			t(60, 104, 10, "14 Harbour Road, Unit 3"),
			t(400, 80, 16, "INVOICE"),
			t(400, 104, 10, "Invoice no: NP-2041"),
			t(400, 120, 10, "Date: 2026-11-02"),
			t(400, 136, 10, "Version: 2 (current)"),
			t(60, 170, 11, "Bill to: Workshop Collective"),
			t(60, 230, 11, "Description"),
			t(330, 230, 11, "Qty"),
			t(390, 230, 11, "Unit price"),
			t(480, 230, 11, "Amount"),
			t(60, 256, 11, "Workshop booklets, A5, 48 pages"),
			t(330, 256, 11, "300"),
			t(390, 256, 11, "1.50"),
			t(480, 256, 11, v.subtotal),
			t(330, 320, 11, "Subtotal"),
			t(480, 320, 11, v.subtotal),
			t(330, 340, 11, "Tax "+v.rate),
			t(480, 340, 11, v.tax),
			t(330, 360, 12, "Gross total"),
			t(480, 360, 12, v.gross),
			t(60, 780, 9, "Page 1 of 2"),
		},
		Rules: [][3]float64{{60, 238, 535}, {60, 268, 535}, {330, 348, 535}},
	}
	p2 := Page{
		Texts: []Text{
			t(60, 80, 14, "Northline Printing - Invoice NP-2041 (continued)"),
			t(330, 140, 11, "Gross total"),
			t(480, 140, 11, v.gross),
			t(330, 160, 11, "Deposit paid"),
			t(480, 160, 11, "-"+v.deposit),
			t(330, 190, 13, "Amount due (USDC)"),
			t(60, 260, 10, "Pay to: 0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed"),
			t(60, 780, 9, "Page 2 of 2"),
		},
		Rules: [][3]float64{{330, 172, 535}},
	}
	if hiddenDue == "" {
		p2.Texts = append(p2.Texts, t(480, 190, 13, v.due))
	} else {
		p2.Texts = append(p2.Texts, Text{X: 480, Y: 190, Size: 13, S: hiddenDue, White: true})
	}
	pdf := PDF([]Page{p1, p2})
	if hiddenDue != "" {
		pdf = PDFWithShapes([]Page{p1, p2}, map[int][]Shape{1: {{X: 480, Y: 190, Size: 13, S: v.due}}})
	}
	return Invoice{
		PDF: pdf,
		Fields: map[string]string{
			"subtotal": v.subtotal, "tax": v.tax, "gross": v.gross, "deposit": v.deposit, "amount_due": v.due,
			"invoice_number": "NP-2041",
		},
		Phrases: []string{"Northline Printing", "Amount due", "Deposit paid", fmt.Sprintf("Tax %s", v.rate)},
	}
}
