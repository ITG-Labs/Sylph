package agent

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ITG-Labs/sylph/pkg/noderoute"
)

func managedLoop(t *testing.T, data []byte, serve http.HandlerFunc) (*Loop, *fakeCore) {
	t.Helper()
	fc := &fakeCore{syncUsers: users("active"), syncInbounds: mainIn}
	assignGeo(fc, data)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/sync/geo/{sha}", serve)
	mux.Handle("/", fc)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	loop, _ := testLoop(t, newFakeXray(), ts.URL)
	cfg := loop.cfg
	cfg.GeoDir, cfg.GeoStatePath, cfg.XrayGeoPrefix = t.TempDir(), filepath.Join(t.TempDir(), "geo.json"), "sylph"
	loop.node.geo = NewGeoManager(cfg.GeoDir, cfg.GeoStatePath, discardLogger())
	return loop, fc
}

func assignGeo(fc *fakeCore, data []byte) {
	setCore(fc, func(f *fakeCore) {
		f.syncVersion++
		p := geoRoutedProfile()
		p.Rules = []noderoute.Rule{{Domain: []string{"geosite:ru"}, To: "block"}, {Disabled: true, IP: []string{"geoip:!ru"}, To: "block"}}
		f.syncExtra = map[string]any{"routing": p, "geo": &SyncGeo{Version: 2, Sources: []GeoSource{managedSource("geosite", "domain", data)}}}
	})
}

func syncGeoUntil(t *testing.T, loop *Loop, done func(GeoStatus) bool) {
	t.Helper()
	for deadline := time.Now().Add(4 * time.Second); time.Now().Before(deadline); {
		tick(t, loop)
		if done(loop.node.geo.Status()["geosite"]) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("geo status = %+v, config error = %s", loop.node.geo.Status(), loop.node.xrayErr)
}

func TestGeoReuse(t *testing.T) {
	data := siteDat(t, "good.example")
	sha := sumOf(data)
	var requests atomic.Int32
	loop, fc := managedLoop(t, data, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.PathValue("sha") != sha {
			t.Errorf("unexpected SHA: %s", r.URL)
		}
		_, _ = w.Write(data)
	})
	applied := func(s GeoStatus) bool { return s.AppliedSHA256 == sha && s.SHA256 == sha && loop.node.Settled() }
	syncGeoUntil(t, loop, applied)
	assignGeo(fc, data)
	tick(t, loop)
	if !applied(loop.node.geo.Status()["geosite"]) || loop.node.ConfigError() != nil {
		t.Fatal("an unchanged assignment reported a missing geo file")
	}
	if requests.Load() != 1 || loop.node.proc.(*fakeProc).killCount() != 1 {
		t.Fatal("repeated SHA caused download or restart")
	}
	hb, _ := lastHeartbeat(fc)
	st := hb["geo_status"].(map[string]any)["geosite"].(map[string]any)
	if st["applied_sha256"] != sha || st["sha256"] != sha {
		t.Fatalf("heartbeat: %v", st)
	}
	path := filepath.Join(loop.cfg.GeoDir, sha+".dat")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, siteDat(t, "evil.example"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	proc := loop.node.proc.(*fakeProc)
	age := time.Now().Add(-time.Hour)
	if err := os.Chtimes(loop.cfg.XrayConfig, age, age); err != nil {
		t.Fatal(err)
	}
	proc.fx.set(func(f *fakeXray) { f.uptime = time.Minute })
	assignGeo(fc, data)
	syncGeoUntil(t, loop, func(s GeoStatus) bool { return requests.Load() == 2 && applied(s) })
	if got, err := os.ReadFile(path); err != nil || sumOf(got) != sha {
		t.Fatalf("cache not repaired: %v", err)
	}
	if proc.killCount() != 2 {
		t.Fatalf("Xray kept the corrupted database after repair: restarts = %d", proc.killCount())
	}
	tick(t, loop)
	if proc.killCount() != 2 || requests.Load() != 2 {
		t.Fatal("unchanged repaired database triggered another restart or download")
	}
}

func TestGeoReuseSharedSHA(t *testing.T) {
	data := siteDat(t, "good.example")
	var requests atomic.Int32
	loop, fc := managedLoop(t, data, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = w.Write(data)
	})
	setCore(fc, func(f *fakeCore) {
		f.syncExtra["routing"].(*noderoute.Profile).Rules[0].Domain = []string{"geosite:ru", "mirror:ru"}
		geo := f.syncExtra["geo"].(*SyncGeo)
		geo.Sources = append(geo.Sources, managedSource("mirror", "domain", data))
	})
	syncGeoUntil(t, loop, func(s GeoStatus) bool { return s.AppliedSHA256 == sumOf(data) })
	setCore(fc, func(f *fakeCore) {
		f.syncVersion++
		f.syncUsers = users("updated")
	})
	tick(t, loop)
	proc := loop.node.proc.(*fakeProc)
	if !loop.node.Settled() || !proc.fx.hasUser("main", "updated") || proc.killCount() != 1 || requests.Load() != 1 {
		t.Fatal("user update did not reuse the shared file")
	}
	setCore(fc, func(f *fakeCore) {
		f.syncVersion++
		f.syncExtra["routing"].(*noderoute.Profile).Rules[0].Domain[1] = "mirror:ru@missing"
	})
	syncGeoUntil(t, loop, func(s GeoStatus) bool {
		return strings.Contains(loop.node.geo.Status()["mirror"].Error, "ru@missing")
	})
	if proc.killCount() != 1 || requests.Load() != 1 {
		t.Fatal("invalid selector on shared file triggered restart or download")
	}
}

