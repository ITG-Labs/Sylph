package monitor

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/ITG-Labs/sylph/pkg/telemetry"
)

func incidentFixture(t *testing.T) (*Engine, *fakeMessenger, *time.Time) {
	t.Helper()
	reg := testRegistry(t, t.TempDir())
	now := time.Now().UTC().Truncate(time.Second)
	reg.now = func() time.Time { return now }
	msg := &fakeMessenger{}
	return NewEngine(reg, msg, Config{ChatIDs: []int64{12}}), msg, &now
}

func incidentCount(t *testing.T, e *Engine, where string) int {
	t.Helper()
	var n int
	recoveryOK(t, e.reg.db.QueryRow("SELECT count(*) FROM incidents WHERE "+where).Scan(&n))
	return n
}

func TestPartialSnapshot(t *testing.T) {
	e, _, now := incidentFixture(t)
	ctx := t.Context()
	p := Problem{Key: "node:1:sync", Category: "node", Text: "sync", Level: 1}
	s := Snapshot{Source: "core", At: *now, Complete: true, Problems: []Problem{p}}
	recoveryOK(t, e.Observe(ctx, s))
	recoveryOK(t, e.Observe(ctx, Snapshot{Source: "probe:a", At: *now, Complete: true}))
	if openAfterOtherSource := incidentCount(t, e, "closed_at IS NULL"); openAfterOtherSource != 1 {
		t.Fatal(openAfterOtherSource)
	}
	s.At, s.Complete, s.Problems = now.Add(time.Second), false, nil
	recoveryOK(t, e.Observe(ctx, s))
	if openAfterIncomplete := incidentCount(t, e, "closed_at IS NULL"); openAfterIncomplete != 1 {
		t.Fatal(openAfterIncomplete)
	}
	s.At, s.Complete = *now, true
	recoveryOK(t, e.Observe(ctx, s))
	s.At = now.Add(2 * time.Second)
	s.Problems = []Problem{{Key: "node:1:offline", Category: "node", Level: 2, DelaySec: 120, Suppresses: "node:1:"}}
	recoveryOK(t, e.Observe(ctx, s))
	if incidentCount(t, e, "closed_at IS NULL") != 1 {
		t.Fatal("stale or suppressed observation closed incident")
	}
	s.At, s.Problems = now.Add(3*time.Second), nil
	recoveryOK(t, e.Observe(ctx, s))
	if incidentCount(t, e, "reason='recovered'") != 1 {
		t.Fatal("not recovered")
	}
}

func TestPartialSnapshotCoreDown(t *testing.T) {
	e, msg, now := incidentFixture(t)
	ctx := t.Context()
	recoveryOK(t, e.ObserveCore(ctx, *now, &State{Problems: []Problem{{Key: "x", Level: 1}}}, nil))
	for _, sec := range []int{30, 60, 90, 120, 149, 150} {
		recoveryOK(t, e.ObserveCore(ctx, now.Add(time.Duration(sec)*time.Second), nil, sql.ErrConnDone))
		if got := incidentCount(t, e, "source='core-link'"); (got == 1) != (sec == 150) {
			t.Fatalf("%ds: %d", sec, got)
		}
	}
	recoveryOK(t, e.Deliver(ctx))
	if len(msg.take()) != 2 || incidentCount(t, e, "closed_at IS NULL") != 2 {
		t.Fatal("lost Core problems")
	}
}

