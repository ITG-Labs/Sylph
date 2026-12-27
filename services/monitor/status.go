package monitor

import (
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ITG-Labs/sylph/pkg/telemetry"
	"github.com/google/uuid"
)

type observation struct {
	Status string     `json:"status"`
	Source string     `json:"source"`
	At     *time.Time `json:"observed_at"`
	Reason string     `json:"reason"`
}

func observed(status, source string, at time.Time, reason string) observation {
	return observation{status, source, optionalTime(at), reason}
}

func optionalTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	utc := t.UTC()
	return &utc
}

type coreView struct {
	state      *State
	at         time.Time
	link       observation
	incomplete bool
}

type storageView struct {
	Signal observation   `json:"signal"`
	Health StorageHealth `json:"health"`
}

type liveStatus struct {
	mu      sync.Mutex
	core    coreView
	storage map[string]storageView
	local   map[string]time.Time
	gap     time.Time
	lost    uint64
}

func (l *liveStatus) observeCore(at time.Time, st *State, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err == errInvalidData {
		l.core.link = observed("unknown", "monitor", at, "invalid_data")
		l.core.incomplete = true
		return
	}
	if err != nil || st == nil {
		l.core.link = observed("down", "monitor", at, "unreachable")
		l.core.incomplete = true
		return
	}
	l.core.link = observed("up", "monitor", at, "")
	if !st.GeneratedAt.IsZero() {
		at = st.GeneratedAt.UTC()
	}
	l.core.incomplete = st.Problems == nil || at.Before(l.core.at)
	if !l.core.incomplete {
		l.core.state, l.core.at = st, at
	}
}

func (l *liveStatus) view(now time.Time, interval time.Duration) coreView {
	l.mu.Lock()
	defer l.mu.Unlock()
	c := l.core
	if c.link.Status == "" {
		c.link = observed("unknown", "monitor", time.Time{}, "no_data")
	}
	if c.state == nil {
		c.state = &State{}
		c.incomplete = true
	}
	if now.Sub(c.at) > interval+interval/2 {
		c.incomplete = true
	}
	return c
}

type binding struct {
	Role string `json:"role"`
	CN   string `json:"cn"`
}

type inventory struct {
	hosts      []object
	containers []object
	bindings   map[binding]string
}

func containerID(host, key string) string {
	return uuid.NewSHA1(uuid.NameSpaceURL, []byte("sylph:container:"+host+":"+key)).String()
}

func (a *administration) inventory(ctx context.Context, host string, now time.Time) (inventory, error) {
	db := a.engine.reg.db
	out := inventory{bindings: map[binding]string{}}
	byHost := map[string][]binding{}
	rows, err := db.QueryContext(ctx, "SELECT host_id,role,cn FROM bindings ORDER BY role,cn")
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var b binding
		if err := rows.Scan(&id, &b.Role, &b.CN); err != nil {
			return out, err
		}
		byHost[id] = append(byHost[id], b)
		out.bindings[b] = id
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	rows, err = db.QueryContext(ctx, `SELECT h.id,h.name,h.location,h.status,h.logs_allowed,h.generation,l.state,k.seen_at,
		(SELECT min(expires_at) FROM credentials c WHERE c.host_id=h.id AND c.generation=h.generation AND revoked_at IS NULL)
		FROM hosts h LEFT JOIN collector_live l ON h.id=l.host_id AND h.generation=l.generation AND h.status='active'
		LEFT JOIN collector_contact k ON h.id=k.host_id AND h.generation=k.generation AND h.status='active'
		WHERE ?='' OR h.id=? ORDER BY h.id`, host, host)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, name, location, status string
		var logs bool
		var generation int64
		var data []byte
		var expires, contact sql.NullInt64
		if err := rows.Scan(&id, &name, &location, &status, &logs, &generation, &data, &contact, &expires); err != nil {
			return out, err
		}
		var state CollectorState
		if data != nil {
			if err := json.Unmarshal(data, &state); err != nil {
				return out, err
			}
		}
		stale := state.SeenAt.IsZero() || now.Sub(state.SeenAt) > 30*time.Second
		seen := state.lastContact(contact)
		link := observed("up", "collector", seen, "")
		if status != "active" {
			link = observed(status, "registry", now, status)
		} else if seen.IsZero() {
			link = observed("unknown", "collector", seen, "no_data")
		} else if now.Sub(seen) > 30*time.Second {
			link = observed("stale", "collector", seen, "missing_samples")
		}
		h := object{"id": id, "name": name, "location": location, "status": status, "generation": generation, "logs_allowed": logs,
			"bindings": byHost[id], "collector": link, "seen_at": optionalTime(seen), "observed_at": optionalTime(state.Batch.At), "stale": stale,
			"inventory_at": optionalTime(state.InventoryAt), "container_count": len(state.Inventory)}
		if expires.Valid {
			h["expires_at"] = time.Unix(expires.Int64, 0).UTC()
		}
		samples := map[string][]telemetry.Sample{}
		for _, s := range state.Batch.Samples {
			samples[s.Container] = append(samples[s.Container], s)
		}
		h["samples"] = samples[""]
		var sources []telemetry.Event
		for _, ev := range state.Batch.Events {
			switch ev.Kind {
			case "collector":
				for k, v := range ev.Fields {
					h[k] = v
				}
			case "source_status":
				sources = append(sources, ev)
			}
		}
		h["sources"] = sources
		partial := state.InventoryAt.IsZero() || !state.InventoryAt.Equal(state.Batch.At) || sourceStatus(state.Batch, "docker", "") != "ok"
		h["inventory_stale"] = partial || stale
		out.hosts = append(out.hosts, h)
		for _, ev := range state.Inventory {
			f := ev.Fields
			c := object{"id": containerID(id, ev.Container), "host_id": id, "container": ev.Container, "fields": f,
				"observed_at": state.InventoryAt.UTC(), "stale": partial || stale,
				"logs_allowed": logs && f["trusted"] == "true" && f["logs"] == "eligible" && telemetry.ValidService(f["service"])}
			if !partial {
				c["samples"] = samples[ev.Container]
			}
			out.containers = append(out.containers, c)
		}
	}
	return out, rows.Err()
}

