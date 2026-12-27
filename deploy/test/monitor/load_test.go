package acceptance

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ITG-Labs/sylph/pkg/telemetry"
	"github.com/ITG-Labs/sylph/services/collector"
	"github.com/ITG-Labs/sylph/services/monitor"
)

func TestMonitorLoad(t *testing.T) {
	l := newLab(t)
	l.startCore()
	l.startMonitor()
	l.awaitSnapshot()
	l.measure()
}

const waves = 30

type samples struct {
	sync.Mutex
	values map[string][]time.Duration
}

func (s *samples) add(key string, d time.Duration) {
	s.Lock()
	defer s.Unlock()
	s.values[key] = append(s.values[key], d)
}

type session struct {
	*telemetry.Client
	stats *samples
}

func (s session) Upload(ctx context.Context, stream string, data []byte) (telemetry.Ack, int, error) {
	start := time.Now()
	ack, status, err := s.Client.Upload(ctx, stream, data)
	s.stats.add(fmt.Sprintf("%s/%d", stream, status), time.Since(start))
	if err == nil && status == 200 {
		r, e := gzip.NewReader(bytes.NewReader(data))
		if e != nil {
			return ack, status, e
		}
		defer r.Close()
		var b telemetry.Batch
		if json.NewDecoder(r).Decode(&b) != nil || ack.ID != b.ID {
			return ack, status, fmt.Errorf("wrong ACK")
		}
		s.stats.add("age/"+stream, time.Since(b.At))
	}
	return ack, status, err
}

func metrics(i, tick int, at time.Time, gen uint64) telemetry.Batch {
	b := telemetry.Batch{Version: 1, Generation: gen, Stream: "metrics", At: at}
	for _, name := range strings.Fields("cpu_percent cpu_iowait_percent cpu_steal_percent load1 load5 load15 memory_total_bytes memory_available_bytes memory_used_bytes memory_used_percent swap_total_bytes swap_used_bytes uptime_seconds collector_queue_bytes collector_losses_total") {
		value := float64(i + tick + 10)
		if strings.HasPrefix(name, "collector_") {
			value = 0
		}
		b.Samples = append(b.Samples, telemetry.Sample{Metric: name, Value: value})
	}
	for _, name := range strings.Fields("disk_total_bytes disk_used_bytes disk_available_bytes disk_used_percent disk_read_bytes_per_second disk_write_bytes_per_second disk_reads_per_second disk_writes_per_second net_rx_bytes_per_second net_tx_bytes_per_second net_rx_errors_per_second net_tx_errors_per_second net_rx_drops_per_second") {
		b.Samples = append(b.Samples, telemetry.Sample{Metric: name, Device: "device", Value: 42})
	}
	event := func(kind, key string, fields map[string]string) {
		b.Events = append(b.Events, telemetry.Event{ID: fmt.Sprintf("%s-%d-%d", kind, tick, len(b.Events)), At: at, Kind: kind, Container: key, Fields: fields})
	}
	event("collector", "", map[string]string{"version": "load", "os": "linux", "renewal": "ok"})
	event("docker_snapshot", "", map[string]string{"status": "complete"})
	for j := range 8 {
		key := fmt.Sprintf("app-%d", j)
		for _, name := range strings.Fields("container_cpu_percent container_cpu_limit_cores container_memory_bytes container_memory_limit_bytes container_read_bytes_per_second container_write_bytes_per_second container_rx_bytes_per_second container_tx_bytes_per_second container_restarts_total") {
			b.Samples = append(b.Samples, telemetry.Sample{Metric: name, Container: key, Value: float64(j)})
		}
		event("container", key, map[string]string{"instance": fmt.Sprintf("%064x", 8*i+j), "state": "running", "health": "healthy", "restarts": "0", "service": "core", "project": "sylph-core", "trusted": "true", "logs": "eligible"})
	}
	return b
}

type producer struct {
	host
	sender  *collector.Sender
	at      [waves + 1]time.Time
	records map[string]telemetry.Record
}

