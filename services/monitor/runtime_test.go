package monitor

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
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

type startupSource struct {
	reads atomic.Int32
}

func (s *startupSource) State(context.Context) (*State, error) {
	s.reads.Add(1)
	return &State{Problems: []Problem{}}, nil
}

func TestExtendedRuntimeStartupLock(t *testing.T) {
	f := setupEnrollment(t)
	msg := &runtimeMessages{}
	rt := testRuntime(t, f, msg)
	rt.cfg.RegistryDir = f.api.reg.dir
	source := &startupSource{}
	rt.source = source
	var beats atomic.Int32
	rt.heartbeat = func(context.Context) { beats.Add(1) }
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := rt.Run(ctx); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatal("expected registry lock conflict", err)
	}
	if msg.pollers.Load() != 0 || beats.Load() != 0 || source.reads.Load() != 0 || len(msg.take()) != 0 || rt.current.Load() != nil {
		t.Fatal("competing Monitor started")
	}
}

type startupRun struct {
	rt       *Runtime
	msg      runtimeMessages
	source   startupSource
	beats    atomic.Int32
	addr     string
	cancel   context.CancelFunc
	unblock  func()
	canceled chan struct{}
	result   chan error
	done     chan struct{}
}

func blockStartup(t *testing.T, f *enrollmentFixture, grace time.Duration) *startupRun {
	t.Helper()
	run := &startupRun{canceled: make(chan struct{}), result: make(chan error, 1), done: make(chan struct{})}
	rt := testRuntime(t, f, &run.msg)
	run.rt = rt
	rt.cfg.RegistryDir = f.api.reg.dir
	rt.cfg.ChatIDs = []int64{11}
	recoveryOK(t, f.api.reg.Close())
	front, err := newFrontend(rt.cfg)
	recoveryOK(t, err)
	listener, err := net.Listen("tcp", rt.cfg.Listen)
	recoveryOK(t, err)
	t.Cleanup(func() { listener.Close() })
	run.addr = "https://" + listener.Addr().String()
	rt.source = &run.source
	rt.heartbeat = func(ctx context.Context) {
		run.beats.Add(1)
		<-ctx.Done()
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	run.unblock = sync.OnceFunc(func() { close(release) })
	initial := func(ctx context.Context) error {
		close(entered)
		select {
		case <-release:
		case <-ctx.Done():
			close(run.canceled)
			<-release
		}
		err := rt.open(ctx, true)
		run.result <- err
		return err
	}
	ctx, cancel := context.WithCancel(t.Context())
	run.cancel = cancel
	var runErr error
	go func() {
		defer close(run.done)
		runErr = rt.serve(ctx, front, listener, grace, initial)
	}()
	t.Cleanup(func() {
		cancel()
		run.unblock()
		select {
		case <-run.done:
			recoveryOK(t, runErr)
		case <-time.After(5 * time.Second):
			t.Fatal("shutdown stalled")
		}
	})
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("initial open did not start")
	}
	run.assertLocked(t)
	return run
}

func (run *startupRun) assertLocked(t *testing.T) {
	t.Helper()
	lock, err := lockRegistry(t.Context(), run.rt.cfg.RegistryDir, false)
	if lock != nil {
		lock.Close()
	}
	if !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatal("registry lock not held", err)
	}
}

func (run *startupRun) wait(t *testing.T, what string, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for !ready() {
		if time.Now().After(deadline) {
			t.Fatalf("waiting for %s: pollers=%d heartbeat=%d Core reads=%d", what, run.msg.pollers.Load(), run.beats.Load(), run.source.reads.Load())
		}
		time.Sleep(time.Millisecond)
	}
}

func (run *startupRun) workersStarted() bool {
	return run.msg.pollers.Load() > 0 && run.beats.Load() > 0 && run.source.reads.Load() > 0
}