func TestGeoCacheRetainsOnlyNeededSets(t *testing.T) {
	files := map[string][]byte{}
	var versions [][]byte
	for _, name := range []string{"a", "b", "c", "bad", "worse"} {
		data := siteDat(t, name+".example")
		files[sumOf(data)] = data
		versions = append(versions, data)
	}
	loop, fc := managedLoop(t, versions[0], func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(files[r.PathValue("sha")]) })
	dir := loop.cfg.GeoDir
	keep := []string{"legacy.dat", "legacy.dat.previous", strings.Repeat("a", 32) + ".dat", ".geo-local.tmp", "manual.reload", strings.Repeat("b", 64) + ".dat.reload.reload.tmp"}
	orphan := strings.Repeat("f", 64) + ".dat"
	remove := []string{orphan, orphan + ".reload", orphan + ".reload.tmp", ".geo-12345.tmp"}
	for _, name := range append(slices.Clone(keep), remove...) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(name string, want bool) {
		t.Helper()
		if _, err := os.Stat(filepath.Join(dir, name)); want && err != nil || !want && !os.IsNotExist(err) {
			t.Errorf("%s want present=%v: %v", name, want, err)
		}
	}
	for _, data := range versions[:3] {
		assignGeo(fc, data)
		syncGeoUntil(t, loop, func(s GeoStatus) bool { return s.AppliedSHA256 == sumOf(data) })
	}
	for _, name := range keep {
		check(name, true)
	}
	for _, name := range remove {
		check(name, false)
	}
	check(sumOf(versions[0])+".dat", false)
	proc := loop.node.proc.(*fakeProc)
	reloaded := NewNodeConfig(loop.cfg, proc.fx, loop.node.caddy, discardLogger())
	reloaded.proc, reloaded.settle, reloaded.restartWait, reloaded.poll = proc, 0, loop.node.restartWait, loop.node.poll
	if err := reloaded.Load(); err != nil {
		t.Fatal(err)
	}
	loop.node = reloaded
	for _, data := range versions[3:] {
		assignGeo(fc, data)
		proc.broken = func() bool {
			disk, _ := os.ReadFile(loop.cfg.XrayConfig)
			return strings.Contains(string(disk), sumOf(data))
		}
		syncGeoUntil(t, loop, func(s GeoStatus) bool { return s.SHA256 == sumOf(data) && s.Error != "" })
		check(sumOf(versions[1])+".dat", true)
		check(sumOf(versions[2])+".dat", true)
		check(sumOf(data)+".dat", true)
		check(sumOf(data)+".dat.reload", true)
	}
	check(sumOf(versions[3])+".dat", false)
	check(sumOf(versions[3])+".dat.reload", false)
	proc.broken = nil
	setCore(fc, func(f *fakeCore) { f.syncVersion++; f.syncExtra = nil })
	tick(t, loop)
	check(sumOf(versions[2])+".dat", true)
	check(sumOf(versions[1])+".dat", false)
	check(sumOf(versions[4])+".dat", false)
}

