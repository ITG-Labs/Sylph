package panel

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ITG-Labs/sylph/pkg/mtls"
)

func TestConfirmReplay(t *testing.T) {
	const ip = "192.0.2.1"
	a, clock := newTestAuth(t)
	if _, err := a.Login(bg, "Иван", "secret-1", codeAt(clock), ip); err != nil {
		t.Fatal(err)
	}
	if err := a.Confirm("Иван", codeAt(clock), ip); !errors.Is(err, errBadCredentials) {
		t.Fatalf("sameLoginStepRejected: %v", err)
	}
	clock.add(totpPeriod * time.Second)
	code := codeAt(clock)
	var winners atomic.Int32
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if a.Confirm("Иван", code, ip) == nil {
				winners.Add(1)
			}
		})
	}
	wg.Wait()
	if winners.Load() != 1 {
		t.Fatalf("concurrent winners: %d", winners.Load())
	}
	if _, err := a.Login(bg, "Иван", "secret-1", code, ip); !errors.Is(err, errBadCredentials) {
		t.Fatalf("confirmation reused for login: %v", err)
	}
	t.Run("shared account limit", func(t *testing.T) {
		a, clock := newTestAuth(t)
		for range accountMaxCodeFailures {
			if err := a.Confirm("Иван", "invalid", ip); !errors.Is(err, errBadCredentials) {
				t.Fatal(err)
			}
		}
		if _, err := a.Login(bg, "Иван", "secret-1", codeAt(clock), "192.0.2.2"); !errors.Is(err, errAccountLocked) {
			t.Fatalf("login after failed approvals: %v", err)
		}
		clock.add(loginWindow + time.Second)
		if err := a.Confirm("Иван", codeAt(clock), ip); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("shared IP limit", func(t *testing.T) {
		a, clock := newTestAuth(t)
		for range loginMaxFailures {
			if _, err := a.Login(bg, "Олег", "wrong", codeAt(clock), ip); !errors.Is(err, errBadCredentials) {
				t.Fatal(err)
			}
		}
		if err := a.Confirm("Иван", codeAt(clock), ip); !errors.Is(err, errTooManyAttempts) {
			t.Fatalf("confirmation from blocked IP: %v", err)
		}
		if err := a.Confirm("unknown", codeAt(clock), "192.0.2.2"); !errors.Is(err, errBadCredentials) {
			t.Fatalf("unknown admin: %v", err)
		}
	})
}

func TestMonitorProxyConfig(t *testing.T) {
	setRequired(t)
	for _, invalid := range []string{
		"http://monitor", "https://:9443", "https://user:pass@monitor", "https://monitor/path",
		"https://monitor?token=x", "https://monitor#", "https://monitor:65536", "https://monitor:0",
		"https://monitor:", "https://monitor;echo", "https://monitor/%2F",
	} {
		t.Setenv("SYLPH_MONITOR_URL", invalid)
		if _, err := LoadConfig(); err == nil {
			t.Errorf("accepted %q", invalid)
		}
	}
	for _, valid := range []string{"", "https://monitor.example:9443/", "https://[::1]:9443", "https://192.0.2.1"} {
		t.Setenv("SYLPH_MONITOR_URL", valid)
		cfg, err := LoadConfig()
		if err != nil || cfg.MonitorURL != strings.TrimSuffix(valid, "/") {
			t.Fatalf("monitor URL %q: %+v %v", valid, cfg, err)
		}
	}
	e := newEnv(t)
	h := panelHdr(e.login("Иван", "secret-1"))
	if w := e.do("GET", "/auth/me", "", h); w.Code != 200 || !strings.Contains(w.Body.String(), `"monitor_enabled":false`) {
		t.Fatalf("disabled: %d %s", w.Code, w.Body)
	}
	if w := e.do("POST", "/api/monitor/v1/admin/hosts", `{"name":"host"}`, h); w.Code != 404 {
		t.Fatalf("disabled route: %d", w.Code)
	}
}

const (
	requestID   = "9bd2ae97-9db0-4b54-beaf-72e0400d1db9"
	hostID      = "1b2395dd-4f82-49ae-8ba8-456c50547445"
	adminPath   = "/api/monitor/v1/admin/"
	requestPath = adminPath + "requests/" + requestID
	approvePath = requestPath + "/approve"
	hostPath    = adminPath + "hosts/" + hostID
	monitorName = "monitor.sylph.internal"
)

func TestAdminContracts(t *testing.T) {
	e, _ := monitorEnv(t, monitorName, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Sylph-Actor") != "Иван" {
			t.Error("missing actor")
		}
		if strings.HasSuffix(r.URL.Path, "/export") {
			if r.URL.Query().Get("text") != "private-search" {
				t.Error("missing filter")
			}
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.Header().Set("Content-Disposition", `attachment; filename="logs.jsonl"`)
			w.Header().Set("X-Sylph-Truncated", "true")
			io.WriteString(w, strings.Repeat("{}\n", 10000))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"items":["`+strings.Repeat("x", 32000)+`"],"observed_at":"2026-12-01T10:00:00Z","stale":false,"next_cursor":""}`)
	}))
	h := panelHdr(e.login("Иван", "secret-1"))
	for _, path := range []string{"overview", "hosts", "hosts/" + hostID, "containers", "containers/" + hostID, "services", "certificates", "checks", "incidents", "incidents/" + hostID, "rules", "audit", "series?metric=cpu_percent&cursor=64", "logs?text=private-search", "logs/export?text=private-search"} {
		w := e.do("GET", adminPath+path, "", h)
		if w.Code != 200 || w.Body.Len() < 30000 || strings.Contains(path, "export") && (w.Header().Get("X-Sylph-Truncated") != "true" || w.Header().Get("Content-Disposition") != `attachment; filename="logs.jsonl"`) {
			t.Fatalf("%s: %d %v", path, w.Code, w.Header())
		}
	}
	for _, path := range []string{"series?query=raw", "logs?text=a&text=b", "logs?query=x", "checks?url=private"} {
		if w := e.do("GET", adminPath+path, "", h); w.Code != 400 {
			t.Fatal(path, w.Code)
		}
	}
	if strings.Contains(e.logs.String(), "private-search") {
		t.Fatal("search in logs")
	}
}

func TestAdminContractsLogin(t *testing.T) {
	enabled, _ := monitorEnv(t, monitorName, http.NotFoundHandler())
	for env, flag := range map[*testEnv]string{newEnv(t): "false", enabled: "true"} {
		w := env.do("POST", "/auth/login", `{"name":"Иван","password":"secret-1","code":"`+codeAt(env.clock)+`"}`, map[string]string{"X-Sylph-Panel": "1"})
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"monitor_enabled":`+flag) {
			t.Fatal(w.Code, w.Body)
		}
	}
}

