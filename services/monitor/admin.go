package monitor

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/ITG-Labs/sylph/pkg/mtls"
	"github.com/ITG-Labs/sylph/pkg/telemetry"
)

type administration struct {
	api      *API
	engine   *Engine
	runner   *Runner
	live     *liveStatus
	slots    chan struct{}
	onChange func(context.Context)
}

func (api *API) enableAdmin(e *Engine, runner *Runner, live *liveStatus) {
	api.engine = e
	api.admin = &administration{api: api, engine: e, runner: runner, live: live, slots: make(chan struct{}, 8)}
}

func (api *API) registerAdmin(mux *http.ServeMux) {
	for _, route := range telemetry.AdminRoutes() {
		handler := api.handlers[route.Pattern]
		if handler == nil && api.admin != nil {
			handler = func(w http.ResponseWriter, r *http.Request) { api.admin.serve(w, r, route) }
		}
		api.registerRoute(mux, route.Pattern, mtls.RolePanel, handler)
	}
}

type object map[string]any

func (a *administration) serve(w http.ResponseWriter, r *http.Request, route telemetry.AdminRoute) {
	select {
	case a.slots <- struct{}{}:
		defer func() { <-a.slots }()
	default:
		writeAPIError(w, 429, "")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	actor, id := r.Header.Get("X-Sylph-Actor"), r.PathValue("id")
	deny := func(status int) {
		if r.Method != "GET" {
			if !validText(actor, 64) {
				actor = "unknown"
			}
			if a.engine.reg.auditDenial(ctx, actor, "admin_change") != nil {
				status = 503
			}
		}
		writeAPIError(w, status, "")
	}
	if !validText(actor, 64) || len(r.Header.Values("X-Sylph-Actor")) != 1 || id != "" && !validUUID(id) || r.URL.ForceQuery || !route.ValidQuery(r.URL.RawQuery) {
		deny(400)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<10))
	if err != nil {
		deny(413)
		return
	}
	if !route.ValidBody(body) {
		deny(400)
		return
	}
	var data any
	status := 200
	if r.Method == "GET" {
		if route.Pattern == "GET /v1/admin/overview" && (a.api.offline.Load() || a.engine.reg.Ready(ctx) != nil) {
			now := a.engine.reg.now().UTC()
			core := a.live.view(now, a.engine.interval)
			writeEnrollmentJSON(w, 200, object{"id": "overview", "observed_at": now, "stale": true, "registry": observed("down", "monitor", now, "unavailable"), "core": core.link, "core_observed_at": optionalTime(core.at), "problems": core.state.Problems})
			return
		}
		data, err = a.read(ctx, strings.TrimPrefix(route.Pattern, "GET /v1/admin/"), id, r.URL.Query())
		if err == nil {
			err = a.engine.reg.Ready(ctx)
		}
	} else {
		data, status, err = a.change(ctx, route.Pattern, actor, id, body)
		if err == nil && a.onChange != nil {
			a.onChange(ctx)
		}
	}
	switch {
	case errors.Is(err, errMismatch):
		writeAPIError(w, 409, "revision")
	case errors.Is(err, errGone), errors.Is(err, sql.ErrNoRows):
		writeAPIError(w, 404, "id")
	case errors.Is(err, errInvalidData):
		writeAPIError(w, 400, "")
	case err != nil:
		writeAPIError(w, 503, "")
	default:
		writeEnrollmentJSON(w, status, data)
	}
}

func (a *administration) change(ctx context.Context, pattern, actor, id string, body []byte) (any, int, error) {
	e := a.engine
	bad := func() (any, int, error) {
		if err := e.reg.auditDenial(ctx, actor, "admin_change"); err != nil {
			return nil, 0, err
		}
		return nil, 0, errInvalidData
	}
	switch pattern {
	case "POST /v1/admin/incidents/{id}/take":
		return nil, 204, e.Take(ctx, actor, id)
	case "POST /v1/admin/incidents/{id}/mute":
		return nil, 204, e.Mute(ctx, actor, id)
	case "POST /v1/admin/incidents/{id}/comments":
		var comment struct {
			Body string `json:"body"`
		}
		if json.Unmarshal(body, &comment) != nil {
			return bad()
		}
		return nil, 204, e.Comment(ctx, actor, id, comment.Body)
	case "PATCH /v1/admin/hosts/{id}":
		return object{"id": id}, 200, a.patchHost(ctx, actor, id, body)
	case "POST /v1/admin/checks":
		var p Probe
		if json.Unmarshal(body, &p) != nil {
			return bad()
		}
		s, err := a.runner.Create(ctx, actor, p)
		return s, 201, err
	}
	var edit struct {
		Revision  int64  `json:"revision"`
		Enabled   *bool  `json:"enabled"`
		ID        string `json:"id"`
		Threshold *int   `json:"threshold"`
		Delay     *int   `json:"delay_sec"`
		Seconds   *int   `json:"threshold_sec"`
	}
	if json.Unmarshal(body, &edit) != nil || edit.Revision < 1 {
		return bad()
	}
	switch pattern {
	case "DELETE /v1/admin/checks/{id}":
		return nil, 204, a.runner.Delete(ctx, actor, id, edit.Revision)
	case "PATCH /v1/admin/checks/{id}":
		p, err := scanProbe(e.reg.db.QueryRowContext(ctx, "SELECT id,state FROM probes WHERE id=?", id))
		if err != nil {
			return nil, 0, err
		}
		if json.Unmarshal(body, &p.Probe) != nil {
			return bad()
		}
		next, err := a.runner.Update(ctx, actor, p.Probe, edit.Revision)
		return next, 200, err
	case "PUT /v1/admin/rules":
		if edit.Enabled == nil {
			return bad()
		}
		if edit.ID == watchSource {
			if edit.Seconds == nil || edit.Threshold != nil || edit.Delay != nil {
				return bad()
			}
			rule, err := e.setWatchRule(ctx, actor, WatchRule{*edit.Enabled, *edit.Seconds, edit.Revision})
			if err != nil {
				return nil, 0, err
			}
			return watchRuleRow(rule), 200, nil
		}
		if edit.Threshold == nil || edit.Delay == nil || edit.Seconds != nil {
			return bad()
		}
		rule, err := e.setRule(ctx, actor, Rule{edit.ID, *edit.Enabled, *edit.Threshold, *edit.Delay}, edit.Revision)
		if err != nil {
			return nil, 0, err
		}
		return ruleRow(rule), 200, nil
	}
	return bad()
}