func waitGeoDownload(t *testing.T, loop *Loop) {
	t.Helper()
	if loop.geoJob == nil {
		t.Fatal("download did not start")
	}
	select {
	case result := <-loop.geoJob.done:
		if result.err != nil {
			t.Fatal(result.err)
		}
		loop.geoJob.done <- result
	case <-time.After(4 * time.Second):
		t.Fatal("download timeout")
	}
}

func TestGeoCacheCleanupErrorDoesNotBlockDownload(t *testing.T) {
	data := siteDat(t, "good.example")
	loop, _ := managedLoop(t, data, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(data)
	})
	previous := previousPath(loop.cfg.XrayConfig)
	if err := os.Mkdir(previous, 0o700); err != nil {
		t.Fatal(err)
	}
	unknown := loop.node.geo.path(sumOf([]byte("previous")))
	if err := os.WriteFile(unknown, []byte("previous"), 0o644); err != nil {
		t.Fatal(err)
	}
	tick(t, loop)
	waitGeoDownload(t, loop)
	if got, err := os.ReadFile(unknown); err != nil || string(got) != "previous" {
		t.Fatalf("pruned without a readable previous config: %v", err)
	}
	if err := os.Remove(previous); err != nil {
		t.Fatal(err)
	}
	tick(t, loop)
	if loop.node.geo.Status()["geosite"].AppliedSHA256 != sumOf(data) {
		t.Fatal("download was not applied after recovery")
	}
	if _, err := os.Stat(unknown); !os.IsNotExist(err) {
		t.Fatalf("cleanup did not recover: %v", err)
	}
}

