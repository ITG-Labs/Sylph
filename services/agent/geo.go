package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ITG-Labs/sylph/pkg/geodb"
	"github.com/ITG-Labs/sylph/pkg/netaddr"
	"github.com/ITG-Labs/sylph/pkg/noderoute"
)

const geoRetryPause = 5 * time.Minute

type geoEntry struct {
	URL          string    `json:"url"`
	SHA256URL    string    `json:"sha256_url"`
	Generation   int64     `json:"generation"`
	SHA256       string    `json:"sha256,omitempty"`
	Size         int64     `json:"size,omitempty"`
	DownloadedAt time.Time `json:"downloaded_at,omitzero"`
	Error        string    `json:"error,omitempty"`
	TriedAt      time.Time `json:"tried_at,omitzero"`
	TriedURL     string    `json:"tried_url,omitempty"`
	TriedSumURL  string    `json:"tried_sha256_url,omitempty"`
	TriedGen     int64     `json:"tried_generation,omitempty"`
}

type missingTagsError string

func (e missingTagsError) Error() string { return string(e) }

type GeoManager struct {
	dir        string
	statePath  string
	client     *http.Client
	allowHost  func(string) bool
	logger     *slog.Logger
	maxBytes   int64
	retry      time.Duration
	now        func() time.Time
	mu         sync.Mutex
	transfers  sync.Mutex
	collect    bool
	busy       atomic.Bool
	state      map[string]geoEntry
	wanted     []string
	managed    *geoSet
	applied    *SyncGeo
	applyError string
}

func NewGeoManager(dir, statePath string, logger *slog.Logger) *GeoManager {
	return &GeoManager{
		dir:       dir,
		collect:   true,
		statePath: statePath,
		client:    geodb.PublicClient(nil, geodb.PublicAddr),
		allowHost: netaddr.PublicHost,
		logger:    logger,
		retry:     geoRetryPause,
		now:       time.Now,
		state:     map[string]geoEntry{},
	}
}

func (g *GeoManager) Load() error {
	data, err := os.ReadFile(g.statePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read geo state: %w", err)
	}
	state := map[string]geoEntry{}
	if err := json.Unmarshal(data, &state); err != nil {
		return fmt.Errorf("parse geo state: %w", err)
	}
	g.mu.Lock()
	g.state = state
	g.mu.Unlock()
	return nil
}

func (g *GeoManager) Start(ctx context.Context, geo *SyncGeo, need map[string][]string) {
	if geo == nil || geo.managed() || !g.busy.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer g.busy.Store(false)
		g.Ensure(ctx, geo, need)
	}()
}

func (g *GeoManager) entry(name string) (geoEntry, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	e, ok := g.state[name]
	return e, ok
}

func (g *GeoManager) hostAllowed(host string) bool {
	if g.allowHost != nil {
		return g.allowHost(host)
	}
	return netaddr.PublicHost(host)
}

func (g *GeoManager) path(name string) string {
	return filepath.Join(g.dir, name+".dat")
}

func (g *GeoManager) Ensure(ctx context.Context, geo *SyncGeo, need map[string][]string) {
	if geo == nil || geo.managed() {
		return
	}
	wanted := make([]string, 0, len(geo.Sources))
	for _, src := range geo.Sources {
		wanted = append(wanted, src.Name)
	}
	g.mu.Lock()
	g.wanted = wanted
	g.mu.Unlock()
	changed := false
	for _, src := range geo.Sources {
		if ctx.Err() != nil {
			break
		}
		e, known := g.entry(src.Name)
		_, statErr := os.Stat(g.path(src.Name))
		exists := statErr == nil && noderoute.SourcePattern.MatchString(src.Name)
		sameSource := known && e.URL == src.URL && e.SHA256URL == src.SHA256URL
		if exists && sameSource && e.Generation >= geo.Generation {
			continue
		}
		sameTry := e.TriedURL == src.URL && e.TriedSumURL == src.SHA256URL && e.TriedGen == geo.Generation
		if e.Error != "" && g.now().Sub(e.TriedAt) < g.retry && (sameTry || (!exists && sameSource)) {
			continue
		}
		sum, size, err := g.download(ctx, src, need[src.Name])
		next := geoEntry{URL: src.URL, SHA256URL: src.SHA256URL, Generation: geo.Generation, TriedAt: g.now()}
		if err != nil {
			var tags missingTagsError
			next.Error = truncate(err.Error(), 300)
			if exists {
				next.SHA256, next.Size, next.DownloadedAt = e.SHA256, e.Size, e.DownloadedAt
				if !errors.As(err, &tags) {
					next.URL, next.SHA256URL, next.Generation = e.URL, e.SHA256URL, e.Generation
					next.TriedURL, next.TriedSumURL, next.TriedGen = src.URL, src.SHA256URL, geo.Generation
				}
			}
			g.logger.Error("geo_download_failed", "source", src.Name, "error", next.Error)
		} else {
			next.SHA256, next.Size, next.DownloadedAt = sum, size, g.now()
			g.logger.Info("geo_downloaded", "source", src.Name, "size", size, "sha256", sum[:12])
		}
		g.mu.Lock()
		g.state[src.Name] = next
		g.mu.Unlock()
		changed = true
	}
	if changed {
		g.mu.Lock()
		err := writeJSONAtomic(g.statePath, g.state)
		g.mu.Unlock()
		if err != nil {
			g.logger.Error("geo_state_save_failed", "error", err.Error())
		}
	}
}

