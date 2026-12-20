package subs

import (
	"embed"
	"net/http"
)

//go:embed assets/inter-cyrillic.woff2 assets/inter-latin.woff2 assets/Inter-LICENSE
var fontFiles embed.FS

func (s *Server) handleAsset(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	h := w.Header()
	switch name {
	case "inter-cyrillic.woff2", "inter-latin.woff2":
		h.Set("Content-Type", "font/woff2")
		h.Set("Link", `</assets/Inter-LICENSE>; rel="license"`)
	case "Inter-LICENSE":
		h.Set("Content-Type", "text/plain; charset=utf-8")
	default:
		http.NotFound(w, r)
		return
	}
	data, err := fontFiles.ReadFile("assets/" + name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	h.Set("Cache-Control", "public, max-age=31536000, immutable")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}
