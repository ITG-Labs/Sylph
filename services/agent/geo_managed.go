package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"time"

	"github.com/ITG-Labs/sylph/pkg/apiclient"
	"github.com/ITG-Labs/sylph/pkg/geodb"
	"github.com/ITG-Labs/sylph/pkg/noderoute"
)

type geoSet struct {
	manifest *SyncGeo
	profile  *noderoute.Profile
	version  int64
	refs     map[string][]string
	files    map[string]os.FileInfo
	newest   time.Time
	pending  []string
	failed   string
	err      error
}

func newGeoSet(geo *SyncGeo, profile *noderoute.Profile) *geoSet {
	s := &geoSet{manifest: geo, profile: profile, files: map[string]os.FileInfo{}}
	var domains, ips []string
	if active := profile.Active(); active != nil {
		s.refs = active.GeoRefs()
		domains, ips = active.Sources()
	}
	seen := map[string]bool{}
	for _, src := range geo.Sources {
		domain := src.Name == "geosite" || slices.Contains(domains, src.Name)
		ip := src.Name == "geoip" || slices.Contains(ips, src.Name)
		if !noderoute.SourcePattern.MatchString(src.Name) || seen[src.Name] || len(s.refs[src.Name]) == 0 ||
			domain == ip || domain && src.Kind != "domain" || ip && src.Kind != "ip" ||
			!validGeoFile(src.SHA256, src.Size) || src.URL != "" || src.SHA256URL != "" {
			s.err = fmt.Errorf("invalid managed geo source %q", src.Name)
			return s
		}
		seen[src.Name] = true
	}
	for name := range s.refs {
		if !seen[name] {
			s.err = fmt.Errorf("missing managed geo source %q", name)
			break
		}
	}
	return s
}

func (s *geoSet) ready(g *GeoManager, geo *SyncGeo, profile *noderoute.Profile) bool {
	if s == nil || s.err != nil || !reflect.DeepEqual(s.manifest, geo) || len(s.files) != len(geo.Sources) {
		return false
	}
	if !reflect.DeepEqual(s.profile, profile) {
		return false
	}
	for _, src := range geo.Sources {
		info, err := os.Lstat(g.path(src.SHA256))
		old := s.files[src.Name]
		if err != nil || old == nil || !os.SameFile(info, old) || info.Size() != src.Size || !info.ModTime().Equal(old.ModTime()) {
			return false
		}
	}
	return true
}

func (g *GeoManager) reuse(e *Engine) bool {
	s := g.managed
	if !s.ready(g, e.geo, e.routing) {
		return false
	}
	if s.version != e.version {
		checked := make(map[string]bool)
		for _, src := range e.geo.Sources {
			if checked[src.SHA256] {
				continue
			}
			if !geoMatches(g.path(src.SHA256), src) {
				return false
			}
			checked[src.SHA256] = true
		}
		s.version = e.version
	}
	return true
}

func (g *GeoManager) prepare(ctx context.Context, core *CoreClient, s *geoSet) {
	g.transfers.Lock()
	defer g.transfers.Unlock()
	if s.err != nil {
		return
	}
	for _, src := range s.manifest.Sources {
		if err := ctx.Err(); err != nil {
			s.err = err
			return
		}
		info, err := g.ensureFile(ctx, core, src, s.refs[src.Name])
		if err == nil {
			marker := g.path(src.SHA256) + ".reload"
			if _, statErr := os.Lstat(marker); statErr == nil {
				s.pending = append(s.pending, marker)
			} else if !errors.Is(statErr, os.ErrNotExist) {
				err = statErr
			}
		}
		if err != nil {
			s.failed = src.Name
			s.err = fmt.Errorf("%s: %w", src.Name, err)
			return
		}
		s.files[src.Name] = info
		if info.ModTime().After(s.newest) {
			s.newest = info.ModTime()
		}
	}
}

func geoMatches(path string, src GeoSource) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() != src.Size {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	hash := sha256.New()
	n, err := io.Copy(hash, io.LimitReader(f, src.Size+1))
	return err == nil && n == src.Size && hex.EncodeToString(hash.Sum(nil)) == src.SHA256
}

func checkGeoCodes(path, kind string, selectors []string) error {
	catalog, err := geodb.Scan(kind, path)
	if err != nil {
		return err
	}
	for _, selector := range selectors {
		if !catalog.Has(selector) {
			return fmt.Errorf("missing geo selector %q", selector)
		}
	}
	return nil
}

func (g *GeoManager) ensureFile(ctx context.Context, core *CoreClient, src GeoSource, selectors []string) (os.FileInfo, error) {
	path := g.path(src.SHA256)
	if geoMatches(path, src) {
		if err := checkGeoCodes(path, src.Kind, selectors); err != nil {
			return nil, err
		}
		return os.Lstat(path)
	}
	if core == nil {
		return nil, errors.New("missing or corrupt geo file")
	}
	if err := os.MkdirAll(g.dir, 0o755); err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(g.dir, ".geo-*.tmp")
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp.Name())
	err = core.DownloadGeo(ctx, src.SHA256, tmp, src.Size)
	if err == nil {
		err = checkGeoCodes(tmp.Name(), src.Kind, selectors)
	}
	if err == nil {
		err = tmp.Chmod(0o644)
	}
	if err == nil {
		err = fsync(tmp)
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := writeFileAtomic(path+".reload", nil, stateFileMode); err != nil {
		return nil, err
	}
	if err := publishSynced(tmp.Name(), path); err != nil {
		return nil, err
	}
	return os.Lstat(path)
}

