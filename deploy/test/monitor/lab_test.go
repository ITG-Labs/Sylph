package acceptance

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ITG-Labs/sylph/pkg/mtls"
	"github.com/ITG-Labs/sylph/pkg/telemetry"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func wait(t *testing.T, what string, timeout time.Duration, ok func() bool) {
	t.Helper()
	end := time.Now().Add(timeout)
	for !ok() {
		if time.Now().After(end) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(150 * time.Millisecond)
	}
}

type lab struct {
	t                                       *testing.T
	bin, dir, project, pin                  string
	core, state, health, watch, monitor, tg string
	stores                                  map[string]string
	procs                                   map[string]*exec.Cmd
	keys                                    map[string]tls.Certificate
	roots                                   *x509.CertPool
	admin                                   *http.Client
	polls, active                           atomic.Int32
	escalate                                atomic.Bool
	legacyChanged                           atomic.Bool
	mu                                      sync.Mutex
	messages                                []message
}

type message struct {
	Chat int    `json:"chat_id"`
	Text string `json:"text"`
	at   time.Time
}

func newLab(t *testing.T) *lab {
	t.Helper()
	bin, project := os.Getenv("LAB_DIR"), os.Getenv("LAB_PROJECT")
	if bin == "" && project == "" {
		t.Skip("requires make test-monitor or make test-monitor-load")
	}
	marker, err := os.ReadFile(filepath.Join(bin, "project"))
	if err != nil || string(marker) != project || !regexp.MustCompile(`^sylph-monitor-[a-f0-9]{24}$`).MatchString(project) || !strings.HasPrefix(filepath.Base(bin), project+".") {
		t.Fatal("invalid disposable project")
	}
	dir, err := os.MkdirTemp(bin, "case-")
	check(t, err)
	l := &lab{t: t, dir: dir, bin: bin, project: project, procs: map[string]*exec.Cmd{}, keys: map[string]tls.Certificate{}, roots: x509.NewCertPool(), stores: map[string]string{}}
	for _, s := range []string{"postgres", "vm", "vl"} {
		l.source(s, false)
	}
	l.certificates()
	l.admin = &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{TLSClientConfig: l.clientTLS("panel", "monitor")}}
	t.Cleanup(l.admin.CloseIdleConnections)
	stub := httptest.NewServer(http.HandlerFunc(l.telegram))
	t.Cleanup(stub.Close)
	l.tg = stub.URL
	allocate := func() string {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		check(t, err)
		defer ln.Close()
		return ln.Addr().String()
	}
	l.core = "https://" + allocate()
	l.monitor = "https://" + allocate()
	l.health = allocate()
	l.state, l.watch = l.core, l.monitor
	t.Cleanup(func() {
		for role := range l.procs {
			l.stop(role)
		}
	})
	return l
}

