//go:build darwin

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"testing"
)

// These tests run scripts/build-macos-app.sh against a build cache that the
// test makes, and expect the script to stop before it builds anything: the
// build must read each pinned archive only from the cache, check it, and keep
// every bundled program self-contained (docs/design/configuration.md, 11.1).

// lockFile returns the cache file name and SHA-256 of the lock row name.
func lockFile(t *testing.T, lock, name string) (file, sum string) {
	t.Helper()
	data, err := os.ReadFile(lock)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Split(line, "\t")
		if len(f) == 5 && f[0] == name {
			return path.Base(f[2]), f[3]
		}
	}
	t.Fatalf("no %s row in %s", name, lock)
	return "", ""
}

// runBuild runs the build script with cache and, when lock is not empty, that
// lock. It returns the standard error text and the exit error.
func runBuild(t *testing.T, cache, lock string) (string, error) {
	t.Helper()
	if lock == "" {
		lock = filepath.Join("helpers", "binaries.lock")
	}
	lock, err := filepath.Abs(lock)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/bash", filepath.Join("..", "..", "scripts", "build-macos-app.sh"))
	cmd.Env = append(os.Environ(),
		"AL_BUILD_CACHE="+cache,
		"AL_BINARIES_LOCK="+lock,
		"OUT_DIR="+t.TempDir(),
		"SKIP_FRONTEND=1",
		"GO_TAGS=smoke",
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err = cmd.Run()
	return stderr.String(), err
}

func expectBuildFails(t *testing.T, stderr string, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("build succeeded, want a failure with %q\nstderr:\n%s", want, stderr)
	}
	if !strings.Contains(stderr, want) {
		t.Fatalf("build failed without %q\nstderr:\n%s", want, stderr)
	}
}

func TestBuildRefusesMissingPinnedFile(t *testing.T) {
	stderr, err := runBuild(t, t.TempDir(), "")
	expectBuildFails(t, stderr, err, "missing: tor")
}

