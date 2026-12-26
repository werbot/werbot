package httpserver

import (
	"bytes"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"time"
)

// SPA serves the built web UI from fsys. An existing file is served as is; any
// other GET/HEAD that accepts text/html gets index.html (503 when the UI is not
// built); the rest is 404. Every response carries the CSP and security headers.
// An optional csp.json ([]CSPExtra) in the root of fsys adds sources to the CSP
// of the listed path prefixes; SPA panics when that file is invalid.
func SPA(fsys fs.FS) http.Handler {
	index, indexErr := fs.ReadFile(fsys, "index.html")
	extras, err := readCSPExtras(fsys)
	if err != nil {
		panic("httpserver: invalid csp.json: " + err.Error())
	}
	policy := contentPolicy(index, extras)
	files := http.FileServerFS(fsys)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", policy(r.URL))
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")

		name := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
		if fi, err := fs.Stat(fsys, name); err == nil && !fi.IsDir() {
			files.ServeHTTP(w, r)
			return
		}
		if (r.Method == http.MethodGet || r.Method == http.MethodHead) && strings.Contains(r.Header.Get("Accept"), "text/html") {
			if indexErr != nil {
				http.Error(w, "web UI is not built: run make web", http.StatusServiceUnavailable)
				return
			}
			http.ServeContent(w, r, "index.html", time.Time{}, bytes.NewReader(index))
			return
		}
		http.NotFound(w, r)
	})
}
