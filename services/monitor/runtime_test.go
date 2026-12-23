package monitor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type runtimeMessages struct {
	fakeMessenger
	pollers atomic.Int32
}

func (m *runtimeMessages) Updates(ctx context.Context, _ int64, _ int) ([]Update, error) {
	m.pollers.Add(1)
	<-ctx.Done()
	return nil, ctx.Err()
}

func testRuntime(t *testing.T, f *enrollmentFixture, msg Messenger) *Runtime {
	t.Helper()
	cfg := *f.cfg
	cfg.Listen = "127.0.0.1:0"
	cfg.RegistryDir = t.TempDir()
	cfg.StatePath = filepath.Join(t.TempDir(), "state.json")
	cfg.Interval = 30 * time.Second
	cfg.ChatIDs = []int64{11, 22}
	cfg.Location = time.UTC
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, healthyStats) }))
	t.Cleanup(store.Close)
	cfg.MetricsURL, cfg.LogsURL = store.URL, store.URL
	return NewRuntime(&cfg, &fakeSource{state: &State{Problems: []Problem{}}}, msg, func(ctx context.Context) { <-ctx.Done() }, slog.New(slog.DiscardHandler))
}

func TestExtendedRuntime(t *testing.T) {
	setBase(t)
	t.Setenv("SYLPH_MONITOR_EXTENDED", "true")
	t.Setenv("SYLPH_MONITOR_INTERVAL", "")
	t.Setenv("SYLPH_MONITOR_REGISTRY_DIR", t.TempDir())
	cfg, err := LoadConfig()
	recoveryOK(t, err)
	if cfg.Interval != 30*time.Second || cfg.RegistryDir != os.Getenv("SYLPH_MONITOR_REGISTRY_DIR") {
		t.Fatal("extended defaults")
	}
	t.Setenv("SYLPH_MONITOR_INTERVAL", "45s")
	cfg, err = LoadConfig()
	recoveryOK(t, err)
	if cfg.Interval != 45*time.Second {
		t.Fatal("lost explicit interval")
	}
	f := setupEnrollment(t)
	msg := &runtimeMessages{}
	rt := testRuntime(t, f, msg)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- rt.Run(ctx) }()
	for msg.pollers.Load() == 0 && ctx.Err() == nil {
		time.Sleep(time.Millisecond)
	}
	cancel()
	recoveryOK(t, <-done)
	if msg.pollers.Load() != 1 {
		t.Fatal("pollers", msg.pollers.Load())
	}
	rt = testRuntime(t, f, msg)
	s, err := rt.attach(t.Context(), f.api)
	recoveryOK(t, err)
	rt.recordCore(t.Context(), f.now, &State{Problems: []Problem{}}, nil)
	for sec := 30; sec <= 150; sec += 30 {
		rt.recordCore(t.Context(), f.now.Add(time.Duration(sec)*time.Second), nil, errors.New("timeout"))
		var count int
		recoveryOK(t, s.api.reg.db.QueryRow("SELECT count(*) FROM incidents WHERE source='core-link'").Scan(&count))
		if (count == 1) != (sec == 150) {
			t.Fatalf("coreAlertAfter=%ds incidents=%d", sec-30, count)
		}
	}
	if body := f.adminCall(t, "GET", "overview", "", 200); !strings.Contains(body, `"stale":true`) || !strings.Contains(body, f.now.Format(time.RFC3339)) {
		t.Fatal(body)
	}
}

func TestExtendedRuntimeStorage(t *testing.T) {
	for _, bad := range []string{"metrics", "logs"} {
		t.Run(bad, func(t *testing.T) {
			f := setupEnrollment(t)
			rt := testRuntime(t, f, &runtimeMessages{})
			down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) }))
			defer down.Close()
			if bad == "metrics" {
				rt.cfg.MetricsURL = down.URL
			} else {
				rt.cfg.LogsURL = down.URL
			}
			s, err := rt.attach(t.Context(), f.api)
			recoveryOK(t, err)
			for _, stream := range []string{"metrics", "logs"} {
				s.checkStorage(t.Context(), stream)
			}
			var source string
			recoveryOK(t, f.api.reg.db.QueryRow("SELECT group_concat(source) FROM incidents WHERE closed_at IS NULL").Scan(&source))
			if source != "storage:"+bad {
				t.Fatal(source)
			}
		})
	}
}

