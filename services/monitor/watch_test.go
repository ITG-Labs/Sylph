package monitor

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ITG-Labs/sylph/pkg/apiclient"
	"github.com/ITG-Labs/sylph/pkg/mtls"
	"github.com/ITG-Labs/sylph/pkg/telemetry"
)

func TestWatchTimelineStatus(t *testing.T) {
	e, _, now := incidentFixture(t)
	ca, err := mtls.NewCA("test", *now)
	recoveryOK(t, err)
	api, err := NewAPI(e.reg, testBundle(t, ca, *now))
	recoveryOK(t, err)
	h := api.Handler()
	get := func(cn, role string, want int) telemetry.WatchStatus {
		t.Helper()
		r := httptest.NewRequest("GET", "https://monitor/v1/watch/status", nil)
		leaf := testLeaf(t, ca, cn, role, "", x509.ExtKeyUsageClientAuth, *now)
		r.TLS.PeerCertificates = []*x509.Certificate{leaf.Cert}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s/%s: %d %s", cn, role, w.Code, w.Body)
		}
		var status telemetry.WatchStatus
		if want == 200 {
			var fields map[string]any
			recoveryOK(t, json.Unmarshal(w.Body.Bytes(), &fields))
			recoveryOK(t, json.Unmarshal(w.Body.Bytes(), &status))
			if len(fields) != 5 || status.At != *now || !status.Healthy {
				t.Fatalf("watch payload: %s", w.Body)
			}
		}
		return status
	}
	get("core", "core-watch", 403)
	get("core-watch", "panel", 403)
	watch := testLeaf(t, ca, "core-watch", "core-watch", "", x509.ExtKeyUsageClientAuth, *now)
	for _, route := range []struct{ method, path string }{
		{"GET", "/v1/ca"}, {"GET", "/v1/admin/hosts"}, {"POST", "/v1/enroll/claim"}, {"POST", "/v1/enroll/poll"}, {"POST", "/v1/collector/metrics"},
	} {
		r := httptest.NewRequest(route.method, "https://monitor"+route.path, nil)
		r.TLS.PeerCertificates = []*x509.Certificate{watch.Cert}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 403 {
			t.Errorf("core-watch %s: %d", route.path, w.Code)
		}
	}
	st := get("core-watch", "core-watch", 200)
	if !st.Enabled || st.ThresholdSec != 180 || st.Revision != 1 {
		t.Fatal(st)
	}
	rule := WatchRule{Enabled: false, ThresholdSec: 90, Revision: 1}
	recoveryOK(t, e.SetWatchRule(t.Context(), "admin", rule))
	if err := e.SetWatchRule(t.Context(), "admin", rule); !errors.Is(err, errMismatch) {
		t.Fatalf("stale rule: %v", err)
	}
	st = get("core-watch", "core-watch", 200)
	if st.Enabled || st.ThresholdSec != 90 || st.Revision != 2 {
		t.Fatal(st)
	}
	db := filepath.Join(e.reg.dir, "registry.db")
	recoveryOK(t, os.Rename(db, db+".offline"))
	get("core-watch", "core-watch", 503)
	recoveryOK(t, os.Rename(db+".offline", db))
	e.reg.Close()
	reg := testRegistry(t, e.reg.dir)
	got, err := NewEngine(reg, nil, Config{}).WatchRule(t.Context())
	recoveryOK(t, err)
	if got.Enabled || got.ThresholdSec != 90 || got.Revision != 2 {
		t.Fatal(got)
	}
}

