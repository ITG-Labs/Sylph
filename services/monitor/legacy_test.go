package monitor

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLegacyRollbackBeforeFirstImport(t *testing.T) {
	ctx := t.Context()
	e, _, _ := incidentFixture(t)
	dir, path := e.reg.dir, filepath.Join(t.TempDir(), "state.json")
	recoveryOK(t, os.WriteFile(path, []byte("original"), 0600))
	recoveryOK(t, e.reg.Close())
	if ExportLegacy(ctx, dir, path) == nil {
		t.Fatal("empty registry replaced the legacy tracker")
	}
	data, err := os.ReadFile(path)
	recoveryOK(t, err)
	if string(data) != "original" {
		t.Fatal("changed original")
	}
}

func TestLegacyReturnKeepsRecoveryPerChat(t *testing.T) {
	ctx := t.Context()
	e, msg, now := incidentFixture(t)
	cfg := Config{ChatIDs: []int64{11, 22, 33}}
	e = NewEngine(e.reg, msg, cfg)
	dir, path := e.reg.dir, filepath.Join(t.TempDir(), "state.json")
	p := Problem{Key: "node:17", Category: "node", Level: 1, Text: "node"}
	clear := stateWith([]Problem{}...)
	recoveryOK(t, e.ObserveCore(ctx, *now, stateWith(p), nil))
	msg.fail = map[int64]bool{33: true}
	if e.Deliver(ctx) == nil || len(msg.take()) != 2 {
		t.Fatal("expected two successful problem notifications")
	}
	*now = now.Add(time.Second)
	recoveryOK(t, e.ObserveCore(ctx, *now, clear, nil))
	msg.fail[22] = true
	if e.Deliver(ctx) == nil {
		t.Fatal("missing recovery failure")
	}
	if got := msg.take(); len(got) != 1 || got[0] != (sent{11, "🟢 Починилось: node"}) {
		t.Fatal(got)
	}
	*now = now.Add(time.Second)
	recoveryOK(t, e.ObserveCore(ctx, *now, stateWith(p), nil))
	*now = now.Add(time.Second)
	recoveryOK(t, e.ObserveCore(ctx, *now, clear, nil))
	recoveryOK(t, e.reg.Close())
	recoveryOK(t, ExportLegacy(ctx, dir, path))
	*now = now.Add(time.Minute)
	msg.fail = nil
	legacy := newTestMonitor(t, &fakeSource{state: clear}, msg, path, now)
	legacy.Tick(ctx)
	if got := msg.take(); len(got) != 0 {
		t.Fatal("closed incidents replayed in legacy", got)
	}
	for range 2 {
		recoveryOK(t, ReconcileLegacy(ctx, dir, path))
	}
	e = NewEngine(testRegistry(t, dir), msg, cfg)
	recoveryOK(t, e.ObserveCore(ctx, *now, clear, nil))
	recoveryOK(t, e.Deliver(ctx))
	recoveryOK(t, e.Deliver(ctx))
	if got := msg.take(); len(got) != 1 || got[0] != (sent{22, "🟢 Починилось: node"}) {
		t.Fatalf("want only chat 22's outstanding recovery, got %v", got)
	}
	if incidentCount(t, e, "source='core' AND reason='recovered'") != 2 {
		t.Fatal("lost incident history")
	}
	var sentRows int
	recoveryOK(t, e.reg.db.QueryRow("SELECT count(*) FROM outbox WHERE sent_at IS NOT NULL").Scan(&sentRows))
	if sentRows != 4 {
		t.Fatal("lost per-chat history", sentRows)
	}
}

func TestLegacyReturnKeepsImportedRecovery(t *testing.T) {
	ctx := t.Context()
	e, msg, now := incidentFixture(t)
	dir, path := e.reg.dir, filepath.Join(t.TempDir(), "state.json")
	p := Problem{Key: "node:17", Category: "node", Level: 1, Text: "node"}
	tr := NewTracker()
	tr.Step(now.Add(-time.Minute), []Problem{p})
	data, err := tr.MarshalJSON()
	recoveryOK(t, err)
	recoveryOK(t, os.WriteFile(path, data, 0600))
	recoveryOK(t, e.ImportLegacy(ctx, path))
	*now = now.Add(time.Minute)
	link := Problem{Key: CoreUnreachableKey, Category: "core", Level: 2, Text: "link"}
	recoveryOK(t, e.ObserveSilent(ctx, Snapshot{"core-link", *now, true, []Problem{link}}))
	*now = now.Add(time.Second)
	recoveryOK(t, e.ObserveCore(ctx, *now, stateWith([]Problem{}...), nil))
	var pending int
	recoveryOK(t, e.reg.db.QueryRow("SELECT count(*) FROM outbox WHERE level=0 AND sent_at IS NULL").Scan(&pending))
	if pending != 2 {
		t.Fatal("missing recovery setup", pending)
	}
	recoveryOK(t, e.reg.Close())
	recoveryOK(t, ExportLegacy(ctx, dir, path))
	recoveryOK(t, ReconcileLegacy(ctx, dir, path))
	e.reg = testRegistry(t, dir)
	recoveryOK(t, e.Deliver(ctx))
	recoveryOK(t, e.reg.Close())
	recoveryOK(t, ReconcileLegacy(ctx, dir, path))
	e.reg = testRegistry(t, dir)
	recoveryOK(t, e.Deliver(ctx))
	if got := msg.take(); len(got) != 2 || got[0].text != "🟢 Починилось: link" || got[1].text != "🟢 Починилось: node" {
		t.Fatal("missing or repeated recovery", got)
	}
}

