package monitor

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/ITG-Labs/sylph/pkg/mtls"
)

type API struct {
	reg         *Registry
	server      tls.Certificate
	sylphCA     *x509.Certificate
	collectorCA *x509.Certificate
	revokedPath string
	handlers    map[string]http.HandlerFunc
}

type identityKey struct{}

func NewAPI(reg *Registry, cfg *Config) (*API, error) {
	if cfg == nil || !cfg.Extended {
		return nil, errors.New("extended monitoring is disabled")
	}
	data, err := os.ReadFile(cfg.CACert)
	if err != nil {
		return nil, err
	}
	ca, err := mtls.ParseCertPEM(data)
	if err != nil || !ca.IsCA {
		return nil, errors.New("invalid Sylph CA")
	}
	dir := filepath.Dir(cfg.CACert)
	server, err := tls.LoadX509KeyPair(filepath.Join(dir, "server/cert.pem"), filepath.Join(dir, "server/key.pem"))
	if err != nil {
		return nil, err
	}
	if _, err := server.Leaf.Verify(x509.VerifyOptions{Roots: rootPool(ca), DNSName: "monitor.sylph.internal"}); err != nil {
		return nil, err
	}
	api := &API{
		reg: reg, server: server, sylphCA: ca, revokedPath: filepath.Join(dir, "revoked.json"),
		handlers: make(map[string]http.HandlerFunc),
	}
	list, err := api.revocations()
	if err != nil {
		return nil, err
	}
	if list.IsRevoked(server.Leaf) {
		return nil, errors.New("revoked Monitor server certificate")
	}
	api.handlers["GET /v1/ca"] = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-pem-file")
		w.Write(mtls.EncodeCertPEM(ca))
	}
	return api, nil
}

func rootPool(ca *x509.Certificate) *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	return pool
}

func (api *API) revocations() (*mtls.RevocationList, error) {
	data, err := os.ReadFile(api.revokedPath)
	if err != nil {
		return nil, err
	}
	var list struct {
		Serials []string `json:"serials"`
	}
	if err := json.Unmarshal(data, &list); err != nil || list.Serials == nil {
		return nil, errors.New("invalid Sylph revocation list")
	}
	for _, s := range list.Serials {
		if n, ok := new(big.Int).SetString(s, 10); !ok || n.Sign() <= 0 || n.String() != s {
			return nil, errors.New("invalid revoked serial")
		}
	}
	return mtls.NewRevocationList(list.Serials), nil
}

func (api *API) TLSConfig() *tls.Config {
	return &tls.Config{
		MinVersion:   tls.VersionTLS12,
		ClientAuth:   tls.RequestClientCert,
		Certificates: []tls.Certificate{api.server},
	}
}

const (
	publicCA   = "ca"
	enrollment = "enroll"
	collector  = "collector"
)

func (api *API) Handler() http.Handler {
	mux := http.NewServeMux()
	routes := map[string]string{
		"GET /v1/ca":                           publicCA,
		"POST /v1/enroll/claim":                enrollment,
		"POST /v1/enroll/poll":                 enrollment,
		"GET /v1/watch/status":                 mtls.RoleCoreWatch,
		"POST /v1/collector/renew":             collector,
		"POST /v1/collector/metrics":           collector,
		"POST /v1/collector/logs":              collector,
		"GET /v1/admin/overview":               mtls.RolePanel,
		"GET /v1/admin/hosts":                  mtls.RolePanel,
		"POST /v1/admin/hosts":                 mtls.RolePanel,
		"POST /v1/admin/hosts/{id}/enroll":     mtls.RolePanel,
		"POST /v1/admin/hosts/{id}/revoke":     mtls.RolePanel,
		"GET /v1/admin/requests/{id}":          mtls.RolePanel,
		"POST /v1/admin/requests/{id}/approve": mtls.RolePanel,
		"POST /v1/admin/requests/{id}/reject":  mtls.RolePanel,
	}
	for pattern, role := range routes {
		handler := api.handlers[pattern]
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			id, status := api.authorize(r, role)
			if status != 0 {
				http.Error(w, http.StatusText(status), status)
				return
			}
			if handler == nil {
				http.NotFound(w, r)
				return
			}
			if role == collector {
				r = r.WithContext(context.WithValue(r.Context(), identityKey{}, id))
			}
			handler(w, r)
		})
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || r.URL.EscapedPath() != r.URL.Path || path.Clean(r.URL.Path) != r.URL.Path || strings.Contains(r.URL.Path, `\`) {
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func (api *API) authorize(r *http.Request, role string) (Identity, int) {
	switch role {
	case publicCA:
		return Identity{}, 0
	case enrollment:
		if api.reg.check(r.Context()) != nil {
			return Identity{}, http.StatusServiceUnavailable
		}
		return Identity{}, 0
	}
	if len(r.TLS.PeerCertificates) == 0 {
		return Identity{}, http.StatusUnauthorized
	}
	cert := r.TLS.PeerCertificates[0]
	root := api.sylphCA
	if role == collector {
		root = api.collectorCA
		if root == nil || bytes.Equal(root.RawSubjectPublicKeyInfo, api.sylphCA.RawSubjectPublicKeyInfo) {
			return Identity{}, http.StatusForbidden
		}
	}
	if cert.IsCA || cert.SerialNumber.Sign() <= 0 || len(cert.ExtKeyUsage) != 1 || cert.ExtKeyUsage[0] != x509.ExtKeyUsageClientAuth {
		return Identity{}, http.StatusForbidden
	}
	if _, err := cert.Verify(x509.VerifyOptions{Roots: rootPool(root), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		return Identity{}, http.StatusForbidden
	}
	if role == collector {
		id, err := api.reg.Active(r.Context(), cert)
		if errors.Is(err, errInactive) {
			return Identity{}, http.StatusForbidden
		}
		if err != nil {
			return Identity{}, http.StatusServiceUnavailable
		}
		return id, 0
	}
	if got, ok := mtls.RoleOf(cert); !ok || got != role || cert.Subject.CommonName != role {
		return Identity{}, http.StatusForbidden
	}
	list, err := api.revocations()
	if err != nil {
		return Identity{}, http.StatusServiceUnavailable
	}
	if list.IsRevoked(cert) {
		return Identity{}, http.StatusForbidden
	}
	if role == mtls.RolePanel && api.reg.check(r.Context()) != nil {
		return Identity{}, http.StatusServiceUnavailable
	}
	return Identity{}, 0
}
