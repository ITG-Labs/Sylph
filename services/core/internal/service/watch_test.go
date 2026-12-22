package service

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ITG-Labs/sylph/pkg/mtls"
	"github.com/ITG-Labs/sylph/pkg/telemetry"
	"github.com/ITG-Labs/sylph/services/core/internal/store"
)

func TestWatchTimeline(t *testing.T) {
	s := setupService(t)
	ctx := t.Context()
	start := time.Now().UTC().Truncate(time.Second)
	at := func(sec int) time.Time { return start.Add(time.Duration(sec) * time.Second) }
	exec(t, s, `INSERT INTO services(cert_cn,role,last_seen) VALUES ('target','monitor',$1),('other','monitor',$2),('wrong','bot',$2)`, start, at(170))
	tick := func(cn string, sec int, api bool, rev int64, enabled bool, threshold, want int) {
		t.Helper()
		var status *telemetry.WatchStatus
		if api {
			status = &telemetry.WatchStatus{At: at(sec), Healthy: true, Revision: rev, Enabled: enabled, ThresholdSec: threshold}
		}
		if err := s.observeWatch(ctx, WatchConfig{MonitorCN: cn}, at(sec), status); err != nil {
			t.Fatal(err)
		}
		var level int
		if err := poolOf(s).QueryRow(ctx, `SELECT level FROM monitor_watch WHERE cert_cn=$1`, cn).Scan(&level); err != nil || level != want {
			t.Fatalf("%s at %ds: level=%d, want %d, %v", cn, sec, level, want, err)
		}
	}
	for _, cn := range []string{"target", "wrong", "unknown"} {
		tick(cn, 0, false, 0, false, 0, 0)
		tick(cn, 179, false, 0, false, 0, 0)
		tick(cn, 180, false, 0, false, 0, 2)
	}
	tick("late", 0, true, 4, true, 180, 0)
	tick("late", 90, true, 3, false, 30, 0)
	tick("late", 120, false, 0, false, 0, 0)
	if err := s.RecordActivity(ctx, "late", "monitor", at(180)); err != nil {
		t.Fatal(err)
	}
	tick("late", 180, false, 0, false, 0, 1)
	tick("late", 299, false, 0, false, 0, 1)
	tick("late", 300, false, 0, false, 0, 2)
	tick("late", 330, true, 4, true, 180, 2)
	exec(t, s, `INSERT INTO services(cert_cn,role,last_seen) VALUES('late','monitor',$1)`, at(350))
	tick("late", 360, true, 4, true, 180, 0)
	tick("late", 390, true, 4, true, 180, 0)
	events, err := s.store.WatchEvents(ctx, "late", 0)
	if err != nil || len(events) != 3 || events[0].State != "warning" || events[0].Source != "heartbeat" || events[1].State != "critical" || events[1].Source != "both" || events[2].State != "recovered" {
		t.Fatalf("transitions: %+v, %v", events, err)
	}
	tick("other", 170, true, 5, true, 60, 0)
	tick("other", 200, false, 0, false, 0, 0)
	exec(t, s, `UPDATE services SET last_seen=$1 WHERE cert_cn='other'`, at(250))
	tick("other", 260, false, 0, false, 0, 1)
	tick("other", 290, true, 6, false, 60, 0)
	tick("other", 320, true, 5, true, 60, 0)
	tick("other", 350, true, 6, true, 60, 0)
	tick("other", 900, false, 0, false, 0, 0)
	events, err = s.store.WatchEvents(ctx, "other", 0)
	if err != nil || len(events) != 2 || events[0].Source != "api" || events[1].State != "disabled" {
		t.Fatalf("disabled: %+v, %v", events, err)
	}
}

