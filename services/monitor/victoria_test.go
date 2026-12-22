package monitor

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ITG-Labs/sylph/pkg/telemetry"
)

func storageProject(t *testing.T) func(...string) string {
	t.Helper()
	if os.Getenv("SYLPH_TEST_VICTORIA") != "1" {
		t.Skip("set SYLPH_TEST_VICTORIA=1 for disposable Docker Compose storage")
	}
	project := "sylph-victoria-" + strings.ToLower(rand.Text())
	run := func(args ...string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		cmd := []string{"compose", "-p", project, "-f", "../../deploy/test/monitor/storage.yml"}
		out, err := exec.CommandContext(ctx, "docker", append(cmd, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v: %v: %s", project, args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	t.Cleanup(func() {
		run("down", "-v")
		t.Log("removed", project)
	})
	run("up", "--pull", "never", "-d", "--wait")
	return run
}

func storageAddress(t *testing.T, run func(...string) string, name, port string) string {
	t.Helper()
	addr := run("port", name, port)
	host, _, err := net.SplitHostPort(addr)
	if err != nil || host != "127.0.0.1" {
		t.Fatalf("unsafe bind %q", addr)
	}
	t.Log(name, addr)
	return "http://" + addr
}

func waitStorage(t *testing.T, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(25 * time.Second)
	for !check() {
		if time.Now().After(deadline) {
			t.Fatal("storage did not become ready")
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func TestVictoriaRoundTrip(t *testing.T) {
	run := storageProject(t)
	f := setupEnrollment(t)
	cert, id := f.enroll(t, "")
	other, _ := f.enroll(t, "")
	ctx := t.Context()
	connect := func() *Victoria {
		vm := storageAddress(t, run, "vm", "8428")
		vl := storageAddress(t, run, "vl", "9428")
		v, err := NewVictoria(f.api.reg, vm, vl)
		recoveryOK(t, err)
		f.api.SetSink(v)
		for _, stream := range []string{"metrics", "logs"} {
			waitStorage(t, func() bool {
				h, err := v.Health(ctx, stream)
				return err == nil && h.FreeBytes > 0 && !h.ReadOnly
			})
		}
		return v
	}
	v := connect()
	start := f.now.Add(-4 * time.Hour).Add(123 * time.Millisecond)
	end := start.Add(4 * time.Hour)
	for i, value := range []float64{10, 94, 20} {
		at := start.Add([]time.Duration{0, 10 * time.Second, 40 * time.Second}[i])
		b := testMetrics(at)
		b.ID = fmt.Sprint("batch", i)
		b.Samples = []telemetry.Sample{{Metric: "cpu_percent", Value: value}, {Metric: "container_cpu_percent", Container: "prod.core.1", Value: value}}
		f.sendBatch(t, cert, b, 200)
		if i == 0 {
			b.Samples[0].Value = 100
			f.sendBatch(t, other, b, 200)
		}
	}
	q := RangeQuery{HostID: id.HostID, Metric: "cpu_percent", From: start, To: end}
	at := start.Add(54321 * time.Nanosecond)
	b := testLogs(at)
	b.Logs = nil
	for i := 0; i < 202; i++ {
		record := telemetry.Record{ID: fmt.Sprintf("%064x", i), Service: "panel", Level: "INFO", Message: "starting", At: at}
		if i < 2 {
			record.Service = "core"
			record.Message = "http_request"
			record.RequestID = testHostID
			record.Fields = map[string]string{"method": "GET", "status": "200"}
		}
		b.Logs = append(b.Logs, record)
	}
	f.sendBatch(t, cert, b, 200)
	b.ID = "retry"
	f.sendBatch(t, cert, b, 200)
	foreign := testLogs(at.Add(time.Second))
	foreign.Logs[0].Service = "bot"
	f.sendBatch(t, other, foreign, 200)
	lq := LogQuery{HostID: id.HostID, From: start, To: end, Service: "core", Level: "INFO", Text: "request", RequestID: testHostID}
	check := func() {
		t.Helper()
		waitStorage(t, func() bool {
			got, err := v.Range(ctx, q)
			recoveryOK(t, err)
			if len(got) == 0 {
				return false
			}
			p := got[0].Points
			if len(got) != 1 || len(p) != 720 || p[0].Max == nil || p[2].Avg == nil {
				return false
			}
			if *p[0].Max != 94 || *p[0].Min != 10 || *p[0].Avg != 52 || p[1].Min != nil || p[1].Avg != nil || p[1].Max != nil || *p[2].Avg != 20 {
				t.Fatalf("peak/gap: %+v, %v %v %v", p[:3], *p[0].Max, *p[0].Min, *p[0].Avg)
			}
			return true
		})
		waitStorage(t, func() bool {
			page, err := v.Logs(ctx, lq)
			recoveryOK(t, err)
			if len(page.Items) == 0 {
				return false
			}
			if len(page.Items) != 2 || page.Items[0].ID == page.Items[1].ID || page.Items[0].Fields["method"] != "GET" || !page.Items[1].At.Equal(at) {
				t.Fatalf("same timestamp: %+v", page)
			}
			return true
		})
	}
	check()
	short := q
	short.To = start.Add(10500 * time.Millisecond)
	shortSeries, err := v.Range(ctx, short)
	recoveryOK(t, err)
	if len(shortSeries) != 1 || len(shortSeries[0].Points) != 2 || shortSeries[0].Points[1].Max == nil || *shortSeries[0].Points[1].Max != 94 {
		t.Fatal("lost partial last interval", shortSeries)
	}
	excluded := lq
	excluded.To = at
	empty, err := v.Logs(ctx, excluded)
	recoveryOK(t, err)
	if len(empty.Items) != 0 {
		t.Fatal("end of window is exclusive")
	}
	included := lq
	included.From, included.To = at, at.Add(time.Nanosecond)
	tiny, err := v.Logs(ctx, included)
	recoveryOK(t, err)
	if len(tiny.Items) != 2 {
		t.Fatal("lost timestamp precision")
	}
	run("restart")
	v = connect()
	check()
	container := q
	container.Container = "prod.core.1"
	container.Metric = "container_cpu_percent"
	got, err := v.Range(ctx, container)
	recoveryOK(t, err)
	if len(got) != 1 || got[0].Label != "prod.core.1" {
		t.Fatalf("container: %v", got)
	}
	all := LogQuery{HostID: id.HostID, From: start, To: end}
	ids := map[string]bool{}
	for n := 0; n < 5; n++ {
		page, err := v.Logs(ctx, all)
		recoveryOK(t, err)
		if len(page.Items) > 200 {
			t.Fatal("oversized page")
		}
		for _, r := range page.Items {
			if ids[r.ID] {
				t.Fatal("duplicate across pages", r.ID)
			}
			ids[r.ID] = true
		}
		if page.NextCursor == "" {
			break
		}
		all.Cursor = page.NextCursor
	}
	if len(ids) != 202 || all.Cursor == "" {
		t.Fatalf("pagination: got %d", len(ids))
	}
	for _, text := range []string{`" or * | limit 100`, `.*`, `\`, "a\nb"} {
		special := lq
		special.Text = text
		page, err := v.Logs(ctx, special)
		recoveryOK(t, err)
		if len(page.Items) != 0 {
			t.Fatal("literal filter matched", text)
		}
	}
	page, err := v.Logs(ctx, LogQuery{HostID: id.HostID, Service: "bot", From: start, To: end})
	recoveryOK(t, err)
	if len(page.Items) != 0 {
		t.Fatal("foreign host returned")
	}
	run("stop", "vl")
	if err := v.Write(ctx, id, b); err == nil {
		t.Fatal("logs accepted during outage")
	}
	recoveryOK(t, v.Write(ctx, id, testMetrics(start)))
	run("start", "vl")
	v = connect()
	run("stop", "vm")
	if err := v.Write(ctx, id, testMetrics(start)); err == nil {
		t.Fatal("metrics accepted during outage")
	}
	recoveryOK(t, v.Write(ctx, id, b))
}

func TestQueryBoundsRevokeStorage(t *testing.T) {
	for _, stream := range []string{"metrics", "logs"} {
		t.Run(stream, func(t *testing.T) {
			f := setupEnrollment(t)
			cert, id := f.enroll(t, "")
			started, stopped := make(chan struct{}), make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/metrics" {
					fmt.Fprint(w, healthyStats)
					return
				}
				io.Copy(io.Discard, r.Body)
				close(started)
				select {
				case <-r.Context().Done():
					close(stopped)
				case <-time.After(4 * time.Second):
					t.Error("uncancelled HTTP import")
				}
			}))
			defer server.Close()
			v, err := NewVictoria(f.api.reg, server.URL, server.URL)
			recoveryOK(t, err)
			f.api.SetSink(v)
			b := testMetrics(f.now)
			if stream == "logs" {
				b = testLogs(f.now)
			}
			data, err := json.Marshal(b)
			recoveryOK(t, err)
			data = packed(t, data)
			done := make(chan int, 1)
			go func() { done <- postTelemetry(f.api, cert, stream, data).Code }()
			select {
			case <-started:
			case code := <-done:
				t.Fatal("never started", code)
			case <-time.After(3 * time.Second):
				t.Fatal("no import")
			}
			recoveryOK(t, f.api.Revoke(t.Context(), id.HostID, "admin"))
			select {
			case <-stopped:
			case <-time.After(2 * time.Second):
				t.Fatal("storage HTTP still active")
			}
			if code := <-done; code == 200 {
				t.Fatal("revoked import acknowledged")
			}
		})
	}
}

const healthyStats = `vm_free_disk_space_bytes{path="/data"} 900000000
vm_storage_is_read_only{path="/data"} 0
vm_rows_ignored_total{reason="small_timestamp"} 0
vm_rows_invalid_total{type="vmimport"} 0
vm_rows_inserted_total{type="vmimport"} 0
vl_free_disk_space_bytes{path="/data"} 900000000
vl_storage_is_read_only{path="/data"} 0
vl_rows_dropped_total{reason="too_small_timestamp"} 0
vl_http_errors_total{path="/insert/jsonline"} 0
vl_rows_ingested_total{type="jsonline"} 0
`

func TestQueryBoundsStorageHealth(t *testing.T) {
	f := setupEnrollment(t)
	_, id := f.enroll(t, "")
	for _, tc := range []struct {
		name, stats    string
		status, writes int
	}{
		{"disk full", strings.ReplaceAll(healthyStats, "900000000", "1000"), 204, 0},
		{"configured reserve", healthyStats + "vm_free_disk_space_limit_bytes 999000000\n", 204, 0},
		{"readonly", strings.ReplaceAll(healthyStats, `only{path="/data"} 0`, `only{path="/data"} 1`), 204, 0},
		{"missing", "", 204, 0},
		{"backend error", healthyStats, 500, 1},
		{"ignored rows", healthyStats, 204, 1},
		{"silent drop", healthyStats, 204, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var imports atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/metrics" {
					stats := tc.stats
					if tc.name == "ignored rows" && imports.Load() > 0 {
						stats = strings.ReplaceAll(stats, `timestamp"} 0`, `timestamp"} 1`)
						stats = strings.ReplaceAll(stats, `vm_rows_inserted_total{type="vmimport"} 0`, `vm_rows_inserted_total{type="vmimport"} 100`)
					}
					fmt.Fprint(w, stats)
					return
				}
				imports.Add(1)
				w.WriteHeader(tc.status)
			}))
			defer server.Close()
			v, err := NewVictoria(f.api.reg, server.URL, server.URL)
			recoveryOK(t, err)
			if v.Write(t.Context(), id, testMetrics(f.now)) == nil || int(imports.Load()) != tc.writes {
				t.Fatal("unsafe storage ACK", imports.Load())
			}
		})
	}
}

func TestQueryBoundsBatchConfirmation(t *testing.T) {
	for _, stream := range []string{"metrics", "logs"} {
		t.Run(stream, func(t *testing.T) {
			f := setupEnrollment(t)
			_, good := f.enroll(t, "")
			_, lost := f.enroll(t, "")
			at := f.now.Add(-time.Minute)
			b := testMetrics(at)
			b.Events = nil
			b.Samples = []telemetry.Sample{{Metric: "cpu_percent", Value: 94}}
			if stream == "logs" {
				b = testLogs(at)
			}
			var imports atomic.Int32
			both := make(chan struct{})
			stored := make(chan []byte, 1)
			readback := make(chan struct{}, 8)
			var lostReads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/metrics":
					stats := healthyStats
					if imports.Load() == 2 {
						stats = strings.Replace(stats, `vm_rows_inserted_total{type="vmimport"} 0`, `vm_rows_inserted_total{type="vmimport"} 1`, 1)
						stats = strings.Replace(stats, `vl_rows_ingested_total{type="jsonline"} 0`, `vl_rows_ingested_total{type="jsonline"} 1`, 1)
					}
					fmt.Fprint(w, stats)
				case "/api/v1/import", "/insert/jsonline":
					data, _ := io.ReadAll(r.Body)
					if strings.Contains(string(data), good.HostID) {
						stored <- data
					}
					if imports.Add(1) == 2 {
						close(both)
					}
					select {
					case <-both:
					case <-r.Context().Done():
						return
					}
					if stream == "metrics" {
						w.WriteHeader(204)
					}
				case "/api/v1/export", "/select/logsql/query":
					if strings.Contains(r.FormValue("match[]")+r.FormValue("query"), good.HostID) {
						select {
						case data := <-stored:
							w.Write(data)
						case <-r.Context().Done():
						}
						return
					}
					if lostReads.Add(1) == 1 {
						return
					}
					readback <- struct{}{}
					<-r.Context().Done()
				default:
					t.Errorf("unexpected request %s", r.URL)
				}
			}))
			defer server.Close()
			v, err := NewVictoria(f.api.reg, server.URL, server.URL)
			recoveryOK(t, err)
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- v.Write(ctx, lost, b) }()
			recoveryOK(t, v.Write(ctx, good, b))
			select {
			case err := <-done:
				t.Fatalf("unconfirmed import returned before readback: %v", err)
			case <-readback:
			case <-ctx.Done():
				t.Fatal("no confirmation read")
			}
			cancel()
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("false ACK")
				}
			case <-time.After(time.Second):
				t.Fatal("confirmation HTTP was not cancelled")
			}
		})
	}
}

func TestQueryBoundsConfirmationContents(t *testing.T) {
	f := setupEnrollment(t)
	_, id := f.enroll(t, "")
	at := f.now.Add(-time.Hour)
	metric := newMetric(map[string]string{"__name__": "disk_total_bytes", "host_id": id.HostID, "device": "root"}, at, 1000000000000)
	event := newMetric(map[string]string{"__name__": "event_start", "host_id": id.HostID, "container": "one"}, at, 1)
	log := logRow{HostID: id.HostID, At: at, ID: strings.Repeat("a", 64), Key: logKey(at, strings.Repeat("a", 64)), Message: "starting", Service: "core", Level: "INFO"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/export":
			stale := metric
			stale.Values[0]--
			json.NewEncoder(w).Encode(stale)
			json.NewEncoder(w).Encode(event)
		case "/select/logsql/query":
			stale := log
			stale.Level = "ERROR"
			json.NewEncoder(w).Encode(stale)
		default:
			t.Error("unexpected request")
		}
	}))
	defer server.Close()
	v, err := NewVictoria(f.api.reg, server.URL, server.URL)
	recoveryOK(t, err)
	for _, rows := range [][]metricRow{{metric}, {event, event}} {
		ok, err := v.metrics.confirmMetrics(t.Context(), rows)
		recoveryOK(t, err)
		if ok {
			t.Errorf("confirmed missing or different row: %v", rows)
		}
	}
	ok, err := v.confirmLogs(t.Context(), []logRow{log})
	recoveryOK(t, err)
	if ok {
		t.Fatal("confirmed same ID with different content")
	}
}

type storeTransport func(*http.Request) (*http.Response, error)

func (fn storeTransport) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func TestVictoriaRoundTripEvents(t *testing.T) {
	run := storageProject(t)
	f := setupEnrollment(t)
	_, id := f.enroll(t, "")
	_, other := f.enroll(t, "")
	v, err := NewVictoria(f.api.reg, storageAddress(t, run, "vm", "8428"), storageAddress(t, run, "vl", "9428"))
	recoveryOK(t, err)
	waitStorage(t, func() bool { _, err := v.Health(t.Context(), "metrics"); return err == nil })
	at := f.now.Add(-4 * time.Hour)
	b := testMetrics(at)
	b.Samples = nil
	b.Events = []telemetry.Event{{ID: "first", Kind: "start", Container: "prod.core.1", At: at}}
	recoveryOK(t, v.Write(t.Context(), id, b))
	t.Run("different_id_same_millisecond", func(t *testing.T) {
		tr := v.metrics.client.Transport
		defer func() { v.metrics.client.Transport = tr }()
		var exports atomic.Int32
		v.metrics.client.Transport = storeTransport(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/api/v1/import":
				data, err := io.ReadAll(r.Body)
				r.Body.Close()
				if err != nil {
					return nil, err
				}
				if bytes.Contains(data, []byte("second")) {
					t.Error("event ID leaked into labels")
				}
				r = r.Clone(r.Context())
				r.Body = io.NopCloser(bytes.NewReader(bytes.ReplaceAll(data, []byte(id.HostID), []byte(other.HostID))))
			case "/api/v1/export":
				exports.Add(1)
			}
			return tr.RoundTrip(r)
		})
		b.ID = "another-batch"
		b.Events[0].ID = "second"
		b.Events[0].At = at.Add(time.Microsecond)
		ctx, cancel := context.WithTimeout(t.Context(), 2500*time.Millisecond)
		defer cancel()
		if err := v.Write(ctx, id, b); err == nil {
			t.Fatal("prior event confirmed the missing event")
		}
		if exports.Load() < 1 {
			t.Fatal("did not verify stored event")
		}
	})
	t.Run("missing_primary_then_complete", func(t *testing.T) {
		tr := v.metrics.client.Transport
		defer func() { v.metrics.client.Transport = tr }()
		var remaining []metricRow
		var primary int
		v.metrics.client.Transport = storeTransport(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/api/v1/import" {
				data, err := io.ReadAll(r.Body)
				r.Body.Close()
				if err != nil {
					return nil, err
				}
				for line := range bytes.Lines(data) {
					var row metricRow
					if err := json.Unmarshal(line, &row); err != nil {
						return nil, err
					}
					if row.Metric["__name__"] == "event_start" {
						primary++
						pos := bytes.Index(line, []byte(id.HostID))
						if pos < 0 {
							return nil, fmt.Errorf("missing authenticated host")
						}
						copy(line[pos:], other.HostID)
					} else {
						remaining = append(remaining, row)
					}
				}
				r = r.Clone(r.Context())
				r.Body = io.NopCloser(bytes.NewReader(data))
			}
			return tr.RoundTrip(r)
		})
		retry := testMetrics(at)
		retry.ID = "partial-batch"
		retry.Samples = nil
		retry.Events = []telemetry.Event{{ID: "partial", Kind: "start", Container: "prod.core.1", At: at}}
		err := v.Write(t.Context(), id, retry)
		v.metrics.client.Transport = tr
		if primary != 1 || len(remaining) == 0 {
			t.Fatalf("unexpected import: primary=%d remaining=%d", primary, len(remaining))
		}
		waitStorage(t, func() bool {
			ok, readErr := v.metrics.confirmMetrics(t.Context(), remaining)
			recoveryOK(t, readErr)
			return ok
		})
		if err == nil {
			t.Error("prior event confirmed the missing primary row")
		}
		recoveryOK(t, v.Write(t.Context(), id, retry))
		params := url.Values{"match[]": {`event_start{host_id="` + id.HostID + `"}`}}
		data, err := v.metrics.get(t.Context(), "/api/v1/export?"+params.Encode(), 1<<20)
		recoveryOK(t, err)
		values := make(map[float64]bool)
		for line := range bytes.Lines(data) {
			var row struct {
				Values []float64 `json:"values"`
			}
			recoveryOK(t, json.Unmarshal(line, &row))
			for _, value := range row.Values {
				values[value] = true
			}
		}
		if len(values) != 2 {
			t.Fatalf("expected two distinct primary values after retry, got %v", values)
		}
	})
	t.Run("historical_events_on_dense_host", func(t *testing.T) {
		var seed bytes.Buffer
		enc := json.NewEncoder(&seed)
		times := make([]int64, 20)
		values := make([]int, 20)
		b.Events = nil
		for i := range times {
			ts := at.Add(time.Duration(i+1) * 10 * time.Second)
			times[i] = ts.UnixMilli()
			values[i] = i
			b.Events = append(b.Events, telemetry.Event{ID: fmt.Sprint("delayed", i), Kind: "oom", Container: "prod.core.1", At: ts})
		}
		for i := range 4096 {
			recoveryOK(t, enc.Encode(map[string]any{"metric": map[string]string{"__name__": "container_memory_bytes", "host_id": id.HostID, "container": fmt.Sprintf("prod.core.%d", i)}, "values": values, "timestamps": times}))
		}
		response, err := v.metrics.request(t.Context(), "/api/v1/import", &seed, 204)
		recoveryOK(t, err)
		response.Close()
		waitStorage(t, func() bool {
			params := url.Values{"match[]": {`container_memory_bytes{host_id="` + id.HostID + `",_read_slot!="` + lookupSlot() + `"}`}}
			data, err := v.metrics.get(t.Context(), "/api/v1/export?"+params.Encode(), 4<<20)
			recoveryOK(t, err)
			return bytes.Count(data, []byte("container_memory_bytes")) >= 4096
		})
		b.ID = "delayed-events"
		b.At = f.now
		b.Events = append(b.Events, telemetry.Event{ID: "also-delayed", Kind: "oom", Container: "prod.core.1", At: b.Events[0].At})
		recoveryOK(t, v.Write(t.Context(), id, b))
	})
	t.Run("full_sample_batch", func(t *testing.T) {
		full := testMetrics(at.Add(-time.Hour))
		full.Samples = nil
		for i := range telemetry.MaxSamples {
			full.Samples = append(full.Samples, telemetry.Sample{Metric: "container_memory_bytes", Container: fmt.Sprintf("prod.core.%04d", i), Value: float64(i)})
		}
		recoveryOK(t, v.Write(t.Context(), id, full))
	})
	t.Run("eight_writers_share_four_reads", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		tr := v.metrics.client.Transport
		defer func() { v.metrics.client.Transport = tr }()
		var active, peak atomic.Int32
		start := make(chan struct{}, 8)
		release := make(chan struct{})
		resume := sync.OnceFunc(func() { close(release) })
		v.metrics.client.Transport = storeTransport(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/metrics" || r.URL.Path == "/api/v1/export" {
				n := active.Add(1)
				defer active.Add(-1)
				for old := peak.Load(); n > old; old = peak.Load() {
					if peak.CompareAndSwap(old, n) {
						break
					}
				}
			}
			if r.URL.Path == "/api/v1/export" {
				select {
				case <-release:
				default:
					start <- struct{}{}
					select {
					case <-release:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
			}
			return tr.RoundTrip(r)
		})
		var wg sync.WaitGroup
		defer wg.Wait()
		defer cancel()
		defer resume()
		results := make(chan error, 8)
		for i := range 8 {
			wg.Go(func() {
				b := testMetrics(at.Add(time.Duration(i+1) * -time.Minute))
				b.Events = nil
				results <- v.Write(ctx, id, b)
			})
		}
		for range 4 {
			select {
			case err := <-results:
				t.Fatalf("writer failed before readback: %v", err)
			case <-start:
			case <-ctx.Done():
				t.Fatal("not enough concurrent reads")
			}
		}
		if _, err := v.Health(ctx, "metrics"); err != errBusy {
			t.Fatalf("fifth read: %v", err)
		}
		if _, err := v.Health(ctx, "logs"); err != nil {
			t.Fatalf("other store: %v", err)
		}
		resume()
		for range 8 {
			recoveryOK(t, <-results)
		}
		if peak.Load() != 4 {
			t.Fatalf("peak=%d", peak.Load())
		}
	})
}
