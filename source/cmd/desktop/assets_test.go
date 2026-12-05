package main

import (
	"io/fs"
	"net/http"
	"path"
	"strings"
	"testing"
	"testing/fstest"
)

func TestServeAssetValidationAndBundle(t *testing.T) {
	synthetic := fstest.MapFS{
		"index.html":        {Data: []byte("<!doctype html><title>Access Layer</title><script type=\"module\" src=\"./assets/app.js\"></script>")},
		"assets/app.js":     {Data: []byte("console.log('ok');")},
		"assets/app.css":    {Data: []byte("body { margin: 0; }")},
		"assets/secret.txt": {Data: []byte("should not serve disallowed ext")},
	}

	for _, tc := range []struct {
		path     string
		wantCode int
		wantMIME string
		contains string
	}{
		{"/", http.StatusOK, "text/html; charset=utf-8", "Access Layer"},
		{"/index.html", http.StatusOK, "text/html; charset=utf-8", "assets/app.js"},
		{"/assets/app.js", http.StatusOK, "text/javascript; charset=utf-8", "console.log"},
		{"/assets/app.css", http.StatusOK, "text/css; charset=utf-8", "body"},
		{"/missing.js", http.StatusNotFound, "text/plain; charset=utf-8", ""},
		{"/assets/secret.txt", http.StatusNotFound, "text/plain; charset=utf-8", ""},
		{"/../entitlements.plist", http.StatusBadRequest, "text/plain; charset=utf-8", ""},
		{"/assets/../../go.mod", http.StatusBadRequest, "text/plain; charset=utf-8", ""},
		{"/assets/app.js\x00.html", http.StatusBadRequest, "text/plain; charset=utf-8", ""},
		{"/\\index.html", http.StatusBadRequest, "text/plain; charset=utf-8", ""},
		{"index.html", http.StatusBadRequest, "text/plain; charset=utf-8", ""},
	} {
		body, mime, status := ServeAsset(synthetic, tc.path)
		if status != tc.wantCode {
			t.Fatalf("ServeAsset(%q) status = %d, want %d", tc.path, status, tc.wantCode)
		}
		if mime != tc.wantMIME {
			t.Fatalf("ServeAsset(%q) mime = %q, want %q", tc.path, mime, tc.wantMIME)
		}
		if tc.contains != "" && !strings.Contains(string(body), tc.contains) {
			t.Fatalf("ServeAsset(%q) body missing %q", tc.path, tc.contains)
		}
	}

	// Verify active embedded assets FS serves /index.html and contains zero sourcemaps or dotfiles.
	active := loadAssetsFS()
	body, mime, status := ServeAsset(active, "/")
	if status != http.StatusOK || mime != "text/html; charset=utf-8" || !strings.Contains(string(body), "<title>Verity</title>") {
		t.Fatalf("loadAssetsFS() / failed: status=%d mime=%q", status, mime)
	}
	// The page runs no script: the shell injects /app.js into the isolated app world.
	if strings.Contains(strings.ToLower(string(body)), "<script") {
		t.Fatal("embedded index.html must not contain a <script> tag (CSP script-src 'none')")
	}
	if _, _, st := ServeAsset(active, "/app.js"); st != http.StatusOK {
		t.Fatalf("embedded bundle /app.js missing: status=%d", st)
	}
	if _, _, st := ServeAsset(active, "/app.css"); st != http.StatusOK {
		t.Fatalf("embedded bundle /app.css missing: status=%d", st)
	}
	if font, mime, st := ServeAsset(active, "/archivo-latin.woff2"); st != http.StatusOK || mime != "font/woff2" || len(font) == 0 {
		t.Fatalf("embedded font /archivo-latin.woff2: status=%d mime=%q size=%d", st, mime, len(font))
	}
	if err := fs.WalkDir(active, ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p == "." {
			return nil
		}
		base := path.Base(p)
		if strings.HasPrefix(base, ".") {
			t.Fatalf("unexpected dotfile in embedded bundle: %s", p)
		}
		if strings.HasSuffix(strings.ToLower(base), ".map") {
			t.Fatalf("unexpected sourcemap in embedded bundle: %s", p)
		}
		return nil
	}); err != nil {
		t.Fatalf("WalkDir(loadAssetsFS()): %v", err)
	}
}