func TestGeoCacheContinuousReassignment(t *testing.T) {
	files := map[string][]byte{}
	var versions [][]byte
	for i := range 14 {
		data := siteDat(t, "a"+strconv.Itoa(i)+".example")
		files[sumOf(data)] = data
		versions = append(versions, data)
	}
	previous, working, latest := versions[0], versions[1], versions[13]
	loop, fc := managedLoop(t, previous, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(files[r.PathValue("sha")])
	})
	syncGeoUntil(t, loop, func(s GeoStatus) bool { return s.AppliedSHA256 == sumOf(previous) })
	assignGeo(fc, working)
	syncGeoUntil(t, loop, func(s GeoStatus) bool { return s.AppliedSHA256 == sumOf(working) })
	checkCache := func(markers int, want ...[]byte) {
		t.Helper()
		for pattern, count := range map[string]int{"*.dat": len(want), "*.reload": markers} {
			names, err := filepath.Glob(filepath.Join(loop.cfg.GeoDir, pattern))
			if err != nil || len(names) != count {
				t.Errorf("%s: got %d files, want %d: %v", pattern, len(names), count, err)
			}
		}
		for _, data := range want {
			sha := sumOf(data)
			if got, err := os.ReadFile(loop.node.geo.path(sha)); err != nil || sumOf(got) != sha {
				t.Fatalf("missing or corrupt %s: %v", sha, err)
			}
		}
	}
	for _, data := range versions[2:] {
		assignGeo(fc, data)
		tick(t, loop)
		waitGeoDownload(t, loop)
		checkCache(1, previous, working, data)
		if _, err := os.Stat(loop.node.geo.path(sumOf(data)) + ".reload"); err != nil {
			t.Fatal(err)
		}
		if got := loop.node.geo.Status()["geosite"].AppliedSHA256; got != sumOf(working) {
			t.Fatalf("superseded assignment applied: %s", got)
		}
	}
	proc := loop.node.proc.(*fakeProc)
	offline := NewNodeConfig(loop.cfg, proc.fx, loop.node.caddy, discardLogger())
	offline.proc, offline.settle = proc, 0
	if err := offline.Load(); err != nil {
		t.Fatal(err)
	}
	engine := deadEngine(t, proc.fx, loop.cfg.CachePath)
	if err := engine.LoadState(loop.cfg.CachePath); err != nil {
		t.Fatal(err)
	}
	NewLoop(engine, loop.stats, engine.core, proc.fx, offline, loop.cfg, discardLogger()).ApplyCached(t.Context())
	if !offline.Settled() || offline.geo.Status()["geosite"].AppliedSHA256 != sumOf(working) {
		t.Fatalf("offline recovery: %+v", offline.geo.Status())
	}
	tick(t, loop)
	if !loop.node.Settled() || loop.node.geo.Status()["geosite"].AppliedSHA256 != sumOf(latest) {
		t.Fatalf("latest assignment: %+v", loop.node.geo.Status())
	}
	checkCache(0, working, latest)
	orphan := loop.node.geo.path(sumOf(previous))
	if err := os.WriteFile(orphan, previous, 0o644); err != nil {
		t.Fatal(err)
	}
	tick(t, loop)
	if _, err := os.Stat(orphan); err != nil {
		t.Fatalf("idle sync ran cache cleanup: %v", err)
	}
}

func TestGeoCacheCancellationDuringPublication(t *testing.T) {
	old, next := siteDat(t, "old.example"), siteDat(t, "next.example")
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var stale string
	loop, fc := managedLoop(t, old, func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("sha") == sumOf(old) {
			_, _ = w.Write(old)
			return
		}
		for _, path := range []string{stale, stale + ".reload"} {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Errorf("superseded file still present when replacement started: %s: %v", path, err)
			}
		}
		_, _ = w.Write(next)
	})
	stale = loop.node.geo.path(sumOf(old))
	origSync := fsync
	t.Cleanup(func() { fsync = origSync })
	fsync = func(f *os.File) error {
		if f.Name() == stale+".reload.tmp" {
			close(started)
			select {
			case <-release:
			case <-time.After(4 * time.Second):
				t.Error("sync waited for the canceled transfer")
			}
		}
		return origSync(f)
	}
	tick(t, loop)
	select {
	case <-started:
	case <-time.After(4 * time.Second):
		t.Fatal("publication never started")
	}
	assignGeo(fc, next)
	tick(t, loop)
	if _, err := os.Stat(stale + ".reload.tmp"); err != nil {
		t.Fatalf("cleanup touched a live transfer: %v", err)
	}
	unblock()
	syncGeoUntil(t, loop, func(s GeoStatus) bool { return s.AppliedSHA256 == sumOf(next) })
	if loop.node.proc.(*fakeProc).killCount() != 1 {
		t.Fatal("canceled publication restarted Xray")
	}
}

