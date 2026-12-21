package store

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

type GeoJobInput struct {
	SourceID         int64
	ExpectedRevision int64
	Operation        string
	URL              string
	SHA256URL        string
}

type GeoJob struct {
	GeoJobInput
	ID    int64
	Scope string
	Name  string
	Kind  string
}

func (s *Store) HasClientPeer(ctx context.Context, id int64) (bool, error) {
	var ready bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM geo_sources WHERE scope='client' AND id<>$1 AND active_id IS NOT NULL)`, id).Scan(&ready)
	return ready, err
}

func (s *Store) GeoFilesInUse(ctx context.Context) (map[string]bool, error) {
	rows, err := s.pool.Query(ctx, `SELECT DISTINCT x.sha256 FROM geo_sources g JOIN geo_snapshots x ON x.id IN (g.active_id,g.previous_id) WHERE g.scope='server'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keep := map[string]bool{}
	for rows.Next() {
		var sha string
		if err := rows.Scan(&sha); err != nil {
			return nil, err
		}
		keep[sha+".dat"] = true
	}
	return keep, rows.Err()
}

func (s *Store) QueueGeo(ctx context.Context, input GeoJobInput) (int64, error) {
	return s.ChangeGeo(ctx, input, "")
}

func (s *Store) ChangeGeo(ctx context.Context, input GeoJobInput, label string) (int64, error) {
	var id int64
	err := s.withTx(ctx, func(tx pgx.Tx) error {
		var revision int64
		var url, checksum string
		var active bool
		err := tx.QueryRow(ctx, `SELECT c.activated_at IS NOT NULL FROM geo_scopes c JOIN geo_sources g ON g.scope=c.scope
			WHERE g.id=$1 FOR UPDATE OF c`, input.SourceID).Scan(&active)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		var oldLabel string
		var busy bool
		err = tx.QueryRow(ctx, `SELECT g.revision, coalesce(x.url,g.url), coalesce(x.sha256_url,g.sha256_url),g.label,
			EXISTS(SELECT 1 FROM geo_jobs j WHERE j.source_id=g.id AND j.state IN ('queued','running'))
			FROM geo_sources g LEFT JOIN geo_snapshots x ON x.id=g.active_id WHERE g.id=$1 FOR UPDATE OF g`,
			input.SourceID).Scan(&revision, &url, &checksum, &oldLabel, &busy)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if revision != input.ExpectedRevision {
			return ErrStaleRevision
		}
		if busy {
			return ErrConflict
		}
		if label != "" && label != oldLabel {
			if !active {
				return ErrGeoPending
			}
			if _, err := tx.Exec(ctx, `UPDATE geo_sources SET label=$2,revision=revision+1,updated_at=now() WHERE id=$1`, input.SourceID, label); err != nil {
				return err
			}
			input.ExpectedRevision++
		}
		if input.Operation == "edit" {
			if input.URL == url && input.SHA256URL == checksum {
				if !active {
					return ErrGeoPending
				}
				return nil
			}
			input.Operation = "replace"
		}
		if input.Operation != "replace" && input.URL == "" {
			input.URL, input.SHA256URL = url, checksum
		}
		return mapWriteErr(tx.QueryRow(ctx, `
			INSERT INTO geo_jobs (source_id, expected_revision, operation, url, sha256_url)
			VALUES ($1, $2, $3, $4, $5) RETURNING id`,
			input.SourceID, input.ExpectedRevision, input.Operation, input.URL, input.SHA256URL).Scan(&id))
	})
	return id, err
}

func (s *Store) ClaimGeo(ctx context.Context) (*GeoJob, error) {
	var job GeoJob
	err := s.pool.QueryRow(ctx, `
		WITH next AS (
			SELECT id FROM geo_jobs WHERE state = 'queued' ORDER BY id LIMIT 1 FOR UPDATE SKIP LOCKED
		)
		UPDATE geo_jobs j SET state = 'running', started_at = now()
		FROM next, geo_sources g WHERE j.id = next.id AND g.id = j.source_id
		RETURNING j.id, j.source_id, j.expected_revision, j.operation, j.url, j.sha256_url, g.scope, g.name, g.kind`).
		Scan(&job.ID, &job.SourceID, &job.ExpectedRevision, &job.Operation, &job.URL, &job.SHA256URL,
			&job.Scope, &job.Name, &job.Kind)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &job, nil
}

func (s *Store) RecoverGeo(ctx context.Context) error {
	_, err := s.pool.Exec(ctx, `
		WITH interrupted AS (
			UPDATE geo_jobs SET state = 'failed', error = 'interrupted', finished_at = now()
			WHERE state = 'running' RETURNING source_id, expected_revision, error, finished_at
		)
		UPDATE geo_sources g SET last_error = i.error, checked_at = i.finished_at
		FROM interrupted i WHERE g.id = i.source_id AND g.revision = i.expected_revision`)
	return err
}
