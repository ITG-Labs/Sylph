package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/ITG-Labs/sylph/pkg/geodb"
	"github.com/ITG-Labs/sylph/pkg/noderoute"
)

var (
	ErrGeoPending = errors.New("waiting for geo activation")
	ErrGeoManaged = errors.New("use a verified geo job to update this source")
	ErrGeoAgent   = errors.New("node does not support managed geo")
)

type GeoSnapshot struct {
	URL     string        `json:"url"`
	SHA256  string        `json:"sha256"`
	Size    int64         `json:"size"`
	Catalog geodb.Catalog `json:"catalog"`
}

type GeoCatalogs map[string]GeoSnapshot

func (s *Store) EnableManagedGeo() {
	s.managedGeo = true
}

func (s *Store) ManagedGeo() bool {
	return s.managedGeo
}

func (s *Store) GeoActive(ctx context.Context, scope string) (bool, error) {
	var active bool
	err := s.pool.QueryRow(ctx, `SELECT activated_at IS NOT NULL FROM geo_scopes WHERE scope=$1`, scope).Scan(&active)
	return active, err
}

func lockGeo(ctx context.Context, tx pgx.Tx, scope string) (bool, error) {
	var active bool
	err := tx.QueryRow(ctx, `SELECT activated_at IS NOT NULL FROM geo_scopes WHERE scope=$1 FOR UPDATE`, scope).Scan(&active)
	return active, err
}

func (s *Store) lockRouting(ctx context.Context, tx pgx.Tx, scope string) (bool, error) {
	active, err := lockGeo(ctx, tx, scope)
	if err == nil && !active && s.managedGeo {
		return false, ErrGeoPending
	}
	return active, err
}

func (s *Store) ActiveGeo(ctx context.Context, scope string) (GeoCatalogs, error) {
	return geoCatalogs(ctx, s.pool, scope, true)
}

func geoCatalogs(ctx context.Context, q querier, scope string, activeOnly bool) (GeoCatalogs, error) {
	rows, err := q.Query(ctx, `SELECT g.name,g.kind,x.url,x.sha256,x.size,x.catalog
		FROM geo_sources g JOIN geo_snapshots x ON x.id=g.active_id JOIN geo_scopes c ON c.scope=g.scope
		WHERE g.scope=$1 AND (NOT $2 OR c.activated_at IS NOT NULL) ORDER BY g.id`, scope, activeOnly)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := GeoCatalogs{}
	for rows.Next() {
		var name, kind string
		var snap GeoSnapshot
		if err := rows.Scan(&name, &kind, &snap.URL, &snap.SHA256, &snap.Size, &snap.Catalog); err != nil {
			return nil, err
		}
		if snap.Catalog.Kind != kind || len(snap.Catalog.Categories) == 0 {
			return nil, fmt.Errorf("invalid stored geo catalog %q", name)
		}
		out[name] = snap
	}
	return out, rows.Err()
}

func (c GeoCatalogs) Missing(r noderoute.Rule) []string {
	out := []string{}
	p := noderoute.Profile{Rules: []noderoute.Rule{r}}
	p.DropNegatedDomains()
	for key, selectors := range p.GeoRefs() {
		for _, selector := range selectors {
			if !c[key].Catalog.Has(selector) {
				out = append(out, key+":"+selector)
			}
		}
	}
	slices.Sort(out)
	return out
}

