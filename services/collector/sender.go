package collector

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ITG-Labs/sylph/pkg/telemetry"
)

type Session interface {
	Credential() telemetry.Credential
	Check() error
	Renew(context.Context) error
	Upload(context.Context, string, []byte) (telemetry.Ack, int, error)
}

type Sender struct {
	Client       Session
	Spool        *Spool
	Sampler      *Sampler
	Docker       *DockerSource
	ManifestPath string
	renewal      atomic.Value
}

func (s *Sender) Run(ctx context.Context) error {
	if s.Client == nil || s.Spool == nil {
		return errors.New("missing collector client or spool")
	}
	if err := s.Client.Check(); err != nil {
		return err
	}
	c := s.Client.Credential()
	st := s.Spool.policy(true)
	if c.HostID != st.HostID || c.Generation != st.Generation || !c.ExpiresAt.After(time.Now()) {
		return telemetry.ErrReenroll
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var workers sync.WaitGroup
	start := func(fn func() error) {
		workers.Go(func() {
			if err := fn(); err != nil {
				cancel(err)
			}
		})
	}
	s.renewal.Store("ok")
	start(func() error { return s.renew(ctx) })
	metrics, logs := make(chan struct{}, 1), make(chan struct{}, 1)
	start(func() error { return s.send(ctx, "metrics", metrics) })
	start(func() error { return s.send(ctx, "logs", logs) })
	start(func() error {
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for ctx.Err() == nil {
			if err := s.Client.Check(); err != nil {
				return err
			}
			if s.Sampler != nil {
				if err := s.collect(ctx, time.Now()); err != nil {
					return err
				}
			}
			for _, ch := range []chan struct{}{metrics, logs} {
				select {
				case ch <- struct{}{}:
				default:
				}
			}
			select {
			case <-ctx.Done():
				return nil
			case <-ticker.C:
			}
		}
		return nil
	})
	workers.Wait()
	if errors.Is(context.Cause(ctx), context.Canceled) {
		return nil
	}
	return context.Cause(ctx)
}

func jitter(delay time.Duration) time.Duration {
	return delay + rand.N(delay/4)
}

func (s *Sender) renew(ctx context.Context) error {
	delay := time.Minute
	for ctx.Err() == nil {
		c := s.Client.Credential()
		wait := time.Until(c.RenewAt())
		if wait <= 0 {
			if !time.Now().Before(c.ExpiresAt) {
				return telemetry.ErrReenroll
			}
			s.renewal.Store("pending")
			err := s.Client.Renew(ctx)
			if errors.Is(err, telemetry.ErrReenroll) {
				return err
			}
			if err == nil {
				delay = time.Minute
				s.renewal.Store("ok")
				continue
			}
			if !errors.Is(err, telemetry.ErrRenewTooEarly) {
				s.renewal.Store("failed")
			}
			wait = min(jitter(delay), time.Until(c.ExpiresAt))
			delay = min(delay*2, 15*time.Minute)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
	}
	return nil
}

func (s *Sender) send(ctx context.Context, stream string, wake <-chan struct{}) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-wake:
		}
		for delay := 5 * time.Second; ; delay = min(2*delay, time.Minute) {
			retry, err := s.flush(ctx, stream)
			if err != nil {
				return err
			}
			if !retry {
				break
			}
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(jitter(delay)):
			}
			select {
			case <-wake:
			default:
			}
		}
	}
}

func (s *Sender) manifest() installation {
	return (&Adapter{ManifestPath: s.ManifestPath}).installation()
}

func (s *Sender) flush(ctx context.Context, stream string) (bool, error) {
	q := s.Spool
	for i := 0; i < 3 && ctx.Err() == nil; i++ {
		var st spoolState
		if stream == "logs" {
			st = q.policy(s.manifest().LogsAllowed)
			if st.Until.IsZero() {
				return false, nil
			}
		}
		p, err := q.next(stream, i == 0)
		if err != nil || p.id == "" {
			return false, err
		}
		send, cancel := ctx, func() {}
		if stream == "logs" {
			send, cancel = q.logContext(ctx, st)
			if send.Err() != nil {
				cancel()
				return false, nil
			}
		}
		ack, status, err := s.Client.Upload(send, p.stream, p.data)
		cancel()
		switch {
		case errors.Is(err, telemetry.ErrReenroll) || status == http.StatusUnauthorized || status == http.StatusForbidden && stream == "metrics" || status == http.StatusGone:
			return false, telemetry.ErrReenroll
		case status == http.StatusForbidden:
			return false, q.withdraw()
		case status == http.StatusOK && err == nil && ack.ID == p.id:
			if err := q.confirm(p, ack, s.manifest().LogsAllowed); err != nil {
				return false, err
			}
		case status >= 400 && status < 500 && status != http.StatusTooManyRequests && status != http.StatusRequestTimeout:
			q.mu.Lock()
			err = q.ack(p, true)
			q.mu.Unlock()
			if err != nil {
				return false, err
			}
		default:
			return true, nil
		}
	}
	return false, nil
}