func TestPartialSnapshotReplay(t *testing.T) {
	e, msg, now := incidentFixture(t)
	ctx := t.Context()
	for range 2 {
		for i, level := range []int{1, 2, 0} {
			s := Snapshot{Source: "watch", At: *now, Complete: true}
			if level != 0 {
				s.Problems = []Problem{{Key: "monitor", Category: "link", Level: level}}
			}
			recoveryOK(t, e.ImportEvent(ctx, int64(i+1), s))
		}
	}
	id, err := e.Cursor(ctx, "watch")
	recoveryOK(t, err)
	recoveryOK(t, e.Deliver(ctx))
	var n int
	recoveryOK(t, e.reg.db.QueryRow("SELECT count(*) FROM incident_history").Scan(&n))
	if id != 3 || n != 3 || len(msg.take()) != 0 || incidentCount(t, e, "reason='recovered'") != 1 {
		t.Fatalf("cursor=%d history=%d", id, n)
	}
	recoveryOK(t, e.reg.db.QueryRow("SELECT count(*) FROM incident_imports WHERE source='watch' AND id BETWEEN 1 AND 3").Scan(&n))
	if n != 3 {
		t.Fatal("missing imported events", n)
	}
}

func TestLegacyImport(t *testing.T) {
	e, msg, now := incidentFixture(t)
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "state.json")
	p := Problem{Key: "node:5:sync", Category: "node", Text: "node", Level: 1}
	delay := Problem{Key: "pending", Level: 1, DelaySec: 60}
	tr := NewTracker()
	tr.Step(now.Add(-30*time.Second), []Problem{p, delay})
	tr.CoreDown(now.Add(-time.Minute), "timeout")
	data, err := tr.MarshalJSON()
	recoveryOK(t, err)
	recoveryOK(t, os.WriteFile(path, data, 0600))
	recoveryOK(t, e.ImportLegacy(ctx, path))
	recoveryOK(t, e.Observe(ctx, Snapshot{"core", *now, true, []Problem{p, delay}}))
	recoveryOK(t, e.ImportLegacy(ctx, path))
	recoveryOK(t, e.Deliver(ctx))
	if alertsAfterReimport := len(msg.take()); alertsAfterReimport != 0 {
		t.Fatal(alertsAfterReimport)
	}
	recoveryOK(t, e.Observe(ctx, Snapshot{"probe:x", *now, true, []Problem{{Key: "probe", Level: 2}}}))
	out := path + ".out"
	recoveryOK(t, e.ExportLegacy(ctx, out))
	data, err = os.ReadFile(out)
	recoveryOK(t, err)
	recoveryOK(t, tr.UnmarshalJSON(data))
	if len(tr.entries) != 3 || tr.entries[p.Key].SentLevel != 1 || !tr.entries[delay.Key].FirstSeen.Equal(now.Add(-30*time.Second)) || tr.entries[CoreUnreachableKey] == nil {
		t.Fatalf("export: %s", data)
	}
	recoveryOK(t, e.Observe(ctx, Snapshot{"core", now.Add(30 * time.Second), true, []Problem{delay}}))
	recoveryOK(t, e.ImportLegacy(ctx, path))
	if incidentCount(t, e, "source='core' AND closed_at IS NULL") != 1 || incidentCount(t, e, "reason='recovered'") != 1 {
		t.Fatal("stale import or lost timer")
	}
}

func activeCollector(t *testing.T, e *Engine, now time.Time) {
	t.Helper()
	registryExec(t, e.reg, `INSERT INTO hosts(id,name,status,generation) VALUES(?,'alpha','active',1)`, testHostID)
	registryExec(t, e.reg, `INSERT INTO credentials(serial,host_id,generation,cert_der,expires_at) VALUES('1',?,1,X'00',?)`, testHostID, now.Add(7*24*time.Hour).Unix())
}

func measure(t *testing.T, e *Engine, at time.Time, samples []telemetry.Sample, events ...telemetry.Event) {
	t.Helper()
	for i := range events {
		if events[i].At.IsZero() {
			events[i].At = at
		}
	}
	b := telemetry.Batch{Stream: "metrics", At: at, Seq: uint64(at.UnixNano()), Samples: samples, Events: events}
	recoveryOK(t, e.reg.writeTrust(t.Context(), func(tx *sql.Tx) error {
		return e.updateCollector(t.Context(), tx, Identity{HostID: testHostID, Generation: 1}, b, e.reg.now())
	}))
	recoveryOK(t, e.EvaluateCollector(t.Context(), testHostID))
}

