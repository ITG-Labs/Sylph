package monitor

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/ITG-Labs/sylph/pkg/telemetry"
)

const watchSource = "core-watch"

type WatchRule struct {
	Enabled      bool  `json:"enabled"`
	ThresholdSec int   `json:"threshold_sec"`
	Revision     int64 `json:"revision"`
}

func (r WatchRule) valid() bool {
	return r.Revision > 0 && r.ThresholdSec > 0 && r.ThresholdSec <= 86400
}

func readWatchRule(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (WatchRule, error) {
	var raw []byte
	err := q.QueryRowContext(ctx, `SELECT data FROM incident_snapshots WHERE source='core-watch-rule'`).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return WatchRule{Enabled: true, ThresholdSec: 180, Revision: 1}, nil
	}
	if err != nil {
		return WatchRule{}, err
	}
	var rule WatchRule
	if json.Unmarshal(raw, &rule) != nil || !rule.valid() {
		return WatchRule{}, errInvalidData
	}
	return rule, nil
}

func (reg *Registry) watchRule(ctx context.Context) (WatchRule, error) {
	if err := reg.Ready(ctx); err != nil {
		return WatchRule{}, err
	}
	return readWatchRule(ctx, reg.db)
}

func (e *Engine) WatchRule(ctx context.Context) (WatchRule, error) {
	return e.reg.watchRule(ctx)
}

func (e *Engine) SetWatchRule(ctx context.Context, actor string, rule WatchRule) error {
	_, err := e.setWatchRule(ctx, actor, rule)
	return err
}

func (e *Engine) setWatchRule(ctx context.Context, actor string, rule WatchRule) (WatchRule, error) {
	var target string
	err := e.reg.transition(ctx, actor, "watch_rule", &target, func(tx *sql.Tx, now time.Time) error {
		if !rule.valid() {
			return errInvalidData
		}
		old, err := readWatchRule(ctx, tx)
		if err != nil {
			return err
		}
		if old.Revision != rule.Revision {
			return errMismatch
		}
		if old == rule {
			return nil
		}
		rule.Revision++
		data, err := json.Marshal(rule)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO incident_snapshots(source,at,complete,cursor,data)
			VALUES('core-watch-rule',?,1,0,?) ON CONFLICT(source) DO UPDATE SET at=excluded.at,data=excluded.data`, now.UnixNano(), data)
		return err
	})
	if err != nil {
		return WatchRule{}, err
	}
	return rule, nil
}

func (api *API) serveWatch(w http.ResponseWriter, r *http.Request) {
	rule, err := api.reg.watchRule(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "")
		return
	}
	writeEnrollmentJSON(w, http.StatusOK, telemetry.WatchStatus{
		At: api.reg.now().UTC(), Healthy: true, ThresholdSec: rule.ThresholdSec, Enabled: rule.Enabled, Revision: rule.Revision,
	})
}

func (e *Engine) ImportWatch(ctx context.Context, events []telemetry.WatchEvent) error {
	if len(events) > telemetry.WatchPageSize {
		return errInvalidData
	}
	var last int64
	for _, event := range events {
		if event.ID <= last || event.At.IsZero() || event.Text() == "" {
			return errInvalidData
		}
		last = event.ID
	}
	for _, event := range events {
		s := Snapshot{Source: watchSource, At: event.At.UTC(), Complete: true}
		if event.State == "disabled" {
			if err := e.importWatchDisable(ctx, event.ID, s); err != nil {
				return err
			}
			continue
		}
		if event.State != "recovered" {
			level := 1
			if event.State == "critical" {
				level = 2
			}
			s.Problems = []Problem{{Key: "monitor", Category: "connectivity", Text: event.Text(), Level: level}}
		}
		if err := e.ImportEvent(ctx, event.ID, s); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) importWatchDisable(ctx context.Context, id int64, s Snapshot) error {
	return e.write(ctx, func(tx *sql.Tx) error {
		st, err := loadSource(ctx, tx, s.Source)
		if err != nil || st.cursor >= id {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO incident_imports(source,id,at,problems) VALUES(?,?,?,?)", s.Source, id, s.At.UnixNano(), []byte("null")); err != nil {
			return err
		}
		st.cursor = id
		absent := map[string]string{}
		for key := range st.Tracker.entries {
			absent[key] = "disabled"
		}
		return e.apply(ctx, tx, &st, s, true, absent)
	})
}