func (s *Sender) collect(ctx context.Context, now time.Time) error {
	q := s.Spool
	samples, events := s.Sampler.Read(now)
	now = now.UTC()
	renewal, _ := s.renewal.Load().(string)
	if renewal == "" {
		renewal = "unknown"
	}
	events[0].Fields["renewal"] = renewal
	size, lost := q.Stats()
	samples = append(samples, telemetry.Sample{Metric: "collector_queue_bytes", Value: float64(size)}, telemetry.Sample{Metric: "collector_losses_total", Value: float64(lost)})
	m := s.manifest()
	st := q.policy(m.LogsAllowed)
	d := s.Docker
	var result dockerResult
	err := errDocker
	if d != nil {
		d.Since = st.Since
		if d.Since.Before(now.Add(-telemetry.MetricRetention+time.Minute)) || d.Since.After(now) {
			d.Since = time.Time{}
		}
		d.PolicyUntil, d.Cursors = st.Until, nil
		if !st.Until.IsZero() {
			d.Cursors = logPositions(st, m, now)
			if len(d.Cursors) > 900 {
				d.PolicyUntil, d.Cursors = time.Time{}, nil
			}
		}
		read, cancel := ctx, func() {}
		if !d.PolicyUntil.IsZero() {
			read, cancel = q.logContext(ctx, st)
		}
		result.Samples, result.Events, result.Logs, err = d.Read(read)
		cancel()
		result.Cursors = d.NextCursors
	}
	if ctx.Err() != nil {
		return nil
	}
	if err != nil {
		result.event(now, "docker_snapshot", "", map[string]string{"status": "partial"})
		result.status(now, "", "docker", "unavailable")
	}
	recent, ok := mergeEvents(&result, st, now)
	if err := s.queueMetrics(now, st.Generation, append(samples, result.Samples...), events, result.Events); err != nil {
		return err
	}
	since := st.Since
	if ok {
		since = now.Add(-time.Second)
	}
	if ok || !slices.Equal(st.Recent, recent) {
		if err := q.checkpoint(since, recent); err != nil {
			return err
		}
	}
	if d == nil || d.PolicyUntil.IsZero() || err != nil {
		return nil
	}
	current := s.manifest()
	if !current.LogsAllowed {
		return q.withdraw()
	}
	if !slices.Equal(current.Containers, m.Containers) {
		return nil
	}
	for id, pos := range result.Cursors {
		if previous, exists := d.Cursors[id]; exists && (pos.At.After(previous.At) || pos.At.Equal(previous.At) && pos.Offset >= previous.Offset) {
			d.Cursors[id] = pos
		}
	}
	return q.commitLogs(st, telemetry.Batch{Version: 1, Generation: st.Generation, Stream: "logs", At: now, Logs: result.Logs}, d.Cursors)
}

func logPositions(st spoolState, m installation, now time.Time) map[string]LogCursor {
	cursors := map[string]LogCursor{}
	for _, entry := range m.Containers {
		pos := st.Cursors[entry.Instance]
		if pos.At.Before(st.AuthorizedAt) || pos.At.Before(now.Add(-telemetry.LogRetention)) || pos.At.After(now) {
			pos = LogCursor{At: st.AuthorizedAt}
			if pos.At.Before(now.Add(-telemetry.LogRetention)) {
				pos.At = now
			}
		}
		cursors[entry.Instance] = pos
	}
	return cursors
}

func mergeEvents(r *dockerResult, st spoolState, now time.Time) ([]string, bool) {
	seen := map[string]bool{}
	for _, id := range st.Recent {
		seen[id] = true
	}
	recent := slices.Clone(st.Recent)
	ok := false
	events := r.Events[:0]
	for _, e := range r.Events {
		switch e.Kind {
		case "docker_snapshot", "container":
			e.At = now
		case "source_status":
			if e.Fields["source"] == "docker" {
				ok = e.Fields["status"] == "ok"
			}
		default:
			if seen[e.ID] {
				continue
			}
			seen[e.ID] = true
			recent = append(recent, e.ID)
		}
		events = append(events, e)
	}
	r.Events = events
	return recent[max(0, len(recent)-1024):], ok
}

func (s *Sender) queueMetrics(now time.Time, generation uint64, samples []telemetry.Sample, host, docker []telemetry.Event) error {
	var overflow []telemetry.Event
	live := host[:1:1]
	for _, e := range docker {
		if e.Kind == "docker_snapshot" || e.Kind == "source_status" && e.Fields["source"] == "docker" {
			live = append(live, e)
		}
	}
	for _, e := range docker {
		if e.Kind == "container" {
			live = append(live, e)
		}
	}
	if len(live) > telemetry.MaxRecords {
		for _, e := range live {
			if e.Kind == "docker_snapshot" {
				e.Fields["status"] = "partial"
			}
		}
		overflow = live[telemetry.MaxRecords:]
		live = live[:telemetry.MaxRecords:telemetry.MaxRecords]
	}
	overflow = append(overflow, host[1:]...)
	for _, e := range docker {
		if e.Kind != "container" && e.Kind != "docker_snapshot" && (e.Kind != "source_status" || e.Fields["source"] != "docker") {
			overflow = append(overflow, e)
		}
	}
	n := min(telemetry.MaxRecords-len(live), len(overflow))
	live = append(live, overflow[:n]...)
	overflow = overflow[n:]
	s.Spool.mu.Lock()
	defer s.Spool.mu.Unlock()
	put := func(points []telemetry.Sample, events []telemetry.Event) error {
		return s.Spool.put(telemetry.Batch{Version: 1, Generation: generation, Stream: "metrics", At: now, Samples: points, Events: events})
	}
	rest := samples[min(len(samples), telemetry.MaxSamples):]
	for len(rest) > 0 || len(overflow) > 0 {
		ns, ne := min(len(rest), telemetry.MaxSamples), min(len(overflow), telemetry.MaxRecords)
		if err := put(rest[:ns], overflow[:ne]); err != nil {
			return err
		}
		rest, overflow = rest[ns:], overflow[ne:]
	}
	if err := put(samples[:min(len(samples), telemetry.MaxSamples)], live); err != nil {
		return err
	}
	return s.Spool.save()
}
