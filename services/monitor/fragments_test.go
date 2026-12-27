package monitor

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/ITG-Labs/sylph/pkg/telemetry"
)

func largeMeasurement(at time.Time) []telemetry.Batch {
	b := testMetrics(at)
	b.Events = append(b.Events, telemetry.Event{Kind: "collector", At: at, ID: "version", Fields: map[string]string{"version": "1"}},
		telemetry.Event{Kind: "source_status", At: at, ID: "status", Fields: map[string]string{"source": "docker", "status": "ok"}})
	for i := range 500 {
		name := fmt.Sprintf("svc%d", i)
		b.Events = append(b.Events, telemetry.Event{Kind: "container", At: at, ID: name, Container: name,
			Fields: map[string]string{"state": "running", "instance": fmt.Sprintf("%064x", i), "trusted": "true", "oom": "false"}})
	}
	b.Events = append(b.Events, telemetry.Event{ID: "fresh", Kind: "oom", Container: "svc499", At: at},
		telemetry.Event{ID: "old", Kind: "oom", Container: "svc498", At: at.Add(-time.Hour)})
	for i := range 4096 {
		b.Samples = append(b.Samples, telemetry.Sample{Container: fmt.Sprintf("sample%d", i), Metric: "container_memory_bytes", Value: 12})
	}
	return telemetry.SplitMetrics(b)
}

func TestFragmentedCollectorMeasurement(t *testing.T) {
	ctx := t.Context()
	f := setupEnrollment(t)
	cert, id := f.enroll(t, "")
	parts := largeMeasurement(f.now)
	if len(parts) != 2 {
		t.Fatal(len(parts))
	}
	writes := 0
	sink := ingestWriter(func(context.Context, Identity, telemetry.Batch) error { writes++; return nil })
	send := func(b telemetry.Batch) {
		t.Helper()
		wire, err := telemetry.EncodeBatch(b, f.now)
		recoveryOK(t, err)
		w := postTelemetry(f.api, cert, "metrics", wire)
		if w.Code != 200 {
			t.Fatal(w.Code, w.Body)
		}
	}
	f.api.SetSink(sink)
	send(parts[1])
	send(parts[1])
	if _, err := f.api.reg.CollectorState(ctx, id.HostID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("premature snapshot: %v", err)
	}
	recoveryOK(t, f.api.reg.Close())
	reg := f.reopen(t)
	f.api.SetSink(sink)
	send(parts[0])
	send(parts[0])
	recoveryOK(t, f.api.engine.EvaluateCollector(ctx, id.HostID))
	live, err := reg.CollectorState(ctx, id.HostID)
	recoveryOK(t, err)
	if !live.InventoryAt.Equal(f.now) || len(live.Inventory) != 501 || len(live.Batch.Samples) != 4098 || writes != 2 {
		t.Fatal("incomplete or duplicated", len(live.Inventory), len(live.Batch.Samples), writes)
	}
	if incidentCount(t, f.api.engine, "rule='oom'") != 1 || incidentCount(t, f.api.engine, "object='svc499' AND closed_at IS NULL") != 1 {
		t.Fatal("missing overflow event, duplicate or historical alert")
	}
}

func metricFragment(at time.Time, index, count int) telemetry.Batch {
	b := testMetrics(at)
	b.Seq = 11 + uint64(index)
	b.ID = fmt.Sprintf("parts-%d", index)
	b.Fragment = &telemetry.Fragment{ID: "parts", Index: index, Count: count}
	b.Samples = []telemetry.Sample{{Metric: []string{"load1", "load5", "load15"}[index], Value: 1}}
	b.Events = nil
	return b
}