func TestRulesAtBoundary(t *testing.T) {
	e, _, now := incidentFixture(t)
	activeCollector(t, e, *now)
	start := *now
	samples := []telemetry.Sample{{Metric: "cpu_percent", Value: 90}, {Metric: "memory_used_percent", Value: 90}, {Metric: "disk_used_percent", Device: "root", Value: 85}}
	for i := 0; i <= 310; i += 10 {
		*now = start.Add(time.Duration(i) * time.Second)
		measure(t, e, *now, samples)
	}
	if incidentCount(t, e, "1") != 0 {
		t.Fatal("inclusive thresholds")
	}
	samples[0].Value, samples[1].Value, samples[2].Value = 91, 91, 86
	start = now.Add(10 * time.Second)
	for i := 0; i <= 300; i += 10 {
		if i == 300 {
			*now = start.Add(299 * time.Second)
			measure(t, e, *now, samples)
			if incidentCount(t, e, "rule='cpu'") != 0 {
				t.Fatal("CPU fired early")
			}
		}
		*now = start.Add(time.Duration(i) * time.Second)
		measure(t, e, *now, samples)
		want := 0
		for _, d := range []int{60, 180, 300} {
			if i >= d {
				want++
			}
		}
		if got := incidentCount(t, e, "closed_at IS NULL"); got != want {
			t.Fatalf("%ds: %d want %d", i, got, want)
		}
	}
	last := *now
	for _, sec := range []int{179, 180} {
		*now = last.Add(time.Duration(sec) * time.Second)
		recoveryOK(t, e.EvaluateCollector(t.Context(), testHostID))
		if got := incidentCount(t, e, "closed_at IS NULL"); got != 3+sec/180 {
			t.Fatalf("silence %ds: %d", sec, got)
		}
	}
	*now = now.Add(time.Second)
	measure(t, e, *now, []telemetry.Sample{{Metric: "cpu_percent", Value: 90}})
	if incidentCount(t, e, "closed_at IS NULL") != 2 {
		t.Fatal("missing RAM/disk samples count as recovery")
	}
	registryExec(t, e.reg, "UPDATE hosts SET status='reenroll_required'")
	*now = now.Add(time.Hour)
	recoveryOK(t, e.EvaluateCollector(t.Context(), testHostID))
	if incidentCount(t, e, "closed_at IS NULL") != 0 {
		t.Fatal("waiting host")
	}
}

func TestRulesAtBoundaryGap(t *testing.T) {
	e, _, now := incidentFixture(t)
	activeCollector(t, e, *now)
	samples := []telemetry.Sample{{Metric: "disk_used_percent", Device: "root", Value: 95}}
	start := *now
	for _, sec := range []int{0, 10, 20, 40, 50, 60, 70, 80, 90, 100} {
		*now = start.Add(time.Duration(sec) * time.Second)
		measure(t, e, *now, samples)
		recoveryOK(t, e.EvaluateCollector(t.Context(), testHostID))
		if incidentCount(t, e, "closed_at IS NULL") != sec/100 {
			t.Fatalf("bridged gap at %ds", sec)
		}
	}
	if err := e.SetRule(t.Context(), "admin", Rule{ID: "disk", Enabled: true, Threshold: 101}); err == nil {
		t.Fatal("invalid rule")
	}
	recoveryOK(t, e.SetRule(t.Context(), "admin", Rule{ID: "disk", Threshold: 85, DelaySec: 60}))
	if incidentCount(t, e, "reason='disabled'") != 1 {
		t.Fatal("not disabled")
	}
}

