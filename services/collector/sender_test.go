package collector

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ITG-Labs/sylph/pkg/telemetry"
)

type testSession struct {
	c      telemetry.Credential
	upload func(context.Context, string, []byte) (telemetry.Ack, int, error)
}

func (c testSession) Credential() telemetry.Credential { return c.c }
func (c testSession) Check() error                     { return nil }
func (c testSession) Renew(context.Context) error      { return errors.New("unexpected renewal") }
func (c testSession) Upload(ctx context.Context, stream string, data []byte) (telemetry.Ack, int, error) {
	return c.upload(ctx, stream, data)
}

func allowLogs(t *testing.T, s *Spool, now time.Time) {
	t.Helper()
	if err := s.Put(metricPacket("grant", now)); err != nil {
		t.Fatal(err)
	}
	p, err := s.next("metrics", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.confirm(p, telemetry.Ack{ID: p.id, LogsAllowed: true, PolicyUntil: now.Add(24 * time.Hour)}, true); err != nil {
		t.Fatal(err)
	}
}

func logPacket(at time.Time) telemetry.Batch {
	return telemetry.Batch{Version: 1, Generation: 7, Stream: "logs", ID: "log1", At: at, Logs: []telemetry.Record{{
		ID: strings.Repeat("a", 64), At: at, Service: "core", Level: "INFO", Message: "starting",
	}}}
}

func localManifest(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "manifest")
	if err := os.WriteFile(path, []byte(`{"version":1,"logs_allowed":true}`), 0444); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestSenderIsolation(t *testing.T) {
	now := time.Now().UTC()
	s := testSpool(t, filepath.Join(t.TempDir(), "queue"), 0, time.Now)
	allowLogs(t, s, now)
	if err := s.Put(logPacket(now)); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(metricPacket("new", now)); err != nil {
		t.Fatal(err)
	}
	var sent atomic.Int32
	client := testSession{c: telemetry.Credential{HostID: "host", Generation: 8, ExpiresAt: now.Add(7 * 24 * time.Hour)}}
	client.upload = func(context.Context, string, []byte) (telemetry.Ack, int, error) {
		sent.Add(1)
		return telemetry.Ack{}, http.StatusForbidden, nil
	}
	sender := Sender{Client: client, Spool: s, ManifestPath: localManifest(t)}
	if err := sender.Run(t.Context()); err == nil || sent.Load() != 0 {
		t.Fatal("oldGenerationSends", sent.Load())
	}
	client.c.Generation = 7
	client.c.HostID = "other"
	sender.Client = client
	if err := sender.Run(t.Context()); err == nil || sent.Load() != 0 {
		t.Fatal("old host sent")
	}
	client.c.HostID = "host"
	logsDown := make(chan struct{})
	metricsAck := make(chan struct{})
	client.upload = func(ctx context.Context, stream string, data []byte) (telemetry.Ack, int, error) {
		if stream == "logs" {
			close(logsDown)
			<-ctx.Done()
			return telemetry.Ack{}, 0, ctx.Err()
		}
		select {
		case <-logsDown:
		case <-ctx.Done():
			return telemetry.Ack{}, 0, ctx.Err()
		}
		b := decodePacket(t, data)
		if b.ID == "new" {
			close(metricsAck)
		}
		return telemetry.Ack{ID: b.ID, LogsAllowed: true, PolicyUntil: time.Now().UTC().Add(24 * time.Hour)}, http.StatusOK, nil
	}
	sender.Client = client
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- sender.Run(ctx) }()
	select {
	case <-metricsAck:
		cancel()
	case <-ctx.Done():
		t.Fatal("metrics blocked by logs")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if p, _ := s.next("metrics", true); p.id != "" {
		t.Fatal("metricsAckWhileLogsDown", p.id)
	}
	if p, _ := s.next("logs", true); p.id != "log1" {
		t.Fatal("lost logs on transient error")
	}
}

func TestSenderIsolationPolicy(t *testing.T) {
	now := dockerTime
	clock := func() time.Time { return now }
	dir := filepath.Join(t.TempDir(), "queue")
	s := testSpool(t, dir, 0, clock)
	if s.policy(true).Until.After(now) || s.Put(logPacket(now)) == nil {
		t.Fatal("logs before grant")
	}
	allowLogs(t, s, now)
	if err := s.Put(logPacket(now)); err != nil {
		t.Fatal(err)
	}
	stale, _ := s.next("logs", true)
	if err := s.Put(metricPacket("pending", now)); err != nil {
		t.Fatal(err)
	}
	pending, _ := s.next("metrics", true)
	if err := s.withdraw(); err != nil {
		t.Fatal(err)
	}
	for _, p := range []segment{stale, pending} {
		if err := s.confirm(p, telemetry.Ack{ID: p.id, LogsAllowed: true, PolicyUntil: now.Add(24 * time.Hour)}, true); err != nil {
			t.Fatal(err)
		}
		if s.policy(true).Until.After(now) {
			t.Fatal("late ACK re-enabled logs")
		}
	}
	now = now.Add(time.Minute)
	allowLogs(t, s, now)
	if err := s.Put(metricPacket("late", now)); err != nil {
		t.Fatal(err)
	}
	p, _ := s.next("metrics", true)
	now = now.Add(24 * time.Hour)
	if err := s.confirm(p, telemetry.Ack{ID: p.id, LogsAllowed: true, PolicyUntil: now.Add(time.Minute)}, true); err != nil {
		t.Fatal(err)
	}
	if s.policy(true).Until.After(now) {
		t.Fatal("expired permission re-enabled")
	}
	now = now.Add(time.Second)
	allowLogs(t, s, now)
	if !s.policy(false).Until.IsZero() {
		t.Fatal("local denial ignored")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = testSpool(t, dir, 0, clock)
	if !s.policy(true).Until.IsZero() {
		t.Fatal("denial lost on restart")
	}
	allowLogs(t, s, now)
	page := s.policy(true)
	if err := s.withdraw(); err != nil {
		t.Fatal(err)
	}
	allowLogs(t, s, now)
	if err := s.commitLogs(page, logPacket(now), nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.next("logs", true); got.id != "" {
		t.Fatal("old read crossed permission boundary")
	}
	if err := s.Put(metricPacket("denied", now)); err != nil {
		t.Fatal(err)
	}
	denied, _ := s.next("metrics", true)
	if err := s.confirm(denied, telemetry.Ack{ID: denied.id, PolicyUntil: now.Add(24 * time.Hour)}, true); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(metricPacket("duringDenial", now)); err != nil {
		t.Fatal(err)
	}
	delayed, _ := s.next("metrics", true)
	s.policy(false)
	if err := s.confirm(delayed, telemetry.Ack{ID: delayed.id, LogsAllowed: true, PolicyUntil: now.Add(24 * time.Hour)}, true); err != nil {
		t.Fatal(err)
	}
	if !s.policy(true).Until.IsZero() {
		t.Fatal("stale grant after local denial")
	}
}

func TestSenderIsolationSplit(t *testing.T) {
	now := dockerTime
	s := testSpool(t, filepath.Join(t.TempDir(), "queue"), 0, func() time.Time { return now })
	sender := Sender{Spool: s}
	var result dockerResult
	for i := range 501 {
		result.event(now, "container", fmt.Sprintf("c%d", i), map[string]string{"instance": fmt.Sprintf("%064x", i), "state": "running"})
	}
	result.event(now, "docker_snapshot", "", map[string]string{"status": "complete"})
	result.status(now, "", "docker", "ok")
	var samples []telemetry.Sample
	for i := range 4097 {
		samples = append(samples, telemetry.Sample{Container: fmt.Sprintf("c%d", i), Metric: "container_cpu_percent", Value: 1})
	}
	_, host := (&Sampler{}).Read(now)
	if err := sender.queueMetrics(now, 7, samples, host, result.Events); err != nil {
		t.Fatal(err)
	}
	var counts = map[string]int{}
	for range 2 {
		p, err := s.next("metrics", true)
		if err != nil {
			t.Fatal(err)
		}
		b := decodePacket(t, p.data)
		if err := telemetry.Validate(b, now); err != nil {
			t.Fatal(err)
		}
		for _, e := range b.Events {
			counts[e.Kind]++
			if e.Kind == "docker_snapshot" && e.Fields["status"] != "complete" {
				t.Fatal("split discarded Docker completeness")
			}
		}
		counts["samples"] += len(b.Samples)
		if err := s.Ack("metrics", p.id); err != nil {
			t.Fatal(err)
		}
	}
	if counts["samples"] != 4097 || counts["container"] != 501 || counts["collector"] != 1 || counts["docker_snapshot"] != 1 {
		t.Fatal(counts)
	}
	for _, id := range []string{"backlog1", "backlog2"} {
		if err := s.Put(metricPacket(id, now.Add(-time.Hour))); err != nil {
			t.Fatal(err)
		}
	}
	result.event(now, "oom", "c500", nil)
	if err := sender.queueMetrics(now, 7, samples, host, result.Events); err != nil {
		t.Fatal(err)
	}
	var sent []telemetry.Batch
	sender.Client = testSession{upload: func(_ context.Context, _ string, data []byte) (telemetry.Ack, int, error) {
		b := decodePacket(t, data)
		sent = append(sent, b)
		if len(sent) == 1 {
			if err := s.Put(metricPacket("newer", now.Add(10*time.Second))); err != nil {
				t.Fatal(err)
			}
		}
		return telemetry.Ack{ID: b.ID, PolicyUntil: now.Add(time.Hour)}, 200, nil
	}}
	if retry, err := sender.flush(t.Context(), "metrics"); retry || err != nil || len(sent) != 3 ||
		!sent[0].At.Equal(now) || !sent[1].At.Equal(now) || sent[2].ID != "backlog1" {
		t.Fatal("fresh measurement split by backlog", retry, err, len(sent))
	}
	joined, err := telemetry.JoinMetrics([]telemetry.Batch{sent[1], sent[0]}, now)
	if err != nil || len(joined.Samples) != 4097 || joined.Events[len(joined.Events)-1].Kind != "oom" {
		t.Fatal("sender fragments did not reassemble", err)
	}
	for range 1000 {
		result.status(now, "c500", "stats", "unavailable")
	}
	if err := sender.queueMetrics(now, 7, samples, host, result.Events); err != nil {
		t.Fatal(err)
	}
	if retry, err := sender.flush(t.Context(), "metrics"); retry || err != nil || len(sent) != 8 || sent[7].ID != "backlog2" {
		t.Fatal("four-part inventory starved historical traffic", retry, err, len(sent))
	}
}

func TestSenderResumesFreshMeasurement(t *testing.T) {
	for _, tc := range []struct {
		name           string
		failAt, status int
		delay          time.Duration
		limit          int64
		want           []uint64
		lost           uint64
	}{
		{"unavailable", 2, 503, 10 * time.Second, 0, []uint64{2, 1, 1, 4, 3}, 0},
		{"rate-limit", 2, 429, 30 * time.Second, 0, []uint64{2, 1, 1, 4, 3}, 0},
		{"lost-first-reply", 1, 0, 10 * time.Second, 0, []uint64{2, 2, 1, 4, 3}, 0},
		{"expired", 2, 503, 31 * time.Second, 0, []uint64{2, 1, 4, 3, 1}, 0},
		{"evicted", 2, 503, 10 * time.Second, 16 << 10, []uint64{2, 1, 4, 3}, 1},
		{"permanent", 2, 409, 10 * time.Second, 0, []uint64{2, 1, 4, 3}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := dockerTime
			dir := filepath.Join(t.TempDir(), "q")
			open := func() *Spool { return testSpool(t, dir, tc.limit, func() time.Time { return now }) }
			var attempts []uint64
			var accepted []telemetry.Batch
			client := testSession{upload: func(_ context.Context, _ string, data []byte) (telemetry.Ack, int, error) {
				b := decodePacket(t, data)
				attempts = append(attempts, b.Seq)
				if len(attempts) == tc.failAt {
					if tc.status == 0 {
						return telemetry.Ack{}, 0, context.DeadlineExceeded
					}
					return telemetry.Ack{}, tc.status, nil
				}
				accepted = append(accepted, b)
				return telemetry.Ack{ID: b.ID}, 200, nil
			}}
			s := &Sender{Spool: open(), Client: client}
			queue := func(group string) {
				t.Helper()
				for i := range 2 {
					b := metricPacket(fmt.Sprintf("%s-%d", group, i), now)
					b.Fragment = &telemetry.Fragment{ID: group, Index: i, Count: 2}
					if i == 1 {
						b.Samples[0].Metric = "load5"
						if group == "first" {
							b.Events = []telemetry.Event{{ID: "oom", Kind: "oom", Container: "core", At: now}}
						}
					}
					if err := s.Spool.Put(b); err != nil {
						t.Fatal(err)
					}
				}
			}
			flush := func(want bool) {
				t.Helper()
				if retry, err := s.flush(t.Context(), "metrics"); retry != want || err != nil {
					t.Fatal(retry, err)
				}
			}
			queue("first")
			flush(tc.status != 409)
			now = now.Add(tc.delay)
			queue("second")
			if tc.name != "unavailable" {
				if err := s.Spool.Close(); err != nil {
					t.Fatal(err)
				}
				s = &Sender{Spool: open(), Client: client}
			}
			flush(false)
			if !slices.Equal(attempts, tc.want) {
				t.Fatalf("attempts %v, want %v", attempts, tc.want)
			}
			if tc.lost == 0 && tc.delay <= 30*time.Second {
				b, err := telemetry.JoinMetrics([]telemetry.Batch{accepted[1], accepted[0]}, now)
				if err != nil || len(b.Events) != 1 || b.Events[0].Kind != "oom" {
					t.Fatal("OOM measurement incomplete", err)
				}
			}
			if size, lost := s.Spool.Stats(); size != 0 || lost != tc.lost {
				t.Fatal(size, lost)
			}
		})
	}
}

func TestSenderYieldsWhenMeasurementExpiresDuringUpload(t *testing.T) {
	for _, mode := range []string{"resume", "arrival"} {
		t.Run(mode, func(t *testing.T) {
			now := dockerTime
			q := testSpool(t, filepath.Join(t.TempDir(), "q"), 0, func() time.Time { return now })
			if err := q.Put(metricPacket("backlog", now.Add(-time.Hour))); err != nil {
				t.Fatal(err)
			}
			queueMeasurement(t, q, now, "first", 4)
			var attempts []uint64
			s := Sender{Spool: q, Client: testSession{upload: func(_ context.Context, _ string, data []byte) (telemetry.Ack, int, error) {
				b := decodePacket(t, data)
				attempts = append(attempts, b.Seq)
				if now.Equal(dockerTime) && b.Seq == 4 {
					return telemetry.Ack{}, 503, nil
				}
				if now.Equal(dockerTime.Add(29 * time.Second)) {
					now = now.Add(2 * time.Second)
					if mode == "arrival" {
						queueMeasurement(t, q, now, "second", 2)
					}
				}
				return telemetry.Ack{ID: b.ID}, 200, nil
			}}}
			flush := func(want bool) {
				t.Helper()
				if retry, err := s.flush(t.Context(), "metrics"); retry != want || err != nil {
					t.Fatal(retry, err)
				}
			}
			want := []uint64{5, 7, 6, 1}
			if mode == "resume" {
				flush(true)
				want = []uint64{5, 4, 4, 7, 6, 1}
			}
			now = now.Add(29 * time.Second)
			if mode == "resume" {
				queueMeasurement(t, q, now, "second", 2)
			}
			flush(false)
			if !slices.Equal(attempts, want) {
				t.Fatalf("attempts %v, want %v", attempts, want)
			}
			flush(false)
			if size, lost := q.Stats(); size != 0 || lost != 0 {
				t.Fatal("stranded expired segments", size, lost)
			}
		})
	}
}

func TestSenderSingleRetryKeepsFreshPriority(t *testing.T) {
	now := dockerTime
	q := testSpool(t, filepath.Join(t.TempDir(), "q"), 0, func() time.Time { return now })
	var attempts []string
	s := Sender{Spool: q, Client: testSession{upload: func(_ context.Context, _ string, data []byte) (telemetry.Ack, int, error) {
		b := decodePacket(t, data)
		attempts = append(attempts, b.ID)
		if len(attempts) == 1 {
			return telemetry.Ack{}, 503, nil
		}
		return telemetry.Ack{ID: b.ID}, 200, nil
	}}}
	for i, id := range []string{"old", "new"} {
		if err := q.Put(metricPacket(id, now)); err != nil {
			t.Fatal(err)
		}
		if retry, err := s.flush(t.Context(), "metrics"); retry != (i == 0) || err != nil {
			t.Fatal(retry, err)
		}
		now = now.Add(10 * time.Second)
	}
	if !slices.Equal(attempts, []string{"old", "new", "old"}) {
		t.Fatal(attempts)
	}
}

func TestSenderIsolationRetry(t *testing.T) {
	now := dockerTime
	s := testSpool(t, filepath.Join(t.TempDir(), "queue"), 0, func() time.Time { return now })
	for _, id := range []string{"old", "second", "third", "fresh"} {
		if err := s.Put(metricPacket(id, now)); err != nil {
			t.Fatal(err)
		}
	}
	var ids []string
	status := http.StatusTooManyRequests
	client := testSession{upload: func(ctx context.Context, stream string, data []byte) (telemetry.Ack, int, error) {
		b := decodePacket(t, data)
		ids = append(ids, b.ID)
		if !b.At.Equal(now) || b.ID == "fresh" && b.Seq != 4 {
			t.Error("mutated retry")
		}
		id := b.ID
		if status == http.StatusOK && len(ids) == 3 {
			id = "wrong"
		}
		return telemetry.Ack{ID: id, PolicyUntil: now.Add(24 * time.Hour)}, status, nil
	}}
	sender := Sender{Client: client, Spool: s, ManifestPath: localManifest(t)}
	for _, code := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable, http.StatusOK, http.StatusOK} {
		status = code
		retry, err := sender.flush(t.Context(), "metrics")
		if err != nil || retry != (len(ids) <= 3) {
			t.Fatal(ids, retry, err)
		}
	}
	if strings.Join(ids, ",") != "fresh,fresh,fresh,fresh,old,second" {
		t.Fatal(ids)
	}
	status = http.StatusBadRequest
	if retry, err := sender.flush(t.Context(), "metrics"); retry || err != nil || s.state.Permanent != 1 || s.state.Losses != 1 {
		t.Fatal("permanent handling", retry, err)
	}
	allowLogs(t, s, now)
	if err := s.Put(logPacket(now)); err != nil {
		t.Fatal(err)
	}
	status = http.StatusForbidden
	if _, err := sender.flush(t.Context(), "logs"); err != nil || !s.policy(true).Until.IsZero() {
		t.Fatal("403 did not withdraw", err)
	}
	if err := s.Put(metricPacket("last", now)); err != nil {
		t.Fatal(err)
	}
	if _, err := sender.flush(t.Context(), "metrics"); !errors.Is(err, telemetry.ErrReenroll) {
		t.Fatal("revocation ignored", err)
	}
}

func TestSenderIsolationWithdrawInFlight(t *testing.T) {
	now := time.Now().UTC()
	s := testSpool(t, filepath.Join(t.TempDir(), "queue"), 0, time.Now)
	allowLogs(t, s, now)
	if err := s.Put(logPacket(now)); err != nil {
		t.Fatal(err)
	}
	client := testSession{upload: func(ctx context.Context, stream string, data []byte) (telemetry.Ack, int, error) {
		if err := s.withdraw(); err != nil {
			t.Fatal(err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(100 * time.Millisecond):
			t.Fatal("withdrawal left an active log request")
		}
		return telemetry.Ack{}, 0, ctx.Err()
	}}
	sender := Sender{Client: client, Spool: s, ManifestPath: localManifest(t)}
	if _, err := sender.flush(t.Context(), "logs"); err != nil {
		t.Fatal(err)
	}
}

func TestSenderIsolationCursor(t *testing.T) {
	core := containerFixture("a", "core")
	f, source, path := startFixture(t, core)
	installFixture(t, path, true, core)
	f.edit(func() {
		f.logs = fixtureFrames(`{"time":"2026-12-22T11:59:58Z","level":"INFO","msg":"starting","service":"core"}`)
	})
	dir := filepath.Join(t.TempDir(), "q")
	now := dockerTime.Add(-2 * time.Second)
	clock := func() time.Time { return now }
	s := testSpool(t, dir, 0, clock)
	sender := Sender{Spool: s, Sampler: &Sampler{}, Docker: source, ManifestPath: path}
	if err := sender.collect(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	f.edit(func() {
		if f.reads[core.id] != 0 {
			t.Fatal("log read before grant")
		}
	})
	allowLogs(t, s, now)
	now = dockerTime
	if err := sender.collect(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	logs, err := s.next("logs", true)
	if err != nil || len(decodePacket(t, logs.data).Logs) != 1 {
		t.Fatal("log page not queued", err)
	}
	metrics, _ := s.next("metrics", true)
	b := decodePacket(t, metrics.data)
	if err := telemetry.Validate(b, now); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, e := range b.Events {
		seen[e.Kind] = true
	}
	for _, sample := range b.Samples {
		seen[sample.Metric] = true
	}
	for _, key := range []string{"collector", "collector_losses_total", "collector_queue_bytes", "docker_snapshot", "container"} {
		if !seen[key] {
			t.Error("missing", key)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = testSpool(t, dir, 0, clock)
	st := s.policy(true)
	if !st.Cursors[core.id].At.Equal(now) || st.Until.IsZero() {
		t.Fatal("restart lost cursor or policy", st)
	}
	if err := os.Mkdir(filepath.Join(dir, ".partial"), 0700); err != nil {
		t.Fatal(err)
	}
	next := map[string]LogCursor{core.id: {At: now, Offset: 10}}
	if err := s.commitLogs(st, logPacket(now), next); err == nil {
		t.Fatal("simulated write succeeded")
	}
	if s.policy(true).Cursors[core.id].Offset == 10 {
		t.Fatal("cursor advanced across failed segment")
	}
	if err := os.Remove(filepath.Join(dir, ".partial")); err != nil {
		t.Fatal(err)
	}
	if err := s.commitLogs(st, telemetry.Batch{}, next); err != nil || s.policy(true).Cursors[core.id].Offset != 10 {
		t.Fatal("filtered page cursor", err)
	}
}

func TestSenderIsolationPartialEvents(t *testing.T) {
	now := dockerTime
	st := spoolState{}
	for i := range 2 {
		result := dockerResult{Events: []telemetry.Event{{ID: "stable", At: now.Add(-3 * time.Second), Kind: "restart"}}}
		result.status(now, "", "docker", "unavailable")
		recent, ok := mergeEvents(&result, st, now)
		if ok || len(result.Events) != 2-i {
			t.Fatal("partial snapshot duplicated event", i)
		}
		st.Recent = recent
	}
}
