package store

import (
	"errors"
	"strings"
	"testing"

	"github.com/ITG-Labs/sylph/pkg/geodb"
)

func verifiedGeo(kind, digit string) geodb.Snapshot {
	return geodb.Snapshot{SHA256: strings.Repeat(digit, 64), Size: 42, Catalog: geodb.Catalog{
		Kind: kind, Categories: map[string]geodb.Category{"ru": {Count: 1}},
	}}
}

func publishPairJobs(t *testing.T, s *Store) {
	t.Helper()
	for range 4 {
		job, err := s.ClaimGeo(t.Context())
		if err != nil || job == nil {
			t.Fatalf("claim: %+v %v", job, err)
		}
		if err := s.PublishGeo(t.Context(), job.ID, verifiedGeo(job.Kind, "a")); err != nil {
			t.Fatal(err)
		}
	}
}

func TestGeoFailure(t *testing.T) {
	ctx := t.Context()
	s := setupStore(t)
	p, err := s.CreateProfile(ctx, "block", []byte(`{"rules":[{"to":"block","domain":["geosite:ru"]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	publishPairJobs(t, s)
	g, err := scanGeo(s.pool.QueryRow(ctx, `SELECT `+geoColumns+` FROM geo_sources WHERE name='geosite' AND scope='server'`))
	if err != nil {
		t.Fatal(err)
	}
	in := GeoJobInput{SourceID: g.ID, ExpectedRevision: g.Revision, URL: "https://example.org/candidate", Operation: "replace"}
	id, err := s.QueueGeo(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.PublishGeo(ctx, id, verifiedGeo("domain", "b")); !errors.Is(err, ErrConflict) {
		t.Fatalf("queued job: %v", err)
	}
	if _, err := s.ClaimGeo(ctx); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []geodb.Snapshot{verifiedGeo("ip", "b"), verifiedGeo("domain", "x"), {}} {
		if err := s.PublishGeo(ctx, id, invalid); err == nil {
			t.Fatal("invalid snapshot published")
		}
	}
	invalid := verifiedGeo("domain", "b")
	invalid.Catalog.Categories["google"] = geodb.Category{Count: 1, AttributeSets: map[string]int{"ads": 2}}
	if err := s.PublishGeo(ctx, id, invalid); err == nil {
		t.Fatal("invalid attribute counts published")
	}
	if err := s.FailGeo(ctx, id, "bad checksum"); err != nil {
		t.Fatal(err)
	}
	if err := s.PublishGeo(ctx, id, verifiedGeo("domain", "b")); !errors.Is(err, ErrConflict) {
		t.Fatalf("terminal job: %v", err)
	}
	var ok bool
	err = s.pool.QueryRow(ctx, `SELECT g.url=$2 AND g.sha256_url=$3 AND g.active_id=$4 AND x.sha256=repeat('a',64)
		AND g.last_error='bad checksum' AND j.error=g.last_error AND j.state='failed' AND j.finished_at IS NOT NULL
		FROM geo_jobs j JOIN geo_sources g ON g.id=j.source_id JOIN geo_snapshots x ON x.id=g.active_id WHERE j.id=$1`,
		id, g.URL, g.SHA256URL, g.ActiveID).Scan(&ok)
	if err != nil || !ok {
		t.Fatalf("lost published source: %v %v", ok, err)
	}
	if current, err := s.GetProfile(ctx, p.ID); err != nil || current.Revision != p.Revision || string(current.Doc) != string(p.Doc) {
		t.Fatalf("rules changed: %+v %v", current, err)
	}
	id, err = s.QueueGeo(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimGeo(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE geo_sources SET revision=revision+1 WHERE id=$1`, g.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.PublishGeo(ctx, id, verifiedGeo("domain", "b")); !errors.Is(err, ErrStaleRevision) {
		t.Fatalf("stale publication: %v", err)
	}
	if err := s.FailGeo(ctx, id, "stale"); err != nil {
		t.Fatal(err)
	}
	if err := s.pool.QueryRow(ctx, `SELECT last_error='bad checksum' FROM geo_sources WHERE id=$1`, g.ID).Scan(&ok); err != nil || !ok {
		t.Fatalf("stale failure replaced diagnostics: %v %v", ok, err)
	}
}

func TestGeoPublishDependencies(t *testing.T) {
	ctx := t.Context()
	s := setupStore(t)
	used, err := s.CreateGeoSource(ctx, GeoSource{Name: "used", Kind: "domain", URL: "https://example.org/legacy"})
	if err != nil {
		t.Fatal(err)
	}
	unused, err := s.CreateGeoSource(ctx, GeoSource{Name: "unused", Kind: "ip", URL: "https://example.org/unused"})
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.CreateProfile(ctx, "legacy", []byte(`{"rules":[{"to":"block","domain":["used:gone"]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, `INSERT INTO nodes (name,cert_cn,profile_id) VALUES ('old','old',$1)`, p.ID); err != nil {
		t.Fatal(err)
	}
	publishPairJobs(t, s)
	if active, err := s.TryActivateGeo(ctx, "server"); err != nil || active {
		t.Fatalf("early activation: %v %v", active, err)
	}
	for _, g := range []*GeoSource{unused, used} {
		id, err := s.QueueGeo(ctx, GeoJobInput{SourceID: g.ID, ExpectedRevision: g.Revision, URL: "https://example.org/candidate", Operation: "replace"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.ClaimGeo(ctx); err != nil {
			t.Fatal(err)
		}
		if g == unused {
			err = s.FailGeo(ctx, id, "offline")
		} else {
			err = s.PublishGeo(ctx, id, verifiedGeo(g.Kind, "b"))
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if g, err := s.GetGeoSource(ctx, used.ID); err != nil || g.URL != used.URL {
		t.Fatalf("legacy URL replaced early: %+v %v", g, err)
	}
	if _, err := s.QueueGeo(ctx, GeoJobInput{SourceID: used.ID, ExpectedRevision: used.Revision + 1, Operation: "refresh"}); err != nil {
		t.Fatal(err)
	}
	retry, err := s.ClaimGeo(ctx)
	if err != nil || retry == nil || retry.URL != "https://example.org/candidate" {
		t.Fatalf("refresh lost verified candidate: %+v %v", retry, err)
	}
	if err := s.FailGeo(ctx, retry.ID, "offline"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE nodes SET agent_geo_v2=true`); err != nil {
		t.Fatal(err)
	}
	if active, err := s.TryActivateGeo(ctx, "server"); err != nil || !active {
		t.Fatalf("unused source prevented activation: %v %v", active, err)
	}
	if g, err := s.GetGeoSource(ctx, used.ID); err != nil || g.URL != "https://example.org/candidate" {
		t.Fatalf("legacy URL retained: %+v %v", g, err)
	}
	if err := s.DeleteGeoSource(ctx, used.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("disabled dependency deleted: %v", err)
	}
	if _, err := s.UpdateProfile(ctx, p.ID, p.Name, p.Doc, p.Revision+1); err == nil {
		t.Fatal("missing code re-enabled")
	}
	if _, err := s.CreateProfile(ctx, "bad", []byte(`{"rules":[{"disabled":true,"ip":["used:ru"]}]}`)); err == nil {
		t.Fatal("wrong kind accepted")
	}
}

func TestGeoPublishWaitsForRequiredSource(t *testing.T) {
	ctx := t.Context()
	s := setupStore(t)
	g, err := s.CreateGeoSource(ctx, GeoSource{Name: "used", Kind: "domain", URL: "https://example.org/legacy"})
	if err != nil {
		t.Fatal(err)
	}
	p := mkProfile(t, s, "before", []byte(`{"rules":[{"to":"block","domain":["used:gone","geosite:gone"]}]}`))
	s.EnableManagedGeo()
	publishPairJobs(t, s)
	if active, err := s.TryActivateGeo(ctx, "server"); err != nil || active {
		t.Fatalf("activated without a required snapshot: %v %v", active, err)
	}
	if v, err := s.GetProfile(ctx, p.ID); err != nil || v.Revision != p.Revision {
		t.Fatalf("partial migration: %+v %v", v, err)
	}
	if _, err := s.QueueGeo(ctx, GeoJobInput{SourceID: g.ID, ExpectedRevision: g.Revision, Operation: "refresh"}); err != nil {
		t.Fatal(err)
	}
	job, err := s.ClaimGeo(ctx)
	if err != nil || job == nil {
		t.Fatalf("retry: %+v %v", job, err)
	}
	if err := s.PublishGeo(ctx, job.ID, verifiedGeo("domain", "c")); err != nil {
		t.Fatal(err)
	}
	if active, err := NewStore(s.pool).GeoActive(ctx, "server"); err != nil || !active {
		t.Fatalf("activation not durable: %v %v", active, err)
	}
	if v, err := s.GetProfile(ctx, p.ID); err != nil || v.Revision != p.Revision+1 || !strings.Contains(string(v.Doc), "missing_geo") {
		t.Fatalf("rules not migrated: %+v %v", v, err)
	}
}

func TestGeoRaceLegacySource(t *testing.T) {
	ctx := t.Context()
	s := setupStore(t)
	g, err := s.CreateGeoSource(ctx, GeoSource{Name: "source", Kind: "ip", URL: "https://example.org/a"})
	if err != nil {
		t.Fatal(err)
	}
	p := mkProfile(t, s, "open", []byte(`{"rules":[]}`))
	if err := s.DeleteGeoSource(ctx, g.ID); err != nil {
		t.Fatal(err)
	}
	doc := []byte(`{"rules":[{"to":"block","ip":["source:ru"]}]}`)
	if _, err := s.UpdateProfile(ctx, p.ID, p.Name, doc, p.Revision); err == nil {
		t.Fatal("late save restored a deleted reference")
	}
	if _, err := s.CreateProfile(ctx, "late", doc); err == nil {
		t.Fatal("late creation restored a deleted reference")
	}
}
