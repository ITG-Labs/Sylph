package telemetry

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

const clientHost = "01234567-1234-4567-89ab-000000000001"

func testSecret(b byte) string {
	return base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{b}, 32))
}

func testCA(t *testing.T, name string) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	ca := &x509.Certificate{
		Subject: pkix.Name{CommonName: name}, SerialNumber: big.NewInt(1),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
		NotBefore: time.Now().Add(-240 * time.Hour), NotAfter: time.Now().Add(240 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, ca, ca, k.Public(), k)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert, k
}

func certBlock(der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

type enrollmentFixture struct {
	claims, polls, renewals, uploads atomic.Int32
	mode                             atomic.Value
	monitorTime                      atomic.Int64
	firstExpiry                      time.Time
}

func enrollServer(t *testing.T) (Enrollment, *enrollmentFixture) {
	t.Helper()
	root, signer := testCA(t, "server")
	issuer, issuerKey := testCA(t, "collector")
	f := &enrollmentFixture{firstExpiry: time.Now().UTC().Truncate(time.Second).Add(48 * time.Hour)}
	f.mode.Store("")
	serverKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	leaf, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(2), DNSNames: []string{"monitor.sylph.internal"},
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, NotBefore: root.NotBefore, NotAfter: root.NotAfter,
	}, root, serverKey.Public(), signer)
	if err != nil {
		t.Fatal(err)
	}
	var clientKey atomic.Value
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mode := f.mode.Load().(string)
		switch r.URL.Path {
		case "/v1/enroll/claim":
			f.claims.Add(1)
			if mode == "redirect" {
				http.Redirect(w, r, "/leak", http.StatusTemporaryRedirect)
				return
			}
			var body struct {
				Token string
				CSR   []byte
			}
			if json.NewDecoder(r.Body).Decode(&body) != nil || body.Token != testSecret(1) {
				t.Error("bad claim")
				return
			}
			csr, err := x509.ParseCertificateRequest(body.CSR)
			if err != nil || csr.CheckSignature() != nil {
				t.Error("bad CSR")
				return
			}
			clientKey.Store(csr.PublicKey)
			fp, _ := Fingerprint(csr.PublicKey)
			end := time.Now().UTC().Add(time.Minute)
			if mode == "expired" {
				end = time.Now().Add(-time.Second)
			}
			if mode == "waiting" {
				end = time.Now().Add(300 * time.Millisecond)
			}
			_ = json.NewEncoder(w).Encode(Pending{ID: clientHost, Secret: testSecret(2), Fingerprint: fp, ExpiresAt: end})
			return
		case "/v1/enroll/poll":
			f.polls.Add(1)
			var poll struct{ ID, Secret string }
			if json.NewDecoder(r.Body).Decode(&poll) != nil || poll.ID != clientHost || poll.Secret != testSecret(2) {
				t.Error("bad poll")
				return
			}
			if mode == "waiting" {
				w.WriteHeader(http.StatusAccepted)
				return
			}
		case "/v1/collector/renew", "/v1/collector/metrics":
			if len(r.TLS.PeerCertificates) != 1 || r.TLS.PeerCertificates[0].CheckSignatureFrom(issuer) != nil {
				t.Error("missing mTLS")
				return
			}
			if r.URL.Path == "/v1/collector/metrics" {
				f.uploads.Add(1)
				if r.TLS.PeerCertificates[0].SerialNumber.Int64() != 4 || r.Header.Get("Content-Encoding") != "gzip" || r.Header.Get("Content-Type") != "application/json" {
					t.Error("wrong credential or encoding")
				}
				if mode == "accepted" {
					_ = json.NewEncoder(w).Encode(Ack{ID: "first", LogsAllowed: true, PolicyUntil: time.Now().UTC().Add(24 * time.Hour)})
				} else {
					w.WriteHeader(http.StatusForbidden)
				}
				return
			}
			f.renewals.Add(1)
			if mode == "revoked" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			if sec := f.monitorTime.Load(); sec != 0 && time.Unix(sec, 0).Before(r.TLS.PeerCertificates[0].NotAfter.Add(-48*time.Hour)) {
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(map[string]string{"code": "renewal_too_early"})
				return
			}
			if mode == "down" {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			return
		}
		expiry, serial := f.firstExpiry, int64(3)
		if r.URL.Path == "/v1/collector/renew" {
			expiry = time.Now().UTC().Truncate(time.Second).Add(7 * 24 * time.Hour)
			serial = 4
		}
		cert := &x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: clientHost, OrganizationalUnit: []string{"collector"}, SerialNumber: "5"},
			KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, NotBefore: expiry.Add(-7 * 24 * time.Hour), NotAfter: expiry}
		pub := clientKey.Load()
		switch mode {
		case "key":
			pub = serverKey.Public()
		case "role":
			cert.Subject.OrganizationalUnit = []string{"panel"}
		case "usage":
			cert.ExtKeyUsage = append(cert.ExtKeyUsage, x509.ExtKeyUsageServerAuth)
		case "generation":
			cert.Subject.SerialNumber = "4"
		case "host":
			cert.Subject.CommonName = "other"
		}
		der, err := x509.CreateCertificate(rand.Reader, cert, issuer, pub, issuerKey)
		if err != nil {
			t.Error(err)
			return
		}
		c := Credential{HostID: clientHost, Generation: 5, CertPEM: certBlock(der), IssuerPEM: certBlock(issuer.Raw), ExpiresAt: expiry}
		if mode == "issuer" {
			c.IssuerPEM = certBlock(root.Raw)
		}
		_ = json.NewEncoder(w).Encode(c)
	}))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{leaf, root.Raw}, PrivateKey: serverKey}}, ClientAuth: tls.RequestClientCert}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	pin, _ := Fingerprint(root.PublicKey)
	return Enrollment{URL: srv.URL, ServerName: "monitor.sylph.internal", RootFingerprint: pin, KeyDir: filepath.Join(t.TempDir(), "keys")}, f
}

