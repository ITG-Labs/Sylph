package service

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ITG-Labs/sylph/pkg/clientroute"
)

func loadTags(t *testing.T, svc *Service, geosite, geoip []string) {
	t.Helper()
	if _, err := svc.PutClientGeoTags(context.Background(), clientroute.Tags{Release: "r1", Geosite: geosite, Geoip: geoip}); err != nil {
		t.Fatal(err)
	}
}

func TestGetClientRoutingEmpty(t *testing.T) {
	svc := setupService(t)
	v, err := svc.GetClientRouting(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if v.Rules == nil || len(v.Rules) != 0 || v.Issues == nil || v.Missing == nil || v.Overlaps == nil || v.Geo.Loaded || v.Revision != 0 {
		t.Fatalf("view = %+v", v)
	}
	raw, _ := json.Marshal(v)
	for _, key := range []string{`"rules":[]`, `"issues":[]`, `"missing":[]`, `"overlaps":[]`} {
		if !json.Valid(raw) || !strings.Contains(string(raw), key) {
			t.Fatalf("json %s lacks %s", raw, key)
		}
	}
}

func TestPutClientRoutingValid(t *testing.T) {
	svc := setupService(t)
	ctx := context.Background()
	loadTags(t, svc, []string{"category-ru"}, []string{"ru"})
	v, err := svc.PutClientRouting(ctx, []clientroute.Rule{
		{Name: "ru", Action: clientroute.ActionDirect, Domain: []string{"GEOSITE:category-ru"}},
		{Name: "smtp", Action: clientroute.ActionBlock, Port: "25"},
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if v.Revision != 1 || v.UpdatedAt == nil || v.Rules[0].Domain[0] != "geosite:category-ru" {
		t.Fatalf("view = %+v", v)
	}
	if !slices.Contains(v.Issues[1], clientroute.Issue{Client: clientroute.Happ, Skip: true, Reason: "port"}) || len(v.Issues[0]) != 0 {
		t.Fatalf("issues = %+v", v.Issues)
	}
	if !v.Geo.Loaded || v.Geo.Release != "r1" || v.Geo.FetchedAt == nil {
		t.Fatalf("geo = %+v", v.Geo)
	}
	got, err := svc.GetClientRouting(ctx)
	if err != nil || len(got.Rules) != 2 || got.Revision != 1 {
		t.Fatalf("get = %+v, %v", got, err)
	}
}

func TestPutClientRoutingInvalidField(t *testing.T) {
	svc := setupService(t)
	_, err := svc.PutClientRouting(context.Background(), []clientroute.Rule{{Name: "a", Action: clientroute.ActionDirect, Network: "tcp,udp", Port: "1"}}, 0)
	mustField(t, err, "rules[0].network")
}

func TestPutClientRoutingUnknownNode(t *testing.T) {
	svc := setupService(t)
	_, err := svc.PutClientRouting(context.Background(), []clientroute.Rule{{Name: "a", Action: clientroute.ActionNode, NodeID: 999999, Domain: []string{"a.ru"}}}, 0)
	mustField(t, err, "rules[0].node_id")
}

func TestPutClientRoutingConflict(t *testing.T) {
	svc := setupService(t)
	ctx := context.Background()
	rules := []clientroute.Rule{{Name: "a", Action: clientroute.ActionBlock, Port: "25"}}
	if _, err := svc.PutClientRouting(ctx, rules, 0); err != nil {
		t.Fatal(err)
	}
	_, err := svc.PutClientRouting(ctx, nil, 0)
	mustConflict(t, err, "revision")
}

func TestPutClientGeoTagsFilters(t *testing.T) {
	svc := setupService(t)
	ctx := context.Background()
	changed, err := svc.PutClientGeoTags(ctx, clientroute.Tags{Release: "r1", Geosite: []string{"youtube", "Bad Tag", "category-ru", "youtube"}, Geoip: []string{"ru"}})
	if err != nil || !changed {
		t.Fatalf("first put: %v %v", changed, err)
	}
	tags, err := svc.ClientGeoTags(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(tags.Geosite, []string{"category-ru", "youtube"}) || time.Since(tags.FetchedAt) > time.Minute {
		t.Fatalf("tags = %+v", tags)
	}
	changed, err = svc.PutClientGeoTags(ctx, clientroute.Tags{Release: "r1", Geosite: []string{"category-ru", "youtube"}, Geoip: []string{"ru"}})
	if err != nil || changed {
		t.Fatalf("same put: changed=%v err=%v", changed, err)
	}
	if _, err := svc.PutClientGeoTags(ctx, clientroute.Tags{Release: "r2", Geosite: []string{"Bad Tag"}, Geoip: []string{"ru"}}); err == nil {
		t.Fatal("empty geosite after filtering must fail")
	}
}

func TestClientGeoTagsNotLoaded(t *testing.T) {
	svc := setupService(t)
	tags, err := svc.ClientGeoTags(context.Background())
	if err != nil || tags != nil {
		t.Fatalf("tags = %+v, %v", tags, err)
	}
}

func TestClientRoutingMissingAfterTagsShrink(t *testing.T) {
	f := newSubFixture(t, nil, nil)
	ctx := context.Background()
	loadTags(t, f.svc, []string{"x", "y"}, []string{"ru"})
	if _, err := f.svc.PutClientRouting(ctx, []clientroute.Rule{
		{Name: "x", Action: clientroute.ActionDirect, Domain: []string{"geosite:x"}},
		{Name: "y", Action: clientroute.ActionDirect, Domain: []string{"geosite:y"}},
	}, 0); err != nil {
		t.Fatal(err)
	}
	loadTags(t, f.svc, []string{"y"}, []string{"ru"})
	v, err := f.svc.GetClientRouting(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(v.Missing[0], []string{"geosite:x"}) || len(v.Missing[1]) != 0 {
		t.Fatalf("missing = %+v", v.Missing)
	}
	feed := f.view(t, "hw-1").ClientRouting
	if feed == nil || len(feed.Rules) != 1 || feed.Rules[0].Name != "y" {
		t.Fatalf("feed = %+v", feed)
	}
	raw, err := json.Marshal(feed)
	if err != nil || strings.Contains(string(raw), `"geo":`) {
		t.Fatalf("legacy feed changed: %s %v", raw, err)
	}
}

func TestClientGeoFeed(t *testing.T) {
	ctx := t.Context()
	f := newSubFixture(t, nil, nil)
	s := f.svc
	loadTags(t, s, []string{"unrequested"}, []string{"ru", "unused"})
	initialGeo(t, s, false)
	v, err := s.PutClientRouting(ctx, []clientroute.Rule{
		{Name: "new", Action: "block", Domain: []string{"example.com", "geosite:google", "geosite:google"}},
		{Name: "ok", Action: "direct", IP: []string{"geoip:ru"}},
		{Name: "off", Action: "block", Disabled: true, IP: []string{"geoip:disabled"}},
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Missing[0]) != 0 || !slices.Contains(v.Issues[0], clientroute.Issue{Client: "itgray", Skip: true, Reason: "srs_missing"}) {
		t.Errorf("ITG Ray compatibility: %+v", v)
	}
	const site = "https://example.org/replacement.dat"
	id := geoReplacement(t, s, "client", "geosite", site)
	if err := s.store.PublishGeo(ctx, id, geoCandidate("a", "domain", false)); err != nil {
		t.Fatal(err)
	}
	if _, err := poolOf(s).Exec(ctx, `UPDATE settings SET client_srs_error='private failure',client_srs_checked_at=now()`); err != nil {
		t.Fatal(err)
	}
	stale, err := s.GetClientRouting(ctx)
	if err != nil || stale.Geo.SRSStatus != "stale" || stale.Geo.FetchedAt == nil || v.Geo.FetchedAt == nil || !stale.Geo.FetchedAt.Equal(*v.Geo.FetchedAt) ||
		!slices.Contains(stale.Issues[1], clientroute.Issue{Client: "itgray", Reason: "srs_stale"}) {
		t.Fatalf("last successful list: %+v %v", stale, err)
	}
	want := []clientroute.Issue{{Client: "itgray", Reason: "srs_source"}, {Client: "itgray", Skip: true, Reason: "srs_missing"}}
	draft, err := s.ClientRoutingIssues(ctx, v.Rules[0])
	if err != nil || !slices.Equal(draft, want) || !slices.Equal(stale.Issues[0], want) || len(stale.Issues[1]) != 1 || len(stale.Issues[2]) != 0 {
		t.Fatalf("custom source: draft=%+v saved=%+v err=%v", draft, stale.Issues, err)
	}
	feed := f.view(t, "hw-1").ClientRouting
	if feed == nil || len(feed.Rules) != 2 || feed.UpdatedAt.Unix() <= v.UpdatedAt.Unix() {
		t.Fatalf("same SHA replacement: %+v", feed)
	}
	raw, err := json.Marshal(feed)
	if err != nil {
		t.Fatal(err)
	}
	for _, excluded := range []string{"unrequested", "unused", "disabled", "private failure", "categories", "sha256", "catalog"} {
		if strings.Contains(string(raw), excluded) {
			t.Errorf("unexpected %s in %s", excluded, raw)
		}
	}
	for _, want := range []string{`"geo":{`, `"geoip_url":"` + clientroute.GeoipURL + `"`, `"geosite_url":"` + site + `"`, `"missing_srs":["geosite:google"]`, `"srs_status":"stale"`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("missing %s in %s", want, raw)
		}
	}
	loadTags(t, s, []string{"google"}, []string{"ru"})
	next := f.view(t, "hw-1").ClientRouting
	if next == nil || next.UpdatedAt.Unix() <= feed.UpdatedAt.Unix() || next.Geo.SRSStatus != "loaded" || len(next.Geo.MissingSRS) != 0 {
		t.Fatalf("recovered feed: %+v", next)
	}
}

func TestClientGeoNoSRS(t *testing.T) {
	s := setupService(t)
	initialGeo(t, s, false)
	if _, err := poolOf(s).Exec(t.Context(), `UPDATE settings SET client_srs_error='first failure',client_srs_checked_at=now()`); err != nil {
		t.Fatal(err)
	}
	v, err := s.PutClientRouting(t.Context(), []clientroute.Rule{{Name: "geo", Action: "direct", IP: []string{"geoip:ru"}}}, 0)
	if err != nil || !slices.Contains(v.Issues[0], clientroute.Issue{Client: "itgray", Reason: "srs_unavailable"}) {
		t.Fatalf("unverified: %+v %v", v, err)
	}
	feed, err := s.clientRoutingFeed(t.Context())
	if err != nil || feed == nil || len(feed.Rules) != 1 || feed.Geo.SRSStatus != "unavailable" || len(feed.Geo.MissingSRS) != 0 {
		t.Fatalf("unverified feed: %+v %v", feed, err)
	}
}

func TestClientGeoDraftIssues(t *testing.T) {
	s := setupService(t)
	ctx := t.Context()
	initialGeo(t, s, false)
	loadTags(t, s, []string{"other"}, []string{"ru"})
	r := clientroute.Rule{Name: "draft", Action: "block", Domain: []string{"GEOSITE:GOOGLE", "FULL:x.ru"}}
	issues, err := s.ClientRoutingIssues(ctx, r)
	if err != nil || !slices.Contains(issues, clientroute.Issue{Client: "itgray", Reason: "srs_missing", Skip: true}) ||
		!slices.Contains(issues, clientroute.Issue{Client: "incy", Reason: "full", Skip: true}) {
		t.Fatalf("draft issues: %+v %v", issues, err)
	}
	v, err := s.PutClientRouting(ctx, []clientroute.Rule{r}, 0)
	if err != nil || !slices.Equal(v.Issues[0], issues) || v.Revision != 1 {
		t.Fatalf("saved: %+v %v", v, err)
	}
}

func TestSubscriptionClientRoutingFeed(t *testing.T) {
	f := newSubFixture(t, nil, nil)
	ctx := context.Background()
	n := f.node(t, "berlin", &f.group.ID, true, "main")
	if _, err := f.svc.PutClientRouting(ctx, []clientroute.Rule{{Name: "ai", Action: clientroute.ActionNode, NodeID: n.ID, Domain: []string{"openai.com"}}}, 0); err != nil {
		t.Fatal(err)
	}
	v := f.view(t, "hw-1")
	if v.ClientRouting == nil || len(v.ClientRouting.Rules) != 1 || v.ClientRouting.UpdatedAt.IsZero() || v.ClientRouting.Rules[0].NodeID != n.ID {
		t.Fatalf("feed = %+v", v.ClientRouting)
	}
	if len(v.Connections) == 0 || v.Connections[0].NodeID != n.ID {
		t.Fatalf("connections = %+v", v.Connections)
	}
}

func TestSubscriptionClientRoutingOnExpired(t *testing.T) {
	svc := setupService(t)
	ctx := context.Background()
	if _, err := svc.PutClientRouting(ctx, []clientroute.Rule{{Name: "a", Action: clientroute.ActionBlock, Port: "25"}}, 0); err != nil {
		t.Fatal(err)
	}
	u, _, err := svc.RegisterUser(ctx, 901)
	if err != nil {
		t.Fatal(err)
	}
	v, err := svc.Subscription(ctx, SubscriptionRequest{SubToken: u.SubToken, UserAgent: "Happ/1"})
	if err != nil {
		t.Fatal(err)
	}
	if v.Status != StatusExpired || v.ClientRouting == nil || len(v.ClientRouting.Rules) != 1 {
		t.Fatalf("view = %+v", v)
	}
}

func TestSubscriptionNoClientRouting(t *testing.T) {
	f := newSubFixture(t, nil, nil)
	raw, err := json.Marshal(f.view(t, "hw-1"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "client_routing") {
		t.Fatalf("empty set must not be sent: %s", raw)
	}
}

func TestClientRoutingFeedBumpsWhenCategoryDisappears(t *testing.T) {
	f := newSubFixture(t, nil, nil)
	ctx := context.Background()
	loadTags(t, f.svc, []string{"x", "y"}, []string{"ru"})
	if _, err := f.svc.PutClientRouting(ctx, []clientroute.Rule{
		{Name: "x", Action: clientroute.ActionDirect, Domain: []string{"geosite:x"}},
		{Name: "y", Action: clientroute.ActionDirect, Domain: []string{"geosite:y"}},
	}, 0); err != nil {
		t.Fatal(err)
	}
	before := f.view(t, "hw-1").ClientRouting.UpdatedAt
	time.Sleep(1100 * time.Millisecond)
	if _, err := f.svc.PutClientGeoTags(ctx, clientroute.Tags{Release: "r2", Geosite: []string{"x", "y", "z"}, Geoip: []string{"ru"}}); err != nil {
		t.Fatal(err)
	}
	if got := f.view(t, "hw-1").ClientRouting.UpdatedAt; !got.Equal(before) {
		t.Fatalf("a list change that drops nothing must not bump: %v -> %v", before, got)
	}
	if _, err := f.svc.PutClientGeoTags(ctx, clientroute.Tags{Release: "r3", Geosite: []string{"y"}, Geoip: []string{"ru"}}); err != nil {
		t.Fatal(err)
	}
	after := f.view(t, "hw-1").ClientRouting.UpdatedAt
	if after.Unix() <= before.Unix() {
		t.Fatalf("dropping a rule must bump updated_at past %v, got %v", before, after)
	}
	if _, err := f.svc.PutClientGeoTags(ctx, clientroute.Tags{Release: "r4", Geosite: []string{"y"}, Geoip: []string{"ru"}}); err != nil {
		t.Fatal(err)
	}
	if again := f.view(t, "hw-1").ClientRouting.UpdatedAt; !again.Equal(after) {
		t.Fatalf("a new release with the same lists must not bump again: %v -> %v", after, again)
	}
}

func TestClientRoutingIssuesSimpleXrayLimits(t *testing.T) {
	svc := setupService(t)
	ctx := context.Background()
	var nodes []int64
	for i := range 34 {
		n, _ := realityNode(t, svc, fmt.Sprintf("lim-%02d", i))
		nodes = append(nodes, n.ID)
	}
	var rules []clientroute.Rule
	for _, id := range nodes {
		rules = append(rules, clientroute.Rule{Name: "n", Action: clientroute.ActionNode, NodeID: id, Domain: []string{"a.ru"}})
	}
	v, err := svc.PutClientRouting(ctx, rules, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(v.Issues[33], clientroute.Issue{Client: clientroute.SimpleXray, Skip: true, Reason: "limits"}) || slices.Contains(v.Issues[0], clientroute.Issue{Client: clientroute.SimpleXray, Skip: true, Reason: "limits"}) {
		t.Fatalf("issues = %+v / %+v", v.Issues[0], v.Issues[33])
	}
}
