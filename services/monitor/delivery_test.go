package monitor

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type chatRecorder struct {
	fakeMessenger
	reg      *Registry
	attempts map[int64]int
}

func (m *chatRecorder) Send(ctx context.Context, chat int64, text string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if err := m.reg.Ready(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	m.attempts[chat]++
	first := m.attempts[chat] == 1
	m.mu.Unlock()
	if chat == 22 && first {
		return errors.New("unavailable")
	}
	return m.fakeMessenger.Send(ctx, chat, text)
}

func TestOutboxPerChat(t *testing.T) {
	dir := t.TempDir()
	ctx := t.Context()
	msg := &chatRecorder{reg: testRegistry(t, dir), attempts: map[int64]int{}}
	cfg := Config{ChatIDs: []int64{22, 11, 11}}
	e := NewEngine(msg.reg, msg, cfg)
	recoveryOK(t, e.Observe(ctx, Snapshot{"probe:1", time.Now(), true, []Problem{{Key: "api", Level: 1, Text: "down"}}}))
	if e.Deliver(ctx) == nil {
		t.Fatal("missing failure")
	}
	if len(msg.sent) != 1 || msg.sent[0].chat != 11 {
		t.Fatal(msg.sent)
	}
	recoveryOK(t, msg.reg.Close())
	msg.reg = testRegistry(t, dir)
	e = NewEngine(msg.reg, msg, cfg)
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			if err := e.Deliver(ctx); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if len(msg.sent) != 2 || msg.sent[1].chat != 22 || msg.attempts[11] != 1 || msg.attempts[22] != 2 {
		t.Fatalf("%v %v", msg.sent, msg.attempts)
	}
}

func TestOutboxPerChatMute(t *testing.T) {
	e, msg, now := incidentFixture(t)
	ctx := t.Context()
	s := Snapshot{"probe:1", *now, true, []Problem{{Key: "api", Level: 1, Text: "down"}}}
	recoveryOK(t, e.Observe(ctx, s))
	recoveryOK(t, e.Deliver(ctx))
	var id string
	recoveryOK(t, e.reg.db.QueryRow("SELECT id FROM incidents").Scan(&id))
	recoveryOK(t, e.Take(ctx, "ivan", id))
	recoveryOK(t, e.Comment(ctx, "ivan", id, "проверяю"))
	recoveryOK(t, e.Mute(ctx, "ivan", id))
	*now = now.Add(time.Hour - time.Second)
	s.At, s.Problems[0].Level = *now, 2
	recoveryOK(t, e.Observe(ctx, s))
	recoveryOK(t, e.Deliver(ctx))
	if len(msg.take()) != 1 || incidentCount(t, e, "owner='ivan' AND status='working' AND level=2") != 1 {
		t.Fatal("mute lost observation or sent escalation")
	}
	*now = now.Add(time.Second)
	s.At, s.Problems[0].Level = *now, 3
	recoveryOK(t, e.Observe(ctx, s))
	*now = now.Add(time.Second)
	s.At, s.Problems = *now, nil
	recoveryOK(t, e.Observe(ctx, s))
	recoveryOK(t, e.Deliver(ctx))
	got := msg.take()
	if len(got) != 2 || !strings.Contains(got[1].text, "Починилось") || incidentCount(t, e, "reason='recovered'") != 1 {
		t.Fatal(got)
	}
	if e.Take(ctx, "new", id) == nil {
		t.Fatal("reopened incident")
	}
}

func TestOutboxRestore(t *testing.T) {
	e, _, now := incidentFixture(t)
	dir := e.reg.dir
	ctx := t.Context()
	activeCollector(t, e, *now)
	*now = now.Add(3 * time.Minute)
	recoveryOK(t, e.EvaluateCollector(ctx, testHostID))
	if incidentCount(t, e, "rule='silence'") != 1 {
		t.Fatal("missing initial silence")
	}
	recoveryOK(t, e.Observe(ctx, Snapshot{"probe:x", *now, true, []Problem{{Key: "key", Level: 1, Text: "stale"}}}))
	recoveryOK(t, e.reg.Close())
	file := filepath.Join(t.TempDir(), "copy.db")
	recoveryOK(t, Backup(ctx, dir, file))
	for range 2 {
		recoveryOK(t, Restore(ctx, dir, file))
	}
	msg := &fakeMessenger{}
	for range 2 {
		reg := testRegistry(t, dir)
		e = NewEngine(reg, msg, Config{ChatIDs: []int64{2}})
		recoveryOK(t, e.EvaluateCollector(ctx, testHostID))
		recoveryOK(t, e.Deliver(ctx))
		if incidentCount(t, e, "source='probe:x'") != 1 {
			t.Fatal("lost history")
		}
		var count int
		recoveryOK(t, reg.db.QueryRow("SELECT count(*) FROM incident_history WHERE kind='restore'").Scan(&count))
		if count != 1 {
			t.Fatal("restore closure missing")
		}
		recoveryOK(t, reg.Close())
	}
	got := msg.take()
	if len(got) != 1 || !strings.Contains(got[0].text, "повторная регистрация") || !strings.Contains(got[0].text, "1") {
		t.Fatal(got)
	}
}

func TestOutboxPerChatReconcile(t *testing.T) {
	e, msg, now := incidentFixture(t)
	ctx := t.Context()
	e = NewEngine(e.reg, msg, Config{ChatIDs: []int64{12, 34}})
	s := Snapshot{"registry", *now, true, []Problem{{Key: "sqlite", Level: 2, Text: "down"}}}
	recoveryOK(t, e.Reconcile(ctx, s, []int64{12}))
	recoveryOK(t, e.Observe(ctx, s))
	recoveryOK(t, e.Deliver(ctx))
	got := msg.take()
	if len(got) != 1 || got[0].chat != 34 {
		t.Fatal(got)
	}
	*now = now.Add(time.Minute)
	s.At, s.Problems = *now, nil
	recoveryOK(t, e.ObserveSilent(ctx, s))
	recoveryOK(t, e.Deliver(ctx))
	if len(msg.take()) != 0 || incidentCount(t, e, "reason='recovered'") != 1 {
		t.Fatal("silent recovery")
	}
}

func TestOutboxPerChatLimit(t *testing.T) {
	e, msg, now := incidentFixture(t)
	ctx := t.Context()
	recoveryOK(t, e.Observe(ctx, Snapshot{"probe:1", *now, true, []Problem{{Key: "api", Level: 1, Text: strings.Repeat("x", 5000)}}}))
	recoveryOK(t, e.Deliver(ctx))
	got := msg.take()
	if len(got) != 1 || len([]rune(got[0].text)) > 4096 {
		t.Fatal("oversized message can block later alerts")
	}
}
