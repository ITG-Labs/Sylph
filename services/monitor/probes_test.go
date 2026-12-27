package monitor

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"
)

func TestProbeSchedule(t *testing.T) {
	r, now := probeRunner(t)
	ctx := t.Context()
	for _, bad := range []func(*Probe){
		func(p *Probe) { p.IntervalSec = 14 }, func(p *Probe) { p.TimeoutSec = 0 }, func(p *Probe) { p.TimeoutSec = 15 },
		func(p *Probe) { p.IntervalSec = 60; p.TimeoutSec = 31 }, func(p *Probe) { p.Failures = 0 }, func(p *Probe) { p.Failures = 11 },
		func(p *Probe) { p.Kind = "ssh" }, func(p *Probe) { p.Target = "localhost:22" }, func(p *Probe) { p.MaxMS = -1 },
		func(p *Probe) { p.Kind = "http"; p.Target = "http://api.example.com"; p.Expected = "600" },
		func(p *Probe) { p.Kind = "dns"; p.Target = "api.example.com"; p.Expected = "127.0.0.1" },
	} {
		p := sampleProbe()
		bad(&p)
		if _, err := r.Create(ctx, "admin", p); !errors.Is(err, errInvalidData) {
			t.Fatalf("created %+v: %v", p, err)
		}
	}
	p := sampleProbe()
	p.Enabled = false
	s, err := r.Create(ctx, "admin", p)
	recoveryOK(t, err)
	var calls int
	r.lookup = func(context.Context, string, string) ([]netip.Addr, error) {
		calls++
		return probeIPs("8.8.8.8"), nil
	}
	tick := func() {
		r.dispatch(ctx)
		r.jobs.Wait()
	}
	tick()
	if calls != 0 || len(r.history) != 0 {
		t.Fatal("paused check executed")
	}
	p = s.Probe
	p.Enabled = true
	s, err = r.Update(ctx, "admin", p, s.Revision)
	recoveryOK(t, err)
	if _, err = r.Update(ctx, "admin", p, s.Revision-1); !errors.Is(err, errMismatch) {
		t.Fatal(err)
	}
	tick()
	*now = now.Add(14 * time.Second)
	tick()
	if calls != 1 || incidentCount(t, r.engine, "closed_at IS NULL") != 0 {
		t.Fatal("early failure threshold", calls)
	}
	*now = now.Add(time.Second)
	tick()
	if calls != 2 || incidentCount(t, r.engine, "closed_at IS NULL") != 1 {
		t.Fatal("missed threshold", calls)
	}
	r.dial = func(context.Context, string, string) (net.Conn, error) {
		a, b := net.Pipe()
		b.Close()
		return a, nil
	}
	*now = now.Add(15 * time.Second)
	tick()
	if incidentCount(t, r.engine, "reason='recovered'") != 1 {
		t.Fatal("missing recovery")
	}
	got, err := r.List(ctx)
	recoveryOK(t, err)
	if len(got) != 1 || got[0].Last.Status != "up" || got[0].Consecutive != 0 {
		t.Fatal(got)
	}
	days := got[0].Days
	var executed, successful, covered int
	for _, d := range days {
		executed += d.Executed
		successful += d.Successful
		covered += d.CoveredSec
	}
	if len(days) != 30 || executed != 3 || successful != 1 || covered != 45 {
		t.Fatal(days)
	}
	*now = now.Add(31 * 24 * time.Hour)
	got, err = r.List(ctx)
	recoveryOK(t, err)
	for _, d := range got[0].Days {
		if d.Executed != 0 {
			t.Fatal("old result retained", d)
		}
	}
}

func TestProbeScheduleLate(t *testing.T) {
	for _, action := range []string{"pause", "delete", "replace"} {
		t.Run(action, func(t *testing.T) {
			r, now := probeRunner(t)
			ctx := t.Context()
			p := sampleProbe()
			p.Failures = 1
			s, err := r.Create(ctx, "admin", p)
			recoveryOK(t, err)
			r.dispatch(ctx)
			r.jobs.Wait()
			if incidentCount(t, r.engine, "closed_at IS NULL") != 1 {
				t.Fatal("no incident")
			}
			start, release := make(chan struct{}), make(chan struct{})
			r.dial = func(context.Context, string, string) (net.Conn, error) {
				close(start)
				<-release
				return nil, errors.New("late")
			}
			*now = now.Add(15 * time.Second)
			r.dispatch(ctx)
			<-start
			if action == "delete" {
				err = r.Delete(ctx, "admin", s.ID, s.Revision)
			} else {
				p = s.Probe
				if action == "replace" {
					p.Target = "api.example.com:8443"
				} else {
					p.Enabled = false
				}
				_, err = r.Update(ctx, "admin", p, s.Revision)
			}
			close(release)
			recoveryOK(t, err)
			r.jobs.Wait()
			got, err := r.List(ctx)
			recoveryOK(t, err)
			if action == "delete" && len(got) != 0 || action != "delete" && (len(got) != 1 || got[0].Last != nil && got[0].Last.At.Equal(*now)) {
				t.Fatal(got)
			}
			if incidentCount(t, r.engine, "reason IN ('disabled','deleted')") != 1 || incidentCount(t, r.engine, "closed_at IS NULL") != 0 {
				t.Fatal("late incident")
			}
			var pending int
			recoveryOK(t, r.engine.reg.db.QueryRow("SELECT count(*) FROM outbox WHERE sent_at IS NULL").Scan(&pending))
			if pending != 0 {
				t.Fatal("pending jobs", pending)
			}
		})
	}
}

