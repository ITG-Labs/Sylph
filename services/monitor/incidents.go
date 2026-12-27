package monitor

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

type Snapshot struct {
	Source   string
	At       time.Time
	Complete bool
	Problems []Problem
}

type Engine struct {
	reg       *Registry
	msg       Messenger
	chats     []int64
	confirmed []int64
	loc       *time.Location
	panelURL  string
	interval  time.Duration
}

func NewEngine(reg *Registry, msg Messenger, cfg Config) *Engine {
	chats := slices.Clone(cfg.ChatIDs)
	slices.Sort(chats)
	if cfg.Location == nil {
		cfg.Location = time.UTC
	}
	if cfg.Interval <= 0 {
		cfg.Interval = 30 * time.Second
	}
	return &Engine{reg: reg, msg: msg, chats: slices.Compact(chats), loc: cfg.Location, panelURL: cfg.PanelURL, interval: cfg.Interval}
}

func (e *Engine) write(ctx context.Context, change func(*sql.Tx) error) error {
	if err := e.reg.Ready(ctx); err != nil {
		return err
	}
	return e.reg.writeTrust(ctx, change)
}

type sourceState struct {
	at           int64
	complete     bool
	cursor       int64
	Tracker      *Tracker
	LastComplete time.Time                  `json:",omitzero"`
	Generation   uint64                     `json:",omitempty"`
	Containers   map[string]containerWindow `json:",omitempty"`
}

func newSourceState() sourceState {
	st := sourceState{Tracker: NewTracker()}
	st.Tracker.strict = true
	return st
}

