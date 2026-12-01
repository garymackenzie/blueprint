// Package webui serves the hub's web UI (#27): the React app built from
// web/ by `make ui` into dist/ and embedded in the binary. Without a build,
// a short page says how to make one.
package webui

import (
	"embed"
	"io/fs"
	"net/http"
	"path"
	"strings"
)

//go:embed all:dist
var dist embed.FS

// csp allows only the hub's own scripts, styles, images and API: no inline
// scripts, no third-party hosts, no framing. Inline style attributes are
// allowed (React sets some); they can't run code.
const csp = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; " +
	"connect-src 'self'; font-src 'self'; object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"

const notBuilt = `<!doctype html><html lang="en"><head><meta charset="utf-8"><title>Blueprint</title>
<meta name="viewport" content="width=device-width,initial-scale=1"></head>
<body style="font-family:system-ui,sans-serif;background:#0b1020;color:#e5e7eb;display:grid;place-items:center;height:100vh;margin:0">
<main style="max-width:32rem;padding:2rem"><h1>Blueprint</h1>
<p>The web UI isn't built into this hub binary. Build it with <code>make ui</code> and rebuild the hub,
or use the container image, which includes it. The API (<code>/api/v1</code>) and the <code>bp</code> CLI work either way.</p></main></body></html>`

// Handler serves the UI: files from the build, and index.html for any other
// path (the app's own routes).
func Handler() http.Handler {
	sub, err := fs.Sub(dist, "dist")
	if err != nil { // can't happen: the embed pattern guarantees the directory
		return handler(dist) // no index.html at the root: the "not built" page
	}
	return handler(sub)
}

func handler(files fs.FS) http.Handler {
	index, err := fs.ReadFile(files, "index.html")
	built := err == nil
	fileServer := http.FileServerFS(files)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", csp)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		if !built {
			h.Set("Content-Type", "text/html; charset=utf-8")
			h.Set("Cache-Control", "no-store")
			_, _ = w.Write([]byte(notBuilt))
			return
		}
		p := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
		if p != "" && p != "index.html" {
			if fi, err := fs.Stat(files, p); err == nil && !fi.IsDir() {
				if strings.HasPrefix(p, "assets/") {
					h.Set("Cache-Control", "public, max-age=31536000, immutable") // content-hashed names
				} else {
					h.Set("Cache-Control", "no-cache")
				}
				fileServer.ServeHTTP(w, r)
				return
			}
			if path.Ext(p) != "" { // a missing file, not an app route
				http.NotFound(w, r)
				return
			}
		}
		h.Set("Content-Type", "text/html; charset=utf-8")
		h.Set("Cache-Control", "no-cache")
		_, _ = w.Write(index)
	})
}
