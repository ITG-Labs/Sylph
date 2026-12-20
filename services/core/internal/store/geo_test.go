package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ITG-Labs/sylph/pkg/geodb"
)

func TestGeoSnapshots(t *testing.T) {
	s := setupStore(t)
	ctx := t.Context()
	if err := s.PutClientGeoTags(ctx, []byte(`{"geosite":["legacy"],"geoip":["ru"]}`)); err != nil {
		t.Fatal(err)
	}
	var server, client int64
	if err := s.pool.QueryRow(ctx, `SELECT a.id,b.id FROM geo_sources a,geo_sources b
		WHERE a.name='geosite' AND b.name=a.name AND a.scope='server' AND b.scope='client'`).Scan(&server, &client); err != nil {
		t.Fatal(err)
	}
	const catalog = `{"kind":"domain","categories":{"test":{"count":2,"attribute_sets":{"ads":1,"cn":1}}}}`
	add := func(source int64, digit string) int64 {
		t.Helper()
		var id int64
		err := s.pool.QueryRow(ctx, `INSERT INTO geo_snapshots(source_id,sha256,size,catalog,url,sha256_url)
			SELECT id,repeat($2,64),123,$3,url,sha256_url FROM geo_sources WHERE id=$1 RETURNING id`, source, digit, catalog).Scan(&id)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.pool.Exec(ctx, `UPDATE geo_sources SET active_id=$1 WHERE id=$2`, id, source); err != nil {
			t.Fatal(err)
		}
		return id
	}
	old := add(server, "a")
	current := add(server, "b")
	other := add(client, "b")
	if _, err := s.pool.Exec(ctx, `UPDATE geo_sources SET active_id=active_id`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE geo_sources SET active_id=$1 WHERE id=$2`, other, server); err == nil {
		t.Fatal("attached a client snapshot to a server source")
	}
	var previous, active int64
	var saved geodb.Catalog
	err := s.pool.QueryRow(ctx, `SELECT g.previous_id,g.active_id,s.catalog FROM geo_sources g JOIN geo_snapshots s
		ON s.id=g.previous_id WHERE g.id=$1`, server).Scan(&previous, &active, &saved)
	if err != nil || previous != old || active != current || !saved.Has("test@ads") || saved.Has("test@ads@cn") {
		t.Fatalf("snapshot rotation = %d -> %d, %+v, %v", previous, active, saved, err)
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM geo_snapshots WHERE id=$1`, old); err == nil {
		t.Fatal("removed the recovery snapshot")
	}
	var srsOK bool
	if err := s.pool.QueryRow(ctx, `SELECT client_geo_tags->'geosite'='["legacy"]' AND client_srs_checked_at IS NOT NULL AND client_srs_error='' FROM settings`).Scan(&srsOK); err != nil || !srsOK {
		t.Fatalf("independent srs list = %v, %v", srsOK, err)
	}
}