func TestLegacyReturnReconcilesCoreOnly(t *testing.T) {
	ctx := t.Context()
	e, msg, now := incidentFixture(t)
	dir, path := e.reg.dir, filepath.Join(t.TempDir(), "state.json")
	a := Problem{Key: "node:5", Category: "node", Level: 1, Text: "node"}
	b := Problem{Key: "cron", Category: "cron", Level: 1, Text: "cron"}
	c := Problem{Key: "bot", Category: "service", Level: 2, Text: "bot"}
	pending := Problem{Key: "queued", Category: "service", Level: 1, Text: "queued"}
	src := &fakeSource{state: stateWith(a, b)}
	legacy := newTestMonitor(t, src, msg, path, now)
	legacy.Tick(ctx)
	if len(msg.take()) != 4 {
		t.Fatal("legacy setup")
	}
	recoveryOK(t, e.ImportLegacy(ctx, path))
	*now = now.Add(time.Second)
	recoveryOK(t, e.ObserveCore(ctx, *now, stateWith(a, b, pending), nil))
	recoveryOK(t, e.Observe(ctx, Snapshot{"probe:other", *now, true, []Problem{c}}))
	var original string
	recoveryOK(t, e.reg.db.QueryRow("SELECT id FROM incidents WHERE object='node:5'").Scan(&original))
	recoveryOK(t, e.Take(ctx, "admin", original))
	recoveryOK(t, e.reg.Close())
	recoveryOK(t, ExportLegacy(ctx, dir, path))
	a.Level = 2
	src.set(stateWith(a, c), nil)
	*now = now.Add(time.Minute)
	legacy = newTestMonitor(t, src, msg, path, now)
	legacy.Tick(ctx)
	if got := msg.take(); len(got) != 6 {
		t.Fatalf("want legacy recovery, escalation and new problem: %v", got)
	}
	recoveryOK(t, ExportLegacy(ctx, dir, path+".manual"))
	e.reg = testRegistry(t, dir)
	recoveryOK(t, e.ImportLegacy(ctx, path))
	if incidentCount(t, e, "source='core' AND object='cron' AND closed_at IS NULL") != 1 {
		t.Fatal("ordinary restart re-imported state")
	}
	if ReconcileLegacy(ctx, dir, path) == nil {
		t.Fatal("allowed concurrent import")
	}
	recoveryOK(t, e.reg.Close())
	recoveryOK(t, os.WriteFile(path+".broken", []byte("null"), 0600))
	for _, invalid := range []string{path + ".missing", path + ".broken"} {
		if ReconcileLegacy(ctx, dir, invalid) == nil {
			t.Fatal("invalid transition accepted")
		}
	}
	for range 2 {
		recoveryOK(t, ReconcileLegacy(ctx, dir, path))
	}
	e.reg = testRegistry(t, dir)
	*now = now.Add(time.Second)
	recoveryOK(t, e.ObserveCore(ctx, *now, src.state, nil))
	recoveryOK(t, e.Deliver(ctx))
	if got := msg.take(); len(got) != 1 || got[0].text == "" {
		t.Fatalf("wanted only queued probe, got %v", got)
	}
	if incidentCount(t, e, "source='core' AND delivered_level=2 AND closed_at IS NULL") != 2 ||
		incidentCount(t, e, "source='core' AND object='cron' AND reason='recovered'") != 1 ||
		incidentCount(t, e, "source='probe:other' AND delivered_level=2 AND closed_at IS NULL") != 1 ||
		incidentCount(t, e, "source='core' AND object='node:5' AND owner='admin' AND status='working'") != 1 {
		t.Fatal("lost history, ownership, or delivery state")
	}
	*now = now.Add(time.Minute)
	recoveryOK(t, e.ObserveCore(ctx, *now, stateWith(a), nil))
	recoveryOK(t, e.Deliver(ctx))
	if got := msg.take(); len(got) != 1 || got[0].text != "🟢 Починилось: bot" {
		t.Fatal(got)
	}
}