func TestFragmentConflictBeforeContact(t *testing.T) {
	f := setupEnrollment(t)
	cert, id := f.enroll(t, "")
	writes := 0
	f.api.SetSink(ingestWriter(func(context.Context, Identity, telemetry.Batch) error { writes++; return nil }))
	first := f.now
	f.sendBatch(t, cert, testMetrics(first), 200)
	f.now = first.Add(170 * time.Second)
	a, b := metricFragment(f.now, 0, 2), metricFragment(f.now, 1, 2)
	a.Samples = nil
	a.Events = []telemetry.Event{{ID: "old", Kind: "oom", At: first.Add(-time.Hour), Container: "core"}}
	f.sendBatch(t, cert, a, 200)
	b.Events = a.Events
	f.sendBatch(t, cert, b, 409)
	var seen int64
	recoveryOK(t, f.api.reg.db.QueryRow("SELECT seen_at FROM collector_contact WHERE host_id=?", id.HostID).Scan(&seen))
	if seen != first.UnixNano() || writes != 2 {
		t.Errorf("conflict advanced contact by %v; writes=%d", time.Duration(seen-first.UnixNano()), writes)
	}
	f.now = first.Add(180 * time.Second)
	recoveryOK(t, f.api.engine.EvaluateCollector(t.Context(), id.HostID))
	if incidentCount(t, f.api.engine, "rule='silence' AND closed_at IS NULL") != 1 {
		t.Error("conflict postponed silence")
	}
	b.Events = nil
	f.sendBatch(t, cert, b, 200)
	state, err := f.api.reg.CollectorState(t.Context(), id.HostID)
	recoveryOK(t, err)
	if state.Batch.Seq != 12 || writes != 3 {
		t.Fatal("corrected fragment could not complete stored group", state.Batch.Seq, writes)
	}
}

func TestFragmentConflictBeforeCompletion(t *testing.T) {
	for _, mode := range []string{"count", "sequence", "timestamp", "older", "sample", "event", "snapshot", "size"} {
		t.Run(mode, func(t *testing.T) {
			f := setupEnrollment(t)
			cert, id := f.enroll(t, "")
			writes := 0
			f.api.SetSink(ingestWriter(func(context.Context, Identity, telemetry.Batch) error { writes++; return nil }))
			a, b := metricFragment(f.now, 0, 3), metricFragment(f.now, 2, 3)
			a.Events = testMetrics(f.now).Events
			f.sendBatch(t, cert, a, 200)
			switch mode {
			case "count":
				b.Fragment.Count++
			case "sequence":
				b.Seq++
			case "timestamp":
				b.At = b.At.Add(time.Second)
			case "older":
				b.At = b.At.Add(-time.Minute)
			case "sample":
				b.Samples = a.Samples
			case "event":
				b.Events = []telemetry.Event{{ID: "core", Kind: "oom", At: f.now, Container: "core"}}
			case "snapshot":
				b.Events = testMetrics(f.now).Events[:1]
				b.Events[0].ID = "another"
			case "size":
				registryExec(t, f.api.reg, `UPDATE collector_parts SET data=CAST(data || printf('%*s',?-length(data), '') AS BLOB)`, 2*telemetry.MaxDecoded)
			}
			f.sendBatch(t, cert, b, 409)
			var parts, receipts int
			recoveryOK(t, f.api.reg.db.QueryRow(`SELECT (SELECT count(*) FROM collector_parts WHERE part=0),count(*) FROM receipts`).Scan(&parts, &receipts))
			if writes != 1 || parts != 1 || receipts != 1 {
				t.Fatal("conflict touched storage", writes, parts, receipts)
			}
			if mode != "size" {
				f.sendBatch(t, cert, metricFragment(f.now, 2, 3), 200)
				f.sendBatch(t, cert, metricFragment(f.now, 1, 3), 200)
				state, err := f.api.reg.CollectorState(t.Context(), id.HostID)
				recoveryOK(t, err)
				if len(state.Batch.Samples) != 3 || writes != 3 {
					t.Fatal("failed to complete out of order", len(state.Batch.Samples), writes)
				}
			}
		})
	}
}