func TestRulesAtBoundaryContainers(t *testing.T) {
	e, _, now := incidentFixture(t)
	activeCollector(t, e, *now)
	start := *now
	docker := telemetry.Event{Kind: "docker_snapshot", Fields: map[string]string{"status": "complete"}}
	f := map[string]string{"instance": "a", "trusted": "true", "health": "unhealthy", "state": "running", "oom": "false"}
	container := telemetry.Event{Kind: "container", Container: "prod.core.1", Fields: f}
	other := telemetry.Event{Kind: "container", Container: "user", Fields: map[string]string{"state": "dead", "oom": "true"}}
	once := telemetry.Event{Kind: "container", Container: "init", Fields: map[string]string{"trusted": "true", "one_shot": "true", "state": "exited", "exit_code": "0"}}
	for i := 0; i <= 120; i += 10 {
		*now = start.Add(time.Duration(i) * time.Second)
		f["restarts"] = strconv.Itoa(10 + min(i/10, 3))
		measure(t, e, *now, nil, docker, container, other, once)
		if got := incidentCount(t, e, "closed_at IS NULL"); got != min(i/30, 1)+i/120 {
			t.Fatalf("%ds: %d", i, got)
		}
	}
	*now = now.Add(10 * time.Second)
	f["state"], f["oom"] = "exited", "true"
	measure(t, e, *now, nil, docker, container)
	if incidentCount(t, e, "closed_at IS NULL") != 4 {
		t.Fatal("exit/oom")
	}
	*now = now.Add(10 * time.Second)
	docker.Fields["status"] = "partial"
	measure(t, e, *now, nil, docker)
	*now = now.Add(180 * time.Second)
	recoveryOK(t, e.EvaluateCollector(t.Context(), testHostID))
	if incidentCount(t, e, "closed_at IS NULL") != 5 {
		t.Fatal("lost host triggered child changes")
	}
	*now = now.Add(time.Second)
	docker.Fields["status"] = "complete"
	measure(t, e, *now, nil, docker)
	if incidentCount(t, e, "reason='deleted'") != 4 {
		t.Fatal("container removal")
	}
}

func TestRulesAtBoundaryRenewal(t *testing.T) {
	e, _, now := incidentFixture(t)
	ctx := t.Context()
	activeCollector(t, e, *now)
	expires := now.Add(14 * 24 * time.Hour)
	recoveryOK(t, e.ObserveCertificate(ctx, "panel", expires))
	if incidentCount(t, e, "1") != 0 {
		t.Fatal("warned at exactly 14 days")
	}
	*now = now.Add(time.Second)
	recoveryOK(t, e.ObserveCertificate(ctx, "panel", expires))
	if incidentCount(t, e, "closed_at IS NULL") != 1 {
		t.Fatal("long cert")
	}
	*now = expires.Add(-8 * 24 * time.Hour)
	for i, state := range []string{"pending", "failed", "ok"} {
		measure(t, e, *now, nil, telemetry.Event{Kind: "collector", Fields: map[string]string{"renewal": state}})
		if got := incidentCount(t, e, "closed_at IS NULL"); got != []int{1, 3, 2}[i] {
			t.Fatalf("%s: %d", state, got)
		}
		*now = now.Add(time.Second)
	}
	registryExec(t, e.reg, "UPDATE credentials SET expires_at=?", now.Add(7*24*time.Hour).Unix())
	recoveryOK(t, e.EvaluateCollector(ctx, testHostID))
	if incidentCount(t, e, "closed_at IS NULL") != 1 {
		t.Fatal("renewal not recovered")
	}
}

func TestRulesRenewalRetry(t *testing.T) {
	e, msg, now := incidentFixture(t)
	activeCollector(t, e, *now)
	for _, state := range []string{"failed", "pending", "failed", "unknown", "ok"} {
		*now = now.Add(10 * time.Second)
		measure(t, e, *now, nil, telemetry.Event{Kind: "collector", Fields: map[string]string{"renewal": state}})
		recoveryOK(t, e.Deliver(t.Context()))
		if state != "ok" && (incidentCount(t, e, "rule='renewal' AND closed_at IS NULL") != 1 || len(msg.sent) != 1) {
			t.Fatalf("%s changed the failed renewal: %v", state, msg.sent)
		}
	}
	if incidentCount(t, e, "rule='renewal' AND reason='recovered'") != 1 || len(msg.sent) != 2 {
		t.Fatal(msg.sent)
	}
}

