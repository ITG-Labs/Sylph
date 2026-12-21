package service

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ITG-Labs/sylph/pkg/clientroute"
	"github.com/ITG-Labs/sylph/pkg/geodb"
	"github.com/ITG-Labs/sylph/pkg/noderoute"
	"github.com/ITG-Labs/sylph/services/core/internal/store"
)

func geoCandidate(digit, kind string, ads bool) geodb.Snapshot {
	cats := map[string]geodb.Category{"ru": {Count: 1}}
	if kind == "domain" {
		cats = map[string]geodb.Category{"google": {Count: 2}}
		if ads {
			cats["google"] = geodb.Category{Count: 2, AttributeSets: map[string]int{"ads": 1}}
		}
	}
	return geodb.Snapshot{SHA256: strings.Repeat(digit, 64), Size: 128, Catalog: geodb.Catalog{Kind: kind, Categories: cats}}
}

func initialGeo(t *testing.T, s *Service, ads bool) {
	t.Helper()
	s.EnableManagedGeo()
	for range 4 {
		j, err := s.store.ClaimGeo(t.Context())
		if err != nil || j == nil {
			t.Fatalf("claim: %v %v", j, err)
		}
		digit := "a"
		if j.Kind == "ip" {
			digit = "b"
		}
		if err := s.store.PublishGeo(t.Context(), j.ID, geoCandidate(digit, j.Kind, ads)); err != nil {
			t.Fatal(err)
		}
	}
}

