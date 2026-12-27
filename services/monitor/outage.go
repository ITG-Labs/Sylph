package monitor

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"time"
)

const transitionLimit = 1024

type emergency struct {
	active      bool
	mismatch    bool
	states      map[string]sourceState
	muted       map[incidentKey]int64
	certificate Rule
	queue       []*pendingObservation
	size        int
	lost        uint64
}

type incidentKey struct{ source, object, rule string }

type pendingObservation struct {
	snapshot Snapshot
	probe    *ProbeObservation
	core     *State
	alerts   []pendingAlert
	pending  bool
}

type pendingAlert struct {
	key       incidentKey
	text      string
	confirmed []int64
}

func (s *session) readBaseline(ctx context.Context) (emergency, error) {
	var base emergency
	err := s.engine.write(ctx, func(tx *sql.Tx) error {
		return base.load(ctx, tx)
	})
	return base, err
}

func (rt *Runtime) baseline(ctx context.Context, s *session) error {
	base, err := s.readBaseline(ctx)
	if err == nil {
		rt.outage = base
	}
	return err
}

func (base *emergency) load(ctx context.Context, tx *sql.Tx) error {
	base.states = map[string]sourceState{}
	base.muted = map[incidentKey]int64{}
	all, err := readRules(ctx, tx)
	if err != nil {
		return err
	}
	base.certificate = all["certificate"]
	rows, err := tx.QueryContext(ctx, `SELECT source,at,complete,data FROM incident_snapshots
			WHERE source IN ('core','core-link','registry') OR source GLOB 'probe:*'`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var source string
		st := newSourceState()
		var raw []byte
		if err := rows.Scan(&source, &st.at, &st.complete, &raw); err != nil {
			return err
		}
		if err := json.Unmarshal(raw, &st); err != nil || st.Tracker == nil {
			return errInvalidData
		}
		base.states[source] = st
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows, err = tx.QueryContext(ctx, `SELECT source,object,rule,muted_until FROM incidents WHERE closed_at IS NULL AND muted_until>0`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key incidentKey
		var until int64
		if err := rows.Scan(&key.source, &key.object, &key.rule, &until); err != nil {
			return err
		}
		base.muted[key] = until
	}
	return rows.Err()
}

func (rt *Runtime) fail(cause error) {
	rt.guard.Lock()
	defer rt.guard.Unlock()
	if errors.Is(cause, errTrustMismatch) {
		if !rt.outage.mismatch {
			rt.log.Warn("registry_unavailable", "cause", errTrustMismatch.Error())
			rt.outage.mismatch = true
		}
	} else if !rt.outage.active {
		rt.log.Warn("registry_unavailable", "cause", cause.Error())
	}
	if !rt.outage.active {
		rt.beginFailure(rt.current.Load())
	}
}

func (rt *Runtime) beginFailure(s *session) {
	rt.outage.active = true
	if rt.outage.states == nil {
		rt.outage.states = map[string]sourceState{}
	}
	if s != nil {
		s.api.offline.Store(true)
		s.api.CloseCollectors()
		s.runner.warmWithBaseline(errors.New("registry unavailable"), rt.outage.states)
	}
	rt.remember(Snapshot{Source: "registry", At: rt.now().UTC(), Complete: true,
		Problems: []Problem{{Key: "sqlite", Category: "registry", Level: 2, Text: "Monitor: реестр SQLite недоступен"}}}, nil, nil)
}

func (rt *Runtime) remember(s Snapshot, probe *ProbeObservation, core *State) {
	o := &rt.outage
	st, ok := o.states[s.Source]
	if !ok {
		st = newSourceState()
	}
	if s.At.UnixNano() <= st.at {
		return
	}
	rec := &pendingObservation{snapshot: s, probe: probe, core: core}
	var absent map[string]string
	if s.Source == "core" && s.Complete {
		s, absent = coreCertificates(s, core, st, o.certificate)
	}
	t := st.Tracker
	held := map[string]*entry{}
	broken := !st.complete || !s.Complete || s.At.Sub(time.Unix(0, st.at)) > rt.cfg.Interval+rt.cfg.Interval/2
	for k, item := range t.entries {
		if item.SentLevel == 0 && (broken || absent[k] != "") {
			delete(t.entries, k)
		} else if absent[k] == "unknown" {
			held[k] = item
			delete(t.entries, k)
		}
	}
	st.at, st.complete = s.At.UnixNano(), s.Complete
	if s.Complete {
		for _, alert := range t.Step(s.At, s.Problems) {
			key := incidentKey{s.Source, alert.Problem.Key, alert.Problem.Category}
			if o.muted[key] <= st.at && absent[t.key(alert.Problem)] != "disabled" {
				rec.alerts = append(rec.alerts, pendingAlert{key: key, text: formatIncident(alert, s.At, rt.cfg.Location, rt.cfg.PanelURL)})
			}
			if alert.Kind == KindResolved {
				delete(o.muted, key)
			}
		}
	}
	for k, item := range held {
		t.entries[k] = item
	}
	for _, item := range t.entries {
		if item.SentLevel == 0 {
			rec.pending = true
			break
		}
	}
	o.states[s.Source] = st
	size := max(1, len(rec.alerts))
	if size > transitionLimit {
		o.lost += uint64(size)
		return
	}
	for o.size+size > transitionLimit {
		i := slices.IndexFunc(o.queue, func(p *pendingObservation) bool {
			return len(p.alerts) == 0 && !p.pending && p.snapshot.Source != "registry"
		})
		if i < 0 {
			i = 0
			if o.queue[0].snapshot.Source == "registry" {
				i++
			}
		}
		if i >= len(o.queue) {
			o.lost += uint64(size)
			return
		}
		n := max(1, len(o.queue[i].alerts))
		o.lost += uint64(n)
		o.size -= n
		o.queue = slices.Delete(o.queue, i, i+1)
	}
	o.size += size
	o.queue = append(o.queue, rec)
}

func (rt *Runtime) deliver(ctx context.Context) {
	rt.delivery.Lock()
	defer rt.delivery.Unlock()
	call, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	rt.guard.Lock()
	s := rt.current.Load()
	if !rt.outage.active {
		rt.guard.Unlock()
		if s != nil {
			if err := s.engine.Deliver(call); err != nil && ctx.Err() == nil {
				rt.log.Warn("delivery_incomplete")
			}
		}
		return
	}
	queue := slices.Clone(rt.outage.queue)
	rt.guard.Unlock()
	var wg sync.WaitGroup
	chats := slices.Clone(rt.cfg.ChatIDs)
	slices.Sort(chats)
	for _, chat := range slices.Compact(chats) {
		wg.Go(func() {
			sent := 0
			for _, rec := range queue {
				for i := range rec.alerts {
					item := &rec.alerts[i]
					rt.guard.Lock()
					done := slices.Contains(item.confirmed, chat)
					rt.guard.Unlock()
					if done {
						continue
					}
					if sent >= 64 || call.Err() != nil {
						return
					}
					send, stop := context.WithTimeout(call, sendTimeout)
					err := rt.msg.Send(send, chat, item.text)
					stop()
					if err != nil {
						return
					}
					rt.guard.Lock()
					item.confirmed = append(item.confirmed, chat)
					rt.guard.Unlock()
					sent++
				}
			}
		})
	}
	wg.Wait()
}

func (s *session) replay(ctx context.Context, rec *pendingObservation) error {
	var confirmed []int64
	if len(rec.alerts) == 1 {
		confirmed = rec.alerts[0].confirmed
	}
	if rec.probe != nil {
		return s.runner.Reconcile(ctx, *rec.probe, confirmed)
	}
	if rec.snapshot.Source != "core" {
		return s.engine.Reconcile(ctx, rec.snapshot, confirmed)
	}
	return s.engine.write(ctx, func(tx *sql.Tx) error {
		var before int64
		if err := tx.QueryRowContext(ctx, "SELECT coalesce(max(id),0) FROM outbox").Scan(&before); err != nil {
			return err
		}
		if err := s.engine.observeCoreTx(ctx, tx, rec.snapshot, false, rec.core); err != nil {
			return err
		}
		for _, alert := range rec.alerts {
			for _, chat := range alert.confirmed {
				if _, err := tx.ExecContext(ctx, `UPDATE outbox SET sent_at=? WHERE id>? AND chat=? AND incident_id IN
					(SELECT id FROM incidents WHERE source='core' AND object=? AND rule=?)`,
					s.api.reg.now().UnixNano(), before, chat, alert.key.object, alert.key.rule); err != nil {
					return err
				}
			}
		}
		_, err := tx.ExecContext(ctx, `UPDATE incidents SET delivered_level=level WHERE closed_at IS NULL AND id IN
			(SELECT incident_id FROM outbox WHERE id>? AND sent_at IS NOT NULL)`, before)
		return err
	})
}

func (rt *Runtime) reconcile(ctx context.Context, s *session) error {
	o := &rt.outage
	if _, err := s.engine.Rules(ctx); err != nil {
		return err
	}
	for len(o.queue) > 0 {
		rec := o.queue[0]
		if err := s.replay(ctx, rec); err != nil {
			return err
		}
		o.size -= max(1, len(rec.alerts))
		o.queue[0] = nil
		o.queue = o.queue[1:]
	}
	list, err := s.runner.List(ctx)
	if err != nil {
		return err
	}
	var base emergency
	now := rt.now().UTC()
	err = s.engine.write(ctx, func(tx *sql.Tx) error {
		if err := s.engine.observeTx(ctx, tx, Snapshot{Source: "registry", At: now, Complete: true}, false); err != nil {
			return err
		}
		outcome := "ok"
		if o.lost > 0 {
			outcome = "lost"
		}
		if _, err := tx.ExecContext(ctx, insertAudit, now.Unix(), "monitor", "history_gap", "", outcome); err != nil {
			return err
		}
		return base.load(ctx, tx)
	})
	if err != nil {
		return err
	}
	s.runner.mu.Lock()
	s.runner.installLocked(list)
	s.runner.mu.Unlock()
	rt.live.mu.Lock()
	rt.live.gap = now
	rt.live.lost += o.lost
	rt.live.mu.Unlock()
	rt.log.Info("registry_recovered", "lost", o.lost)
	rt.outage = base
	return nil
}

func (rt *Runtime) checkRegistry(ctx context.Context) {
	s := rt.current.Load()
	if s == nil {
		if err := rt.open(ctx, false); errors.Is(err, errTrustMismatch) {
			rt.fail(err)
		}
		return
	}
	call, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	if err := s.api.reg.Ready(call); err != nil {
		if ctx.Err() == nil {
			rt.fail(err)
		}
		return
	}
	rt.guard.Lock()
	if !rt.outage.active {
		if err := rt.baseline(call, s); err != nil && ctx.Err() == nil {
			rt.beginFailure(s)
		}
		rt.guard.Unlock()
		return
	}
	rt.guard.Unlock()
	if err := s.engine.write(call, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(call, `UPDATE legacy_import SET at=at WHERE singleton=1`)
		return err
	}); err != nil {
		return
	}
	s.stopRunner()
	defer s.startRunner(ctx, rt)
	rt.delivery.Lock()
	defer rt.delivery.Unlock()
	rt.guard.Lock()
	defer rt.guard.Unlock()
	replay, cancelReplay := context.WithTimeout(ctx, 20*time.Second)
	defer cancelReplay()
	if err := rt.reconcile(replay, s); err != nil {
		return
	}
	s.api.offline.Store(false)
	rt.requestRefresh()
}

func (rt *Runtime) requestRefresh() {
	select {
	case rt.refresh <- struct{}{}:
	default:
	}
}
