package geodb

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

func assertEmpty(t *testing.T, dir string) {
	t.Helper()
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatalf("partial files: %v, %v", files, err)
	}
}

func TestGeoFiles(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/sum" {
			cancel()
			return
		}
		_, _ = w.Write(entry("RU", domain("example.org")))
	}))
	defer s.Close()
	if _, err := localDownloader(s).fetch(ctx, dir, "domain", s.URL, s.URL+"/sum"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled download: %v", err)
	}
	assertEmpty(t, dir)
}
