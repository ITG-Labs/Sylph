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
