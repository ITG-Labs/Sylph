package monitor

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type Runtime struct {
	cfg       *Config
	source    Source
	msg       Messenger
	heartbeat func(context.Context)
	log       *slog.Logger
	now       func() time.Time
	current   atomic.Pointer[session]
	live      liveStatus
	lock      *os.File
	guard     sync.Mutex
	delivery  sync.Mutex
	outage    emergency
	refresh   chan struct{}
}

type session struct {
	api            *API
	handler        http.Handler
	engine         *Engine
	runner         *Runner
	stop           context.CancelFunc
	done           chan struct{}
	collectorAfter string
	collectorLimit int
}

func NewRuntime(cfg *Config, source Source, msg Messenger, heartbeat func(context.Context), log *slog.Logger) *Runtime {
	return &Runtime{cfg: cfg, source: source, msg: msg, heartbeat: heartbeat, log: log, now: time.Now, refresh: make(chan struct{}, 1)}
}

func (rt *Runtime) Run(parent context.Context) error {
	front, err := newFrontend(rt.cfg)
	if err != nil {
		return err
	}
	if _, err := NewVictoria(&Registry{}, rt.cfg.MetricsURL, rt.cfg.LogsURL); err != nil {
		return err
	}
	listener, err := net.Listen("tcp", rt.cfg.Listen)
	if err != nil {
		return err
	}
	defer listener.Close()
	return rt.serve(parent, front, listener, 10*time.Second, func(ctx context.Context) error {
		return rt.open(ctx, true)
	})
}

