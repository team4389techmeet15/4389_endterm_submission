// Package fixture writes small synthetic PDFs with known text, for tests and benchmarks.
// It uses only the standard library and the base-14 Helvetica font.
package fixture

import (
	"bytes"
	"fmt"
	"strings"
)

// Text is one string drawn at (X, Y) in PDF points from the top-left corner.
type Text struct {
	X, Y, Size float64
	S          string
	// Invisible draws the string with text render mode 3: it is in the text layer and not
	// on the page. LiteParse drops such text when visible text dominates the page.
	Invisible bool
	// White draws the string in white on the white page: it stays in the text layer.
	White bool
}

// Page is one A4 page of text.
type Page struct {
	Texts []Text
	// Rules are horizontal lines: x1, y, x2, in points from the top-left corner.
	Rules [][3]float64
}

const pageW, pageH = 595.0, 842.0

// PDF writes the pages as a PDF.
func PDF(pages []Page) []byte { return PDFWithShapes(pages, nil) }

// PDFWithShapes writes the pages and draws shapes[i] on page i as filled rectangles in a
// 5x7 dot font. Shapes are visible on the page and absent from the text layer.
func PDFWithShapes(pages []Page, shapes map[int][]Shape) []byte {
	var objs []string
	add := func(s string) int { objs = append(objs, s); return len(objs) }

	catalog := add("") // filled below
	pagesObj := add("")
	font := add("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>")
	var kids []string
	for _, p := range pages {
		var c bytes.Buffer
		for _, r := range p.Rules {
			fmt.Fprintf(&c, "0.5 w %.2f %.2f m %.2f %.2f l S\n", r[0], pageH-r[1], r[2], pageH-r[1])
		}
		for _, sh := range shapes[len(kids)] {
			drawShape(&c, sh)
		}
		for _, t := range p.Texts {
			mode := 0
			if t.Invisible {
				mode = 3
			}
			fill := "0 g"
			if t.White {
				fill = "1 g"
			}
			fmt.Fprintf(&c, "BT %s /F1 %.1f Tf %d Tr %.2f %.2f Td (%s) Tj ET\n", fill, t.Size, mode, t.X, pageH-t.Y, escape(t.S))
		}
		content := add(fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", c.Len(), c.String()))
		page := add(fmt.Sprintf("<< /Type /Page /Parent %d 0 R /MediaBox [0 0 %.0f %.0f] /Resources << /Font << /F1 %d 0 R >> >> /Contents %d 0 R >>",
			pagesObj, pageW, pageH, font, content))
		kids = append(kids, fmt.Sprintf("%d 0 R", page))
	}
	objs[catalog-1] = fmt.Sprintf("<< /Type /Catalog /Pages %d 0 R >>", pagesObj)
	objs[pagesObj-1] = fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), len(kids))

	var out bytes.Buffer
	out.WriteString("%PDF-1.4\n%\xe2\xe3\xcf\xd3\n")
	offsets := make([]int, len(objs))
	for i, o := range objs {
		offsets[i] = out.Len()
		fmt.Fprintf(&out, "%d 0 obj\n%s\nendobj\n", i+1, o)
	}
	xref := out.Len()
	fmt.Fprintf(&out, "xref\n0 %d\n0000000000 65535 f \n", len(objs)+1)
	for _, off := range offsets {
		fmt.Fprintf(&out, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&out, "trailer\n<< /Size %d /Root %d 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, catalog, xref)
	return out.Bytes()
}

func escape(s string) string {
	return strings.NewReplacer(`\`, `\\`, "(", `\(`, ")", `\)`).Replace(s)
}

// Shape is a string of digits, '.', ',' and '-' drawn as vector dots, with Size the cap
// height in points.
type Shape struct {
	X, Y, Size float64
	S          string
}

// dots holds a 5x7 dot pattern for each character, top row first.
var dots = map[rune][7]string{
	'0': {".###.", "#...#", "#...#", "#...#", "#...#", "#...#", ".###."},
	'1': {"..#..", ".##..", "..#..", "..#..", "..#..", "..#..", ".###."},
	'2': {".###.", "#...#", "....#", "...#.", "..#..", ".#...", "#####"},
	'3': {".###.", "#...#", "....#", "..##.", "....#", "#...#", ".###."},
	'4': {"...#.", "..##.", ".#.#.", "#..#.", "#####", "...#.", "...#."},
	'5': {"#####", "#....", "####.", "....#", "....#", "#...#", ".###."},
	'6': {"..##.", ".#...", "#....", "####.", "#...#", "#...#", ".###."},
	'7': {"#####", "....#", "...#.", "..#..", ".#...", ".#...", ".#..."},
	'8': {".###.", "#...#", "#...#", ".###.", "#...#", "#...#", ".###."},
	'9': {".###.", "#...#", "#...#", ".####", "....#", "...#.", ".##.."},
	'.': {".....", ".....", ".....", ".....", ".....", ".##..", ".##.."},
	',': {".....", ".....", ".....", ".....", ".##..", "..#..", ".#..."},
	'-': {".....", ".....", ".....", "#####", ".....", ".....", "....."},
}

func drawShape(c *bytes.Buffer, sh Shape) {
	d := sh.Size / 7 // one dot
	x := sh.X
	for _, r := range sh.S {
		pat, ok := dots[r]
		if !ok {
			x += 6 * d
			continue
		}
		for row, line := range pat {
			for col, ch := range line {
				if ch == '#' {
					top := sh.Y - sh.Size + float64(row)*d
					fmt.Fprintf(c, "%.2f %.2f %.2f %.2f re f\n", x+float64(col)*d, pageH-top-d, d, d)
				}
			}
		}
		x += 6 * d
	}
}
