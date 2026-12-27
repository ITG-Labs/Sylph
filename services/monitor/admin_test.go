package monitor

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ITG-Labs/sylph/pkg/telemetry"
)

func (f *enrollmentFixture) adminCall(t *testing.T, method, path, body string, status int) string {
	t.Helper()
	r := httptest.NewRequest(method, "https://monitor.invalid/v1/admin/"+path, strings.NewReader(body))
	r.TLS.PeerCertificates = []*x509.Certificate{f.panel}
	r.Header.Set("X-Sylph-Actor", "operator")
	w := httptest.NewRecorder()
	f.api.Handler().ServeHTTP(w, r)
	if w.Code != status || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("%s %s: got %d want %d: %.300s", method, path, w.Code, status, w.Body.String())
	}
	return w.Body.String()
}

func TestAdminContracts(t *testing.T) {
	f := setupEnrollment(t)
	f.now = f.now.Truncate(24 * time.Hour).Add(36 * time.Hour)
	ctx := t.Context()
	e := NewEngine(f.api.reg, nil, Config{})
	runner := NewRunner(e, nil)
	live := &liveStatus{}
	f.api.enableAdmin(e, runner, live)
	cert, id := f.enroll(t, "")
	f.api.SetSink(ingestWriter(func(context.Context, Identity, telemetry.Batch) error { return nil }))
	f.sendBatch(t, cert, testMetrics(f.now), 200)
	get := func(path string) string { return f.adminCall(t, "GET", path, "", 200) }
	host := "hosts/" + id.HostID
	live.observeCore(f.now, &State{Problems: []Problem{}, Services: []Service{{Role: "panel", CertCN: "panel", LastRequestAt: &f.now}}}, nil)
	for _, path := range []string{"hosts", "containers", "services", "certificates", "checks", "incidents", "rules", "audit"} {
		body := get(path)
		for _, key := range []string{`"items":[`, `"next_cursor":`, `"observed_at":`, `"stale":`} {
			if !strings.Contains(body, key) {
				t.Fatal(path, body)
			}
		}
	}
	if body := get("overview"); !strings.Contains(body, `"containers":1`) || !strings.Contains(body, `"hosts":1`) {
		t.Fatal(body)
	}
	if body := get(host); !strings.Contains(body, `"collector_queue_bytes"`) || strings.Contains(body, "cert_der") {
		t.Fatal(body)
	}
	var containers struct{ Items []struct{ ID string } }
	recoveryOK(t, json.Unmarshal([]byte(get("containers?host_id="+id.HostID)), &containers))
	if len(containers.Items) != 1 || !validUUID(containers.Items[0].ID) || !strings.Contains(get("containers/"+containers.Items[0].ID), `"logs_allowed":true`) {
		t.Fatal(containers)
	}
	f.adminCall(t, "PATCH", host, `{"role":"panel","cn":"panel"}`, 400)
	f.adminCall(t, "PATCH", host, `{"role":"panel","cn":"panel","confirmed":true,"name":"new"}`, 200)
	if body := get("services"); !strings.Contains(body, id.HostID) || !strings.Contains(body, `"reason":"no_heartbeat"`) || strings.Contains(body, "0001-01-01") {
		t.Fatal(body)
	}
	f.adminCall(t, "GET", "hosts?host_id=bad", "", 400)
	f.adminCall(t, "GET", "incidents?from=bad", "", 400)
	f.adminCall(t, "POST", "checks", `{"unknown":true}`, 400)
	check := f.adminCall(t, "POST", "checks", `{"name":"web","kind":"tcp","target":"api.example.com:443","interval_sec":15,"timeout_sec":3,"failures":1,"enabled":true}`, 201)
	var p ProbeState
	recoveryOK(t, json.Unmarshal([]byte(check), &p))
	if !validUUID(p.ID) || !strings.Contains(get("checks"), `"availability":null`) {
		t.Fatal(check)
	}
	for i, status := range []string{"down", "unknown", "up", "up"} {
		recoveryOK(t, runner.Reconcile(ctx, p.observe(Result{At: f.now.Add(time.Duration(i-4) * 15 * time.Second), Status: status}), nil))
	}
	if body := get("checks"); !strings.Contains(body, `"availability":0.66666`) || !strings.Contains(body, `"covered_sec":45`) {
		t.Fatal(body)
	}
	f.adminCall(t, "PATCH", host, `{"role":"panel","cn":"panel","confirmed":true,"check_id":"`+p.ID+`"}`, 200)
	if body := get("services"); !strings.Contains(body, `"check_id":"`+p.ID+`"`) || !strings.Contains(body, `"external":{"status":"up","source":"probe"`) {
		t.Fatal(body)
	}
	f.adminCall(t, "PATCH", "checks/"+p.ID, `{"revision":1,"enabled":false}`, 200)
	f.adminCall(t, "DELETE", "checks/"+p.ID, `{"revision":1}`, 409)
	f.adminCall(t, "DELETE", "checks/"+p.ID, `{"revision":2}`, 204)
	if body := get("services"); strings.Contains(body, p.ID) {
		t.Fatal(body)
	}
	for _, body := range []string{`{"id":"cpu","enabled":true,"threshold":91,"delay_sec":300,"revision":1}`, `{"id":"core-watch","enabled":true,"threshold_sec":181,"revision":1}`} {
		f.adminCall(t, "PUT", "rules", body, 200)
		f.adminCall(t, "PUT", "rules", body, 409)
	}
	f.now = f.now.Add(time.Second)
	recoveryOK(t, e.Observe(ctx, Snapshot{"host:" + id.HostID, f.now, true, []Problem{{Key: "prod.core.1", Category: "oom", Level: 2, Text: "OOM"}}}))
	var incidents struct{ Items []struct{ ID string } }
	recoveryOK(t, json.Unmarshal([]byte(get("incidents?host_id="+id.HostID+"&status=open")), &incidents))
	if len(incidents.Items) != 1 {
		t.Fatal(incidents)
	}
	path := "incidents/" + incidents.Items[0].ID
	f.adminCall(t, "POST", path+"/take", "", 204)
	f.adminCall(t, "POST", path+"/comments", `{"body":"investigating"}`, 204)
	f.adminCall(t, "POST", path+"/mute", "{}", 204)
	if body := get(path); !strings.Contains(body, "investigating") || !strings.Contains(body, containers.Items[0].ID) || !strings.Contains(body, f.now.Add(time.Hour).Format(time.RFC3339)) {
		t.Fatal(body)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer server.Close()
	v, err := NewVictoria(f.api.reg, server.URL, server.URL)
	recoveryOK(t, err)
	f.api.SetSink(v)
	params := fmt.Sprintf("?host_id=%s&from=%s&to=%s&text=private-search", id.HostID, f.now.Add(-time.Hour).Format(time.RFC3339), f.now.Format(time.RFC3339))
	get("logs/export" + params)
	f.adminCall(t, "PATCH", host, `{"logs_allowed":false}`, 200)
	f.adminCall(t, "GET", "logs"+params, "", 403)
	f.adminCall(t, "GET", "logs/export"+params, "", 403)
	for range 8 {
		f.adminCall(t, "GET", "logs/export"+params, "", 403)
	}
	f.adminCall(t, "GET", "logs/export"+params, "", 429)
	if body := get("audit"); strings.Contains(body, "private-search") || !strings.Contains(body, "logs_export") || !strings.Contains(body, `"outcome":"denied"`) {
		t.Fatal(body)
	}
}

func TestAdminContractsAgentBinding(t *testing.T) {
	f := setupEnrollment(t)
	ctx := t.Context()
	runner := NewRunner(NewEngine(f.api.reg, nil, Config{}), nil)
	live := &liveStatus{}
	f.api.enableAdmin(runner.engine, runner, live)
	cert, id := f.enroll(t, "")
	f.api.SetSink(ingestWriter(func(context.Context, Identity, telemetry.Batch) error { return nil }))
	batch := testMetrics(f.now)
	container := &batch.Events[1]
	container.ID, container.Container = "agent", "prod.agent.1"
	container.Fields["service"], container.Fields["image"] = "agent", "sylph/agent:v1"
	f.sendBatch(t, cert, batch, 200)
	p, err := runner.Create(ctx, "operator", sampleProbe())
	recoveryOK(t, err)
	recoveryOK(t, runner.Reconcile(ctx, p.observe(Result{At: f.now, Status: "up"}), nil))
	f.adminCall(t, "PATCH", "hosts/"+id.HostID, `{"role":"agent","cn":"edge-01","confirmed":true,"check_id":"`+p.ID+`"}`, 200)
	for i, path := range []string{"services", "services?host_id=" + id.HostID} {
		if i == 1 {
			live.observeCore(f.now, &State{Problems: []Problem{}, Services: []Service{{Role: "panel", CertCN: "panel"}}}, nil)
		}
		var page struct {
			Items []struct {
				Role                                  string
				CN                                    string `json:"cert_cn"`
				Host                                  string `json:"host_id"`
				Check                                 string `json:"check_id"`
				Process, Heartbeat, Request, External observation
			}
		}
		body := f.adminCall(t, "GET", path, "", 200)
		recoveryOK(t, json.Unmarshal([]byte(body), &page))
		if len(page.Items) != 1 {
			t.Fatalf("missing confirmed agent: %s", body)
		}
		row := page.Items[0]
		if row.Role != "agent" || row.CN != "edge-01" || row.Host != id.HostID || row.Check != p.ID {
			t.Fatal(body)
		}
		if row.Process.Status != "running" || row.Process.Source != "docker" || row.Process.At == nil || !row.Process.At.Equal(f.now) {
			t.Fatal("current process", body)
		}
		if row.Heartbeat.Status != "unknown" || row.Heartbeat.At != nil || row.Heartbeat.Reason != "no_heartbeat" || row.Request.Status != "unknown" {
			t.Fatal("unexpected Core signal", body)
		}
		if row.External.Status != "up" || row.External.Source != "probe" || row.External.At == nil || !row.External.At.Equal(f.now) {
			t.Fatal("external check", body)
		}
	}
}

func TestAdminContractsRequestAuditBudget(t *testing.T) {
	f := setupEnrollment(t)
	e := NewEngine(f.api.reg, nil, Config{})
	f.api.enableAdmin(e, NewRunner(e, nil), &liveStatus{})
	cert, id := f.enroll(t, "")
	inv := f.invite(t, "")
	f.now = f.now.Add(time.Minute)
	count := func() int {
		t.Helper()
		var n int
		recoveryOK(t, f.api.reg.db.QueryRow(`SELECT count(*) FROM audit WHERE action='request' AND actor='operator'`).Scan(&n))
		return n
	}
	for range 60 {
		f.adminCall(t, "GET", "requests/"+inv.ID, "", 200)
		f.adminCall(t, "GET", "requests/"+testHostID, "", 410)
	}
	for _, key := range []string{testHostID, inv.ID, id.HostID, "bad"} {
		f.adminCall(t, "GET", "requests/"+key, "", 429)
	}
	if n := count(); n != 120 {
		t.Fatal("request audit writes", n)
	}
	f.api.SetSink(ingestWriter(func(context.Context, Identity, telemetry.Batch) error { return nil }))
	f.sendBatch(t, cert, testMetrics(f.now), 200)
	f.adminCall(t, "PATCH", "hosts/"+id.HostID, `{"name":"edge"}`, 200)
	f.now = f.now.Add(time.Minute)
	f.adminCall(t, "GET", "requests/"+inv.ID, "", 200)
	if n := count(); n != 121 {
		t.Fatal("request audit after reset", n)
	}
}

func TestAdminContractsRetention(t *testing.T) {
	f := setupEnrollment(t)
	rt := testRuntime(t, f, &runtimeMessages{})
	ctx := t.Context()
	s, err := rt.attach(ctx, f.api)
	recoveryOK(t, err)
	before := f.now.Add(-365 * 24 * time.Hour)
	for n, at := range []time.Time{before.Add(-time.Second), before} {
		registryExec(t, f.api.reg, `INSERT INTO audit VALUES(NULL,?,'admin','test','','ok')`, at.Unix())
		recoveryOK(t, s.engine.ImportEvent(ctx, int64(2*n+1), Snapshot{watchSource, at.Add(-time.Nanosecond), true, []Problem{{Key: "monitor", Category: "connectivity", Level: 1}}}))
		recoveryOK(t, s.engine.ImportEvent(ctx, int64(2*n+2), Snapshot{watchSource, at, true, nil}))
	}
	s.maintain(ctx)
	var count int
	for _, query := range []string{"SELECT count(*) FROM incidents WHERE source='core-watch'", "SELECT count(*) FROM audit WHERE action='test'", "SELECT count(*) FROM incident_imports"} {
		recoveryOK(t, f.api.reg.db.QueryRow(query).Scan(&count))
		if count != 1 {
			t.Fatal(query, count)
		}
	}
	if cursor, err := s.engine.Cursor(ctx, watchSource); err != nil || cursor != 4 {
		t.Fatal(cursor, err)
	}
}

func TestAdminRuleCommittedResult(t *testing.T) {
	for _, tc := range []struct {
		id, action, first, second string
	}{
		{
			"cpu", "rule",
			`{"id":"cpu","enabled":false,"threshold":81,"delay_sec":600,"revision":%d}`,
			`{"id":"cpu","enabled":true,"threshold":82,"delay_sec":300,"revision":%d}`,
		},
		{
			"core-watch", "watch_rule",
			`{"id":"core-watch","enabled":false,"threshold_sec":181,"revision":%d}`,
			`{"id":"core-watch","enabled":true,"threshold_sec":182,"revision":%d}`,
		},
	} {
		t.Run(tc.id, func(t *testing.T) {
			f := setupEnrollment(t)
			e := NewEngine(f.api.reg, nil, Config{})
			f.api.enableAdmin(e, NewRunner(e, nil), &liveStatus{})
			put := func(body string, revision int, wantErr error) any {
				t.Helper()
				row, status, err := f.api.admin.change(t.Context(), "PUT /v1/admin/rules", "operator", "", fmt.Appendf(nil, body, revision))
				if !errors.Is(err, wantErr) || wantErr == nil && status != 200 || wantErr != nil && (status == 200 || row != nil) {
					t.Fatalf("revision %d: row=%v status=%d err=%v, want %v", revision, row, status, err, wantErr)
				}
				return row
			}
			put(tc.first, 0, errInvalidData)
			first := put(tc.first, 1, nil)
			noop := put(tc.first, 2, nil)
			put(tc.second, 1, errMismatch)
			registryExec(t, e.reg, `CREATE TEMP TRIGGER invalidate_unrelated_rule AFTER INSERT ON audit
				BEGIN UPDATE incident_rules SET threshold=0 WHERE id='memory'; END`)
			second := put(tc.second, 2, nil)
			check := func(row any, want string) {
				t.Helper()
				raw, err := json.Marshal(row)
				recoveryOK(t, err)
				var got, expected object
				recoveryOK(t, json.Unmarshal(raw, &got))
				recoveryOK(t, json.Unmarshal([]byte(want), &expected))
				if !maps.Equal(got, expected) {
					t.Fatalf("got %s, want %s", raw, want)
				}
			}
			check(first, fmt.Sprintf(tc.first, 2))
			check(noop, fmt.Sprintf(tc.first, 2))
			check(second, fmt.Sprintf(tc.second, 3))
			var ok, denied int
			recoveryOK(t, e.reg.db.QueryRow(`SELECT count(*) FILTER (WHERE outcome='ok'), count(*) FILTER (WHERE outcome='denied')
				FROM audit WHERE actor='operator' AND action=?`, tc.action).Scan(&ok, &denied))
			if ok != 3 || denied != 1 {
				t.Fatalf("audit: ok=%d denied=%d", ok, denied)
			}
		})
	}
}

func TestAdminContractsConcurrentRevision(t *testing.T) {
	f := setupEnrollment(t)
	e := NewEngine(f.api.reg, nil, Config{})
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for _, threshold := range []int{89, 91} {
		wg.Go(func() {
			_, err := e.setRule(t.Context(), "admin", Rule{"cpu", true, threshold, 300}, 1)
			errs <- err
		})
	}
	wg.Wait()
	a, b := <-errs, <-errs
	if a != nil && b != nil || a != errMismatch && b != errMismatch {
		t.Fatal(a, b)
	}
}