func TestWatchReplay(t *testing.T) {
	e, msg, now := incidentFixture(t)
	ctx := t.Context()
	events := []telemetry.WatchEvent{
		{ID: 1, Source: "heartbeat", State: "warning", At: *now},
		{ID: 3, Source: "both", State: "critical", At: *now},
		{ID: 4, Source: "both", State: "recovered", At: *now},
	}
	var cursors []string
	var mu sync.Mutex
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.RequestURI() != "/v1/monitor/state" {
			t.Error(r.URL)
		}
		mu.Lock()
		cursors = append(cursors, r.Header.Get("X-Sylph-Watch-After"))
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"watch_events": events, "problems": []Problem{}, "certificate_expiries": map[string]time.Time{"cert:node:alpha": *now}})
	}))
	t.Cleanup(ts.Close)
	api, err := apiclient.New("monitor", ts.URL, &tls.Config{}, slog.New(slog.DiscardHandler))
	recoveryOK(t, err)
	client := NewCoreClient(api)
	_, err = client.State(ctx)
	recoveryOK(t, err)
	for range 2 {
		st, err := client.PollWatch(ctx, e)
		recoveryOK(t, err)
		if st.CertificateExpiries["cert:node:alpha"] != *now || st.Problems == nil {
			t.Fatalf("extended state: %+v", st)
		}
		e = NewEngine(e.reg, msg, Config{ChatIDs: []int64{12}})
	}
	db := filepath.Join(e.reg.dir, "registry.db")
	recoveryOK(t, os.Rename(db, db+".offline"))
	st, err := client.PollWatch(ctx, e)
	recoveryOK(t, os.Rename(db+".offline", db))
	if err == nil || st == nil || st.Problems == nil {
		t.Fatalf("registry outage masked Core response: %+v, %v", st, err)
	}
	ts.Close()
	if !slices.Equal(cursors, []string{"", "0", "4", "0"}) {
		t.Fatal(cursors)
	}
	recoveryOK(t, e.Deliver(ctx))
	var history int
	recoveryOK(t, e.reg.db.QueryRow("SELECT count(*) FROM incident_history").Scan(&history))
	if replayedAlerts := len(msg.take()); replayedAlerts != 0 || history != 3 || incidentCount(t, e, "source='core-watch' AND reason='recovered'") != 1 {
		t.Fatalf("replayed alerts=%d history=%d", replayedAlerts, history)
	}
	bad := []telemetry.WatchEvent{{ID: 6, Source: "api", State: "warning", At: *now}, {ID: 5, Source: "both", State: "critical", At: *now}}
	if err := e.ImportWatch(ctx, bad); err == nil {
		t.Fatal("out-of-order page accepted")
	}
	registryExec(t, e.reg, `CREATE TRIGGER reject_watch BEFORE INSERT ON incident_history BEGIN SELECT RAISE(ABORT,'fail'); END`)
	if err := e.ImportWatch(ctx, bad[:1]); err == nil {
		t.Fatal("failed write advanced cursor")
	}
	cursor, err := e.Cursor(ctx, "core-watch")
	recoveryOK(t, err)
	if cursor != 4 {
		t.Fatal(cursor)
	}
	registryExec(t, e.reg, `DROP TRIGGER reject_watch`)
	recoveryOK(t, e.ImportWatch(ctx, bad[:1]))
	recoveryOK(t, e.ImportWatch(ctx, []telemetry.WatchEvent{{ID: 7, Source: "both", State: "disabled", At: *now}}))
	if incidentCount(t, e, "reason='disabled'") != 1 {
		t.Fatal("missing explicit close reason")
	}
}

func TestWatchEventsLegacyWire(t *testing.T) {
	var state State
	if err := json.Unmarshal([]byte(`{"services":[
		{"cert_cn":"legacy","role":"bot","last_seen":"2026-01-02T03:04:05Z","version":"v1","uptime_sec":90,"alive":true},
		{"cert_cn":"new","role":"panel","last_request_at":"2026-01-02T03:04:05Z","alive":false},
		{"cert_cn":"pulse","role":"cron","last_seen":"2026-01-02T03:04:05Z","last_request_at":null,"alive":true}
	]}`), &state); err != nil || len(state.Services) != 3 || state.WatchEvents != nil {
		t.Fatalf("state %+v, %v", state, err)
	}
	old, current, pulse := state.Services[0], state.Services[1], state.Services[2]
	want := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if !old.Alive || old.LastRequestAt != nil || !old.LastSeen.Equal(want) || old.Version != "v1" || old.UptimeSec != 90 {
		t.Fatalf("old response: %+v", old)
	}
	if current.Alive || !current.LastSeen.IsZero() || current.LastRequestAt == nil || !current.LastRequestAt.Equal(want) {
		t.Fatalf("activity-only response: %+v", current)
	}
	if !pulse.Alive || pulse.LastRequestAt != nil || !pulse.LastSeen.Equal(want) {
		t.Fatalf("heartbeat only: %+v", pulse)
	}
}