func watchTLS(t *testing.T, handler http.Handler) WatchConfig {
	t.Helper()
	now := time.Now()
	ca, err := mtls.NewCA("test", now)
	if err != nil {
		t.Fatal(err)
	}
	server, err := ca.Issue("monitor.sylph.internal", mtls.ServerUsage, "", now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	client, err := ca.Issue("core-watch", mtls.ClientUsage, "core-watch", now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cfg := WatchConfig{ServerName: "monitor.sylph.internal", MonitorCN: "observer", CertPath: filepath.Join(dir, "cert"), KeyPath: filepath.Join(dir, "key"), CAPath: filepath.Join(dir, "ca")}
	key, err := mtls.EncodeKeyPEM(client.Key)
	if err != nil {
		t.Fatal(err)
	}
	for path, data := range map[string][]byte{cfg.CertPath: mtls.EncodeCertPEM(client.Cert), cfg.KeyPath: key, cfg.CAPath: mtls.EncodeCertPEM(ca.Cert)} {
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	ts := httptest.NewUnstartedServer(handler)
	ts.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{server.Cert.Raw}, PrivateKey: server.Key}}, ClientAuth: tls.RequireAnyClientCert}
	ts.StartTLS()
	t.Cleanup(ts.Close)
	cfg.URL = ts.URL
	return cfg
}

func TestWatchReplay(t *testing.T) {
	s := setupService(t)
	ctx := t.Context()
	start := time.Now().UTC().Truncate(time.Second)
	var mu sync.Mutex
	observed := start
	reply := `{"healthy":true,"threshold_sec":60,"enabled":true,"revision":7}`
	cfg := watchTLS(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cert := r.TLS.PeerCertificates[0]
		if role, ok := mtls.RoleOf(cert); !ok || role != "core-watch" || cert.Subject.CommonName != "core-watch" || r.Method != "GET" || r.URL.RequestURI() != "/v1/watch/status" {
			t.Error("unexpected watch identity or request")
		}
		mu.Lock()
		defer mu.Unlock()
		fmt.Fprintf(w, `{"at":%q,%s`, observed.Format(time.RFC3339), reply[1:])
	}))
	calls := map[int64][]string{}
	getUpdatesCalls := 0
	tg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if strings.Contains(r.URL.Path, "getUpdates") {
			getUpdatesCalls++
		}
		var body struct {
			Chat int64  `json:"chat_id"`
			Text string `json:"text"`
		}
		if r.Method != "POST" || r.URL.RequestURI() != "/botfake/sendMessage" || json.NewDecoder(r.Body).Decode(&body) != nil || !strings.Contains(body.Text, "Core") || !strings.Contains(body.Text, "Monitor") {
			t.Error("unexpected Telegram request", r.URL.Path, body)
		}
		calls[body.Chat] = append(calls[body.Chat], body.Text)
		if body.Chat == 22 && len(calls[22]) == 1 {
			fmt.Fprint(w, `{"ok":false}`)
			return
		}
		fmt.Fprint(w, `{"ok":true}`)
	}))
	defer tg.Close()
	cfg.Token, cfg.ChatIDs = "fake", []int64{11, 22, 11}
	tick := func(sec int, fail bool) {
		t.Helper()
		restarted := NewService(s.store, s.log)
		w, err := restarted.newWatcher(cfg, tg.URL)
		if err != nil {
			t.Fatal(err)
		}
		defer w.client.CloseIdleConnections()
		defer w.telegram.CloseIdleConnections()
		mu.Lock()
		observed = start.Add(time.Duration(sec) * time.Second)
		mu.Unlock()
		if err = w.tick(ctx, start.Add(time.Duration(sec)*time.Second)); (err != nil) != fail {
			t.Fatalf("%ds tick error: %v", sec, err)
		}
	}
	tick(0, false)
	tick(60, true)
	mu.Lock()
	reply = `{"healthy":true,"threshold_sec":60,"revision":8}`
	mu.Unlock()
	tick(90, false)
	tick(150, false)
	exec(t, s, `INSERT INTO services(cert_cn,role,last_seen) VALUES('observer','monitor',$1)`, start.Add(179*time.Second))
	mu.Lock()
	reply = `{"healthy":true,"threshold_sec":60,"enabled":true,"revision":7}`
	mu.Unlock()
	tick(180, false)
	tick(210, false)
	mu.Lock()
	defer mu.Unlock()
	if getUpdatesCalls != 0 || len(calls) != 2 || len(calls[11]) != 3 || len(calls[22]) != 4 || calls[22][0] != calls[22][1] || !strings.Contains(calls[11][0], "heartbeat") || !strings.Contains(calls[11][1], "API") || !strings.Contains(calls[11][2], "восстанов") {
		t.Fatalf("updates=%d, deliveries=%+v", getUpdatesCalls, calls)
	}
}

