package monitor

import (
	"context"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"golang.org/x/net/icmp"
)

type Probe struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	Target      string `json:"target"`
	Expected    string `json:"expected"`
	IntervalSec int    `json:"interval_sec"`
	TimeoutSec  int    `json:"timeout_sec"`
	Failures    int    `json:"failures"`
	MaxMS       int    `json:"max_ms"`
	Enabled     bool   `json:"enabled"`
}

type Result struct {
	At         time.Time `json:"at"`
	Status     string    `json:"status"`
	Reason     string    `json:"reason"`
	DurationMS int64     `json:"duration_ms"`
}

type ProbeDay struct {
	From       time.Time `json:"from"`
	Successful int       `json:"successful"`
	Executed   int       `json:"executed"`
	CoveredSec int       `json:"covered_sec"`
}

type ProbeState struct {
	Probe
	Revision    int64      `json:"revision"`
	Consecutive int        `json:"consecutive"`
	Last        *Result    `json:"last"`
	Days        []ProbeDay `json:"days"`
}

func probeDays(now time.Time, previous []ProbeDay) []ProbeDay {
	first := now.UTC().Add(3 * time.Hour).Truncate(24 * time.Hour).Add(-29*24*time.Hour - 3*time.Hour)
	days := make([]ProbeDay, 30)
	for i := range days {
		days[i].From = first.Add(time.Duration(i) * 24 * time.Hour)
	}
	for _, d := range previous {
		i := int(d.From.Sub(first) / (24 * time.Hour))
		if i >= 0 && i < len(days) && d.From.Equal(days[i].From) {
			days[i] = d
		}
	}
	return days
}

type ProbeObservation struct {
	ID          string
	Revision    int64
	Result      Result
	Consecutive int
	Snapshot    Snapshot
}

func (s ProbeState) observe(result Result) ProbeObservation {
	failures := 0
	if result.Status == "down" {
		if s.Last != nil && result.At.Sub(s.due()) > time.Duration(s.IntervalSec)*time.Second/2 {
			s.Consecutive = 0
		}
		failures = min(s.Consecutive+1, s.Failures)
	}
	return ProbeObservation{s.ID, s.Revision, result, failures, s.snapshot(result, failures)}
}

func (s ProbeState) snapshot(result Result, failures int) Snapshot {
	snap := Snapshot{Source: "probe:" + s.ID, At: result.At, Complete: result.Status == "up"}
	if result.Status == "down" && failures >= s.Failures {
		snap.Complete = true
		snap.Problems = []Problem{{Key: s.ID, Category: "availability", Level: 2, Text: fmt.Sprintf("Monitor: проверка «%s» не пройдена (%s)", s.Name, result.Reason)}}
	}
	return snap
}

func (s ProbeState) apply(o ProbeObservation) ProbeState {
	s.Consecutive, s.Last = o.Consecutive, &o.Result
	s.Days = probeDays(o.Result.At, s.Days)
	if o.Result.Status == "up" || o.Result.Status == "down" {
		day := &s.Days[len(s.Days)-1]
		day.Executed++
		day.CoveredSec = min(86400, day.CoveredSec+s.IntervalSec)
		if o.Result.Status == "up" {
			day.Successful++
		}
	}
	return s
}

type Runner struct {
	engine    *Engine
	dnsFile   string
	lookup    func(context.Context, string, string) ([]netip.Addr, error)
	dial      func(context.Context, string, string) (net.Conn, error)
	listen    func(string, string) (net.PacketConn, error)
	roots     *x509.CertPool
	write     func(context.Context, []metricRow) error
	history   chan []metricRow
	lost      atomic.Uint64
	running   atomic.Bool
	jobs      sync.WaitGroup
	mu        sync.Mutex
	current   map[string]ProbeState
	committed map[string]sourceState
	active    map[string]bool
	warm      error
	OnWarm    func(ProbeObservation, error)
}

func NewRunner(engine *Engine, v *Victoria) *Runner {
	r := &Runner{engine: engine, dnsFile: "/etc/resolv.conf", dial: (&net.Dialer{}).DialContext,
		listen:  func(network, addr string) (net.PacketConn, error) { return icmp.ListenPacket(network, addr) },
		current: make(map[string]ProbeState), committed: make(map[string]sourceState),
		active: make(map[string]bool), history: make(chan []metricRow, 256)}
	r.lookup = r.lookupDNS
	if v != nil {
		r.write = func(ctx context.Context, rows []metricRow) error {
			return insertRows(ctx, v.metrics, rows, v.metrics.confirmMetrics)
		}
	}
	return r
}

type probeScanner interface{ Scan(...any) error }

