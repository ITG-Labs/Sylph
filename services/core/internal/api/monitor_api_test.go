package api

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ITG-Labs/sylph/pkg/mtls"
	"github.com/ITG-Labs/sylph/pkg/telemetry"
	"github.com/ITG-Labs/sylph/services/core/internal/model"
	"github.com/ITG-Labs/sylph/services/core/internal/service"
)

func TestWatchEvents(t *testing.T) {
	e := newAPIEnv(t)
	ctx := t.Context()
	url := e.ts.URL + "/v1/monitor/state"
	c := e.client(t, "observer", mtls.RoleMonitor)
	if _, err := e.pool.Exec(ctx, `INSERT INTO monitor_watch(cert_cn) VALUES ('observer'),('other');
		INSERT INTO monitor_watch_events(cert_cn,source,state,at)
		SELECT 'observer','api','warning',now() FROM generate_series(1,101);
		INSERT INTO monitor_watch_events(cert_cn,source,state,at) VALUES ('other','both','critical',now())`); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().UTC().Truncate(time.Microsecond).Add(60 * 24 * time.Hour)
	if _, err := e.pool.Exec(ctx, `INSERT INTO nodes(cert_cn,name,enabled,last_heartbeat,last_sync_at,cert_not_after) VALUES
		('known','a',true,now(),now(),$1),('disabled','b',false,now(),now(),$1),('never','c',true,NULL,NULL,$1),
		('unknown','d',true,now(),now(),NULL),('soon','e',true,now(),now(),now()+interval '1 day')`, deadline); err != nil {
		t.Fatal(err)
	}
	code, data := do(t, c, "GET", url, "", nil)
	if code != 200 || strings.Contains(string(data), "watch_events") || strings.Contains(string(data), "certificate_expiries") {
		t.Fatalf("legacy response %d %s", code, data)
	}
	const header = "X-Sylph-Watch-After"
	for _, bad := range []string{"", "-1", "1,2", "abc", "9223372036854775808"} {
		if code, _ := do(t, c, "GET", url, "", map[string]string{header: bad}); code != 400 {
			t.Fatalf("cursor %q: %d", bad, code)
		}
	}
	page := func(after string) []telemetry.WatchEvent {
		t.Helper()
		code, data := do(t, c, "GET", url, "", map[string]string{header: after})
		var st struct {
			GeneratedAt time.Time              `json:"generated_at"`
			Problems    []service.Problem      `json:"problems"`
			Events      []telemetry.WatchEvent `json:"watch_events"`
			Expiries    map[string]time.Time   `json:"certificate_expiries"`
		}
		if err := json.Unmarshal(data, &st); err != nil || code != 200 || st.GeneratedAt.Location() != time.UTC || st.Events == nil ||
			len(st.Expiries) != 2 || st.Expiries["cert:node:known"] != deadline || st.Expiries["cert:node:soon"].IsZero() ||
			!slices.ContainsFunc(st.Problems, func(p service.Problem) bool { return p.Category == "cert" && p.Key == "cert:node:soon" && p.Level == 2 }) {
			t.Fatalf("extended response %d %s: %v", code, data, err)
		}
		return st.Events
	}
	first, second := page("0"), page("100")
	if len(first) != 100 || len(second) != 1 || len(page("101")) != 0 {
		t.Fatalf("pages: %d %d", len(first), len(second))
	}
	for i, event := range append(first, second...) {
		if event.ID != int64(i+1) || event.At.Location() != time.UTC || event.Source != "api" || event.State != "warning" {
			t.Fatalf("event %d: %+v", i, event)
		}
	}
	if code, _ := do(t, e.client(t, "observer", mtls.RoleBot), "GET", url, "", map[string]string{header: "0"}); code != 403 {
		t.Fatal(code)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE nodes SET cert_not_after=$1 WHERE cert_cn='soon'`, deadline); err != nil {
		t.Fatal(err)
	}
	code, data = do(t, c, "GET", url, "", map[string]string{header: "101"})
	var renewed service.ExtendedMonitorState
	if code != 200 || json.Unmarshal(data, &renewed) != nil || renewed.MonitorState == nil || renewed.Problems == nil || len(renewed.Problems) != 0 || renewed.CertificateExpiries["cert:node:soon"] != deadline {
		t.Fatalf("renewed node: %d %s", code, data)
	}
}

func waitForActivity(t *testing.T, e *apiEnv, cn string) service.ServiceView {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; {
		st, err := e.svc.MonitorState(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, sv := range st.Services {
			if sv.CertCN == cn && sv.LastRequestAt != nil {
				return sv
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no activity for %s: %+v", cn, st.Services)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestHeartbeatIndependent(t *testing.T) {
	e := newAPIEnv(t)
	panel := e.client(t, "console", mtls.RolePanel)
	bot := e.client(t, "bot", mtls.RoleBot)
	call := func(c *http.Client, method, path, body string, want int) []byte {
		t.Helper()
		code, data := do(t, c, method, e.ts.URL+path, body, nil)
		if code != want {
			t.Fatalf("%s = %d %s", path, code, data)
		}
		return data
	}
	call(panel, "GET", "/v1/plans", "", 200)
	after2xx := waitForActivity(t, e, "console")
	if after2xx.Alive || !after2xx.LastSeen.IsZero() || after2xx.Role != "panel" {
		t.Fatalf("invented heartbeat: %+v", after2xx)
	}
	previous := *after2xx.LastRequestAt
	call(bot, "POST", "/v1/services/heartbeat", `{"version":"old"}`, 200)
	call(bot, "GET", "/health", "", 200)
	call(bot, "GET", "/v1/monitor/state", "", 403)
	call(panel, "GET", "/v1/monitor/state", "", 403)
	mon := e.client(t, "observer", mtls.RoleMonitor)
	data := call(mon, "GET", "/v1/monitor/state", "", 200)
	var state service.MonitorState
	if err := json.Unmarshal(data, &state); err != nil || len(state.Services) != 2 || strings.Contains(string(data), "0001-01-01") {
		t.Fatalf("activity-only response = %s (%v)", data, err)
	}
	if sv := state.Services[1]; sv.LastRequestAt == nil || !sv.LastRequestAt.Equal(previous) || sv.Alive || sv.CertCN != "console" {
		t.Fatalf("missing request in state: %+v", sv)
	}
	waitForActivity(t, e, "observer")
	call(panel, "POST", "/v1/services/heartbeat", `{"version":"new","uptime_sec":90}`, 200)
	afterHeartbeat := waitForActivity(t, e, "console")
	if !afterHeartbeat.Alive || afterHeartbeat.Version != "new" || !afterHeartbeat.LastRequestAt.Equal(previous) {
		t.Fatalf("heartbeat changed request: %+v", afterHeartbeat)
	}
	if _, err := e.pool.Exec(t.Context(), `UPDATE services SET last_seen=now()-interval '4 minutes' WHERE cert_cn='console'`); err != nil {
		t.Fatal(err)
	}
	data = call(mon, "GET", "/v1/monitor/state", "", 200)
	if err := json.Unmarshal(data, &state); err != nil || len(state.Services) != 3 {
		t.Fatalf("state = %s (%v)", data, err)
	}
	after403 := state.Services[0]
	if after403.CertCN != "bot" || !after403.Alive || after403.LastRequestAt != nil {
		t.Fatalf("heartbeat, health or denial counted: %+v", after403)
	}
	sv := state.Services[2]
	if sv.Alive || sv.LastRequestAt == nil || !sv.LastRequestAt.Equal(previous) || state.GeneratedAt.Sub(*sv.LastRequestAt) > time.Minute {
		t.Fatalf("stale heartbeat with recent request: %+v", sv)
	}
	if !slices.ContainsFunc(state.Problems, func(p service.Problem) bool {
		return p.Key == "service:console:silent" && p.Since != nil && p.Since.Equal(sv.LastSeen)
	}) {
		t.Fatalf("activity masked lost heartbeat: %+v", state.Problems)
	}
	var legacy service.MonitorState
	if err := json.Unmarshal([]byte(`{"services":[{"cert_cn":"old","role":"bot","last_seen":"2026-01-01T00:00:00Z","alive":true}]}`), &legacy); err != nil ||
		len(legacy.Services) != 1 || legacy.Services[0].LastRequestAt != nil || !legacy.Services[0].Alive || legacy.Services[0].LastSeen.IsZero() {
		t.Fatalf("old response: %+v, %v", legacy, err)
	}
}

func TestServiceActivityForgetSelf(t *testing.T) {
	e := newAPIEnv(t)
	panel := e.client(t, "console", mtls.RolePanel)
	if code, _ := do(t, panel, "POST", e.ts.URL+"/v1/services/heartbeat", `{}`, nil); code != 200 {
		t.Fatalf("heartbeat: %d", code)
	}
	if code, _ := do(t, panel, "DELETE", e.ts.URL+"/v1/admin/services/console", "", nil); code != 204 {
		t.Fatalf("forget: %d", code)
	}
	mon := e.client(t, "observer", mtls.RoleMonitor)
	if code, _ := do(t, mon, "GET", e.ts.URL+"/v1/monitor/state", "", nil); code != 200 {
		t.Fatalf("read: %d", code)
	}
	waitForActivity(t, e, "observer")
	st, err := e.svc.MonitorState(t.Context())
	if err != nil || len(st.Services) != 1 {
		t.Fatalf("delete recreated service: %+v, %v", st, err)
	}
}

type failedResponse struct{ *httptest.ResponseRecorder }

func (failedResponse) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestServiceActivityResponses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewServer(nil, testLogger(), mtls.NewRevocationList(nil))
		var got []string
		s.activity.record = func(_ context.Context, cn, role string, _ time.Time) error {
			got = append(got, cn+":"+role)
			return nil
		}
		for _, tc := range []struct{ cn, role string }{
			{"denied", "bot"}, {"error", "bot"}, {"bad-operator", "panel"}, {"panic", "bot"}, {"failed-write", "bot"},
			{"agent", "node"}, {"pulse", "cron"}, {"implicit", "bot"}, {"empty", "subs"}, {"created", "panel"},
		} {
			r := httptest.NewRequest("GET", "/test", nil)
			r.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{{Subject: pkix.Name{CommonName: tc.cn, OrganizationalUnit: []string{tc.role}}}}}
			if tc.cn == "pulse" {
				r.Pattern = "POST /v1/services/heartbeat"
			}
			if tc.cn == "bad-operator" {
				r.Header.Add(operatorHeader, "one")
				r.Header.Add(operatorHeader, "two")
			}
			var dst http.ResponseWriter = httptest.NewRecorder()
			if tc.cn == "failed-write" {
				dst = failedResponse{httptest.NewRecorder()}
			}
			handler := s.requireRole([]string{tc.role}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.cn == "implicit" {
					if u, ok := w.(interface{ Unwrap() http.ResponseWriter }); !ok || u.Unwrap() != dst {
						t.Error("response writer cannot be unwrapped")
					}
				}
				switch tc.cn {
				case "denied":
					w.WriteHeader(403)
					w.WriteHeader(200)
				case "error":
					w.WriteHeader(500)
				case "panic":
					w.WriteHeader(200)
					panic(http.ErrAbortHandler)
				case "implicit", "failed-write":
					_, _ = w.Write([]byte("ok"))
				case "empty":
					w.WriteHeader(204)
				default:
					w.WriteHeader(201)
				}
			}))
			func() {
				defer func() {
					if v := recover(); (tc.cn == "panic" && v != http.ErrAbortHandler) || (tc.cn != "panic" && v != nil) {
						t.Fatalf("%s: panic = %v", tc.cn, v)
					}
				}()
				handler.ServeHTTP(dst, r)
			}()
		}
		synctest.Wait()
		if !slices.Equal(got, []string{"implicit:bot", "empty:subs", "created:panel"}) {
			t.Fatalf("activity = %v", got)
		}
	})
}

func TestServiceActivityQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		block := make(chan struct{})
		var writes []string
		q := activityQueue{record: func(ctx context.Context, cn, role string, at time.Time) error {
			writes = append(writes, cn+":"+role)
			if _, ok := ctx.Deadline(); !ok || at.IsZero() {
				t.Error("unbounded or undated write")
			}
			<-block
			return io.ErrClosedPipe
		}}
		for range 100 {
			go q.enqueue("shared", "bot")
		}
		synctest.Wait()
		q.enqueue("shared", "panel")
		for i := range 2 * activityQueueSize {
			q.enqueue(fmt.Sprint(i), "bot")
		}
		time.Sleep(time.Second)
		close(block)
		synctest.Wait()
		if len(writes) != activityQueueSize+1 || writes[0] != "shared:bot" || writes[1] != "shared:panel" {
			t.Fatalf("writes with stalled storage: %v", writes)
		}
		time.Sleep(29*time.Second - time.Nanosecond)
		q.enqueue("shared", "bot")
		synctest.Wait()
		if len(writes) != activityQueueSize+1 {
			t.Fatal("retried within throttle period")
		}
		time.Sleep(time.Nanosecond)
		q.enqueue("shared", "bot")
		q.enqueue("shared", "panel")
		synctest.Wait()
		if len(writes) != activityQueueSize+2 || writes[len(writes)-1] != "shared:bot" {
			t.Fatal("expected only bot to be eligible 30 seconds after the first write")
		}
	})
}

func do(t *testing.T, c *http.Client, method, url, body string, hdr map[string]string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, data
}

func TestServiceHeartbeatRecordsPulseAndCertExpiry(t *testing.T) {
	e := newAPIEnv(t)
	bot := e.client(t, "bot", mtls.RoleBot)
	conflict := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)
	code, body := do(t, bot, http.MethodPost, e.ts.URL+"/v1/services/heartbeat", `{"version":"1.2.3","uptime_sec":42,"telegram_conflict_at":"`+conflict+`"}`, nil)
	if code != http.StatusOK {
		t.Fatalf("heartbeat = %d %s", code, body)
	}
	st, err := e.svc.MonitorState(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Services) != 1 {
		t.Fatalf("services = %+v", st.Services)
	}
	sv := st.Services[0]
	if sv.CertCN != "bot" || sv.Role != "bot" || sv.Version != "1.2.3" || sv.UptimeSec != 42 || !sv.Alive || sv.TelegramConflictAt == nil {
		t.Fatalf("service = %+v", sv)
	}
	if sv.CertNotAfter == nil || time.Until(*sv.CertNotAfter) > 25*time.Hour || time.Until(*sv.CertNotAfter) < 23*time.Hour {
		t.Fatalf("cert expiry = %v, want the leaf's ~24h", sv.CertNotAfter)
	}
	for _, bad := range []string{`{"version":"` + strings.Repeat("x", 65) + `"}`, `{"uptime_sec":-1}`, `{"version":"a\u0007b"}`} {
		if code, body := do(t, bot, http.MethodPost, e.ts.URL+"/v1/services/heartbeat", bad, nil); code != http.StatusBadRequest {
			t.Errorf("%s = %d %s, want 400", bad, code, body)
		}
	}
}

func TestPanelPulseNeedsNoOperatorAndLeavesNoAudit(t *testing.T) {
	e := newAPIEnv(t)
	panel := e.client(t, "panel", mtls.RolePanel)
	if code, body := do(t, panel, http.MethodPost, e.ts.URL+"/v1/services/heartbeat", `{"version":"1.0.0"}`, nil); code != http.StatusOK {
		t.Fatalf("panel pulse = %d %s", code, body)
	}
	var n int
	if err := e.pool.QueryRow(context.Background(), `SELECT count(*) FROM admin_audit`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("panel pulse wrote %d audit rows", n)
	}
	if code, body := do(t, panel, http.MethodPost, e.ts.URL+"/v1/admin/groups", `{"name":"g"}`, map[string]string{"X-Sylph-Operator": "Иван"}); code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("group create = %d %s", code, body)
	}
	if err := e.pool.QueryRow(context.Background(), `SELECT count(*) FROM admin_audit`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("admin change audit rows = %d (%v), want 1: other panel routes must stay audited", n, err)
	}
}

func TestMonitorStateEndpoint(t *testing.T) {
	e := newAPIEnv(t)
	mon := e.client(t, "monitor", mtls.RoleMonitor)
	code, body := do(t, mon, http.MethodGet, e.ts.URL+"/v1/monitor/state", "", nil)
	if code != http.StatusOK {
		t.Fatalf("state = %d %s", code, body)
	}
	var st struct {
		GeneratedAt time.Time        `json:"generated_at"`
		Problems    []map[string]any `json:"problems"`
		Nodes       map[string]int   `json:"nodes"`
		Core        struct {
			Version string `json:"version"`
		} `json:"core"`
	}
	if err := json.Unmarshal(body, &st); err != nil || st.GeneratedAt.IsZero() || st.Problems == nil || st.Nodes == nil {
		t.Fatalf("state = %s (%v)", body, err)
	}
}

func TestNodeHeartbeatKeepsCertExpiry(t *testing.T) {
	e := newAPIEnv(t)
	if err := e.svc.UpsertNode(context.Background(), &model.Node{CertCN: "node-1", Name: "n1"}); err != nil {
		t.Fatal(err)
	}
	node := e.client(t, "node-1", mtls.RoleNode)
	if code, body := do(t, node, http.MethodPost, e.ts.URL+"/v1/sync/heartbeat", `{"agent_version":"a","agent_uptime_sec":1}`, nil); code != http.StatusOK {
		t.Fatalf("heartbeat = %d %s", code, body)
	}
	n, err := e.svc.GetNodeByCN(context.Background(), "node-1")
	if err != nil || n.CertNotAfter == nil || time.Until(*n.CertNotAfter) < 23*time.Hour {
		t.Fatalf("node = %+v, %v", n, err)
	}
}

func TestOnlyCronExpireMarksCron(t *testing.T) {
	e := newAPIEnv(t)
	panel := e.client(t, "panel", mtls.RolePanel)
	op := map[string]string{"X-Sylph-Operator": "Иван"}
	if code, body := do(t, panel, http.MethodPost, e.ts.URL+"/v1/maintenance/expire", `{}`, op); code != http.StatusOK {
		t.Fatalf("panel expire = %d %s", code, body)
	}
	var n int
	if err := e.pool.QueryRow(context.Background(), `SELECT count(*) FROM health_marks WHERE name = 'cron_expire'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("a panel-triggered expire marked the cron as alive")
	}
	cron := e.client(t, "cron", mtls.RoleCron)
	if code, body := do(t, cron, http.MethodPost, e.ts.URL+"/v1/maintenance/expire", `{}`, nil); code != http.StatusOK {
		t.Fatalf("cron expire = %d %s", code, body)
	}
	if err := e.pool.QueryRow(context.Background(), `SELECT count(*) FROM health_marks WHERE name = 'cron_expire' AND ok_at IS NOT NULL`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatal("cron expire did not mark the cron")
	}
}

