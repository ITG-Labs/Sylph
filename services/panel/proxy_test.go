package panel

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGeoAdminAPI(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(operatorHeader) != "Ivan" {
			t.Error("missing operator")
		}
		w.WriteHeader(202)
		_, _ = w.Write([]byte(r.RequestURI))
	}))
	defer server.Close()
	p, err := NewCoreProxy(server.URL, server.Client(), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{"GET", "/v1/admin/geo-sources?scope=client", 202},
		{"GET", "/v1/admin/geo-sources/4", 202},
		{"GET", "/v1/admin/geo-sources/4/categories", 202},
		{"POST", "/v1/admin/geo-sources/4/refresh", 202},
		{"POST", "/v1/admin/client-routing/issues", 202},
		{"DELETE", "/v1/admin/geo-sources/4?revision=5", 202},
		{"POST", "/v1/admin/geo-sources/refresh", 404},
		{"POST", "/v1/maintenance/geo-tags", 404},
		{"GET", "/v1/admin/geo-sources/4/file", 404},
		{"POST", "/v1/admin/geo-sources/x/refresh", 404},
	} {
		w := httptest.NewRecorder()
		p.serve(w, httptest.NewRequest(tc.method, coreProxyPrefix+tc.path, nil), "Ivan")
		if w.Code != tc.status || tc.status == 202 && w.Body.String() != tc.path {
			t.Errorf("%s: %d %s", tc.path, w.Code, w.Body.String())
		}
	}
}
