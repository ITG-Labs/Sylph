package monitor

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ITG-Labs/sylph/pkg/mtls"
	"github.com/ITG-Labs/sylph/pkg/telemetry"
	"github.com/google/uuid"
)

type enrollmentFixture struct {
	api   *API
	cfg   *Config
	panel *x509.Certificate
	now   time.Time
}

func setupEnrollment(t *testing.T) *enrollmentFixture {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	ca, err := mtls.NewCA("Sylph", now)
	if err != nil {
		t.Fatal(err)
	}
	cfg := testBundle(t, ca, now)
	reg := testRegistry(t, t.TempDir())
	api, err := NewAPI(reg, cfg)
	if err != nil {
		t.Fatal(err)
	}
	f := &enrollmentFixture{api, cfg, testLeaf(t, ca, "panel", "panel", "", x509.ExtKeyUsageClientAuth, now).Cert, now}
	reg.now = func() time.Time { return f.now }
	return f
}

type invitation struct {
	HostID          string    `json:"host_id"`
	ID              string    `json:"id"`
	Token           string    `json:"token"`
	ExpiresAt       time.Time `json:"expires_at"`
	ServerName      string    `json:"server_name"`
	RootFingerprint string    `json:"root_fingerprint"`
}

func (f *enrollmentFixture) call(t *testing.T, path string, body any, cert *x509.Certificate, want int, out any) string {
	t.Helper()
	var data []byte
	if body != nil {
		var err error
		data, err = json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
	}
	method := "POST"
	if strings.HasPrefix(path, "/admin/requests/") && strings.Count(path, "/") == 3 {
		method = "GET"
	}
	req := httptest.NewRequest(method, "https://example.invalid/v1"+path, bytes.NewReader(data))
	if strings.HasPrefix(path, "/admin/") {
		cert = f.panel
		req.Header.Set("X-Sylph-Actor", "Иван 👋")
	}
	if cert != nil {
		req.TLS.PeerCertificates = []*x509.Certificate{cert}
	}
	rec := httptest.NewRecorder()
	f.api.Handler().ServeHTTP(rec, req)
	if rec.Code != want || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("%s: status=%d, want %d, cache=%q", path, rec.Code, want, rec.Header().Get("Cache-Control"))
	}
	if out != nil {
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			t.Fatal(err)
		}
	}
	return rec.Body.String()
}

func (f *enrollmentFixture) invite(t *testing.T, host string) invitation {
	t.Helper()
	var inv invitation
	if host == "" {
		f.call(t, "/admin/hosts", map[string]any{"name": "alpha", "location": "Москва", "logs_allowed": true}, nil, 201, &inv)
	} else {
		f.call(t, "/admin/hosts/"+host+"/enroll", nil, nil, 201, &inv)
	}
	token, err := base64.RawURLEncoding.DecodeString(inv.Token)
	root, _ := telemetry.Fingerprint(f.api.sylphCA.PublicKey)
	if err != nil || len(token) != 32 || uuid.Validate(inv.ID) != nil || uuid.Validate(inv.HostID) != nil ||
		host != "" && inv.HostID != host || inv.RootFingerprint != root || inv.ServerName != "monitor.sylph.internal" ||
		!inv.ExpiresAt.Equal(f.now.Add(10*time.Minute)) {
		t.Fatal("invalid invitation or trust parameters")
	}
	s := f.call(t, "/admin/requests/"+inv.ID, nil, nil, 200, nil)
	if strings.Contains(s, inv.Token) || !strings.Contains(s, inv.HostID) {
		t.Fatal("request unavailable before claim or token disclosed twice")
	}
	return inv
}

func collectorCSR(t *testing.T) (*ecdsa.PrivateKey, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: "panel", OrganizationalUnit: []string{"panel"}}, DNSNames: []string{"other.host"},
	}, key)
	if err != nil {
		t.Fatal(err)
	}
	return key, csr
}