func (p *producer) produce(i, tick int) error {
	at := time.Now().UTC().Truncate(time.Millisecond)
	p.at[tick] = at
	gen := p.client.Credential().Generation
	b := metrics(i, tick, at, gen)
	if len(b.Samples) != 100 {
		return fmt.Errorf("wrong series count")
	}
	if err := p.sender.Spool.Put(b); err != nil || tick == 0 {
		return err
	}
	logs := telemetry.Batch{Version: 1, At: at, Generation: gen, Stream: "logs"}
	for j := range 5 {
		n := i*10000 + 10*tick + j
		r := telemetry.Record{At: at.Add(-time.Duration(j) * time.Millisecond), ID: fmt.Sprintf("%064x", n), Level: "INFO", Service: "core", Message: "http_request",
			RequestID: fmt.Sprintf("badcafe0-4c1a-4000-abcd-%012x", n), Fields: map[string]string{"method": "GET", "status": "200", "duration": fmt.Sprint(n % 437)}}
		p.records[r.ID] = r
		logs.Logs = append(logs.Logs, r)
	}
	return p.sender.Spool.Put(logs)
}

func (l *lab) measure() {
	t := l.t
	stats := &samples{values: map[string][]time.Duration{}}
	var ps [10]producer
	for i := range ps {
		h := l.enroll(fmt.Sprintf("edge-%d", i), "")
		spool, err := collector.OpenSpool(t.TempDir()+"/spool", h.id, h.client.Credential().Generation)
		check(t, err)
		defer spool.Close()
		path := h.dir + "/manifest"
		check(t, os.WriteFile(path, []byte(`{"version":1,"logs_allowed":true,"containers":[]}`), 0400))
		ps[i] = producer{host: h, records: map[string]telemetry.Record{}, sender: &collector.Sender{Client: session{h.client, stats}, Spool: spool, ManifestPath: path}}
	}
	meter := l.newMeter()
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
		for _, k := range slices.Sorted(maps.Keys(stats.values)) {
			d := stats.values[k]
			slices.Sort(d)
			late, _ := slices.BinarySearch(d, 30*time.Second+1)
			t.Logf("%s count=%d p95=%v max=%v over30s=%d", k, len(d), d[(95*len(d)-1)/100], d[len(d)-1], len(d)-late)
		}
	}()
	start := time.Now()
	for i := range ps {
		time.Sleep(time.Until(start.Add(time.Duration(i) * time.Second)))
		p := &ps[i]
		check(t, p.produce(i, 0))
		wg.Go(func() {
			if err := p.sender.Run(ctx); err != nil {
				t.Error(err)
			}
		})
	}
	var peak int64
	drained := func() bool {
		var queued int64
		for i := range ps {
			size, lost := ps[i].sender.Spool.Stats()
			if lost != 0 {
				t.Fatalf("host %d lost %d", i, lost)
			}
			queued += size
		}
		peak = max(peak, queued)
		if t.Failed() {
			t.FailNow()
		}
		return queued == 0
	}
	wait(t, "initial policy ACKs", 3*time.Minute, drained)
	epoch := time.Now()
	t.Logf("10 enrolled, initial ACKs after %v; starting %ds", time.Since(start), waves*10)
	for step := range waves * 10 {
		time.Sleep(time.Until(epoch.Add(time.Duration(step) * time.Second)))
		i := step % 10
		check(t, ps[i].produce(i, 1+step/10))
		drained()
		meter.sample()
		if step%10 == 0 {
			wg.Go(func() {
				before := time.Now()
				status, _ := get(l.admin, l.monitor+"/v1/admin/overview")
				stats.add(fmt.Sprintf("overview/%d", status), time.Since(before))
			})
		}
		if step%60 == 59 {
			t.Logf("elapsed=%v peak_queue_bytes=%d", time.Since(epoch), peak)
		}
	}
	last := time.Now()
	wait(t, "drain", 25*time.Minute, func() bool {
		meter.sample()
		return drained()
	})
	cancel()
	wg.Wait()
	t.Logf("drain=%v peak_queue_bytes=%d losses=0", time.Since(last), peak)
	if len(stats.values["age/metrics"]) != len(ps)*(waves+1) || len(stats.values["age/logs"]) != len(ps)*waves || len(stats.values["overview/200"]) == 0 {
		t.Fatal("missing ACKs or overview")
	}
	meter.merge()
	for i := range ps {
		l.readback(i, &ps[i], stats)
		meter.sample()
	}
	meter.finish()
	t.Logf("%d hosts, %d containers, %d series, %d original points, %d exact records in API and JSONL", len(ps), 8*len(ps), 100*len(ps), 100*len(ps)*(waves+1), len(ps)*waves*5)
}

