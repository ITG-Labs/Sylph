package service

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ITG-Labs/sylph/pkg/clientroute"
	"github.com/ITG-Labs/sylph/pkg/geodb"
	"github.com/ITG-Labs/sylph/services/core/internal/store"
)

func TestGeoJobsRestart(t *testing.T) {
	s := setupService(t)
	ctx := t.Context()
	initialGeo(t, s, true)
	j := geoReplacement(t, s, "server", "geoip", "https://example.org/new")
	if err := s.store.PublishGeo(ctx, j, geoCandidate("d", "ip", false)); err != nil {
		t.Fatal(err)
	}
	j = geoReplacement(t, s, "server", "geoip", "https://example.org/interrupted")
	dir := t.TempDir()
	s.SetGeoDir(dir)
	files := []string{strings.Repeat("a", 64) + ".dat", strings.Repeat("b", 64) + ".dat", strings.Repeat("d", 64) + ".dat", "local.dat", strings.Repeat("e", 64) + ".dat", ".geo-1234.tmp", ".geo-orphan.tmp"}
	for _, name := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("file"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	run, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.RunGeoJobs(run, dir) }()
	for run.Err() == nil {
		if _, err := os.Stat(filepath.Join(dir, files[5])); os.IsNotExist(err) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for i, name := range files {
		_, err := os.Stat(filepath.Join(dir, name))
		if i < 4 && err != nil || i >= 4 && !os.IsNotExist(err) {
			t.Fatalf("cleanup %q: %v", name, err)
		}
	}
	var state, sha string
	var count int
	err := poolOf(s).QueryRow(ctx, `SELECT j.state,x.sha256,(SELECT count(*) FROM geo_jobs) FROM geo_jobs j JOIN geo_sources g ON g.id=j.source_id JOIN geo_snapshots x ON x.id=g.active_id WHERE j.id=$1`, j).Scan(&state, &sha, &count)
	if err != nil || state != "failed" || sha != strings.Repeat("d", 64) || count != 6 {
		t.Fatalf("recovery %v %s %s %d", err, state, sha, count)
	}
}

func TestGeoPanelSnapshots(t *testing.T) {
	ctx := t.Context()
	s := setupService(t)
	initialGeo(t, s, true)
	p := geoProfile(t, s, "view")
	rule := clientroute.Rule{Name: "ban", Action: "block", Domain: []string{"geosite:google"}}
	if _, err := s.PutClientRouting(ctx, []clientroute.Rule{rule}, 0); err != nil {
		t.Fatal(err)
	}
	serverJob := geoReplacement(t, s, "server", "geosite", "https://example.org/loss")
	clientJob := geoReplacement(t, s, "client", "geosite", "https://example.org/loss")
	next := geoCandidate("d", "domain", false)
	next.Catalog.Categories = map[string]geodb.Category{"other": {Count: 1}}
	done := make(chan error, 1)
	go func() {
		if err := s.store.PublishGeo(ctx, serverJob, geoCandidate("c", "domain", false)); err != nil {
			done <- err
			return
		}
		done <- s.store.PublishGeo(ctx, clientJob, next)
	}()
	verify := func(row *ProfileView) {
		t.Helper()
		if strings.Contains(string(row.Doc), "missing_geo") != (len(row.Missing[1]) > 0) {
			t.Fatalf("profile mixed snapshots %+v", row)
		}
	}
	for range 5 {
		row, err := s.GetProfile(ctx, p.ID)
		if err != nil {
			t.Fatal(err)
		}
		verify(row)
		rows, err := s.ListProfiles(ctx)
		if err != nil || len(rows) != 1 {
			t.Fatalf("list %v %v", rows, err)
		}
		verify(&rows[0])
		v, err := s.GetClientRouting(ctx)
		if err != nil || v.Rules[0].Disabled != (len(v.Missing[0]) > 0) {
			t.Fatalf("client mixed snapshots %+v %v", v, err)
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for _, scope := range []string{"client", "server"} {
		list, err := s.GeoList(ctx, scope, 0)
		if err != nil || len(list.Problems) != 1 {
			t.Fatalf("%s problems %+v %v", scope, list, err)
		}
		d := list.Problems[0]
		if !d.Disabled || len(d.Missing) != 1 {
			t.Fatalf("problem %+v", d)
		}
		if scope == "server" && (d.ProfileID != p.ID || d.RuleIndex != 1 || d.Missing[0] != "geosite:google@ads") {
			t.Fatalf("server link %+v", d)
		}
		if scope == "client" && (d.RuleIndex != 0 || d.Missing[0] != "geosite:google") {
			t.Fatalf("client link %+v", d)
		}
	}
	if _, err := s.ClientRoutingIssues(ctx, rule); err == nil {
		t.Fatal("draft accepted missing category")
	}
	feed, err := s.store.GetClientRouting(ctx)
	if err != nil || feed.Geo["geosite"].Catalog.Categories != nil {
		t.Fatalf("subscription fetched catalogs %+v %v", feed, err)
	}
}

func TestGeoJobsFailure(t *testing.T) {
	s := setupService(t)
	initialGeo(t, s, true)
	ctx := t.Context()
	j := geoReplacement(t, s, "server", "geoip", "https://example.org/fail?secret")
	w := geoWorker{svc: s, dir: t.TempDir(), fetch: func(context.Context, string, string, string, string) (geodb.Snapshot, error) {
		return geodb.Snapshot{}, errors.New("secret")
	}}
	if err := w.process(ctx, &store.GeoJob{ID: j, Scope: "server", Kind: "ip"}); err != nil {
		t.Fatal(err)
	}
	var url, msg string
	if err := poolOf(s).QueryRow(ctx, `SELECT g.url,j.error FROM geo_jobs j JOIN geo_sources g ON g.id=j.source_id WHERE j.id=$1 AND j.state='failed'`, j).Scan(&url, &msg); err != nil || msg == "" || strings.Contains(url+msg, "secret") {
		t.Fatalf("failure %v %s %s", err, url, msg)
	}
}

func TestGeoRejectedCandidateKeepsSnapshot(t *testing.T) {
	s := setupService(t)
	ctx := t.Context()
	initialGeo(t, s, true)
	p := geoProfile(t, s, "protected")
	for _, tc := range []struct{ name, kind, body string }{
		{"geoip", "ip", "\x0a\x0e\x0a\x02ru\x12\x08\x0a\x04\x05\x00\x00\x00\x10\x08"},
		{"geosite", "domain", "\x0a\x0d\x0a\x06Google\x12\x03\x12\x01x"},
		{"geosite", "domain", "\x0a\x52\x0a\x06GOOGLE\x12\x48\x12\x01x\x1a\x43\x0a\x41" + strings.Repeat("a", 65)},
	} {
		source := func() store.GeoSource {
			t.Helper()
			var g store.GeoSource
			if err := poolOf(s).QueryRow(ctx, `SELECT url,sha256_url,active_id,last_error FROM geo_sources WHERE scope='server' AND name=$1`, tc.name).Scan(&g.URL, &g.SHA256URL, &g.ActiveID, &g.LastError); err != nil {
				t.Fatal(err)
			}
			return g
		}
		before := source()
		j := geoReplacement(t, s, "server", tc.name, "https://example.org/rejected")
		path := filepath.Join(t.TempDir(), "candidate.dat")
		if err := os.WriteFile(path, []byte(tc.body), 0600); err != nil {
			t.Fatal(err)
		}
		w := geoWorker{svc: s, fetch: func(context.Context, string, string, string, string) (geodb.Snapshot, error) {
			c, err := geodb.Scan(tc.kind, path)
			return geodb.Snapshot{Catalog: c, Size: int64(len(tc.body)), SHA256: strings.Repeat("d", 64)}, err
		}}
		if err := w.process(ctx, &store.GeoJob{ID: j, Scope: "server", Kind: tc.kind}); err != nil {
			t.Fatal(err)
		}
		after := source()
		if after.URL != before.URL || after.SHA256URL != before.SHA256URL || after.ActiveID == nil || *before.ActiveID != *after.ActiveID || after.LastError == "" {
			t.Errorf("%s replaced verified source: %+v", tc.name, after)
		}
		got, err := s.GetProfile(ctx, p.ID)
		if err != nil || got.Revision != p.Revision || !bytes.Equal(got.Doc, p.Doc) {
			t.Fatalf("changed rules: %+v %v", got, err)
		}
	}
}

func TestGeoSRSFallback(t *testing.T) {
	s := setupService(t)
	ctx := t.Context()
	s.EnableManagedGeo()
	var tags clientroute.Tags
	var attempts int
	w := geoWorker{svc: s, dir: t.TempDir(), fetch: func(_ context.Context, _, kind, _, _ string) (geodb.Snapshot, error) {
		return geoCandidate("a", kind, false), nil
	},
		srs: func(context.Context) (clientroute.Tags, error) {
			attempts++
			if len(tags.Geoip) == 0 {
				return tags, errors.New("private?secret")
			}
			return tags, nil
		}}
	for range 4 {
		j, err := s.store.ClaimGeo(ctx)
		if err != nil || j == nil {
			t.Fatalf("claim %v %v", j, err)
		}
		if err := w.process(ctx, j); err != nil {
			t.Fatal(err)
		}
	}
	if attempts != 1 {
		t.Fatalf("unexpected SRS requests: %d", attempts)
	}
	v, err := s.PutClientRouting(ctx, []clientroute.Rule{{Name: "rule", Action: "direct", IP: []string{"geoip:ru"}}}, 0)
	if err != nil || v.Geo.SRSStatus != "unavailable" {
		t.Fatalf("first failure %+v %v", v, err)
	}
	list, err := s.GeoList(ctx, "client", 0)
	if err != nil || list.SRS.CheckedAt == nil || list.SRS.Error == "" || strings.Contains(list.SRS.Error, "secret") || list.SRS.FetchedAt != nil {
		t.Fatalf("initial SRS status %+v %v", list, err)
	}
	refresh := func(want string) *ClientRoutingView {
		t.Helper()
		var in store.GeoJobInput
		in.Operation = "refresh"
		if err := poolOf(s).QueryRow(ctx, `SELECT id,revision FROM geo_sources WHERE scope='client' AND name='geoip'`).Scan(&in.SourceID, &in.ExpectedRevision); err != nil {
			t.Fatal(err)
		}
		if _, err := s.store.QueueGeo(ctx, in); err != nil {
			t.Fatal(err)
		}
		j, err := s.store.ClaimGeo(ctx)
		if err != nil || j == nil {
			t.Fatalf("claim %v %v", j, err)
		}
		if err := w.process(ctx, j); err != nil {
			t.Fatal(err)
		}
		src, err := s.store.GeoRecord(ctx, in.SourceID)
		if err != nil || src.Job == nil || src.Job.ID != j.ID || src.Job.State != "succeeded" {
			t.Fatalf("SRS fallback blocked publication: job=%+v %v", src.Job, err)
		}
		v, err := s.GetClientRouting(ctx)
		if err != nil || v.Geo.SRSStatus != want || v.Geo.FetchedAt == nil || v.Rules[0].Disabled {
			t.Fatalf("refresh %+v %v", v, err)
		}
		return v
	}
	tags = clientroute.Tags{Geosite: []string{"google"}, Geoip: []string{"de"}}
	first := refresh("loaded")
	if !first.UpdatedAt.After(*v.UpdatedAt) || len(first.Issues[0]) != 1 || first.Issues[0][0].Reason != "srs_missing" {
		t.Fatalf("missing: %+v", first)
	}
	tags = clientroute.Tags{}
	stale := refresh("stale")
	if !stale.Geo.FetchedAt.Equal(*first.Geo.FetchedAt) || !stale.UpdatedAt.Equal(*first.UpdatedAt) || len(stale.Issues[0]) != 1 || !stale.Issues[0][0].Skip {
		t.Fatalf("stale: %+v", stale)
	}
	tags = clientroute.Tags{Geosite: []string{"bad tag"}, Geoip: []string{"ru"}}
	invalid := refresh("stale")
	if !invalid.Geo.FetchedAt.Equal(*first.Geo.FetchedAt) || !invalid.UpdatedAt.Equal(*first.UpdatedAt) {
		t.Fatalf("invalid tags replaced fallback: %+v", invalid)
	}
	tags = clientroute.Tags{Geosite: []string{"google"}, Geoip: []string{"ru"}}
	last := refresh("loaded")
	if !last.UpdatedAt.After(*first.UpdatedAt) || len(last.Issues[0]) != 0 {
		t.Fatalf("retry: %+v", last)
	}
}

func TestGeoSRSStorageFailure(t *testing.T) {
	s, logs := setupServiceWithLogs(t)
	ctx := t.Context()
	initialGeo(t, s, true)
	loadTags(t, s, []string{"google"}, []string{"ru"})
	before, err := s.GeoList(ctx, "client", 0)
	if err != nil {
		t.Fatal(err)
	}
	src := before.Sources[0]
	if _, err := s.store.QueueGeo(ctx, store.GeoJobInput{SourceID: src.ID, ExpectedRevision: src.Revision, Operation: "refresh"}); err != nil {
		t.Fatal(err)
	}
	j, err := s.store.ClaimGeo(ctx)
	if err != nil || j == nil || j.SourceID != src.ID {
		t.Fatalf("claim %v %v", j, err)
	}
	candidate := geoCandidate("c", j.Kind, true)
	if src.ActiveID == nil || src.SHA256 == "" || candidate.SHA256 == src.SHA256 {
		t.Fatalf("expected a new candidate for an active snapshot: active=%t sha=%s candidate=%s", src.ActiveID != nil, src.SHA256, candidate.SHA256)
	}
	w := geoWorker{svc: s, fetch: func(context.Context, string, string, string, string) (geodb.Snapshot, error) {
		return candidate, nil
	}, srs: func(context.Context) (clientroute.Tags, error) {
		return clientroute.Tags{Geosite: []string{"other"}, Geoip: []string{"de"}}, nil
	}}
	if _, err := poolOf(s).Exec(ctx, `ALTER TABLE settings RENAME client_geo_tags TO hidden_tags`); err != nil {
		t.Fatal(err)
	}
	if err := w.process(ctx, j); err != nil {
		t.Fatal(err)
	}
	if !logs.has("geo_srs_preparation_failed") || strings.Contains(logs.String(), "client_geo_tags") {
		t.Fatalf("storage diagnostics: %s", logs)
	}
	if _, err := poolOf(s).Exec(ctx, `ALTER TABLE settings RENAME hidden_tags TO client_geo_tags`); err != nil {
		t.Fatal(err)
	}
	after, err := s.GeoList(ctx, "client", 0)
	if err != nil {
		t.Fatal(err)
	}
	got := after.Sources[0]
	if got.ActiveID == nil || *got.ActiveID != *src.ActiveID || got.SHA256 != src.SHA256 {
		t.Fatalf("storage failure replaced snapshot %d (%s): %+v", *src.ActiveID, src.SHA256, got.GeoRecord)
	}
	if got.Job == nil || got.Job.State != "failed" || got.Job.Error != "Geo publication failed" || got.Revision != src.Revision ||
		after.SRS.Status != "loaded" || after.SRS.Error != "" || !after.SRS.CheckedAt.Equal(*before.SRS.CheckedAt) {
		t.Fatalf("storage failure: job=%+v revision=%d SRS=%+v", got.Job, got.Revision, after.SRS)
	}
	cr, err := s.store.GetClientRouting(ctx)
	if err != nil || cr.SRS == nil || !slices.Equal(cr.SRS.Geosite, []string{"google"}) || !slices.Equal(cr.SRS.Geoip, []string{"ru"}) {
		t.Fatalf("storage failure changed SRS tags: %+v %v", cr.SRS, err)
	}
}

func TestGeoSRSMigration(t *testing.T) {
	s := setupService(t)
	ctx := t.Context()
	loadTags(t, s, []string{"google"}, []string{"ru"})
	rules := []clientroute.Rule{
		{Name: "local", Action: "direct", IP: []string{"geoip:ru"}},
		{Name: "block", Action: "block", Domain: []string{"geosite:google"}},
	}
	if _, err := s.PutClientRouting(ctx, rules, 0); err != nil {
		t.Fatal(err)
	}
	loadTags(t, s, []string{"legacy"}, []string{"ru"})
	var changedAt time.Time
	if err := poolOf(s).QueryRow(ctx, `UPDATE settings SET client_geo_tags=jsonb_set(client_geo_tags,'{changed_at}',
		to_jsonb(date_trunc('second',clock_timestamp())+interval '1 hour 0.75 seconds'))
		RETURNING (client_geo_tags->>'changed_at')::timestamptz`).Scan(&changedAt); err != nil {
		t.Fatal(err)
	}
	before, err := s.clientRoutingFeed(ctx)
	if err != nil || before == nil || len(before.Rules) != 1 || before.Rules[0].Name != "local" || !before.UpdatedAt.Equal(changedAt) {
		t.Fatalf("legacy filtered feed %+v %v", before, err)
	}
	s.EnableManagedGeo()
	w := geoWorker{svc: s, dir: t.TempDir(), fetch: func(_ context.Context, _, kind, _, _ string) (geodb.Snapshot, error) {
		return geoCandidate("a", kind, false), nil
	}, srs: func(context.Context) (clientroute.Tags, error) {
		return clientroute.Tags{Geosite: []string{"google"}, Geoip: []string{"ru"}}, nil
	}}
	seen := 0
	for range 4 {
		job, err := s.store.ClaimGeo(ctx)
		if err != nil || job == nil {
			t.Fatalf("claim %v %v", job, err)
		}
		if err := w.process(ctx, job); err != nil {
			t.Fatal(err)
		}
		if job.Scope == "client" {
			seen++
		}
		cr, err := s.store.GetClientRouting(ctx)
		if err != nil || !cr.SRS.Loaded() {
			t.Fatalf("state %+v %v", cr, err)
		}
		if seen < 2 && (cr.Geo != nil || cr.SRS.Geosite[0] != "legacy") {
			t.Fatalf("premature switch %+v", cr)
		}
		if seen == 2 && (cr.Geo == nil || cr.SRS.Geosite[0] != "google") {
			t.Fatalf("incomplete switch %+v", cr)
		}
	}
	after, err := s.clientRoutingFeed(ctx)
	if err != nil || after == nil || len(after.Rules) != 2 || after.Geo.SRSStatus != "loaded" {
		t.Fatalf("managed feed %+v %v", after, err)
	}
	if after.UpdatedAt.Unix() != before.UpdatedAt.Unix()+1 {
		t.Fatalf("first activation LastUpdated: legacy=%d managed=%d", before.UpdatedAt.Unix(), after.UpdatedAt.Unix())
	}
}

type srsTransport func(*http.Request) (*http.Response, error)

func (f srsTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestGeoSRSArchive(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, n := range []string{"sets/geoip-ru.srs", "sites/geosite-google.srs", "readme.txt"} {
		if _, err := zw.Create(n); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	target := "https://example.org/releases/download/123/sing-box.zip"
	client := &http.Client{Transport: srsTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "github.com" {
			return &http.Response{StatusCode: 302, Header: http.Header{"Location": []string{target}}, Body: http.NoBody}, nil
		}
		if r.Header.Get("Referer") != "" || r.URL.Host != "example.org" {
			t.Errorf("unsafe redirect: %v", r)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(buf.Bytes()))}, nil
	})}
	got, err := fetchGeoTags(t.Context(), client, int64(buf.Len()))
	if err != nil || got.Release != "123" || len(got.Geoip) != 1 || got.Geoip[0] != "ru" || len(got.Geosite) != 1 || got.Geosite[0] != "google" {
		t.Fatalf("%v %v", got, err)
	}
	if _, err := fetchGeoTags(t.Context(), client, int64(buf.Len()-1)); err == nil {
		t.Fatal("oversize accepted")
	}
	for _, target = range []string{"https://127.0.0.1/secret", "http://example.org/secret", "https://user:secret@example.org/blob"} {
		if _, err := fetchGeoTags(t.Context(), client, 1<<20); err == nil || strings.Contains(err.Error(), "secret") {
			t.Fatalf("unsafe redirect %v", err)
		}
	}
	target = "https://example.org/archive"
	buf.Reset()
	zw = zip.NewWriter(&buf)
	if _, err := zw.Create("geosite-google.srs"); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := fetchGeoTags(t.Context(), client, 1<<20); err == nil {
		t.Fatal("missing GeoIP accepted")
	}
	client.Transport = srsTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 404, Body: http.NoBody}, nil
	})
	if _, err := fetchGeoTags(t.Context(), client, 1<<20); err == nil {
		t.Fatal("HTTP error accepted")
	}
}