func TestBuildRefusesMismatchedPinnedFile(t *testing.T) {
	cache := t.TempDir()
	file, sum := lockFile(t, filepath.Join("helpers", "binaries.lock"), "tor")
	if err := os.MkdirAll(filepath.Join(cache, sum), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cache, sum, file), []byte("not the pinned archive\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stderr, err := runBuild(t, cache, "")
	expectBuildFails(t, stderr, err, "sha256 mismatch: tor")
}

func TestBuildRefusesLinkOrFolderAtPinnedPath(t *testing.T) {
	file, sum := lockFile(t, filepath.Join("helpers", "binaries.lock"), "tor")
	for _, kind := range []string{"symlink", "folder"} {
		t.Run(kind, func(t *testing.T) {
			cache := t.TempDir()
			dst := filepath.Join(cache, sum, file)
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				t.Fatal(err)
			}
			if kind == "symlink" {
				target := filepath.Join(t.TempDir(), "elsewhere")
				if err := os.WriteFile(target, []byte("x"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, dst); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Mkdir(dst, 0o755); err != nil {
				t.Fatal(err)
			}
			stderr, err := runBuild(t, cache, "")
			expectBuildFails(t, stderr, err, "not a regular file: tor")
		})
	}
}

// fixtureMachO compiles an empty program for macOS minos (11.0 when empty, as
// upstream builds) to dst. When dep is not empty, the program links dep in
// place of libSystem. The build only reads these files' load commands, and
// never runs them.
func fixtureMachO(t *testing.T, dst, dep, minos string) {
	t.Helper()
	if minos == "" {
		minos = "11.0"
	}
	cc := exec.Command("/usr/bin/cc", "-x", "c", "-", "-o", dst, "-mmacosx-version-min="+minos, "-Wl,-headerpad_max_install_names")
	cc.Stdin = strings.NewReader("int main(void) { return 0; }\n")
	if out, err := cc.CombinedOutput(); err != nil {
		t.Fatalf("cc: %v\n%s", err, out)
	}
	if dep == "" {
		return
	}
	if out, err := exec.Command("/usr/bin/install_name_tool", "-change", "/usr/lib/libSystem.B.dylib", dep, dst).CombinedOutput(); err != nil {
		t.Fatalf("install_name_tool: %v\n%s", err, out)
	}
}

// fixtureArchive packs the files under dir into a gzip tar in the cache under
// its SHA-256 and returns one lock row for it.
func fixtureArchive(t *testing.T, cache, name, dir string) string {
	t.Helper()
	tmp := filepath.Join(t.TempDir(), name+".tar.gz")
	if out, err := exec.Command("/usr/bin/tar", "-czf", tmp, "-C", dir, ".").CombinedOutput(); err != nil {
		t.Fatalf("tar: %v\n%s", err, out)
	}
	b, err := os.ReadFile(tmp)
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.Sum256(b)
	sum := hex.EncodeToString(h[:])
	if err := os.MkdirAll(filepath.Join(cache, sum), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cache, sum, name+".tar.gz"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	return name + "\t1.0\thttps://example.org/1.0/" + name + ".tar.gz\t" + sum + "\t-\n"
}

// fixtureCache builds tor, foundry and helios archives laid out as upstream
// ships them, with deps[file] as the one library that file links and
// minos[file] as its minimum macOS version.
func fixtureCache(t *testing.T, deps, minos map[string]string) (cache, lock string) {
	t.Helper()
	cache = t.TempDir()
	src := t.TempDir()
	for _, d := range []string{"tor/tor", "tor/data", "foundry", "helios"} {
		if err := os.MkdirAll(filepath.Join(src, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	fixtureMachO(t, filepath.Join(src, "tor", "tor", "tor"), deps["tor"], minos["tor"])
	fixtureMachO(t, filepath.Join(src, "tor", "tor", "libevent-2.1.7.dylib"), deps["libevent-2.1.7.dylib"], minos["libevent-2.1.7.dylib"])
	for _, g := range []string{"geoip", "geoip6"} {
		if err := os.WriteFile(filepath.Join(src, "tor", "data", g), []byte("# fixture\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	fixtureMachO(t, filepath.Join(src, "foundry", "anvil"), deps["anvil"], minos["anvil"])
	fixtureMachO(t, filepath.Join(src, "helios", "helios"), deps["helios"], minos["helios"])
	rows := fixtureArchive(t, cache, "tor", filepath.Join(src, "tor")) +
		fixtureArchive(t, cache, "foundry", filepath.Join(src, "foundry")) +
		fixtureArchive(t, cache, "helios", filepath.Join(src, "helios"))
	lock = filepath.Join(t.TempDir(), "binaries.lock")
	if err := os.WriteFile(lock, []byte(rows), 0o644); err != nil {
		t.Fatal(err)
	}
	return cache, lock
}

func TestBuildRefusesLibraryOutsideBundleAndSystem(t *testing.T) {
	for _, tc := range []struct {
		file, dep, want string
	}{
		{"tor", "/opt/homebrew/lib/libevent-2.1.7.dylib", "tor links /opt/homebrew/lib/libevent-2.1.7.dylib, which is outside the bundle and the system"},
		{"anvil", "/usr/local/lib/libfoo.dylib", "anvil links /usr/local/lib/libfoo.dylib, which is outside the bundle and the system"},
		{"helios", "@rpath/libfoo.dylib", "helios links @rpath/libfoo.dylib, which is outside the bundle and the system"},
		{"libevent-2.1.7.dylib", "/opt/homebrew/lib/libz.dylib", "libevent-2.1.7.dylib links /opt/homebrew/lib/libz.dylib, which is outside the bundle and the system"},
		{"tor", "@executable_path/libmissing.dylib", "tor links @executable_path/libmissing.dylib, which the bundle does not hold"},
		// /bin/ls exists, but outside the bundle.
		{"tor", "@loader_path/" + strings.Repeat("../", 40) + "bin/ls", "which the bundle does not hold"},
	} {
		t.Run(tc.file+" "+tc.dep, func(t *testing.T) {
			cache, lock := fixtureCache(t, map[string]string{tc.file: tc.dep}, nil)
			stderr, err := runBuild(t, cache, lock)
			expectBuildFails(t, stderr, err, tc.want)
		})
	}
}

// TestBuildRefusesProgramNewerThanFloor checks that no bundled program needs a
// macOS newer than LSMinimumSystemVersion, which would keep the app from
// starting on a Mac that the floor admits.
func TestBuildRefusesProgramNewerThanFloor(t *testing.T) {
	plist, err := readPlistTopDict("Info.plist")
	if err != nil {
		t.Fatal(err)
	}
	floor, _ := plist["LSMinimumSystemVersion"].(string)
	cache, lock := fixtureCache(t, nil, map[string]string{"helios": "26.0"})
	stderr, err := runBuild(t, cache, lock)
	expectBuildFails(t, stderr, err, "helios needs macOS 26.0, newer than the app's floor "+floor)
}
