package monitor

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ITG-Labs/sylph/pkg/telemetry"
)

type Rule struct {
	ID        string `json:"id"`
	Enabled   bool   `json:"enabled"`
	Threshold int    `json:"threshold"`
	DelaySec  int    `json:"delay_sec"`
}

func (r Rule) valid() bool {
	if r.DelaySec < 0 || r.DelaySec > 86400 {
		return false
	}
	switch r.ID {
	case "cpu", "memory", "disk":
		return r.Threshold > 0 && r.Threshold < 100
	case "silence", "unhealthy":
		return r.Threshold == 0 && r.DelaySec > 0
	case "restarts":
		return r.Threshold > 0 && r.Threshold <= 100 && r.DelaySec > 0
	case "certificate":
		return r.Threshold > 0 && r.Threshold <= 365*24 && r.DelaySec == 0
	case "collector_cert":
		return r.Threshold > 0 && r.Threshold < 7*24 && r.DelaySec == 0
	case "exit", "oom", "renewal", "third_party":
		return r.Threshold == 0 && r.DelaySec == 0
	}
	return false
}

type rules map[string]Rule

func readRules(ctx context.Context, tx *sql.Tx) (rules, error) {
	rows, err := tx.QueryContext(ctx, "SELECT id,enabled,threshold,delay_sec FROM incident_rules")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := rules{}
	for rows.Next() {
		var r Rule
		if err := rows.Scan(&r.ID, &r.Enabled, &r.Threshold, &r.DelaySec); err != nil {
			return nil, err
		}
		if !r.valid() {
			return nil, errInvalidData
		}
		out[r.ID] = r
	}
	return out, rows.Err()
}

func (e *Engine) Rules(ctx context.Context) ([]Rule, error) {
	var list []Rule
	err := e.write(ctx, func(tx *sql.Tx) error {
		all, err := readRules(ctx, tx)
		if err != nil {
			return err
		}
		for _, r := range all {
			list = append(list, r)
		}
		return nil
	})
	slices.SortFunc(list, func(a, b Rule) int { return strings.Compare(a.ID, b.ID) })
	return list, err
}

func (e *Engine) SetRule(ctx context.Context, actor string, r Rule) error {
	_, err := e.setRule(ctx, actor, r, 0)
	return err
}

type versionedRule struct {
	Rule
	Revision int64
}

func ruleRevision(ctx context.Context, tx *sql.Tx, id string) (int64, error) {
	var rev int64
	err := tx.QueryRowContext(ctx, `SELECT coalesce((SELECT cursor FROM incident_snapshots WHERE source=?),1)`, "rule-revision:"+id).Scan(&rev)
	return rev, err
}

func (e *Engine) setRule(ctx context.Context, actor string, r Rule, revision int64) (versionedRule, error) {
	if !validText(actor, 64) || !r.valid() {
		if !validText(actor, 64) {
			actor = "unknown"
		}
		if err := e.reg.Ready(ctx); err != nil {
			return versionedRule{}, err
		}
		if err := e.reg.auditDenial(ctx, actor, "rule"); err != nil {
			return versionedRule{}, err
		}
		return versionedRule{}, errInvalidData
	}
	var result versionedRule
	var conflict bool
	err := e.write(ctx, func(tx *sql.Tx) error {
		old, err := readRules(ctx, tx)
		if err != nil {
			return err
		}
		if _, ok := old[r.ID]; !ok {
			return errInvalidData
		}
		current, err := ruleRevision(ctx, tx, r.ID)
		if err != nil {
			return err
		}
		if revision != 0 && current != revision {
			conflict = true
			_, err = tx.ExecContext(ctx, insertAudit, e.reg.now().Unix(), actor, "rule", r.ID, "denied")
			return err
		}
		if old[r.ID] != r {
			current++
			if _, err := tx.ExecContext(ctx, `INSERT INTO incident_snapshots(source,at,complete,cursor,data) VALUES(?,?,1,?,?)
				ON CONFLICT(source) DO UPDATE SET at=excluded.at,cursor=excluded.cursor`, "rule-revision:"+r.ID, e.reg.now().UnixNano(), current, []byte("{}")); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "UPDATE incident_rules SET enabled=?,threshold=?,delay_sec=? WHERE id=?", r.Enabled, r.Threshold, r.DelaySec, r.ID); err != nil {
				return err
			}
			if err := e.resetRule(ctx, tx, r); err != nil {
				return err
			}
		}
		result = versionedRule{r, current}
		_, err = tx.ExecContext(ctx, insertAudit, e.reg.now().Unix(), actor, "rule", r.ID, "ok")
		return err
	})
	if err != nil {
		return versionedRule{}, err
	}
	if conflict {
		return versionedRule{}, errMismatch
	}
	return result, nil
}