func (l *lab) compose(reserve string, args ...string) string {
	l.t.Helper()
	cmd := exec.CommandContext(l.t.Context(), "docker", append([]string{"compose", "-p", l.project, "-f", "compose.yml"}, args...)...)
	if reserve != "" {
		cmd.Env = append(os.Environ(), "LAB_"+strings.ToUpper(reserve)+"_RESERVE=8TiB")
	}
	out, err := cmd.Output()
	if err != nil {
		l.t.Fatalf("compose %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

var localHTTP = &http.Client{Timeout: 4 * time.Second, Transport: &http.Transport{}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func get(c *http.Client, url string) (int, []byte) {
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return 0, nil
	}
	req.Header.Set("X-Sylph-Actor", "lab")
	resp, err := c.Do(req)
	if err != nil {
		return 0, nil
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, nil
	}
	return resp.StatusCode, data
}

func (l *lab) source(s string, full bool) {
	l.t.Helper()
	port := map[string]string{"postgres": "5432", "vm": "8428", "vl": "9428"}[s]
	if l.compose("", "ps", "-q", s) == "" {
		l.t.Fatalf("missing required source %s", s)
	}
	addr := l.compose("", "port", s, port)
	if !regexp.MustCompile(`^127\.0\.0\.1:\d+$`).MatchString(addr) {
		l.t.Fatalf("unsafe binding for %s", s)
	}
	if s == "postgres" {
		l.stores[s] = "postgres://sylph:" + os.Getenv("LAB_PASSWORD") + "@" + addr + "/postgres?sslmode=disable"
		return
	}
	l.stores[s] = "http://" + addr
	wait(l.t, s+" read-only flag", 45*time.Second, func() bool {
		status, data := get(localHTTP, l.stores[s]+"/metrics")
		v := "0"
		if full {
			v = "1"
		}
		return status == 200 && regexp.MustCompile(`(?m)^`+s+`_storage_is_read_only.* `+v+`$`).Match(data)
	})
}

func (l *lab) certificates() {
	t := l.t
	now := time.Now()
	ca, err := mtls.NewCA("test", now)
	check(t, err)
	l.roots.AddCert(ca.Cert)
	l.pin, err = telemetry.Fingerprint(ca.Cert.PublicKey)
	check(t, err)
	check(t, os.WriteFile(l.dir+"/ca.pem", mtls.EncodeCertPEM(ca.Cert), 0600))
	check(t, os.WriteFile(l.dir+"/revoked.json", []byte(`{"serials":[]}`), 0600))
	for _, id := range []string{"core", "server", "panel", "core-watch", "monitor"} {
		name, role, usage := id, id, mtls.ClientUsage
		if id == "core" || id == "server" {
			usage, role = mtls.ServerUsage, ""
			if id == "server" {
				name = "monitor"
			}
			name += ".sylph.internal"
		}
		leaf, err := ca.Issue(name, usage, role, now, 90*24*time.Hour)
		check(t, err)
		cert := mtls.EncodeCertPEM(leaf.Cert)
		key, err := mtls.EncodeKeyPEM(leaf.Key)
		check(t, err)
		l.keys[id], err = tls.X509KeyPair(cert, key)
		check(t, err)
		path := l.dir + "/" + id
		check(t, os.Mkdir(path, 0700))
		check(t, os.WriteFile(path+"/cert.pem", cert, 0600))
		check(t, os.WriteFile(path+"/key.pem", key, 0600))
	}
}

func (l *lab) clientTLS(role, server string) *tls.Config {
	return &tls.Config{RootCAs: l.roots, ServerName: server + ".sylph.internal", Certificates: []tls.Certificate{l.keys[role]}}
}

func (l *lab) serveTLS(server string, h http.Handler) string {
	s := httptest.NewUnstartedServer(h)
	s.TLS = &tls.Config{ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: l.roots, Certificates: []tls.Certificate{l.keys[server]}}
	s.StartTLS()
	l.t.Cleanup(s.Close)
	return s.URL
}

func (l *lab) telegram(w http.ResponseWriter, r *http.Request) {
	switch r.Method + " " + r.URL.Path {
	case "GET /botlab/getUpdates":
		if l.active.Add(1) != 1 {
			l.t.Error("multiple pollers")
		}
		defer l.active.Add(-1)
		l.polls.Add(1)
		select {
		case <-r.Context().Done():
			return
		case <-time.After(time.Second):
		}
		fmt.Fprint(w, `{"ok":true,"result":[]}`)
	case "POST /botlab/sendMessage", "POST /botwatch/sendMessage":
		var m message
		if json.NewDecoder(r.Body).Decode(&m) != nil || m.Text == "" || (m.Chat != 17 && m.Chat != 23) {
			l.t.Error("invalid delivery")
			w.WriteHeader(400)
			return
		}
		l.mu.Lock()
		m.at = time.Now()
		l.messages = append(l.messages, m)
		l.mu.Unlock()
		fmt.Fprint(w, `{"ok":true,"result":{}}`)
	default:
		l.t.Error("unexpected Telegram request")
		w.WriteHeader(404)
	}
}

func (l *lab) once(text string) {
	l.t.Helper()
	l.delivered(text, 35*time.Second)
}

func (l *lab) delivered(text string, timeout time.Duration) {
	l.t.Helper()
	l.deliveredSince(text, timeout, time.Time{})
}

func (l *lab) deliveredSince(text string, timeout time.Duration, since time.Time) {
	l.t.Helper()
	wait(l.t, "delivery: "+text, timeout, func() bool {
		l.mu.Lock()
		defer l.mu.Unlock()
		count := map[int]int{}
		for _, m := range l.messages {
			if !m.at.Before(since) && strings.Contains(m.Text, text) {
				count[m.Chat]++
				if count[m.Chat] > 1 {
					l.t.Fatalf("repeat notification: %s", text)
				}
			}
		}
		return count[17] == 1 && count[23] == 1
	})
}

func (l *lab) start(role string, env ...string) {
	l.t.Helper()
	if l.procs[role] != nil {
		l.t.Fatal("duplicate " + role)
	}
	cmd := exec.Command(l.bin + "/" + role)
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	cmd.Dir = l.dir
	cmd.Env = append(env, "SYLPH_TLS_CERT="+role+"/cert.pem", "SYLPH_TLS_KEY="+role+"/key.pem", "SYLPH_CA_CERT=ca.pem")
	check(l.t, cmd.Start())
	l.procs[role] = cmd
}

func (l *lab) stop(role string) {
	l.t.Helper()
	cmd := l.procs[role]
	delete(l.procs, role)
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		l.t.Error(role, err)
	}
	if err := cmd.Wait(); err != nil {
		l.t.Error(role, err)
	}
}

func (l *lab) startCore() {
	l.start("core", "SYLPH_DB_URL="+l.stores["postgres"], "SYLPH_CLIENT_CA=ca.pem", "SYLPH_GEO_DIR=geo",
		"SYLPH_LISTEN="+strings.TrimPrefix(l.core, "https://"), "SYLPH_HEALTH_LISTEN="+l.health,
		"SYLPH_WATCH_ENABLED=true", "SYLPH_WATCH_URL="+l.watch, "SYLPH_WATCH_TLS_CERT=core-watch/cert.pem", "SYLPH_WATCH_TLS_KEY=core-watch/key.pem",
		"SYLPH_WATCH_TELEGRAM_API="+l.tg, "SYLPH_WATCH_BOT_TOKEN=watch", "SYLPH_WATCH_CHAT_IDS=17,23")
	wait(l.t, "Core", 60*time.Second, func() bool { status, _ := get(localHTTP, "http://"+l.health+"/health"); return status == 200 })
}

func (l *lab) launchMonitor(extra ...string) {
	before := l.polls.Load()
	l.start("monitor", append(extra, "SYLPH_CORE_URL="+l.state, "SYLPH_TELEGRAM_API="+l.tg, "SYLPH_MONITOR_BOT_TOKEN=lab", "SYLPH_MONITOR_CHAT_IDS=17,23", "SYLPH_MONITOR_STATE_PATH=state.json")...)
	wait(l.t, "getUpdates", 30*time.Second, func() bool { return l.polls.Load() > before })
}

func (l *lab) startMonitor() {
	l.launchExtendedMonitor()
	l.awaitRegistry()
}

func (l *lab) launchExtendedMonitor() {
	l.launchMonitor("SYLPH_MONITOR_EXTENDED=true", "SYLPH_MONITOR_LISTEN="+strings.TrimPrefix(l.monitor, "https://"),
		"SYLPH_MONITOR_REGISTRY_DIR="+l.dir+"/registry", "SYLPH_MONITOR_METRICS_URL="+l.stores["vm"], "SYLPH_MONITOR_LOGS_URL="+l.stores["vl"], "SYLPH_MONITOR_INTERVAL=10s")
}

func (l *lab) awaitRegistry() {
	wait(l.t, "Monitor", 60*time.Second, func() bool { status, _ := get(l.admin, l.monitor+"/v1/admin/hosts"); return status == 200 })
}

func (l *lab) awaitSnapshot() {
	wait(l.t, "Core snapshot", 30*time.Second, func() bool {
		var view struct {
			At    *time.Time `json:"core_observed_at"`
			Stale bool
		}
		l.api("GET", "overview", nil, 200, &view)
		return view.At != nil && !view.Stale
	})
}

func (l *lab) offline(command, path string) {
	cmd := exec.CommandContext(l.t.Context(), l.bin+"/monitor", command, "-dir", l.dir+"/registry", l.dir+"/"+path)
	cmd.Env = []string{}
	check(l.t, cmd.Run())
}

func (l *lab) legacySource() *atomic.Int32 {
	var calls atomic.Int32
	l.state = l.serveTLS("core", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/services/heartbeat" {
			fmt.Fprint(w, `{"ok":true}`)
			return
		}
		if r.URL.Path != "/v1/monitor/state" {
			w.WriteHeader(404)
			return
		}
		level, name := 1, "upgrade-alert"
		if l.escalate.Load() {
			level, name = 2, "escalated-alert"
		}
		calls.Add(1)
		if l.legacyChanged.Load() {
			fmt.Fprintf(w, `{"generated_at":%q,"problems":[{"key":"node:8:down","category":"node","level":2,"text":"legacy-new"}]}`, time.Now().UTC().Format(time.RFC3339Nano))
			return
		}
		fmt.Fprintf(w, `{"generated_at":%q,"problems":[{"key":"node:5:down","category":"node","level":%d,"text":%q}]}`, time.Now().UTC().Format(time.RFC3339Nano), level, name)
	}))
	return &calls
}

func (l *lab) api(method, path string, body any, want int, out any) {
	l.t.Helper()
	var data []byte
	var err error
	if body != nil {
		data, err = json.Marshal(body)
		check(l.t, err)
	}
	req, err := http.NewRequestWithContext(l.t.Context(), method, l.monitor+"/v1/admin/"+path, bytes.NewReader(data))
	check(l.t, err)
	req.Header.Set("X-Sylph-Actor", "lab")
	req.Header.Set("Content-Type", "application/json")
	resp, err := l.admin.Do(req)
	check(l.t, err)
	defer resp.Body.Close()
	if resp.StatusCode != want {
		l.t.Fatalf("%s %s: got %d want %d", method, path, resp.StatusCode, want)
	}
	if out != nil {
		check(l.t, json.NewDecoder(resp.Body).Decode(out))
	}
}