func TestExtendedRuntimeLastCore(t *testing.T) {
	f := setupEnrollment(t)
	ctx := t.Context()
	rt := testRuntime(t, f, &runtimeMessages{})
	_, err := rt.attach(ctx, f.api)
	recoveryOK(t, err)
	st := &State{GeneratedAt: f.now, Problems: []Problem{}, Services: []Service{{Role: "panel", CertCN: "my-panel"}}}
	rt.recordCore(ctx, f.now, st, nil)
	rt.recordCore(ctx, f.now.Add(time.Second), &State{}, nil)
	recoveryOK(t, f.api.reg.Close())
	f.reopen(t)
	rt = testRuntime(t, f, &runtimeMessages{})
	_, err = rt.attach(ctx, f.api)
	recoveryOK(t, err)
	rt.recordCore(ctx, f.now.Add(time.Minute), nil, errors.New("timeout"))
	if body := f.adminCall(t, "GET", "services", "", 200); !strings.Contains(body, "my-panel") || !strings.Contains(body, `"stale":true`) {
		t.Fatal(body)
	}
}

func TestRegistryOutage(t *testing.T) {
	f := setupEnrollment(t)
	ctx := t.Context()
	cert, id := f.enroll(t, "")
	msg := &runtimeMessages{fakeMessenger: fakeMessenger{fail: map[int64]bool{22: true}}}
	rt := testRuntime(t, f, msg)
	s, err := rt.attach(ctx, f.api)
	recoveryOK(t, err)
	p := sampleProbe()
	p.Failures = 1
	created, err := s.runner.Create(ctx, "admin", p)
	recoveryOK(t, err)
	var probes atomic.Int32
	s.runner.lookup = func(context.Context, string, string) ([]netip.Addr, error) {
		probes.Add(1)
		return nil, errors.New("unavailable")
	}
	rt.now = func() time.Time { return f.now }
	reg := s.api.reg
	path := filepath.Join(reg.dir, registryFile)
	recoveryOK(t, os.Rename(path, path+".offline"))
	rt.checkRegistry(ctx)
	f.sendBatch(t, cert, testMetrics(f.now), 503)
	f.call(t, "/collector/renew", nil, cert, 503, nil)
	f.adminCall(t, "PATCH", "hosts/"+id.HostID, `{"logs_allowed":false}`, 503)
	f.adminCall(t, "GET", "logs", "", 503)
	if body := f.adminCall(t, "GET", "overview", "", 200); !strings.Contains(body, `"registry":{"status":"down"`) || !strings.Contains(body, `"stale":true`) {
		t.Fatal(body)
	}
	s.runner.dispatch(ctx)
	s.runner.jobs.Wait()
	if probes.Load() == 0 {
		t.Fatal("probesOnWarmFailure=0")
	}
	rt.deliver(ctx)
	rt.deliver(ctx)
	if got := msg.take(); len(got) != 2 || got[0].chat != 11 || got[1].chat != 11 {
		t.Fatal(got)
	}
	recoveryOK(t, os.Rename(path+".offline", path))
	f.now = f.now.Add(time.Second)
	msg.fail = nil
	rt.checkRegistry(ctx)
	defer s.stopRunner()
	rt.deliver(ctx)
	var retries, recovered int
	for _, m := range msg.take() {
		if strings.Contains(m.text, "Починилось") {
			recovered++
		} else if m.chat == 22 {
			retries++
		} else {
			t.Fatal("duplicate", m)
		}
	}
	if retries != 2 || recovered != 2 {
		t.Fatal(retries, recovered)
	}
	if body := f.adminCall(t, "GET", "checks", "", 200); !strings.Contains(body, created.ID) || !strings.Contains(body, `"status":"down"`) {
		t.Fatal(body)
	}
	if body := f.adminCall(t, "GET", "audit", "", 200); !strings.Contains(body, "history_gap") {
		t.Fatal(body)
	}
	if _, err := reg.Active(ctx, cert); err != nil {
		t.Fatal(err)
	}
}