func (l *lab) readback(index int, p *producer, stats *samples) {
	t := l.t
	query := window(p.id)
	query.Set("from", p.at[1].Add(-time.Second).Format(time.RFC3339Nano))
	verify := func(records []telemetry.Record) {
		expected := maps.Clone(p.records)
		for _, r := range records {
			want, ok := expected[r.ID]
			if !ok || !r.At.Equal(want.At) || r.Message != want.Message || r.Service != want.Service || r.Level != want.Level || r.RequestID != want.RequestID || !maps.Equal(r.Fields, want.Fields) {
				t.Fatal("record changed or duplicated")
			}
			delete(expected, r.ID)
		}
		if len(expected) != 0 || len(records) != waves*5 {
			t.Fatal("missing logs", len(records))
		}
	}
	before := time.Now()
	var page monitor.LogPage
	l.api("GET", "logs?"+query.Encode(), nil, 200, &page)
	stats.add("admin/logs", time.Since(before))
	verify(page.Items)
	before = time.Now()
	status, data := get(l.admin, l.monitor+"/v1/admin/logs/export?"+query.Encode())
	stats.add("admin/export", time.Since(before))
	if status != 200 {
		t.Fatal("export", status)
	}
	var records []telemetry.Record
	scan := bufio.NewScanner(bytes.NewReader(data))
	for scan.Scan() {
		var r telemetry.Record
		check(t, json.Unmarshal(scan.Bytes(), &r))
		records = append(records, r)
	}
	check(t, scan.Err())
	verify(records)
	query.Set("metric", "container_memory_bytes")
	var graph struct{ Items []monitor.Series }
	before = time.Now()
	l.api("GET", "series?"+query.Encode(), nil, 200, &graph)
	stats.add("admin/series", time.Since(before))
	if len(graph.Items) != 8 {
		t.Fatal("missing graphs")
	}
	for i, row := range graph.Items {
		if row.Label != fmt.Sprintf("app-%d", i) {
			t.Fatal("wrong graph label")
		}
		for _, at := range p.at[1:] {
			idx := int((at.Sub(p.at[1]) + time.Second) / (10 * time.Second))
			if idx >= len(row.Points) {
				t.Fatal("short graph")
			}
			point := row.Points[idx]
			if point.Min == nil || point.Max == nil || *point.Min != float64(i) || *point.Max != float64(i) {
				t.Fatal("missing graph point")
			}
		}
	}
	q := url.Values{"match[]": {fmt.Sprintf(`{host_id=%q,__name__!~"event_.*"}`, p.id)}}
	status, data = get(localHTTP, l.stores["vm"]+"/api/v1/export?"+q.Encode())
	if status != 200 {
		t.Fatal("storage readback", status)
	}
	points := map[string]map[int64]float64{}
	scan = bufio.NewScanner(bytes.NewReader(data))
	for scan.Scan() {
		var row struct {
			Metric     map[string]string
			Timestamps []int64
			Values     []float64
		}
		check(t, json.Unmarshal(scan.Bytes(), &row))
		key := row.Metric["__name__"] + "/" + row.Metric["container"] + "/" + row.Metric["device"]
		if points[key] == nil {
			points[key] = map[int64]float64{}
		}
		for j, ms := range row.Timestamps {
			points[key][ms] = row.Values[j]
		}
	}
	check(t, scan.Err())
	if len(points) != 100 {
		t.Fatal("series count", len(points))
	}
	for tick, at := range p.at {
		for _, s := range metrics(index, tick, at, p.client.Credential().Generation).Samples {
			key := s.Metric + "/" + s.Container + "/" + s.Device
			if value, ok := points[key][at.UnixMilli()]; !ok || value != s.Value {
				t.Fatal("missing or changed point", key, tick)
			}
		}
	}
}

