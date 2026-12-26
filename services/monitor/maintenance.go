package monitor

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"sort"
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

const collectorBatchSize = 10

func (s *session) collectors(ctx context.Context) error {
	if err := s.collectorScanReady(ctx); err != nil {
		return err
	}
	reg := s.api.reg
	if err := reg.Ready(ctx); err != nil {
		return err
	}
	rows, err := reg.db.QueryContext(ctx, "SELECT id FROM hosts ORDER BY id")
	if err != nil {
		return err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	start := sort.Search(len(ids), func(i int) bool { return ids[i] > s.collectorAfter })
	if start > 0 && start < len(ids) {
		ids = slices.Concat(ids[start:], ids[:start])
	}
	limit := s.collectorLimit
	if limit == 0 {
		limit = collectorBatchSize
	}
	var firstErr error
	committed := false
	for len(ids) > 0 {
		n := min(len(ids), limit)
		batch := ids[:n:n]
		ids = ids[n:]
		for len(batch) > 0 {
			failed, err := s.collectorBatch(ctx, batch)
			if err == nil {
				s.collectorAfter = batch[len(batch)-1]
				if committed || ctx.Err() != nil {
					s.collectorLimit = 0
				}
				committed = true
				limit = collectorBatchSize
				break
			}
			if failed < 0 || ctx.Err() != nil || s.api.offline.Load() {
				if !committed && ctx.Err() != nil && !s.api.offline.Load() {
					s.collectorLimit = max(1, len(batch)/2)
				}
				return errors.Join(firstErr, err)
			}
			if firstErr == nil {
				firstErr = err
			}
			batch = slices.Delete(batch, failed, failed+1)
		}
	}
	s.collectorLimit = 0
	return firstErr
}

func (s *session) collectorScanReady(ctx context.Context) error {
	if s.api.offline.Load() {
		return errors.New("registry unavailable")
	}
	return ctx.Err()
}

func (s *session) collectorBatch(ctx context.Context, ids []string) (int, error) {
	if err := s.collectorScanReady(ctx); err != nil {
		return -1, err
	}
	failed := -1
	err := s.engine.write(ctx, func(tx *sql.Tx) error {
		for i, id := range ids {
			if err := s.collectorScanReady(ctx); err != nil {
				return err
			}
			if err := s.engine.evaluateCollectorTx(ctx, tx, id); err != nil {
				failed = i
				return err
			}
		}
		return s.collectorScanReady(ctx)
	})
	return failed, err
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