func (a *administration) patchHost(ctx context.Context, actor, id string, body []byte) error {
	var patch struct {
		Name      *string `json:"name"`
		Logs      *bool   `json:"logs_allowed"`
		Role      string  `json:"role"`
		CN        string  `json:"cn"`
		CheckID   string  `json:"check_id"`
		Confirmed bool    `json:"confirmed"`
		Unbind    bool    `json:"unbind"`
	}
	return a.engine.reg.transition(ctx, actor, "host_update", &id, func(tx *sql.Tx, now time.Time) error {
		if json.Unmarshal(body, &patch) != nil || patch.Name != nil && !validText(*patch.Name, 128) {
			return errInvalidData
		}
		bind := patch.Role != "" || patch.CN != "" || patch.Confirmed || patch.Unbind || patch.CheckID != ""
		if bind && (!patch.Confirmed || !telemetry.ValidService(patch.Role) || !validText(patch.CN, 128)) || !bind && patch.Name == nil && patch.Logs == nil {
			return errInvalidData
		}
		if patch.CheckID != "" {
			if !validUUID(patch.CheckID) || patch.Unbind {
				return errInvalidData
			}
			var found bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM probes WHERE id=?)", patch.CheckID).Scan(&found); err != nil {
				return err
			}
			if !found {
				return errGone
			}
		}
		res, err := tx.ExecContext(ctx, `UPDATE hosts SET name=coalesce(?,name),logs_allowed=coalesce(?,logs_allowed) WHERE id=?`, patch.Name, patch.Logs, id)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return errGone
		}
		if !bind {
			return nil
		}
		if patch.Unbind {
			res, err = tx.ExecContext(ctx, `DELETE FROM bindings WHERE host_id=? AND role=? AND cn=?`, id, patch.Role, patch.CN)
			if err == nil {
				if n, _ := res.RowsAffected(); n == 0 {
					return nil
				}
			}
		} else {
			_, err = tx.ExecContext(ctx, `INSERT INTO bindings(host_id,role,cn) VALUES(?,?,?) ON CONFLICT(role,cn) DO UPDATE SET host_id=excluded.host_id`, id, patch.Role, patch.CN)
		}
		if err != nil {
			return err
		}
		source := "service-probe:" + serviceID(patch.Role, patch.CN)
		if _, err = tx.ExecContext(ctx, `DELETE FROM incident_snapshots WHERE source=?`, source); err != nil {
			return err
		}
		if patch.CheckID != "" {
			_, err = tx.ExecContext(ctx, `INSERT INTO incident_snapshots(source,at,complete,cursor,data) VALUES(?,?,1,0,?)`, source, now.UnixNano(), []byte(patch.CheckID))
		}
		return err
	})
}

func ruleRow(r versionedRule) object {
	return object{"id": r.ID, "enabled": r.Enabled, "threshold": r.Threshold, "delay_sec": r.DelaySec, "revision": r.Revision}
}

func watchRuleRow(w WatchRule) object {
	return object{"id": watchSource, "enabled": w.Enabled, "threshold_sec": w.ThresholdSec, "revision": w.Revision}
}

func (a *administration) rules(ctx context.Context) ([]object, error) {
	var items []object
	err := a.engine.write(ctx, func(tx *sql.Tx) error {
		all, err := readRules(ctx, tx)
		if err != nil {
			return err
		}
		for _, r := range all {
			rev, err := ruleRevision(ctx, tx, r.ID)
			if err != nil {
				return err
			}
			items = append(items, ruleRow(versionedRule{r, rev}))
		}
		w, err := readWatchRule(ctx, tx)
		if err != nil {
			return err
		}
		items = append(items, watchRuleRow(w))
		return nil
	})
	slices.SortFunc(items, func(a, b object) int { return strings.Compare(a["id"].(string), b["id"].(string)) })
	return items, err
}

func filterPeriod(q url.Values) (int64, int64, error) {
	from, to := int64(0), int64(1<<63-1)
	for k, out := range map[string]*int64{"from": &from, "to": &to} {
		if !q.Has(k) {
			continue
		}
		t, err := time.Parse(time.RFC3339Nano, q.Get(k))
		if err != nil || t.Unix() < 0 || t.Unix() >= 9_000_000_000 {
			return 0, 0, errInvalidData
		}
		*out = t.UnixNano()
	}
	if from >= to {
		return 0, 0, errInvalidData
	}
	return from, to, nil
}