type meter struct {
	l          *lab
	pids       map[string]string
	start      time.Time
	hz         float64
	base, peak map[string]int
}

func (l *lab) newMeter() *meter {
	out, err := exec.Command("getconf", "CLK_TCK").Output()
	check(l.t, err)
	hz, err := strconv.Atoi(strings.TrimSpace(string(out)))
	check(l.t, err)
	m := &meter{l: l, start: time.Now(), hz: float64(hz), pids: map[string]string{"monitor": fmt.Sprint(l.procs["monitor"].Process.Pid)}, base: map[string]int{}, peak: map[string]int{}}
	for _, s := range []string{"vm", "vl"} {
		out, err := exec.Command("docker", "inspect", "-f", "{{.State.Pid}}", l.compose("", "ps", "-q", s)).Output()
		check(l.t, err)
		m.pids[s] = strings.TrimSpace(string(out))
	}
	m.base = m.sample()
	return m
}

func (m *meter) sample() map[string]int {
	t := m.l.t
	ticks := map[string]int{}
	for name, pid := range m.pids {
		b, err := os.ReadFile("/proc/" + pid + "/stat")
		check(t, err)
		fields := strings.Fields(string(b))
		read := func(i int) int { n, err := strconv.Atoi(fields[i]); check(t, err); return n }
		ticks[name] = read(13) + read(14)
		m.peak[name] = max(m.peak[name], read(23)*os.Getpagesize())
	}
	return ticks
}

func (m *meter) merge() {
	l, t := m.l, m.l.t
	for _, s := range []string{"vm", "vl"} {
		var rows, physical int64
		space := func() int64 {
			status, data := get(localHTTP, l.stores[s]+"/metrics")
			if status != 200 {
				t.Fatal("metrics", status)
			}
			rows, physical = 0, 0
			var space int64
			for line := range strings.SplitSeq(string(data), "\n") {
				if strings.HasPrefix(line, s+`_rows_merged_total{type="storage/`) || strings.HasPrefix(line, `vl_rows_ingested_total{type="jsonline"}`) {
					n, err := strconv.ParseInt(strings.Fields(line)[1], 10, 64)
					check(t, err)
					if strings.HasPrefix(line, "vl_rows_ingested") {
						physical = n
					} else {
						rows += n
					}
				}
				if strings.HasPrefix(line, s+"_free_disk_space_bytes") {
					n, err := strconv.ParseInt(strings.Fields(line)[1], 10, 64)
					check(t, err)
					space = n
				}
			}
			if space <= 0 {
				t.Fatal("no disk measurement")
			}
			return space
		}
		before := space()
		response, err := localHTTP.Post(l.stores[s]+"/internal/force_merge", "application/x-www-form-urlencoded", nil)
		check(t, err)
		response.Body.Close()
		if response.StatusCode != 200 {
			t.Fatal("force_merge", s, response.StatusCode)
		}
		low := before
		for range 20 {
			low = min(low, space())
			m.sample()
			time.Sleep(250 * time.Millisecond)
		}
		if rows == 0 {
			t.Fatal("no storage merges observed", s)
		}
		if s == "vl" {
			t.Logf("physical log rows ingested=%d", physical)
		}
		out, err := exec.Command("docker", "inspect", "-f", "{{.State.OOMKilled}} {{.RestartCount}}", l.compose("", "ps", "-q", s)).Output()
		check(t, err)
		if strings.TrimSpace(string(out)) != "false 0" {
			t.Fatal("OOM or restart", s)
		}
		t.Logf("%s merge free_before=%d min_free_bytes=%d rows_merged_total=%d OOM=false", s, before, low, rows)
	}
}

func (m *meter) finish() {
	t := m.l.t
	for name, ticks := range m.sample() {
		t.Logf("%s peak_RSS_bytes=%d mean_CPU_one_core=%.2f%%", name, m.peak[name], float64(ticks-m.base[name])*100/m.hz/time.Since(m.start).Seconds())
	}
}