func (s *Store) FailGeo(ctx context.Context, jobID int64, reason string) error {
	return s.withTx(ctx, func(tx pgx.Tx) error {
		if _, _, err := lockGeoJobScope(ctx, tx, jobID); err != nil {
			return err
		}
		var source, rev int64
		err := tx.QueryRow(ctx, `UPDATE geo_jobs SET state='failed',finished_at=now(),error=left($2,512)
			WHERE id=$1 AND state='running' RETURNING source_id,expected_revision`, jobID, reason).Scan(&source, &rev)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrConflict
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE geo_sources SET checked_at=now(),last_error=left($3,512)
			WHERE id=$1 AND revision=$2`, source, rev, reason)
		return err
	})
}

func lockGeoJobScope(ctx context.Context, tx pgx.Tx, jobID int64) (string, bool, error) {
	var scope string
	var active bool
	err := tx.QueryRow(ctx, `SELECT c.scope,c.activated_at IS NOT NULL FROM geo_scopes c
		JOIN geo_sources g ON g.scope=c.scope JOIN geo_jobs j ON j.source_id=g.id WHERE j.id=$1 FOR UPDATE OF c`, jobID).
		Scan(&scope, &active)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, ErrNotFound
	}
	return scope, active, err
}

func (s *Store) PublishGeo(ctx context.Context, jobID int64, snap geodb.Snapshot) error {
	return s.PublishGeoResult(ctx, jobID, snap, nil)
}

type SRSUpdate struct {
	Tags json.RawMessage
}

func (s *Store) PublishGeoResult(ctx context.Context, jobID int64, snap geodb.Snapshot, srs *SRSUpdate) error {
	return s.withTx(ctx, func(tx pgx.Tx) error {
		scope, active, err := lockGeoJobScope(ctx, tx, jobID)
		if err != nil {
			return err
		}
		j := GeoJob{Scope: scope}
		var oldURL, oldSHA string
		var rev int64
		err = tx.QueryRow(ctx, `SELECT j.source_id,j.expected_revision,j.url,j.sha256_url,g.name,g.kind,g.revision,g.url,coalesce(x.sha256,'')
			FROM geo_jobs j JOIN geo_sources g ON g.id=j.source_id LEFT JOIN geo_snapshots x ON x.id=g.active_id
			WHERE j.id=$1 AND j.state='running' AND g.scope=$2 FOR UPDATE OF j,g`, jobID, j.Scope).
			Scan(&j.SourceID, &j.ExpectedRevision, &j.URL, &j.SHA256URL, &j.Name, &j.Kind, &rev, &oldURL, &oldSHA)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrConflict
		}
		if err != nil {
			return err
		}
		if rev != j.ExpectedRevision {
			return ErrStaleRevision
		}
		if err := saveGeoSnapshot(ctx, tx, j, snap, oldSHA, active); err != nil {
			return err
		}
		changed := snap.SHA256 != oldSHA || j.Scope == "client" && oldURL != j.URL
		ready := active
		if !active {
			ready, err = activateGeo(ctx, tx, j.Scope)
		} else if changed {
			err = applyGeo(ctx, tx, j.Scope, j.Name)
		}
		if err == nil && ready && scope == "client" && srs != nil {
			if srs.Tags == nil {
				_, err = tx.Exec(ctx, `UPDATE settings SET client_srs_checked_at=now(),client_srs_error='SRS download or validation failed'`)
			} else {
				err = putClientGeoTags(ctx, tx, srs.Tags, active && !changed)
			}
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE geo_jobs SET state='succeeded',finished_at=now() WHERE id=$1`, jobID)
		return err
	})
}

func saveGeoSnapshot(ctx context.Context, tx pgx.Tx, j GeoJob, snap geodb.Snapshot, oldSHA string, active bool) error {
	if snap.Catalog.Kind != j.Kind || len(snap.Catalog.Categories) == 0 || snap.SHA256 == "" || j.URL == "" {
		return errors.New("invalid geo snapshot")
	}
	for code, category := range snap.Catalog.Categories {
		if code == "" || code != strings.ToLower(code) || category.Count < 1 {
			return errors.New("invalid geo category")
		}
		remaining := category.Count
		for _, count := range category.AttributeSets {
			if j.Kind != "domain" || count <= 0 || count > remaining {
				return errors.New("invalid geo attribute count")
			}
			remaining -= count
		}
	}
	var id int64
	var err error
	if snap.SHA256 == oldSHA {
		err = tx.QueryRow(ctx, `UPDATE geo_snapshots SET url=$2,sha256_url=$3
			WHERE id=(SELECT active_id FROM geo_sources WHERE id=$1) AND size=$4 AND catalog=$5 RETURNING id`,
			j.SourceID, j.URL, j.SHA256URL, snap.Size, snap.Catalog).Scan(&id)
	} else {
		err = tx.QueryRow(ctx, `INSERT INTO geo_snapshots(source_id,url,sha256_url,sha256,size,catalog)
			VALUES ($1,$2,$3,$4,$5,$6) RETURNING id`, j.SourceID, j.URL, j.SHA256URL, snap.SHA256, snap.Size, snap.Catalog).Scan(&id)
	}
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE geo_sources SET active_id=$2,revision=revision+1,checked_at=now(),updated_at=now(),last_error='',
		url=CASE WHEN $3 THEN $4 ELSE url END,sha256_url=CASE WHEN $3 THEN $5 ELSE sha256_url END WHERE id=$1`,
		j.SourceID, id, active, j.URL, j.SHA256URL)
	return err
}

func (s *Store) TryActivateGeo(ctx context.Context, scope string) (bool, error) {
	var active bool
	err := s.withTx(ctx, func(tx pgx.Tx) error {
		var err error
		active, err = lockGeo(ctx, tx, scope)
		if err == nil && !active {
			active, err = activateGeo(ctx, tx, scope)
		}
		return err
	})
	return active && err == nil, err
}

func activateGeo(ctx context.Context, tx pgx.Tx, scope string) (bool, error) {
	var ready bool
	if err := tx.QueryRow(ctx, `SELECT count(*)=2 FROM geo_sources WHERE scope=$1 AND name IN ('geoip','geosite') AND active_id IS NOT NULL`, scope).Scan(&ready); err != nil || !ready {
		return false, err
	}
	if err := applyGeo(ctx, tx, scope, ""); err != nil {
		if errors.Is(err, ErrGeoPending) {
			return false, nil
		}
		return false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE geo_sources g SET url=x.url,sha256_url=x.sha256_url FROM geo_snapshots x
		WHERE g.scope=$1 AND g.active_id=x.id AND (g.url,g.sha256_url) IS DISTINCT FROM (x.url,x.sha256_url)`, scope); err != nil {
		return false, err
	}
	_, err := tx.Exec(ctx, `UPDATE geo_scopes SET activated_at=now() WHERE scope=$1`, scope)
	return err == nil, err
}