func TestRulesCoreCertificates(t *testing.T) {
	e, msg, now := incidentFixture(t)
	ctx := t.Context()
	start := *now
	warn := []Problem{
		{Key: "cert:core", Category: "cert", Level: 1, Text: "Серт ядра"},
		{Key: "cert:ca", Category: "cert", Level: 1, Text: "Серт CA"},
		{Key: "cert:service:bot", Category: "cert", Level: 1, Text: "Серт бота"},
		{Key: "cert:node:edge", Category: "cert", Level: 1, Text: "Серт ноды"},
		{Key: "cert:node:missing", Category: "cert", Level: 3, Text: "истёк 2020-01-01"},
		{Key: "money:pending", Category: "money", Level: 1, Text: "платёж"},
	}
	observe := func(problems []Problem, deadline time.Time) {
		t.Helper()
		wire := map[string]any{"generated_at": *now, "problems": problems}
		if !deadline.IsZero() {
			wire["core"] = map[string]any{"cert_not_after": deadline, "ca_not_after": deadline}
			wire["services"] = []map[string]any{{"cert_cn": "bot", "cert_not_after": deadline}}
			wire["certificate_expiries"] = map[string]time.Time{"cert:node:edge": deadline}
		}
		data, err := json.Marshal(wire)
		recoveryOK(t, err)
		var st State
		recoveryOK(t, json.Unmarshal(data, &st))
		recoveryOK(t, e.ObserveCore(ctx, *now, &st, nil))
		recoveryOK(t, e.Deliver(ctx))
	}
	observe(warn, start.Add(20*24*time.Hour))
	if incidentCount(t, e, "rule='cert'") != 0 || len(msg.take()) != 1 {
		t.Fatal("untyped or early Core warning bypassed rule")
	}
	*now = now.Add(30 * time.Second)
	deadline := now.Add(14 * 24 * time.Hour)
	observe(warn, deadline)
	if incidentCount(t, e, "rule='cert'") != 0 {
		t.Fatal("inclusive 14d threshold")
	}
	*now = now.Add(time.Nanosecond)
	observe(warn, deadline)
	if incidentCount(t, e, "source='core' AND rule='cert' AND level=1") != 4 || len(msg.take()) != 4 {
		t.Fatal("missing typed warnings")
	}
	*now = now.Add(30 * time.Second)
	observe(warn[5:], time.Time{})
	if incidentCount(t, e, "rule='cert' AND closed_at IS NULL") != 4 || len(msg.take()) != 0 {
		t.Fatal("missing deadlines are unknown")
	}
	*now = now.Add(30 * time.Second)
	observe(warn[5:], now.Add(50*24*time.Hour))
	if incidentCount(t, e, "rule='cert' AND reason='recovered'") != 4 || len(msg.take()) != 4 {
		t.Fatal("typed renewal didn't recover")
	}
	recoveryOK(t, e.SetRule(ctx, "ivan", Rule{ID: "certificate", Threshold: 45 * 24, Enabled: true}))
	*now = now.Add(30 * time.Second)
	observe(warn[5:], now.Add(40*24*time.Hour))
	if incidentCount(t, e, "rule='cert' AND closed_at IS NULL") != 4 || len(msg.take()) != 4 {
		t.Fatal("edited threshold needs full inventory")
	}
	recoveryOK(t, e.SetRule(ctx, "ivan", Rule{ID: "certificate", Threshold: 45 * 24}))
	*now = now.Add(30 * time.Second)
	observe(warn, now.Add(time.Hour))
	if incidentCount(t, e, "rule='cert' AND reason='disabled'") != 4 || incidentCount(t, e, "closed_at IS NULL") != 1 || len(msg.take()) != 0 {
		t.Fatal("disable ignored or closed unrelated problem")
	}
}