func TestGeoRepairWhileXrayStarts(t *testing.T) {
	good, corrupt := siteDat(t, "good.example"), siteDat(t, "evil.example")
	loop, _ := managedLoop(t, good, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(good)
	})
	syncGeoUntil(t, loop, func(s GeoStatus) bool { return s.AppliedSHA256 == sumOf(good) })
	loop.node.rejectXray(configHash([]byte("other-config")), "previously rejected candidate")
	proc := loop.node.proc.(*fakeProc)
	g := loop.node.geo
	path := g.path(sumOf(good))
	if err := os.WriteFile(path, corrupt, 0o644); err != nil {
		t.Fatal(err)
	}
	origSync := fsync
	t.Cleanup(func() { fsync = origSync })
	var started time.Time
	fsync = func(f *os.File) error {
		if err := origSync(f); err != nil {
			return err
		}
		if strings.HasPrefix(filepath.Base(f.Name()), ".geo-") {
			data, err := os.ReadFile(path)
			if err != nil || string(data) != string(corrupt) {
				t.Fatalf("expected the old database before publication: %v", err)
			}
			started = time.Now()
			return proc.Terminate(42)
		}
		return nil
	}
	d := loop.node.state.desired()
	staged := newGeoSet(d.Geo, d.Routing)
	g.prepare(t.Context(), loop.core, staged)
	fsync = origSync
	if staged.err != nil || !geoMatches(path, d.Geo.Sources[0]) {
		t.Fatalf("repair failed: %v", staged.err)
	}
	if started.IsZero() || staged.newest.After(started) {
		t.Fatal("Xray did not start between timestamping the replacement and publishing it")
	}
	kills := proc.killCount()
	g.setManaged(staged)
	proc.findErr = errXrayNotFound
	loop.node.ApplyDesired(t.Context(), d)
	proc.findErr = nil
	if loop.node.Settled() || proc.killCount() != kills || !strings.Contains(loop.node.xrayErr, "xray_process_not_found") {
		t.Errorf("expected a deferred reload before the agent restarted, got %q", loop.node.xrayErr)
	}
	for _, step := range []string{"retry", "unchanged"} {
		node := NewNodeConfig(loop.cfg, proc.fx, loop.node.caddy, discardLogger())
		node.proc, node.settle = proc, 0
		if err := node.Load(); err != nil {
			t.Fatal(err)
		}
		engine := deadEngine(t, proc.fx, loop.cfg.CachePath)
		if err := engine.LoadState(loop.cfg.CachePath); err != nil {
			t.Fatal(err)
		}
		offline := NewLoop(engine, loop.stats, engine.core, proc.fx, node, loop.cfg, discardLogger())
		offline.ApplyCached(t.Context())
		if !node.Settled() || proc.killCount() != kills+1 {
			t.Fatalf("%s: expected one confirmed reload across agent restarts, got %d", step, proc.killCount()-kills)
		}
	}
}

func TestGeoTransferSurvivesUserChanges(t *testing.T) {
	for _, mode := range []string{"users", "new-selector"} {
		t.Run(mode, func(t *testing.T) {
			data := siteDat(t, "good.example")
			var requests atomic.Int32
			started, release := make(chan struct{}), make(chan struct{})
			loop, fc := managedLoop(t, data, func(w http.ResponseWriter, r *http.Request) {
				if requests.Add(1) == 1 {
					close(started)
				}
				select {
				case <-release:
					_, _ = w.Write(data)
				case <-r.Context().Done():
				}
			})
			releaseOnce := sync.OnceFunc(func() { close(release) })
			defer releaseOnce()
			tick(t, loop)
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("transfer never started")
			}
			for i := range 3 {
				setCore(fc, func(f *fakeCore) {
					f.syncVersion++
					f.syncUsers = users("user-" + strconv.Itoa(i))
					if mode == "new-selector" {
						f.syncExtra["routing"].(*noderoute.Profile).Rules[0].Domain = []string{"geosite:ru@missing"}
					}
				})
				tick(t, loop)
			}
			releaseOnce()
			syncGeoUntil(t, loop, func(s GeoStatus) bool { return s.Error != "" || loop.node.Settled() })
			if got := requests.Load(); got != 1 {
				t.Fatalf("same SHA requested %d times during user updates", got)
			}
			st := loop.node.geo.Status()["geosite"]
			proc := loop.node.proc.(*fakeProc)
			if mode == "new-selector" {
				if !strings.Contains(st.Error, "ru@missing") || st.AppliedSHA256 != "" || proc.killCount() != 0 {
					t.Fatalf("stale selectors accepted: %+v", st)
				}
			} else if st.AppliedSHA256 != sumOf(data) || !proc.fx.hasUser("main", "user-2") || proc.fx.hasUser("main", "active") {
				t.Fatalf("did not apply the latest assignment: %+v", st)
			}
		})
	}
}

