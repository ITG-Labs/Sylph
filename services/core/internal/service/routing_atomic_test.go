package service

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/ITG-Labs/sylph/services/core/internal/store"
)

func failOn(t *testing.T, svc *Service, trigger, table, event, cond string) func() {
	t.Helper()
	ctx := context.Background()
	for _, q := range []string{
		`CREATE FUNCTION fail_it() RETURNS trigger AS $$ BEGIN RAISE EXCEPTION 'injected failure'; END $$ LANGUAGE plpgsql`,
		`CREATE TRIGGER ` + trigger + ` BEFORE ` + event + ` ON ` + table + ` FOR EACH ROW ` + cond + ` EXECUTE FUNCTION fail_it()`,
	} {
		if _, err := poolOf(svc).Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	return func() {
		if _, err := poolOf(svc).Exec(ctx, `DROP TRIGGER `+trigger+` ON `+table); err != nil {
			t.Fatal(err)
		}
	}
}

func TestNodeProfileChangeIsAllOrNothing(t *testing.T) {
	svc := setupService(t)
	ctx := context.Background()
	x, _ := realityNode(t, svc, "node-x")
	y, _ := realityNode(t, svc, "node-y")
	p, err := svc.CreateProfile(ctx, "bridge", docOf(t, cascadeDocTo(y.ID)))
	if err != nil {
		t.Fatal(err)
	}
	heal := failOn(t, svc, "fail_links", "node_links", "INSERT", "")
	patch := NodePatch{ProfileID: Optional[int64]{Set: true, Value: &p.ID}}
	if _, err := svc.UpdateNode(ctx, x.ID, patch); err == nil {
		t.Fatal("the failure was swallowed")
	}
	if n, err := svc.store.GetNode(ctx, x.ID); err != nil || n.ProfileID != nil {
		t.Fatalf("the profile stayed set although the links could not be built: %+v %v", n, err)
	}
	heal()
	if _, err := svc.UpdateNode(ctx, x.ID, patch); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.store.LinkKey(ctx, x.ID, y.ID); err != nil {
		t.Fatalf("the repeated request did not build the link: %v", err)
	}
}

func TestProfileUpdateIsAllOrNothing(t *testing.T) {
	svc := setupService(t)
	ctx := context.Background()
	x, _ := realityNode(t, svc, "node-x")
	y, _ := realityNode(t, svc, "node-y")
	base, err := svc.CreateProfile(ctx, "bridge", docOf(t, basicDoc()))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.UpdateNode(ctx, x.ID, NodePatch{ProfileID: Optional[int64]{Set: true, Value: &base.ID}}); err != nil {
		t.Fatal(err)
	}
	heal := failOn(t, svc, "fail_links", "node_links", "INSERT", "")
	doc := docOf(t, cascadeDocTo(y.ID))
	if _, err := svc.UpdateProfile(ctx, base.ID, "bridge", doc, base.Revision); err == nil {
		t.Fatal("the failure was swallowed")
	}
	if row, err := svc.store.GetProfile(ctx, base.ID); err != nil || row.Revision != base.Revision {
		t.Fatalf("the profile changed although the links could not be built: %+v %v", row, err)
	}
	heal()
	if _, err := svc.UpdateProfile(ctx, base.ID, "bridge", doc, base.Revision); err != nil {
		t.Fatalf("the repeated request was refused: %v", err)
	}
	if _, err := svc.store.LinkKey(ctx, x.ID, y.ID); err != nil {
		t.Fatalf("the repeated request did not build the link: %v", err)
	}
}

func TestGeoRaceCascadeAssignment(t *testing.T) {
	s := setupService(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	initialGeo(t, s, true)
	n, _ := realityNode(t, s, "holder")
	if err := s.store.TouchNodeSync(ctx, n.ID, store.AgentCaps{GeoV2: true}); err != nil {
		t.Fatal(err)
	}
	p, err := s.CreateProfile(ctx, "bridge", docOf(t, basicDoc()))
	if err != nil {
		t.Fatal(err)
	}
	pool := poolOf(s)
	gate, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Rollback(ctx)
	if _, err := gate.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('sylph_node_links'))`); err != nil {
		t.Fatal(err)
	}
	waitBlocked := func(want int) {
		t.Helper()
		for {
			var waiting int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'`).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
			if waiting == want {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	assigned, edited := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := s.UpdateNode(ctx, n.ID, NodePatch{ProfileID: Optional[int64]{Set: true, Value: &p.ID}})
		assigned <- err
	}()
	waitBlocked(1)
	doc := docOf(t, cascadeDocTo(n.ID))
	go func() {
		_, err := s.UpdateProfile(ctx, p.ID, p.Name, doc, p.Revision)
		edited <- err
	}()
	waitBlocked(2)
	if err := gate.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-assigned; err != nil {
		t.Fatal(err)
	}
	mustField(t, <-edited, "doc.outbounds[2].cascade.node_id")
	if current, err := s.GetProfile(ctx, p.ID); err != nil || current.Revision != p.Revision || !slices.Equal(current.NodeIDs, []int64{n.ID}) {
		t.Fatalf("self-cascade committed: %+v %v", current, err)
	}
}

