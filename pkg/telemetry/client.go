package telemetry

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type Enrollment struct {
	URL, ServerName, RootFingerprint string
	KeyDir                           string `json:"-"`
}

type clientBundle struct {
	Config          Enrollment
	RootPEM, KeyPEM []byte
	Credential      Credential
}

type Client struct {
	mu      sync.RWMutex
	revoked atomic.Bool
	bundle  clientBundle
	version string
	http    *http.Client
}

var (
	ErrReenroll      = errors.New("collector requires new enrollment")
	ErrRenewTooEarly = errors.New("collector renewal window has not opened")
	errResponse      = errors.New("invalid monitor response")
)

func (c Credential) RenewAt() time.Time {
	return c.ExpiresAt.Add(-48 * time.Hour)
}

func (cfg Enrollment) validate() error {
	u, err := url.Parse(cfg.URL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || cfg.ServerName == "" || cfg.RootFingerprint == "" || cfg.KeyDir == "" {
		return errors.New("invalid enrollment configuration")
	}
	return nil
}

const monitorTimeout = 8 * time.Second

func monitorHTTP(config *tls.Config) *http.Client {
	return &http.Client{
		Transport:     &http.Transport{TLSClientConfig: config, DisableCompression: true, IdleConnTimeout: 30 * time.Second},
		Timeout:       monitorTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func request(ctx context.Context, client *http.Client, endpoint string, body []byte, compressed bool) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if compressed {
		req.Header.Set("Content-Encoding", "gzip")
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, res.StatusCode, fmt.Errorf("monitor HTTP %d", res.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, 16385))
	if err != nil || len(data) > 16384 {
		return nil, res.StatusCode, errResponse
	}
	return data, res.StatusCode, nil
}

func certificate(data []byte) (*x509.Certificate, error) {
	block, rest := pem.Decode(data)
	if block == nil || block.Type != "CERTIFICATE" || len(bytes.TrimSpace(rest)) != 0 || !bytes.Equal(data, pem.EncodeToMemory(block)) {
		return nil, errResponse
	}
	return x509.ParseCertificate(block.Bytes)
}

func (cfg Enrollment) pinnedTLS(root *x509.Certificate) (*tls.Config, error) {
	if !root.IsCA || !bytes.Equal(root.RawSubject, root.RawIssuer) || root.CheckSignatureFrom(root) != nil {
		return nil, errResponse
	}
	fp, err := Fingerprint(root.PublicKey)
	if err != nil || fp != cfg.RootFingerprint {
		return nil, errors.New("monitor CA fingerprint mismatch")
	}
	roots := x509.NewCertPool()
	roots.AddCert(root)
	return &tls.Config{ServerName: cfg.ServerName, RootCAs: roots, MinVersion: tls.VersionTLS12}, nil
}

func (cfg Enrollment) bootstrap(ctx context.Context) ([]byte, *http.Client, error) {
	u, err := url.Parse(cfg.URL)
	if err != nil {
		return nil, nil, err
	}
	port := u.Port()
	if port == "" {
		port = "443"
	}
	ctx, cancel := context.WithTimeout(ctx, monitorTimeout)
	defer cancel()
	probe := tls.Dialer{Config: &tls.Config{ServerName: cfg.ServerName, RootCAs: x509.NewCertPool(), MinVersion: tls.VersionTLS12}}
	conn, err := probe.DialContext(ctx, "tcp", net.JoinHostPort(u.Hostname(), port))
	if err == nil {
		conn.Close()
		return nil, nil, errResponse
	}
	var verification *tls.CertificateVerificationError
	if !errors.As(err, &verification) {
		return nil, nil, err
	}
	chain := verification.UnverifiedCertificates
	if len(chain) != 2 || chain[0].IsCA {
		return nil, nil, errors.New("expected Monitor server certificate and Sylph CA")
	}
	config, err := cfg.pinnedTLS(chain[1])
	if err != nil {
		return nil, nil, err
	}
	if _, err := chain[0].Verify(x509.VerifyOptions{Roots: config.RootCAs, DNSName: cfg.ServerName}); err != nil {
		return nil, nil, err
	}
	root := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: chain[1].Raw})
	return root, monitorHTTP(config), nil
}