func TestExtendedRuntimeStartup(t *testing.T) {
	t.Run("fast", func(t *testing.T) {
		run := blockStartup(t, setupEnrollment(t), 10*time.Second)
		run.unblock()
		run.wait(t, "workers", run.workersStarted)
		run.rt.live.mu.Lock()
		defer run.rt.live.mu.Unlock()
		if run.rt.current.Load() == nil || !run.rt.live.gap.IsZero() {
			t.Fatal("healthy startup reported an outage")
		}
		for _, m := range run.msg.take() {
			if strings.Contains(m.text, "SQLite") {
				t.Fatal("spurious registry notification", m)
			}
		}
	})
	t.Run("attach", func(t *testing.T) {
		f := setupEnrollment(t)
		registryExec(t, f.api.reg, "INSERT INTO incident_snapshots VALUES('core-view',1,1,0,?)", []byte(`{"problems":[]}`))
		run := blockStartup(t, f, time.Second)
		run.rt.live.mu.Lock()
		defer run.rt.live.mu.Unlock()
		run.unblock()
		run.wait(t, "heartbeat during cache load", func() bool { return run.beats.Load() > 0 })
		if run.rt.current.Load() != nil {
			t.Fatal("published incomplete session")
		}
	})
	for mode, grace := range map[string]time.Duration{"cancel": 10 * time.Millisecond, "cancel-during-grace": 10 * time.Second} {
		t.Run(mode, func(t *testing.T) {
			run := blockStartup(t, setupEnrollment(t), grace)
			if mode == "cancel" {
				run.wait(t, "workers", run.workersStarted)
			}
			run.cancel()
			select {
			case <-run.canceled:
			case <-time.After(3 * time.Second):
				t.Fatal("open did not receive cancellation")
			}
			run.assertLocked(t)
			select {
			case <-run.done:
				t.Fatal("returned before open finished")
			default:
			}
			run.unblock()
			select {
			case <-run.done:
			case <-time.After(5 * time.Second):
				t.Fatal("shutdown stalled")
			}
			if run.rt.current.Load() != nil || mode == "cancel-during-grace" && (run.beats.Load() != 0 || run.msg.pollers.Load() != 0 || run.source.reads.Load() != 0 || len(run.msg.take()) != 0) {
				t.Fatal("started after cancellation")
			}
			lock, err := lockRegistry(t.Context(), run.rt.cfg.RegistryDir, false)
			recoveryOK(t, err)
			recoveryOK(t, lock.Close())
		})
	}
	for _, mode := range []string{"slow", "retry"} {
		t.Run(mode, func(t *testing.T) {
			f := setupEnrollment(t)
			cert, identity := f.enroll(t, "")
			run := blockStartup(t, f, 10*time.Millisecond)
			rt, msg := run.rt, &run.msg
			run.wait(t, "workers", run.workersStarted)
			var alarm []sent
			run.wait(t, "emergency delivery", func() bool {
				alarm = msg.take()
				return len(alarm) > 0
			})
			if len(alarm) != 1 || alarm[0].chat != 11 || !strings.Contains(alarm[0].text, "SQLite") || rt.current.Load() != nil {
				t.Fatal("invalid cold startup", alarm)
			}
			client := http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{
				RootCAs: rootPool(f.api.sylphCA), ServerName: "monitor.sylph.internal", MinVersion: tls.VersionTLS12,
			}}}
			defer client.CloseIdleConnections()
			for _, path := range []string{"/v1/watch/status", "/v1/admin/overview"} {
				resp, err := client.Get(run.addr + path)
				recoveryOK(t, err)
				resp.Body.Close()
				if resp.StatusCode != 503 {
					t.Fatal(path, resp.StatusCode)
				}
			}
			issuer := filepath.Join(rt.cfg.RegistryDir, issuerFile)
			if mode == "retry" {
				recoveryOK(t, os.Rename(issuer, issuer+".offline"))
			}
			run.unblock()
			select {
			case err := <-run.result:
				if mode == "retry" {
					if err == nil || rt.current.Load() != nil {
						t.Fatal("accepted missing issuer")
					}
					run.assertLocked(t)
					recoveryOK(t, os.Rename(issuer+".offline", issuer))
				} else {
					recoveryOK(t, err)
				}
			case <-time.After(4 * time.Second):
				t.Fatal("initial validation stalled")
			}
			run.wait(t, "recovery and Core refresh", func() bool { return rt.current.Load() != nil && run.source.reads.Load() >= 2 })
			run.assertLocked(t)
			reg := rt.current.Load().api.reg
			got, err := reg.Active(t.Context(), cert)
			recoveryOK(t, err)
			if got != identity || msg.pollers.Load() != 1 || run.beats.Load() != 1 || run.source.reads.Load() != 2 {
				t.Fatal("changed identity or duplicate workers", got, msg.pollers.Load(), run.beats.Load(), run.source.reads.Load())
			}
			var gaps, resolved int
			recoveryOK(t, reg.db.QueryRow("SELECT count(*) FROM audit WHERE action='history_gap'").Scan(&gaps))
			recoveryOK(t, reg.db.QueryRow("SELECT count(*) FROM incidents WHERE source='registry' AND closed_at IS NOT NULL").Scan(&resolved))
			if gaps != 1 || resolved != 1 {
				t.Fatal("missing or duplicate outage replay", gaps, resolved)
			}
			rt.deliver(t.Context())
			var recovered int
			for _, m := range msg.take() {
				if strings.Contains(m.text, "SQLite") {
					if !strings.Contains(m.text, "Починилось") {
						t.Fatal("replayed confirmed alarm", m)
					}
					recovered++
				}
			}
			if recovered != 1 {
				t.Fatal("recovery messages", recovered)
			}
		})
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