func loadSource(ctx context.Context, tx *sql.Tx, source string) (sourceState, error) {
	st := newSourceState()
	var raw []byte
	err := tx.QueryRowContext(ctx, "SELECT at,complete,cursor,data FROM incident_snapshots WHERE source=?", source).Scan(&st.at, &st.complete, &st.cursor, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	if err = json.Unmarshal(raw, &st); err == nil && st.Tracker == nil {
		err = errInvalidData
	}
	return st, err
}

func (st *sourceState) save(ctx context.Context, tx *sql.Tx, source string) error {
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO incident_snapshots(source,at,complete,cursor,data) VALUES(?,?,?,?,?)
		ON CONFLICT(source) DO UPDATE SET at=excluded.at,complete=excluded.complete,cursor=excluded.cursor,data=excluded.data`,
		source, st.at, st.complete, st.cursor, raw)
	return err
}

func (e *Engine) Observe(ctx context.Context, s Snapshot) error {
	return e.write(ctx, func(tx *sql.Tx) error { return e.observeTx(ctx, tx, s, false) })
}

func (e *Engine) ObserveSilent(ctx context.Context, s Snapshot) error {
	return e.write(ctx, func(tx *sql.Tx) error { return e.observeTx(ctx, tx, s, true) })
}

func (e *Engine) Reconcile(ctx context.Context, s Snapshot, confirmed []int64) error {
	replay := *e
	replay.confirmed = confirmed
	return replay.Observe(ctx, s)
}

func (e *Engine) observeTx(ctx context.Context, tx *sql.Tx, s Snapshot, silent bool) error {
	if s.Source == "core" {
		return e.observeCoreTx(ctx, tx, s, silent, nil)
	}
	st, err := loadSource(ctx, tx, s.Source)
	if err != nil {
		return err
	}
	if s.At.UnixNano() <= st.at && st.at != 0 {
		return nil
	}
	return e.apply(ctx, tx, &st, s, silent, nil)
}

func (e *Engine) ImportEvent(ctx context.Context, id int64, s Snapshot) error {
	if id <= 0 || !s.Complete {
		return errInvalidData
	}
	return e.write(ctx, func(tx *sql.Tx) error {
		st, err := loadSource(ctx, tx, s.Source)
		if err != nil || st.cursor >= id {
			return err
		}
		raw, err := json.Marshal(s.Problems)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO incident_imports(source,id,at,problems) VALUES(?,?,?,?)", s.Source, id, s.At.UnixNano(), raw); err != nil {
			return err
		}
		st.cursor = id
		return e.apply(ctx, tx, &st, s, true, nil)
	})
}

func (e *Engine) Cursor(ctx context.Context, source string) (int64, error) {
	if err := e.reg.Ready(ctx); err != nil {
		return 0, err
	}
	var cursor int64
	err := e.reg.db.QueryRowContext(ctx, "SELECT coalesce((SELECT cursor FROM incident_snapshots WHERE source=?),0)", source).Scan(&cursor)
	return cursor, err
}

func (s Snapshot) validate() (map[string]bool, error) {
	if !validText(s.Source, 256) || s.At.IsZero() {
		return nil, errInvalidData
	}
	if !s.Complete {
		return nil, nil
	}
	t := Tracker{strict: true}
	keys := make(map[string]bool, len(s.Problems))
	for _, p := range s.Problems {
		key := t.key(p)
		if p.Key == "" || strings.ContainsRune(p.Category, 0) || p.Level < 1 || p.DelaySec < 0 || p.DelaySec > 365*86400 || keys[key] {
			return nil, errInvalidData
		}
		keys[key] = true
	}
	return keys, nil
}

func (e *Engine) apply(ctx context.Context, tx *sql.Tx, st *sourceState, s Snapshot, silent bool, absent map[string]string) error {
	keys, err := s.validate()
	if err != nil {
		return err
	}
	t := st.Tracker
	gap := e.interval + e.interval/2
	if strings.HasPrefix(s.Source, "host:") {
		gap = 15 * time.Second
	}
	broken := !st.complete || !s.Complete || s.At.Sub(time.Unix(0, st.at)) > gap
	st.at, st.complete = s.At.UnixNano(), s.Complete
	held := map[string]*entry{}
	for key, item := range t.entries {
		if item.SentLevel == 0 && (broken || absent[key] != "") {
			delete(t.entries, key)
		} else if absent[key] == "unknown" {
			held[key] = item
			delete(t.entries, key)
		}
	}
	if s.Complete {
		st.LastComplete = s.At.UTC()
		alerts := t.Step(s.At.UTC(), s.Problems)
		for key, item := range t.entries {
			if !keys[key] && item.SentLevel == 0 {
				delete(t.entries, key)
			}
		}
		for _, a := range alerts {
			if err := e.record(ctx, tx, s.Source, s.At, a, absent[t.key(a.Problem)], silent); err != nil {
				return err
			}
		}
	}
	for key, item := range held {
		t.entries[key] = item
	}
	return st.save(ctx, tx, s.Source)
}

func (e *Engine) record(ctx context.Context, tx *sql.Tx, source string, at time.Time, a Alert, reason string, silent bool) error {
	p := a.Problem
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	var id string
	var mute int64
	var kind string
	level := p.Level
	switch {
	case a.Kind == KindResolved:
		if reason == "" {
			reason = "recovered"
		}
		kind = reason
		level = 0
		err = tx.QueryRowContext(ctx, `UPDATE incidents SET closed_at=?,reason=?,status='resolved'
			WHERE source=? AND object=? AND rule=? AND closed_at IS NULL RETURNING id,muted_until`,
			at.UnixNano(), reason, source, p.Key, p.Category).Scan(&id, &mute)
	case a.prev > 0:
		kind = "escalated"
		err = tx.QueryRowContext(ctx, `UPDATE incidents SET level=?,problem=? WHERE source=? AND object=? AND rule=? AND closed_at IS NULL
			RETURNING id,muted_until`, p.Level, data, source, p.Key, p.Category).Scan(&id, &mute)
	default:
		kind = "opened"
		id = uuid.NewString()
		_, err = tx.ExecContext(ctx, `INSERT INTO incidents(id,source,object,rule,opened_at,status,level,problem)
			VALUES(?,?,?,?,?,'open',?,?)`, id, source, p.Key, p.Category, a.FirstSeen.UnixNano(), p.Level, data)
	}
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO incident_history(incident_id,at,kind,level,problem) VALUES(?,?,?,?,?)`, id, at.UnixNano(), kind, level, data); err != nil {
		return err
	}
	if reason != "" && (reason != "recovered" || mute > at.UnixNano()) {
		_, err = tx.ExecContext(ctx, "DELETE FROM outbox WHERE incident_id=? AND sent_at IS NULL", id)
		return err
	}
	if silent || mute > at.UnixNano() {
		if level > 0 {
			_, err = tx.ExecContext(ctx, "UPDATE incidents SET delivered_level=? WHERE id=?", level, id)
		}
		return err
	}
	return e.enqueue(ctx, tx, uuid.NewString(), id, level, formatIncident(a, at, e.loc, e.panelURL))
}

