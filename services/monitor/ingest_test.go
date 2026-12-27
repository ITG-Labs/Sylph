package monitor

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ITG-Labs/sylph/pkg/telemetry"
)

type ingestWriter func(context.Context, Identity, telemetry.Batch) error

func (fn ingestWriter) Write(ctx context.Context, id Identity, b telemetry.Batch) error {
	return fn(ctx, id, b)
}

func packed(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	z := gzip.NewWriter(&buf)
	_, err := z.Write(data)
	recoveryOK(t, err)
	recoveryOK(t, z.Close())
	return buf.Bytes()
}

func postTelemetry(api *API, cert *x509.Certificate, stream string, body []byte) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "https://monitor.invalid/v1/collector/"+stream, bytes.NewReader(body))
	r.TLS.PeerCertificates = []*x509.Certificate{cert}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Content-Encoding", "gzip")
	w := httptest.NewRecorder()
	api.Handler().ServeHTTP(w, r)
	return w
}

func (f *enrollmentFixture) sendBatch(t *testing.T, cert *x509.Certificate, b telemetry.Batch, status int) telemetry.Ack {
	t.Helper()
	body, err := json.Marshal(b)
	recoveryOK(t, err)
	w := postTelemetry(f.api, cert, b.Stream, packed(t, body))
	if w.Code != status {
		t.Fatalf("%s %s: got %d %s, want %d", b.Stream, b.ID, w.Code, w.Body, status)
	}
	var ack telemetry.Ack
	recoveryOK(t, json.Unmarshal(w.Body.Bytes(), &ack))
	if status == 200 && ack.ID != b.ID || status != 200 && ack.ID != "" {
		t.Fatalf("unexpected ACK: %+v", ack)
	}
	return ack
}

func testMetrics(now time.Time) telemetry.Batch {
	return telemetry.Batch{Version: 1, Generation: 1, Seq: 10, ID: "b-1", Stream: "metrics", At: now,
		Samples: []telemetry.Sample{{Metric: "collector_queue_bytes", Value: 200}, {Metric: "collector_losses_total", Value: 3}},
		Events: []telemetry.Event{
			{ID: "docker", Kind: "docker_snapshot", At: now, Fields: map[string]string{"status": "complete"}},
			{ID: "core", Kind: "container", Container: "prod.core.1", At: now, Fields: map[string]string{
				"instance": strings.Repeat("a", 64), "project": "prod", "service": "core", "image": "sylph/core:v1",
				"state": "running", "health": "healthy", "trusted": "true", "logs": "eligible", "oom": "false", "restarts": "3",
			}},
		}}
}

func testLogs(now time.Time) telemetry.Batch {
	return telemetry.Batch{Version: 1, Generation: 1, Seq: 1, ID: "b-1", Stream: "logs", At: now,
		Logs: []telemetry.Record{{ID: strings.Repeat("b", 64), At: now.Add(-time.Second), Service: "panel", Message: "starting", Level: "INFO"}}}
}

func TestFreshEventsBetweenCollectorScans(t *testing.T) {
	ctx := t.Context()
	f := setupEnrollment(t)
	cert, _ := f.enroll(t, "")
	f.cfg.ChatIDs = []int64{12}
	recoveryOK(t, f.api.reg.Close())
	msg := &fakeMessenger{}
	e := NewEngine(f.reopen(t), msg, *f.cfg)
	f.api.enableAdmin(e, nil, &liveStatus{})
	f.api.SetSink(ingestWriter(func(context.Context, Identity, telemetry.Batch) error { return nil }))
	s := session{api: f.api, engine: e}
	recoveryOK(t, s.collectors(ctx))
	b := testMetrics(f.now)
	for _, kind := range []string{"oom", "exit", "start"} {
		b.Events = append(b.Events, telemetry.Event{Kind: kind, ID: kind, Container: "prod.core.1", At: f.now})
	}
	f.sendBatch(t, cert, b, 200)
	f.now = f.now.Add(time.Second)
	next := testMetrics(f.now)
	next.ID, next.Seq = "healthy", 11
	f.sendBatch(t, cert, next, 200)
	f.sendBatch(t, cert, b, 200)
	recoveryOK(t, s.collectors(ctx))
	recoveryOK(t, e.Deliver(ctx))
	for _, rule := range []string{"oom", "exit"} {
		if incidentCount(t, e, "reason='recovered' AND rule='"+rule+"'") != 1 {
			t.Errorf("missing or repeated %s incident", rule)
		}
	}
	if got := len(msg.take()); got != 4 {
		t.Errorf("delivered %d notifications, want two problems and two recoveries", got)
	}
	f.now = f.now.Add(time.Minute)
	b.ID, b.Seq = "historical", 12
	f.sendBatch(t, cert, b, 200)
	recoveryOK(t, s.collectors(ctx))
	if incidentCount(t, e, "closed_at IS NULL") != 0 {
		t.Fatal("historical events opened an incident")
	}
}

