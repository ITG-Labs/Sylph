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
