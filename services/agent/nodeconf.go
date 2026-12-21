package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/ITG-Labs/sylph/pkg/noderoute"
	"github.com/ITG-Labs/sylph/pkg/xrayver"
)

const (
	xraySettleUptime = 10 * time.Second
	xrayRestartWait  = 30 * time.Second
	xrayRestartPoll  = 200 * time.Millisecond
	rejectionTTL     = time.Hour
	maxXrayPause     = 24 * time.Hour
)

type rejection struct {
	Hash  string    `json:"hash"`
	Error string    `json:"error"`
	At    time.Time `json:"at,omitzero"`
	Fails int       `json:"fails,omitempty"`
}

type nodeState struct {
	Applied            []Inbound          `json:"applied"`
	AppliedRouting     *noderoute.Profile `json:"applied_routing,omitempty"`
	AppliedGeo         *SyncGeo           `json:"applied_geo,omitempty"`
	PreviousGeo        *SyncGeo           `json:"previous_geo,omitempty"`
	AppliedServiceKeys []string           `json:"applied_service_keys,omitempty"`
	AppliedEgress      []noderoute.Egress `json:"applied_egress,omitempty"`
	XrayRejected       *rejection         `json:"xray_rejected,omitempty"`
	CaddyRejected      *rejection         `json:"caddy_rejected,omitempty"`
}

type NodeConfig struct {
	cfg         *Config
	xray        XrayClient
	caddy       CaddyAPI
	proc        xrayProcess
	logger      *slog.Logger
	geo         *GeoManager
	buildXray   func(XrayInput) ([]byte, error)
	settle      time.Duration
	restartWait time.Duration
	poll        time.Duration
	now         func() time.Time
	state       nodeState
	geoNames    []string
	interrupted bool
	settled     bool
	egressAt    time.Time
	xrayErr     string
	caddyErr    string
}

func NewNodeConfig(cfg *Config, xray XrayClient, caddy CaddyAPI, logger *slog.Logger) *NodeConfig {
	n := &NodeConfig{
		cfg:         cfg,
		xray:        xray,
		caddy:       caddy,
		proc:        procXray{root: "/proc"},
		logger:      logger,
		buildXray:   BuildXrayRouted,
		settle:      xraySettleUptime,
		restartWait: xrayRestartWait,
		poll:        xrayRestartPoll,
		now:         time.Now,
	}
	if cfg.GeoDir != "" {
		n.geo = NewGeoManager(cfg.GeoDir, cfg.GeoStatePath, logger)
	}
	return n
}

func (n *NodeConfig) input(d NodeDesired) XrayInput {
	return XrayInput{Inbounds: d.Inbounds, APIListen: n.cfg.XrayAPI, Routing: d.Routing, ServiceKeys: d.ServiceKeys, GeoPrefix: n.cfg.XrayGeoPrefix, Geo: d.Geo, Egress: d.Egress}
}

func (st nodeState) desired() NodeDesired {
	return NodeDesired{Inbounds: st.Applied, Routing: st.AppliedRouting, ServiceKeys: st.AppliedServiceKeys, Geo: st.AppliedGeo, Egress: st.AppliedEgress}
}

func (n *NodeConfig) Load() error {
	if n.geo != nil {
		if err := n.geo.Load(); err != nil {
			return err
		}
	}
	data, err := os.ReadFile(n.cfg.NodeStatePath)
	if errors.Is(err, os.ErrNotExist) {
		return n.undoInterrupted()
	}
	if err != nil {
		return fmt.Errorf("read node state: %w", err)
	}
	var st nodeState
	if err := json.Unmarshal(data, &st); err != nil {
		return fmt.Errorf("parse node state: %w", err)
	}
	valid, err := n.recoverXray(st.desired())
	if err != nil {
		return err
	}
	if !valid {
		st.Applied, st.AppliedRouting, st.AppliedServiceKeys, st.AppliedEgress, st.AppliedGeo = nil, nil, nil, nil, nil
	}
	stamped := false
	for _, r := range []*rejection{st.XrayRejected, st.CaddyRejected} {
		if r != nil && r.At.IsZero() {
			r.At, stamped = n.now(), true
		}
	}
	if n.freshXray(st.XrayRejected) {
		n.xrayErr = st.XrayRejected.Error
	}
	if n.freshCaddy(st.CaddyRejected) {
		n.caddyErr = st.CaddyRejected.Error
	}
	n.state = st
	if stamped {
		n.saveState()
	}
	return nil
}