func (f *enrollmentFixture) claim(t *testing.T, inv invitation, csr []byte) telemetry.Pending {
	t.Helper()
	var pending telemetry.Pending
	f.call(t, "/enroll/claim", map[string]any{"token": inv.Token, "csr": csr}, nil, 200, &pending)
	if pending.ID != inv.ID || pending.Secret == "" || pending.Fingerprint == "" || !pending.ExpiresAt.Equal(inv.ExpiresAt) {
		t.Fatal("unstable request or missing claim fields")
	}
	s := f.call(t, "/admin/requests/"+inv.ID, nil, nil, 200, nil)
	if strings.Contains(s, pending.Secret) || strings.Contains(s, inv.Token) || !strings.Contains(s, pending.Fingerprint) {
		t.Fatal("wrong public request fields")
	}
	return pending
}

func (f *enrollmentFixture) poll(t *testing.T, p telemetry.Pending, want int) telemetry.Credential {
	t.Helper()
	var c telemetry.Credential
	f.call(t, "/enroll/poll", map[string]string{"id": p.ID, "secret": p.Secret}, nil, want, &c)
	return c
}

func TestClaimRace(t *testing.T) {
	f := setupEnrollment(t)
	inv := f.invite(t, "")
	_, a := collectorCSR(t)
	_, b := collectorCSR(t)
	broken := bytes.Clone(a)
	broken[len(broken)-1] ^= 1
	f.call(t, "/enroll/claim", map[string]any{"token": inv.Token, "csr": broken}, nil, 400, nil)
	f.call(t, "/enroll/claim", map[string]any{"token": inv.Token, "csr": a, "host_id": testHostID}, nil, 400, nil)
	f.call(t, "/enroll/claim", map[string]any{"token": inv.Token, "csr": make([]byte, 65536)}, nil, 413, nil)
	f.call(t, "/enroll/claim", map[string]any{"token": strings.Repeat("x", 2048), "csr": a}, nil, 400, nil)
	f.now = f.now.Add(9 * time.Minute)
	start := make(chan struct{})
	results := make(chan telemetry.Pending, 2)
	for _, csr := range [][]byte{a, b} {
		go func() {
			<-start
			p, err := f.api.reg.Claim(t.Context(), inv.Token, csr, f.now)
			if err != nil && p.Secret != "" {
				t.Error("secret returned on failure")
			}
			results <- p
		}()
	}
	close(start)
	winners := 0
	for range 2 {
		p := <-results
		if p.Secret != "" {
			winners++
			if !p.ExpiresAt.Equal(inv.ExpiresAt) || p.ID != inv.ID {
				t.Fatal("claim changed original deadline or id")
			}
		}
	}
	if winners != 1 {
		t.Fatalf("winners=%d", winners)
	}
	f.call(t, "/enroll/claim", map[string]any{"token": inv.Token, "csr": a}, nil, 410, nil)
	inv = f.invite(t, inv.HostID)
	f.now = inv.ExpiresAt
	f.call(t, "/enroll/claim", map[string]any{"token": inv.Token, "csr": a}, nil, 410, nil)
}