func TestGeoRollback(t *testing.T) {
	old, next := siteDat(t, "good.example"), siteDat(t, "next.example")
	oldSHA, nextSHA := sumOf(old), sumOf(next)
	for _, mode := range []string{"short", "hash", "late", "cancel", "xray", "interrupted"} {
		t.Run(mode, func(t *testing.T) {
			started, release := make(chan struct{}), make(chan struct{})
			canceled := make(chan struct{})
			loop, fc := managedLoop(t, old, func(w http.ResponseWriter, r *http.Request) {
				if r.PathValue("sha") == oldSHA {
					_, _ = w.Write(old)
					return
				}
				switch mode {
				case "short":
					w.Header().Set("Content-Length", strconv.Itoa(len(next)))
					_, _ = w.Write(next[:5])
					return
				case "hash":
					_, _ = w.Write(old)
					return
				case "late", "cancel":
					close(started)
					select {
					case <-release:
					case <-r.Context().Done():
						close(canceled)
						return
					}
				}
				_, _ = w.Write(next)
			})
			syncGeoUntil(t, loop, func(s GeoStatus) bool { return s.AppliedSHA256 == oldSHA })
			cfg := loop.cfg
			before, err := os.ReadFile(cfg.XrayConfig)
			if err != nil || !strings.Contains(string(before), oldSHA+".dat:ru") {
				t.Fatalf("old config: %v, %s", err, before)
			}
			proc := loop.node.proc.(*fakeProc)
			assignGeo(fc, next)
			switch mode {
			case "late", "cancel":
				tick(t, loop)
				select {
				case <-started:
				case <-time.After(time.Second):
					t.Fatal("transfer never started")
				}
				assignGeo(fc, old)
				if mode == "cancel" {
					defer close(release)
					tick(t, loop)
					select {
					case <-canceled:
					case <-time.After(time.Second):
						t.Fatal("superseded download was not canceled")
					}
				} else {
					close(release)
				}
				syncGeoUntil(t, loop, func(s GeoStatus) bool { return s.SHA256 == oldSHA && loop.node.Settled() })
				if proc.killCount() != 1 {
					t.Fatal("late transfer restarted Xray")
				}
			case "xray", "interrupted":
				proc.broken = func() bool {
					disk, _ := os.ReadFile(cfg.XrayConfig)
					return strings.Contains(string(disk), nextSHA)
				}
				syncGeoUntil(t, loop, func(s GeoStatus) bool { return loop.node.state.XrayRejected != nil })
				if st := loop.node.geo.Status()["geosite"]; st.SHA256 != nextSHA || st.Error == "" {
					t.Fatalf("rejected file status = %+v", st)
				}
				if mode == "interrupted" {
					if err := writeFileAtomic(previousPath(cfg.XrayConfig), before, xrayFileMode); err != nil {
						t.Fatal(err)
					}
					if err := writeFileAtomic(cfg.XrayConfig, []byte(strings.ReplaceAll(string(before), oldSHA, nextSHA)), xrayFileMode); err != nil {
						t.Fatal(err)
					}
					proc.fx.set(func(f *fakeXray) { f.uptime = 0 })
				}
			default:
				syncGeoUntil(t, loop, func(s GeoStatus) bool { return s.Error != "" })
			}
			if got := loop.node.geo.Status()["geosite"].AppliedSHA256; got != oldSHA {
				t.Fatalf("applied = %s", got)
			}
			reload := NewNodeConfig(cfg, proc.fx, loop.node.caddy, discardLogger())
			reload.proc, reload.settle = proc, 0
			if err := reload.Load(); err != nil {
				t.Fatal(err)
			}
			if st := reload.geo.Status()["geosite"]; st.AppliedSHA256 != oldSHA {
				t.Fatalf("after Load: %+v", st)
			}
			engine := deadEngine(t, proc.fx, cfg.CachePath)
			if err := engine.LoadState(cfg.CachePath); err != nil {
				t.Fatal(err)
			}
			kills := proc.killCount()
			offline := NewLoop(engine, loop.stats, engine.core, proc.fx, reload, cfg, discardLogger())
			offline.ApplyCached(t.Context())
			if mode == "xray" && reload.state.XrayRejected == nil {
				t.Fatal("offline startup erased the rejection")
			}
			disk, err := os.ReadFile(cfg.XrayConfig)
			if err != nil || string(disk) != string(before) || mode == "interrupted" && kills == proc.killCount() {
				t.Fatalf("offline recovery: %v, %s", err, disk)
			}
			if got, err := os.ReadFile(filepath.Join(cfg.GeoDir, oldSHA+".dat")); err != nil || sumOf(got) != oldSHA {
				t.Fatalf("old file: %v", err)
			}
		})
	}
}