func TestRegistryOutageReadOnly(t *testing.T) {
	f := setupEnrollment(t)
	ctx := t.Context()
	rt := testRuntime(t, f, &runtimeMessages{})
	s, err := rt.attach(ctx, f.api)
	recoveryOK(t, err)
	s.startRunner(ctx, rt)
	defer s.stopRunner()
	registryExec(t, f.api.reg, `PRAGMA query_only=ON`)
	rt.recordCore(ctx, f.now.Add(time.Second), &State{Problems: []Problem{}}, nil)
	if !s.api.offline.Load() {
		t.Fatal("read-only DB admitted changes")
	}
	rt.checkRegistry(ctx)
	if !s.api.offline.Load() || s.stop == nil {
		t.Fatal("warm runner stopped before writes returned")
	}
}

func TestRegistryOutageProbeCommit(t *testing.T) {
	for _, next := range []string{"down", "up"} {
		t.Run(next, func(t *testing.T) {
			f := setupEnrollment(t)
			ctx := t.Context()
			msg := &runtimeMessages{}
			rt := testRuntime(t, f, msg)
			rt.now = func() time.Time { return f.now }
			s, err := rt.attach(ctx, f.api)
			recoveryOK(t, err)
			s.runner.lookup = func(context.Context, string, string) ([]netip.Addr, error) {
				t.Error("unexpected probe dispatch")
				return nil, errors.New("offline")
			}
			p := sampleProbe()
			p.Failures = 1
			created, err := s.runner.Create(ctx, "admin", p)
			recoveryOK(t, err)
			step := func(status string) {
				t.Helper()
				f.now = f.now.Add(15 * time.Second)
				result := Result{At: f.now, Status: status}
				if status == "down" {
					result.Reason = "timeout"
				}
				s.runner.finish(ctx, s.runner.current[created.ID], result)
			}
			step("down")
			rt.deliver(ctx)
			if got := msg.take(); len(got) != 2 || got[0].chat == got[1].chat {
				t.Fatalf("initial delivery: %v", got)
			}
			var acked int
			recoveryOK(t, f.api.reg.db.QueryRow("SELECT count(*) FROM outbox WHERE sent_at IS NOT NULL").Scan(&acked))
			if acked != 2 {
				t.Fatal("missing durable ACKs", acked)
			}
			path := filepath.Join(f.api.reg.dir, registryFile)
			recoveryOK(t, os.Rename(path, path+".offline"))
			if next == "down" {
				rt.checkRegistry(ctx)
			}
			msg.fail = map[int64]bool{22: true}
			step(next)
			step(next)
			f.now = f.now.Add(time.Second)
			rt.deliver(ctx)
			rt.deliver(ctx)
			want := 1
			if next == "up" {
				want++
			}
			got := msg.take()
			if len(got) != want || !strings.Contains(got[0].text, "SQLite") || next == "up" && (!strings.Contains(got[1].text, "Починилось") || !strings.Contains(got[1].text, p.Name)) {
				t.Fatalf("warm messages: %v", got)
			}
			for _, m := range got {
				if m.chat != 11 {
					t.Fatal(m)
				}
			}
			msg.fail = nil
			recoveryOK(t, os.Rename(path+".offline", path))
			rt.checkRegistry(ctx)
			defer s.stopRunner()
			rt.deliver(ctx)
			rt.deliver(ctx)
			var retries, resolved int
			restored := map[int64]int{}
			for _, m := range msg.take() {
				if strings.Contains(m.text, "SQLite") && strings.Contains(m.text, "Починилось") {
					restored[m.chat]++
					continue
				}
				if m.chat != 22 {
					t.Fatal("replayed confirmed message", m)
				}
				switch {
				case strings.Contains(m.text, "SQLite"):
					retries++
				case strings.Contains(m.text, p.Name) && strings.Contains(m.text, "Починилось"):
					resolved++
				default:
					t.Fatal("duplicate warning", m)
				}
			}
			if retries != 1 || resolved != want-1 || restored[11] != 1 || restored[22] != 1 {
				t.Fatal(retries, resolved, restored)
			}
			var opened, closed int
			recoveryOK(t, f.api.reg.db.QueryRow("SELECT count(*),count(closed_at) FROM incidents WHERE source=?", "probe:"+created.ID).Scan(&opened, &closed))
			if opened != 1 || closed != want-1 {
				t.Fatalf("incidents: opened=%d closed=%d", opened, closed)
			}
		})
	}
}