func scanProbe(row probeScanner) (ProbeState, error) {
	var s ProbeState
	var id string
	var raw []byte
	if err := row.Scan(&id, &raw); err != nil {
		return s, err
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		return s, err
	}
	if _, err := s.endpoint(); err != nil || s.ID != id || uuid.Validate(id) != nil || s.Revision < 1 {
		return s, errors.New("invalid stored probe")
	}
	return s, nil
}

func (r *Runner) List(ctx context.Context) ([]ProbeState, error) {
	reg := r.engine.reg
	if err := reg.Ready(ctx); err != nil {
		return nil, err
	}
	rows, err := reg.db.QueryContext(ctx, "SELECT id,state FROM probes ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	now := reg.now()
	out := []ProbeState{}
	for rows.Next() {
		s, err := scanProbe(rows)
		if err != nil {
			return nil, err
		}
		s.Days = probeDays(now, s.Days)
		out = append(out, s)
	}
	return out, rows.Err()
}

func (r *Runner) reload(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	list, err := r.List(ctx)
	if err != nil {
		return err
	}
	r.installLocked(list)
	return nil
}

func (r *Runner) installLocked(list []ProbeState) {
	clear(r.current)
	for _, s := range list {
		r.current[s.ID] = s
	}
	r.warm = nil
}

func (r *Runner) Create(ctx context.Context, actor string, p Probe) (ProbeState, error) {
	return r.change(ctx, actor, "probe_create", p, 0)
}

func (r *Runner) Update(ctx context.Context, actor string, p Probe, revision int64) (ProbeState, error) {
	return r.change(ctx, actor, "probe_update", p, revision)
}

func (r *Runner) Delete(ctx context.Context, actor, id string, revision int64) error {
	_, err := r.change(ctx, actor, "probe_delete", Probe{ID: id}, revision)
	return err
}

func (r *Runner) change(ctx context.Context, actor, action string, p Probe, revision int64) (ProbeState, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.warm != nil {
		return ProbeState{}, r.warm
	}
	id := p.ID
	p.Kind = strings.ToLower(p.Kind)
	var next ProbeState
	var retired bool
	err := r.engine.reg.transition(ctx, actor, action, &id, func(tx *sql.Tx, now time.Time) error {
		if action != "probe_delete" {
			if _, err := p.endpoint(); err != nil {
				return err
			}
		}
		if action == "probe_create" {
			if id != "" {
				return errInvalidData
			}
			id = uuid.NewString()
			p.ID = id
			next = ProbeState{Probe: p, Revision: 1, Days: probeDays(now, nil)}
			raw, err := json.Marshal(next)
			if err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, "INSERT INTO probes(id,state) VALUES(?,?)", id, raw)
			return err
		}
		s, err := scanProbe(tx.QueryRowContext(ctx, "SELECT id,state FROM probes WHERE id=?", id))
		if errors.Is(err, sql.ErrNoRows) {
			return errGone
		}
		if err != nil {
			return err
		}
		if s.Revision != revision {
			return errMismatch
		}
		changed := p.Kind != s.Kind || p.Target != s.Target
		if !p.Enabled || changed {
			retired = true
			reason := "disabled"
			if action == "probe_delete" {
				reason = "deleted"
			}
			if err := r.engine.closeSourceTx(ctx, tx, "probe:"+id, reason); err != nil {
				return err
			}
		}
		if action == "probe_delete" {
			_, err := tx.ExecContext(ctx, "DELETE FROM probes WHERE id=?", id)
			return err
		}
		next = s
		next.Probe = p
		next.Revision++
		if !p.Enabled || s.Failures != p.Failures || s.MaxMS != p.MaxMS || s.Expected != p.Expected {
			next.Consecutive = 0
		}
		if changed {
			next.Last, next.Days, next.Consecutive = nil, nil, 0
		}
		next.Days = probeDays(now, next.Days)
		return saveProbe(ctx, tx, next)
	})
	if err != nil {
		return ProbeState{}, err
	}
	if retired {
		delete(r.committed, "probe:"+id)
	}
	if action == "probe_delete" {
		delete(r.current, id)
	} else {
		r.current[id] = next
		next.Days = slices.Clone(next.Days)
		if next.Last != nil {
			last := *next.Last
			next.Last = &last
		}
	}
	return next, nil
}

func saveProbe(ctx context.Context, tx *sql.Tx, s ProbeState) error {
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE probes SET state=? WHERE id=?", raw, s.ID)
	return err
}

func (r *Runner) Warm(cause error) {
	r.warmWithBaseline(cause, nil)
}

