package collector

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ITG-Labs/sylph/pkg/telemetry"
)

func testSpool(t *testing.T, dir string, limit int64, now func() time.Time) *Spool {
	t.Helper()
	s, err := openSpool(dir, "host", 7, limit, now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func metricPacket(id string, at time.Time) telemetry.Batch {
	return telemetry.Batch{Version: 1, Generation: 7, Stream: "metrics", ID: id, At: at, Samples: []telemetry.Sample{{Metric: "load1", Value: 1}}}
}

func decodePacket(t *testing.T, data []byte) telemetry.Batch {
	t.Helper()
	z, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	var b telemetry.Batch
	if err := json.NewDecoder(z).Decode(&b); err != nil {
		t.Fatal(err)
	}
	return b
}

func TestSpoolRestart(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "spool")
	now := func() time.Time { return dockerTime }
	const limit = 24 << 10
	s := testSpool(t, dir, limit, now)
	if _, err := openSpool(dir, "host", 7, limit, now); err == nil {
		t.Fatal("two writers")
	}
	for i := 1; i <= 12; i++ {
		if err := s.Put(metricPacket(fmt.Sprintf("b%d", i), dockerTime.Add(-time.Duration(13-i)*time.Minute))); err != nil {
			t.Fatal(err)
		}
	}
	size, loss := s.Stats()
	if size > limit || loss == 0 {
		t.Fatal(size, loss)
	}
	first, err := s.next("metrics", true)
	if err != nil || first.id != "b12" {
		t.Fatal("fresh first", first.id, err)
	}
	old, err := s.next("metrics", false)
	if err != nil || old.id == "b1" || old.id == first.id {
		t.Fatal("eviction order", old.id, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".partial"), []byte("interrupted"), 0600); err != nil {
		t.Fatal(err)
	}
	s = testSpool(t, dir, limit, now)
	replay, err := s.next("metrics", true)
	if err != nil || !bytes.Equal(first.data, replay.data) {
		t.Fatal("changed replay", err)
	}
	b := decodePacket(t, replay.data)
	if b.Seq != 12 || !b.At.Equal(dockerTime.Add(-time.Minute)) || b.Generation != 7 {
		t.Fatal(b)
	}
	if err := s.Ack("logs", b.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.next("metrics", true); got.id != b.ID {
		t.Fatal("wrong stream deleted")
	}
	if err := s.Ack("metrics", b.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []struct {
		host string
		gen  uint64
	}{{"other", 7}, {"host", 8}} {
		if _, err := openSpool(dir, bad.host, bad.gen, limit, now); err == nil {
			t.Fatal("previous binding reused")
		}
	}
	s = testSpool(t, dir, limit, now)
	if _, got := s.Stats(); got != loss {
		t.Fatal("loss count reset")
	}
	if err := s.Put(metricPacket("new", dockerTime)); err != nil {
		t.Fatal(err)
	}
	got, _ := s.next("metrics", true)
	if decodePacket(t, got.data).Seq != 13 {
		t.Fatal("sequence reset")
	}
	var diskBytes int64
	files, _ := os.ReadDir(dir)
	for _, file := range files {
		info, err := file.Info()
		if err != nil || info.Mode().Perm() != 0600 || file.Name() == ".partial" {
			t.Fatal(file, err)
		}
		diskBytes += info.Size()
	}
	prod, err := OpenSpool(filepath.Join(t.TempDir(), "prod"), "host", 7)
	if err != nil {
		t.Fatal(err)
	}
	defer prod.Close()
	if diskBytes > limit || diskBytes > 256<<20 || prod.limit != 256<<20 {
		t.Fatal(diskBytes, prod.limit)
	}
}

func queueMeasurement(t *testing.T, q *Spool, at time.Time, group string, count int) {
	t.Helper()
	for i := range count {
		b := metricPacket(fmt.Sprintf("%s-%d", group, i), at)
		b.Fragment = &telemetry.Fragment{ID: group, Index: i, Count: count}
		b.Samples = nil
		b.Events = []telemetry.Event{{ID: b.ID, Kind: "start", Container: "core", At: at}}
		if err := q.Put(b); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSpoolSelectsPendingPartWithNewArrival(t *testing.T) {
	now := dockerTime
	q := testSpool(t, filepath.Join(t.TempDir(), "q"), 0, func() time.Time { return now })
	queueMeasurement(t, q, now, "first", 2)
	p, err := q.next("metrics", true)
	if err != nil || p.seq != 2 {
		t.Fatal(p.seq, err)
	}
	if err := q.Ack("metrics", p.id); err != nil {
		t.Fatal(err)
	}
	now = now.Add(10 * time.Second)
	queueMeasurement(t, q, now, "second", 2)
	p, err = q.nextSegment("metrics", true, 0)
	if err != nil || p.seq != 1 {
		t.Fatalf("new arrival displaced pending part: seq=%d, err=%v", p.seq, err)
	}
}

func TestSpoolRestartLostACK(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "spool")
	clock := func() time.Time { return dockerTime }
	s := testSpool(t, dir, 0, clock)
	if err := s.Put(metricPacket("unconfirmed", dockerTime.Add(-time.Hour))); err != nil {
		t.Fatal(err)
	}
	var sent []byte
	client := testSession{upload: func(_ context.Context, _ string, data []byte) (telemetry.Ack, int, error) {
		if sent == nil {
			sent = data
			return telemetry.Ack{}, 0, context.DeadlineExceeded
		}
		if !bytes.Equal(data, sent) {
			t.Fatal("retried with different payload")
		}
		return telemetry.Ack{ID: "unconfirmed", PolicyUntil: dockerTime.Add(time.Hour)}, http.StatusOK, nil
	}}
	sender := Sender{Client: client, Spool: s, ManifestPath: localManifest(t)}
	if retry, err := sender.flush(t.Context(), "metrics"); !retry || err != nil || sent == nil {
		t.Fatal("lost reply not retried", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	sender.Spool = testSpool(t, dir, 0, clock)
	if retry, err := sender.flush(t.Context(), "metrics"); retry || err != nil {
		t.Fatal("replay", err)
	}
	if size, lost := sender.Spool.Stats(); size != 0 || lost != 0 {
		t.Fatal(size, lost)
	}
}

func TestSpoolRestartSharedQuota(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "queue")
	clock := func() time.Time { return dockerTime }
	s := testSpool(t, dir, 24<<10, clock)
	allowLogs(t, s, dockerTime)
	if err := s.Put(logPacket(dockerTime)); err != nil {
		t.Fatal(err)
	}
	for i := range 4 {
		if err := s.Put(metricPacket(fmt.Sprintf("test%d", i), dockerTime)); err != nil {
			t.Fatal(err)
		}
	}
	if p, err := s.next("logs", false); err != nil || p.id != "" {
		t.Fatal("oldest log survived metrics pressure", err)
	}
	if size, lost := s.Stats(); size > 24<<10 || lost == 0 {
		t.Fatal(size, lost)
	}
}

func TestSpoolRestartClockSkew(t *testing.T) {
	for _, skew := range []time.Duration{-time.Second, time.Second} {
		t.Run(skew.String(), func(t *testing.T) {
			now := dockerTime
			clock := func() time.Time { return now }
			dir := filepath.Join(t.TempDir(), "q")
			s := testSpool(t, dir, 0, clock)
			if err := s.Put(metricPacket("first", now)); err != nil {
				t.Fatal(err)
			}
			p, err := s.next("metrics", true)
			if err != nil {
				t.Fatal(err)
			}
			ack := telemetry.Ack{ID: p.id, LogsAllowed: true, PolicyUntil: now.Add(24*time.Hour + skew)}
			if err := s.confirm(p, ack, true); err != nil {
				t.Fatal(err)
			}
			want := now.Add(24*time.Hour + min(skew, 0))
			if got := s.policy(true).Until; !got.Equal(want) {
				t.Fatalf("lease %v want %v", got, want)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			s = testSpool(t, dir, 0, clock)
			now = now.Add(500 * time.Millisecond)
			if err := s.confirm(p, ack, true); err != nil {
				t.Fatal(err)
			}
			if got := s.policy(true).Until; !got.Equal(want) {
				t.Fatalf("replayed grant changed lease to %v", got)
			}
			if err := s.Put(metricPacket("late", now)); err != nil {
				t.Fatal(err)
			}
			late, err := s.next("metrics", true)
			if err != nil {
				t.Fatal(err)
			}
			older := telemetry.Ack{ID: late.id, LogsAllowed: true, PolicyUntil: ack.PolicyUntil.Add(-250 * time.Millisecond)}
			if err := s.confirm(late, older, true); err != nil {
				t.Fatal(err)
			}
			if got := s.policy(true).Until; !got.Equal(want) {
				t.Fatalf("older server ACK extended lease to %v", got)
			}
			now = want
			if err := s.confirm(p, ack, true); err != nil {
				t.Fatal(err)
			}
			if !s.policy(true).Until.IsZero() {
				t.Fatal("expired grant reactivated")
			}
			if err := s.Put(metricPacket("next", now)); err != nil {
				t.Fatal(err)
			}
			next, err := s.next("metrics", true)
			if err != nil {
				t.Fatal(err)
			}
			ack.ID = next.id
			ack.PolicyUntil = now.Add(24*time.Hour + skew)
			if err := s.confirm(next, ack, false); err != nil || !s.policy(true).Until.IsZero() {
				t.Fatal("local denial ignored", err)
			}
		})
	}
}

func TestSpoolRestartInterruptedLoss(t *testing.T) {
	for _, kind := range []string{"eviction", "withdrawal", "permanent", "corruption"} {
		t.Run(kind, func(t *testing.T) {
			const limit = 24 << 10
			dir := filepath.Join(t.TempDir(), "q")
			clock := func() time.Time { return dockerTime }
			s := testSpool(t, dir, limit, clock)
			allowLogs(t, s, dockerTime)
			stream := "metrics"
			if kind == "withdrawal" {
				stream = "logs"
			}
			for i := range 4 {
				b := metricPacket(fmt.Sprintf("test%d", i), dockerTime)
				if stream == "logs" && i < 3 {
					b = logPacket(dockerTime)
					b.ID = fmt.Sprintf("log%d", i)
				}
				if err := s.Put(b); err != nil {
					t.Fatal(err)
				}
			}
			entries := s.queues[stream]
			first := s.path(entries[0].name)
			victim := entries[1]
			target := s.path(victim.name)
			held := filepath.Join(filepath.Dir(dir), "held")
			if kind == "corruption" {
				target = first
				if err := os.WriteFile(first, []byte("corrupt"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Link(first, held); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Rename(target, held); err != nil {
				t.Fatal(err)
			}
			var err error
			var lost, permanent uint64
			switch kind {
			case "eviction":
				lost = 2
				err = s.makeRoom(8192)
			case "withdrawal":
				lost = 3
				err = s.withdraw()
			case "permanent":
				lost, permanent = 1, 1
				err = s.ack(victim, true)
			case "corruption":
				lost = 1
				if _, err := s.next(stream, false); err != nil {
					t.Fatal(err)
				}
			}
			if kind != "corruption" && err == nil {
				t.Fatal("expected interrupted deletion")
			}
			if kind != "permanent" {
				if _, err := os.Stat(first); !os.IsNotExist(err) {
					t.Fatal("did not interrupt after first unlink", err)
				}
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(held, target); err != nil {
				t.Fatal(err)
			}
			for restart := range 2 {
				s = testSpool(t, dir, limit, clock)
				size, got := s.Stats()
				if got != lost || s.state.Permanent != permanent || size != int64(4-lost)*4096 {
					t.Fatalf("restart %d: losses=%d permanent=%d bytes=%d want %d/%d/%d", restart, got, s.state.Permanent, size, lost, permanent, (4-lost)*4096)
				}
				if _, err := os.Stat(target); !os.IsNotExist(err) {
					t.Fatal("pending deletion not completed", err)
				}
				if kind == "withdrawal" && !s.policy(true).Until.IsZero() {
					t.Fatal("withdrawal lost")
				}
				var used int64
				files, err := os.ReadDir(dir)
				if err != nil {
					t.Fatal(err)
				}
				for _, file := range files {
					info, err := file.Info()
					if err != nil {
						t.Fatal(err)
					}
					used += (info.Size() + 4095) / 4096 * 4096
				}
				if used > limit {
					t.Fatalf("quota exceeded: %d", used)
				}
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
