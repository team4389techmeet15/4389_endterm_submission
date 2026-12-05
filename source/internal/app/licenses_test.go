package app

import (
	"io"
	"io/fs"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
)

const testLicenseIndex = `[
 {"id": "python-torch", "name": "torch", "version": "2.15.0", "license": "BSD-3-Clause",
  "files": ["detector/python/lib/python3.12/site-packages/torch-2.15.0.dist-info/licenses/LICENSE"]},
 {"id": "tor", "name": "Tor", "version": "0.4.9.17", "license": "BSD-3-Clause. This build declares GPL-3.0.",
  "files": ["licenses/tor/tor.txt", "licenses/tor/gpl-3.0.txt"]}
]
`

func licenseFS() fstest.MapFS {
	return fstest.MapFS{
		"licenses/index.json":      {Data: []byte(testLicenseIndex)},
		"licenses/tor/tor.txt":     {Data: []byte("Tor is BSD-3-Clause.\n")},
		"licenses/tor/gpl-3.0.txt": {Data: []byte("GNU GENERAL PUBLIC LICENSE\n")},
		"detector/python/lib/python3.12/site-packages/torch-2.15.0.dist-info/licenses/LICENSE": {Data: []byte("<b>BSD</b> for torch\n")},
	}
}

func TestGetLicenseNotices(t *testing.T) {
	a := New(Dependencies{Licenses: licenseFS()})
	resp, err := a.GetLicenseNotices(t.Context(), GetLicenseNoticesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	want := []LicenseNotice{
		{ID: "python-torch", Name: "torch", Version: "2.15.0", License: "BSD-3-Clause"},
		{ID: "tor", Name: "Tor", Version: "0.4.9.17", License: "BSD-3-Clause. This build declares GPL-3.0."},
	}
	if len(resp.Notices) != len(want) {
		t.Fatalf("notices = %+v", resp.Notices)
	}
	for i := range want {
		if resp.Notices[i] != want[i] {
			t.Errorf("notice %d = %+v, want %+v", i, resp.Notices[i], want[i])
		}
	}

	text, err := a.GetLicenseNotice(t.Context(), GetLicenseNoticeRequest{ID: "tor"})
	if err != nil {
		t.Fatal(err)
	}
	if text.ID != "tor" || text.Name != "Tor" ||
		text.Text != "licenses/tor/tor.txt\n\nTor is BSD-3-Clause.\n\nlicenses/tor/gpl-3.0.txt\n\nGNU GENERAL PUBLIC LICENSE\n" {
		t.Fatalf("tor notice = %+v", text)
	}
	// The text stays plain: the page shows it as text, never as markup.
	torch, err := a.GetLicenseNotice(t.Context(), GetLicenseNoticeRequest{ID: "python-torch"})
	if err != nil || !strings.Contains(torch.Text, "<b>BSD</b> for torch") {
		t.Fatalf("torch notice = %+v, %v", torch, err)
	}
	if _, err := a.GetLicenseNotice(t.Context(), GetLicenseNoticeRequest{ID: "nope"}); apiCode(err) != "not_found" {
		t.Fatalf("unknown id: %v, want not_found", err)
	}
}

func TestGetLicenseNoticeRefusesTraversal(t *testing.T) {
	a := New(Dependencies{Licenses: licenseFS()})
	for _, id := range []string{"../tor", "tor/..", "..", "licenses/tor", `tor\x`, "", "Tor"} {
		if _, err := a.GetLicenseNotice(t.Context(), GetLicenseNoticeRequest{ID: id}); apiCode(err) != "invalid_params" {
			t.Errorf("id %q: %v, want invalid_params", id, err)
		}
	}
	// An index that names a file outside the notice folders is refused as a whole.
	for _, file := range []string{"../etc/passwd", "/etc/passwd", "licenses/../../x", "Contents/MacOS/accesslayer", "licenses/tor/../../x"} {
		fsys := licenseFS()
		fsys["licenses/index.json"] = &fstest.MapFile{Data: []byte(`[{"id": "x", "name": "x", "version": "1", "license": "MIT", "files": ["` + file + `"]}]`)}
		b := New(Dependencies{Licenses: fsys})
		if _, err := b.GetLicenseNotices(t.Context(), GetLicenseNoticesRequest{}); apiCode(err) != "licenses_unavailable" {
			t.Errorf("index file %q: %v, want licenses_unavailable", file, err)
		}
		if _, err := b.GetLicenseNotice(t.Context(), GetLicenseNoticeRequest{ID: "x"}); apiCode(err) != "licenses_unavailable" {
			t.Errorf("index file %q, notice: %v, want licenses_unavailable", file, err)
		}
	}
	if _, err := New(Dependencies{}).GetLicenseNotices(t.Context(), GetLicenseNoticesRequest{}); apiCode(err) != "licenses_unavailable" {
		t.Errorf("no notices: %v, want licenses_unavailable", err)
	}
}

// hugeNoticeFS serves the test index and one notice file of size bytes, made as it is read,
// and counts the bytes read from that file. It has only Open, so fs.ReadFile reads through it.
type hugeNoticeFS struct {
	files fstest.MapFS
	size  int64
	read  *atomic.Int64
}

type hugeNotice struct {
	fs   hugeNoticeFS
	left int64
}

func (f hugeNoticeFS) Open(name string) (fs.File, error) {
	if name == "licenses/tor/tor.txt" {
		return &hugeNotice{fs: f, left: f.size}, nil
	}
	return f.files.Open(name)
}

func (n *hugeNotice) Stat() (fs.FileInfo, error) {
	return fstest.MapFS{"tor.txt": {Data: nil}}.Stat("tor.txt")
}

func (n *hugeNotice) Read(p []byte) (int, error) {
	if n.left == 0 {
		return 0, io.EOF
	}
	k := min(int64(len(p)), n.left)
	for i := range k {
		p[i] = 'a'
	}
	n.left -= k
	n.fs.read.Add(k)
	return int(k), nil
}

func (n *hugeNotice) Close() error { return nil }

// A notice over the limit is refused after the limit is read, not after the whole file.
func TestLicenseNoticeStopsReadingAtTheLimit(t *testing.T) {
	read := new(atomic.Int64)
	a := New(Dependencies{Licenses: hugeNoticeFS{files: licenseFS(), size: 4 * maxLicenseText, read: read}})
	if _, err := a.GetLicenseNotice(t.Context(), GetLicenseNoticeRequest{ID: "tor"}); apiCode(err) != "licenses_unavailable" {
		t.Fatalf("a notice over the limit: %v, want licenses_unavailable", err)
	}
	if n := read.Load(); n > maxLicenseText+1 {
		t.Fatalf("read %d bytes of a notice over the %d byte limit", n, maxLicenseText)
	}
}