const brokenBaseline = `INSERT INTO incident_snapshots VALUES('probe:broken',1,1,0,x'00')`

func TestRegistryOutageFailedRecovery(t *testing.T) {
	for _, stage := range []string{"reconcile", "reload", "baseline"} {
		t.Run(stage, func(t *testing.T) {
			f := setupEnrollment(t)
			ctx := t.Context()
			rt := testRuntime(t, f, &runtimeMessages{})
			rt.now = func() time.Time { return f.now.Add(-time.Second) }
			s, err := rt.attach(ctx, f.api)
			recoveryOK(t, err)
			p, err := s.runner.Create(ctx, "admin", sampleProbe())
			recoveryOK(t, err)
			started := make(chan struct{})
			resumed := make(chan ProbeObservation, 1)
			s.runner.lookup = func(ctx context.Context, _, _ string) ([]netip.Addr, error) {
				select {
				case <-started:
					return nil, errors.New("unavailable")
				default:
					close(started)
					<-ctx.Done()
					return nil, ctx.Err()
				}
			}
			warm := s.runner.OnWarm
			s.runner.OnWarm = func(o ProbeObservation, err error) {
				warm(o, err)
				resumed <- o
			}
			s.startRunner(ctx, rt)
			defer s.stopRunner()
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("initial probe did not start")
			}
			rt.fail(errors.New("offline"))
			reg := f.api.reg
			registryExec(t, reg, `DELETE FROM probes`)
			switch stage {
			case "reconcile":
				registryExec(t, reg, `CREATE TEMP TRIGGER fail_gap BEFORE INSERT ON audit WHEN NEW.action='history_gap' BEGIN SELECT RAISE(ABORT,'offline'); END`)
			case "reload":
				registryExec(t, reg, `INSERT INTO probes VALUES('broken',x'00')`)
			case "baseline":
				registryExec(t, reg, brokenBaseline)
			}
			previous := s.done
			rt.checkRegistry(ctx)
			if !s.api.offline.Load() || !rt.outage.active || s.stop == nil || previous == s.done {
				t.Fatal("failed recovery did not restart warm runner")
			}
			select {
			case o := <-resumed:
				if o.ID != p.ID || o.Result.Status != "down" {
					t.Fatal(o)
				}
			case <-s.done:
				t.Fatal("warm runner exited")
			case <-time.After(3 * time.Second):
				t.Fatal("last verified schedule did not execute")
			}
			switch stage {
			case "reconcile":
				registryExec(t, reg, `DROP TRIGGER fail_gap`)
			case "reload":
				registryExec(t, reg, `DELETE FROM probes`)
			case "baseline":
				registryExec(t, reg, `DELETE FROM incident_snapshots WHERE source='probe:broken'`)
			}
			rt.checkRegistry(ctx)
			s.stopRunner()
			if s.api.offline.Load() || len(s.runner.current) != 0 {
				t.Fatal("successful recovery did not install fresh schedule")
			}
			var gaps int
			recoveryOK(t, reg.db.QueryRow(`SELECT count(*) FROM audit WHERE action='history_gap'`).Scan(&gaps))
			if gaps != 1 {
				t.Fatal("recovery audit count", gaps)
			}
		})
	}
}

