package api

import (
	"context"
	"net/http"
	"slices"
	"testing"

	"github.com/ITG-Labs/sylph/pkg/clientroute"
)

func TestClientDraftCompatibility(t *testing.T) {
	e := newAdminEnv(t)
	const path = "/v1/admin/client-routing/issues"
	if _, err := e.svc.PutClientGeoTags(t.Context(), clientroute.Tags{Geosite: []string{"google"}, Geoip: []string{"ru"}}); err != nil {
		t.Fatal(err)
	}
	rules := make([]clientroute.Rule, 33)
	for i := range rules {
		rules[i] = clientroute.Rule{Name: "node", Action: "node", NodeID: int64(i + 1), Domain: []string{"a.ru", "full:b.ru"}}
	}
	check := func(want int) {
		t.Helper()
		r := e.call(t, "POST", path, map[string]any{"rules": rules})
		mustStatus(t, r, 200)
		var got [][]clientroute.Issue
		r.decode(t, &got)
		if len(got) != len(rules) {
			t.Fatal(string(r.body))
		}
		for i, list := range got {
			limits := slices.Contains(list, clientroute.Issue{Client: clientroute.SimpleXray, Reason: "limits", Skip: true})
			if limits != (i == want) || rules[i].Disabled && len(list) != 0 || !rules[i].Disabled && !slices.Contains(list, clientroute.Issue{Client: clientroute.Incy, Reason: "full", Skip: true}) {
				t.Fatalf("row %d: %+v", i, list)
			}
		}
	}
	check(32)
	rules[0].Disabled = true
	check(-1)
	rules[1].Domain = append(rules[1].Domain, "geosite:google")
	check(32)
	rules[0], rules[32] = rules[32], rules[0]
	check(31)
	rules[4].Domain = []string{"geosite:missing"}
	mustField(t, e.call(t, "POST", path, map[string]any{"rules": rules}), 400, "bad_request", "rules[4].domain")
	mustStatus(t, e.call(t, "POST", path, map[string]any{"rules": []clientroute.Rule{}, "rule": rules[0]}), 400)
}

func TestAdminClientRouting(t *testing.T) {
	e := newAdminEnv(t)
	r := e.call(t, http.MethodGet, "/v1/admin/client-routing", nil)
	mustStatus(t, r, http.StatusOK)
	var v struct {
		Rules    []clientroute.Rule `json:"rules"`
		Revision int64              `json:"revision"`
		Geo      struct {
			Loaded bool `json:"loaded"`
		} `json:"geo"`
		Issues [][]clientroute.Issue `json:"issues"`
	}
	r.decode(t, &v)
	if len(v.Rules) != 0 || v.Revision != 0 || v.Geo.Loaded {
		t.Fatalf("empty = %s", r.body)
	}
	mustField(t, e.call(t, http.MethodPut, "/v1/admin/client-routing", map[string]any{"rules": []any{map[string]any{"name": "a", "action": "direct", "domain": []string{"geosite:category-ru"}}}, "revision": 0}), http.StatusBadRequest, "bad_request", "rules[0].domain")
	if _, err := e.svc.PutClientGeoTags(context.Background(), clientroute.Tags{Release: "r1", Geosite: []string{"category-ru"}, Geoip: []string{"ru"}}); err != nil {
		t.Fatal(err)
	}
	body := map[string]any{"rules": []any{
		map[string]any{"name": "ru", "action": "direct", "domain": []string{"geosite:category-ru"}},
		map[string]any{"name": "smtp", "action": "block", "port": "25"},
	}, "revision": 0}
	r = e.call(t, http.MethodPut, "/v1/admin/client-routing", body)
	mustStatus(t, r, http.StatusOK)
	r.decode(t, &v)
	if v.Revision != 1 || len(v.Rules) != 2 || !v.Geo.Loaded || len(v.Issues[1]) != 3 {
		t.Fatalf("saved = %s", r.body)
	}
	mustField(t, e.call(t, http.MethodPut, "/v1/admin/client-routing", body), http.StatusConflict, "conflict", "revision")
	mustField(t, e.call(t, http.MethodPut, "/v1/admin/client-routing", map[string]any{"rules": "nope", "revision": 1}), http.StatusBadRequest, "bad_request", "")
	r = e.call(t, http.MethodGet, "/v1/admin/client-routing/geo-tags", nil)
	mustStatus(t, r, http.StatusOK)
	var tags clientroute.Tags
	r.decode(t, &tags)
	if tags.Release != "r1" || len(tags.Geosite) != 1 {
		t.Fatalf("tags = %s", r.body)
	}
}

func TestAdminClientGeoTagsNotLoaded(t *testing.T) {
	e := newAdminEnv(t)
	r := e.call(t, http.MethodGet, "/v1/admin/client-routing/geo-tags", nil)
	mustStatus(t, r, http.StatusOK)
	if string(r.body) != "{\"release\":\"\",\"geosite\":[],\"geoip\":[],\"fetched_at\":\"0001-01-01T00:00:00Z\",\"changed_at\":\"0001-01-01T00:00:00Z\"}\n" {
		t.Fatalf("body = %s", r.body)
	}
}