func TestRegistryOutageCold(t *testing.T) {
	f := setupEnrollment(t)
	m := &runtimeMessages{}
	rt := testRuntime(t, f, m)
	rt.cfg.RegistryDir = f.api.reg.dir
	recoveryOK(t, f.api.reg.Close())
	path := filepath.Join(rt.cfg.RegistryDir, registryFile)
	recoveryOK(t, os.Rename(path, path+".offline"))
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- rt.Run(ctx) }()
	for len(m.take()) == 0 && ctx.Err() == nil {
		time.Sleep(10 * time.Millisecond)
	}
	if rt.current.Load() != nil || ctx.Err() != nil {
		t.Fatal("cold outage started probes or missed SQLite alarm")
	}
	recoveryOK(t, os.Rename(path+".offline", path))
	for rt.current.Load() == nil && ctx.Err() == nil {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	recoveryOK(t, <-done)
	if rt.current.Load() == nil {
		t.Fatal("no fresh state after recovery")
	}
}

func TestRegistryOutageBound(t *testing.T) {
	f := setupEnrollment(t)
	rt := testRuntime(t, f, &runtimeMessages{})
	rt.fail(errors.New("SQLite unavailable"))
	for i := range 1200 {
		rt.recordCore(t.Context(), f.now.Add(time.Duration(i)*30*time.Second), nil, errors.New("timeout"))
	}
	if len(rt.outage.queue) > 1024 || rt.outage.lost == 0 || rt.outage.queue[0].snapshot.Source != "registry" {
		t.Fatal(len(rt.outage.queue), rt.outage.lost)
	}
	var alarms int
	for _, item := range rt.outage.queue {
		alarms += len(item.alerts)
	}
	if alarms != 2 {
		t.Fatalf("lost critical transitions to steady-state observations: %d", alarms)
	}
}

func TestRegistryOutageCoreChatReplay(t *testing.T) {
	f := setupEnrollment(t)
	ctx := t.Context()
	msg := &runtimeMessages{fakeMessenger: fakeMessenger{fail: map[int64]bool{22: true}}}
	rt := testRuntime(t, f, msg)
	s, err := rt.attach(ctx, f.api)
	recoveryOK(t, err)
	rt.fail(errors.New("offline"))
	for i := 1; i <= 5; i++ {
		rt.recordCore(ctx, f.now.Add(time.Duration(i)*30*time.Second), nil, errors.New("timeout"))
	}
	rt.recordCore(ctx, f.now.Add(180*time.Second), stateWith(Problem{Key: "a", Level: 1, Text: "first"}, Problem{Key: "b", Level: 2, Text: "second"}), nil)
	rt.deliver(ctx)
	if got := msg.take(); len(got) != 5 {
		t.Fatal(got)
	}
	msg.fail = nil
	rt.checkRegistry(ctx)
	defer s.stopRunner()
	rt.deliver(ctx)
	var counts [2]int
	for _, m := range msg.take() {
		if m.chat == 11 {
			counts[0]++
		} else {
			counts[1]++
		}
	}
	if counts != [2]int{1, 6} {
		t.Fatal(counts)
	}
}