func TestRegistryOutageInvalidCore(t *testing.T) {
	t.Run("nil", func(t *testing.T) {
		f := setupEnrollment(t)
		ctx := t.Context()
		msg := &runtimeMessages{}
		rt := testRuntime(t, f, msg)
		rt.now = func() time.Time { return f.now }
		s, err := rt.attach(ctx, f.api)
		recoveryOK(t, err)
		rt.fail(errors.New("offline"))
		for range 5 {
			f.now = f.now.Add(30 * time.Second)
			rt.recordCore(ctx, f.now, nil, nil)
		}
		rt.deliver(ctx)
		if got := msg.take(); len(got) != 2 || !strings.Contains(got[0].text, "SQLite") || !strings.Contains(got[1].text, "SQLite") {
			t.Error("invalid responses triggered a link warning", got)
		}
		rt.checkRegistry(ctx)
		defer s.stopRunner()
		if s.api.offline.Load() || rt.live.lost != 5 || incidentCount(t, s.engine, "source='core-link'") != 0 {
			t.Fatal("invalid responses replayed as link failures", rt.live.lost)
		}
	})
	p := Problem{Key: "phantom", Level: 2, Text: "phantom"}
	for name, problems := range map[string][]Problem{
		"duplicate": {p, p},
		"level":     {p, {Key: "bad", Level: 0}},
		"delay":     {p, {Key: "bad", Level: 1, DelaySec: -1}},
	} {
		t.Run(name, func(t *testing.T) {
			f := setupEnrollment(t)
			ctx := t.Context()
			msg := &runtimeMessages{}
			rt := testRuntime(t, f, msg)
			rt.now = func() time.Time { return f.now }
			s, err := rt.attach(ctx, f.api)
			recoveryOK(t, err)
			valid := stateWith(Problem{Key: "existing", Level: 1, Text: "existing"})
			rt.recordCore(ctx, f.now, valid, nil)
			for range 5 {
				f.now = f.now.Add(30 * time.Second)
				rt.recordCore(ctx, f.now, nil, errors.New("timeout"))
			}
			rt.deliver(ctx)
			if len(msg.take()) != 4 {
				t.Fatal("expected open Core and link alarms for both chats")
			}
			rt.fail(errors.New("offline"))
			f.now = f.now.Add(30 * time.Second)
			rt.recordCore(ctx, f.now, stateWith(problems...), nil)
			rt.deliver(ctx)
			if got := msg.take(); len(got) != 2 || !strings.Contains(got[0].text, "SQLite") || !strings.Contains(got[1].text, "SQLite") {
				t.Errorf("phantom transitions: %v", got)
			}
			if v := rt.live.view(f.now, rt.cfg.Interval); !v.incomplete || v.state != valid {
				t.Error("invalid sample replaced the last verified Core view")
			}
			f.now = f.now.Add(30 * time.Second)
			rt.recordCore(ctx, f.now, valid, nil)
			rt.deliver(ctx)
			if got := msg.take(); len(got) != 2 || !strings.Contains(got[0].text, "Починилось") || !strings.Contains(got[1].text, "Починилось") {
				t.Error("expected only link recovery", got)
			}
			rt.checkRegistry(ctx)
			defer s.stopRunner()
			if s.api.offline.Load() || len(rt.outage.queue) != 0 || rt.live.lost != 1 {
				t.Fatalf("replay blocked or loss unrecorded: offline=%t queued=%d lost=%d", s.api.offline.Load(), len(rt.outage.queue), rt.live.lost)
			}
			if incidentCount(t, s.engine, "source='core'") != 1 || incidentCount(t, s.engine, "object='existing' AND closed_at IS NULL") != 1 ||
				incidentCount(t, s.engine, "source='core-link' AND closed_at IS NOT NULL") != 1 {
				t.Fatal("invalid snapshot changed durable incidents")
			}
			if body := f.adminCall(t, "GET", "audit", "", 200); !strings.Contains(body, `"outcome":"lost"`) {
				t.Fatal(body)
			}
		})
	}
}

func TestRegistryOutageCoreCommit(t *testing.T) {
	for _, source := range []string{"core", "core-link"} {
		t.Run(source, func(t *testing.T) {
			f := setupEnrollment(t)
			ctx := t.Context()
			msg := &runtimeMessages{}
			rt := testRuntime(t, f, msg)
			rt.now = func() time.Time { return f.now }
			s, err := rt.attach(ctx, f.api)
			recoveryOK(t, err)
			var cause error
			st := stateWith(Problem{Key: "db", Text: "database down", Level: 2})
			step := func() {
				f.now = f.now.Add(30 * time.Second)
				rt.recordCore(ctx, f.now, st, cause)
			}
			if source == "core-link" {
				st, cause = nil, errors.New("timeout")
				for range 4 {
					step()
				}
			}
			reg := f.api.reg
			registryExec(t, reg, brokenBaseline)
			step()
			if incidentCount(t, s.engine, "source='"+source+"' AND closed_at IS NULL") != 1 {
				t.Fatal("transition did not commit")
			}
			path := filepath.Join(reg.dir, registryFile)
			recoveryOK(t, os.Rename(path, path+".offline"))
			rt.checkRegistry(ctx)
			f.now = f.now.Add(10 * time.Second)
			rt.recordCore(ctx, f.now, st, cause)
			rt.deliver(ctx)
			if got := msg.take(); len(got) != 2 || !strings.Contains(got[0].text, "SQLite") || !strings.Contains(got[1].text, "SQLite") {
				t.Fatal("duplicate committed warning during outage", got)
			}
			recoveryOK(t, os.Rename(path+".offline", path))
			registryExec(t, reg, `DELETE FROM incident_snapshots WHERE source='probe:broken'`)
			rt.checkRegistry(ctx)
			defer s.stopRunner()
			rt.deliver(ctx)
			counts := map[int64]int{}
			for _, m := range msg.take() {
				if !strings.Contains(m.text, "SQLite") {
					counts[m.chat]++
				}
			}
			if s.api.offline.Load() || counts[11] != 1 || counts[22] != 1 {
				t.Fatal("pending durable warnings", counts)
			}
		})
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
