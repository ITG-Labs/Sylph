package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ITG-Labs/sylph/services/core/internal/model"
)

func (s *Store) withServiceLock(ctx context.Context, cn string, f func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('service_activity'), hashtext($1))`, cn); err != nil {
			return err
		}
		return f(tx)
	})
}

func (s *Store) RecordActivity(ctx context.Context, cn, role string, at time.Time) error {
	return s.withServiceLock(ctx, cn, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM service_activity
			WHERE last_request_at < now() - interval '90 days'
			   OR (last_request_at IS NULL AND created_at < now() - interval '1 minute')`); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO service_activity (cert_cn, role, last_request_at)
			SELECT $1, $2, $3::timestamptz WHERE NOT EXISTS (
				SELECT 1 FROM service_activity WHERE role = '' AND cert_cn = encode(sha256(convert_to($1, 'UTF8')), 'hex')
				AND created_at >= $3
			)
			ON CONFLICT (cert_cn, role) DO UPDATE SET last_request_at = EXCLUDED.last_request_at
			WHERE service_activity.last_request_at < EXCLUDED.last_request_at`, cn, role, at)
		return err
	})
}

func (s *Store) UpsertServiceHeartbeat(ctx context.Context, hb model.ServiceHeartbeat) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO services (cert_cn, role, version, uptime_sec, cert_not_after, telegram_conflict_at, last_seen)
		 VALUES ($1, $2, $3, $4, $5, CASE WHEN $6::timestamptz IS NULL THEN NULL ELSE LEAST($6::timestamptz, now()) END, now())
		 ON CONFLICT (cert_cn) DO UPDATE SET role = EXCLUDED.role, version = EXCLUDED.version, uptime_sec = EXCLUDED.uptime_sec,
		   cert_not_after = EXCLUDED.cert_not_after, telegram_conflict_at = EXCLUDED.telegram_conflict_at, last_seen = now()`,
		hb.CertCN, hb.Role, hb.Version, hb.UptimeSec, hb.CertNotAfter, hb.TelegramConflictAt)
	return err
}

func (s *Store) ListServices(ctx context.Context) ([]model.ServiceInfo, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT cert_cn, role, coalesce(s.version, ''), coalesce(s.uptime_sec, 0), s.cert_not_after,
		        s.telegram_conflict_at, s.last_seen, coalesce(s.created_at, a.created_at), a.last_request_at
		 FROM services s FULL JOIN (
		     SELECT * FROM service_activity WHERE last_request_at >= now() - interval '90 days'
		 ) a USING (cert_cn, role)
		 ORDER BY role, cert_cn`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.ServiceInfo{}
	for rows.Next() {
		var si model.ServiceInfo
		var seen *time.Time
		if err := rows.Scan(&si.CertCN, &si.Role, &si.Version, &si.UptimeSec, &si.CertNotAfter, &si.TelegramConflictAt, &seen, &si.CreatedAt, &si.LastRequestAt); err != nil {
			return nil, err
		}
		si.CreatedAt = si.CreatedAt.UTC()
		if seen != nil {
			si.LastSeen = seen.UTC()
		}
		for _, at := range []*time.Time{si.CertNotAfter, si.TelegramConflictAt, si.LastRequestAt} {
			if at != nil {
				*at = at.UTC()
			}
		}
		out = append(out, si)
	}
	return out, rows.Err()
}

func (s *Store) DeleteService(ctx context.Context, cn string) error {
	return s.withServiceLock(ctx, cn, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `WITH heartbeat AS (
				DELETE FROM services WHERE cert_cn = $1 RETURNING 1
			), activity AS (
				DELETE FROM service_activity WHERE cert_cn = $1 AND role <> '' RETURNING 1
			)
			INSERT INTO service_activity (cert_cn, role, created_at)
			SELECT encode(sha256(convert_to($1, 'UTF8')), 'hex'), '', $2
			WHERE EXISTS (SELECT FROM heartbeat) OR EXISTS (SELECT FROM activity)
			ON CONFLICT (cert_cn, role) DO UPDATE SET created_at = EXCLUDED.created_at`, cn, time.Now().UTC())
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	})
}

func (s *Store) MarkHealthOK(ctx context.Context, name string) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO health_marks (name, ok_at) VALUES ($1, now())
		 ON CONFLICT (name) DO UPDATE SET ok_at = now(), failing_since = NULL`, name)
	return err
}

func (s *Store) MarkHealthFailed(ctx context.Context, name, errText string) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO health_marks (name, failing_since, failed_at, error) VALUES ($1, now(), now(), $2)
		 ON CONFLICT (name) DO UPDATE SET failing_since = COALESCE(health_marks.failing_since, now()), failed_at = now(), error = $2`,
		name, errText)
	return err
}

func (s *Store) HealthMarks(ctx context.Context) (map[string]model.HealthMark, error) {
	rows, err := s.pool.Query(ctx, `SELECT name, ok_at, failing_since, failed_at, coalesce(error, '') FROM health_marks`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]model.HealthMark{}
	for rows.Next() {
		var name string
		var m model.HealthMark
		if err := rows.Scan(&name, &m.OKAt, &m.FailingSince, &m.FailedAt, &m.Error); err != nil {
			return nil, err
		}
		out[name] = m
	}
	return out, rows.Err()
}

const (
	IncidentMismatch        = "mismatch"
	IncidentPaidWhileBanned = "paid_while_banned"
)

type MoneyIncident struct {
	Kind      string
	PaymentID int64
	UserID    int64
	AmountRub int64
}

func (s *Store) MoneyIncidents(ctx context.Context) ([]MoneyIncident, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT CASE WHEN pm.status = 'mismatch' THEN 'mismatch' ELSE 'paid_while_banned' END, pm.id, pm.user_id, pm.amount_rub
		 FROM payments pm JOIN users u ON u.id = pm.user_id
		 WHERE pm.status = 'mismatch' OR (pm.status = 'succeeded' AND u.status = 'banned' AND pm.paid_at >= u.banned_at)
		 ORDER BY pm.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []MoneyIncident{}
	for rows.Next() {
		var in MoneyIncident
		if err := rows.Scan(&in.Kind, &in.PaymentID, &in.UserID, &in.AmountRub); err != nil {
			return nil, err
		}
		out = append(out, in)
	}
	return out, rows.Err()
}

type AddressProblem struct {
	NodeID int64
	IP     string
	Status string
	Error  *string
	Users  int64
}

func (s *Store) AddressProblems(ctx context.Context) ([]AddressProblem, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT na.node_id, na.ip, na.status, na.error, count(*)
		 FROM node_addresses na
		 JOIN address_assignments aa ON aa.address_id = na.id
		 JOIN users u ON u.id = aa.user_id AND u.status = 'active'
		 WHERE na.status <> 'ok'
		 GROUP BY na.id
		 ORDER BY na.node_id, na.ip`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AddressProblem{}
	for rows.Next() {
		var a AddressProblem
		if err := rows.Scan(&a.NodeID, &a.IP, &a.Status, &a.Error, &a.Users); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
