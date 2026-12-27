package monitor

import (
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const adminPage = 100

func page[T any](items []T, offset int, now time.Time, stale bool) object {
	start := min(len(items), offset)
	end := min(len(items), start+adminPage)
	if items == nil {
		items = []T{}
	}
	next := ""
	if end < len(items) {
		next = strconv.Itoa(end)
	}
	return object{"items": items[start:end], "observed_at": now, "stale": stale, "next_cursor": next}
}

func (a *administration) read(ctx context.Context, path, id string, q url.Values) (any, error) {
	for _, k := range []string{"host_id", "check_id", "target"} {
		if q.Has(k) && !validUUID(q.Get(k)) {
			return nil, errInvalidData
		}
	}
	offset := 0
	if q.Has("cursor") {
		n, err := strconv.Atoi(q.Get("cursor"))
		if err != nil || n < 1 || n > 10000000 || n%adminPage != 0 {
			return nil, errInvalidData
		}
		offset = n
	}
	now := a.engine.reg.now().UTC()
	host := q.Get("host_id")
	switch path {
	case "rules":
		items, err := a.rules(ctx)
		return page(items, offset, now, false), err
	case "checks":
		items, err := a.checks(ctx, now)
		return page(items, offset, now, false), err
	case "audit", "incidents", "incidents/{id}":
		return a.history(ctx, path, id, q, now, offset)
	case "hosts/{id}":
		host = id
	}
	inv, err := a.inventory(ctx, host, now)
	if err != nil {
		return nil, err
	}
	core := a.live.view(now, a.engine.interval)
	switch path {
	case "hosts":
		return page(inv.hosts, offset, now, false), nil
	case "hosts/{id}":
		if len(inv.hosts) == 0 {
			return nil, errGone
		}
		return inv.hosts[0], nil
	case "containers":
		return page(inv.containers, offset, now, false), nil
	case "containers/{id}":
		for _, c := range inv.containers {
			if c["id"] == id {
				return c, nil
			}
		}
		return nil, errGone
	case "services":
		items, err := a.services(ctx, inv, core, host, now)
		return page(items, offset, now, core.incomplete), err
	case "certificates":
		return page(a.certificates(inv, core, host, now), offset, now, core.incomplete), nil
	case "overview":
		checks, err := a.checks(ctx, now)
		if err != nil {
			return nil, err
		}
		var active int
		if err := a.engine.reg.db.QueryRowContext(ctx, "SELECT count(*) FROM incidents WHERE closed_at IS NULL").Scan(&active); err != nil {
			return nil, err
		}
		a.live.mu.Lock()
		defer a.live.mu.Unlock()
		return object{"id": "overview", "observed_at": now, "stale": core.incomplete,
			"hosts": len(inv.hosts), "containers": len(inv.containers), "checks": len(checks), "active_incidents": active,
			"core": core.link, "core_observed_at": optionalTime(core.at), "problems": core.state.Problems,
			"storage": maps.Clone(a.live.storage), "registry": observed("up", "monitor", now, ""),
			"history_gap": optionalTime(a.live.gap), "lost_transitions": a.live.lost, "probe_history_losses": a.runner.HistoryLosses()}, nil
	}
	return nil, errGone
}

func (a *administration) history(ctx context.Context, path, id string, q url.Values, now time.Time, offset int) (any, error) {
	from, to, err := filterPeriod(q)
	if err != nil {
		return nil, err
	}
	db := a.engine.reg.db
	var rows *sql.Rows
	if path == "audit" {
		rows, err = db.QueryContext(ctx, `SELECT id,at,actor,action,target,outcome FROM audit WHERE at>=? AND at<? AND (?='' OR target=?)
			ORDER BY at DESC,id DESC LIMIT ? OFFSET ?`, (from+999999999)/1e9, (to-1)/1e9+1, q.Get("target"), q.Get("target"), adminPage+1, offset)
	} else {
		status, host, check := q.Get("status"), q.Get("host_id"), q.Get("check_id")
		switch status {
		case "", "open", "working", "resolved", "active":
		default:
			return nil, errInvalidData
		}
		rows, err = db.QueryContext(ctx, `SELECT id,source,object,rule,opened_at,closed_at,reason,status,owner,muted_until,level,delivered_level,problem
			FROM incidents WHERE (?1='' OR id=?1) AND (?2='' OR status=?2 OR (?2='active' AND closed_at IS NULL))
			AND (?3='' OR source='host:'||?3 OR source='collector:'||?3) AND (?4='' OR source='probe:'||?4)
			AND opened_at<?5 AND (closed_at IS NULL OR closed_at>=?6) ORDER BY opened_at DESC,id DESC LIMIT ?7 OFFSET ?8`,
			id, status, host, check, to, from, adminPage+1, offset)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []object{}
	for rows.Next() {
		if path == "audit" {
			var n, at int64
			var actor, action, target, outcome string
			if err := rows.Scan(&n, &at, &actor, &action, &target, &outcome); err != nil {
				return nil, err
			}
			items = append(items, object{"id": strconv.FormatInt(n, 10), "at": time.Unix(at, 0).UTC(), "actor": actor, "action": action, "target": target, "outcome": outcome})
			continue
		}
		item, err := incidentItem(rows, now)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if id != "" {
		if len(items) == 0 {
			return nil, errGone
		}
		return items[0], a.incidentDetails(ctx, id, items[0])
	}
	result := page(items, 0, now, false)
	if len(items) > adminPage {
		result["next_cursor"] = strconv.Itoa(offset + adminPage)
	}
	return result, nil
}

func incidentItem(row *sql.Rows, now time.Time) (object, error) {
	var id, source, key, rule, reason, status, owner string
	var opened, mute int64
	var closed sql.NullInt64
	var level, delivered int
	var problem json.RawMessage
	if err := row.Scan(&id, &source, &key, &rule, &opened, &closed, &reason, &status, &owner, &mute, &level, &delivered, &problem); err != nil {
		return nil, err
	}
	start := time.Unix(0, opened).UTC()
	end := now
	item := object{"id": id, "source": source, "object": key, "rule": rule, "opened_at": start, "closed_at": nil, "reason": reason,
		"status": status, "owner": owner, "muted_until": nil, "level": level, "delivered_level": delivered, "problem": problem}
	if closed.Valid {
		end = time.Unix(0, closed.Int64).UTC()
		item["closed_at"] = end
	}
	item["duration_sec"] = max(0, int64(end.Sub(start).Seconds()))
	if mute > 0 {
		item["muted_until"] = time.Unix(0, mute).UTC()
	}
	scope, ref, _ := strings.Cut(source, ":")
	switch scope {
	case "host", "collector":
		item["host_id"] = ref
		if isContainerRule(rule) {
			item["container"], item["container_id"] = key, containerID(ref, key)
		}
	case "probe":
		item["check_id"] = ref
	}
	return item, nil
}

func (a *administration) incidentDetails(ctx context.Context, id string, item object) error {
	rows, err := a.engine.reg.db.QueryContext(ctx, `SELECT at,kind,level,problem,'','' FROM incident_history WHERE incident_id=?1
		UNION ALL SELECT at,'comment',0,NULL,actor,body FROM incident_comments WHERE incident_id=?1 ORDER BY at DESC LIMIT 1000`, id)
	if err != nil {
		return err
	}
	defer rows.Close()
	history, comments := []object{}, []object{}
	for rows.Next() {
		var at int64
		var kind, actor, body string
		var level int
		var p []byte
		if err := rows.Scan(&at, &kind, &level, &p, &actor, &body); err != nil {
			return err
		}
		when := time.Unix(0, at).UTC()
		if kind == "comment" {
			comments = append(comments, object{"at": when, "actor": actor, "body": body})
		} else {
			history = append(history, object{"at": when, "kind": kind, "level": level, "problem": json.RawMessage(p)})
		}
	}
	item["history"], item["comments"] = history, comments
	return rows.Err()
}