func geoReplacement(t *testing.T, s *Service, scope, name, url string) int64 {
	t.Helper()
	ctx := t.Context()
	in := store.GeoJobInput{Operation: "replace", URL: url}
	if err := poolOf(s).QueryRow(ctx, `SELECT id,revision FROM geo_sources WHERE scope=$1 AND name=$2`, scope, name).Scan(&in.SourceID, &in.ExpectedRevision); err != nil {
		t.Fatal(err)
	}
	id, err := s.store.QueueGeo(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if j, err := s.store.ClaimGeo(ctx); err != nil || j == nil || j.ID != id {
		t.Fatalf("claim: %v %v", j, err)
	}
	return id
}

func geoProfile(t *testing.T, s *Service, name string) *ProfileView {
	t.Helper()
	d := basicDoc()
	proxy := map[string]any{"protocol": "trojan", "address": "fi.example.com", "port": 443, "password": "hunter2"}
	d["outbounds"] = append(d["outbounds"].([]any), map[string]any{"tag": "fi", "kind": "proxy", "proxy": proxy})
	d["rules"] = []noderoute.Rule{
		{Name: "first", To: "direct", IP: []string{"geoip:!ru"}},
		{Name: "block", To: "block", Domain: []string{"geosite:google", "geosite:google@ads", "domain:example.org"}},
		{Name: "last", To: "fi", Disabled: true, Domain: []string{"geosite:google"}},
	}
	v, err := s.CreateProfile(t.Context(), name, docOf(t, d))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestGeoPublish(t *testing.T) {
	ctx := t.Context()
	s := setupService(t)
	a, b := geoProfile(t, s, "A"), geoProfile(t, s, "B")
	initialGeo(t, s, false)
	for _, before := range []*ProfileView{a, b} {
		v, err := s.GetProfile(ctx, before.ID)
		if err != nil || v.Revision != before.Revision+1 || !slices.Equal(v.Missing[1], []string{"geosite:google@ads"}) || strings.Contains(string(v.Doc), "hunter2") {
			t.Fatalf("migration: %+v %v", v, err)
		}
		row, err := s.store.GetProfile(ctx, v.ID)
		if err != nil || !strings.Contains(string(row.Doc), "hunter2") {
			t.Fatalf("lost secret: %v", err)
		}
		p, err := parseProfile(v.Doc)
		if err != nil || len(p.Rules) != 3 || p.Rules[0].Name != "first" || p.Rules[0].Disabled || p.Rules[1].To != "block" ||
			!p.Rules[1].Disabled || p.Rules[1].DisabledReason != "missing_geo" || len(p.Rules[1].Domain) != 3 ||
			!p.Rules[2].Disabled || p.Rules[2].DisabledReason != "" {
			t.Fatalf("rules: %+v %v", p, err)
		}
		_, err = s.UpdateProfile(ctx, v.ID, v.Name, before.Doc, before.Revision)
		mustConflict(t, err, "revision")
		_, err = s.UpdateProfile(ctx, v.ID, v.Name, before.Doc, v.Revision)
		mustField(t, err, "doc.rules[1].domain")
		if _, err := s.UpdateProfile(ctx, v.ID, v.Name, v.Doc, v.Revision); err != nil {
			t.Fatal(err)
		}
	}
	id := geoReplacement(t, s, "server", "geosite", "https://example.org/back.dat")
	if err := s.store.PublishGeo(ctx, id, geoCandidate("c", "domain", true)); err != nil {
		t.Fatal(err)
	}
	v, err := s.GetProfile(ctx, a.ID)
	if err != nil || len(v.Missing[1]) != 0 || !strings.Contains(string(v.Doc), "missing_geo") {
		t.Fatalf("automatic re-enable: %+v %v", v, err)
	}
	p, _ := parseProfile(v.Doc)
	p.Rules[1].Disabled = false
	v, err = s.UpdateProfile(ctx, a.ID, v.Name, docOf(t, p), v.Revision)
	if err != nil || strings.Contains(string(v.Doc), "missing_geo") {
		t.Fatalf("explicit enable: %+v %v", v, err)
	}
}

func TestGeoPublishLegacyNegatedDomains(t *testing.T) {
	ctx := t.Context()
	s := setupService(t)
	n, _ := realityNode(t, s, "legacy")
	g, err := s.CreateGeoSource(ctx, GeoSourceInput{Name: "countries", Kind: "ip", URL: "https://example.org/countries.dat"})
	if err != nil {
		t.Fatal(err)
	}
	d := basicDoc()
	d["rules"] = []noderoute.Rule{
		{Domain: []string{"geosite:!cn", "example.com"}, To: "direct"},
		{Domain: []string{"my-src:!ru"}, To: "block"},
		{Protocol: []string{"bittorrent"}, To: "block"},
		{Domain: []string{"geosite:google@ads"}, To: "block"},
		{IP: []string{"geoip:!!ru", "countries:!!!ru"}, To: "block"},
	}
	row, err := s.store.CreateProfile(ctx, "legacy", docOf(t, d))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := poolOf(s).Exec(ctx, `UPDATE nodes SET profile_id=$2,agent_geo_v2=true WHERE id=$1`, n.ID, row.ID); err != nil {
		t.Fatal(err)
	}
	initialGeo(t, s, false)
	if active, err := s.store.GeoActive(ctx, "server"); err != nil || active {
		t.Fatalf("negated IP dependency was skipped: %v %v", active, err)
	}
	checkSync := func(managed bool) {
		t.Helper()
		resp, err := s.SyncNodeUsers(ctx, n.CertCN, -1, AgentCaps{GeoV2: true})
		if err != nil || resp.Routing == nil || resp.Geo == nil || len(resp.Routing.Rules) == 0 {
			t.Fatalf("sync managed=%v: %+v %v", managed, resp, err)
		}
		block := resp.Routing.Rules[len(resp.Routing.Rules)-1]
		if block.To != "block" || block.Disabled || !slices.Equal(block.IP, []string{"geoip:!!ru", "countries:!!!ru"}) {
			t.Fatalf("lost block managed=%v: %+v", managed, block)
		}
		sources := resp.Geo.Sources
		if managed {
			if resp.Geo.Version != 2 || len(sources) != 2 || sources[0].Name != "countries" || sources[1].Name != "geoip" {
				t.Fatalf("managed sources: %+v", resp.Geo)
			}
		} else if resp.Geo.Version != 0 || len(sources) != 1 || sources[0].URL != g.URL {
			t.Fatalf("legacy sources: %+v", resp.Geo)
		}
	}
	checkSync(false)
	id := geoReplacement(t, s, "server", g.Name, g.URL)
	if err := s.store.PublishGeo(ctx, id, geoCandidate("c", "ip", false)); err != nil {
		t.Fatal(err)
	}
	if active, err := s.store.GeoActive(ctx, "server"); err != nil || !active {
		t.Fatalf("ignored legacy domain blocked activation: %v %v", active, err)
	}
	checkSync(true)
	v, err := s.GetProfile(ctx, row.ID)
	if err != nil || v.Revision != row.Revision+1 || len(v.Missing) != 5 ||
		len(v.Missing[0])+len(v.Missing[1])+len(v.Missing[2])+len(v.Missing[4]) != 0 || !slices.Equal(v.Missing[3], []string{"geosite:google@ads"}) {
		t.Fatalf("unexpected migrated selectors: %+v %v", v, err)
	}
	p, err := parseProfile(v.Doc)
	if err != nil || len(p.Rules) != 5 || p.Rules[0].Disabled || p.Rules[1].Disabled || p.Rules[2].Disabled ||
		p.Rules[4].Disabled || p.Rules[4].To != "block" || !slices.Equal(p.Rules[4].IP, []string{"geoip:!!ru", "countries:!!!ru"}) ||
		!p.Rules[3].Disabled || p.Rules[3].DisabledReason != "missing_geo" ||
		!slices.Equal(p.Rules[0].Domain, []string{"geosite:!cn", "example.com"}) || !slices.Equal(p.Rules[1].Domain, []string{"my-src:!ru"}) {
		t.Fatalf("legacy rules changed or wrong index disabled: %+v %v", p, err)
	}
	other, _ := realityNode(t, s, "other")
	if err := s.store.TouchNodeSync(ctx, other.ID, store.AgentCaps{GeoV2: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateNode(ctx, other.ID, NodePatch{ProfileID: Optional[int64]{Set: true, Value: &row.ID}}); err != nil {
		t.Fatalf("assigning migrated profile: %v", err)
	}
}

func TestGeoPublishClient(t *testing.T) {
	ctx := t.Context()
	s := setupService(t)
	rules := []clientroute.Rule{{Name: "ban", Action: "block", Domain: []string{"geosite:gone", "example.org"}}}
	if _, err := s.store.PutClientRouting(ctx, docOf(t, rules), 0); err != nil {
		t.Fatal(err)
	}
	initialGeo(t, s, false)
	v, err := s.GetClientRouting(ctx)
	if err != nil || v.Revision != 2 || !v.Rules[0].Disabled || v.Rules[0].DisabledReason != "missing_geo" || !slices.Equal(v.Missing[0], []string{"geosite:gone"}) {
		t.Fatalf("migration: %+v %v", v, err)
	}
	if feed, err := s.clientRoutingFeed(ctx); err != nil || feed != nil {
		t.Fatalf("disabled rule leaked: %+v %v", feed, err)
	}
	_, err = s.PutClientRouting(ctx, rules, 1)
	mustConflict(t, err, "revision")
	_, err = s.PutClientRouting(ctx, rules, v.Revision)
	mustField(t, err, "rules[0].domain")
	rules[0].Disabled = true
	v, err = s.PutClientRouting(ctx, rules, v.Revision)
	if err != nil || !v.Rules[0].Disabled {
		t.Fatalf("keep disabled: %+v %v", v, err)
	}
	rules[0].Disabled, rules[0].DisabledReason = false, "missing_geo"
	rules[0].Domain = []string{"geosite:google"}
	next, err := s.PutClientRouting(ctx, rules, v.Revision)
	if err != nil || next.Rules[0].DisabledReason != "" || next.UpdatedAt.Unix() <= v.UpdatedAt.Unix() {
		t.Fatalf("enable from dat without srs: %+v %v", next, err)
	}
}

func TestGeoPublishTransition(t *testing.T) {
	ctx := t.Context()
	s := setupService(t)
	n, _ := realityNode(t, s, "old")
	p := geoProfile(t, s, "before")
	assign := NodePatch{ProfileID: Optional[int64]{Set: true, Value: &p.ID}}
	if _, err := s.UpdateNode(ctx, n.ID, assign); err != nil {
		t.Fatal(err)
	}
	s.EnableManagedGeo()
	_, err := s.PutClientRouting(ctx, []clientroute.Rule{{Name: "abc", Action: "block", Domain: []string{"geosite:google"}}}, 0)
	mustConflict(t, err, "geo")
	_, err = s.PutClientRouting(ctx, nil, 0)
	mustConflict(t, err, "geo")
	initialGeo(t, s, false)
	if active, err := s.store.GeoActive(ctx, "server"); err != nil || active {
		t.Fatalf("incompatible agent: %v %v", active, err)
	}
	if _, err := s.PutClientRouting(ctx, nil, 0); err != nil {
		t.Fatal(err)
	}
	if v, err := s.GetProfile(ctx, p.ID); err != nil || v.Revision != p.Revision {
		t.Fatalf("early migration: %+v %v", v, err)
	}
	_, err = s.CreateProfile(ctx, "new", p.Doc)
	mustConflict(t, err, "geo")
	_, err = s.UpdateProfile(ctx, p.ID, p.Name, p.Doc, p.Revision)
	mustConflict(t, err, "geo")
	mustConflict(t, s.DeleteProfile(ctx, p.ID), "geo")
	_, err = s.CreateGeoSource(ctx, GeoSourceInput{Name: "new", Kind: "ip", URL: "https://example.org/a"})
	mustConflict(t, err, "geo")
	remove := NodePatch{ProfileID: Optional[int64]{Set: true}}
	_, err = s.UpdateNode(ctx, n.ID, assign)
	mustConflict(t, err, "geo")
	_, err = s.UpdateNode(ctx, n.ID, remove)
	mustConflict(t, err, "geo")
	remove.ConfirmUnassign = true
	if _, err := s.UpdateNode(ctx, n.ID, remove); err != nil {
		t.Fatal(err)
	}
	if active, err := s.store.GeoActive(ctx, "server"); err != nil || !active {
		t.Fatalf("no activation after removal: %v %v", active, err)
	}
	_, err = s.UpdateNode(ctx, n.ID, assign)
	mustConflict(t, err, "profile_id")
}

func TestGeoRaceSource(t *testing.T) {
	ctx := t.Context()
	s := setupService(t)
	initialGeo(t, s, true)
	g, err := s.CreateGeoSource(ctx, GeoSourceInput{Name: "other", Kind: "domain", URL: "https://example.org/a"})
	if err != nil {
		t.Fatal(err)
	}
	j, err := s.store.ClaimGeo(ctx)
	if err != nil || j == nil || j.SourceID != g.ID {
		t.Fatalf("managed create: %+v %v", j, err)
	}
	if err := s.store.PublishGeo(ctx, j.ID, geoCandidate("d", "domain", false)); err != nil {
		t.Fatal(err)
	}
	d := basicDoc()
	d["rules"] = []noderoute.Rule{{To: "block", Domain: []string{"other:gone"}, Disabled: true}}
	done := make(chan error, 1)
	go func() { done <- s.store.DeleteGeoSourceRevision(ctx, g.ID, g.Revision+1) }()
	_, saveErr := s.CreateProfile(ctx, "race", docOf(t, d))
	delErr := <-done
	if delErr == nil {
		mustField(t, saveErr, "doc.rules[0].domain")
	} else if !errors.Is(delErr, store.ErrConflict) || saveErr != nil {
		t.Fatalf("save: %v delete: %v", saveErr, delErr)
	}
}

func TestGeoNoop(t *testing.T) {
	ctx := t.Context()
	s := setupService(t)
	n, _ := realityNode(t, s, "current")
	p := geoProfile(t, s, "used")
	if _, err := s.UpdateNode(ctx, n.ID, NodePatch{ProfileID: Optional[int64]{Set: true, Value: &p.ID}}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.TouchNodeSync(ctx, n.ID, store.AgentCaps{GeoV2: true}); err != nil {
		t.Fatal(err)
	}
	initialGeo(t, s, true)
	before, err := s.store.GetNode(ctx, n.ID)
	if err != nil {
		t.Fatal(err)
	}
	id := geoReplacement(t, s, "server", "geosite", "https://example.org/new")
	if err := s.store.PublishGeo(ctx, id, geoCandidate("a", "domain", true)); err != nil {
		t.Fatal(err)
	}
	if after, err := s.store.GetNode(ctx, n.ID); err != nil || after.UsersVersion != before.UsersVersion {
		t.Fatalf("same sha bumped node: %+v %v", after, err)
	}
	for _, url := range []string{"https://example.org/1", "https://example.org/2"} {
		prev, err := s.store.GetClientRouting(ctx)
		if err != nil {
			t.Fatal(err)
		}
		id := geoReplacement(t, s, "client", "geosite", url)
		if err := s.store.PublishGeo(ctx, id, geoCandidate("a", "domain", true)); err != nil {
			t.Fatal(err)
		}
		cr, err := s.store.GetClientRouting(ctx)
		if err != nil || cr.UpdatedAt.Unix() <= prev.UpdatedAt.Unix() || cr.Geo["geosite"].URL != url || cr.Revision != prev.Revision {
			t.Fatalf("client link: %+v %v", cr, err)
		}
	}
}

func TestGeoRace(t *testing.T) {
	ctx := t.Context()
	s := setupService(t)
	p := geoProfile(t, s, "race")
	initialGeo(t, s, true)
	id := geoReplacement(t, s, "server", "geosite", "https://example.org/loss")
	done := make(chan error, 1)
	go func() { done <- s.store.PublishGeo(ctx, id, geoCandidate("c", "domain", false)) }()
	_, saveErr := s.UpdateProfile(ctx, p.ID, p.Name, p.Doc, p.Revision)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var conflict *ConflictError
	if saveErr != nil && !errors.As(saveErr, &conflict) {
		t.Fatal(saveErr)
	}
	if v, err := s.GetProfile(ctx, p.ID); err != nil || !strings.Contains(string(v.Doc), "missing_geo") {
		t.Fatalf("resurrected: %+v %v", v, err)
	}
	_, err := s.UpdateProfile(ctx, p.ID, p.Name, p.Doc, p.Revision)
	mustConflict(t, err, "revision")
}

func TestGeoPublishManualDisable(t *testing.T) {
	ctx := t.Context()
	s := setupService(t)
	d := basicDoc()
	d["rules"] = []noderoute.Rule{
		{To: "block", Domain: []string{"geosite:gone"}},
		{To: "direct", Domain: []string{"geosite:google"}, Disabled: true},
		{To: "direct", Domain: []string{"geosite:gone"}, Disabled: true},
	}
	p, err := s.CreateProfile(ctx, "unnamed", docOf(t, d))
	if err != nil {
		t.Fatal(err)
	}
	initialGeo(t, s, false)
	v, err := s.GetProfile(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	rules, err := parseProfile(v.Doc)
	if err != nil {
		t.Fatal(err)
	}
	slices.Reverse(rules.Rules)
	v, err = s.UpdateProfile(ctx, v.ID, v.Name, docOf(t, rules), v.Revision)
	if err != nil {
		t.Fatal(err)
	}
	rules, err = parseProfile(v.Doc)
	if err != nil || rules.Rules[0].DisabledReason != "" || rules.Rules[1].DisabledReason != "" || rules.Rules[2].DisabledReason != "missing_geo" {
		t.Fatalf("mixed manual and automatic reasons: %+v %v", rules, err)
	}
}

func TestGeoRaceClient(t *testing.T) {
	ctx := t.Context()
	s := setupService(t)
	initialGeo(t, s, false)
	rules := []clientroute.Rule{{Name: "ban", Action: "block", Domain: []string{"geosite:google"}}}
	v, err := s.PutClientRouting(ctx, rules, 0)
	if err != nil {
		t.Fatal(err)
	}
	id := geoReplacement(t, s, "client", "geosite", "https://example.org/loss")
	snap := geoCandidate("d", "domain", false)
	snap.Catalog.Categories = map[string]geodb.Category{"other": {Count: 1}}
	done := make(chan error, 1)
	go func() { done <- s.store.PublishGeo(ctx, id, snap) }()
	_, saveErr := s.PutClientRouting(ctx, rules, v.Revision)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if saveErr != nil {
		mustConflict(t, saveErr, "revision")
	}
	got, err := s.GetClientRouting(ctx)
	if err != nil || !got.Rules[0].Disabled || got.UpdatedAt.Unix() <= v.UpdatedAt.Unix() {
		t.Fatalf("client lost update: %+v %v", got, err)
	}
}

func TestGeoNoopSelectiveBump(t *testing.T) {
	ctx := t.Context()
	s := setupService(t)
	initialGeo(t, s, true)
	used := geoProfile(t, s, "used")
	d := basicDoc()
	d["rules"] = []noderoute.Rule{{To: "block", Domain: []string{"geosite:google"}, Disabled: true}, {To: "direct", IP: []string{"geoip:ru"}}}
	other, err := s.CreateProfile(ctx, "other", docOf(t, d))
	if err != nil {
		t.Fatal(err)
	}
	assign := func(p *ProfileView) (int64, int64) {
		t.Helper()
		n, _ := realityNode(t, s, p.Name)
		if err := s.store.TouchNodeSync(ctx, n.ID, store.AgentCaps{GeoV2: true}); err != nil {
			t.Fatal(err)
		}
		n, err := s.UpdateNode(ctx, n.ID, NodePatch{ProfileID: Optional[int64]{Set: true, Value: &p.ID}})
		if err != nil {
			t.Fatal(err)
		}
		return n.ID, n.UsersVersion
	}
	a, av := assign(used)
	b, bv := assign(other)
	id := geoReplacement(t, s, "server", "geosite", "https://example.org/changed")
	if err := s.store.PublishGeo(ctx, id, geoCandidate("c", "domain", true)); err != nil {
		t.Fatal(err)
	}
	if n, err := s.store.GetNode(ctx, a); err != nil || n.UsersVersion <= av {
		t.Fatalf("active dependency missed: %+v %v", n, err)
	}
	if n, err := s.store.GetNode(ctx, b); err != nil || n.UsersVersion != bv {
		t.Fatalf("disabled dependency bumped: %+v %v", n, err)
	}
}

func TestGeoNoopClientSRS(t *testing.T) {
	ctx := t.Context()
	s := setupService(t)
	initialGeo(t, s, false)
	rules := []clientroute.Rule{{Name: "ban", Action: "block", Domain: []string{"geosite:google"}}}
	v, err := s.PutClientRouting(ctx, rules, 0)
	if err != nil {
		t.Fatal(err)
	}
	loadTags(t, s, []string{"other"}, []string{"ru"})
	next, err := s.GetClientRouting(ctx)
	if err != nil || len(next.Missing[0]) != 0 || next.Rules[0].Disabled || next.UpdatedAt.Unix() <= v.UpdatedAt.Unix() {
		t.Fatalf("changed ITG Ray delivery: %+v %v", next, err)
	}
	loadTags(t, s, []string{"more"}, []string{"ru"})
	again, err := s.GetClientRouting(ctx)
	if err != nil || !again.UpdatedAt.Equal(*next.UpdatedAt) {
		t.Fatalf("unchanged delivery bumped: %+v %v", again, err)
	}
	loadTags(t, s, []string{"google"}, []string{"ru"})
	current, err := s.store.GetClientRouting(ctx)
	if err != nil || current.UpdatedAt.Unix() <= again.UpdatedAt.Unix() || current.Revision != v.Revision {
		t.Fatalf("SRS recovery: %+v %v", current, err)
	}
}