func xrayRetryPause(fails int) time.Duration {
	pause := rejectionTTL
	for i := 1; i < fails && pause < maxXrayPause; i++ {
		pause *= 2
	}
	return min(pause, maxXrayPause)
}

func (n *NodeConfig) freshXray(r *rejection) bool {
	return r != nil && n.now().Sub(r.At) < xrayRetryPause(r.Fails)
}

func (n *NodeConfig) freshCaddy(r *rejection) bool {
	return r != nil && n.now().Sub(r.At) < rejectionTTL
}

func (n *NodeConfig) rejectXray(sum, msg string) {
	fails := 1
	if r := n.state.XrayRejected; r != nil && r.Hash == sum {
		fails = r.Fails + 1
	}
	n.state.XrayRejected = &rejection{Hash: sum, Error: msg, At: n.now(), Fails: fails}
	n.saveState()
	n.xrayErr = msg
}

func (n *NodeConfig) recoverXray(d NodeDesired) (bool, error) {
	path := n.cfg.XrayConfig
	want, err := n.buildXray(n.input(d))
	matches := func(file string) bool {
		if d.Inbounds == nil || err != nil {
			return false
		}
		disk, readErr := os.ReadFile(file)
		return readErr == nil && bytes.Equal(disk, want)
	}
	if matches(path) && !matches(previousPath(path)) {
		if err := os.Remove(previousPath(path)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	if err := n.undoInterrupted(); err != nil {
		return false, err
	}
	if !matches(path) {
		return false, nil
	}
	if !d.Geo.managed() {
		return true, nil
	}
	if n.geo == nil {
		return false, nil
	}
	s := newGeoSet(d.Geo, d.Routing)
	n.geo.prepare(context.Background(), nil, s)
	n.geo.setManaged(s)
	if !s.ready(n.geo, d.Geo, d.Routing) {
		return false, nil
	}
	if len(s.pending) > 0 {
		n.interrupted = true
	}
	n.geo.applied = d.Geo
	return true, nil
}

func (n *NodeConfig) RunningTags() []string {
	seen := map[string]bool{}
	var tags []string
	for _, path := range []string{n.cfg.XrayConfig, previousPath(n.cfg.XrayConfig)} {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var cfg struct {
			Inbounds []struct {
				Tag string `json:"tag"`
			} `json:"inbounds"`
		}
		if err := json.Unmarshal(data, &cfg); err != nil {
			n.logger.Error("xray_config_unparsable", "path", path, "error", err.Error())
			continue
		}
		for _, in := range cfg.Inbounds {
			if in.Tag != "" && !seen[in.Tag] {
				seen[in.Tag] = true
				tags = append(tags, in.Tag)
			}
		}
	}
	return tags
}

func (n *NodeConfig) Apply(ctx context.Context, desired []Inbound) []Inbound {
	return n.ApplyDesired(ctx, NodeDesired{Inbounds: desired})
}

func (n *NodeConfig) ApplyDesired(ctx context.Context, d NodeDesired) []Inbound {
	n.settled = false
	if d.Inbounds == nil {
		return n.state.Applied
	}
	switch err := n.versionError(); {
	case err != nil:
		n.failXray("xray_version_unsupported", err)
	default:
		want, err := n.buildXray(n.input(d))
		switch {
		case errors.Is(err, errRouting):
			n.failXray("routing_invalid", err)
		case err != nil:
			n.failXray("inbounds_invalid", err)
		default:
			n.ensureRouted(ctx, d, want)
		}
	}
	if n.state.Applied != nil && ctx.Err() == nil {
		n.ensureCaddy(ctx, n.state.Applied)
	}
	return n.state.Applied
}

func (n *NodeConfig) versionError() error {
	if n.cfg.XrayVersion == "" {
		return nil
	}
	return xrayver.Check(n.cfg.XrayVersion)
}

func (n *NodeConfig) AppliedEgress() []noderoute.Egress {
	return n.state.AppliedEgress
}

func (n *NodeConfig) HoldEgress(d NodeDesired, cooldown time.Duration) (NodeDesired, bool) {
	st := n.state
	if st.Applied == nil || n.egressAt.IsZero() || time.Since(n.egressAt) >= cooldown || reflect.DeepEqual(st.AppliedEgress, d.Egress) {
		return d, false
	}
	if !reflect.DeepEqual(st.Applied, d.Inbounds) || !reflect.DeepEqual(st.AppliedRouting, d.Routing) || !slices.Equal(st.AppliedServiceKeys, d.ServiceKeys) {
		return d, false
	}
	d.Egress = st.AppliedEgress
	return d, true
}

func (n *NodeConfig) Settled() bool {
	return n.settled
}

func (n *NodeConfig) AppliedRouting() *noderoute.Profile {
	return n.state.AppliedRouting
}

func (n *NodeConfig) ensureRouted(ctx context.Context, d NodeDesired, want []byte) {
	if d.Geo.managed() {
		n.geoNames = nil
		if n.geo == nil || !n.geo.managed.ready(n.geo, d.Geo, d.Routing) {
			n.failXray("geo_missing", errors.New("waiting for verified geo files"))
			return
		}
		n.ensureXray(ctx, d, want, configHash(want), n.geo.managed.newest)
		n.geo.mu.Lock()
		n.geo.applyError = truncate(n.xrayErr, 300)
		n.geo.mu.Unlock()
		return
	}
	var names []string
	if d.Routing != nil {
		domain, ip := d.Routing.Sources()
		names = append(domain, ip...)
		slices.Sort(names)
		names = slices.Compact(names)
	}
	n.geoNames = names
	if len(names) == 0 {
		n.ensureXray(ctx, d, want, configHash(want), time.Time{})
		return
	}
	missing, sums, newest := names, []string(nil), time.Time{}
	if n.geo != nil {
		missing, sums, newest = n.geo.Files(names)
	}
	if len(missing) > 0 {
		n.failXray("geo_missing", fmt.Errorf("waiting for geo bases %s to download", strings.Join(missing, ", ")))
		return
	}
	n.ensureXray(ctx, d, want, configHash(append(slices.Clone(want), strings.Join(sums, "\n")...)), newest)
}

func (n *NodeConfig) ConfigError() *string {
	var parts []string
	for _, e := range []string{n.xrayErr, n.caddyErr} {
		if e != "" {
			parts = append(parts, e)
		}
	}
	if len(parts) == 0 {
		return nil
	}
	msg := strings.Join(parts, "; ")
	return &msg
}

func (n *NodeConfig) ensureCaddy(ctx context.Context, applied []Inbound) {
	want, err := BuildCaddyWith(CaddyInput{Inbounds: applied, AdminListen: n.cfg.CaddyAdmin, ACMECA: n.cfg.ACMECA, ACMECARoot: n.cfg.ACMECARoot})
	if err != nil {
		n.failCaddy("caddy_config_unbuildable", err)
		return
	}
	sum := configHash(want)
	if r := n.state.CaddyRejected; n.freshCaddy(r) && r.Hash == sum {
		n.caddyErr = r.Error
		return
	}
	current, err := n.caddy.Config(ctx)
	if err != nil {
		n.failCaddy("caddy_unreachable", err)
		return
	}
	if sameJSON(current, want) {
		n.acceptCaddy()
		return
	}
	if err := n.caddy.Load(ctx, want); err != nil {
		var rejected *CaddyRejectedError
		if !errors.As(err, &rejected) {
			n.failCaddy("caddy_unreachable", err)
			return
		}
		if rejected.Status < 400 || rejected.Status >= 500 {
			n.failCaddy("caddy_load_failed", err)
			return
		}
		msg := "caddy_config_rejected: " + truncate(rejected.Message, 300)
		n.state.CaddyRejected = &rejection{Hash: sum, Error: msg, At: n.now()}
		n.saveState()
		n.caddyErr = msg
		n.logger.Error("caddy_config_rejected", "config", sum[:12], "status", rejected.Status, "error", truncate(rejected.Message, 300))
		return
	}
	n.acceptCaddy()
	n.logger.Info("caddy_config_applied", "inbounds", len(applied), "config", sum[:12])
}

func (n *NodeConfig) acceptCaddy() {
	n.caddyErr = ""
	if n.state.CaddyRejected != nil {
		n.state.CaddyRejected = nil
		n.saveState()
	}
}

func (n *NodeConfig) failCaddy(code string, err error) {
	n.caddyErr = code + ": " + err.Error()
	n.logger.Error(code, "error", err.Error())
}

func truncate(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

func (n *NodeConfig) ensureXray(ctx context.Context, desired NodeDesired, want []byte, sum string, geoChanged time.Time) {
	if r := n.state.XrayRejected; n.freshXray(r) && r.Hash == sum {
		n.xrayErr = r.Error
		return
	}
	if err := n.undoInterrupted(); err != nil {
		n.failXray("xray_config_unwritable", err)
		return
	}
	disk, mtime, err := readConfigFile(n.cfg.XrayConfig)
	if err != nil {
		n.failXray("xray_config_unreadable", err)
		return
	}
	uptime, err := n.xray.Uptime(ctx)
	if err != nil {
		n.failXray("xray_unreachable", err)
		return
	}
	started := time.Now().Add(-uptime)
	reload := desired.Geo.managed() && len(n.geo.managed.pending) > 0
	if !reload && !n.interrupted && bytes.Equal(disk, want) && mtime.Before(started) && geoChanged.Before(started) {
		n.acceptXray(desired)
		return
	}
	if _, err := n.caddy.Config(ctx); err != nil {
		n.failXray("xray_apply_deferred", fmt.Errorf("caddy admin unreachable, its routes could not follow new xray ports: %w", err))
		return
	}
	if uptime < n.settle {
		n.logger.Info("xray_settling", "xray_uptime_sec", int64(uptime/time.Second))
		if !sleepCtx(ctx, n.settle-uptime) {
			return
		}
	}
	pid, err := n.proc.Find()
	if err != nil {
		n.failXray("xray_process_not_found", err)
		return
	}
	n.restartXray(ctx, desired, want, disk, sum, pid)
}

func (n *NodeConfig) restartXray(ctx context.Context, desired NodeDesired, want []byte, disk []byte, sum string, pid int) {
	path := n.cfg.XrayConfig
	prev := disk
	if prev == nil {
		frame, err := n.buildXray(n.input(NodeDesired{Inbounds: []Inbound{}}))
		if err != nil {
			n.failXray("xray_config_unwritable", err)
			return
		}
		prev = frame
	}
	if err := writeFileAtomic(previousPath(path), prev, xrayFileMode); err != nil {
		n.failXray("xray_config_unwritable", err)
		return
	}
	if err := writeFileAtomic(path, want, xrayFileMode); err != nil {
		n.failXray("xray_config_unwritable", errors.Join(err, n.restorePrevious()))
		return
	}
	started := time.Now()
	if err := n.proc.Terminate(pid); err != nil {
		n.failXray("xray_signal_failed", errors.Join(err, n.restorePrevious()))
		return
	}
	if n.waitRestarted(ctx, started) {
		if !n.acceptXray(desired) {
			n.rollbackXray(ctx, sum)
			return
		}
		if desired.Geo.managed() {
			n.geo.confirmReload()
		}
		n.confirmRestart()
		n.logger.Info("xray_config_applied", "inbounds", len(desired.Inbounds), "routing", desired.Routing != nil, "config", sum[:12], "restart_ms", time.Since(started).Milliseconds())
		return
	}
	if ctx.Err() != nil {
		return
	}
	n.rollbackXray(ctx, sum)
}

func (n *NodeConfig) rollbackXray(ctx context.Context, sum string) {
	msg := fmt.Sprintf("xray_config_rejected: xray did not come up with the new config within %s", n.restartWait)
	if err := n.restorePrevious(); err != nil {
		n.failXray("xray_config_restore_failed", err)
		return
	}
	if n.geo != nil && n.geo.Restore(n.geoNames, "xray did not come up with this file, the previous one is back") {
		msg += "; new geo bases were rolled back"
	}
	started := time.Now()
	if pid, err := n.proc.Find(); err == nil {
		_ = n.proc.Terminate(pid)
	}
	back := n.waitRestarted(ctx, started)
	if !back {
		n.rejectXray(sum, fmt.Sprintf("xray_restart_failed: xray did not come up within %s, neither with the new config nor after the rollback", n.restartWait))
		n.logger.Error("xray_config_unconfirmed", "config", sum[:12])
		return
	}
	n.confirmRestart()
	n.rejectXray(sum, msg)
	n.logger.Error("xray_config_rejected", "config", sum[:12], "xray_back", back)
}

func (n *NodeConfig) confirmRestart() {
	path := n.cfg.XrayConfig
	_ = os.Remove(previousPath(path))
	_ = os.Remove(path + ".rollback")
	_ = syncDir(filepath.Dir(path))
	n.interrupted = false
}

func (n *NodeConfig) restorePrevious() error {
	path := n.cfg.XrayConfig
	if err := writeFileAtomic(path+".rollback", nil, stateFileMode); err != nil {
		return err
	}
	n.interrupted = true
	return publishSynced(previousPath(path), path)
}

func (n *NodeConfig) undoInterrupted() error {
	path := n.cfg.XrayConfig
	if _, err := os.Stat(previousPath(path)); err == nil {
		n.logger.Warn("xray_config_apply_interrupted")
		return n.restorePrevious()
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if _, err := os.Stat(path + ".rollback"); err == nil {
		n.interrupted = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (n *NodeConfig) waitRestarted(ctx context.Context, since time.Time) bool {
	deadline := time.Now().Add(n.restartWait)
	for {
		if up, err := n.xray.Uptime(ctx); err == nil && up < time.Since(since) {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		if !sleepCtx(ctx, n.poll) {
			return false
		}
	}
}

func (n *NodeConfig) acceptXray(desired NodeDesired) bool {
	if !desired.Geo.managed() {
		desired.Geo = nil
	}
	if !reflect.DeepEqual(n.state.desired(), desired) || n.state.XrayRejected != nil {
		next := n.state
		next.Applied = slices.Clone(desired.Inbounds)
		next.AppliedRouting = desired.Routing
		next.AppliedServiceKeys = slices.Clone(desired.ServiceKeys)
		next.AppliedEgress = desired.Egress
		if !reflect.DeepEqual(next.AppliedGeo, desired.Geo) {
			next.PreviousGeo = next.AppliedGeo
			if n.geo != nil {
				n.geo.collect = true
			}
		}
		next.AppliedGeo = desired.Geo
		next.XrayRejected = nil
		if err := writeJSONAtomic(n.cfg.NodeStatePath, next); err != nil {
			n.failXray("node_state_save_failed", err)
			return false
		}
		if n.state.Applied != nil && !reflect.DeepEqual(n.state.AppliedEgress, desired.Egress) {
			n.egressAt = time.Now()
		}
		n.state = next
	}
	if n.geo != nil {
		n.geo.Commit(n.geoNames)
		n.geo.mu.Lock()
		n.geo.applied = desired.Geo
		n.geo.mu.Unlock()
	}
	n.xrayErr = ""
	n.settled = true
	return true
}

func (n *NodeConfig) failXray(code string, err error) {
	n.xrayErr = code + ": " + err.Error()
	n.logger.Error(code, "error", err.Error())
}

func (n *NodeConfig) saveState() {
	if err := writeJSONAtomic(n.cfg.NodeStatePath, n.state); err != nil {
		n.logger.Error("node_state_save_failed", "error", err.Error())
	}
}

func readConfigFile(path string) ([]byte, time.Time, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, time.Time{}, nil
	}
	if err != nil {
		return nil, time.Time{}, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, time.Time{}, err
	}
	return data, info.ModTime(), nil
}

func previousPath(path string) string {
	return path + ".previous"
}

func configHash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
