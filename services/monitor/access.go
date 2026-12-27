package monitor

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"math/big"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/ITG-Labs/sylph/pkg/mtls"
)

type API struct {
	admin       *administration
	offline     atomic.Bool
	adminLimits enrollmentLimits
	exporting   atomic.Bool
	reg         *Registry
	engine      *Engine
	server      tls.Certificate
	sylphCA     *x509.Certificate
	collectorCA *x509.Certificate
	issuer      *mtls.CA
	revokedPath string
	handlers    map[string]http.HandlerFunc
	sink        Sink
	history     *Victoria
	limits      enrollmentLimits
	mu          sync.Mutex
	channels    map[net.Conn]string
	requests    map[*http.Request]context.CancelFunc
}

type identityKey struct{}
type connKey struct{}

func (api *API) ConnContext(ctx context.Context, conn net.Conn) context.Context {
	return context.WithValue(ctx, connKey{}, conn)
}

func (api *API) ConnState(conn net.Conn, state http.ConnState) {
	if state == http.StateClosed || state == http.StateHijacked {
		api.mu.Lock()
		delete(api.channels, conn)
		api.mu.Unlock()
	}
}

func (api *API) CloseCollectors() {
	api.mu.Lock()
	defer api.mu.Unlock()
	api.disconnect("")
}

func (api *API) disconnect(host string) {
	for conn, id := range api.channels {
		if host == "" || id == host {
			delete(api.channels, conn)
			if tlsConn, ok := conn.(*tls.Conn); ok {
				conn = tlsConn.NetConn()
			}
			conn.Close()
		}
	}
	for r, cancel := range api.requests {
		if host == "" || r.Context().Value(identityKey{}).(Identity).HostID == host {
			cancel()
		}
	}
}

func (api *API) collectorRequest(r *http.Request) (*http.Request, func(), int) {
	api.mu.Lock()
	defer api.mu.Unlock()
	if api.offline.Load() {
		return nil, nil, http.StatusServiceUnavailable
	}
	id, status := api.authorize(r, collector)
	if status != 0 {
		return nil, nil, status
	}
	if conn, ok := r.Context().Value(connKey{}).(net.Conn); ok {
		api.channels[conn] = id.HostID
	}
	ctx, cancel := context.WithCancel(context.WithValue(r.Context(), identityKey{}, id))
	r = r.WithContext(ctx)
	api.requests[r] = cancel
	return r, func() {
		cancel()
		api.mu.Lock()
		delete(api.requests, r)
		api.mu.Unlock()
	}, 0
}

func NewAPI(reg *Registry, cfg *Config) (*API, error) {
	api, err := newFrontend(cfg)
	if err != nil {
		return nil, err
	}
	api.reg = reg
	api.engine = NewEngine(reg, nil, *cfg)
	api.issuer, err = loadIssuer(reg, api.sylphCA)
	if err != nil {
		return nil, err
	}
	api.collectorCA = api.issuer.Cert
	return api, nil
}

