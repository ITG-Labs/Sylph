package acceptance

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing/fstest"
	"time"

	"github.com/ITG-Labs/sylph/pkg/telemetry"
	"github.com/ITG-Labs/sylph/services/collector"
)

var imageID = "sha256:" + strings.Repeat("a", 64)
var foreignID = strings.Repeat("f", 64)

type engine struct {
	id           atomic.Value
	foreignReads atomic.Int32
}

func (e *engine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		w.WriteHeader(405)
		return
	}
	main := e.id.Load().(string)
	switch r.URL.Path {
	case "/version":
		fmt.Fprint(w, `{"ApiVersion":"1.53"}`)
		return
	case "/v1.53/containers/json":
		rows := []map[string]string{{"Id": foreignID}}
		if main != "" {
			rows = append(rows, map[string]string{"Id": main})
		}
		_ = json.NewEncoder(w).Encode(rows)
		return
	case "/v1.53/events":
		return
	}
	id, action, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/v1.53/containers/"), "/")
	name := "lab-core-1"
	if id == foreignID {
		name = "foreign"
	} else if main == "" || id != main {
		w.WriteHeader(404)
		return
	}
	now := time.Now().UTC()
	switch action {
	case "json":
		fmt.Fprintf(w, `{"Id":%q,"Name":"/%s","Image":%q,
			"Config":{"Image":"core:1","Labels":{"com.docker.compose.project":"lab","com.docker.compose.service":"core","io.sylph.logs":"true"}},
			"State":{"Status":"running","OOMKilled":%t,"Health":{"Status":"healthy"}},
			"HostConfig":{"LogConfig":{"Type":"json-file"},"NetworkMode":"bridge","Memory":1048576}}`, id, name, imageID, id == main)
	case "stats":
		fmt.Fprintf(w, `{"id":%q,"read":%q,"cpu_stats":{"cpu_usage":{"total_usage":123}},"memory_stats":{"usage":2048},"networks":{"eth0":{"rx_bytes":100,"tx_bytes":100}}}`, id, now.Format(time.RFC3339Nano))
	case "logs":
		msg := "starting"
		if id == foreignID {
			e.foreignReads.Add(1)
			msg = "stopped"
		}
		at := now.Add(-time.Second).Format(time.RFC3339Nano)
		line := fmt.Sprintf("%s "+`{"time":%q,"level":"INFO","msg":%q,"service":"core","error":"private-canary"}`+"\n", at, at, msg)
		header := binary.BigEndian.AppendUint32([]byte{1, 0, 0, 0}, uint32(len(line)))
		_, _ = w.Write(append(header, line...))
	default:
		w.WriteHeader(404)
	}
}

type counters struct{ start time.Time }

func (c counters) Open(path string) (fs.File, error) {
	n := int64(time.Since(c.start) / time.Millisecond)
	value := "0"
	switch path {
	case "stat":
		value = fmt.Sprintf("cpu %d 0 0 %d 0 0 0 0", n, 3*n)
	case "meminfo":
		value = "MemTotal: 2048 kB\nMemAvailable: 1024 kB\nSwapTotal: 0 kB\nSwapFree: 0 kB"
	case "uptime":
		value = "5000"
	case "loadavg":
		value = "1 1 1"
	case "diskstats":
		value = "8 0 vda 1 0 2 0 3 0 4 0 0 0 0"
	case "class/net/eth0/statistics/rx_bytes":
		value = fmt.Sprint(n * 2500)
	case "class/net/eth0/statistics/tx_bytes":
		value = fmt.Sprint(n * 500)
	}
	return fstest.MapFS{path: {Data: []byte(value)}}.Open(path)
}