func (g *GeoManager) download(ctx context.Context, src GeoSource, need []string) (string, int64, error) {
	if !noderoute.SourcePattern.MatchString(src.Name) {
		return "", 0, errors.New("bad source name")
	}
	d := geodb.Downloader{Client: g.client, AllowHost: g.hostAllowed, MaxBytes: g.maxBytes}
	g.transfers.Lock()
	defer g.transfers.Unlock()
	snap, err := d.Stage(ctx, g.dir, src.Kind, src.URL, src.SHA256URL)
	if err != nil {
		return "", 0, err
	}
	defer os.Remove(snap.Path)
	var missing []string
	for _, code := range need {
		if !snap.Catalog.Has(code) {
			missing = append(missing, code)
		}
	}
	if len(missing) > 0 {
		return "", 0, missingTagsError(fmt.Sprintf("the new file has no tags %s that the rules use: the old file is kept", strings.Join(missing, ", ")))
	}
	if err := os.Chmod(snap.Path, 0o644); err != nil {
		return "", 0, err
	}
	now := time.Now()
	if err := os.Chtimes(snap.Path, now, now); err != nil {
		return "", 0, err
	}
	path := g.path(src.Name)
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return "", 0, err
	}
	_ = os.Remove(path + ".previous")
	if err := os.Link(path, path+".previous"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", 0, err
	}
	if err := os.Rename(snap.Path, path); err != nil {
		return "", 0, err
	}
	return snap.SHA256, snap.Size, syncDir(g.dir)
}

func (g *GeoManager) Restore(names []string, reason string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	restored := false
	for _, name := range names {
		path := g.path(name)
		if err := os.Rename(path+".previous", path); err != nil {
			continue
		}
		restored = true
		e := g.state[name]
		e.Error = truncate(reason, 300)
		if data, err := os.ReadFile(path); err == nil {
			s := sha256.Sum256(data)
			e.SHA256, e.Size = hex.EncodeToString(s[:]), int64(len(data))
		}
		g.state[name] = e
		g.logger.Error("geo_restored", "source", name, "reason", e.Error)
	}
	if restored {
		_ = syncDir(g.dir)
		if err := writeJSONAtomic(g.statePath, g.state); err != nil {
			g.logger.Error("geo_state_save_failed", "error", err.Error())
		}
	}
	return restored
}

func (g *GeoManager) Commit(names []string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, name := range names {
		_ = os.Remove(g.path(name) + ".previous")
	}
}

func (g *GeoManager) Status() map[string]GeoStatus {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.managed != nil {
		return g.managedStatus()
	}
	out := map[string]GeoStatus{}
	for name, e := range g.state {
		if g.wanted != nil && !slices.Contains(g.wanted, name) {
			continue
		}
		st := GeoStatus{SHA256: e.SHA256, Size: e.Size, Error: e.Error}
		if !e.DownloadedAt.IsZero() {
			st.DownloadedAt = e.DownloadedAt.UTC().Format(time.RFC3339)
		}
		out[name] = st
	}
	return out
}

func (g *GeoManager) Files(names []string) (missing []string, sums []string, newest time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, name := range names {
		info, err := os.Stat(g.path(name))
		if err != nil || !noderoute.SourcePattern.MatchString(name) {
			missing = append(missing, name)
			continue
		}
		if info.ModTime().After(newest) {
			newest = info.ModTime()
		}
		sums = append(sums, name+":"+g.state[name].SHA256)
	}
	slices.Sort(sums)
	return missing, sums, newest
}