func TestGeoSourceChangeIsAllOrNothing(t *testing.T) {
	svc := setupService(t)
	ctx := context.Background()
	g, err := svc.CreateGeoSource(ctx, GeoSourceInput{Name: "ru", Kind: "domain", URL: "https://example.com/a.dat"})
	if err != nil {
		t.Fatal(err)
	}
	n, _ := realityNode(t, svc, "node-s")
	d := basicDoc()
	d["rules"] = []any{map[string]any{"domain": []string{"ru:ru"}, "to": "direct"}}
	p, err := svc.CreateProfile(ctx, "p", docOf(t, d))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.UpdateNode(ctx, n.ID, NodePatch{ProfileID: Optional[int64]{Set: true, Value: &p.ID}}); err != nil {
		t.Fatal(err)
	}
	heal := failOn(t, svc, "fail_bump", "nodes", "UPDATE", "WHEN (OLD.users_version IS DISTINCT FROM NEW.users_version)")
	in := GeoSourceInput{Name: "ru", Kind: "domain", URL: "https://mirror.example.com/a.dat"}
	if _, err := svc.UpdateGeoSource(ctx, g.ID, in); err == nil {
		t.Fatal("the failure was swallowed")
	}
	if cur, err := svc.store.GetGeoSource(ctx, g.ID); err != nil || cur.URL != g.URL {
		t.Fatalf("the url changed although the nodes were not told: %+v %v", cur, err)
	}
	heal()
	before, _ := svc.store.GetNode(ctx, n.ID)
	if _, err := svc.UpdateGeoSource(ctx, g.ID, in); err != nil {
		t.Fatal(err)
	}
	if after, _ := svc.store.GetNode(ctx, n.ID); after.UsersVersion <= before.UsersVersion {
		t.Fatal("the repeated request did not bump the node")
	}
}

func TestGeoFailureRollsBackPublication(t *testing.T) {
	ctx := t.Context()
	s := setupService(t)
	p := geoProfile(t, s, "before")
	n, _ := realityNode(t, s, "assigned")
	if err := s.store.TouchNodeSync(ctx, n.ID, store.AgentCaps{GeoV2: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateNode(ctx, n.ID, NodePatch{ProfileID: Optional[int64]{Set: true, Value: &p.ID}}); err != nil {
		t.Fatal(err)
	}
	initialGeo(t, s, true)
	id := geoReplacement(t, s, "server", "geosite", "https://example.org/loss")
	heal := failOn(t, s, "fail_publish", "nodes", "UPDATE", "WHEN (OLD.users_version IS DISTINCT FROM NEW.users_version)")
	if err := s.store.PublishGeo(ctx, id, geoCandidate("c", "domain", false)); err == nil {
		t.Fatal("publication survived failed version bump")
	}
	if v, err := s.GetProfile(ctx, p.ID); err != nil || v.Revision != p.Revision || len(v.Missing[1]) != 0 {
		t.Fatalf("partial publication: %+v %v", v, err)
	}
	heal()
	if err := s.store.PublishGeo(ctx, id, geoCandidate("c", "domain", false)); err != nil {
		t.Fatal(err)
	}
}

func TestSyncSurvivesAStoredProfileWithADomainNegation(t *testing.T) {
	svc, logs := setupServiceWithLogs(t)
	ctx := context.Background()
	n, _ := realityNode(t, svc, "node-s")
	d := basicDoc()
	d["rules"] = []any{
		map[string]any{"domain": []string{"geosite:!cn", "example.com"}, "to": "direct"},
		map[string]any{"domain": []string{"my-src:!ru"}, "to": "block"},
		map[string]any{"protocol": []string{"bittorrent"}, "to": "block"},
	}
	row, err := svc.store.CreateProfile(ctx, "legacy", docOf(t, d))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := poolOf(svc).Exec(ctx, `UPDATE nodes SET profile_id = $2 WHERE id = $1`, n.ID, row.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateProfile(ctx, "again", docOf(t, d)); err == nil {
		t.Fatal("a negated domain rule was saved")
	}
	resp, err := svc.SyncNodeUsers(ctx, n.CertCN, 0, AgentCaps{PerInbound: true})
	if err != nil {
		t.Fatalf("sync fails for a stored profile with a negated domain: %v", err)
	}
	if resp.Routing == nil || len(resp.Routing.Rules) != 2 || len(resp.Routing.Rules[0].Domain) != 1 || resp.Routing.Rules[0].Domain[0] != "domain:example.com" {
		t.Fatalf("routing = %+v", resp.Routing)
	}
	if !logs.has("profile_domain_negation_skipped") {
		t.Fatalf("no warning in the log: %s", logs.String())
	}
}