func TestForgetService(t *testing.T) {
	e := newAPIEnv(t)
	if code, _ := do(t, e.client(t, "subs", mtls.RoleSubs), http.MethodPost, e.ts.URL+"/v1/services/heartbeat", `{"version":"1"}`, nil); code != http.StatusOK {
		t.Fatal("subs pulse failed")
	}
	panel := e.client(t, "panel", mtls.RolePanel)
	op := map[string]string{"X-Sylph-Operator": "Иван"}
	if code, body := do(t, panel, http.MethodDelete, e.ts.URL+"/v1/admin/services/subs", "", op); code != http.StatusNoContent {
		t.Fatalf("forget = %d %s", code, body)
	}
	if code, _ := do(t, panel, http.MethodDelete, e.ts.URL+"/v1/admin/services/subs", "", op); code != http.StatusNotFound {
		t.Fatalf("second forget = %d, want 404", code)
	}
	code, body := do(t, panel, http.MethodGet, e.ts.URL+"/v1/admin/overview", "", op)
	if code != http.StatusOK || !strings.Contains(string(body), `"services":[]`) || !strings.Contains(string(body), `"core":{`) {
		t.Fatalf("overview = %d %s", code, body)
	}
}

func TestConflictTimeOnlyFromBotAndNotFromTheFuture(t *testing.T) {
	e := newAPIEnv(t)
	future := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	for _, c := range []struct{ cn, role string }{{"bot", mtls.RoleBot}, {"subs", mtls.RoleSubs}} {
		if code, body := do(t, e.client(t, c.cn, c.role), http.MethodPost, e.ts.URL+"/v1/services/heartbeat", `{"version":"1","telegram_conflict_at":"`+future+`"}`, nil); code != http.StatusOK {
			t.Fatalf("%s pulse = %d %s", c.cn, code, body)
		}
	}
	st, err := e.svc.MonitorState(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, sv := range st.Services {
		switch sv.CertCN {
		case "bot":
			if sv.TelegramConflictAt == nil || sv.TelegramConflictAt.After(time.Now().Add(time.Minute)) {
				t.Fatalf("bot conflict = %v, want clamped to now", sv.TelegramConflictAt)
			}
		case "subs":
			if sv.TelegramConflictAt != nil {
				t.Fatalf("subs conflict = %v, want ignored", sv.TelegramConflictAt)
			}
		}
	}
}