func TestPinnedEnrollmentRejectsUntrustedServer(t *testing.T) {
	root, signer := testCA(t, "server")
	other, otherSigner := testCA(t, "other")
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	const name = "monitor.sylph.internal"
	for _, mode := range []string{"wrong pin", "wrong name", "untrusted issuer", "missing issuer", "invalid CA signature", "expired leaf", "client only"} {
		t.Run(mode, func(t *testing.T) {
			issuer, signingKey := root, signer
			pinned, serverName := root, name
			chain := [][]byte{nil, bytes.Clone(root.Raw)}
			leaf := &x509.Certificate{
				SerialNumber: big.NewInt(2), DNSNames: []string{name},
				ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, NotBefore: root.NotBefore, NotAfter: root.NotAfter,
			}
			switch mode {
			case "wrong pin":
				pinned = other
			case "wrong name":
				serverName = "other.invalid"
			case "untrusted issuer":
				issuer, signingKey = other, otherSigner
			case "missing issuer":
				chain = chain[:1]
			case "invalid CA signature":
				chain[1][len(chain[1])-1] ^= 1
			case "expired leaf":
				leaf.NotAfter = time.Now().Add(-time.Hour)
			case "client only":
				leaf.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
			}
			der, err := x509.CreateCertificate(rand.Reader, leaf, issuer, key.Public(), signingKey)
			if err != nil {
				t.Fatal(err)
			}
			chain[0] = der
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				t.Errorf("untrusted server received %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusForbidden)
			}))
			srv.Config.ErrorLog = log.New(io.Discard, "", 0)
			srv.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: chain, PrivateKey: key}}}
			srv.StartTLS()
			defer srv.Close()
			pin, err := Fingerprint(pinned.PublicKey)
			if err != nil {
				t.Fatal(err)
			}
			cfg := Enrollment{URL: srv.URL, ServerName: serverName, RootFingerprint: pin, KeyDir: filepath.Join(t.TempDir(), "keys")}
			if _, err := Enroll(t.Context(), cfg, testSecret(1), func(string) {}); err == nil {
				t.Fatal("untrusted server accepted")
			}
		})
	}
}