func TestProbeScheduleRestart(t *testing.T) {
	r, now := probeRunner(t)
	ctx := t.Context()
	_, err := r.Create(ctx, "admin", sampleProbe())
	recoveryOK(t, err)
	r.dispatch(ctx)
	r.jobs.Wait()
	r2 := NewRunner(r.engine, nil)
	r2.lookup, r2.dial = r.lookup, r.dial
	recoveryOK(t, r2.reload(ctx))
	r2.dispatch(ctx)
	r2.jobs.Wait()
	if incidentCount(t, r.engine, "closed_at IS NULL") != 0 {
		t.Fatal("duplicate observation")
	}
	*now = now.Add(15 * time.Second)
	r2.dispatch(ctx)
	r2.jobs.Wait()
	if incidentCount(t, r.engine, "closed_at IS NULL") != 1 {
		t.Fatal("lost failure streak")
	}
}

func TestProbeScheduleGaps(t *testing.T) {
	r, now := probeRunner(t)
	ctx := t.Context()
	p := sampleProbe()
	_, err := r.Create(ctx, "admin", p)
	recoveryOK(t, err)
	tick := func(delay time.Duration) {
		*now = now.Add(delay)
		r.dispatch(ctx)
		r.jobs.Wait()
	}
	tick(0)
	tick(time.Hour)
	if incidentCount(t, r.engine, "closed_at IS NULL") != 0 {
		t.Fatal("counted failures across outage")
	}
	tick(15 * time.Second)
	r.lookup = func(context.Context, string, string) ([]netip.Addr, error) { return probeIPs("10.0.0.1"), nil }
	tick(15 * time.Second)
	if incidentCount(t, r.engine, "closed_at IS NULL") != 1 {
		t.Fatal("blocked address resolved incident")
	}
	p.Kind, p.Target = "icmp", "api.example.com"
	_, err = r.Create(ctx, "admin", p)
	recoveryOK(t, err)
	r.lookup = func(context.Context, string, string) ([]netip.Addr, error) { return probeIPs("8.8.8.8"), nil }
	tick(0)
	list, err := r.List(ctx)
	recoveryOK(t, err)
	for _, s := range list {
		want, status := 3, "unknown"
		if s.Kind == "icmp" {
			want, status = 0, "unsupported"
		}
		total := 0
		for _, d := range s.Days {
			total += d.Executed
		}
		if total != want || s.Last.Status != status || s.Consecutive != 0 {
			t.Fatal(s)
		}
	}
}

func TestProbeResultsWarm(t *testing.T) {
	r, now := probeRunner(t)
	ctx := t.Context()
	p := sampleProbe()
	p.Failures = 1
	s, err := r.Create(ctx, "admin", p)
	recoveryOK(t, err)
	var warm []ProbeObservation
	r.OnWarm = func(o ProbeObservation, err error) {
		if err == nil {
			t.Error("missing outage cause")
		}
		warm = append(warm, o)
	}
	registryExec(t, r.engine.reg, `CREATE TRIGGER fail_probe BEFORE UPDATE ON probes BEGIN SELECT RAISE(ABORT,'offline'); END`)
	r.dispatch(ctx)
	r.jobs.Wait()
	registryExec(t, r.engine.reg, "DROP TRIGGER fail_probe")
	*now = now.Add(15 * time.Second)
	r.dispatch(ctx)
	r.jobs.Wait()
	if len(warm) != 2 || len(warm[0].Snapshot.Problems) != 1 || warm[0].Snapshot.Source != "probe:"+s.ID || incidentCount(t, r.engine, "1") != 0 {
		t.Fatal(warm)
	}
	for _, o := range warm {
		recoveryOK(t, r.Reconcile(ctx, o, []int64{12}))
	}
	recoveryOK(t, r.Reconcile(ctx, warm[0], nil))
	got, err := r.List(ctx)
	recoveryOK(t, err)
	var pending int
	recoveryOK(t, r.engine.reg.db.QueryRow("SELECT count(*) FROM outbox WHERE sent_at IS NULL").Scan(&pending))
	if pending != 0 || incidentCount(t, r.engine, "closed_at IS NULL") != 1 || got[0].Last.At != *now {
		t.Fatal(got, pending)
	}
}