func (e *Engine) resetRule(ctx context.Context, tx *sql.Tx, r Rule) error {
	rows, err := tx.QueryContext(ctx, `SELECT source FROM incident_snapshots WHERE source GLOB 'host:*'
		OR source GLOB 'collector:*' OR source GLOB 'certificate:*' OR (source='core' AND ?='certificate')`, r.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var sources []string
	for rows.Next() {
		var source string
		if err := rows.Scan(&source); err != nil {
			return err
		}
		sources = append(sources, source)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, source := range sources {
		st, err := loadSource(ctx, tx, source)
		if err != nil {
			return err
		}
		for key, item := range st.Tracker.entries {
			external := r.ID == "third_party" && isContainerRule(item.Problem.Category) && st.Containers[item.Problem.Key].External
			coreCert := source == "core" && item.Problem.Category == "cert"
			if item.Problem.Category != r.ID && !external && !coreCert {
				continue
			}
			if r.Enabled && item.SentLevel > 0 {
				continue
			}
			if err := e.closeEntry(ctx, tx, source, item, "disabled"); err != nil {
				return err
			}
			delete(st.Tracker.entries, key)
		}
		if r.ID == "restarts" || r.ID == "third_party" {
			for key, w := range st.Containers {
				if r.ID == "restarts" {
					w.Restarts = nil
					w.Counter = nil
					st.Containers[key] = w
				} else if w.External {
					delete(st.Containers, key)
				}
			}
		}
		if err := st.save(ctx, tx, source); err != nil {
			return err
		}
	}
	return nil
}

func certificateProblem(r Rule, object, name string, at, expires time.Time) []Problem {
	if !r.Enabled || expires.Sub(at) >= time.Duration(r.Threshold)*time.Hour {
		return nil
	}
	p := Problem{Key: object, Category: r.ID, Level: 1, Text: fmt.Sprintf("Сертификат %s истекает %s", name, expires.UTC().Format(time.RFC3339))}
	if !expires.After(at) {
		p.Level = 2
		p.Text = "Сертификат " + name + " истёк"
	}
	return []Problem{p}
}

func (e *Engine) ObserveCertificate(ctx context.Context, id string, expires time.Time) error {
	if !validText(id, 200) {
		return errInvalidData
	}
	return e.write(ctx, func(tx *sql.Tx) error {
		all, err := readRules(ctx, tx)
		if err != nil {
			return err
		}
		now := e.reg.now().UTC()
		return e.observeTx(ctx, tx, Snapshot{"certificate:" + id, now, !expires.IsZero(), certificateProblem(all["certificate"], id, id, now, expires)}, false)
	})
}

func coreDeadlines(state *State) map[string]time.Time {
	out := map[string]time.Time{}
	if state == nil {
		return out
	}
	add := func(key string, expiry *time.Time) {
		if expiry != nil && !expiry.IsZero() {
			out[key] = *expiry
		}
	}
	add("cert:core", state.Core.CertNotAfter)
	add("cert:ca", state.Core.CANotAfter)
	for _, service := range state.Services {
		if service.CertCN != "" {
			add("cert:service:"+service.CertCN, service.CertNotAfter)
		}
	}
	for key, expiry := range state.CertificateExpiries {
		if strings.HasPrefix(key, "cert:") {
			add(key, &expiry)
		}
	}
	return out
}

func (e *Engine) observeCoreTx(ctx context.Context, tx *sql.Tx, s Snapshot, silent bool, state *State) error {
	st, err := loadSource(ctx, tx, s.Source)
	if err != nil || s.At.UnixNano() <= st.at && st.at != 0 {
		return err
	}
	if !s.Complete {
		return e.apply(ctx, tx, &st, s, silent, nil)
	}
	if state != nil {
		if err := cacheCore(ctx, tx, s.At, state); err != nil {
			return err
		}
	}
	all, err := readRules(ctx, tx)
	if err != nil {
		return err
	}
	s, absent := coreCertificates(s, state, st, all["certificate"])
	return e.apply(ctx, tx, &st, s, silent, absent)
}

func coreCertificates(s Snapshot, state *State, st sourceState, r Rule) (Snapshot, map[string]string) {
	deadlines := coreDeadlines(state)
	absent := map[string]string{}
	for key, item := range st.Tracker.entries {
		if item.Problem.Category != "cert" {
			continue
		}
		if !r.Enabled {
			absent[key] = "disabled"
		} else if deadlines[item.Problem.Key].IsZero() {
			absent[key] = "unknown"
		}
	}
	upstream := map[string]Problem{}
	problems := make([]Problem, 0, len(s.Problems))
	for _, p := range s.Problems {
		if p.Category == "cert" {
			upstream[p.Key] = p
		} else {
			problems = append(problems, p)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(deadlines)) {
		expiry := deadlines[key]
		warning := certificateProblem(r, key, key, s.At, expiry)
		if len(warning) == 0 {
			continue
		}
		p, ok := upstream[key]
		if !ok {
			p = warning[0]
			p.Category = "cert"
			if !expiry.After(s.At) {
				p.Level = 3
			} else if expiry.Sub(s.At) <= 7*24*time.Hour {
				p.Level = 2
			}
		}
		problems = append(problems, p)
	}
	s.Problems = problems
	return s, absent
}

func (e *Engine) EvaluateCollector(ctx context.Context, host string) error {
	return e.write(ctx, func(tx *sql.Tx) error {
		return e.evaluateCollectorTx(ctx, tx, host)
	})
}

func (e *Engine) evaluateCollectorTx(ctx context.Context, tx *sql.Tx, host string) error {
	var name, status string
	var generation uint64
	var data []byte
	var expires, contact sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT h.name,h.status,h.generation,l.state,k.seen_at,
			(SELECT min(c.expires_at) FROM credentials c WHERE c.host_id=h.id AND c.generation=h.generation
			 AND c.revoked_at IS NULL AND (c.request_id IS NULL OR EXISTS (SELECT 1 FROM requests r WHERE r.id=c.request_id AND r.status='issued')))
			FROM hosts h LEFT JOIN collector_live l ON l.host_id=h.id AND l.generation=h.generation
			LEFT JOIN collector_contact k ON k.host_id=h.id AND k.generation=h.generation WHERE h.id=?`, host).
		Scan(&name, &status, &generation, &data, &contact, &expires)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	measurements, link := "host:"+host, "collector:"+host
	if status != "active" || !expires.Valid {
		reason := "disabled"
		if errors.Is(err, sql.ErrNoRows) {
			reason = "deleted"
		}
		if err := e.closeSourceTx(ctx, tx, measurements, reason); err != nil {
			return err
		}
		return e.closeSourceTx(ctx, tx, link, reason)
	}
	all, err := readRules(ctx, tx)
	if err != nil {
		return err
	}
	var live CollectorState
	if data != nil {
		if err := json.Unmarshal(data, &live); err != nil {
			return err
		}
	}
	now := e.reg.now().UTC()
	until := time.Unix(expires.Int64, 0).UTC()
	last := live.lastContact(contact)
	if last.IsZero() {
		last = until.Add(-7 * 24 * time.Hour)
	}
	st, err := loadSource(ctx, tx, link)
	if err != nil {
		return err
	}
	if st.Generation != 0 && st.Generation != generation {
		if err := e.closeSourceTx(ctx, tx, measurements, "disabled"); err != nil {
			return err
		}
		if err := e.closeSourceTx(ctx, tx, link, "disabled"); err != nil {
			return err
		}
		st = newSourceState()
	}
	st.Generation = generation
	if now.UnixNano() > st.at {
		problems := certificateProblem(all["collector_cert"], host, "Collector "+name, now, until)
		silence := all["silence"]
		if silence.Enabled && now.Sub(last) >= time.Duration(silence.DelaySec)*time.Second {
			problems = append(problems, Problem{Key: host, Category: "silence", Level: 2, Since: &last, Text: name + ": нет связи с Collector"})
		}
		if err := e.apply(ctx, tx, &st, Snapshot{link, now, true, problems}, false, nil); err != nil {
			return err
		}
	}
	if data == nil || now.Sub(live.SeenAt) > 30*time.Second {
		return nil
	}
	st, err = loadSource(ctx, tx, measurements)
	if err != nil || live.Batch.At.UnixNano() <= st.at {
		return err
	}
	frame := evaluation{rules: all, known: map[signal]bool{}, name: name}
	frame.metrics(host, live.Batch)
	frame.docker(&st, live)
	absent := map[string]string{}
	for key, item := range st.Tracker.entries {
		p := item.Problem
		if frame.known[signal{p.Category, p.Key}] {
			continue
		}
		absent[key] = "unknown"
		if sourceStatus(live.Batch, p.Category, p.Key) == "disabled" {
			absent[key] = "disabled"
		}
		if isContainerRule(p.Category) {
			if sourceStatus(live.Batch, "docker", "") == "disabled" {
				absent[key] = "disabled"
			} else if _, ok := st.Containers[p.Key]; frame.dockerComplete && !ok {
				absent[key] = "deleted"
			}
		}
	}
	return e.apply(ctx, tx, &st, Snapshot{measurements, live.Batch.At, true, frame.problems}, false, absent)
}

type signal struct{ rule, object string }

type evaluation struct {
	rules          rules
	name           string
	known          map[signal]bool
	problems       []Problem
	dockerComplete bool
}

func (f *evaluation) check(rule, object string, bad bool, text string) {
	r := f.rules[rule]
	f.known[signal{rule, object}] = true
	if !r.Enabled || !bad {
		return
	}
	p := Problem{Key: object, Category: rule, Level: 1, Text: f.name + ": " + text, DelaySec: r.DelaySec}
	if rule == "restarts" {
		p.DelaySec = 0
	}
	if rule == "exit" || rule == "oom" {
		p.Level = 2
	}
	f.problems = append(f.problems, p)
}

func sourceStatus(b telemetry.Batch, source, device string) string {
	for _, ev := range b.Events {
		if ev.Kind == "source_status" && ev.Fields["source"] == source && ev.Fields["status"] != "ok" &&
			(ev.Fields["device"] == "" || ev.Fields["device"] == device) && ev.Container == "" {
			return ev.Fields["status"]
		}
	}
	return "ok"
}

func (f *evaluation) metrics(host string, b telemetry.Batch) {
	for _, s := range b.Samples {
		var id, label string
		object := host
		switch s.Metric {
		case "cpu_percent":
			id, label = "cpu", "CPU"
		case "memory_used_percent":
			id, label = "memory", "RAM"
		case "disk_used_percent":
			id, label, object = "disk", "диск "+s.Device, s.Device
		default:
			continue
		}
		if sourceStatus(b, id, s.Device) == "ok" {
			f.check(id, object, s.Value > float64(f.rules[id].Threshold), fmt.Sprintf("%s %.1f%%", label, s.Value))
		}
	}
	for _, ev := range b.Events {
		if ev.Kind == "collector" {
			state := ev.Fields["renewal"]
			if state == "failed" || state == "ok" {
				f.check("renewal", host, state == "failed", "не удалось продлить сертификат Collector")
			}
		}
	}
}

type containerWindow struct {
	External  bool
	Instance  string
	Stopped   bool   `json:",omitempty"`
	StartedAt string `json:",omitempty"`
	Counter   *uint64
	Restarts  []time.Time
}

func (w *containerWindow) transitions(fields map[string]string, events []telemetry.Event) (bool, bool, []time.Time) {
	slices.SortStableFunc(events, func(a, b telemetry.Event) int { return a.At.Compare(b.At) })
	if started := fields["started_at"]; started != "" {
		if started != w.StartedAt {
			w.Stopped = false
		}
		w.StartedAt = started
	}
	oom := fields["oom"] == "true"
	var unexpected, exited, beforeStart, sawExit, crashed bool
	var restarts []time.Time
	for _, ev := range events {
		if instance := ev.Fields["instance"]; instance != "" && instance != w.Instance {
			continue
		}
		switch ev.Kind {
		case "stop":
			w.Stopped = true
		case "exit":
			unexpected = unexpected || exited && (!w.Stopped || crashed)
			switch ev.Fields["exit_code"] {
			case "", "0", "137", "143":
				crashed = false
			default:
				crashed = true
			}
			exited, sawExit = true, true
		case "start":
			unexpected = unexpected || beforeStart || crashed
			beforeStart = exited && !w.Stopped
			w.Stopped, exited, crashed = false, false, false
		case "restart":
			restarts = append(restarts, ev.At)
			if exited {
				w.Stopped = true
			} else {
				beforeStart = false
			}
		case "oom":
			oom = true
		}
	}
	state := fields["state"]
	if crashed || oom || state == "dead" {
		w.Stopped = false
	}
	exit := unexpected || beforeStart || state == "dead" || (exited || state == "exited") && !w.Stopped || oom && sawExit
	if state == "running" {
		w.Stopped = false
	}
	return exit, oom, restarts
}

func isContainerRule(id string) bool {
	return id == "exit" || id == "oom" || id == "unhealthy" || id == "restarts"
}

func (f *evaluation) docker(st *sourceState, live CollectorState) {
	b := live.Batch
	if !live.InventoryAt.Equal(b.At) || sourceStatus(b, "docker", "") != "ok" {
		for id, w := range st.Containers {
			w.Counter = nil
			st.Containers[id] = w
		}
		return
	}
	f.dockerComplete = true
	events := map[string][]telemetry.Event{}
	for _, ev := range b.Events {
		switch ev.Kind {
		case "exit", "oom", "restart", "start", "stop":
			events[ev.Container] = append(events[ev.Container], ev)
		}
	}
	windows := map[string]containerWindow{}
	for _, c := range live.Inventory {
		fields, id := c.Fields, c.Container
		external := fields["trusted"] != "true"
		if fields["one_shot"] == "true" || external && !f.rules["third_party"].Enabled {
			continue
		}
		w := st.Containers[id]
		if w.Instance != fields["instance"] || w.External != external {
			w = containerWindow{External: external, Instance: fields["instance"]}
		}
		exit, oom, restarts := w.transitions(fields, events[id])
		if exit || fields["state"] != "unknown" {
			f.check("exit", id, exit, id+": неожиданный выход")
		}
		if oom || fields["oom"] == "false" {
			f.check("oom", id, oom, id+": OOM")
		}
		if health := fields["health"]; health != "" && health != "unknown" {
			f.check("unhealthy", id, health == "unhealthy", id+": unhealthy")
		}
		if f.rules["restarts"].Enabled {
			f.restarts(&w, c, restarts, b.At, b.At.Sub(time.Unix(0, st.at)) <= 15*time.Second)
		}
		windows[id] = w
	}
	st.Containers = windows
}

func (f *evaluation) restarts(w *containerWindow, c telemetry.Event, events []time.Time, at time.Time, continuous bool) {
	r := f.rules["restarts"]
	count, err := strconv.ParseUint(c.Fields["restarts"], 10, 64)
	if err == nil {
		if continuous && w.Counter != nil && count > *w.Counter {
			n := min(count-*w.Counter, uint64(r.Threshold))
			for uint64(len(events)) < n {
				events = append(events, at)
			}
		}
		w.Counter = &count
	} else {
		w.Counter = nil
	}
	w.Restarts = append(w.Restarts, events...)
	cutoff := at.Add(-time.Duration(r.DelaySec) * time.Second)
	w.Restarts = slices.DeleteFunc(w.Restarts, func(t time.Time) bool { return t.Before(cutoff) })
	slices.SortFunc(w.Restarts, time.Time.Compare)
	if len(w.Restarts) > r.Threshold {
		w.Restarts = w.Restarts[len(w.Restarts)-r.Threshold:]
	}
	if err == nil || len(events) > 0 {
		f.check("restarts", c.Container, len(w.Restarts) >= r.Threshold, c.Container+": частые перезапуски")
	}
}