func (rt *Runtime) serve(parent context.Context, front *API, listener net.Listener, grace time.Duration, initial func(context.Context) error) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	defer func() {
		if s := rt.current.Load(); s != nil {
			s.stopRunner()
			s.api.reg.Close()
		}
		if rt.lock != nil {
			rt.lock.Close()
		}
	}()
	lock, lockErr := lockRegistry(ctx, rt.cfg.RegistryDir, true)
	if errors.Is(lockErr, syscall.EWOULDBLOCK) {
		return lockErr
	}
	rt.lock = lock
	var workers sync.WaitGroup
	ready := make(chan struct{})
	workers.Go(func() {
		err := lockErr
		if err == nil {
			err = initial(ctx)
		}
		if err != nil && ctx.Err() == nil {
			rt.fail(err)
		}
		close(ready)
		periodic(ctx, time.Second, func() { rt.checkRegistry(ctx) })
	})
	select {
	case <-ready:
	case <-time.After(grace):
		rt.guard.Lock()
		if ctx.Err() == nil && rt.current.Load() == nil && !rt.outage.active {
			rt.log.Warn("registry_unavailable", "cause", "registry startup still pending")
			rt.beginFailure(nil)
		}
		rt.guard.Unlock()
	case <-ctx.Done():
	}
	if ctx.Err() != nil {
		workers.Wait()
		return nil
	}
	cold := front.Handler()
	server := &http.Server{
		TLSConfig: front.TLSConfig(), ConnContext: front.ConnContext,
		ConnState: func(conn net.Conn, state http.ConnState) {
			if s := rt.current.Load(); s != nil {
				s.api.ConnState(conn, state)
			}
		},
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if s := rt.current.Load(); s != nil {
				s.handler.ServeHTTP(w, r)
				return
			}
			cold.ServeHTTP(w, r)
		}),
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second,
		IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10,
	}
	serverErr := make(chan error, 1)
	workers.Go(func() { serverErr <- server.ServeTLS(listener, "", "") })
	commands := &Monitor{src: rt.source, msg: rt.msg, chats: rt.cfg.ChatIDs, loc: rt.cfg.Location, log: rt.log, now: rt.now}
	workers.Go(func() { commands.Poll(ctx) })
	workers.Go(func() { rt.heartbeat(ctx) })
	workers.Go(func() { rt.pollCore(ctx) })
	workers.Go(func() { periodic(ctx, 2*time.Second, func() { rt.deliver(ctx) }) })
	schedule := func(every, budget time.Duration, run func(*session, context.Context)) {
		workers.Go(func() {
			periodic(ctx, every, func() {
				s := rt.current.Load()
				if s == nil || s.api.offline.Load() {
					return
				}
				call, cancel := context.WithTimeout(ctx, budget)
				defer cancel()
				run(s, call)
			})
		})
	}
	for _, stream := range []string{"metrics", "logs"} {
		schedule(10*time.Second, 6*time.Second, func(s *session, ctx context.Context) { s.checkStorage(ctx, stream) })
	}
	schedule(3*time.Second, 5*time.Second, func(s *session, ctx context.Context) {
		if err := s.collectors(ctx); err != nil && ctx.Err() != context.Canceled && !s.api.offline.Load() {
			rt.log.Warn("collector_check_failed")
		}
	})
	schedule(time.Minute, 15*time.Second, (*session).maintain)
	var err error
	select {
	case <-ctx.Done():
	case err = <-serverErr:
	}
	cancel()
	shutdown, stop := context.WithTimeout(context.Background(), 15*time.Second)
	defer stop()
	if server.Shutdown(shutdown) != nil {
		_ = server.Close()
	}
	workers.Wait()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func periodic(ctx context.Context, every time.Duration, work func()) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for ctx.Err() == nil {
		work()
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (rt *Runtime) open(ctx context.Context, initialize bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if rt.lock == nil {
		lock, err := lockRegistry(ctx, rt.cfg.RegistryDir, initialize)
		if err != nil {
			return err
		}
		rt.lock = lock
	}
	locked, err := rt.lock.Stat()
	if err != nil {
		return err
	}
	current, err := os.Lstat(rt.lock.Name())
	if err != nil || !os.SameFile(locked, current) {
		return errors.New("registry directory changed")
	}
	reg, err := openLocked(ctx, rt.lock.Name(), initialize)
	if err != nil {
		return err
	}
	api, err := NewAPI(reg, rt.cfg)
	if err == nil {
		var s *session
		s, err = rt.attach(ctx, api)
		if err == nil {
			s.startRunner(ctx, rt)
			return nil
		}
	}
	reg.Close()
	return err
}

func (rt *Runtime) attach(ctx context.Context, api *API) (*session, error) {
	v, err := NewVictoria(api.reg, rt.cfg.MetricsURL, rt.cfg.LogsURL)
	if err != nil {
		return nil, err
	}
	e := NewEngine(api.reg, rt.msg, *rt.cfg)
	if err = e.ImportLegacy(ctx, rt.cfg.StatePath); err != nil {
		return nil, err
	}
	s := &session{api: api, engine: e, runner: NewRunner(e, v)}
	s.runner.OnWarm = func(o ProbeObservation, cause error) {
		rt.fail(cause)
		rt.guard.Lock()
		defer rt.guard.Unlock()
		rt.remember(o.Snapshot, &o, nil)
	}
	if err := rt.live.loadCore(ctx, api.reg); err != nil {
		return nil, err
	}
	rt.guard.Lock()
	cold := rt.outage.active
	rt.guard.Unlock()
	var base emergency
	if !cold {
		if err := s.runner.reload(ctx); err != nil {
			return nil, err
		}
		base, err = s.readBaseline(ctx)
		if err != nil {
			return nil, err
		}
	}
	rt.delivery.Lock()
	defer rt.delivery.Unlock()
	rt.guard.Lock()
	defer rt.guard.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	recovering := rt.outage.active
	if recovering {
		if err := rt.reconcile(ctx, s); err != nil {
			return nil, err
		}
	} else {
		rt.outage = base
	}
	rt.live.local = map[string]time.Time{"monitor-server": api.server.Leaf.NotAfter, "collector-ca": api.collectorCA.NotAfter}
	api.SetSink(v)
	api.enableAdmin(e, s.runner, &rt.live)
	api.admin.onChange = func(ctx context.Context) {
		rt.guard.Lock()
		defer rt.guard.Unlock()
		if !rt.outage.active && ctx.Err() == nil {
			_ = rt.baseline(ctx, s)
		}
	}
	s.handler = api.Handler()
	rt.current.Store(s)
	if recovering {
		rt.requestRefresh()
	}
	return s, nil
}

func (s *session) startRunner(ctx context.Context, rt *Runtime) {
	run, cancel := context.WithCancel(ctx)
	s.stop, s.done = cancel, make(chan struct{})
	go func() {
		defer close(s.done)
		if err := s.runner.run(run, false); err != nil && run.Err() == nil {
			rt.fail(err)
		}
	}()
}

func (s *session) stopRunner() {
	if s.stop != nil {
		s.stop()
		<-s.done
		s.stop = nil
	}
}

func (rt *Runtime) pollCore(ctx context.Context) {
	at := rt.now().UTC()
	tick := time.NewTicker(rt.cfg.Interval)
	defer tick.Stop()
	for ctx.Err() == nil {
		call, cancel := context.WithTimeout(ctx, min(20*time.Second, rt.cfg.Interval-time.Second))
		var st *State
		var err error
		if core, ok := rt.source.(*CoreClient); ok {
			if s := rt.current.Load(); s != nil && !s.api.offline.Load() {
				st, err = core.PollWatch(call, s.engine)
			} else {
				st, err = core.StateAfter(call, 0)
			}
		} else {
			st, err = rt.source.State(call)
		}
		cancel()
		if ctx.Err() != nil {
			return
		}
		if st != nil && err != nil {
			rt.log.Warn("watch_import_failed")
			err = nil
		}
		write, stop := context.WithTimeout(ctx, 5*time.Second)
		rt.recordCore(write, at, st, err)
		stop()
		select {
		case <-ctx.Done():
			return
		case <-rt.refresh:
			at = rt.now().UTC()
			tick.Reset(rt.cfg.Interval)
		case scheduled := <-tick.C:
			at = at.Add(rt.cfg.Interval)
			if scheduled.Sub(at) > rt.cfg.Interval/2 {
				at = scheduled.UTC()
			}
		}
	}
}

func (rt *Runtime) recordCore(ctx context.Context, at time.Time, st *State, cause error) {
	if st == nil && cause == nil {
		cause = errInvalidData
	}
	link, core := coreSnapshots(at, st, cause)
	_, validationErr := core.validate()
	invalid := validationErr != nil || errors.Is(cause, errInvalidData)
	if invalid {
		link = Snapshot{Source: "core-link", At: at}
		core = Snapshot{Source: "core", At: at}
		st, cause = nil, errInvalidData
		rt.log.Warn("invalid_core_snapshot")
	}
	rt.guard.Lock()
	defer rt.guard.Unlock()
	rt.live.observeCore(at, st, cause)
	s := rt.current.Load()
	if s != nil && !rt.outage.active {
		err := s.engine.observeCorePair(ctx, link, core, st, rt.outage.states)
		if err == nil {
			return
		}
		if errors.Is(err, errInvalidData) || ctx.Err() != nil {
			rt.log.Warn("core_observation_failed")
			return
		}
		rt.beginFailure(s)
	}
	if invalid {
		rt.outage.lost++
	}
	rt.remember(link, nil, nil)
	if s != nil {
		rt.remember(core, nil, st)
	}
}
