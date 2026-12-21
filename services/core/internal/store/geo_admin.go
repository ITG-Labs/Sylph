package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ITG-Labs/sylph/pkg/geodb"
	"github.com/ITG-Labs/sylph/services/core/internal/model"
)

type GeoJobStatus struct {
	ID    int64  `json:"id"`
	State string `json:"state"`
	Error string `json:"error"`
}

type GeoRecord struct {
	GeoSource
	SHA256             string        `json:"sha256"`
	Size               int64         `json:"size"`
	Job                *GeoJobStatus `json:"job"`
	CandidateURL       string        `json:"candidate_url"`
	CandidateSHA256URL string        `json:"candidate_sha256_url"`
	VerifiedURL        string        `json:"verified_url"`
	VerifiedSHA256URL  string        `json:"verified_sha256_url"`
}

type GeoOverview struct {
	Ready        bool
	Now          time.Time
	Sources      []GeoRecord
	Profiles     []ProfileRow
	Nodes        []model.Node
	Catalogs     GeoCatalogs
	Client       ClientRouting
	SRSCheckedAt *time.Time
	SRSError     string
}

func (s *Store) readGeo(ctx context.Context, fn func(pgx.Tx) error) error {
	return pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, fn)
}

func (s *Store) ProfilesWithGeo(ctx context.Context, id int64) ([]ProfileRow, GeoCatalogs, error) {
	var profiles []ProfileRow
	var catalogs GeoCatalogs
	err := s.readGeo(ctx, func(tx pgx.Tx) error {
		var err error
		profiles, err = listProfiles(ctx, tx, id)
		if err == nil {
			catalogs, err = geoCatalogs(ctx, tx, "server", true)
		}
		return err
	})
	return profiles, catalogs, err
}

func geoRecords(ctx context.Context, q querier, scope string, id int64) ([]GeoRecord, error) {
	rows, err := q.Query(ctx, `SELECT to_jsonb(g),coalesce(x.sha256,''),coalesce(x.size,0),coalesce(x.url,''),coalesce(x.sha256_url,''),
		CASE WHEN j.id IS NOT NULL THEN jsonb_build_object('id',j.id,'state',j.state,'error',j.error) END,
		coalesce(j.url,''),coalesce(j.sha256_url,'')
		FROM geo_sources g LEFT JOIN geo_snapshots x ON x.id=g.active_id
		LEFT JOIN LATERAL (SELECT id,state,error,url,sha256_url FROM geo_jobs WHERE source_id=g.id ORDER BY id DESC LIMIT 1) j ON true
		WHERE ($1='' OR g.scope=$1) AND ($2::bigint=0 OR g.id=$2) ORDER BY g.id`, scope, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []GeoRecord{}
	for rows.Next() {
		var r GeoRecord
		if err := rows.Scan(&r.GeoSource, &r.SHA256, &r.Size, &r.VerifiedURL, &r.VerifiedSHA256URL, &r.Job, &r.CandidateURL, &r.CandidateSHA256URL); err != nil {
			return nil, err
		}
		if r.Job != nil && r.Job.State == "succeeded" {
			r.CandidateURL, r.CandidateSHA256URL = "", ""
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if id != 0 && len(out) == 0 {
		return nil, ErrNotFound
	}
	return out, nil
}

func (s *Store) GeoRecord(ctx context.Context, id int64) (GeoRecord, error) {
	rows, err := geoRecords(ctx, s.pool, "", id)
	if err != nil {
		return GeoRecord{}, err
	}
	return rows[0], nil
}

func (s *Store) GeoOverview(ctx context.Context, scope string, id int64) (GeoOverview, error) {
	var v GeoOverview
	err := s.readGeo(ctx, func(tx pgx.Tx) error {
		var err error
		v.Sources, err = geoRecords(ctx, tx, scope, id)
		if err != nil {
			return err
		}
		if id != 0 {
			scope = v.Sources[0].Scope
		}
		if err := tx.QueryRow(ctx, `SELECT activated_at IS NOT NULL,now() FROM geo_scopes WHERE scope=$1`, scope).Scan(&v.Ready, &v.Now); err != nil {
			return err
		}
		if scope == "client" {
			v.Client, err = readClientRouting(ctx, tx, true)
			if err != nil {
				return err
			}
			return tx.QueryRow(ctx, `SELECT client_srs_checked_at,client_srs_error FROM settings`).Scan(&v.SRSCheckedAt, &v.SRSError)
		}
		v.Profiles, err = listProfiles(ctx, tx, 0)
		if err != nil {
			return err
		}
		v.Catalogs, err = geoCatalogs(ctx, tx, "server", true)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+nodeColumns+` FROM nodes WHERE profile_id IS NOT NULL ORDER BY id`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			node, err := s.scanNode(rows)
			if err != nil {
				return err
			}
			v.Nodes = append(v.Nodes, *node)
		}
		return rows.Err()
	})
	return v, err
}

func (s *Store) GeoCategories(ctx context.Context, id int64) (string, int64, geodb.Catalog, error) {
	var scope string
	var revision int64
	var c geodb.Catalog
	err := s.pool.QueryRow(ctx, `SELECT g.scope,g.revision,coalesce(x.catalog,'{}') FROM geo_sources g
		LEFT JOIN geo_snapshots x ON x.id=g.active_id WHERE g.id=$1`, id).Scan(&scope, &revision, &c)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrNotFound
	}
	return scope, revision, c, err
}