func (g *GeoManager) confirmReload() {
	if len(g.managed.pending) == 0 {
		return
	}
	for _, path := range g.managed.pending {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			g.logger.Error("geo_reload_marker_remove_failed", "error", err.Error())
		}
	}
	g.managed.pending = nil
	if err := syncDir(g.dir); err != nil {
		g.logger.Error("geo_reload_sync_failed", "error", err.Error())
	}
}

func (g *GeoManager) setManaged(s *geoSet) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if s != nil || g.managed != nil {
		g.collect = true
	}
	g.managed = s
	g.applyError = ""
}

var geoTempName = regexp.MustCompile(`^\.geo-[0-9]{1,10}\.tmp$`)
var geoConfigFile = regexp.MustCompile(`[0-9a-f]{64}\.dat`)
var geoCacheName = regexp.MustCompile(`^([0-9a-f]{64}\.dat)(\.reload(\.tmp)?)?$`)

func (n *NodeConfig) collectGeo(desired *SyncGeo) (transferActive bool) {
	g := n.geo
	if g == nil || !g.collect {
		return false
	}
	if !g.transfers.TryLock() {
		return true
	}
	defer g.transfers.Unlock()
	if err := n.pruneGeo(desired); err != nil {
		n.logger.Error("geo_cleanup_failed", "error", err.Error())
	} else {
		g.collect = false
	}
	return false
}

func (n *NodeConfig) pruneGeo(desired *SyncGeo) error {
	g := n.geo
	keep := map[string]bool{}
	for _, manifest := range []*SyncGeo{desired, n.state.AppliedGeo, n.state.PreviousGeo} {
		if manifest.managed() {
			for _, src := range manifest.Sources {
				keep[src.SHA256+".dat"] = true
			}
		}
	}
	for _, path := range []string{n.cfg.XrayConfig, previousPath(n.cfg.XrayConfig)} {
		data, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		for _, file := range geoConfigFile.FindAll(data, -1) {
			keep[string(file)] = true
		}
	}
	files, err := os.ReadDir(g.dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	changed := false
	for _, file := range files {
		if !file.Type().IsRegular() {
			continue
		}
		name := file.Name()
		if !geoTempName.MatchString(name) {
			parts := geoCacheName.FindStringSubmatch(name)
			if parts == nil || keep[parts[1]] && parts[3] == "" {
				continue
			}
		}
		if err := os.Remove(filepath.Join(g.dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		changed = true
	}
	if changed {
		return syncDir(g.dir)
	}
	return nil
}

func (g *GeoManager) managedStatus() map[string]GeoStatus {
	out := map[string]GeoStatus{}
	for _, src := range g.managed.manifest.Sources {
		st := GeoStatus{Error: g.applyError}
		if info := g.managed.files[src.Name]; info != nil {
			st.SHA256, st.Size = src.SHA256, info.Size()
			st.DownloadedAt = info.ModTime().UTC().Format(time.RFC3339)
		}
		if g.managed.err != nil && (g.managed.failed == "" || g.managed.failed == src.Name) {
			st.Error = truncate(g.managed.err.Error(), 300)
		}
		out[src.Name] = st
	}
	if g.applied != nil {
		for _, src := range g.applied.Sources {
			st := out[src.Name]
			st.AppliedSHA256 = src.SHA256
			out[src.Name] = st
		}
	}
	return out
}

type geoJob struct {
	cancel context.CancelFunc
	done   chan *geoSet
	result *geoSet
}

func (s *geoSet) stillAssigned(geo *SyncGeo) bool {
	if !geo.managed() {
		return false
	}
	for _, src := range s.manifest.Sources {
		if !slices.ContainsFunc(geo.Sources, func(next GeoSource) bool {
			return next.SHA256 == src.SHA256 && next.Size == src.Size && next.Kind == src.Kind
		}) {
			return false
		}
	}
	return true
}

func (l *Loop) geoSyncVersion() int64 {
	if job := l.geoJob; job != nil {
		select {
		case job.result = <-job.done:
		default:
		}
		var apiErr *apiclient.APIError
		if job.result != nil && errors.As(job.result.err, &apiErr) && (apiErr.StatusCode == http.StatusForbidden || apiErr.StatusCode == http.StatusNotFound) {
			return -1
		}
	}
	return l.engine.version
}

func (l *Loop) syncGeo(ctx context.Context) {
	g, e := l.node.geo, l.engine
	if g == nil {
		return
	}
	if job := l.geoJob; job != nil {
		if job.result == nil && g.managed.stillAssigned(e.geo) {
			return
		}
		job.cancel()
		l.geoJob = nil
		if job.result != nil && reflect.DeepEqual(job.result.manifest, e.geo) && reflect.DeepEqual(job.result.profile, e.routing) {
			g.setManaged(job.result)
			if job.result.err != nil {
				l.logger.Error("geo_download_failed", "error", job.result.err.Error())
				return
			}
		}
	}
	if !e.geo.managed() {
		g.setManaged(nil)
		return
	}
	if g.reuse(e) {
		return
	}
	s := newGeoSet(e.geo, e.routing)
	s.version = e.version
	g.setManaged(s)
	if s.err != nil || len(e.geo.Sources) == 0 || ctx.Err() != nil {
		return
	}
	if busy := l.node.collectGeo(e.geo); busy {
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	job := &geoJob{cancel: cancel, done: make(chan *geoSet, 1)}
	l.geoJob = job
	go func(staged geoSet) {
		staged.files = map[string]os.FileInfo{}
		g.prepare(ctx, l.core, &staged)
		job.done <- &staged
	}(*s)
}