func TestFragmentRetentionDuringWrite(t *testing.T) {
	f := setupEnrollment(t)
	cert, id := f.enroll(t, "")
	a, b := metricFragment(f.now, 0, 2), metricFragment(f.now, 1, 2)
	a.Samples = nil
	a.Events = []telemetry.Event{{ID: "old", Kind: "oom", Container: "core", At: f.now.Add(-telemetry.MetricRetention + time.Second)}}
	writes := 0
	f.api.SetSink(ingestWriter(func(_ context.Context, _ Identity, batch telemetry.Batch) error {
		writes++
		if batch.ID == b.ID {
			f.now = f.now.Add(2 * time.Second)
		}
		return nil
	}))
	f.sendBatch(t, cert, a, 200)
	ack := f.sendBatch(t, cert, b, 200)
	if replay := f.sendBatch(t, cert, b, 200); replay != ack || writes != 2 || !ack.PolicyUntil.Equal(f.now.Add(24*time.Hour)) {
		t.Fatal("commit or replay changed", ack, replay, writes)
	}
	state, err := f.api.reg.CollectorState(t.Context(), id.HostID)
	recoveryOK(t, err)
	if state.Batch.Seq != b.Seq || len(state.Batch.Samples) != 1 || len(state.Batch.Events) != 0 {
		t.Fatal("missing measurement or expired event published", state.Batch)
	}
}

func TestFragmentRetryRechecksPeers(t *testing.T) {
	f := setupEnrollment(t)
	cert, id := f.enroll(t, "")
	writes := 0
	f.api.SetSink(ingestWriter(func(context.Context, Identity, telemetry.Batch) error {
		writes++
		if writes == 1 {
			return errors.New("unavailable")
		}
		return nil
	}))
	a, b := metricFragment(f.now, 1, 2), metricFragment(f.now, 0, 2)
	b.Samples = a.Samples
	f.sendBatch(t, cert, a, 503)
	var seen int64
	recoveryOK(t, f.api.reg.db.QueryRow("SELECT seen_at FROM collector_contact WHERE host_id=?", id.HostID).Scan(&seen))
	if seen != a.At.UnixNano() {
		t.Fatal("503 missed fresh contact", seen)
	}
	f.now = f.now.Add(10 * time.Second)
	f.sendBatch(t, cert, b, 200)
	f.sendBatch(t, cert, a, 409)
	recoveryOK(t, f.api.reg.db.QueryRow("SELECT seen_at FROM collector_contact WHERE host_id=?", id.HostID).Scan(&seen))
	if seen != a.At.UnixNano() || writes != 2 {
		t.Fatal("503 contact or retry preflight", seen, writes)
	}
}

func TestIncompleteCollectorMeasurement(t *testing.T) {
	for _, mode := range []string{"partial", "loss", "expired", "rebound", "mixed", "restore"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			f := setupEnrollment(t)
			cert, id := f.enroll(t, "")
			reg := f.api.reg
			sink := ingestWriter(func(context.Context, Identity, telemetry.Batch) error { return nil })
			f.api.SetSink(sink)
			parts := largeMeasurement(f.now)
			if mode == "partial" {
				parts[0].Events[0].Fields["status"] = "partial"
			}
			f.sendBatch(t, cert, parts[0], 200)
			switch mode {
			case "expired":
				f.now = f.now.Add(31 * time.Second)
				_, err := reg.PruneReceipts(ctx)
				recoveryOK(t, err)
			case "restore":
				dir, backup := reg.dir, t.TempDir()+"/snapshot"
				recoveryOK(t, reg.Close())
				recoveryOK(t, Backup(ctx, dir, backup))
				recoveryOK(t, Restore(ctx, dir, backup))
				reg = f.reopen(t)
				f.api.SetSink(sink)
				fallthrough
			case "rebound":
				cert, id = f.enroll(t, id.HostID)
				parts[1].Generation = id.Generation
			case "mixed":
				parts[1] = largeMeasurement(f.now)[1]
			}
			if mode != "loss" {
				f.sendBatch(t, cert, parts[1], 200)
			}
			state, err := reg.CollectorState(ctx, id.HostID)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				t.Fatal(err)
			}
			if !state.InventoryAt.IsZero() || incidentCount(t, f.api.engine, "rule='oom'") != 0 {
				t.Fatal("false complete snapshot")
			}
			if mode == "expired" {
				var n int
				recoveryOK(t, reg.db.QueryRow("SELECT count(*) FROM collector_parts").Scan(&n))
				if n != 0 {
					t.Fatal("expired fragments retained")
				}
			}
		})
	}
}