func TestGeoDeniedRefreshesAssignment(t *testing.T) {
	for _, code := range []int{403, 404} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			data := siteDat(t, "good.example")
			var requests atomic.Int32
			loop, fc := managedLoop(t, data, func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.WriteHeader(code)
			})
			tick(t, loop)
			setCore(fc, func(f *fakeCore) { f.syncExtra = nil })
			syncGeoUntil(t, loop, func(s GeoStatus) bool { return loop.node.Settled() })
			if loop.node.AppliedRouting() != nil || requests.Load() != 1 {
				t.Fatal("used the denied assignment")
			}
		})
	}
}

func TestGeoCompleteSet(t *testing.T) {
	site, ip := siteDat(t, "good.example"), ipDat(t)
	var sites, ips atomic.Int32
	loop, fc := managedLoop(t, site, func(w http.ResponseWriter, r *http.Request) {
		switch r.PathValue("sha") {
		case sumOf(site):
			sites.Add(1)
			_, _ = w.Write(site)
		case sumOf(ip):
			if ips.Add(1) == 1 {
				w.WriteHeader(503)
				return
			}
			_, _ = w.Write(ip)
		default:
			t.Errorf("unexpected SHA: %s", r.URL)
		}
	})
	setCore(fc, func(f *fakeCore) {
		f.syncExtra["routing"].(*noderoute.Profile).Rules[1].Disabled = false
		geo := f.syncExtra["geo"].(*SyncGeo)
		geo.Sources = append(geo.Sources, managedSource("geoip", "ip", ip))
	})
	syncGeoUntil(t, loop, func(s GeoStatus) bool { return loop.node.geo.Status()["geoip"].Error != "" })
	proc := loop.node.proc.(*fakeProc)
	if st := loop.node.geo.Status()["geosite"]; st.SHA256 != sumOf(site) || st.AppliedSHA256 != "" || st.Error != "" || proc.killCount() != 0 {
		t.Fatalf("first file must stay staged while the second failed: %+v", st)
	}
	syncGeoUntil(t, loop, func(s GeoStatus) bool { return loop.node.Settled() })
	for key, data := range map[string][]byte{"geosite": site, "geoip": ip} {
		if got := loop.node.geo.Status()[key].AppliedSHA256; got != sumOf(data) {
			t.Fatalf("applied %s: %s", key, got)
		}
	}
	if sites.Load() != 1 || ips.Load() != 2 || proc.killCount() != 1 {
		t.Fatalf("sites=%d ips=%d restarts=%d", sites.Load(), ips.Load(), proc.killCount())
	}
	if err := os.Remove(filepath.Join(loop.cfg.GeoDir, sumOf(ip)+".dat")); err != nil {
		t.Fatal(err)
	}
	reload := NewNodeConfig(loop.cfg, proc.fx, loop.node.caddy, discardLogger())
	if err := reload.Load(); err != nil {
		t.Fatal(err)
	}
	if reload.state.Applied != nil || reload.geo.Status()["geoip"].AppliedSHA256 != "" {
		t.Fatal("Load accepted a set with a missing file")
	}
}

