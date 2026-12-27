package acceptance

import (
	"context"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ITG-Labs/sylph/pkg/telemetry"
	"github.com/ITG-Labs/sylph/services/collector"
)

type interrupted struct {
	*telemetry.Client
	failed atomic.Bool
}

func (s *interrupted) Upload(ctx context.Context, stream string, data []byte) (telemetry.Ack, int, error) {
	ack, status, err := s.Client.Upload(ctx, stream, data)
	if status == 0 && err != nil && ctx.Err() == nil {
		s.failed.Store(true)
	}
	return ack, status, err
}

func (l *lab) databaseFailures(h host) {
	t := l.t
	l.compose("", "stop", "postgres")
	core := l.procs["core"]
	exit := make(chan error, 1)
	go func() { exit <- core.Wait() }()
	delete(l.procs, "core")
	select {
	case <-exit:
		if core.ProcessState.ExitCode() != 1 {
			t.Fatal("unexpected Core exit", core.ProcessState)
		}
	case <-time.After(30 * time.Second):
		_ = core.Process.Kill()
		t.Fatal("Core did not exit after losing PostgreSQL")
	}
	l.upload(h, "metrics", 3, 200)
	l.compose("", "up", "-d", "--wait", "postgres")
	l.source("postgres", false)
	l.startCore()
	l.awaitSnapshot()
	t.Log("PostgreSQL outage: Core exited, Monitor independent")
	for i, store := range []string{"vm", "vl"} {
		stream, other := "metrics", "logs"
		if i == 1 {
			stream, other = other, stream
		}
		blocked := l.packet(h, stream, 4+2*i)
		l.compose("", "stop", store)
		l.send(h, blocked, 503)
		l.upload(h, other, 5+2*i, 200)
		l.once("🔴 Monitor: хранилище " + stream + " недоступно для записи")
		l.stop("monitor")
		l.compose(store, "up", "-d", "--wait", store)
		l.source(store, true)
		l.startMonitor()
		l.send(h, blocked, 503)
		l.upload(h, other, 8+i, 200)
		l.stop("monitor")
		l.compose("", "up", "-d", "--wait", store)
		l.source(store, false)
		l.startMonitor()
		l.send(h, blocked, 200)
		l.once("🟢 Починилось: Monitor: хранилище " + stream)
		l.once("🔴 Monitor: хранилище " + stream + " недоступно для записи")
		t.Log(store, "stopped, read-only, recovered identical packet; independent stream delivered")
	}
	l.history(h, 6, 8, 5, 2)
	l.registryFailures(h)
}

func (l *lab) registryFailures(h host) {
	t := l.t
	link := l.dir + "/registry/registry.db.identity"
	check(t, os.Rename(link, link+".away"))
	l.api("POST", "hosts", map[string]string{"name": "blocked"}, 503, nil)
	client := h
	c, err := telemetry.LoadClient(h.dir)
	check(t, err)
	client.client = c
	l.upload(client, "metrics", 10, 503)
	l.once("🔴 Monitor: реестр SQLite недоступен")
	var degraded struct {
		Stale    bool
		Registry struct{ Status string }
	}
	l.api("GET", "overview", nil, 200, &degraded)
	if !degraded.Stale || degraded.Registry.Status != "down" {
		t.Fatal("SQLite outage hidden from operator")
	}
	check(t, os.Rename(link+".away", link))
	wait(t, "SQLite", 30*time.Second, func() bool { status, _ := get(l.admin, l.monitor+"/v1/admin/hosts"); return status == 200 })
	l.upload(client, "metrics", 11, 200)
	l.once("🟢 Починилось: Monitor: реестр SQLite")
	l.card(h, "active")
	t.Log("SQLite warm recovery: existing binding active")
	l.stop("monitor")
	db := l.dir + "/registry/registry.db"
	check(t, os.Rename(db, db+".away"))
	restarted := time.Now()
	l.launchExtendedMonitor()
	l.deliveredSince("🔴 Monitor: реестр SQLite недоступен", 35*time.Second, restarted)
	l.api("POST", "hosts", map[string]string{"name": "blocked-cold"}, 503, nil)
	blocked := l.packet(h, "metrics", 12)
	l.send(h, blocked, 503)
	if _, err := os.Stat(db); !os.IsNotExist(err) {
		t.Fatal("expected registry to remain absent during cold start")
	}
	check(t, os.Rename(db+".away", db))
	l.awaitRegistry()
	l.send(h, blocked, 200)
	l.card(h, "active")
	l.deliveredSince("🟢 Починилось: Monitor: реестр SQLite", 35*time.Second, restarted)
	t.Log("SQLite cold recovery: admin and original client rejected with 503, same packet ACK after database return, existing binding active")
}

