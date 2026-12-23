package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ITG-Labs/sylph/pkg/telemetry"
)

type WatchState struct {
	HeartbeatSince, APISince *time.Time
	AwaitingHeartbeat        bool
	Revision                 int64
	Enabled                  bool
	ThresholdSec, Level      int
}

func (s *Store) UpdateWatch(ctx context.Context, cn string, chats []int64, at time.Time, observe func(*WatchState, *time.Time) *telemetry.WatchEvent) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO monitor_watch(cert_cn) VALUES($1) ON CONFLICT DO NOTHING`, cn); err != nil {
			return err
		}
		var state WatchState
		var checked, seen *time.Time
		err := tx.QueryRow(ctx, `SELECT checked_at,heartbeat_since,api_since,revision,enabled,threshold_sec,level,awaiting_heartbeat,
			(SELECT last_seen FROM services WHERE role='monitor' AND cert_cn=$1)
			FROM monitor_watch WHERE cert_cn=$1 FOR UPDATE`, cn).Scan(&checked, &state.HeartbeatSince, &state.APISince,
			&state.Revision, &state.Enabled, &state.ThresholdSec, &state.Level, &state.AwaitingHeartbeat, &seen)
		if err != nil || checked != nil && !at.After(*checked) {
			return err
		}
		event := observe(&state, seen)
		if _, err = tx.Exec(ctx, `UPDATE monitor_watch SET checked_at=$2,heartbeat_since=$3,api_since=$4,
			revision=$5,enabled=$6,threshold_sec=$7,level=$8,awaiting_heartbeat=$9 WHERE cert_cn=$1`,
			cn, at, state.HeartbeatSince, state.APISince, state.Revision, state.Enabled, state.ThresholdSec, state.Level, state.AwaitingHeartbeat); err != nil {
			return err
		}
		if !state.Enabled {
			chats = nil
		}
		if _, err = tx.Exec(ctx, `DELETE FROM monitor_watch_delivery d USING monitor_watch_events e
			WHERE d.event_id=e.id AND e.cert_cn=$1 AND d.sent_at IS NULL
			AND NOT (d.chat_id=ANY(coalesce($2::bigint[],'{}')))`, cn, chats); err != nil {
			return err
		}
		if event == nil {
			return nil
		}
		_, err = tx.Exec(ctx, `WITH event AS (
			INSERT INTO monitor_watch_events(cert_cn,source,state,at) VALUES($1,$2,$3,$4) RETURNING id
		) INSERT INTO monitor_watch_delivery(event_id,chat_id)
		SELECT id,unnest($5::bigint[]) FROM event ON CONFLICT DO NOTHING`, cn, event.Source, event.State, at, chats)
		return err
	})
}

func (s *Store) WatchEvents(ctx context.Context, cn string, after int64) ([]telemetry.WatchEvent, error) {
	rows, err := s.pool.Query(ctx, `SELECT id,source,state,at FROM monitor_watch_events
		WHERE cert_cn=$1 AND id>$2 ORDER BY id LIMIT $3`, cn, after, telemetry.WatchPageSize)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	events := []telemetry.WatchEvent{}
	for rows.Next() {
		var e telemetry.WatchEvent
		if err := rows.Scan(&e.ID, &e.Source, &e.State, &e.At); err != nil {
			return nil, err
		}
		e.At = e.At.UTC()
		events = append(events, e)
	}
	return events, rows.Err()
}

func (s *Store) ClaimWatch(ctx context.Context, cn string, chat int64) (*telemetry.WatchEvent, error) {
	var e telemetry.WatchEvent
	err := s.pool.QueryRow(ctx, `WITH first AS (
		SELECT d.event_id FROM monitor_watch_delivery d JOIN monitor_watch_events e ON e.id=d.event_id
		WHERE e.cert_cn=$1 AND d.chat_id=$2 AND d.sent_at IS NULL ORDER BY d.event_id LIMIT 1
	) UPDATE monitor_watch_delivery d SET lease_until=now()+interval '30 seconds'
	FROM monitor_watch_events e,first WHERE e.id=first.event_id AND d.event_id=e.id AND d.chat_id=$2
	AND d.sent_at IS NULL AND (d.lease_until IS NULL OR d.lease_until<=now())
	RETURNING e.id,e.source,e.state,e.at`, cn, chat).Scan(&e.ID, &e.Source, &e.State, &e.At)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	e.At = e.At.UTC()
	return &e, nil
}

func (s *Store) FinishWatch(ctx context.Context, id, chat int64, sent bool) error {
	_, err := s.pool.Exec(ctx, `UPDATE monitor_watch_delivery SET lease_until=NULL,sent_at=CASE WHEN $3 THEN now() END
		WHERE event_id=$1 AND chat_id=$2 AND sent_at IS NULL`, id, chat, sent)
	return err
}
