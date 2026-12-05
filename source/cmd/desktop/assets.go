package main

import (
	"io/fs"
	"net/http"
	"path"
	"strings"
)

var allowedAssetMIMEs = map[string]string{
	".html":  "text/html; charset=utf-8",
	".js":    "text/javascript; charset=utf-8",
	".mjs":   "text/javascript; charset=utf-8",
	".css":   "text/css; charset=utf-8",
	".svg":   "image/svg+xml",
	".png":   "image/png",
	".ico":   "image/x-icon",
	".woff2": "font/woff2",
	".json":  "application/json; charset=utf-8",
}

// ServeAsset resolves a request path from the embedded bundle with strict traversal
// rejection and an explicit MIME allow-list.
func ServeAsset(assets fs.FS, rawPath string) (body []byte, mimeType string, status int) {
	if assets == nil {
		return nil, "text/plain; charset=utf-8", http.StatusNotFound
	}
	if strings.ContainsRune(rawPath, 0) || strings.ContainsRune(rawPath, '\\') {
		return nil, "text/plain; charset=utf-8", http.StatusBadRequest
	}
	if strings.Contains(rawPath, "..") {
		return nil, "text/plain; charset=utf-8", http.StatusBadRequest
	}
	if rawPath == "" || rawPath == "/" {
		rawPath = "/index.html"
	}
	if !strings.HasPrefix(rawPath, "/") {
		return nil, "text/plain; charset=utf-8", http.StatusBadRequest
	}

	cleaned := path.Clean(rawPath)
	if cleaned == "/" {
		cleaned = "/index.html"
	}
	rel := strings.TrimPrefix(cleaned, "/")
	if !fs.ValidPath(rel) {
		return nil, "text/plain; charset=utf-8", http.StatusBadRequest
	}

	ext := strings.ToLower(path.Ext(rel))
	mime, ok := allowedAssetMIMEs[ext]
	if !ok {
		return nil, "text/plain; charset=utf-8", http.StatusNotFound
	}

	data, err := fs.ReadFile(assets, rel)
	if err != nil {
		return nil, "text/plain; charset=utf-8", http.StatusNotFound
	}
	return data, mime, http.StatusOK
}