func (b clientBundle) transport() (*http.Client, error) {
	if err := b.Config.validate(); err != nil {
		return nil, err
	}
	root, err := certificate(b.RootPEM)
	if err != nil {
		return nil, errResponse
	}
	t, err := b.Config.pinnedTLS(root)
	if err != nil {
		return nil, err
	}
	if len(b.KeyPEM) > 0 {
		c := b.Credential
		issuer, err := certificate(c.IssuerPEM)
		if err != nil || !issuer.IsCA || issuer.CheckSignatureFrom(issuer) != nil || bytes.Equal(issuer.RawSubjectPublicKeyInfo, root.RawSubjectPublicKeyInfo) {
			return nil, errResponse
		}
		leaf, err := certificate(c.CertPEM)
		if err != nil || leaf.SerialNumber.Sign() <= 0 || leaf.IsCA || leaf.KeyUsage != x509.KeyUsageDigitalSignature ||
			len(leaf.ExtKeyUsage) != 1 || leaf.ExtKeyUsage[0] != x509.ExtKeyUsageClientAuth || len(leaf.UnknownExtKeyUsage) != 0 ||
			!uuid.MatchString(c.HostID) || leaf.Subject.CommonName != c.HostID || c.Generation == 0 || leaf.Subject.SerialNumber != strconv.FormatUint(c.Generation, 10) ||
			len(leaf.Subject.OrganizationalUnit) != 1 || leaf.Subject.OrganizationalUnit[0] != "collector" ||
			!leaf.NotAfter.Equal(c.ExpiresAt) || leaf.NotAfter.Sub(leaf.NotBefore) != 7*24*time.Hour || !time.Now().Before(leaf.NotAfter) {
			return nil, errResponse
		}
		pool := x509.NewCertPool()
		pool.AddCert(issuer)
		if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
			return nil, errResponse
		}
		pair, err := tls.X509KeyPair(c.CertPEM, b.KeyPEM)
		if err != nil {
			return nil, errResponse
		}
		t.Certificates = []tls.Certificate{pair}
	}
	return monitorHTTP(t), nil
}

func Enroll(ctx context.Context, cfg Enrollment, token string, show func(string)) (Credential, error) {
	cfg.URL = strings.TrimSuffix(cfg.URL, "/")
	if err := cfg.validate(); err != nil {
		return Credential{}, err
	}
	if show == nil || !secretValid(token) {
		return Credential{}, errors.New("invalid enrollment parameters")
	}
	if err := os.MkdirAll(cfg.KeyDir, 0700); err != nil {
		return Credential{}, err
	}
	if !privatePath(cfg.KeyDir, true) {
		return Credential{}, errors.New("private key directory required")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	root, verified, err := cfg.bootstrap(ctx)
	if err != nil {
		return Credential{}, err
	}
	defer verified.CloseIdleConnections()
	b := clientBundle{Config: cfg, RootPEM: root}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return Credential{}, err
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, key)
	if err != nil {
		return Credential{}, err
	}
	fp, err := Fingerprint(key.Public())
	if err != nil {
		return Credential{}, err
	}
	show(fp)
	body, _ := json.Marshal(map[string]any{"token": token, "csr": csr})
	data, _, err := request(ctx, verified, cfg.URL+"/v1/enroll/claim", body, false)
	if err != nil {
		return Credential{}, err
	}
	var p Pending
	if jsonv2.Unmarshal(data, &p, jsonv2.RejectUnknownMembers(true)) != nil || p.Fingerprint != fp || !uuid.MatchString(p.ID) || !secretValid(p.Secret) || !time.Now().Before(p.ExpiresAt) {
		return Credential{}, errResponse
	}
	ctx, end := context.WithDeadline(ctx, p.ExpiresAt)
	defer end()
	body, _ = json.Marshal(map[string]string{"id": p.ID, "secret": p.Secret})
	for {
		data, status, err := request(ctx, verified, cfg.URL+"/v1/enroll/poll", body, false)
		if err == nil {
			if jsonv2.Unmarshal(data, &b.Credential, jsonv2.RejectUnknownMembers(true)) != nil || ctx.Err() != nil {
				return Credential{}, errResponse
			}
			break
		}
		if status != 0 && status != http.StatusAccepted && status != http.StatusTooManyRequests && status < 500 {
			return Credential{}, err
		}
		select {
		case <-ctx.Done():
			return Credential{}, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return Credential{}, err
	}
	b.KeyPEM = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	test, err := b.transport()
	if err != nil {
		return Credential{}, err
	}
	test.CloseIdleConnections()
	if _, err := b.install(""); err != nil {
		return Credential{}, err
	}
	return b.Credential, nil
}

func secretValid(value string) bool {
	raw, err := base64.RawURLEncoding.Strict().DecodeString(value)
	return err == nil && len(raw) == 32 && len(value) == 43
}

func privatePath(path string, dir bool) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().Perm()&0077 == 0 && (dir && info.IsDir() || !dir && info.Mode().IsRegular())
}

func syncDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func writePrivate(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

func current(dir string) string {
	path := filepath.Join(dir, "current")
	if !privatePath(path, false) {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil || !token.Match(data) || !bytes.HasPrefix(data, []byte("v-")) {
		return ""
	}
	return string(data)
}

func (b clientBundle) install(expected string) (string, error) {
	dir := b.Config.KeyDir
	version := "v-" + rand.Text()
	path := filepath.Join(dir, version)
	if err := os.Mkdir(path, 0700); err != nil {
		return "", err
	}
	tmp := filepath.Join(dir, "."+version)
	defer os.Remove(tmp)
	installed := false
	defer func() {
		if !installed {
			_ = os.RemoveAll(path)
		}
	}()
	data, err := json.Marshal(b)
	if err != nil {
		return "", err
	}
	if err := writePrivate(filepath.Join(path, "bundle.json"), data); err != nil {
		return "", err
	}
	if err := syncDir(path); err != nil {
		return "", err
	}
	if err := writePrivate(tmp, []byte(version)); err != nil {
		return "", err
	}
	if err := syncDir(dir); err != nil {
		return "", err
	}
	old := current(dir)
	if expected != "" && old != expected {
		return "", ErrReenroll
	}
	if err := os.Rename(tmp, filepath.Join(dir, "current")); err != nil {
		return "", err
	}
	installed = true
	if err := syncDir(dir); err != nil {
		return "", err
	}
	if old != "" {
		_ = os.Remove(filepath.Join(dir, old, "bundle.json"))
		_ = os.Remove(filepath.Join(dir, old))
	}
	return version, nil
}

func LoadClient(dir string) (*Client, error) {
	version := current(dir)
	path := filepath.Join(dir, version, "bundle.json")
	if version == "" || !privatePath(dir, true) || !privatePath(filepath.Dir(path), true) || !privatePath(path, false) {
		return nil, ErrReenroll
	}
	data, err := os.ReadFile(path)
	var b clientBundle
	if err != nil || json.Unmarshal(data, &b) != nil || len(b.KeyPEM) == 0 {
		return nil, ErrReenroll
	}
	b.Config.KeyDir = dir
	client, err := b.transport()
	if err != nil {
		return nil, ErrReenroll
	}
	return &Client{bundle: b, version: version, http: client}, nil
}

func (c *Client) Credential() Credential {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.bundle.Credential
}

func (c *Client) Check() error {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.check()
}

func (c *Client) CheckBinding(want Enrollment, hostID string) error {
	c.mu.RLock()
	defer c.mu.RUnlock()
	cfg := c.bundle.Config
	if cfg.URL != strings.TrimSuffix(want.URL, "/") || cfg.ServerName != want.ServerName || cfg.RootFingerprint != want.RootFingerprint || hostID == "" || c.bundle.Credential.HostID != hostID {
		return ErrReenroll
	}
	return c.check()
}

func (c *Client) check() error {
	dir := c.bundle.Config.KeyDir
	if c.revoked.Load() || !time.Now().Before(c.bundle.Credential.ExpiresAt) || current(dir) != c.version || !privatePath(filepath.Join(dir, c.version, "bundle.json"), false) {
		return ErrReenroll
	}
	return nil
}

func (c *Client) post(ctx context.Context, action string, data []byte) ([]byte, int, error) {
	if err := c.check(); err != nil {
		return nil, 0, err
	}
	ctx, cancel := context.WithDeadline(ctx, c.bundle.Credential.ExpiresAt)
	defer cancel()
	reply, status, err := request(ctx, c.http, c.bundle.Config.URL+"/v1/collector/"+action, data, action != "renew")
	if status == http.StatusUnauthorized || status == http.StatusForbidden && action != "logs" || status == http.StatusGone {
		c.revoked.Store(true)
		c.http.CloseIdleConnections()
		dir := filepath.Join(c.bundle.Config.KeyDir, c.version)
		return nil, status, errors.Join(ErrReenroll, os.Remove(filepath.Join(dir, "bundle.json")), syncDir(dir))
	}
	return reply, status, err
}

func (c *Client) Upload(ctx context.Context, stream string, data []byte) (Ack, int, error) {
	if stream != "metrics" && stream != "logs" || len(data) == 0 || len(data) > MaxCompressed {
		return Ack{}, 0, errors.New("invalid upload")
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	body, status, err := c.post(ctx, stream, data)
	if err != nil {
		return Ack{}, status, err
	}
	var ack Ack
	if jsonv2.Unmarshal(body, &ack, jsonv2.RejectUnknownMembers(true)) != nil || ack.ID == "" || ack.PolicyUntil.IsZero() {
		return Ack{}, status, errResponse
	}
	return ack, status, nil
}

func (c *Client) Renew(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	old := c.bundle.Credential
	if time.Now().Before(old.RenewAt()) {
		return ErrRenewTooEarly
	}
	body, status, err := c.post(ctx, "renew", []byte("{}"))
	if status == http.StatusConflict {
		return ErrRenewTooEarly
	}
	if err != nil {
		return err
	}
	var next Credential
	if jsonv2.Unmarshal(body, &next, jsonv2.RejectUnknownMembers(true)) != nil || next.HostID != old.HostID || next.Generation != old.Generation || !bytes.Equal(next.IssuerPEM, old.IssuerPEM) || !next.ExpiresAt.After(old.ExpiresAt) {
		return errResponse
	}
	b := c.bundle
	b.Credential = next
	client, err := b.transport()
	if err != nil {
		return err
	}
	version, err := b.install(c.version)
	if err != nil {
		return err
	}
	c.http.CloseIdleConnections()
	c.http, c.version, c.bundle = client, version, b
	return nil
}