func TestAdminContractsActions(t *testing.T) {
	var calls atomic.Int32
	e, _ := monitorEnv(t, monitorName, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("X-Sylph-Actor") != "Иван" {
			t.Error("spoofed actor")
		}
		if r.Method == "PUT" {
			w.WriteHeader(409)
			return
		}
		if r.Method == "PATCH" || strings.HasSuffix(r.URL.Path, "/checks") {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"id":"`+hostID+`"}`)
			return
		}
		w.WriteHeader(204)
	}))
	h := panelHdr(e.login("Иван", "secret-1"), "X-Sylph-Actor", "other")
	for _, tc := range []struct {
		method, path, body string
		status             int
	}{
		{"PATCH", "hosts/" + hostID, `{"logs_allowed":false}`, 200},
		{"POST", "checks", `{"name":"edge"}`, 200},
		{"PATCH", "checks/" + hostID, `{"revision":1,"enabled":false}`, 200},
		{"DELETE", "checks/" + hostID, `{"revision":2}`, 204},
		{"PUT", "rules", `{"id":"cpu","revision":1}`, 409},
		{"POST", "incidents/" + hostID + "/take", "", 204},
		{"POST", "incidents/" + hostID + "/comments", `{"body":"ok"}`, 204},
		{"POST", "incidents/" + hostID + "/mute", "{}", 204},
		{"POST", "incidents/" + hostID + "/mute", `{"code":"private"}`, 400},
		{"PATCH", "checks/" + hostID, `{"enabled":true,"enabled":false}`, 400},
		{"POST", "checks", `{"actor":"other"}`, 400},
		{"DELETE", "rules", "", 404},
	} {
		w := e.do(tc.method, adminPath+tc.path, tc.body, h)
		if w.Code != tc.status || w.Code == 409 && !strings.Contains(w.Body.String(), `"field":"revision"`) {
			t.Fatal(tc, w.Code, w.Body)
		}
	}
	if calls.Load() != 8 {
		t.Fatal(calls.Load())
	}
}

func monitorEnv(t *testing.T, name string, handler http.Handler) (*testEnv, *httptest.Server) {
	t.Helper()
	ca, err := mtls.NewCA("test", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	issue := func(cn string, usage mtls.LeafUsage, role string) tls.Certificate {
		leaf, err := ca.Issue(cn, usage, role, time.Now(), time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return tls.Certificate{Certificate: [][]byte{leaf.Cert.Raw}, PrivateKey: leaf.Key, Leaf: leaf.Cert}
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca.Cert)
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if role, _ := mtls.RoleOf(r.TLS.PeerCertificates[0]); role != mtls.RolePanel || r.TLS.ServerName != monitorName {
			t.Errorf("unexpected mTLS role or server name: %q %q", role, r.TLS.ServerName)
		}
		handler.ServeHTTP(w, r)
	}))
	upstream.TLS = &tls.Config{
		Certificates: []tls.Certificate{issue(name, mtls.ServerUsage, "")},
		ClientAuth:   tls.RequireAndVerifyClientCert, ClientCAs: roots,
	}
	upstream.EnableHTTP2 = true
	upstream.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, slog.LevelError)
	upstream.StartTLS()
	t.Cleanup(upstream.Close)
	e := newEnv(t)
	logger := slog.New(slog.NewJSONHandler(e.logs, nil))
	core, err := NewCoreProxy(e.srv.URL, e.srv.Client(), logger)
	if err != nil {
		t.Fatal(err)
	}
	s := NewServer(e.auth, core, nil, nil, time.Hour, logger)
	credentials := &tls.Config{
		ServerName: "core.sylph.internal", RootCAs: roots,
		Certificates: []tls.Certificate{issue("panel", mtls.ClientUsage, mtls.RolePanel)},
	}
	if err := s.ConfigureMonitor(upstream.URL, credentials); err != nil {
		t.Fatal(err)
	}
	e.h = s.Handler()
	t.Cleanup(func() {
		if credentials.ServerName != "core.sylph.internal" || len(credentials.NextProtos) != 0 {
			t.Error("Monitor changed Core TLS configuration")
		}
		if coreRequests := len(e.core.calls()); coreRequests != 0 {
			t.Errorf("coreRequests=%d", coreRequests)
		}
	})
	return e, upstream
}

func TestMonitorProxy(t *testing.T) {
	pin := strings.Repeat("AB:", 31) + "CD"
	wrong := strings.Repeat("CD:", 31) + "AB"
	const details = `"id":"` + requestID + `","host_id":"` + hostID + `","expires_at":"2026-12-22T10:00:00Z"`
	const create = `{"name":"edge","location":"Москва","logs_allowed":true}`
	var requests atomic.Int32
	e, upstream := monitorEnv(t, monitorName, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if actors := r.Header.Values("X-Sylph-Actor"); len(actors) != 1 || actors[0] != "Иван" {
			t.Errorf("forwardedActor=%q", actors)
		}
		for _, k := range []string{"Cookie", "Authorization", "X-Forwarded-Host", "X-Sylph-Panel", "X-Sylph-Operator", "X-Sylph-TOTP", "X-Request-Id"} {
			if r.Header.Get(k) != "" {
				t.Errorf("forwarded %s", k)
			}
		}
		body, _ := io.ReadAll(r.Body)
		if r.URL.RawQuery != "" || r.Header.Get("Content-Type") != "application/json" {
			t.Error("unexpected query or content type")
		}
		w.Header().Set("Set-Cookie", "bad=1")
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/admin/hosts", "POST /v1/admin/hosts/" + hostID + "/enroll":
			if r.URL.Path == "/v1/admin/hosts" {
				var fields map[string]any
				if json.Unmarshal(body, &fields) != nil || len(fields) != 3 || fields["name"] != "edge" || fields["location"] != "Москва" || fields["logs_allowed"] != true {
					t.Error("incorrect host payload")
				}
			} else if len(body) != 0 {
				t.Error("unexpected enrollment body")
			}
			w.WriteHeader(201)
			io.WriteString(w, `{`+details+`,"status":"pending","token":"one-time-token","server_name":"monitor.sylph.internal","root_fingerprint":"`+pin+`","monitor_url":"https://bad"}`)
		case "GET /v1/admin/requests/" + requestID:
			io.WriteString(w, `{`+details+`,"status":"claimed","fingerprint":"`+pin+`","token":"hidden","secret":"hidden"}`)
		case "POST /v1/admin/requests/" + requestID + "/approve":
			var fields map[string]string
			if json.Unmarshal(body, &fields) != nil || len(fields) != 1 || fields["code"] != "" {
				t.Error("approval forwarded fields besides fingerprint")
			}
			switch fields["fingerprint"] {
			case wrong:
				w.WriteHeader(409)
				io.WriteString(w, `{"code":"conflict","message":"Conflict","field":"fingerprint"}`)
			case pin:
				w.WriteHeader(204)
			default:
				t.Error("wrong approval payload")
			}
		case "POST /v1/admin/requests/" + requestID + "/reject", "POST /v1/admin/hosts/" + hostID + "/revoke":
			if len(body) != 0 {
				t.Error("unexpected action body")
			}
			w.WriteHeader(204)
		default:
			t.Errorf("unexpected upstream route: %s %s", r.Method, r.URL.Path)
		}
	}))
	sid := e.login("Иван", "secret-1")
	h := panelHdr(sid, "X-Sylph-Actor", "Олег", "Authorization", "Bearer private", "X-Sylph-TOTP", "private",
		"X-Sylph-Operator", "Олег", "X-Forwarded-Host", "bad", "X-Request-Id", "browser")
	do := func(method, path, body string, headers map[string]string, status int) string {
		t.Helper()
		w := e.do(method, path, body, headers)
		if w.Code != status || w.Header().Get("Set-Cookie") != "" || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("X-Frame-Options") != "DENY" {
			t.Fatalf("%s %s: want %d, got %d %s %v", method, path, status, w.Code, w.Body, w.Header())
		}
		return w.Body.String()
	}
	approve := func(fingerprint string) string {
		return `{"fingerprint":"` + fingerprint + `","code":"` + codeAt(e.clock) + `"}`
	}
	do("POST", approvePath, approve(pin), panelHdr(sid, "Origin", "https://other.example"), 403)
	do("GET", requestPath, "", panelHdr(sid, "Sec-Fetch-Site", "cross-site"), 403)
	do("GET", requestPath, "", nil, 401)
	do("POST", approvePath, approve(pin), panelHdr("invalid"), 401)
	do("POST", approvePath, approve(pin), h, 403)
	e.clock.add(totpPeriod * time.Second)
	for _, tc := range []struct{ method, path string }{
		{"GET", approvePath}, {"HEAD", requestPath}, {"DELETE", hostPath + "/revoke"},
		{"POST", "/api/monitor/v1/collector/renew"}, {"POST", "/api/monitor/v1/enroll/claim"},
		{"GET", "/api/monitor/v1/watch/status"}, {"GET", "/api/mon%69tor/v1/admin/requests/" + requestID},
		{"GET", adminPath + "requests%2F" + requestID}, {"GET", adminPath + "requests/123"},
		{"GET", requestPath + "/"}, {"GET", adminPath + "../admin/requests/" + requestID},
	} {
		do(tc.method, tc.path, "", h, 404)
	}
	do("GET", requestPath+"?code=private", "", h, 400)
	do("POST", adminPath+"hosts", `{"name":"edge","code":"private"}`, h, 400)
	do("POST", adminPath+"hosts", `{"name":"edge","location":null}`, h, 400)
	do("POST", adminPath+"hosts", `{"name":"edge","logs_allowed":"private"}`, h, 400)
	do("POST", requestPath+"/reject", `{"code":"private"}`, h, 400)
	do("GET", requestPath, `{"code":"private"}`, h, 400)
	do("POST", approvePath, strings.Repeat("a", (16<<10)+1), h, 413)
	for _, body := range []string{
		approve("private"), approve(pin) + "{}", "null", `{"fingerprint":"` + pin + `"}`,
		`{"actor":"Олег",` + approve(pin)[1:], `{"fingerprint":"` + wrong + `",` + approve(pin)[1:],
	} {
		do("POST", approvePath, body, h, 400)
	}
	if requests.Load() != 0 {
		t.Fatal("blocked request reached Monitor")
	}
	for _, tc := range []struct{ path, body string }{{adminPath + "hosts", create}, {hostPath + "/enroll", "{}"}} {
		reply := do("POST", tc.path, tc.body, h, 201)
		var data map[string]string
		if json.Unmarshal([]byte(reply), &data) != nil || data["monitor_url"] != upstream.URL || data["server_name"] != monitorName || data["token"] != "one-time-token" || data["root_fingerprint"] != pin || data["id"] != requestID || data["host_id"] != hostID {
			t.Fatal("registration reply missing installation details")
		}
	}
	if reply := do("GET", requestPath, "", h, 200); strings.Contains(reply, "hidden") || !strings.Contains(reply, pin) {
		t.Fatal("incorrect request details")
	}
	if reply := do("POST", approvePath, approve(wrong), h, 409); !strings.Contains(reply, `"field":"fingerprint"`) {
		t.Fatalf("wrongFingerprintRejected: %s", reply)
	}
	do("POST", approvePath, approve(pin), h, 403)
	e.clock.add(totpPeriod * time.Second)
	do("POST", approvePath, approve(pin), h, 204)
	do("POST", adminPath+"requests/"+hostID+"/approve", approve(pin), h, 403)
	do("POST", requestPath+"/reject", "{}", h, 204)
	do("POST", hostPath+"/revoke", "", h, 204)
	if requests.Load() != 7 {
		t.Fatalf("Monitor calls: %d", requests.Load())
	}
	for _, secret := range []string{sid, "one-time-token", "private", pin, codeAt(e.clock)} {
		if strings.Contains(e.logs.String(), secret) {
			t.Error("secret in logs")
		}
	}
}

func TestMonitorProxyUnavailable(t *testing.T) {
	var calls atomic.Int32
	var status atomic.Int32
	e, upstream := monitorEnv(t, monitorName, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Location", "/redirect")
		w.Header().Set("Set-Cookie", sessionCookie+"=; Max-Age=0")
		w.WriteHeader(int(status.Load()))
		io.WriteString(w, `{"code":"unauthorized","message":"sensitive"}`)
	}))
	h := panelHdr(e.login("Иван", "secret-1"))
	for _, tc := range []struct{ from, want int }{{200, 502}, {307, 502}, {401, 502}, {403, 502}, {410, 410}, {429, 429}, {500, 502}, {503, 503}} {
		status.Store(int32(tc.from))
		before := calls.Load()
		w := e.do("GET", requestPath, "", h)
		if calls.Load() != before+1 || w.Code != tc.want || w.Header().Get("Location") != "" || w.Header().Get("Set-Cookie") != "" || strings.Contains(w.Body.String()+e.logs.String(), "sensitive") {
			t.Fatalf("upstream %d: %d %v %s", tc.from, w.Code, w.Header(), w.Body)
		}
	}
	upstream.Close()
	if w := e.do("GET", requestPath, "", h); w.Code != 502 {
		t.Fatalf("offline Monitor: %d", w.Code)
	}
	if w := e.do("GET", "/auth/me", "", h); w.Code != 200 || !strings.Contains(w.Body.String(), `"monitor_enabled":true`) {
		t.Fatalf("session after outage: %d %s", w.Code, w.Body)
	}
	bad, _ := monitorEnv(t, "core.sylph.internal", http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("accepted a Core certificate for Monitor")
	}))
	if w := bad.do("GET", requestPath, "", panelHdr(bad.login("Иван", "secret-1"))); w.Code != 502 {
		t.Fatalf("wrong server name: %d", w.Code)
	}
}
