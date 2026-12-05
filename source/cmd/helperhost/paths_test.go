//go:build darwin

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const helperExe = "Contents/Helpers/AccessLayer Helpers.app/Contents/MacOS/helperhost"

func TestPathsFor(t *testing.T) {
	home := "/Users/" + strings.Repeat("u", 32)
	got, err := pathsFor("/A/AccessLayer.app/"+helperExe, home)
	if err != nil {
		t.Fatal(err)
	}
	want := paths{
		MainContents: "/A/AccessLayer.app/Contents",
		HostContents: "/A/AccessLayer.app/Contents/Helpers/AccessLayer Helpers.app/Contents",
		Data:         home + "/Library/Application Support/AccessLayer Helpers",
		Socket:       home + "/Library/Containers/org.accesslayer.desktop/Data/tmp/hh.sock",
	}
	if got != want {
		t.Fatalf("pathsFor:\n got %+v\nwant %+v", got, want)
	}
	if !strings.HasSuffix(got.Socket, "Containers/org.accesslayer.desktop/Data/tmp/hh.sock") {
		t.Fatalf("Socket %q", got.Socket)
	}
	if n := len(got.Socket); n > maxSocketPath {
		t.Fatalf("socket path for a 32-character user name is %d bytes, over %d", n, maxSocketPath)
	}
}

func TestPathsForReadsBundleID(t *testing.T) {
	app := filepath.Join(t.TempDir(), "AccessLayer.app")
	exe := filepath.Join(app, helperExe)
	if err := os.MkdirAll(filepath.Dir(exe), 0o700); err != nil {
		t.Fatal(err)
	}
	plist := filepath.Join(app, "Contents", "Info.plist")
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(plist, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	socket := func() string {
		t.Helper()
		p, err := pathsFor(exe, "/Users/u")
		if err != nil {
			t.Fatal(err)
		}
		return p.Socket
	}

	write("<plist><dict>\n\t<key>CFBundleIdentifier</key>\n\t<string>org.example.wallet-test</string>\n</dict></plist>\n")
	if got := socket(); got != "/Users/u/Library/Containers/org.example.wallet-test/Data/tmp/hh.sock" {
		t.Errorf("plist bundle ID: socket %q", got)
	}
	for _, id := range []string{"..", ".", "org/../..", "org..x", ".org.x", "noDots", ""} {
		write("<key>CFBundleIdentifier</key><string>" + id + "</string>")
		if got := socket(); got != "/Users/u/Library/Containers/org.accesslayer.desktop/Data/tmp/hh.sock" {
			t.Errorf("bundle ID %q: socket %q, want the default container", id, got)
		}
	}
}

func TestPathsForRefusesOtherLayouts(t *testing.T) {
	for _, tc := range []struct{ exe, home string }{
		{"/usr/local/bin/helperhost", "/Users/u"},
		{"/A/AccessLayer.app/Contents/MacOS/helperhost", "/Users/u"},
		{"/A/AccessLayer.app/Contents/Library/Helpers/AccessLayer Helpers.app/Contents/MacOS/helperhost", "/Users/u"},
		{"/A/AccessLayer.app/Contents/Helpers/AccessLayer Helpers/Contents/MacOS/helperhost", "/Users/u"},
		{"/A/AccessLayer.app/Contents/Helpers/AccessLayer Helpers.app/Contents/Resources/helperhost", "/Users/u"},
		{"A/AccessLayer.app/" + helperExe, "/Users/u"},
		{"/A/AccessLayer.app/" + helperExe, "Users/u"},
		{"/A/AccessLayer.app/" + helperExe, ""},
		// The socket path would pass the 104-byte sun_path limit.
		{"/A/AccessLayer.app/" + helperExe, "/Users/" + strings.Repeat("u", 40)},
	} {
		if p, err := pathsFor(tc.exe, tc.home); err == nil {
			t.Errorf("pathsFor(%q, %q) = %+v, want an error", tc.exe, tc.home, p)
		}
	}
}

// Seatbelt matches the real path of a file, so a STATE parameter that runs
// through a symbolic link matches nothing and the service cannot write its
// folder. realDataFolder resolves every link on the way to the data folder:
// a linked home folder and a linked Application Support folder.
func TestRealDataFolderFollowsLinks(t *testing.T) {
	// A short root keeps the socket path under the sun_path limit.
	tmp, err := os.MkdirTemp("/tmp", "hh")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(tmp) })
	root, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatal(err)
	}
	realHome := filepath.Join(root, "Volumes", "Data", "u")
	if err := os.MkdirAll(realHome, 0o700); err != nil {
		t.Fatal(err)
	}
	linkedHome := filepath.Join(root, "Users", "u")
	if err := os.MkdirAll(filepath.Dir(linkedHome), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realHome, linkedHome); err != nil {
		t.Fatal(err)
	}
	p, err := pathsFor("/A/AccessLayer.app/"+helperExe, linkedHome)
	if err != nil {
		t.Fatal(err)
	}
	got, err := realDataFolder(p.Data)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(realHome, "Library", "Application Support", "AccessLayer Helpers"); got != want {
		t.Fatalf("data folder %q, want %q", got, want)
	}
	if st, err := os.Lstat(got); err != nil || !st.IsDir() || st.Mode().Perm() != 0o700 {
		t.Fatalf("data folder: %v, %v; want an owner-only folder", st, err)
	}
	if !strings.HasPrefix(p.Socket, linkedHome+"/") {
		t.Fatalf("socket %q no longer under the home folder the app sees", p.Socket)
	}

	// Application Support itself linked elsewhere.
	elsewhere := filepath.Join(root, "Elsewhere", "Support")
	if err := os.MkdirAll(elsewhere, 0o700); err != nil {
		t.Fatal(err)
	}
	home2 := filepath.Join(root, "u2")
	if err := os.MkdirAll(filepath.Join(home2, "Library"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(home2, "Library", "Application Support")); err != nil {
		t.Fatal(err)
	}
	got, err = realDataFolder(filepath.Join(home2, "Library", "Application Support", "AccessLayer Helpers"))
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(elsewhere, "AccessLayer Helpers"); got != want {
		t.Fatalf("data folder %q, want %q", got, want)
	}
}