func (r *Runner) warmWithBaseline(cause error, states map[string]sourceState) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.warm == nil {
		r.warm = cause
	}
	if states != nil {
		for source, st := range r.committed {
			if st.at > states[source].at {
				states[source] = st
			}
		}
		clear(r.committed)
	}
}

func (r *Runner) Reconcile(ctx context.Context, o ProbeObservation, confirmed []int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reconcileLocked(ctx, o, confirmed)
}

func (r *Runner) reconcileLocked(ctx context.Context, o ProbeObservation, confirmed []int64) error {
	if o.Snapshot.Source != "probe:"+o.ID || o.Result.At.IsZero() || !o.Snapshot.At.Equal(o.Result.At) {
		return errInvalidData
	}
	engine := *r.engine
	engine.confirmed = confirmed
	accepted := false
	var committed sourceState
	err := engine.write(ctx, func(tx *sql.Tx) error {
		s, err := scanProbe(tx.QueryRowContext(ctx, "SELECT id,state FROM probes WHERE id=?", o.ID))
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if !s.Enabled || s.Revision != o.Revision || s.Last != nil && !o.Result.At.After(s.Last.At) {
			return nil
		}
		if err := saveProbe(ctx, tx, s.apply(o)); err != nil {
			return err
		}
		if err := engine.observeTx(ctx, tx, s.snapshot(o.Result, o.Consecutive), false); err != nil {
			return err
		}
		committed, err = loadSource(ctx, tx, o.Snapshot.Source)
		accepted = err == nil
		return err
	})
	if err == nil && accepted {
		r.committed[o.Snapshot.Source] = committed
		r.queueHistory(o)
	}
	return err
}

func (r *Runner) queueHistory(o ProbeObservation) {
	if r.write == nil || o.Result.Status != "up" && o.Result.Status != "down" {
		return
	}
	available := 0.
	if o.Result.Status == "up" {
		available = 1
	}
	rows := []metricRow{
		newMetric(map[string]string{"__name__": "probe_duration_ms", "probe_id": o.ID}, o.Result.At, float64(o.Result.DurationMS)),
		newMetric(map[string]string{"__name__": "probe_available", "probe_id": o.ID}, o.Result.At, available),
	}
	select {
	case r.history <- rows:
	default:
		r.lost.Add(1)
	}
}

func (r *Runner) HistoryLosses() uint64 { return r.lost.Load() }

func (r *Runner) writeHistory(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case rows := <-r.history:
			if err := r.write(ctx, rows); err != nil {
				r.lost.Add(1)
			}
		}
	}
}

func (s ProbeState) due() time.Time {
	if s.Last == nil {
		return time.Time{}
	}
	return s.Last.At.Add(time.Duration(s.IntervalSec) * time.Second)
}

func (r *Runner) dispatch(ctx context.Context) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.engine.reg.now()
	var due []ProbeState
	for _, s := range r.current {
		if s.Enabled && !r.active[s.ID] && !s.due().After(now) {
			due = append(due, s)
		}
	}
	slices.SortFunc(due, func(a, b ProbeState) int { return a.due().Compare(b.due()) })
	for _, s := range due {
		if len(r.active) >= 8 || ctx.Err() != nil {
			break
		}
		r.active[s.ID] = true
		r.jobs.Go(func() {
			result := r.Check(ctx, s.Probe)
			r.finish(ctx, s, result)
		})
	}
}

func (r *Runner) finish(ctx context.Context, s ProbeState, result Result) {
	r.mu.Lock()
	defer func() {
		delete(r.active, s.ID)
		r.mu.Unlock()
	}()
	if ctx.Err() != nil || r.current[s.ID].Revision != s.Revision {
		return
	}
	o := s.observe(result)
	if r.warm == nil {
		r.warm = r.reconcileLocked(ctx, o, nil)
	}
	if ctx.Err() != nil {
		return
	}
	r.current[s.ID] = s.apply(o)
	if r.warm != nil && r.OnWarm != nil {
		cause := r.warm
		r.mu.Unlock()
		r.OnWarm(o, cause)
		r.mu.Lock()
	}
}

func (r *Runner) Run(ctx context.Context) error {
	return r.run(ctx, true)
}

func (r *Runner) run(ctx context.Context, reload bool) error {
	if !r.running.CompareAndSwap(false, true) {
		return errBusy
	}
	defer r.running.Store(false)
	if reload {
		if err := r.reload(ctx); err != nil {
			return err
		}
	}
	var writers sync.WaitGroup
	if r.write != nil {
		for range 2 {
			writers.Go(func() { r.writeHistory(ctx) })
		}
	}
	defer writers.Wait()
	defer r.jobs.Wait()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		r.dispatch(ctx)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
