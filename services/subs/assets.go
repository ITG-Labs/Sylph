package subs

import (
	"embed"
	"net/http"
)

//go:embed assets/inter-cyrillic.woff2 assets/inter-latin.woff2
var fontFiles embed.FS

func (s *Server) handleAsset(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	switch name {
	case "inter-cyrillic.woff2", "inter-latin.woff2":
	default:
		http.NotFound(w, r)
		return
	}
	data, err := fontFiles.ReadFile("assets/" + name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "font/woff2")
	h.Set("Cache-Control", "public, max-age=31536000, immutable")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}