func (l *lab) collectors() func() {
	t := l.t
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	var engines []*engine
	var hosts []host
	var stops []func()
	for i, name := range []string{"Kazan", "VPS"} {
		h := l.enroll(name, "")
		hosts = append(hosts, h)
		dir := t.TempDir()
		check(t, os.Chmod(dir, 0700))
		e := new(engine)
		engines = append(engines, e)
		e.id.Store("")
		ln, err := net.Listen("unix", dir+"/engine")
		check(t, err)
		srv := http.Server{Handler: e, ReadHeaderTimeout: 2 * time.Second}
		go func() { _ = srv.Serve(ln) }()
		t.Cleanup(func() { _ = srv.Close() })
		path := dir + "/manifest"
		grant := func(id string) {
			var entries []map[string]string
			if id != "" {
				entries = append(entries, map[string]string{"instance": id, "name": "lab-core-1", "image_id": imageID, "service": "core", "project": "lab"})
			}
			data, err := json.Marshal(map[string]any{"version": 1, "logs_allowed": true, "containers": entries})
			check(t, err)
			check(t, os.WriteFile(path+".new", data, 0400))
			check(t, os.Rename(path+".new", path))
		}
		a := collector.Adapter{EngineSocket: dir + "/engine", ManifestPath: path}
		source := &collector.DockerSource{Socket: dir + "/adapter", PolicyUntil: time.Now().Add(time.Hour)}
		done := make(chan error, 1)
		go func() { done <- a.Serve(ctx, source.Socket) }()
		t.Cleanup(func() {
			cancel()
			if err := <-done; err != nil {
				t.Error(err)
			}
		})
		wait(t, "adapter", 5*time.Second, func() bool { _, err := os.Stat(source.Socket); return err == nil })
		read := func(want int) {
			samples, _, records, err := source.Read(ctx)
			check(t, err)
			if len(samples) == 0 || len(records) != want || want > 0 && records[0].Message != "starting" {
				t.Fatal("wrong Docker data", len(samples), len(records))
			}
		}
		if i == 0 {
			first, next := strings.Repeat("b", 64), strings.Repeat("c", 64)
			e.id.Store(first)
			grant(first)
			read(1)
			e.id.Store(next)
			read(0)
			grant(next)
			read(1)
		} else {
			grant("")
			read(0)
		}
		spool, err := collector.OpenSpool(h.dir+"/queue", h.id, h.client.Credential().Generation)
		check(t, err)
		sys := counters{time.Now().Add(-time.Minute)}
		sampler := &collector.Sampler{Proc: sys, Sys: sys, Interfaces: []string{"eth0"}}
		sender := collector.Sender{Client: h.client, Spool: spool, Sampler: sampler, Docker: source, ManifestPath: path}
		sent := make(chan error, 1)
		go func() { sent <- sender.Run(ctx) }()
		stop := sync.OnceFunc(func() {
			cancel()
			if err := <-sent; err != nil {
				t.Error(err)
			}
			if err := spool.Close(); err != nil {
				t.Error(err)
			}
		})
		t.Cleanup(stop)
		stops = append(stops, stop)
	}
	l.once("Kazan: lab-core-1: OOM")
	verify := func() bool {
		for i, h := range hosts {
			var card struct{ Samples []telemetry.Sample }
			l.api("GET", "hosts/"+h.id, nil, 200, &card)
			if !slices.ContainsFunc(card.Samples, func(s telemetry.Sample) bool { return s.Metric == "cpu_percent" && s.Value == 25 }) ||
				!slices.ContainsFunc(card.Samples, func(s telemetry.Sample) bool { return s.Metric == "memory_used_bytes" && s.Value == 1048576 }) {
				return false
			}
			var page struct {
				Items []struct {
					Container string
					Allowed   bool `json:"logs_allowed"`
					Samples   []telemetry.Sample
				}
			}
			l.api("GET", "containers?host_id="+h.id, nil, 200, &page)
			if len(page.Items) < 2-i {
				return false
			}
			if len(page.Items) != 2-i {
				t.Fatal("duplicate containers", i, len(page.Items))
			}
			seen := map[string]bool{}
			for _, row := range page.Items {
				if seen[row.Container] || row.Container != "foreign" && (i != 0 || row.Container != "lab-core-1") {
					t.Fatal("wrong inventory", row.Container)
				}
				seen[row.Container] = true
				if row.Allowed && (i != 0 || row.Container != "lab-core-1") {
					t.Fatal("unexpected log grant", row.Container)
				}
				if !slices.ContainsFunc(row.Samples, func(s telemetry.Sample) bool { return s.Metric == "container_memory_bytes" && s.Value == 2048 }) || row.Container == "lab-core-1" && !row.Allowed {
					return false
				}
			}
			var logs struct{ Items []telemetry.Record }
			l.api("GET", "logs?"+window(h.id).Encode(), nil, 200, &logs)
			if len(logs.Items) > 0 && i != 0 || engines[i].foreignReads.Load() != 0 {
				t.Fatal("wrong log source", i, len(logs.Items))
			}
			if i == 0 && len(logs.Items) == 0 {
				return false
			}
			for _, r := range logs.Items {
				if r.Message != "starting" || len(r.Fields) != 0 {
					t.Fatal("foreign or unsafe record")
				}
			}
		}
		return true
	}
	wait(t, "trusted logs and inventory", 60*time.Second, verify)
	return func() {
		if !verify() {
			t.Fatal("lost inventory or trusted logs")
		}
		cancel()
		for _, stop := range stops {
			stop()
		}
		t.Log("2 Collector senders, Docker replacement, foreignLogCount=0")
	}
}