func TestProbeResultsReplay(t *testing.T) {
	r, now := probeRunner(t)
	ctx := t.Context()
	p := sampleProbe()
	p.Failures = 1
	s, err := r.Create(ctx, "admin", p)
	recoveryOK(t, err)
	o := s.observe(Result{At: *now, Status: "down", Reason: "timeout"})
	bad := o
	bad.Snapshot.Source = "core"
	if err := r.Reconcile(ctx, bad, nil); !errors.Is(err, errInvalidData) {
		t.Fatalf("wrong source: %v", err)
	}
	s.Enabled = false
	s, err = r.Update(ctx, "admin", s.Probe, s.Revision)
	recoveryOK(t, err)
	s.Enabled = true
	_, err = r.Update(ctx, "admin", s.Probe, s.Revision)
	recoveryOK(t, err)
	recoveryOK(t, r.Reconcile(ctx, o, nil))
	list, err := r.List(ctx)
	recoveryOK(t, err)
	if list[0].Last != nil || incidentCount(t, r.engine, "1") != 0 {
		t.Fatal("stale replay", list)
	}
}

func TestProbeScheduleWorkers(t *testing.T) {
	r, _ := probeRunner(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	for i := 0; i < 10; i++ {
		_, err := r.Create(ctx, "admin", sampleProbe())
		recoveryOK(t, err)
	}
	start := make(chan struct{}, 10)
	release := make(chan struct{})
	var calls atomic.Int32
	r.dial = func(ctx context.Context, _, _ string) (net.Conn, error) {
		calls.Add(1)
		start <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
		return nil, errors.New("failed")
	}
	writing := make(chan []metricRow, 10)
	r.write = func(ctx context.Context, rows []metricRow) error {
		writing <- rows
		<-ctx.Done()
		return ctx.Err()
	}
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	for i := 0; i < 8; i++ {
		select {
		case <-start:
		case <-time.After(5 * time.Second):
			t.Fatal("no worker")
		}
	}
	if calls.Load() != 8 {
		t.Fatal(calls.Load())
	}
	close(release)
	select {
	case rows := <-writing:
		if len(rows) != 2 || rows[0].Metric["__name__"] != "probe_duration_ms" || rows[1].Metric["__name__"] != "probe_available" || rows[1].Values[0] != 0 || rows[1].Metric["probe_id"] == "" || len(rows[1].Metric) != 2 {
			t.Fatal(rows)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no history")
	}
	list, err := r.List(ctx)
	recoveryOK(t, err)
	var live int
	for _, s := range list {
		if s.Last != nil {
			live++
		}
	}
	if live == 0 {
		t.Fatal("blocked by Victoria")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestProbeScheduleMigration(t *testing.T) {
	for _, broken := range []bool{false, true} {
		dir := t.TempDir()
		reg := testRegistry(t, dir)
		registryExec(t, reg, `DROP TABLE collector_parts; DROP TABLE collector_contact; DROP TABLE probes; PRAGMA user_version=1; UPDATE incident_rules SET threshold=83 WHERE id='cpu'`)
		if broken {
			registryExec(t, reg, `DROP TRIGGER incident_rules_UPDATE; CREATE TRIGGER incident_rules_UPDATE AFTER UPDATE ON incident_rules BEGIN SELECT 1; END`)
		}
		recoveryOK(t, reg.Close())
		if broken {
			if bad, err := OpenRegistry(t.Context(), dir); err == nil {
				bad.Close()
				t.Fatal("corrupt revision 1 accepted")
			}
			continue
		}
		reg = testRegistry(t, dir)
		var threshold, version int
		recoveryOK(t, reg.db.QueryRow("SELECT threshold FROM incident_rules WHERE id='cpu'").Scan(&threshold))
		recoveryOK(t, reg.db.QueryRow("PRAGMA user_version").Scan(&version))
		if threshold != 83 || version != len(registrySchemas)-1 {
			t.Fatal(threshold, version)
		}
		registryExec(t, reg, "DROP TRIGGER probes_UPDATE")
		recoveryOK(t, reg.Close())
		if bad, err := OpenRegistry(t.Context(), dir); err == nil {
			bad.Close()
			t.Fatal("missing probe trigger accepted")
		}
	}
}