func TestClaimRaceLimits(t *testing.T) {
	for _, byIP := range []bool{false, true} {
		f := setupEnrollment(t)
		inv := f.invite(t, "")
		h := f.api.Handler()
		for i := 1; i <= 200; i++ {
			token := inv.Token
			if byIP {
				token = base64.RawURLEncoding.EncodeToString(fmt.Appendf(nil, "%032d", i))
			}
			req := httptest.NewRequest("POST", "https://example.invalid/v1/enroll/claim",
				strings.NewReader(fmt.Sprintf(`{"token":%q,"csr":"AQ=="}`, token)))
			req.Header.Set("X-Forwarded-For", fmt.Sprintf("10.0.0.%d", i))
			if !byIP {
				req.RemoteAddr = fmt.Sprintf("192.0.2.%d:123", i)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code == 429 {
				break
			}
			if i == 200 {
				t.Fatalf("no limit: byIP=%t", byIP)
			}
		}
	}
}

type delayedClaimBody struct {
	io.Reader
	beforeRead func()
}

func (b *delayedClaimBody) Read(p []byte) (int, error) {
	if b.beforeRead != nil {
		b.beforeRead()
		b.beforeRead = nil
	}
	return b.Reader.Read(p)
}

func TestClaimRaceMinuteBoundary(t *testing.T) {
	f := setupEnrollment(t)
	inv := f.invite(t, "")
	claim := map[string]string{"token": inv.Token, "csr": "AQ=="}
	data, err := json.Marshal(claim)
	if err != nil {
		t.Fatal(err)
	}
	const path = "/enroll/claim"
	f.now = f.now.Truncate(time.Minute).Add(59 * time.Second)
	body := &delayedClaimBody{Reader: bytes.NewReader(data), beforeRead: func() {
		f.now = f.now.Add(time.Second)
		for range 10 {
			f.call(t, path, claim, nil, 400, nil)
		}
	}}
	req := httptest.NewRequest("POST", "https://example.invalid/v1"+path, body)
	rec := httptest.NewRecorder()
	f.api.Handler().ServeHTTP(rec, req)
	if rec.Code != 429 {
		t.Errorf("delayed body reset current quota: status=%d", rec.Code)
	}
	f.call(t, path, claim, nil, 429, nil)
	f.now = f.now.Add(-time.Second)
	f.call(t, path, claim, nil, 429, nil)
	f.now = f.now.Add(time.Second)
	body = &delayedClaimBody{Reader: bytes.NewReader(data), beforeRead: func() {
		f.now = f.now.Add(time.Minute)
	}}
	req = httptest.NewRequest("POST", "https://example.invalid/v1"+path, body)
	rec = httptest.NewRecorder()
	f.api.Handler().ServeHTTP(rec, req)
	if rec.Code != 400 {
		t.Errorf("delayed body charged to previous minute: status=%d", rec.Code)
	}
	f.call(t, path, claim, nil, 400, nil)
}

func TestApprovalBinding(t *testing.T) {
	f := setupEnrollment(t)
	key, csr := collectorCSR(t)
	inv := f.invite(t, "")
	p := f.claim(t, inv, csr)
	fp, _ := telemetry.Fingerprint(&key.PublicKey)
	if p.Fingerprint != fp {
		t.Fatal("wrong SPKI")
	}
	f.call(t, "/admin/requests/"+p.ID+"/approve", map[string]string{"fingerprint": strings.ToLower(fp)}, nil, 409, nil)
	if err := f.api.Approve(t.Context(), "Иван", p.ID, fp); err == nil {
		t.Fatal("approval after mismatch")
	}
	f.poll(t, p, 410)
	inv = f.invite(t, inv.HostID)
	p = f.claim(t, inv, csr)
	f.call(t, "/admin/requests/"+p.ID+"/reject", nil, nil, 204, nil)
	f.poll(t, p, 410)
	inv = f.invite(t, inv.HostID)
	p = f.claim(t, inv, csr)
	wrong := p
	wrong.Secret = inv.Token
	f.poll(t, wrong, 410)
	f.poll(t, p, 202)
	f.now = f.now.Add(time.Minute)
	f.call(t, "/admin/requests/"+p.ID+"/approve", map[string]string{"fingerprint": fp}, nil, 204, nil)
	dir := f.api.reg.dir
	if err := f.api.reg.Close(); err != nil {
		t.Fatal(err)
	}
	reg := testRegistry(t, dir)
	reg.now = func() time.Time { return f.now }
	var err error
	f.api, err = NewAPI(reg, f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	c := f.poll(t, p, 200)
	f.poll(t, p, 410)
	cert, err := mtls.ParseCertPEM(c.CertPEM)
	if err != nil {
		t.Fatal(err)
	}
	issuer, err := mtls.ParseCertPEM(c.IssuerPEM)
	if err != nil || cert.CheckSignatureFrom(issuer) != nil || cert.CheckSignatureFrom(f.api.sylphCA) == nil ||
		!key.PublicKey.Equal(cert.PublicKey) || len(cert.DNSNames) != 0 || cert.Subject.CommonName != inv.HostID ||
		c.HostID != inv.HostID || c.Generation != 1 || cert.Subject.SerialNumber != "1" || cert.NotAfter.Sub(f.now) != 7*24*time.Hour ||
		!cert.NotAfter.Equal(c.ExpiresAt) || len(cert.ExtKeyUsage) != 1 || cert.ExtKeyUsage[0] != x509.ExtKeyUsageClientAuth {
		t.Fatal("incorrect credential")
	}
	var audit string
	if err := reg.db.QueryRow("SELECT group_concat(actor||action||target||outcome) FROM audit").Scan(&audit); err != nil ||
		strings.Contains(audit, inv.Token) || strings.Contains(audit, p.Secret) || !strings.Contains(audit, "Иван 👋") ||
		!strings.Contains(audit, "reject") || !strings.Contains(audit, "denied") {
		t.Fatal("audit missing actions or disclosed secrets")
	}
	var remaining int
	if err := reg.db.QueryRow("SELECT count(*) FROM requests WHERE secret_hash IS NOT NULL OR token_hash IS NOT NULL").Scan(&remaining); err != nil || remaining != 0 {
		t.Fatal("consumed secret retained")
	}
	if err := os.Remove(filepath.Join(dir, "collector-ca.pem")); err != nil {
		t.Fatal(err)
	}
	if _, err := NewAPI(reg, f.cfg); err == nil {
		t.Fatal("missing issuer silently replaced")
	}
}

func TestApprovalBindingExpired(t *testing.T) {
	f := setupEnrollment(t)
	_, csr := collectorCSR(t)
	inv := f.invite(t, "")
	p := f.claim(t, inv, csr)
	f.now = p.ExpiresAt
	f.call(t, "/admin/requests/"+p.ID+"/approve", map[string]string{"fingerprint": p.Fingerprint}, nil, 410, nil)
	p = f.claim(t, f.invite(t, inv.HostID), csr)
	if err := f.api.Approve(t.Context(), "admin", p.ID, p.Fingerprint); err != nil {
		t.Fatal(err)
	}
	f.now = p.ExpiresAt
	f.poll(t, p, 410)
	var active int
	if err := f.api.reg.db.QueryRow("SELECT count(*) FROM credentials WHERE revoked_at IS NULL").Scan(&active); err != nil || active != 0 {
		t.Fatal("undelivered credential left active after poll deadline")
	}
	_, csr = collectorCSR(t)
	p = f.claim(t, f.invite(t, inv.HostID), csr)
	if err := f.api.Approve(t.Context(), "admin", p.ID, p.Fingerprint); err != nil {
		t.Fatal(err)
	}
	if c := f.poll(t, p, 200); c.Generation < 2 || c.HostID != inv.HostID {
		t.Fatal("failed to re-enroll undelivered host")
	}
}

func TestApprovalBindingDeniedAudit(t *testing.T) {
	f := setupEnrollment(t)
	inv := f.invite(t, "")
	req := httptest.NewRequest("POST", "https://example.invalid/v1/admin/hosts/"+inv.HostID+"/revoke", nil)
	req.Header.Set("X-Sylph-Actor", inv.Token)
	rec := httptest.NewRecorder()
	f.api.Handler().ServeHTTP(rec, req)
	var actor, outcome string
	err := f.api.reg.db.QueryRow("SELECT actor,outcome FROM audit WHERE action='revoke'").Scan(&actor, &outcome)
	if rec.Code != 401 || err != nil || actor == inv.Token || outcome != "denied" {
		t.Fatal("unauthenticated admin denial missing or caller-controlled actor trusted")
	}
}

func TestApprovalBindingAuditFailure(t *testing.T) {
	f := setupEnrollment(t)
	inv := f.invite(t, "")
	_, csr := collectorCSR(t)
	reg := f.api.reg
	if _, err := reg.db.Exec(`CREATE TRIGGER reject_audit BEFORE INSERT ON audit
		BEGIN SELECT RAISE(ABORT, 'audit unavailable'); END`); err != nil {
		t.Fatal(err)
	}
	h := f.api.Handler()
	check := func(t *testing.T, path string, panel bool, actor string) {
		t.Helper()
		req := httptest.NewRequest("POST", "https://example.invalid/v1"+path, nil)
		if panel {
			req.TLS.PeerCertificates = []*x509.Certificate{f.panel}
			req.Header.Set("X-Sylph-Actor", actor)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 503 || strings.Contains(rec.Body.String(), "audit unavailable") {
			t.Fatalf("audit failure: status=%d, want sanitized 503", rec.Code)
		}
	}
	revoke := "/admin/hosts/" + inv.HostID + "/revoke"
	t.Run("authorization", func(t *testing.T) { check(t, revoke, false, "") })
	t.Run("invalid actor header", func(t *testing.T) { check(t, revoke, true, " ") })
	t.Run("invalid target", func(t *testing.T) { check(t, "/admin/hosts/invalid/revoke", true, "admin") })
	t.Run("public validation", func(t *testing.T) { check(t, "/enroll/claim", false, "") })
	t.Run("invalid actor transition", func(t *testing.T) {
		if err := f.api.Revoke(t.Context(), inv.HostID, ""); err == nil || errors.Is(err, errInvalidData) {
			t.Fatalf("audit failure lost: %v", err)
		}
	})
	f.call(t, "/enroll/claim", map[string]any{"token": inv.Token, "csr": csr}, nil, 503, nil)
	if _, err := reg.db.Exec("DROP TRIGGER reject_audit"); err != nil {
		t.Fatal(err)
	}
	f.claim(t, inv, csr)
	if err := reg.Close(); err != nil {
		t.Fatal(err)
	}
	t.Run("registry unavailable", func(t *testing.T) { check(t, revoke, false, "") })
}

func TestClaimRaceRevoke(t *testing.T) {
	f := setupEnrollment(t)
	inv := f.invite(t, "")
	_, csr := collectorCSR(t)
	start := make(chan struct{})
	claimed := make(chan telemetry.Pending, 1)
	go func() {
		<-start
		p, err := f.api.reg.Claim(t.Context(), inv.Token, csr, f.now)
		if err != nil && !errors.Is(err, errGone) {
			t.Error(err)
		}
		claimed <- p
	}()
	close(start)
	err := f.api.Revoke(t.Context(), inv.HostID, "admin")
	p := <-claimed
	if err != nil {
		t.Fatal(err)
	}
	if err := f.api.Approve(t.Context(), "admin", inv.ID, p.Fingerprint); !errors.Is(err, errGone) {
		t.Fatalf("revoked enrollment survived: %v", err)
	}
	f.call(t, "/enroll/claim", map[string]any{"token": inv.Token, "csr": csr}, nil, 410, nil)
}

func TestRevokeLiveStaleRenew(t *testing.T) {
	f := setupEnrollment(t)
	inv := f.invite(t, "")
	_, csr := collectorCSR(t)
	p := f.claim(t, inv, csr)
	if err := f.api.Approve(t.Context(), "admin", p.ID, p.Fingerprint); err != nil {
		t.Fatal(err)
	}
	c := f.poll(t, p, 200)
	cert, err := mtls.ParseCertPEM(c.CertPEM)
	if err != nil {
		t.Fatal(err)
	}
	f.now = c.ExpiresAt.Add(-time.Hour)
	id, err := f.api.reg.Active(t.Context(), cert)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(t.Context(), identityKey{}, id)
	if err := f.api.Revoke(t.Context(), inv.HostID, "admin"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.api.renew(ctx, cert); !errors.Is(err, errInactive) {
		t.Fatalf("stale authorization permitted renewal: %v", err)
	}
	next := f.invite(t, inv.HostID)
	f.call(t, "/enroll/claim", map[string]any{"token": next.Token, "csr": csr}, nil, 410, nil)
}

func TestRevokeLive(t *testing.T) {
	f := setupEnrollment(t)
	key, csr := collectorCSR(t)
	inv := f.invite(t, "")
	p := f.claim(t, inv, csr)
	if err := f.api.Approve(t.Context(), "admin", p.ID, p.Fingerprint); err != nil {
		t.Fatal(err)
	}
	c := f.poll(t, p, 200)
	cert, err := mtls.ParseCertPEM(c.CertPEM)
	if err != nil {
		t.Fatal(err)
	}
	const renew = "/collector/renew"
	f.now = c.ExpiresAt.Add(-48*time.Hour - time.Second)
	var early struct {
		Code string `json:"code"`
	}
	f.call(t, renew, nil, cert, http.StatusConflict, &early)
	if early.Code != "renewal_too_early" {
		t.Fatalf("early renewal: %q", early.Code)
	}
	var denials int
	if err := f.api.reg.db.QueryRow("SELECT count(*) FROM audit WHERE action='renew' AND target=? AND outcome='denied'", inv.HostID).Scan(&denials); err != nil || denials != 1 {
		t.Fatal("early renewal denial not audited", denials, err)
	}
	f.now = f.now.Add(time.Second)
	var first, second telemetry.Credential
	f.call(t, renew, nil, cert, 200, &first)
	f.now = f.now.Add(time.Minute)
	f.call(t, renew, nil, cert, 200, &second)
	if !bytes.Equal(first.CertPEM, second.CertPEM) || bytes.Equal(first.CertPEM, c.CertPEM) || second.Generation != c.Generation {
		t.Fatal("lost renewal response not retryable")
	}
	renewed, err := mtls.ParseCertPEM(second.CertPEM)
	if err != nil {
		t.Fatal(err)
	}
	started, stopped := make(chan struct{}), make(chan struct{})
	f.api.handlers["POST /v1/collector/metrics"] = func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(204)
	}
	f.api.handlers["POST /v1/collector/logs"] = func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
		close(stopped)
	}
	server := httptest.NewUnstartedServer(f.api.Handler())
	server.TLS = f.api.TLSConfig()
	server.Config.ConnContext = f.api.ConnContext
	server.Config.ConnState = f.api.ConnState
	server.StartTLS()
	defer server.Close()
	dial := func(path string, leaf *x509.Certificate) *tls.Conn {
		t.Helper()
		conn, err := tls.Dial("tcp", server.Listener.Addr().String(), &tls.Config{
			ServerName: "monitor.sylph.internal", RootCAs: rootPool(f.api.sylphCA),
			Certificates: []tls.Certificate{{Certificate: [][]byte{leaf.Raw}, PrivateKey: key}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := conn.SetDeadline(time.Now().Add(4 * time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, err := fmt.Fprintf(conn, "POST /v1/collector/%s HTTP/1.1\r\nHost: localhost\r\nContent-Length: 0\r\n\r\n", path); err != nil {
			t.Fatal(err)
		}
		return conn
	}
	idle := dial("metrics", cert)
	defer idle.Close()
	resp, err := http.ReadResponse(bufio.NewReader(idle), nil)
	if err != nil || resp.StatusCode != 204 {
		t.Fatalf("first request failed: %v, %v", resp, err)
	}
	resp.Body.Close()
	live := dial("logs", renewed)
	defer live.Close()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("channel not opened")
	}
	f.call(t, renew, nil, cert, 403, nil)
	f.call(t, "/admin/hosts/"+inv.HostID+"/revoke", nil, nil, 204, nil)
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("request not canceled")
	}
	for _, conn := range []*tls.Conn{idle, live} {
		if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("channel still open: %v", err)
		}
	}
	f.call(t, renew, nil, cert, 403, nil)
	f.call(t, renew, nil, renewed, 403, nil)
	if _, err := f.api.reg.Active(t.Context(), renewed); !errors.Is(err, errInactive) {
		t.Fatalf("renewed certificate not revoked: %v", err)
	}
	_, next := collectorCSR(t)
	p = f.claim(t, f.invite(t, inv.HostID), next)
	if err := f.api.Approve(t.Context(), "admin", p.ID, p.Fingerprint); err != nil {
		t.Fatal(err)
	}
	replacement := f.poll(t, p, 200)
	if replacement.Generation <= c.Generation {
		t.Fatal("generation reused")
	}
	f.call(t, renew, nil, cert, 403, nil)
	leaf, err := mtls.ParseCertPEM(replacement.CertPEM)
	if err != nil {
		t.Fatal(err)
	}
	f.now = replacement.ExpiresAt
	f.call(t, renew, nil, leaf, 403, nil)
}