func TestCollectorContactDuringStorageOutage(t *testing.T) {
	ctx := t.Context()
	f := setupEnrollment(t)
	cert, id := f.enroll(t, "")
	e := NewEngine(f.api.reg, nil, Config{})
	admin := administration{engine: e}
	start := f.now
	f.api.SetSink(ingestWriter(func(context.Context, Identity, telemetry.Batch) error {
		if f.now.After(start) {
			return errors.New("metrics unavailable")
		}
		return nil
	}))
	first := testMetrics(start)
	f.sendBatch(t, cert, first, 200)
	var last telemetry.Batch
	for i := 1; i <= 20; i++ {
		f.now = f.now.Add(10 * time.Second)
		last = testMetrics(f.now)
		last.ID, last.Seq = fmt.Sprintf("batch%d", i), uint64(i+10)
		f.sendBatch(t, cert, last, 503)
		recoveryOK(t, e.EvaluateCollector(ctx, id.HostID))
	}
	inv, err := admin.inventory(ctx, id.HostID, f.now)
	recoveryOK(t, err)
	h := inv.hosts[0]
	if h["collector"].(observation).Status != "up" || !h["seen_at"].(*time.Time).Equal(last.At) ||
		!h["stale"].(bool) || !h["inventory_stale"].(bool) || !h["observed_at"].(*time.Time).Equal(start) {
		t.Errorf("link=%+v stale=%v observed=%v", h["collector"], h["stale"], h["observed_at"])
	}
	f.now = f.now.Add(10 * time.Second)
	f.sendBatch(t, cert, last, 503)
	f.sendBatch(t, cert, first, 200)
	reject := testMetrics(f.now)
	reject.Seq = 50
	f.sendBatch(t, cert, reject, 409)
	reject.ID, reject.Seq = "lower", 29
	f.sendBatch(t, cert, reject, 503)
	reject = testMetrics(f.now.Add(-31 * time.Second))
	reject.ID, reject.Seq = "late", 51
	f.sendBatch(t, cert, reject, 503)
	for _, seconds := range []int{179, 180} {
		f.now = last.At.Add(time.Duration(seconds) * time.Second)
		recoveryOK(t, e.EvaluateCollector(ctx, id.HostID))
		if got := incidentCount(t, e, "rule='silence'"); got != seconds/180 {
			t.Errorf("silence after %ds: %d", seconds, got)
		}
	}
	f.now = f.now.Add(time.Second)
	resumed := testMetrics(f.now)
	resumed.ID, resumed.Seq = "resumed", 31
	f.sendBatch(t, cert, resumed, 503)
	recoveryOK(t, e.EvaluateCollector(ctx, id.HostID))
	if incidentCount(t, e, "rule='silence' AND reason='recovered'") != 1 {
		t.Fatal("collector recovery missed while storage still down")
	}
}