func (inv inventory) process(host, role string) observation {
	result := observed("unknown", "docker", time.Time{}, "unbound")
	if host == "" {
		return result
	}
	result.Reason = "no_data"
	found := false
	for _, c := range inv.containers {
		f := c["fields"].(map[string]string)
		if c["host_id"] != host || f["trusted"] != "true" || f["service"] != role || f["one_shot"] == "true" {
			continue
		}
		if found {
			return observed("unknown", "docker", time.Time{}, "ambiguous")
		}
		found = true
		at := c["observed_at"].(time.Time)
		result = observed(f["state"], "docker", at, f["health"])
		if c["stale"] == true {
			result = observed("unknown", "docker", at, "stale")
		}
	}
	return result
}

func serviceID(role, cn string) string {
	return uuid.NewSHA1(uuid.NameSpaceURL, []byte("sylph:service:"+role+":"+cn)).String()
}

func (a *administration) services(ctx context.Context, inv inventory, core coreView, filter string, now time.Time) ([]object, error) {
	checks, err := a.checks(ctx, now)
	if err != nil {
		return nil, err
	}
	byID := map[string]checkView{}
	for _, c := range checks {
		byID[c.ID] = c
	}
	links := map[string]checkView{}
	rows, err := a.engine.reg.db.QueryContext(ctx, `SELECT source,data FROM incident_snapshots WHERE source GLOB 'service-probe:*'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var source, check string
		if err := rows.Scan(&source, &check); err != nil {
			return nil, err
		}
		if v, ok := byID[check]; ok {
			links[strings.TrimPrefix(source, "service-probe:")] = v
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []object
	services := make(map[binding]Service, len(inv.bindings)+len(core.state.Services))
	for b := range inv.bindings {
		services[b] = Service{Role: b.Role, CertCN: b.CN}
	}
	for _, s := range core.state.Services {
		services[binding{s.Role, s.CertCN}] = s
	}
	if core.state.Core.Version != "" {
		b := binding{"core", "core"}
		s := services[b]
		s.Role, s.CertCN = b.Role, b.CN
		s.Version, s.CertNotAfter = core.state.Core.Version, core.state.Core.CertNotAfter
		services[b] = s
	}
	for b, s := range services {
		host := inv.bindings[b]
		if filter != "" && filter != host {
			continue
		}
		hb := observed("unknown", "core", time.Time{}, "no_heartbeat")
		request := observed("unknown", "core", time.Time{}, "no_data")
		if !s.LastSeen.IsZero() {
			hb = observed("down", "core", s.LastSeen, "no_heartbeat")
			if s.Alive {
				hb = observed("up", "core", s.LastSeen, "")
			}
		}
		if s.LastRequestAt != nil {
			request = observed("up", "core", *s.LastRequestAt, "")
		}
		id := serviceID(s.Role, s.CertCN)
		item := object{"id": id, "role": s.Role, "cert_cn": s.CertCN, "host_id": host, "version": s.Version, "last_seen": optionalTime(s.LastSeen),
			"last_request_at": s.LastRequestAt, "cert_not_after": s.CertNotAfter, "observed_at": optionalTime(core.at), "stale": core.incomplete,
			"process": inv.process(host, s.Role), "heartbeat": hb, "request": request, "external": observed("unknown", "probe", time.Time{}, "unbound")}
		if !s.LastSeen.IsZero() {
			item["uptime_sec"] = s.UptimeSec
		}
		if v, ok := links[id]; ok && host != "" {
			item["check_id"], item["external"], item["external_stale"] = v.ID, v.Signal, v.Stale
			item["availability"], item["coverage"] = v.Availability, v.Coverage
		}
		out = append(out, item)
	}
	slices.SortFunc(out, func(a, b object) int { return strings.Compare(a["id"].(string), b["id"].(string)) })
	return out, nil
}

func (a *administration) certificates(inv inventory, core coreView, filter string, now time.Time) []object {
	var out []object
	add := func(id, host, issuer, source string, expiry, at time.Time, stale bool) {
		if filter != "" && filter != host {
			return
		}
		status := "valid"
		if !expiry.After(now) {
			status = "expired"
		}
		out = append(out, object{"id": id, "host_id": host, "issuer": issuer, "expires_at": expiry.UTC(), "signal": observed(status, source, at, ""), "stale": stale})
	}
	deadlines := coreDeadlines(core.state)
	for _, key := range slices.Sorted(maps.Keys(deadlines)) {
		host := ""
		for _, s := range core.state.Services {
			if key == "cert:service:"+s.CertCN {
				host = inv.bindings[binding{s.Role, s.CertCN}]
			}
		}
		if key == "cert:core" {
			host = inv.bindings[binding{"core", "core"}]
		}
		if strings.HasPrefix(key, "cert:node:") {
			host = inv.bindings[binding{"agent", strings.TrimPrefix(key, "cert:node:")}]
		}
		add(key, host, "Sylph CA", "core", deadlines[key], core.at, core.incomplete)
	}
	for _, key := range slices.Sorted(maps.Keys(a.live.local)) {
		issuer := "Sylph CA"
		if key == "collector-ca" {
			issuer = "Collector CA"
		}
		add(key, "", issuer, "monitor", a.live.local[key], now, false)
	}
	for _, h := range inv.hosts {
		if expiry, ok := h["expires_at"].(time.Time); ok {
			host := h["id"].(string)
			add("collector:"+host, host, "Collector CA", "registry", expiry, now, false)
		}
	}
	return out
}

type checkView struct {
	ProbeState
	Signal       observation `json:"signal"`
	Availability *float64    `json:"availability"`
	Coverage     float64     `json:"coverage"`
	Stale        bool        `json:"stale"`
}

func (a *administration) checks(ctx context.Context, now time.Time) ([]checkView, error) {
	list, err := a.runner.List(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]checkView, 0, len(list))
	for _, p := range list {
		v := checkView{ProbeState: p, Signal: observed("unknown", "probe", time.Time{}, "no_data")}
		if p.Last != nil {
			v.Signal = observed(p.Last.Status, "probe", p.Last.At, p.Last.Reason)
			v.Stale = now.After(p.due().Add(time.Duration(p.TimeoutSec) * time.Second))
		}
		if !p.Enabled {
			v.Signal.Status, v.Signal.Reason, v.Stale = "paused", "disabled", false
		}
		var success, total, covered int
		for _, d := range p.Days {
			success += d.Successful
			total += d.Executed
			covered += min(d.CoveredSec, max(0, int(now.Sub(d.From).Seconds())))
		}
		if total > 0 {
			ratio := float64(success) / float64(total)
			v.Availability = &ratio
		}
		v.Coverage = float64(covered) / now.Sub(p.Days[0].From).Seconds()
		out = append(out, v)
	}
	return out, nil
}
