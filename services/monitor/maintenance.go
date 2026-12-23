package monitor

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

func (s *session) checkStorage(ctx context.Context, stream string) {
	live := s.api.admin.live
	health, err := s.api.history.Health(ctx, stream)
	if errors.Is(err, errBusy) {
		return
	}
	now := s.api.reg.now().UTC()
	snap := Snapshot{Source: "storage:" + stream, At: now, Complete: true}
	sig := observed("up", stream, now, "")
	live.mu.Lock()
	if live.storage == nil {
		live.storage = map[string]storageView{}
	}
	prev, ok := live.storage[stream]
	if err != nil {
		sig = observed("down", stream, now, "unavailable")
		if health.ReadOnly || health.FreeBytes > 0 && health.FreeBytes < health.ReserveBytes {
			sig.Reason = "disk"
		}
		snap.Problems = []Problem{{Key: stream, Category: "storage", Level: 2, Text: "Monitor: хранилище " + stream + " недоступно для записи"}}
	} else if ok && prev.Signal.Status != "down" && health.Rejected > prev.Health.Rejected {
		sig = observed("warning", stream, now, "rejected")
		snap.Problems = []Problem{{Key: stream, Category: "storage", Level: 1, Text: "Monitor: хранилище " + stream + " отклоняет записи"}}
	}
	live.storage[stream] = storageView{sig, health}
	live.mu.Unlock()
	if !s.api.offline.Load() {
		write, stop := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer stop()
		_ = s.engine.Observe(write, snap)
	}
}

func (s *session) collectors(ctx context.Context) {
	reg := s.api.reg
	if reg.Ready(ctx) != nil {
		return
	}
	rows, err := reg.db.QueryContext(ctx, "SELECT id FROM hosts ORDER BY id")
	if err != nil {
		return
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) != nil {
			return
		}
		ids = append(ids, id)
	}
	if rows.Err() != nil {
		return
	}
	for _, id := range ids {
		if s.api.offline.Load() || ctx.Err() != nil {
			return
		}
		_ = s.engine.EvaluateCollector(ctx, id)
	}
}

func (s *session) maintain(ctx context.Context) {
	for id, deadline := range s.api.admin.live.local {
		if s.api.offline.Load() {
			return
		}
		_ = s.engine.ObserveCertificate(ctx, id, deadline)
	}
	reg := s.api.reg
	if err := s.engine.write(ctx, func(tx *sql.Tx) error {
		now := reg.now().UTC()
		if err := expireRequests(ctx, tx, now); err != nil {
			return err
		}
		before := now.Add(-365 * 24 * time.Hour)
		_, err := tx.ExecContext(ctx, `DELETE FROM incidents WHERE id IN (SELECT id FROM incidents WHERE closed_at<?1 LIMIT 256);
			DELETE FROM incident_imports WHERE rowid IN (SELECT rowid FROM incident_imports WHERE at<?1 LIMIT 256);
			DELETE FROM outbox WHERE id IN (SELECT id FROM outbox WHERE incident_id IS NULL AND sent_at<?1 LIMIT 256);
			DELETE FROM audit WHERE id IN (SELECT id FROM audit WHERE at<?2 LIMIT 2048)`, before.UnixNano(), before.Unix())
		return err
	}); err != nil {
		return
	}
	for ctx.Err() == nil && !s.api.offline.Load() {
		if n, err := reg.PruneReceipts(ctx); err != nil || n < 256 {
			return
		}
	}
}