func (e *Engine) CloseSource(ctx context.Context, source, reason string) error {
	return e.write(ctx, func(tx *sql.Tx) error {
		return e.closeSourceTx(ctx, tx, source, reason)
	})
}

func (e *Engine) closeSourceTx(ctx context.Context, tx *sql.Tx, source, reason string) error {
	if reason != "disabled" && reason != "deleted" {
		return errInvalidData
	}
	st, err := loadSource(ctx, tx, source)
	if err != nil {
		return err
	}
	for _, item := range st.Tracker.entries {
		if err := e.closeEntry(ctx, tx, source, item, reason); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM incident_snapshots WHERE source=?", source)
	return err
}

func (e *Engine) closeEntry(ctx context.Context, tx *sql.Tx, source string, item *entry, reason string) error {
	if item.SentLevel == 0 {
		return nil
	}
	a := Alert{Kind: KindResolved, Problem: item.Problem, FirstSeen: item.FirstSeen}
	return e.record(ctx, tx, source, e.reg.now(), a, reason, true)
}

func (e *Engine) Take(ctx context.Context, actor, id string) error {
	return e.manage(ctx, actor, id, "take", "")
}

func (e *Engine) Comment(ctx context.Context, actor, id, body string) error {
	return e.manage(ctx, actor, id, "comment", body)
}

func (e *Engine) Mute(ctx context.Context, actor, id string) error {
	return e.manage(ctx, actor, id, "mute", "")
}

func (e *Engine) manage(ctx context.Context, actor, id, action, body string) error {
	return e.reg.transition(ctx, actor, "incident_"+action, &id, func(tx *sql.Tx, now time.Time) error {
		var res sql.Result
		var err error
		switch action {
		case "take":
			res, err = tx.ExecContext(ctx, "UPDATE incidents SET owner=?,status='working' WHERE id=? AND status='open'", actor, id)
		case "mute":
			res, err = tx.ExecContext(ctx, "UPDATE incidents SET muted_until=? WHERE id=? AND closed_at IS NULL", e.reg.now().Add(time.Hour).UnixNano(), id)
		case "comment":
			if !validText(body, 1024) {
				return errInvalidData
			}
			res, err = tx.ExecContext(ctx, `INSERT INTO incident_comments(incident_id,at,actor,body)
				SELECT id,?,?,? FROM incidents WHERE id=?`, now.UnixNano(), actor, body, id)
		default:
			return errInvalidData
		}
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err == nil && n == 0 {
			return errGone
		}
		return err
	})
}

func (e *Engine) ImportLegacy(ctx context.Context, path string) error {
	if err := e.reg.Ready(ctx); err != nil {
		return err
	}
	var done bool
	if err := e.reg.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM legacy_import)").Scan(&done); err != nil || done {
		return err
	}
	return e.importLegacy(ctx, path, false)
}