func TestLegacyCoreCertificateLevels(t *testing.T) {
	e, msg, now := incidentFixture(t)
	ctx := t.Context()
	p := Problem{Key: "cert:service:bot", Category: "cert", Level: 1, Text: "Серт бота"}
	st := &State{Problems: []Problem{p}}
	path := filepath.Join(t.TempDir(), "state.json")
	legacy := newTestMonitor(t, &fakeSource{state: st}, msg, path, now)
	legacy.Tick(ctx)
	if len(msg.take()) != 2 {
		t.Fatal("legacy no longer accepts upstream alerts")
	}
	recoveryOK(t, e.ImportLegacy(ctx, path))
	*now = now.Add(time.Second)
	recoveryOK(t, e.ObserveCore(ctx, *now, st, nil))
	if incidentCount(t, e, "rule='cert' AND closed_at IS NULL") != 1 {
		t.Fatal("unknown legacy certificate lost")
	}
	until := now.Add(10 * 24 * time.Hour)
	st.Services = []Service{{CertCN: "bot", CertNotAfter: &until}}
	*now = now.Add(time.Second)
	recoveryOK(t, e.ObserveCore(ctx, *now, st, nil))
	recoveryOK(t, e.Deliver(ctx))
	if len(msg.take()) != 0 {
		t.Fatal("legacy certificate duplicated")
	}
	*now = now.Add(time.Second)
	until = now.Add(-time.Hour)
	st.Problems[0].Level = 3
	recoveryOK(t, e.ObserveCore(ctx, *now, st, nil))
	recoveryOK(t, e.Deliver(ctx))
	if incidentCount(t, e, "object='cert:service:bot' AND rule='cert' AND level=3") != 1 || len(msg.take()) != 1 {
		t.Fatal("lost expiry escalation")
	}
	recoveryOK(t, e.ExportLegacy(ctx, path))
	out, err := os.ReadFile(path)
	recoveryOK(t, err)
	tr := NewTracker()
	recoveryOK(t, tr.UnmarshalJSON(out))
	if item := tr.entries[p.Key]; item == nil || item.SentLevel != 3 || len(tr.entries) != 1 {
		t.Fatal(string(out))
	}
	recoveryOK(t, e.SetRule(ctx, "ivan", Rule{ID: "certificate", Threshold: 336}))
	if incidentCount(t, e, "reason='disabled'") != 1 {
		t.Fatal("disable left imported certificate open")
	}
}

func TestRulesDockerExitOrder(t *testing.T) {
	for _, tc := range []struct {
		name      string
		actions   []string
		state     string
		exit, oom int
	}{
		{"die before stop", []string{"exit", "stop", "start", "restart"}, "running", 0, 0},
		{"stop before die", []string{"stop", "exit", "start"}, "running", 0, 0},
		{"explicit restart", []string{"exit", "start", "restart"}, "running", 0, 0},
		{"stays stopped", []string{"exit", "stop"}, "exited", 0, 0},
		{"crash", []string{"exit"}, "exited", 1, 0},
		{"auto start", []string{"exit", "start"}, "running", 1, 0},
		{"unrelated stop", []string{"exit", "other-stop", "start"}, "running", 1, 0},
		{"crash then planned", []string{"exit", "start", "exit", "stop", "start", "restart"}, "running", 1, 0},
		{"planned then crash", []string{"exit", "stop", "start", "exit", "start"}, "running", 1, 0},
		{"oom then stop", []string{"oom", "exit", "stop", "start"}, "running", 1, 1},
		{"crash then restart", []string{"crash", "start", "restart"}, "running", 1, 0},
		{"crash then stop", []string{"crash", "stop"}, "exited", 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, msg, now := incidentFixture(t)
			activeCollector(t, e, *now)
			docker := telemetry.Event{Kind: "docker_snapshot", Fields: map[string]string{"status": "complete"}}
			container := telemetry.Event{Kind: "container", Container: "api", Fields: map[string]string{"state": tc.state, "trusted": "true", "instance": "a", "oom": "false"}}
			events := []telemetry.Event{docker, container}
			for i := len(tc.actions) - 1; i >= 0; i-- {
				action, instance := tc.actions[i], "a"
				if action == "other-stop" {
					action, instance = "stop", "b"
				}
				fields := map[string]string{"instance": instance}
				if action == "crash" {
					action = "exit"
					fields["exit_code"] = "1"
				}
				events = append(events, telemetry.Event{At: now.Add(time.Duration(i-len(tc.actions)) * time.Millisecond), Container: "api", Kind: action, Fields: fields})
			}
			measure(t, e, *now, nil, events...)
			recoveryOK(t, e.Deliver(t.Context()))
			if incidentCount(t, e, "rule='exit'") != tc.exit || incidentCount(t, e, "rule='oom'") != tc.oom || len(msg.sent) != tc.exit+tc.oom {
				t.Fatal(msg.sent)
			}
			if tc.state == "exited" {
				*now = now.Add(10 * time.Second)
				measure(t, e, *now, nil, docker, container)
				if incidentCount(t, e, "rule='exit' AND closed_at IS NULL") != tc.exit {
					t.Fatal("lost exit status on next tick")
				}
			}
			if tc.name == "stays stopped" {
				*now = now.Add(10 * time.Second)
				measure(t, e, *now, nil, docker, container, telemetry.Event{Kind: "start", Container: "api"}, telemetry.Event{Kind: "exit", Container: "api"})
				if incidentCount(t, e, "rule='exit'") != 1 {
					t.Fatal("stale stop hid later failure")
				}
			}
		})
	}
}