func geoSyncExtra(url string) map[string]any {
	return map[string]any{
		"routing": map[string]any{
			"outbounds": []any{map[string]any{"tag": "direct", "kind": "direct", "direct": map[string]any{"ip": "auto"}}, map[string]any{"tag": "block", "kind": "block"}},
			"rules":     []any{map[string]any{"domain": []string{"ru:ru"}, "to": "block"}},
			"default":   "direct",
		},
		"geo": map[string]any{"generation": 1, "sources": []any{map[string]any{"name": "ru", "kind": "domain", "url": url}}},
	}
}

func TestLoopDownloadsTheGeoBaseThenAppliesRouting(t *testing.T) {
	site := siteDat(t, "example.ru")
	srv := newGeoServer(t, map[string][]byte{"ru.dat": site})
	fx := newFakeXray()
	fc := &fakeCore{syncVersion: 2, syncUsers: []SyncUser{{UUID: "u-1"}}, syncInbounds: mainIn, syncExtra: geoSyncExtra(srv.URL + "/ru.dat")}
	loop, _ := testLoop(t, fx, httptestOf(fc, t).URL)
	loop.node.geo = testGeo(t, srv)
	loop.cfg.XrayGeoPrefix = "sylph"
	deadline := time.Now().Add(5 * time.Second)
	for !loop.node.Settled() {
		if time.Now().After(deadline) {
			t.Fatalf("routing never applied: %v", loop.node.ConfigError())
		}
		_ = loop.RunOnce(context.Background())
		time.Sleep(10 * time.Millisecond)
	}
	disk, err := os.ReadFile(loop.cfg.XrayConfig)
	if err != nil || !strings.Contains(string(disk), "ext:sylph/ru.dat:ru") {
		t.Fatalf("config on disk does not use the geo base: %v", err)
	}
	if !fx.hasUser("main", "u-1") {
		t.Fatal("user not served with routing on")
	}
	hb, _ := lastHeartbeat(fc)
	st, _ := hb["geo_status"].(map[string]any)
	ru, _ := st["ru"].(map[string]any)
	if ru["sha256"] != sumOf(site) || hb["config_error"] != nil {
		t.Fatalf("heartbeat = %v", hb)
	}
}

func TestLoopKeepsPlanRulesAndReportsTheirErrors(t *testing.T) {
	fx := newFakeXray()
	fc := &fakeCore{syncVersion: 2, syncUsers: []SyncUser{{UUID: "u-1", PlanID: 3}, {UUID: "u-2"}}, syncInbounds: mainIn, syncExtra: routingSyncExtra()}
	loop, _ := testLoop(t, fx, httptestOf(fc, t).URL)
	tick(t, loop)
	rule := ruleByTag(fx.liveRules(), "sylph-p1-r1")
	if !slices.Equal(rule.Users, []string{"u-1@main"}) || rule.OutboundTag != "block" {
		t.Fatalf("live rules = %+v", fx.liveRules())
	}
	if hb, _ := lastHeartbeat(fc); hb["routing_error"] != nil {
		t.Fatalf("routing_error = %v", hb["routing_error"])
	}
	fx.set(func(f *fakeXray) { f.ruleErr = errors.New("no routing service") })
	tick(t, loop)
	hb, _ := lastHeartbeat(fc)
	if msg, _ := hb["routing_error"].(string); !strings.Contains(msg, "no routing service") {
		t.Fatalf("routing_error = %v", hb["routing_error"])
	}
}