func newFrontend(cfg *Config) (*API, error) {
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
	server.Certificate = [][]byte{server.Leaf.Raw, ca.Raw}
	api := &API{
		server: server, sylphCA: ca, revokedPath: filepath.Join(dir, "revoked.json"),
		handlers: make(map[string]http.HandlerFunc), channels: make(map[net.Conn]string),
		requests: make(map[*http.Request]context.CancelFunc),
	}
	list, err := api.revocations()
	if err != nil {
		return nil, err
	}
	if list.IsRevoked(server.Leaf) {
		return nil, errors.New("revoked Monitor server certificate")
	}
	api.handlers["GET /v1/watch/status"] = api.serveWatch
	api.handlers["POST /v1/collector/metrics"] = api.serveIngest
	api.handlers["POST /v1/collector/logs"] = api.serveIngest
	for _, pattern := range historyRoutes {
		api.handlers[pattern] = api.serveHistory
	}
	for pattern, route := range enrollmentRoutes {
		api.handlers[pattern] = func(w http.ResponseWriter, r *http.Request) {
			api.serveEnrollment(w, r, route.action)
		}
	}
	api.handlers["GET /v1/ca"] = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-pem-file")
		_, _ = w.Write(mtls.EncodeCertPEM(ca))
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

var enrollmentRoutes = map[string]struct{ role, action string }{
	"POST /v1/admin/hosts":                 {mtls.RolePanel, "create"},
	"POST /v1/admin/hosts/{id}/enroll":     {mtls.RolePanel, "enroll"},
	"POST /v1/admin/hosts/{id}/revoke":     {mtls.RolePanel, "revoke"},
	"GET /v1/admin/requests/{id}":          {mtls.RolePanel, "request"},
	"POST /v1/admin/requests/{id}/approve": {mtls.RolePanel, "approve"},
	"POST /v1/admin/requests/{id}/reject":  {mtls.RolePanel, "reject"},
	"POST /v1/enroll/claim":                {enrollment, "claim"},
	"POST /v1/enroll/poll":                 {enrollment, "poll"},
	"POST /v1/collector/renew":             {collector, "renew"},
}

var historyRoutes = []string{"GET /v1/admin/series", "GET /v1/admin/logs", "GET /v1/admin/logs/export"}

func (api *API) Handler() http.Handler {
	mux := http.NewServeMux()
	routes := map[string]string{
		"GET /v1/ca":                 publicCA,
		"GET /v1/watch/status":       mtls.RoleCoreWatch,
		"POST /v1/collector/metrics": collector,
		"POST /v1/collector/logs":    collector,
	}
	for pattern, route := range enrollmentRoutes {
		routes[pattern] = route.role
	}
	api.registerAdmin(mux)
	for pattern, role := range routes {
		api.registerRoute(mux, pattern, role, api.handlers[pattern])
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

func (api *API) registerRoute(mux *http.ServeMux, pattern, role string, handler http.HandlerFunc) {
	mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if role != publicCA && (api.reg == nil || api.offline.Load() && !api.independentRead(r)) {
			writeAPIError(w, 503, "")
			return
		}
		var status int
		if role == collector {
			req, done, code := api.collectorRequest(r)
			status = code
			if code == 0 {
				defer done()
				r = req
			}
		} else {
			_, status = api.authorize(r, role)
		}
		if status != 0 {
			if route, ok := enrollmentRoutes[pattern]; ok && status != http.StatusServiceUnavailable {
				if api.adminLimits.allow(api.reg.now, "denials", 120) && api.reg.auditDenial(r.Context(), "unknown", route.action) != nil {
					status = http.StatusServiceUnavailable
				}
			}
			writeAPIError(w, status, "")
			return
		}
		if handler == nil {
			http.NotFound(w, r)
			return
		}
		if role == mtls.RolePanel && r.Method != "GET" && !api.adminLimits.allow(api.reg.now, "changes", 240) {
			writeAPIError(w, 429, "")
			return
		}
		if enrollmentRoutes[pattern].action == "request" && !api.adminLimits.allow(api.reg.now, "request_audit", 120) {
			writeAPIError(w, 429, "")
			return
		}
		if role == enrollment && !api.adminLimits.allow(api.reg.now, "bootstrap", 2048) {
			writeAPIError(w, 429, "")
			return
		}
		if api.admin != nil && role == mtls.RolePanel && (len(r.Header.Values("X-Sylph-Actor")) != 1 || !validText(r.Header.Get("X-Sylph-Actor"), 64)) {
			if r.Method != "GET" {
				_ = api.reg.auditDenial(r.Context(), "unknown", "admin_change")
			}
			writeAPIError(w, 400, "")
			return
		}
		handler(w, r)
	})
}

func (api *API) independentRead(r *http.Request) bool {
	return api.admin != nil && r.Method == "GET" && (r.URL.Path == "/v1/admin/series" || r.URL.Path == "/v1/admin/overview")
}

func (api *API) authorize(r *http.Request, role string) (Identity, int) {
	if role != mtls.RoleCoreWatch && len(r.TLS.PeerCertificates) != 0 {
		if got, _ := mtls.RoleOf(r.TLS.PeerCertificates[0]); got == mtls.RoleCoreWatch {
			return Identity{}, http.StatusForbidden
		}
	}
	switch role {
	case publicCA:
		return Identity{}, 0
	case enrollment:
		if api.reg.Ready(r.Context()) != nil {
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
	opts := x509.VerifyOptions{Roots: rootPool(root), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	if role == collector {
		opts.CurrentTime = api.reg.now()
	}
	if _, err := cert.Verify(opts); err != nil {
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
	if role == mtls.RolePanel && !api.independentRead(r) && api.reg.Ready(r.Context()) != nil {
		return Identity{}, http.StatusServiceUnavailable
	}
	return Identity{}, 0
}