func (e *Engine) importLegacy(ctx context.Context, path string, returning bool) error {
	tr := NewTracker()
	data, err := os.ReadFile(path)
	if err == nil {
		if err := json.Unmarshal(data, &tr.entries); err != nil || tr.entries == nil {
			return errInvalidData
		}
	} else if returning || !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for key, item := range tr.entries {
		if item == nil || key == "" || item.Problem.Key != key || item.SentLevel < 0 ||
			strings.ContainsRune(item.Problem.Category, 0) || item.Problem.Level <= 0 {
			return errInvalidData
		}
	}
	return e.write(ctx, func(tx *sql.Tx) error {
		now := e.reg.now().UTC()
		if returning {
			if _, err := tx.ExecContext(ctx, `DELETE FROM outbox WHERE id IN (
				SELECT pending.id FROM outbox pending JOIN incidents i ON i.id=pending.incident_id
				WHERE pending.sent_at IS NULL AND i.source IN ('core','core-link') AND (
					pending.level!=0 OR i.reason!='recovered' OR
					EXISTS (SELECT 1 FROM outbox recovery WHERE recovery.incident_id=i.id
						AND recovery.chat=pending.chat AND recovery.level=0
						AND (recovery.sent_at IS NOT NULL OR recovery.id<pending.id)) OR
					NOT coalesce((SELECT max(problem.chat=pending.chat) FROM outbox problem
						WHERE problem.incident_id=i.id AND problem.level>0 AND problem.sent_at IS NOT NULL),
						i.delivered_level>0)
				));
				DELETE FROM incident_snapshots WHERE source='core-view';
				INSERT INTO legacy_import VALUES(1,?) ON CONFLICT(singleton) DO UPDATE SET at=excluded.at`, now.UnixNano()); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, insertAudit, now.Unix(), "offline", "import_legacy", "core", "ok"); err != nil {
				return err
			}
		} else {
			res, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO legacy_import VALUES(1,?)", now.UnixNano())
			if err != nil {
				return err
			}
			if n, err := res.RowsAffected(); err != nil || n == 0 {
				return err
			}
		}
		for _, source := range []string{"core", "core-link"} {
			st, err := loadSource(ctx, tx, source)
			if err != nil {
				return err
			}
			if !returning && st.at != 0 {
				continue
			}
			next := newSourceState()
			next.at, next.complete, next.cursor = now.UnixNano()-1, true, st.cursor
			for key, item := range tr.entries {
				if (source == "core-link") != (key == CoreUnreachableKey) {
					continue
				}
				next.Tracker.entries[next.Tracker.key(item.Problem)] = item
			}
			if err := e.mergeLegacy(ctx, tx, source, now, st.Tracker, next.Tracker); err != nil {
				return err
			}
			if err := next.save(ctx, tx, source); err != nil {
				return err
			}
		}
		return nil
	})
}

func (e *Engine) mergeLegacy(ctx context.Context, tx *sql.Tx, source string, now time.Time, old, next *Tracker) error {
	for key, previous := range old.entries {
		current := next.entries[key]
		if current != nil && current.SentLevel > 0 && (current.Resolving || current.FirstSeen.Equal(previous.FirstSeen)) {
			continue
		}
		if err := e.closeEntry(ctx, tx, source, previous, "recovered"); err != nil {
			return err
		}
		delete(old.entries, key)
	}
	for key, item := range next.entries {
		if item.SentLevel == 0 {
			continue
		}
		first := item.FirstSeen
		if first.IsZero() {
			first = now
		}
		a := Alert{Kind: KindProblem, Problem: item.Problem, FirstSeen: first}
		a.Problem.Level = item.SentLevel
		at := first
		if previous := old.entries[key]; previous != nil && previous.SentLevel > 0 {
			if previous.SentLevel >= item.SentLevel {
				data, err := json.Marshal(a.Problem)
				if err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `UPDATE incidents SET level=?1,delivered_level=?1,problem=?2
					WHERE source=?3 AND object=?4 AND rule=?5 AND closed_at IS NULL`,
					item.SentLevel, data, source, a.Problem.Key, a.Problem.Category); err != nil {
					return err
				}
				continue
			}
			at, a.prev = now, previous.SentLevel
		}
		if err := e.record(ctx, tx, source, at, a, "", true); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) ExportLegacy(ctx context.Context, path string) error {
	tr := NewTracker()
	err := e.write(ctx, func(tx *sql.Tx) error {
		initialized := false
		for _, source := range []string{"core", "core-link"} {
			st, err := loadSource(ctx, tx, source)
			if err != nil {
				return err
			}
			initialized = initialized || st.at != 0
			for _, item := range st.Tracker.entries {
				if item.SentLevel > 0 {
					err := tx.QueryRowContext(ctx, `SELECT delivered_level FROM incidents WHERE source=? AND object=? AND rule=? AND closed_at IS NULL`,
						source, item.Problem.Key, item.Problem.Category).Scan(&item.SentLevel)
					if err != nil {
						return err
					}
				}
				tr.entries[item.Problem.Key] = item
			}
		}
		if !initialized {
			return errors.New("no Core state to export")
		}
		return nil
	})
	if err != nil {
		return err
	}
	data, err := tr.MarshalJSON()
	if err != nil {
		return err
	}
	return writeAtomic(path, data)
}
