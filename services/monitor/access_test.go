package monitor

import (
	"bytes"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ITG-Labs/sylph/pkg/mtls"
)

func testLeaf(t *testing.T, ca *mtls.CA, name, role, generation string, usage x509.ExtKeyUsage, now time.Time) *mtls.Leaf {
	t.Helper()
	leaf, err := ca.Issue(name, mtls.ClientUsage, mtls.RolePanel, now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := x509.Certificate{
		Subject:      pkix.Name{CommonName: name, OrganizationalUnit: []string{role}, SerialNumber: generation},
		SerialNumber: leaf.Cert.SerialNumber, NotBefore: leaf.Cert.NotBefore, NotAfter: leaf.Cert.NotAfter,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage},
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, ca.Cert, &leaf.Key.PublicKey, ca.Key)
	if err != nil {
		t.Fatal(err)
	}
	leaf.Cert, err = x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return leaf
}

func testBundle(t *testing.T, ca *mtls.CA, now time.Time) *Config {
	t.Helper()
	dir := t.TempDir()
	server, err := ca.Issue("monitor.sylph.internal", mtls.ServerUsage, "", now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	key, err := mtls.EncodeKeyPEM(server.Key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "server"), 0700); err != nil {
		t.Fatal(err)
	}
	for path, data := range map[string][]byte{
		"ca.pem": mtls.EncodeCertPEM(ca.Cert), "revoked.json": []byte(`{"serials":[]}`),
		"server/cert.pem": mtls.EncodeCertPEM(server.Cert), "server/key.pem": key,
	} {
		if err := os.WriteFile(filepath.Join(dir, path), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	return &Config{Extended: true, CACert: filepath.Join(dir, "ca.pem")}
}

func TestMonitorTrust(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	sylph, err := mtls.NewCA("Sylph", now)
	if err != nil {
		t.Fatal(err)
	}
	collectors, err := mtls.NewCA("Collector", now)
	if err != nil {
		t.Fatal(err)
	}
	cfg := testBundle(t, sylph, now)
	reg := testRegistry(t, t.TempDir())
	api, err := NewAPI(reg, cfg)
	if err != nil {
		t.Fatal(err)
	}
	api.collectorCA = collectors.Cert
	ok := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }
	for _, route := range []string{"GET /v1/admin/hosts", "GET /v1/watch/status", "POST /v1/enroll/claim", "POST /v1/enroll/poll", "POST /v1/admin/hosts/{id}/revoke"} {
		api.handlers[route] = ok
	}
	const client = x509.ExtKeyUsageClientAuth
	panel := testLeaf(t, sylph, "panel", "panel", "", client, now)
	watch := testLeaf(t, sylph, "core-watch", "core-watch", "", client, now)
	collector := testLeaf(t, collectors, testHostID, "collector", "3", client, now)
	serial := collector.Cert.SerialNumber.String()
	registryExec(t, reg, `INSERT INTO hosts(id,name,generation,status) VALUES (?, 'alpha',3,'active')`, testHostID)
	registryExec(t, reg, `INSERT INTO credentials(serial,host_id,generation,cert_der,expires_at) VALUES (?,?,3,?,?)`,
		serial, testHostID, collector.Cert.Raw, collector.Cert.NotAfter.Unix())
	api.handlers["POST /v1/collector/metrics"] = func(w http.ResponseWriter, r *http.Request) {
		if got, _ := r.Context().Value(identityKey{}).(Identity); got != (Identity{testHostID, 3, serial}) {
			t.Errorf("collector identity = %+v", got)
		}
		w.WriteHeader(http.StatusNoContent)
	}
	server := httptest.NewUnstartedServer(api.Handler())
	server.TLS = api.TLSConfig()
	server.StartTLS()
	defer server.Close()
	roots := x509.NewCertPool()
	roots.AddCert(sylph.Cert)
	clients := make(map[*mtls.Leaf]*http.Client)
	check := func(name string, leaf *mtls.Leaf, method, path string, want int, reuse bool) {
		t.Helper()
		c := clients[leaf]
		if c == nil {
			tc := &tls.Config{RootCAs: roots, ServerName: "monitor.sylph.internal", Time: func() time.Time { return now }}
			if leaf != nil {
				tc.Certificates = []tls.Certificate{{Certificate: [][]byte{leaf.Cert.Raw}, PrivateKey: leaf.Key}}
			}
			c = &http.Client{Transport: &http.Transport{TLSClientConfig: tc}, Timeout: 3 * time.Second}
			t.Cleanup(c.CloseIdleConnections)
			clients[leaf] = c
		}
		var reused bool
		trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused }}
		req, err := http.NewRequestWithContext(httptrace.WithClientTrace(t.Context(), trace), method, server.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != want || (reuse && !reused) {
			t.Errorf("%s: got %d, want %d, reused=%v, err=%v", name, resp.StatusCode, want, reused, err)
		}
		if path == "/v1/ca" && want == http.StatusOK {
			if !bytes.Equal(body, mtls.EncodeCertPEM(sylph.Cert)) {
				t.Error("GET /v1/ca did not return only Sylph CA")
			}
			chain := resp.TLS.PeerCertificates
			if len(chain) != 2 || !chain[1].Equal(sylph.Cert) || chain[0].CheckSignatureFrom(chain[1]) != nil {
				t.Errorf("expected Monitor leaf and Sylph CA on the wire, chain length = %d", len(chain))
			}
		}
	}
	const admin, status, metrics = "/v1/admin/hosts", "/v1/watch/status", "/v1/collector/metrics"
	check("ca", nil, "GET", "/v1/ca", 200, false)
	check("claim", nil, "POST", "/v1/enroll/claim", 204, false)
	check("poll", nil, "POST", "/v1/enroll/poll", 204, false)
	check("unknown", nil, "GET", "/v1/enroll/other", 404, false)
	check("wrong method", nil, "HEAD", "/v1/ca", 405, false)
	check("escaped path", nil, "GET", "/v1/%63a", 404, false)
	check("anonymousAdmin", nil, "GET", admin, 401, false)
	check("anonymous overview", nil, "GET", "/v1/admin/overview", 401, false)
	check("anonymous watch", nil, "GET", status, 401, false)
	check("anonymous renew", nil, "POST", "/v1/collector/renew", 401, false)
	check("watchAdmin", watch, "GET", admin, 403, false)
	check("collectorAsPanel", collector, "GET", admin, 403, false)
	check("forged panel", testLeaf(t, collectors, "panel", "panel", "", client, now), "GET", admin, 403, false)
	check("wrong name", testLeaf(t, sylph, "bot", "panel", "", client, now), "GET", admin, 403, false)
	check("wrong role", testLeaf(t, sylph, "panel", "bot", "", client, now), "GET", admin, 403, false)
	check("wrong usage", testLeaf(t, sylph, "panel", "panel", "", x509.ExtKeyUsageServerAuth, now), "GET", admin, 403, false)
	check("expired", testLeaf(t, sylph, "panel", "panel", "", client, now.Add(-2*time.Hour)), "GET", admin, 403, false)
	check("wrong watch name", testLeaf(t, sylph, "core", "core-watch", "", client, now), "GET", status, 403, false)
	check("watch", watch, "GET", status, 204, false)
	check("panel watch", panel, "GET", status, 403, false)
	check("panel", panel, "GET", admin, 204, false)
	check("unimplemented", panel, "GET", "/v1/admin/overview", 404, false)
	check("panel collector", panel, "POST", metrics, 403, false)
	check("unknown serial", testLeaf(t, collectors, testHostID, "collector", "3", client, now), "POST", metrics, 403, false)
	check("active", collector, "POST", metrics, 204, false)
	registryExec(t, reg, "UPDATE hosts SET generation=4")
	check("old generation", collector, "POST", metrics, 403, true)
	registryExec(t, reg, "UPDATE hosts SET generation=3; UPDATE credentials SET revoked_at=1")
	check("revoked collector", collector, "POST", metrics, 403, true)
	registryExec(t, reg, "UPDATE credentials SET revoked_at=NULL")
	check("active before outage", collector, "POST", metrics, 204, true)
	dbPath := filepath.Join(reg.dir, "registry.db")
	if err := os.Rename(dbPath, dbPath+".offline"); err != nil {
		t.Fatal(err)
	}
	check("missing database", collector, "POST", metrics, 503, true)
	if err := os.Rename(dbPath+".offline", dbPath); err != nil {
		t.Fatal(err)
	}
	check("same database", collector, "POST", metrics, 204, true)
	revoked := filepath.Join(filepath.Dir(cfg.CACert), "revoked.json")
	if err := os.WriteFile(revoked, fmt.Appendf(nil, `{"serials":["%s"]}`, panel.Cert.SerialNumber), 0600); err != nil {
		t.Fatal(err)
	}
	check("revokedPanel", panel, "GET", admin, 403, true)
	if err := os.WriteFile(revoked, []byte(`{"serials":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	registryExec(t, reg, `INSERT INTO audit(at,actor,action,target,outcome)
		VALUES(1,'admin','test',hex(zeroblob(8192)),'ok')`)
	var pageSize, pages int64
	if err := reg.db.QueryRow("PRAGMA page_size").Scan(&pageSize); err != nil {
		t.Fatal(err)
	}
	if err := reg.db.QueryRow("PRAGMA page_count").Scan(&pages); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(dbPath); err != nil || info.Size() >= pages*pageSize {
		t.Fatalf("expected uncheckpointed pages: %v, %v", info, err)
	}
	check("WAL growth", collector, "POST", metrics, 204, true)
	if _, err := reg.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(dbPath); err != nil || info.Size() != pages*pageSize || pages < 2 {
		t.Fatalf("expected checkpointed registry: %v, %v", info, err)
	}
	check("after checkpoint", collector, "POST", metrics, 204, true)
	if err := os.Truncate(dbPath, (pages-1)*pageSize); err != nil {
		t.Fatal(err)
	}
	check("missing whole page", collector, "POST", metrics, 503, true)
	if err := os.Truncate(dbPath, 100); err != nil {
		t.Fatal(err)
	}
	check("header only", collector, "POST", metrics, 503, true)
	if err := os.Truncate(dbPath, 0); err != nil {
		t.Fatal(err)
	}
	check("truncated database", collector, "POST", metrics, 503, true)
	if err := reg.Close(); err != nil {
		t.Fatal(err)
	}
	check("registry offline", collector, "POST", metrics, 503, true)
	check("renew offline", collector, "POST", "/v1/collector/renew", 503, true)
	check("claim offline", nil, "POST", "/v1/enroll/claim", 503, false)
	check("admin offline", panel, "POST", admin+"/"+testHostID+"/revoke", 503, false)
	check("watch offline", watch, "GET", status, 204, false)
	if err := os.WriteFile(revoked, []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	check("invalid revocations", watch, "GET", status, 503, true)
	if _, err := NewAPI(reg, cfg); err == nil {
		t.Fatal("invalid revocations accepted at startup")
	}
}
