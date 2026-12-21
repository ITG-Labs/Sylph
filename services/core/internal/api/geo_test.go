package api

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/ITG-Labs/sylph/pkg/geodb"
	"github.com/ITG-Labs/sylph/pkg/mtls"
	"github.com/ITG-Labs/sylph/pkg/noderoute"
	"github.com/ITG-Labs/sylph/services/core/internal/store"
)

const geoBase = "/v1/admin/geo-sources"

func TestProfileGeoHeadroom(t *testing.T) {
	ctx := t.Context()
	env, _, _ := geoSyncEnv(t, true)
	e := &adminEnv{env, env.client(t, "panel", mtls.RolePanel)}
	st := store.NewStore(e.pool)
	doc := profileDoc()
	rules := make([]noderoute.Rule, 200)
	for i := range rules {
		rules[i] = noderoute.Rule{To: "block", IP: []string{"geoip:ru"}, Name: strings.Repeat("a", 26), Domain: []string{"keyword:" + strings.Repeat("x", 232)}}
	}
	doc["rules"] = rules
	body := map[string]any{"name": "large", "doc": doc}
	raw, _ := json.Marshal(body)
	if len(raw) < 63<<10 || len(raw) > 64<<10 {
		t.Fatalf("fixture size: %d", len(raw))
	}
	const path = "/v1/admin/profiles"
	r := e.call(t, "POST", path, body)
	mustStatus(t, r, 200)
	var p profileResp
	r.decode(t, &p)
	var id int64
	if err := e.pool.QueryRow(ctx, `SELECT id FROM geo_sources WHERE scope='server' AND name='geoip'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := st.QueueGeo(ctx, store.GeoJobInput{SourceID: id, ExpectedRevision: 2, Operation: "refresh"}); err != nil {
		t.Fatal(err)
	}
	j, err := st.ClaimGeo(ctx)
	if err != nil || j == nil {
		t.Fatalf("claim: %v %v", j, err)
	}
	if err := st.PublishGeo(ctx, j.ID, geodb.Snapshot{SHA256: strings.Repeat("c", 64), Size: 100, Catalog: geodb.Catalog{Kind: "ip", Categories: map[string]geodb.Category{"de": {Count: 1}}}}); err != nil {
		t.Fatal(err)
	}
	url := fmt.Sprintf("%s/%d", path, p.ID)
	e.call(t, "GET", url, nil).decode(t, &p)
	got := p.Doc["rules"].([]any)
	for _, v := range got {
		if v.(map[string]any)["disabled_reason"] != "missing_geo" {
			t.Fatal("missing automatic state")
		}
	}
	first := got[0].(map[string]any)
	first["ip"] = []string{"geoip:de"}
	delete(first, "disabled")
	delete(first, "disabled_reason")
	put := map[string]any{"name": p.Name, "doc": p.Doc, "revision": p.Revision}
	raw, _ = json.Marshal(put)
	if len(raw) <= 64<<10 {
		t.Fatalf("repair size: %d", len(raw))
	}
	r = e.call(t, "PUT", url, put)
	mustStatus(t, r, 200)
	r.decode(t, &p)
	got = p.Doc["rules"].([]any)
	if len(got) != 200 || got[0].(map[string]any)["disabled"] != nil || got[199].(map[string]any)["disabled"] != true {
		t.Fatal("wrong state after repair")
	}
	put["revision"] = p.Revision
	for i := range rules {
		rules[i].Name += strings.Repeat("x", 10)
	}
	body["name"] = "too big"
	mustField(t, e.call(t, "POST", path, body), 400, "bad_request", "doc")
	put["doc"] = doc
	mustField(t, e.call(t, "PUT", url, put), 400, "bad_request", "doc")
	mustStatus(t, e.call(t, "PUT", url, strings.Repeat(" ", (80<<10)+1)), 413)
}

func TestNoGeoCron(t *testing.T) {
	e := newAPIEnv(t)
	c := e.client(t, "cron", mtls.RoleCron)
	mustStatus(t, adminCall(t, c, "POST", e.ts.URL+"/v1/maintenance/geo-tags", `{"geosite":["foo"],"geoip":["ru"]}`), 404)
}

func TestGeoAdminAPI(t *testing.T) {
	ctx := t.Context()
	env, n, shas := geoSyncEnv(t, true)
	e := &adminEnv{env, env.client(t, "panel", mtls.RolePanel)}
	st := store.NewStore(e.pool)
	cron := e.client(t, "cron", mtls.RoleCron)
	mustStatus(t, adminCall(t, cron, "GET", e.ts.URL+geoBase+"?scope=server", nil), 403)
	mustStatus(t, e.call(t, "GET", geoBase+"?scope=other", nil), 400)
	mustStatus(t, e.call(t, "POST", geoBase+"/refresh", nil), 405)
	for _, scope := range []string{"client", "server"} {
		r := e.call(t, "GET", geoBase+"?scope="+scope, nil)
		mustStatus(t, r, 200)
		var list struct {
			Ready   bool
			Sources []store.GeoSource
		}
		r.decode(t, &list)
		if !list.Ready || len(list.Sources) != 2 || !strings.Contains(string(r.body), `"problems":[]`) {
			t.Fatal(string(r.body))
		}
		for _, src := range list.Sources {
			path := fmt.Sprintf("%s/%d", geoBase, src.ID)
			mustField(t, e.call(t, "DELETE", path+"?revision=2", nil), 409, "conflict", "name")
			r = e.call(t, "GET", path, nil)
			mustStatus(t, r, 200)
			if !strings.Contains(string(r.body), shas[scope+"/"+src.Name]) || !strings.Contains(string(r.body), `"protected":true`) {
				t.Fatal(string(r.body))
			}
			hasNode := strings.Contains(string(r.body), fmt.Sprintf(`"node_id":%d`, n.ID))
			if hasNode != (scope == "server" && src.Name == "geoip") {
				t.Fatal(string(r.body))
			}
			if _, err := e.pool.Exec(ctx, `UPDATE geo_snapshots SET catalog=jsonb_set(catalog,'{categories}', '{"ru":{"count":2},"x!y":{"count":1},"!neg":{"count":1},"x@ads":{"count":1},"bad code":{"count":1}}') WHERE id=$1`, src.ActiveID); err != nil {
				t.Fatal(err)
			}
			r = e.call(t, "GET", path+"/categories", nil)
			mustStatus(t, r, 200)
			want := `{"revision":2,"categories":[{"code":"ru","count":2}]}`
			if scope == "server" {
				want = `{"revision":2,"categories":[{"code":"ru","count":2},{"code":"x!y","count":1}]}`
			}
			if strings.TrimSpace(string(r.body)) != want {
				t.Fatal(string(r.body))
			}
		}
	}
	mustField(t, e.call(t, "POST", geoBase, `{"name":"new","kind":"ip","url":"https://me:password@example.org/a"}`), 400, "bad_request", "url")
	mustStatus(t, e.call(t, "POST", geoBase, `{"scope":"client","name":"new","kind":"ip","url":"https://example.org/a"}`), 400)
	r := e.call(t, "POST", geoBase, `{"scope":"server","name":"custom","label":"Custom","kind":"domain","url":"https://example.org/a"}`)
	mustStatus(t, r, 202)
	var accepted struct {
		ID    int64
		JobID int64 `json:"job_id"`
	}
	r.decode(t, &accepted)
	path := fmt.Sprintf("%s/%d", geoBase, accepted.ID)
	mustStatus(t, e.call(t, "PATCH", path, `{"label":"x"}`), 400)
	mustStatus(t, e.call(t, "POST", path+"/refresh", `{"revision":1}`), 409)
	mustStatus(t, e.call(t, "DELETE", path+"?revision=1", nil), 409)
	j, err := st.ClaimGeo(ctx)
	if err != nil || j == nil || j.ID != accepted.JobID || j.SourceID != accepted.ID {
		t.Fatalf("claim %v %v", j, err)
	}
	if err := st.FailGeo(ctx, j.ID, "invalid file"); err != nil {
		t.Fatal(err)
	}
	mustStatus(t, e.call(t, "POST", path+"/refresh", `{"revision":1}`), 202)
	j, err = st.ClaimGeo(ctx)
	if err != nil || j == nil || j.Operation != "refresh" {
		t.Fatalf("retry %v %v", j, err)
	}
	if err := st.PublishGeo(ctx, j.ID, geodb.Snapshot{SHA256: strings.Repeat("c", 64), Size: 100, Catalog: geodb.Catalog{Kind: "domain", Categories: map[string]geodb.Category{"foo": {Count: 1}}}}); err != nil {
		t.Fatal(err)
	}
	mustField(t, e.call(t, "PATCH", path, `{"revision":1,"label":"x"}`), 409, "conflict", "revision")
	mustStatus(t, e.call(t, "PATCH", path, `{"revision":2,"label":"Updated"}`), 200)
	if j, err := st.ClaimGeo(ctx); j != nil || err != nil {
		t.Fatalf("unexpected job %v %v", j, err)
	}
	r = e.call(t, "GET", geoBase, nil)
	var legacy []store.GeoSource
	r.decode(t, &legacy)
	if len(legacy) != 1 || legacy[0].Label != "Updated" || legacy[0].Revision != 3 {
		t.Fatal(string(r.body))
	}
	mustStatus(t, e.call(t, "DELETE", path, nil), 400)
	mustStatus(t, e.call(t, "DELETE", path+"?revision=2", nil), 409)
	doc := profileDoc()
	doc["rules"] = []any{map[string]any{"to": "block", "domain": []string{"custom:foo"}, "disabled": true}}
	r = e.call(t, "POST", "/v1/admin/profiles", map[string]any{"name": "ref", "doc": doc})
	mustStatus(t, r, 200)
	var p profileResp
	r.decode(t, &p)
	mustField(t, e.call(t, "DELETE", path+"?revision=3", nil), 409, "conflict", "name")
	r = e.call(t, "GET", path, nil)
	if !strings.Contains(string(r.body), `"profile_name":"ref"`) || !strings.Contains(string(r.body), `"disabled":true`) {
		t.Fatal(string(r.body))
	}
	mustStatus(t, e.call(t, "DELETE", fmt.Sprintf("/v1/admin/profiles/%d", p.ID), nil), 200)
	mustStatus(t, e.call(t, "DELETE", path+"?revision=3", nil), 200)
	mustStatus(t, e.call(t, "GET", path, nil), 404)
	if got := auditList(t, e, "?entity=geo_source"); len(got) != 4 || strings.Contains(fmt.Sprint(got), "example.org") || got[3].Details["name"] != "custom" {
		t.Fatalf("audit: %v", got)
	}
}

func TestGeoAdminPublication(t *testing.T) {
	ctx := t.Context()
	env, _, _ := geoSyncEnv(t, true)
	e := &adminEnv{env, env.client(t, "panel", mtls.RolePanel)}
	st := store.NewStore(e.pool)
	var id int64
	if err := e.pool.QueryRow(ctx, `SELECT id FROM geo_sources WHERE scope='server' AND name='geoip'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("%s/%d", geoBase, id)
	r := e.call(t, "GET", "/v1/admin/profiles", nil)
	var before []profileResp
	r.decode(t, &before)
	if len(before) != 1 {
		t.Fatal(string(r.body))
	}
	for _, fail := range []bool{true, false} {
		mustStatus(t, e.call(t, "PATCH", path, `{"revision":2,"url":"https://example.org/candidate","sha256_url":""}`), 202)
		j, err := st.ClaimGeo(ctx)
		if err != nil || j == nil || j.SourceID != id || j.URL != "https://example.org/candidate" || j.SHA256URL != "" {
			t.Fatalf("claim %v %v", j, err)
		}
		if fail {
			if err := st.FailGeo(ctx, j.ID, "validation failed"); err != nil {
				t.Fatal(err)
			}
			r = e.call(t, "GET", path, nil)
			if !strings.Contains(string(r.body), `"candidate_url":"https://example.org/candidate"`) || !strings.Contains(string(r.body), `"url":"https://github.com/`) || !strings.Contains(string(r.body), `"state":"failed"`) {
				t.Fatal(string(r.body))
			}
			continue
		}
		if err := st.PublishGeo(ctx, j.ID, geodb.Snapshot{SHA256: strings.Repeat("c", 64), Size: 100, Catalog: geodb.Catalog{Kind: "ip", Categories: map[string]geodb.Category{"de": {Count: 1}}}}); err != nil {
			t.Fatal(err)
		}
	}
	r = e.call(t, "GET", geoBase+"?scope=server", nil)
	var list struct {
		Problems []struct {
			ProfileID int64 `json:"profile_id"`
			RuleIndex int   `json:"rule_index"`
			Missing   []string
		}
	}
	r.decode(t, &list)
	if len(list.Problems) != 1 || list.Problems[0].ProfileID != before[0].ID || list.Problems[0].RuleIndex != 0 || len(list.Problems[0].Missing) != 1 || list.Problems[0].Missing[0] != "geoip:!ru" {
		t.Fatal(string(r.body))
	}
	mustField(t, e.call(t, "PUT", fmt.Sprintf("/v1/admin/profiles/%d", before[0].ID), map[string]any{"revision": before[0].Revision, "name": before[0].Name, "doc": before[0].Doc}), 409, "conflict", "revision")
}

func TestGeoPendingAdmin(t *testing.T) {
	env, n, _ := geoSyncEnv(t, false)
	e := &adminEnv{env, env.client(t, "panel", mtls.RolePanel)}
	r := e.call(t, "GET", geoBase+"?scope=server", nil)
	if !strings.Contains(string(r.body), `"ready":false`) || !strings.Contains(string(r.body), fmt.Sprintf(`"incompatible_nodes":[{"node_id":%d`, n.ID)) {
		t.Fatal(string(r.body))
	}
	mustStatus(t, e.call(t, "POST", geoBase, `{"name":"new","kind":"ip","url":"https://example.org/a"}`), 409)
	var id int64
	if err := e.pool.QueryRow(t.Context(), `SELECT id FROM geo_sources WHERE scope='server' AND name='geoip'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("%s/%d", geoBase, id)
	mustStatus(t, e.call(t, "PATCH", path, `{"revision":2,"label":"x"}`), 409)
	mustStatus(t, e.call(t, "PATCH", path, `{"revision":2,"url":"https://example.org/new","sha256_url":""}`), 202)
	r = e.call(t, "GET", path, nil)
	if !strings.Contains(string(r.body), `"candidate_url":"https://example.org/new"`) || !strings.Contains(string(r.body), `"state":"queued"`) || !strings.Contains(string(r.body), `"url":"https://github.com/`) {
		t.Fatal(string(r.body))
	}
	node := fmt.Sprintf("/v1/admin/nodes/%d", n.ID)
	mustStatus(t, e.call(t, "PATCH", node, `{"profile_id":null}`), 409)
	mustStatus(t, e.call(t, "PATCH", node, `{"profile_id":null,"confirm_unassign":true}`), 200)
}

func TestGeoDraftIssues(t *testing.T) {
	env, _, _ := geoSyncEnv(t, true)
	e := &adminEnv{env, env.client(t, "panel", mtls.RolePanel)}
	if _, err := e.pool.Exec(t.Context(), `UPDATE geo_snapshots SET url='https://example.org/new'`); err != nil {
		t.Fatal(err)
	}
	r := e.call(t, "POST", "/v1/admin/client-routing/issues", `{"rule":{"name":"draft","action":"block","ip":["geoip:ru"]}}`)
	mustStatus(t, r, 200)
	if !strings.Contains(string(r.body), "srs_source") || !strings.Contains(string(r.body), "srs_unavailable") {
		t.Fatal(string(r.body))
	}
	mustField(t, e.call(t, "POST", "/v1/admin/client-routing/issues", `{"rule":{"name":"draft","action":"block","ip":["geoip:other"]}}`), 400, "bad_request", "rules[0].ip")
	r = e.call(t, "GET", "/v1/admin/client-routing", nil)
	if !strings.Contains(string(r.body), `"revision":0`) {
		t.Fatal(string(r.body))
	}
	if got := auditList(t, e, ""); len(got) != 0 {
		t.Fatalf("draft persisted %v", got)
	}
}