func (l *lab) partition(h host) {
	t := l.t
	l.stop("monitor")
	l.stop("core")
	var cut atomic.Bool
	var blocks, watchBlocks, success, heartbeats atomic.Int32
	gate := func(target, role, server, key string) string {
		u, err := url.Parse(target)
		check(t, err)
		proxy := httputil.NewSingleHostReverseProxy(u)
		proxy.Transport = &http.Transport{TLSClientConfig: l.clientTLS(role, server)}
		proxy.ModifyResponse = func(r *http.Response) error {
			if r.StatusCode == 200 {
				if role == "core-watch" {
					success.Add(1)
				} else if r.Request.URL.Path == "/v1/services/heartbeat" {
					heartbeats.Add(1)
				}
			}
			return nil
		}
		return l.serveTLS(key, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if cut.Load() {
				if role == "monitor" {
					blocks.Add(1)
				} else {
					watchBlocks.Add(1)
				}
				w.WriteHeader(503)
				return
			}
			proxy.ServeHTTP(w, r)
		}))
	}
	l.state = gate(l.core, "monitor", "core", "core")
	l.watch = gate(l.monitor, "core-watch", "monitor", "server")
	l.startMonitor()
	l.startCore()
	l.awaitSnapshot()
	wait(t, "both watch directions", 75*time.Second, func() bool { return success.Load() > 0 && heartbeats.Load() > 0 })
	l.upload(h, "metrics", 13, 200)
	start := time.Now()
	cut.Store(true)
	wait(t, "two-sided partition", 45*time.Second, func() bool { return blocks.Load() > 0 && watchBlocks.Load() > 0 })
	var view struct {
		Stale bool
		Core  struct{ Status string }
		At    *time.Time `json:"core_observed_at"`
	}
	wait(t, "last known Core snapshot", 20*time.Second, func() bool {
		l.api("GET", "overview", nil, 200, &view)
		return view.Stale && view.Core.Status == "down" && view.At != nil
	})
	l.stop("monitor")
	spool := func() *collector.Spool {
		q, err := collector.OpenSpool(h.dir+"/queue", h.id, h.client.Credential().Generation)
		check(t, err)
		return q
	}
	q := spool()
	batch := l.packet(h, "metrics", 14)
	check(t, q.Put(batch))
	client := &interrupted{Client: h.client}
	begin := func() func() {
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		sender := collector.Sender{Client: client, Spool: q}
		go func() { done <- sender.Run(ctx) }()
		return func() { cancel(); check(t, <-done) }
	}
	stop := begin()
	wait(t, "failed upload to stopped Monitor", 12*time.Second, client.failed.Load)
	stop()
	if n, lost := q.Stats(); n == 0 || lost != 0 {
		t.Fatal("packet lost during outage")
	}
	check(t, q.Close())
	l.startMonitor()
	q = spool()
	defer q.Close()
	wait(t, "2 and 3 minute confirmations", 250*time.Second, func() bool {
		l.mu.Lock()
		defer l.mu.Unlock()
		var monitor, core bool
		for _, m := range l.messages {
			switch {
			case strings.HasPrefix(m.Text, "🔴 Monitor: ядро недоступно"):
				if m.at.Sub(start) < 120*time.Second {
					t.Fatal("early Core alarm")
				}
				monitor = true
			case strings.HasPrefix(m.Text, "Core: потеряна связь с Monitor"):
				if m.at.Sub(start) < 180*time.Second {
					t.Fatal("early Monitor alarm")
				}
				core = true
			}
		}
		return monitor && core
	})
	l.once("🔴 Monitor: ядро недоступно")
	l.once("Core: потеряна связь с Monitor")
	l.once("🔴 matrix: нет связи с Collector")
	l.api("GET", "overview", nil, 200, nil)
	cut.Store(false)
	l.awaitSnapshot()
	stop = begin()
	wait(t, "replay", 45*time.Second, func() bool { size, lost := q.Stats(); return size == 0 && lost == 0 })
	stop()
	var card struct{ Stale bool }
	l.api("GET", "hosts/"+h.id, nil, 200, &card)
	if !card.Stale {
		t.Fatal("replay falsely marked Collector live")
	}
	query := window(h.id)
	query.Set("metric", "cpu_percent")
	query.Set("from", batch.At.Add(-time.Millisecond).Format(time.RFC3339Nano))
	var result struct {
		Items []struct{ Points []struct{ Max *float64 } }
	}
	l.api("GET", "series?"+query.Encode(), nil, 200, &result)
	if len(result.Items) != 1 || len(result.Items[0].Points) == 0 || result.Items[0].Points[0].Max == nil || *result.Items[0].Points[0].Max != 33 {
		t.Fatal("missing replay at original time")
	}
	l.upload(h, "metrics", 15, 200)
	l.delivered("Core: связь с Monitor восстановлена", 100*time.Second)
	l.once("🟢 Починилось: matrix: нет связи с Collector")
	l.once("🟢 Починилось: Monitor: ядро недоступно")
	l.once("Core: потеряна связь с Monitor")
	var page struct {
		Items []struct {
			Source, Status string
			Duration       int `json:"duration_sec"`
		}
	}
	wait(t, "imported watch recovery", 30*time.Second, func() bool {
		l.api("GET", "incidents", nil, 200, &page)
		for _, row := range page.Items {
			if row.Source == "core-watch" && row.Status == "resolved" && row.Duration > 0 {
				return true
			}
		}
		return false
	})
	l.once("🔴 Monitor: ядро недоступно")
	l.once("🔴 matrix: нет связи с Collector")
	l.once("Core: связь с Monitor восстановлена")
	t.Logf("partition: blocked requests monitor=%d core=%d, deliveredPerChat=1, stale backlog replayed", blocks.Load(), watchBlocks.Load())
}
