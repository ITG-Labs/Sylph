package api

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ITG-Labs/sylph/pkg/geodb"
	"github.com/ITG-Labs/sylph/pkg/mtls"
	"github.com/ITG-Labs/sylph/pkg/noderoute"
	"github.com/ITG-Labs/sylph/services/core/internal/model"
	"github.com/ITG-Labs/sylph/services/core/internal/service"
	"github.com/ITG-Labs/sylph/services/core/internal/store"
)

func geoSyncEnv(t *testing.T, capable bool) (*apiEnv, *model.Node, map[string]string) {
	t.Helper()
	ctx := t.Context()
	e := newAPIEnv(t)
	st := store.NewStore(e.pool)
	dir := t.TempDir()
	e.svc.SetGeoDir(dir)
	doc := profileDoc()
	doc["rules"] = []noderoute.Rule{
		{IP: []string{"geoip:!ru"}, To: "direct"},
		{Domain: []string{"geosite:!ru", "example.com"}, To: "direct"},
		{Domain: []string{"geosite:ru"}, To: "block", Disabled: true},
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	p, err := st.CreateProfile(ctx, "entry", raw)
	if err != nil {
		t.Fatal(err)
	}
	a := &model.Node{CertCN: "node-a", Name: "A"}
	for _, n := range []*model.Node{a, {CertCN: "node-b", Name: "B"}} {
		if err := e.svc.UpsertNode(ctx, n); err != nil {
			t.Fatal(err)
		}
		if err := st.TouchNodeSync(ctx, n.ID, store.AgentCaps{GeoV2: capable}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.pool.Exec(ctx, `UPDATE nodes SET profile_id=$2 WHERE id=$1`, a.ID, p.ID); err != nil {
		t.Fatal(err)
	}
	e.svc.EnableManagedGeo()
	shas := map[string]string{}
	for range 4 {
		j, err := st.ClaimGeo(ctx)
		if err != nil || j == nil {
			t.Fatalf("claim: %v %v", j, err)
		}
		key := j.Scope + "/" + j.Name
		data := []byte(key + "\x00\xff")
		sha := fmt.Sprintf("%x", sha256.Sum256(data))
		shas[key] = sha
		if err := os.WriteFile(filepath.Join(dir, sha+".dat"), data, 0600); err != nil {
			t.Fatal(err)
		}
		snap := geodb.Snapshot{SHA256: sha, Size: int64(len(data)), Catalog: geodb.Catalog{Kind: j.Kind, Categories: map[string]geodb.Category{"ru": {Count: 1}}}}
		if err := st.PublishGeo(ctx, j.ID, snap); err != nil {
			t.Fatal(err)
		}
	}
	a, err = e.svc.GetNodeByCN(ctx, a.CertCN)
	if err != nil {
		t.Fatal(err)
	}
	return e, a, shas
}

func TestGeoSyncAccess(t *testing.T) {
	e, a, shas := geoSyncEnv(t, true)
	client := e.client(t, a.CertCN, mtls.RoleNode)
	base := e.ts.URL + "/v1/sync/geo/"
	sha := shas["server/geoip"]
	resp, err := client.Get(base + sha)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	want := "server/geoip\x00\xff"
	if err != nil || resp.StatusCode != 200 || resp.ContentLength != int64(len(want)) || string(got) != want {
		t.Fatalf("download: %d length=%d data=%q err=%v", resp.StatusCode, resp.ContentLength, got, err)
	}
	deny := func(c *http.Client, hash string) {
		t.Helper()
		if status, data := do(t, c, "GET", base+hash, "", nil); status != 403 && status != 404 {
			t.Fatalf("unauthorized %q: %d %q", hash, status, data)
		}
	}
	deny(e.client(t, a.CertCN, mtls.RolePanel), sha)
	deny(e.client(t, "node-b", mtls.RoleNode), sha)
	deny(e.client(t, "unknown", mtls.RoleNode), sha)
	for _, hash := range []string{shas["server/geosite"], shas["client/geoip"], sha[1:], strings.Repeat("x", 64), strings.ToUpper(sha), "..%2F" + sha} {
		deny(client, hash)
	}
	doc := profileDoc()
	doc["rules"] = []noderoute.Rule{{Domain: []string{"geosite:ru"}, To: "direct"}}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	p, err := e.svc.CreateProfile(t.Context(), "replacement", raw)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.UpdateNode(t.Context(), a.ID, service.NodePatch{ProfileID: service.Optional[int64]{Set: true, Value: &p.ID}}); err != nil {
		t.Fatal(err)
	}
	deny(client, sha)
	sha = shas["server/geosite"]
	if status, data := do(t, client, "GET", base+sha, "", nil); status != 200 || string(data) != "server/geosite\x00\xff" {
		t.Fatalf("new assignment: %d %q", status, data)
	}
	if _, err := e.svc.UpdateNode(t.Context(), a.ID, service.NodePatch{ProfileID: service.Optional[int64]{Set: true}}); err != nil {
		t.Fatal(err)
	}
	deny(client, sha)
}

func TestGeoCapabilities(t *testing.T) {
	e, a, shas := geoSyncEnv(t, false)
	ctx := t.Context()
	c := e.client(t, a.CertCN, mtls.RoleNode)
	url := e.ts.URL + "/v1/sync/users"
	sync := func(version int64, capable bool, want int) string {
		t.Helper()
		status, raw := do(t, c, "POST", url, fmt.Sprintf(`{"known_version":%d,"geo_v2":%t}`, version, capable), nil)
		if status != want {
			t.Fatalf("sync: %d %s", status, raw)
		}
		return string(raw)
	}
	var legacy struct {
		Geo struct{ Version int }
	}
	if raw := sync(-1, false, 200); json.Unmarshal([]byte(raw), &legacy) != nil || legacy.Geo.Version != 0 || strings.Contains(raw, shas["server/geoip"]) {
		t.Fatalf("managed before readiness: %s", raw)
	}
	full := func(version int64) int64 {
		t.Helper()
		raw := sync(version, true, 200)
		var got struct {
			Version int64
			Users   []any
			Geo     struct {
				Version int
				Sources []map[string]any
			}
		}
		if err := json.Unmarshal([]byte(raw), &got); err != nil || got.Users == nil || got.Geo.Version != 2 || len(got.Geo.Sources) != 1 {
			t.Fatalf("full sync: %s %v", raw, err)
		}
		src := got.Geo.Sources[0]
		if len(src) != 4 || src["name"] != "geoip" || src["kind"] != "ip" || src["sha256"] != shas["server/geoip"] || src["size"] != float64(14) || strings.Contains(raw, "runetfreedom") {
			t.Fatalf("manifest: %s", raw)
		}
		return got.Version
	}
	version := full(a.UsersVersion)
	if version <= a.UsersVersion {
		t.Fatal("activation did not return the new assignment")
	}
	if raw := sync(version, true, 200); strings.Contains(raw, `"geo"`) || strings.Contains(raw, `"users":[]`) {
		t.Fatalf("unchanged sync: %s", raw)
	}
	before, err := e.svc.GetNodeByCN(ctx, a.CertCN)
	if err != nil || before.LastSyncAt == nil {
		t.Fatalf("last successful sync: %+v %v", before, err)
	}
	downgrade := func(known int64) {
		t.Helper()
		if raw := sync(known, false, 409); strings.Contains(raw, `"routing"`) || strings.Contains(raw, `"geo"`) {
			t.Fatalf("downgrade overwrote assignment: %s", raw)
		}
	}
	downgrade(version)
	current, err := e.svc.GetNodeByCN(ctx, a.CertCN)
	if err != nil || current.AgentGeoV2 || current.ProfileID == nil || *current.ProfileID != *a.ProfileID {
		t.Fatalf("downgrade: %+v %v", current, err)
	}
	if current.LastSyncAt == nil || !current.LastSyncAt.Equal(*before.LastSyncAt) {
		t.Fatalf("409 advanced last successful sync: %v -> %v", before.LastSyncAt, current.LastSyncAt)
	}
	downgrade(current.UsersVersion)
	again, err := e.svc.GetNodeByCN(ctx, a.CertCN)
	if err != nil || again.UsersVersion != current.UsersVersion || again.LastSyncAt == nil || !again.LastSyncAt.Equal(*before.LastSyncAt) {
		t.Fatalf("repeat downgrade changed version or sync time: %+v %v", again, err)
	}
	if status, _ := do(t, c, "GET", e.ts.URL+"/v1/sync/geo/"+shas["server/geoip"], "", nil); status != 404 {
		t.Fatalf("downgraded agent download: %d", status)
	}
	upgraded := full(current.UsersVersion)
	if upgraded <= current.UsersVersion {
		t.Fatalf("geo capability change did not invalidate version %d", current.UsersVersion)
	}
	if raw := sync(upgraded, true, 200); strings.Contains(raw, `"geo"`) || strings.Contains(raw, `"users":[]`) {
		t.Fatalf("unchanged sync after upgrade: %s", raw)
	}
	b, err := e.svc.GetNodeByCN(ctx, "node-b")
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.svc.UpdateNode(ctx, b.ID, service.NodePatch{ProfileID: service.Optional[int64]{Set: true, Value: a.ProfileID}})
	var conflict *service.ConflictError
	if !errors.As(err, &conflict) || conflict.Field != "profile_id" {
		t.Fatalf("incompatible assignment: %v", err)
	}
}