func TestGeoJobs(t *testing.T) {
	s := setupStore(t)
	ctx := t.Context()
	var count int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM geo_jobs WHERE state='queued'`).Scan(&count); err != nil || count != 4 {
		t.Fatalf("fresh queue = %d, %v", count, err)
	}
	first, err := s.ClaimGeo(ctx)
	if err != nil || first == nil || first.Operation != "initial" || first.Kind == "" || first.Scope == "" || first.Name == "" || first.ExpectedRevision != 1 || first.SHA256URL != first.URL+".sha256sum" {
		t.Fatalf("first claim = %+v, %v", first, err)
	}
	input := GeoJobInput{SourceID: first.SourceID, ExpectedRevision: first.ExpectedRevision, Operation: "replace", URL: "https://example.org/candidate.dat", SHA256URL: "https://example.org/candidate.sha"}
	if _, err := s.QueueGeo(ctx, input); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate while running: %v", err)
	}
	s = NewStore(s.pool)
	if err := s.RecoverGeo(ctx); err != nil {
		t.Fatal(err)
	}
	var failed bool
	err = s.pool.QueryRow(ctx, `SELECT j.state='failed' AND j.error<>'' AND g.last_error=j.error AND j.finished_at IS NOT NULL
		AND g.url=j.url AND g.active_id IS NULL FROM geo_jobs j JOIN geo_sources g ON g.id=j.source_id WHERE j.id=$1`, first.ID).Scan(&failed)
	if err != nil || !failed {
		t.Fatalf("interrupted job = %v, %v", failed, err)
	}
	if _, err := s.QueueGeo(ctx, first.GeoJobInput); !errors.Is(err, ErrConflict) {
		t.Fatalf("repeated initial load: %v", err)
	}
	stale := input
	stale.ExpectedRevision++
	if _, err := s.QueueGeo(ctx, stale); !errors.Is(err, ErrStaleRevision) {
		t.Fatalf("stale revision: %v", err)
	}
	id, err := s.QueueGeo(ctx, input)
	if err != nil || id <= first.ID {
		t.Fatalf("manual retry = %d, %v", id, err)
	}
	if _, err := s.QueueGeo(ctx, input); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate while queued: %v", err)
	}
	if err := ApplyMigrations(ctx, s.pool); err != nil {
		t.Fatal(err)
	}
	if err := s.RecoverGeo(ctx); err != nil {
		t.Fatal(err)
	}
	seen := map[int64]bool{}
	for range 4 {
		job, err := s.ClaimGeo(ctx)
		if err != nil || job == nil || seen[job.SourceID] {
			t.Fatalf("claim = %+v, %v", job, err)
		}
		seen[job.SourceID] = true
		if job.SourceID == first.SourceID && (job.ID != id || job.GeoJobInput != input) {
			t.Fatalf("lost candidate: %+v", job)
		}
	}
	if !seen[first.SourceID] {
		t.Fatal("retry missing")
	}
	if job, err := s.ClaimGeo(ctx); err != nil || job != nil {
		t.Fatalf("empty queue: %+v, %v", job, err)
	}
	if err := s.RecoverGeo(ctx); err != nil {
		t.Fatal(err)
	}
	var url string
	if err := s.pool.QueryRow(ctx, `SELECT url FROM geo_sources WHERE id=$1`, first.SourceID).Scan(&url); err != nil || url != first.URL {
		t.Fatalf("interrupted replacement changed URL to %q, %v", url, err)
	}
	if job, err := s.ClaimGeo(ctx); err != nil || job != nil {
		t.Fatalf("recovery scheduled another download: %+v, %v", job, err)
	}
}

func TestGeoAgentCapability(t *testing.T) {
	s := setupStore(t)
	ctx := t.Context()
	n := deltaNode(t, s)
	var advertised bool
	if err := s.pool.QueryRow(ctx, `SELECT agent_geo_v2 FROM nodes WHERE id=$1`, n.ID).Scan(&advertised); err != nil || advertised {
		t.Fatalf("new node advertised = %v, %v", advertised, err)
	}
	for _, v := range []bool{true, false} {
		if err := s.TouchNodeSync(ctx, n.ID, AgentCaps{GeoV2: v, XHTTP: true}); err != nil {
			t.Fatal(err)
		}
		got, err := s.GetNodeByCN(ctx, n.CertCN)
		if err != nil || got.AgentGeoV2 != v || !got.AgentXHTTP {
			t.Fatalf("capabilities after geo_v2=%v: %+v, %v", v, got, err)
		}
	}
}

func TestGeoClaimSkipsLockedJob(t *testing.T) {
	s := setupStore(t)
	ctx := t.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	var locked int64
	if err := tx.QueryRow(ctx, `SELECT id FROM geo_jobs ORDER BY id LIMIT 1 FOR UPDATE`).Scan(&locked); err != nil {
		t.Fatal(err)
	}
	timeout, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	next, err := s.ClaimGeo(timeout)
	if err != nil || next == nil || next.ID == locked {
		t.Fatalf("claim while head locked = %+v, %v", next, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	head, err := s.ClaimGeo(ctx)
	if err != nil || head == nil || head.ID != locked {
		t.Fatalf("claim after unlock = %+v, %v", head, err)
	}
}

func TestGeoCustomRefresh(t *testing.T) {
	s := setupStore(t)
	ctx := t.Context()
	g, err := s.CreateGeoSource(ctx, GeoSource{Name: "local", Kind: "domain", URL: "https://example.org/a.dat", SHA256URL: "https://example.org/a.sha"})
	if err != nil || g.Scope != "server" || g.Label != "local" || g.Revision != 1 {
		t.Fatalf("custom source = %+v, %v", g, err)
	}
	input := GeoJobInput{SourceID: g.ID, ExpectedRevision: g.Revision, Operation: "replace"}
	if _, err := s.QueueGeo(ctx, input); err == nil {
		t.Fatal("accepted replacement without a candidate URL")
	}
	input.Operation = "refresh"
	id, err := s.QueueGeo(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	var url, checksum string
	if err := s.pool.QueryRow(ctx, `SELECT url,sha256_url FROM geo_jobs WHERE id=$1`, id).Scan(&url, &checksum); err != nil || url != g.URL || checksum != g.SHA256URL {
		t.Fatalf("manual refresh = %q, %q, %v", url, checksum, err)
	}
	input.SourceID = -1
	if _, err := s.QueueGeo(ctx, input); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown source = %v", err)
	}
}