func TestWatchTimelineConfig(t *testing.T) {
	s := setupService(t)
	cfg := watchTLS(t, http.NotFoundHandler())
	for _, change := range []func(*WatchConfig){
		func(c *WatchConfig) { c.URL = "http://monitor" },
		func(c *WatchConfig) { c.MonitorCN = "" },
		func(c *WatchConfig) { c.Token = "fake" },
		func(c *WatchConfig) { c.ChatIDs = []int64{1} },
		func(c *WatchConfig) { c.CertPath = c.CAPath },
	} {
		bad := cfg
		change(&bad)
		if _, err := s.newWatcher(bad, ""); err == nil {
			t.Fatal("accepted invalid watch config")
		}
	}
	if _, err := s.newWatcher(cfg, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.newWatcher(cfg, "http://not-loopback.invalid"); err == nil {
		t.Fatal("remote override accepted")
	}
}

func TestWatchReplayDisable(t *testing.T) {
	s := setupService(t)
	ctx := t.Context()
	start := time.Now().UTC().Truncate(time.Second)
	cfg := WatchConfig{MonitorCN: "observer", ChatIDs: []int64{11, 22}}
	for _, sec := range []int{0, 180} {
		if err := s.observeWatch(ctx, cfg, start.Add(time.Duration(sec)*time.Second), nil); err != nil {
			t.Fatal(err)
		}
	}
	event, err := s.store.ClaimWatch(ctx, cfg.MonitorCN, 11)
	if err != nil || event == nil || event.State != "critical" {
		t.Fatalf("first claim: %+v, %v", event, err)
	}
	if other, err := s.store.ClaimWatch(ctx, cfg.MonitorCN, 11); err != nil || other != nil {
		t.Fatalf("duplicate claim: %+v, %v", other, err)
	}
	if err := s.store.FinishWatch(ctx, event.ID, 11, false); err != nil {
		t.Fatal(err)
	}
	cfg.ChatIDs = []int64{22}
	if err := s.observeWatch(ctx, cfg, start.Add(210*time.Second), nil); err != nil {
		t.Fatal(err)
	}
	if removed, err := s.store.ClaimWatch(ctx, cfg.MonitorCN, 11); err != nil || removed != nil {
		t.Fatalf("removed recipient: %+v, %v", removed, err)
	}
	at := start.Add(240 * time.Second)
	if err := s.observeWatch(ctx, cfg, at, &telemetry.WatchStatus{At: at, Healthy: true, ThresholdSec: 180, Revision: 3, Enabled: false}); err != nil {
		t.Fatal(err)
	}
	if disabled, err := s.store.ClaimWatch(ctx, cfg.MonitorCN, 22); err != nil || disabled != nil {
		t.Fatalf("disabled: %+v, %v", disabled, err)
	}
}

func TestWatchTimelineRun(t *testing.T) {
	store.SerialTest(t)
	s := setupService(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	called := make(chan struct{}, 1)
	cfg := watchTLS(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called <- struct{}{}
		cancel()
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Setenv("SYLPH_WATCH_TELEGRAM_API", "http://127.0.0.1:1")
	if err := s.RunWatch(ctx, cfg); err != nil || len(called) != 1 || ctx.Err() != context.Canceled {
		t.Fatalf("startup and shutdown: %v, %v", err, ctx.Err())
	}
}