func TestIngestFragmentCommitTime(t *testing.T) {
	for _, mode := range []string{"stale", "expired-credential"} {
		t.Run(mode, func(t *testing.T) {
			f := setupEnrollment(t)
			cert, id := f.enroll(t, "")
			a, b := metricFragment(f.now, 0, 2), metricFragment(f.now, 1, 2)
			status, delay := 200, 31*time.Second
			if mode == "expired-credential" {
				registryExec(t, f.api.reg, "UPDATE credentials SET expires_at=?", f.now.Add(time.Second).Unix())
				status, delay = 403, 2*time.Second
			}
			writes := 0
			f.api.SetSink(ingestWriter(func(_ context.Context, _ Identity, batch telemetry.Batch) error {
				writes++
				if batch.ID == b.ID {
					f.now = f.now.Add(delay)
				}
				return nil
			}))
			f.sendBatch(t, cert, a, 200)
			f.sendBatch(t, cert, b, status)
			if _, err := f.api.reg.CollectorState(t.Context(), id.HostID); !errors.Is(err, sql.ErrNoRows) || writes != 2 {
				t.Fatal("commit ignored current freshness or credentials", err, writes)
			}
			var committed bool
			recoveryOK(t, f.api.reg.db.QueryRow("SELECT committed_at IS NOT NULL FROM receipts WHERE id=?", b.ID).Scan(&committed))
			if committed != (status == 200) {
				t.Fatal("unexpected receipt commit", committed)
			}
		})
	}
}