func TestPartialSnapshotRollback(t *testing.T) {
	e, _, now := incidentFixture(t)
	registryExec(t, e.reg, `CREATE TRIGGER reject_job BEFORE INSERT ON outbox BEGIN SELECT RAISE(ABORT,'no space'); END`)
	if e.Observe(t.Context(), Snapshot{"x", *now, true, []Problem{{Key: "x", Level: 1}}}) == nil || incidentCount(t, e, "1") != 0 {
		t.Fatal("non-atomic outbox")
	}
	registryExec(t, e.reg, "DROP TRIGGER reject_job")
	recoveryOK(t, e.reg.Ready(t.Context()))
}

func TestPartialSnapshotSeparateRules(t *testing.T) {
	e, _, now := incidentFixture(t)
	ctx := t.Context()
	s := Snapshot{"probe:1", *now, true, []Problem{{Key: "api", Category: "latency", Level: 1}, {Key: "api", Category: "status", Level: 2}}}
	recoveryOK(t, e.Observe(ctx, s))
	s.At, s.Problems = now.Add(time.Second), s.Problems[1:]
	recoveryOK(t, e.Observe(ctx, s))
	if incidentCount(t, e, "object='api' AND rule='latency' AND reason='recovered'") != 1 || incidentCount(t, e, "object='api' AND rule='status' AND closed_at IS NULL") != 1 {
		t.Fatal("mixed rules")
	}
	recoveryOK(t, e.CloseSource(ctx, s.Source, "disabled"))
	if incidentCount(t, e, "reason='disabled'") != 1 {
		t.Fatal("probe pause")
	}
}

func TestPartialSnapshotCoreMeasurement(t *testing.T) {
	e, _, now := incidentFixture(t)
	ctx := t.Context()
	st := &State{GeneratedAt: *now, Problems: []Problem{{Key: "x", Level: 1}, {Key: "delay", Level: 1, DelaySec: 30}}}
	recoveryOK(t, e.ObserveCore(ctx, *now, st, nil))
	recoveryOK(t, e.ObserveCore(ctx, now.Add(30*time.Second), st, nil))
	if incidentCount(t, e, "closed_at IS NULL") != 1 {
		t.Fatal("aged repeated Core sample")
	}
	recoveryOK(t, e.ObserveCore(ctx, now.Add(time.Minute), &State{}, nil))
	if incidentCount(t, e, "closed_at IS NULL") != 1 {
		t.Fatal("missing problems array closed Core incident")
	}
}

