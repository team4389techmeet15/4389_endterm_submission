package main

import (
	"encoding/xml"
	"fmt"
	"io"
	"os"
	"testing"
)

// readPlistTopDict reads the top-level dict of an XML property list and returns
// its string and boolean values. A nested value maps to nil. A repeated key is
// an error, because macOS would read only one of the two values.
func readPlistTopDict(path string) (map[string]any, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	d := xml.NewDecoder(f)
	out := map[string]any{}
	depth := 0
	key := ""
	for {
		tok, err := d.Token()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
			// depth 1 is <plist>, depth 2 the top-level <dict>, depth 3 its entries.
			if depth != 3 {
				continue
			}
			var value any
			switch t.Name.Local {
			case "key":
				var k string
				if err := d.DecodeElement(&k, &t); err != nil {
					return nil, err
				}
				if _, dup := out[k]; dup {
					return nil, fmt.Errorf("%s: key %s appears twice", path, k)
				}
				key = k
				depth--
				continue
			case "string":
				var s string
				if err := d.DecodeElement(&s, &t); err != nil {
					return nil, err
				}
				value = s
			case "true", "false":
				value = t.Name.Local == "true"
				if err := d.Skip(); err != nil {
					return nil, err
				}
			default:
				if err := d.Skip(); err != nil {
					return nil, err
				}
			}
			depth--
			if key == "" {
				return nil, fmt.Errorf("%s: <%s> without a key", path, t.Name.Local)
			}
			out[key] = value
			key = ""
		case xml.EndElement:
			depth--
		}
	}
}

// TestInfoPlistMinimumSystemVersion checks the macOS floor of both bundled apps
// (macOS 14, which the bundled detector needs; docs/design/configuration.md,
// section 8.1) and the keys that make the helper host a background-only app
// in Contents/Helpers (section 5.1).
func TestInfoPlistMinimumSystemVersion(t *testing.T) {
	want := map[string]map[string]any{
		"Info.plist": {
			"LSMinimumSystemVersion": "14.0",
			"CFBundleIdentifier":     "org.accesslayer.desktop",
			"CFBundleExecutable":     "accesslayer",
		},
		"helpers/Info.plist": {
			"LSMinimumSystemVersion": "14.0",
			"CFBundleIdentifier":     "org.accesslayer.desktop.helpers",
			"CFBundleExecutable":     "helperhost",
			"CFBundlePackageType":    "APPL",
			"LSUIElement":            true,
			"LSBackgroundOnly":       true,
		},
	}
	for path, keys := range want {
		got, err := readPlistTopDict(path)
		if err != nil {
			t.Errorf("%s: %v", path, err)
			continue
		}
		for k, v := range keys {
			if got[k] != v {
				t.Errorf("%s: %s = %#v, want %#v", path, k, got[k], v)
			}
		}
	}
}

func TestReadPlistTopDictRefusesRepeatedKey(t *testing.T) {
	path := t.TempDir() + "/Info.plist"
	body := `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
<key>LSMinimumSystemVersion</key><string>14.0</string>
<key>Nested</key><dict><key>LSMinimumSystemVersion</key><string>13.0</string></dict>
<key>LSMinimumSystemVersion</key><string>13.0</string>
</dict></plist>`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readPlistTopDict(path); err == nil {
		t.Fatal("a plist with a repeated top-level key was accepted")
	}
	body = `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
<key>Nested</key><dict><key>LSMinimumSystemVersion</key><string>13.0</string></dict>
<key>LSMinimumSystemVersion</key><string>14.0</string>
<key>LSUIElement</key><true/>
</dict></plist>`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := readPlistTopDict(path)
	if err != nil {
		t.Fatal(err)
	}
	if got["LSMinimumSystemVersion"] != "14.0" || got["LSUIElement"] != true || got["Nested"] != nil {
		t.Fatalf("got %#v", got)
	}
}