func TestPinnedEnrollment(t *testing.T) {
	cfg, f := enrollServer(t)
	var shown string
	enroll := func() error {
		_, err := Enroll(t.Context(), cfg, testSecret(1), func(fp string) { shown = fp })
		return err
	}
	for _, mode := range []string{"redirect", "expired", "waiting", "key", "issuer", "role", "usage", "generation", "host"} {
		f.mode.Store(mode)
		if enroll() == nil {
			t.Fatalf("%s accepted", mode)
		}
		if mode == "redirect" && f.claims.Load() != 1 {
			t.Error("expected one claim before redirect rejection")
		}
		if mode == "expired" && f.polls.Load() != 0 {
			t.Error("polled beyond original deadline")
		}
		if mode == "waiting" && f.polls.Load() != 1 {
			t.Fatal("poll deadline ignored")
		}
		if _, err := LoadClient(cfg.KeyDir); err == nil {
			t.Fatal("published rejected bundle")
		}
	}
	f.mode.Store("")
	if err := enroll(); err != nil {
		t.Fatal(err)
	}
	client, err := LoadClient(cfg.KeyDir)
	if err != nil {
		t.Fatal(err)
	}
	c := client.Credential()
	block, _ := pem.Decode(c.CertPEM)
	leaf, _ := x509.ParseCertificate(block.Bytes)
	fp, _ := Fingerprint(leaf.PublicKey)
	if shown != fp || c.HostID != clientHost || c.Generation != 5 {
		t.Fatal("identity mismatch")
	}
	if err := filepath.Walk(cfg.KeyDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.Mode().Perm()&0077 != 0 {
			t.Error("public credentials")
		}
		if !info.IsDir() {
			data, _ := os.ReadFile(path)
			if bytes.Contains(data, []byte(testSecret(1))) || bytes.Contains(data, []byte(testSecret(2))) {
				t.Error("secret persisted")
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestSavedCollectorIdentity(t *testing.T) {
	cfg, _ := enrollServer(t)
	if _, err := Enroll(t.Context(), cfg, testSecret(1), func(string) {}); err != nil {
		t.Fatal(err)
	}
	c, err := LoadClient(cfg.KeyDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.KeyDir = "/mounted/keys"
	if err := c.CheckBinding(cfg, clientHost); err != nil {
		t.Fatal(err)
	}
	withSlash := cfg
	withSlash.URL += "/"
	if err := c.CheckBinding(withSlash, clientHost); err != nil {
		t.Error("enrollment strips a trailing slash", err)
	}
	for _, name := range []string{"url", "server", "pin", "host", "missing", "stale"} {
		t.Run(name, func(t *testing.T) {
			bad, host := cfg, clientHost
			switch name {
			case "url":
				bad.URL = "https://other.invalid:9443"
			case "server":
				bad.ServerName = "other.invalid"
			case "pin":
				bad.RootFingerprint = "other"
			case "host":
				host = "01234567-1234-4567-89ab-000000000002"
			case "missing":
				host = ""
			case "stale":
				c.revoked.Store(true)
			}
			if err := c.CheckBinding(bad, host); err != ErrReenroll {
				t.Fatalf("binding accepted or disclosed: %v", err)
			}
		})
	}
}

func TestRenewWindowClockSkew(t *testing.T) {
	cfg, f := enrollServer(t)
	initial, err := Enroll(t.Context(), cfg, testSecret(1), func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	client, err := LoadClient(cfg.KeyDir)
	if err != nil {
		t.Fatal(err)
	}
	f.monitorTime.Store(initial.ExpiresAt.Add(-48*time.Hour - time.Second).Unix())
	if err := client.Renew(t.Context()); !errors.Is(err, ErrRenewTooEarly) {
		t.Fatalf("expected a retryable early renewal, got %v", err)
	}
	reopened, err := LoadClient(cfg.KeyDir)
	if err != nil || client.Check() != nil || !bytes.Equal(reopened.Credential().CertPEM, initial.CertPEM) {
		t.Fatal("valid bundle lost", err)
	}
	f.monitorTime.Add(1)
	if err := reopened.Renew(t.Context()); err != nil || !reopened.Credential().ExpiresAt.After(initial.ExpiresAt) || f.renewals.Load() != 2 {
		t.Fatal("retry at boundary", err)
	}
}

func TestRenewWindowRevoked(t *testing.T) {
	cfg, f := enrollServer(t)
	if _, err := Enroll(t.Context(), cfg, testSecret(1), func(string) {}); err != nil {
		t.Fatal(err)
	}
	client, err := LoadClient(cfg.KeyDir)
	if err != nil {
		t.Fatal(err)
	}
	f.mode.Store("revoked")
	if err := client.Renew(t.Context()); !errors.Is(err, ErrReenroll) {
		t.Fatal("revocation not terminal", err)
	}
	if _, err := LoadClient(cfg.KeyDir); !errors.Is(err, ErrReenroll) {
		t.Fatal("revoked bundle reloaded", err)
	}
}

func TestRenewWindow(t *testing.T) {
	cfg, f := enrollServer(t)
	initial, err := Enroll(t.Context(), cfg, testSecret(1), func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	if !initial.RenewAt().Equal(f.firstExpiry.Add(-48 * time.Hour)) {
		t.Fatal(initial.RenewAt())
	}
	client, err := LoadClient(cfg.KeyDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"down", "key"} {
		f.mode.Store(mode)
		if client.Renew(t.Context()) == nil {
			t.Fatal("bad renewal accepted")
		}
		reopened, err := LoadClient(cfg.KeyDir)
		if err != nil || !reopened.Credential().ExpiresAt.Equal(f.firstExpiry) {
			t.Fatal("lost original", err)
		}
	}
	f.mode.Store("")
	if err := client.Renew(t.Context()); err != nil {
		t.Fatal(err)
	}
	next, err := LoadClient(cfg.KeyDir)
	if err != nil || !next.Credential().ExpiresAt.After(f.firstExpiry) {
		t.Fatal("no durable replacement", err)
	}
	if next.Renew(t.Context()) == nil || f.renewals.Load() != 3 {
		t.Error("renewed outside window")
	}
	f.mode.Store("accepted")
	if ack, status, err := client.Upload(t.Context(), "metrics", []byte("body")); err != nil || status != http.StatusOK || ack.ID != "first" || !ack.LogsAllowed {
		t.Fatal(ack, status, err)
	}
	f.mode.Store("")
	for _, c := range []*Client{client, next} {
		if _, _, err := c.Upload(t.Context(), "metrics", []byte("body")); !errors.Is(err, ErrReenroll) {
			t.Fatal(err)
		}
	}
	if _, err := LoadClient(cfg.KeyDir); !errors.Is(err, ErrReenroll) || f.uploads.Load() != 2 {
		t.Fatal("fallback after revocation", err)
	}
}