func TestRulesAtBoundarySourceStatus(t *testing.T) {
	e, _, now := incidentFixture(t)
	activeCollector(t, e, *now)
	ctx := t.Context()
	recoveryOK(t, e.SetRule(ctx, "ivan", Rule{ID: "cpu", Enabled: true, Threshold: 80}))
	measure(t, e, *now, []telemetry.Sample{{Metric: "cpu_percent", Value: 81}})
	if incidentCount(t, e, "closed_at IS NULL") != 1 {
		t.Fatal("threshold edit")
	}
	status := telemetry.Event{Kind: "source_status", Fields: map[string]string{"source": "cpu", "status": "unavailable"}}
	*now = now.Add(10 * time.Second)
	measure(t, e, *now, []telemetry.Sample{{Metric: "cpu_percent", Value: 0}}, status)
	if incidentCount(t, e, "closed_at IS NULL") != 1 {
		t.Fatal("unavailable cpu is not healthy")
	}
	*now = now.Add(10 * time.Second)
	status.Fields["status"] = "disabled"
	measure(t, e, *now, nil, status)
	if incidentCount(t, e, "reason='disabled'") != 1 {
		t.Fatal("disabled source left open")
	}
}

func TestRulesAtBoundaryDockerGap(t *testing.T) {
	e, _, now := incidentFixture(t)
	activeCollector(t, e, *now)
	docker := telemetry.Event{Kind: "docker_snapshot", Fields: map[string]string{"status": "complete"}}
	container := telemetry.Event{Kind: "container", Container: "api", Fields: map[string]string{"state": "running", "trusted": "true", "instance": "a", "restarts": "0"}}
	measure(t, e, *now, nil, docker, container)
	docker.Fields["status"] = "partial"
	for range 31 {
		*now = now.Add(10 * time.Second)
		measure(t, e, *now, nil, docker)
	}
	docker.Fields["status"] = "complete"
	container.Fields["restarts"] = "3"
	*now = now.Add(10 * time.Second)
	measure(t, e, *now, nil, docker, container)
	if incidentCount(t, e, "rule='restarts'") != 0 {
		t.Fatal("counted old restarts across Docker outage")
	}
}

func TestLegacyRegistryMigration(t *testing.T) {
	dir := t.TempDir()
	reg := testRegistry(t, dir)
	registryExec(t, reg, `INSERT INTO hosts(id,name) VALUES(?,'alpha')`, testHostID)
	registryExec(t, reg, `DROP TABLE collector_parts; DROP TABLE collector_contact; DROP TABLE probes; DROP TABLE outbox; DROP TABLE incident_comments; DROP TABLE incident_history; DROP TABLE incidents;
		DROP TABLE incident_rules; DROP TABLE incident_snapshots; DROP TABLE incident_imports; DROP TABLE legacy_import; PRAGMA user_version=0`)
	recoveryOK(t, reg.Close())
	reg = testRegistry(t, dir)
	e := NewEngine(reg, &fakeMessenger{}, Config{ChatIDs: []int64{42}})
	list, err := e.Rules(t.Context())
	recoveryOK(t, err)
	var name string
	recoveryOK(t, reg.db.QueryRow("SELECT name FROM hosts WHERE id=?", testHostID).Scan(&name))
	if name != "alpha" || len(list) != 12 {
		t.Fatalf("migration: %v %v", name, list)
	}
	recoveryOK(t, e.Observe(t.Context(), Snapshot{"probe:1", time.Now(), true, []Problem{{Key: "api", Level: 1}}}))
	recoveryOK(t, reg.Close())
	reg = testRegistry(t, dir)
	registryExec(t, reg, "DROP TRIGGER outbox_UPDATE")
	recoveryOK(t, reg.Close())
	if invalid, err := OpenRegistry(t.Context(), dir); err == nil {
		invalid.Close()
		t.Fatal("missing trigger accepted")
	}
}
