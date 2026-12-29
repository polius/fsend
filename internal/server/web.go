package server

import (
	"embed"
	"io/fs"
	"net/http"
	"strings"
)

// The browser page, ES-module wrapper, and (when built) fsend.wasm +
// wasm_exec.js live here. Build the generated files with
// scripts/build-web.sh before building the server binary.
//
//go:embed web
var webFiles embed.FS

func browserHandler() http.Handler {
	sub, err := fs.Sub(webFiles, "web")
	if err != nil {
		panic(err)
	}
	files := http.StripPrefix("/browser/", http.FileServerFS(sub))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/fsend.wasm"):
			w.Header().Set("Content-Type", "application/wasm")
			w.Header().Set("Cache-Control", "no-store")
		case strings.HasSuffix(r.URL.Path, "/fsend.js"):
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
		case strings.HasSuffix(r.URL.Path, "/index.html") || strings.HasSuffix(r.URL.Path, "/"):
			w.Header().Set("Cache-Control", "no-store")
		}
		files.ServeHTTP(w, r)
	})
}