func TestIngestReplay(t *testing.T) {
	t.Run("boundaries", func(t *testing.T) {
		f := setupEnrollment(t)
		cert, _ := f.enroll(t, "")
		b := testMetrics(f.now)
		f.api.SetSink(ingestWriter(func(context.Context, Identity, telemetry.Batch) error {
			t.Error("rejected batch reached sink")
			return nil
		}))
		data, err := json.Marshal(b)
		recoveryOK(t, err)
		b.Generation++
		f.sendBatch(t, cert, b, 403)
		for _, tc := range []struct {
			stream string
			body   []byte
			want   int
		}{
			{"metrics", bytes.Repeat([]byte{0}, 1<<20+1), 413},
			{"metrics", packed(t, bytes.Repeat([]byte{' '}, 4<<20+1)), 413},
			{"logs", packed(t, []byte(`{"logs":[`+strings.Repeat("{},", 500)+`{}]}`)), 413},
			{"metrics", packed(t, data)[:25], 400},
			{"metrics", packed(t, append(data, []byte("{}")...)), 400},
			{"metrics", packed(t, append([]byte(`{"host_id":"other",`), data[1:]...)), 400},
			{"metrics", packed(t, append([]byte(`{"seq":5,`), data[1:]...)), 400},
			{"metrics", packed(t, bytes.Replace(data, []byte(`"value":200`), []byte(`"value":null`), 1)), 400},
			{"metrics", packed(t, bytes.Replace(data, []byte(`"kind":"container"`), []byte(`"kind":"container","host_id":"other"`), 1)), 400},
			{"logs", packed(t, data), 400},
		} {
			if w := postTelemetry(f.api, cert, tc.stream, tc.body); w.Code != tc.want {
				t.Fatalf("got %d %s, want %d", w.Code, w.Body, tc.want)
			}
		}
		b = testLogs(f.now)
		b.Logs[0].Fields = map[string]string{"error": "secret"}
		f.sendBatch(t, cert, b, 400)
		recoveryOK(t, f.api.reg.Close())
		f.sendBatch(t, cert, testMetrics(f.now), 503)
	})
	t.Run("concurrent success and host isolation", func(t *testing.T) {
		f := setupEnrollment(t)
		cert, id := f.enroll(t, "")
		other, second := f.enroll(t, "")
		start, release := make(chan struct{}), make(chan struct{})
		var calls atomic.Int32
		f.api.SetSink(ingestWriter(func(_ context.Context, got Identity, _ telemetry.Batch) error {
			if got == id && calls.Add(1) == 1 {
				close(start)
				select {
				case <-release:
				case <-time.After(5 * time.Second):
					t.Error("blocked concurrent host")
				}
			}
			return nil
		}))
		b := testMetrics(f.now)
		body, err := json.Marshal(b)
		recoveryOK(t, err)
		body = packed(t, body)
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- postTelemetry(f.api, cert, "metrics", body) }()
		select {
		case <-start:
		case w := <-done:
			t.Fatalf("sink skipped: %d", w.Code)
		}
		conflict := testMetrics(f.now)
		conflict.Seq++
		func() {
			defer close(release)
			f.sendBatch(t, other, b, 200)
			f.sendBatch(t, cert, b, 429)
			f.sendBatch(t, cert, conflict, 409)
		}()
		if w := <-done; w.Code != 200 {
			t.Fatalf("winner: %d", w.Code)
		}
		f.sendBatch(t, cert, b, 200)
		if calls.Load() != 1 {
			t.Fatalf("writes for same ID=%d", calls.Load())
		}
		if _, err := f.api.reg.CollectorState(t.Context(), second.HostID); err != nil {
			t.Fatalf("other host missing: %v", err)
		}
	})
	t.Run("rate and stale policy", func(t *testing.T) {
		f := setupEnrollment(t)
		cert, _ := f.enroll(t, "")
		other, _ := f.enroll(t, "")
		f.api.SetSink(ingestWriter(func(_ context.Context, _ Identity, _ telemetry.Batch) error { return nil }))
		b := testMetrics(f.now)
		for range 30 {
			f.sendBatch(t, cert, b, 200)
		}
		f.sendBatch(t, cert, b, 429)
		f.sendBatch(t, cert, testLogs(f.now), 200)
		f.sendBatch(t, other, b, 200)
		f.now = f.now.Add(24 * time.Hour)
		if a := f.sendBatch(t, cert, b, 200); a.LogsAllowed || a.PolicyUntil.After(f.now) {
			t.Fatalf("replay extended permission: %+v", a)
		}
	})
	t.Run("restart and policy", func(t *testing.T) {
		f := setupEnrollment(t)
		cert, id := f.enroll(t, "")
		b := testMetrics(f.now)
		var writes int
		sink := ingestWriter(func(_ context.Context, got Identity, batch telemetry.Batch) error {
			if got != id {
				t.Errorf("identity=%+v", got)
			}
			writes++
			return nil
		})
		f.api.SetSink(sink)
		ack := f.sendBatch(t, cert, b, 200)
		if !ack.LogsAllowed || !ack.PolicyUntil.Equal(f.now.Add(24*time.Hour)) {
			t.Fatalf("policy=%+v", ack)
		}
		recoveryOK(t, f.api.reg.Close())
		f.now = f.now.Add(time.Minute)
		reg := f.reopen(t)
		f.api.SetSink(sink)
		if replay := f.sendBatch(t, cert, b, 200); replay != ack || writes != 1 {
			t.Fatalf("replayed ack=%+v, writes=%d", replay, writes)
		}
		b.Samples[0].Value++
		f.sendBatch(t, cert, b, 409)
		b.Samples[0].Value--
		logs := testLogs(f.now)
		f.sendBatch(t, cert, logs, 200)
		registryExec(t, reg, `UPDATE hosts SET logs_allowed=0`)
		f.sendBatch(t, cert, logs, 403)
		logs.ID = "other"
		f.sendBatch(t, cert, logs, 403)
		if a := f.sendBatch(t, cert, b, 200); a.LogsAllowed || writes != 2 {
			t.Fatalf("stale policy or duplicate: %+v, writes=%d", a, writes)
		}
	})
	t.Run("parallel and failed write", func(t *testing.T) {
		f := setupEnrollment(t)
		cert, _ := f.enroll(t, "")
		start, release := make(chan struct{}), make(chan struct{})
		var calls atomic.Int32
		f.api.SetSink(ingestWriter(func(ctx context.Context, _ Identity, b telemetry.Batch) error {
			if b.Stream == "logs" && calls.Add(1) == 1 {
				close(start)
				select {
				case <-release:
				case <-ctx.Done():
				case <-time.After(5 * time.Second):
					t.Error("sink blocked other requests")
				}
				return errors.New("offline")
			}
			return nil
		}))
		logs := testLogs(f.now)
		body, err := json.Marshal(logs)
		recoveryOK(t, err)
		body = packed(t, body)
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- postTelemetry(f.api, cert, "logs", body) }()
		select {
		case <-start:
		case w := <-done:
			t.Fatalf("sink skipped: %d", w.Code)
		}
		f.sendBatch(t, cert, logs, 429)
		f.sendBatch(t, cert, testMetrics(f.now), 200)
		close(release)
		if w := <-done; w.Code != 503 || strings.Contains(w.Body.String(), logs.ID) || calls.Load() != 1 {
			t.Fatalf("failed write: %d %s calls=%d", w.Code, w.Body, calls.Load())
		}
		f.sendBatch(t, cert, logs, 200)
		f.sendBatch(t, cert, logs, 200)
		if calls.Load() != 2 {
			t.Fatalf("retry writes=%d", calls.Load())
		}
	})
	t.Run("unknown outcome", func(t *testing.T) {
		f := setupEnrollment(t)
		cert, id := f.enroll(t, "")
		path := filepath.Join(f.api.reg.dir, registryFile)
		var sent []telemetry.Batch
		sink := ingestWriter(func(_ context.Context, _ Identity, b telemetry.Batch) error {
			sent = append(sent, b)
			if len(sent) == 1 {
				recoveryOK(t, os.Rename(path, path+".offline"))
			}
			return nil
		})
		f.api.SetSink(sink)
		b := testMetrics(f.now)
		f.sendBatch(t, cert, b, 503)
		recoveryOK(t, os.Rename(path+".offline", path))
		recoveryOK(t, f.api.reg.Close())
		reg := f.reopen(t)
		f.api.SetSink(sink)
		if _, err := reg.CollectorState(t.Context(), id.HostID); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("premature state: %v", err)
		}
		b.Seq++
		f.sendBatch(t, cert, b, 409)
		b.Seq--
		f.sendBatch(t, cert, b, 200)
		if len(sent) != 2 || !reflect.DeepEqual(sent[0], sent[1]) || sent[1].At != b.At || sent[1].Events[0].ID != "docker" {
			t.Fatal("retry changed measurements")
		}
	})
	t.Run("live state", func(t *testing.T) {
		f := setupEnrollment(t)
		cert, id := f.enroll(t, "")
		reg := f.api.reg
		var writes int
		f.api.SetSink(ingestWriter(func(context.Context, Identity, telemetry.Batch) error { writes++; return nil }))
		b := testMetrics(f.now.Add(-20 * time.Second))
		f.sendBatch(t, cert, b, 200)
		read := func() CollectorState {
			state, err := reg.CollectorState(t.Context(), id.HostID)
			recoveryOK(t, err)
			return state
		}
		before := read()
		if before.SeenAt != b.At || len(before.Inventory) != 1 || before.Batch.Samples[1].Value != 3 {
			t.Fatalf("initial state=%+v", before)
		}
		f.now = f.now.Add(time.Minute)
		for _, tc := range []struct {
			id  string
			age time.Duration
			seq uint64
		}{
			{"late", 31 * time.Second, 11}, {"low", time.Second, 9}, {"same", time.Second, 10},
		} {
			next := testMetrics(f.now.Add(-tc.age))
			next.ID, next.Seq, next.Samples[1].Value = tc.id, tc.seq, 55
			next.Events = next.Events[:1]
			f.sendBatch(t, cert, next, 200)
		}
		f.sendBatch(t, cert, testLogs(f.now), 200)
		if writes != 5 || !reflect.DeepEqual(read(), before) {
			t.Fatalf("late batch changed live state or skipped history, writes=%d", writes)
		}
		next := testMetrics(f.now)
		next.ID, next.Seq = "partial", 12
		next.Events[0].Fields["status"] = "partial"
		next.Events = append(next.Events[:1], telemetry.Event{Kind: "oom", ID: "old", Container: "prod.core.1", At: f.now.Add(-time.Hour)})
		f.sendBatch(t, cert, next, 200)
		state := read()
		if !reflect.DeepEqual(before.Inventory, state.Inventory) || state.InventoryAt != b.At || state.SeenAt != next.At || len(state.Batch.Events) != 1 {
			t.Fatalf("partial snapshot or late event: %+v", state)
		}
		next = testMetrics(f.now.Add(-time.Second))
		next.ID, next.Seq = "older", 13
		f.sendBatch(t, cert, next, 200)
		if !reflect.DeepEqual(state, read()) {
			t.Fatal("older measurement won")
		}
		cert, id = f.enroll(t, id.HostID)
		if _, err := reg.CollectorState(t.Context(), id.HostID); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("previous generation still live: %v", err)
		}
		b = testMetrics(f.now)
		b.Generation, b.Seq = id.Generation, 1
		b.Events = b.Events[:1]
		f.sendBatch(t, cert, b, 200)
		if got := read(); got.Batch.Seq != 1 || len(got.Inventory) != 0 {
			t.Fatalf("new generation: %+v", got)
		}
	})
	t.Run("expiry", func(t *testing.T) {
		f := setupEnrollment(t)
		cert, _ := f.enroll(t, "")
		f.api.SetSink(ingestWriter(func(context.Context, Identity, telemetry.Batch) error { return nil }))
		f.sendBatch(t, cert, testMetrics(f.now.Add(-90*24*time.Hour)), 200)
		b := testLogs(f.now.Add(-14 * 24 * time.Hour))
		b.Logs[0].At = b.At
		f.sendBatch(t, cert, b, 200)
		f.sendBatch(t, cert, testMetrics(f.now), 409)
		f.now = f.now.Add(time.Second)
		n, err := f.api.reg.PruneReceipts(t.Context())
		if err != nil || n != 2 {
			t.Fatalf("pruned=%d: %v", n, err)
		}
		f.sendBatch(t, cert, testMetrics(f.now), 200)
	})
	t.Run("retain through newest record and event", func(t *testing.T) {
		f := setupEnrollment(t)
		cert, _ := f.enroll(t, "")
		writes := 0
		f.api.SetSink(ingestWriter(func(context.Context, Identity, telemetry.Batch) error {
			writes++
			return nil
		}))
		logs := testLogs(f.now.Add(-14 * 24 * time.Hour))
		logs.Logs[0].At = logs.At
		logs.Logs = append(logs.Logs, testLogs(f.now.Add(time.Second)).Logs[0])
		logs.Logs[1].ID = strings.Repeat("c", 64)
		metrics := testMetrics(f.now.Add(-90 * 24 * time.Hour))
		metrics.Events = append(metrics.Events, telemetry.Event{Kind: "restart", ID: "latest", Container: "prod.core.1", At: f.now})
		f.sendBatch(t, cert, logs, 200)
		f.sendBatch(t, cert, metrics, 200)
		f.now = f.now.Add(time.Second)
		prune := func(want int64) {
			t.Helper()
			n, err := f.api.reg.PruneReceipts(t.Context())
			if err != nil || n != want {
				t.Errorf("pruned=%d, want %d: %v", n, want, err)
			}
		}
		prune(0)
		f.sendBatch(t, cert, testLogs(f.now), 409)
		f.sendBatch(t, cert, testMetrics(f.now), 409)
		if writes != 2 {
			t.Fatalf("changed content reached sink: %d writes", writes)
		}
		f.now = logs.Logs[1].At.Add(14 * 24 * time.Hour)
		prune(0)
		f.now = f.now.Add(time.Nanosecond)
		prune(1)
		f.now = metrics.Events[2].At.Add(90 * 24 * time.Hour)
		prune(0)
		f.now = f.now.Add(time.Nanosecond)
		prune(1)
	})
	t.Run("automatic cleanup and delayed sink", func(t *testing.T) {
		f := setupEnrollment(t)
		cert, id := f.enroll(t, "")
		f.api.SetSink(ingestWriter(func(_ context.Context, _ Identity, _ telemetry.Batch) error {
			f.now = f.now.Add(31 * time.Second)
			return nil
		}))
		f.sendBatch(t, cert, testMetrics(f.now.Add(-90*24*time.Hour)), 200)
		f.sendBatch(t, cert, testMetrics(f.now), 200)
		if _, err := f.api.reg.CollectorState(t.Context(), id.HostID); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("delayed commit changed live state: %v", err)
		}
	})
	for _, mode := range []string{"scheduled", "admission", "restart"} {
		t.Run("reservation during "+mode, func(t *testing.T) {
			f := setupEnrollment(t)
			cert, id := f.enroll(t, "")
			other, _ := f.enroll(t, "")
			start, release := make(chan struct{}), make(chan struct{})
			api := f.api
			api.SetSink(ingestWriter(func(_ context.Context, got Identity, _ telemetry.Batch) error {
				if got == id {
					close(start)
					select {
					case <-release:
					case <-time.After(5 * time.Second):
						t.Error("cleanup stalled while sink was blocked")
					}
				}
				return nil
			}))
			b := testMetrics(f.now.Add(-90 * 24 * time.Hour))
			if mode == "admission" {
				b = testLogs(f.now.Add(-14 * 24 * time.Hour))
				b.Logs[0].At = b.At
			}
			body, err := json.Marshal(b)
			recoveryOK(t, err)
			body = packed(t, body)
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() { done <- postTelemetry(api, cert, b.Stream, body) }()
			select {
			case <-start:
			case w := <-done:
				t.Fatalf("sink skipped: %d", w.Code)
			}
			prune := func(want int64) {
				t.Helper()
				n, err := f.api.reg.PruneReceipts(t.Context())
				if err != nil || n != want {
					t.Errorf("pruned=%d, want %d: %v", n, want, err)
				}
			}
			func() {
				defer close(release)
				f.now = f.now.Add(time.Hour)
				switch mode {
				case "scheduled":
					prune(0)
				case "admission":
					f.sendBatch(t, other, testMetrics(f.now), 200)
				case "restart":
					recoveryOK(t, api.reg.Close())
					f.reopen(t)
					prune(1)
				}
			}()
			w := <-done
			if mode == "restart" {
				if w.Code != 503 {
					t.Fatalf("closed registry returned %d", w.Code)
				}
				f.api.SetSink(ingestWriter(func(context.Context, Identity, telemetry.Batch) error { return nil }))
				f.sendBatch(t, cert, testMetrics(f.now), 200)
				return
			}
			var ack telemetry.Ack
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &ack) != nil || ack.ID != b.ID {
				t.Fatalf("blocked writer: %d %s", w.Code, w.Body)
			}
			prune(1)
		})
	}
	t.Run("expiry between validation and reservation", func(t *testing.T) {
		f := setupEnrollment(t)
		cert, id := f.enroll(t, "")
		writes := 0
		f.api.SetSink(ingestWriter(func(context.Context, Identity, telemetry.Batch) error {
			writes++
			return nil
		}))
		b := testMetrics(f.now.Add(-90 * 24 * time.Hour))
		b.Events = append(b.Events, telemetry.Event{Kind: "oom", ID: "fresh", Container: "prod.core.1", At: f.now})
		f.sendBatch(t, cert, b, 200)
		recoveryOK(t, telemetry.Validate(b, f.now))
		f.now = f.now.Add(time.Nanosecond)
		if _, err := f.api.ingest(t.Context(), &f.api.reg.metrics, id, b); err == nil || writes != 1 {
			t.Fatalf("expired retry reached sink: writes=%d, err=%v", writes, err)
		}
	})
}