func applyGeo(ctx context.Context, tx pgx.Tx, scope, changed string) error {
	if scope == "client" {
		catalogs, err := geoCatalogs(ctx, tx, scope, false)
		if err != nil {
			return err
		}
		return applyClientGeo(ctx, tx, catalogs, changed == "")
	}
	if err := lockLinks(ctx, tx); err != nil {
		return err
	}
	if changed == "" {
		var incompatible bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM nodes WHERE profile_id IS NOT NULL AND NOT agent_geo_v2)`).Scan(&incompatible); err != nil {
			return err
		}
		if incompatible {
			return ErrGeoPending
		}
	}
	catalogs, err := geoCatalogs(ctx, tx, scope, false)
	if err != nil {
		return err
	}
	profiles, err := lockedProfiles(ctx, tx)
	if err != nil {
		return err
	}
	var affected []int64
	var targets []geoProfile
	for _, p := range profiles {
		active := p.Doc.Active()
		active.DropNegatedDomains()
		refs := active.GeoRefs()
		if len(refs) == 0 || changed != "" && len(refs[changed]) == 0 {
			continue
		}
		for name := range refs {
			if _, ok := catalogs[name]; !ok {
				return ErrGeoPending
			}
		}
		affected = append(affected, p.ID)
		targets = append(targets, p)
	}
	for _, p := range targets {
		var lost []int
		for i, r := range p.Doc.Rules {
			if !r.Disabled && len(catalogs.Missing(r)) > 0 {
				lost = append(lost, i+1)
			}
		}
		if len(lost) > 0 {
			if _, err := tx.Exec(ctx, `UPDATE routing_profiles SET revision=revision+1,updated_at=now(),
				doc=jsonb_set(doc,'{rules}',(SELECT jsonb_agg(CASE WHEN n=ANY($2::bigint[]) THEN r || '{"disabled":true,"disabled_reason":"missing_geo"}'
					ELSE r END ORDER BY n) FROM jsonb_array_elements(doc->'rules') WITH ORDINALITY AS rules(r,n))) WHERE id=$1`, p.ID, lost); err != nil {
				return err
			}
		}
	}
	_, err = tx.Exec(ctx, `SELECT bump_nodes_ordered(ARRAY(SELECT id FROM nodes WHERE profile_id=ANY($1)))`, affected)
	return err
}

type geoProfile struct {
	ID  int64
	Doc noderoute.Profile
}

func lockedProfiles(ctx context.Context, tx pgx.Tx) ([]geoProfile, error) {
	rows, err := tx.Query(ctx, `SELECT id,doc FROM routing_profiles ORDER BY id FOR UPDATE`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[geoProfile])
}
