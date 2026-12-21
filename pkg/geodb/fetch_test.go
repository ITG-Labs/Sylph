package geodb

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func localDownloader(s *httptest.Server) Downloader {
	return Downloader{Client: s.Client(), AllowHost: func(h string) bool { return h == "127.0.0.1" }}
}

func TestFetchGeo(t *testing.T) {
	site := entry("EXAMPLE", domain("example.org"))
	ip := entry("RU", cidr([]byte{5, 0, 0, 0}, 8))
	sum := fmt.Sprintf("%x", sha256.Sum256(site))
	for _, tc := range []struct {
		name, kind string
		body       []byte
		checksum   string
		want       string
	}{
		{"valid", "domain", site, strings.ToUpper(sum) + "  site.dat\n", ""},
		{"IP as site", "domain", ip, "", "geosite"},
		{"site as IP", "ip", site, "", "geoip"},
		{"empty file", "ip", nil, "", "geoip"},
		{"empty category", "domain", append(site, entry("EMPTY")...), "", "geosite"},
		{"empty code", "domain", entry("", domain("ok")), "", "geosite"},
		{"lowercase", "ip", entry("ru", cidr(make([]byte, 4), 8)), "", "geoip"},
		{"mixed case", "domain", entry("Google", domain("ok")), "", "geosite"},
		{"long code", "domain", entry(strings.Repeat("X", 128), domain("ok")), "", "geosite"},
		{"overlong code tag", "domain", message(1, []byte{138, 0, 2, 'R', 'U'}, domain("ok")), "", "geosite"},
		{"overlong code length", "domain", message(1, []byte{10, 130, 0, 'R', 'U'}, domain("ok")), "", "geosite"},
		{"empty domain", "domain", entry("RU", domain("ok"), domain("")), "", "geosite"},
		{"invalid UTF8", "domain", entry("RU", domain("\xff")), "", "geosite"},
		{"bad type", "domain", entry("RU", message(2, number(1, 4), message(2, []byte("a")))), "", "geosite"},
		{"bad attribute", "domain", entry("RU", domain("ok", "")), "", "geosite"},
		{"truncated", "domain", site[:len(site)-1], "", "geosite"},
		{"broken nested field", "domain", entry("RU", message(2, []byte{18, 8, 1})), "", "geosite"},
		{"bad IP", "ip", entry("RU", cidr([]byte{1, 2, 3}, 24)), "", "geoip"},
		{"bad prefix", "ip", entry("RU", cidr(make([]byte, 4), 8), cidr(make([]byte, 4), 33)), "", "geoip"},
		{"bad IPv6 prefix", "ip", entry("RU", cidr(make([]byte, 16), 129)), "", "geoip"},
		{"mixed kinds", "ip", entry("RU", cidr(make([]byte, 4), 8), domain("bad")), "", "geoip"},
		{"oversize entry", "ip", []byte{10, 129, 128, 128, 50}, "", "too big"},
		{"oversize file", "domain", bytes.Repeat(site, 30), "", "too big"},
		{"bad checksum", "domain", site, "SECRET-invalid", "sha256"},
		{"oversize checksum", "domain", site, sum + strings.Repeat(" ", 4097-64), "too big"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.(http.Flusher).Flush()
				if r.URL.Path == "/sum" {
					_, _ = w.Write([]byte(tc.checksum))
					return
				}
				_, _ = w.Write(tc.body)
			}))
			defer s.Close()
			d := localDownloader(s)
			d.MaxBytes = 256
			dir := t.TempDir()
			var checksumURL string
			if tc.checksum != "" {
				checksumURL = s.URL + "/sum?key=SECRET"
			}
			got, err := d.fetch(t.Context(), dir, tc.kind, s.URL+"/SECRET", checksumURL)
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "SECRET") {
					t.Fatalf("want safe error containing %q, got %v", tc.want, err)
				}
				assertEmpty(t, dir)
				return
			}
			if err != nil || got.SHA256 != sum || got.Size != int64(len(site)) || got.Path != filepath.Join(dir, sum+".dat") || !got.Catalog.Has("example") {
				t.Fatalf("snapshot: %+v, %v", got, err)
			}
			if b, err := os.ReadFile(got.Path); err != nil || !bytes.Equal(b, site) {
				t.Fatalf("published bytes: %x, %v", b, err)
			}
		})
	}
}

func TestFetchGeoPublicHTTPS(t *testing.T) {
	for _, raw := range []string{"http://example.org", "https://SECRET@example.org", "https://localhost", "https://[::1]", "https://10.0.0.1", "https://example.org/%zz"} {
		if _, err := Fetch(t.Context(), t.TempDir(), "ip", raw+"?key=SECRET", ""); err == nil || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("unsafe URL: %v", err)
		}
	}
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/site" {
			_, _ = w.Write(entry("RU", domain("ok")))
			return
		}
		http.Redirect(w, r, "https://10.1.2.3/SECRET", http.StatusFound)
	}))
	defer s.Close()
	dir := t.TempDir()
	d := localDownloader(s)
	for _, tc := range []struct{ path, checksum, want string }{
		{"/redirect?token=SECRET", "", "internal host"},
		{"/site", "https://SECRET@example.org", "userinfo"},
		{"/site", s.URL + "/redirect?token=SECRET", "internal host"},
	} {
		_, err := d.fetch(t.Context(), dir, "domain", s.URL+tc.path, tc.checksum)
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("unsafe redirect or checksum URL: %v", err)
		}
		assertEmpty(t, dir)
	}
	d.Client = nil
	_, err := d.fetch(context.Background(), dir, "domain", s.URL+"/site?key=SECRET", "")
	if err == nil || !strings.Contains(err.Error(), "internal address") || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("unguarded socket or unsafe error: %v", err)
	}
}
