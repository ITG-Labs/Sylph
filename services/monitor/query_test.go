package monitor

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ITG-Labs/sylph/pkg/telemetry"
)

func historyRequest(f *enrollmentFixture, cert *x509.Certificate, path, host string) *httptest.ResponseRecorder {
	q := url.Values{"host_id": {host}, "from": {f.now.Add(-time.Hour).Format(time.RFC3339)}, "to": {f.now.Format(time.RFC3339)}}
	r := httptest.NewRequest("GET", "https://monitor.invalid/v1/admin/"+path+"&"+q.Encode(), nil)
	r.TLS.PeerCertificates = []*x509.Certificate{cert}
	w := httptest.NewRecorder()
	f.api.Handler().ServeHTTP(w, r)
	return w
}

func TestVictoriaRoundTripCharts(t *testing.T) {
	run := storageProject(t)
	f := setupEnrollment(t)
	_, id := f.enroll(t, "")
	v, err := NewVictoria(f.api.reg, storageAddress(t, run, "vm", "8428"), storageAddress(t, run, "vl", "9428"))
	recoveryOK(t, err)
	f.api.SetSink(v)
	waitStorage(t, func() bool { _, err := v.Health(t.Context(), "metrics"); return err == nil })
	at := time.Now().UTC().Truncate(time.Millisecond)
	b := testMetrics(at)
	b.Samples = []telemetry.Sample{{Metric: "cpu_percent", Value: 94}}
	for i := range 65 {
		b.Samples = append(b.Samples, telemetry.Sample{Metric: "disk_read_bytes_per_second", Device: fmt.Sprintf("dev%02d", i), Value: float64(i) + 0.123456789012345})
	}
	past := testMetrics(at.Add(-11 * time.Second))
	past.Events = nil
	past.Samples = []telemetry.Sample{{Metric: "load1", Value: 44}}
	previous := make(chan error, 1)
	go func() { previous <- v.Write(t.Context(), id, past) }()
	recoveryOK(t, v.Write(t.Context(), id, b))
	recoveryOK(t, <-previous)
	t.Run("fresh", func(t *testing.T) {
		end := time.Now().UTC().Truncate(time.Millisecond)
		q := RangeQuery{HostID: id.HostID, Metric: "cpu_percent", From: at.Add(-time.Minute), To: end}
		got, err := v.Range(t.Context(), q)
		recoveryOK(t, err)
		if len(got) != 1 || len(got[0].Points) != 7 || got[0].Points[6].Max == nil || *got[0].Points[6].Max != 94 {
			t.Fatalf("fresh point missing after %s: %+v", end.Sub(at), got)
		}
		for _, p := range got[0].Points[:6] {
			if p.Min != nil || p.Avg != nil || p.Max != nil {
				t.Fatal("invented samples")
			}
		}
		q.To = at
		got, err = v.Range(t.Context(), q)
		recoveryOK(t, err)
		if len(got) != 0 {
			t.Fatal("included exclusive endpoint")
		}
		q.To = at.Add(time.Millisecond)
		got, err = v.Range(t.Context(), q)
		recoveryOK(t, err)
		if len(got) != 1 || got[0].Points[6].Max == nil || *got[0].Points[6].Max != 94 {
			t.Fatal("lost 1ms tail")
		}
		q.To = end
		q.From = end.Add(-time.Minute)
		q.Metric = "load1"
		got, err = v.Range(t.Context(), q)
		recoveryOK(t, err)
		if len(got) != 1 || len(got[0].Points) != 6 || got[0].Points[4].Max == nil || *got[0].Points[4].Max != 44 || got[0].Points[5].Max != nil {
			t.Fatalf("recent gap: %+v", got)
		}
	})
	t.Run("65_devices", func(t *testing.T) {
		f.now = time.Now().UTC().Truncate(time.Second)
		seen := map[string]bool{}
		cursor := ""
		for range 2 {
			w := historyRequest(f, f.panel, "series?metric=disk_read_bytes_per_second&cursor="+url.QueryEscape(cursor), id.HostID)
			if w.Code != 200 {
				t.Fatalf("many devices: HTTP %d", w.Code)
			}
			var page struct {
				Items []Series `json:"items"`
				Next  string   `json:"next_cursor"`
			}
			recoveryOK(t, json.Unmarshal(w.Body.Bytes(), &page))
			if len(page.Items) == 0 || len(page.Items) > 64 {
				t.Fatal("page size", len(page.Items))
			}
			for _, series := range page.Items {
				if seen[series.Label] || len(series.Points) != 360 || series.Points[359].Max == nil {
					t.Fatal("duplicate or empty", series.Label)
				}
				seen[series.Label] = true
			}
			cursor = page.Next
			if cursor == "" {
				break
			}
		}
		if len(seen) != 65 || cursor != "" {
			t.Fatalf("devices=%d next=%q", len(seen), cursor)
		}
	})
}

func TestQueryBounds(t *testing.T) {
	f := setupEnrollment(t)
	cert, id := f.enroll(t, "")
	var hits atomic.Int32
	var fixture bytes.Buffer
	at := f.now.Add(-time.Minute).Format(time.RFC3339Nano)
	for i := 36000; i > 0; i-- {
		fmt.Fprintf(&fixture, `{"_time":%q,"host_id":%q,"id":"%064x","_msg":"http_request","level":"ERROR","service":"collector","request_id":%q,"method":"OPTIONS","status":"503","duration":"18446744073709551615"}`+"\n", at, id.HostID, i, testHostID)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/api/v1/query_range":
			fmt.Fprint(w, `{"status":"success","data":{"resultType":"matrix","result":[]}}`)
		case "/select/logsql/query":
			if strings.Contains(r.FormValue("query"), "request") {
				io.Copy(w, bytes.NewReader(fixture.Bytes()))
			}
		default:
			t.Error("unexpected URL", r.URL)
		}
	}))
	defer server.Close()
	v, err := NewVictoria(f.api.reg, server.URL, server.URL)
	recoveryOK(t, err)
	f.api.SetSink(v)
	get := func(path string, want int) *httptest.ResponseRecorder {
		t.Helper()
		w := historyRequest(f, f.panel, path, id.HostID)
		if w.Code != want || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: %d want %d", path, w.Code, want)
		}
		return w
	}
	for _, path := range []string{"series?metric=cpu_percent&query=foo", "series?metric=up", "series?metric=cpu_percent&container=%22", "logs?query=*", "logs?level=DEBUG", "logs?service=xray", "logs?service=core&service=bot", "logs?request_id=%7C", "logs?cursor=abc", "logs/export?limit=999", "logs?host_id=" + testHostID, "logs?text=" + strings.Repeat("x", 257)} {
		get(path, 400)
	}
	for _, path := range []string{"series?metric=cpu_percent", "logs?", "logs/export?"} {
		if w := historyRequest(f, cert, path, id.HostID); w.Code != 403 {
			t.Fatalf("collector read %s: %d", path, w.Code)
		}
	}
	if _, err := v.Range(t.Context(), RangeQuery{HostID: id.HostID, Metric: "cpu_percent", From: f.now.Add(-30*24*time.Hour - time.Second), To: f.now}); err == nil {
		t.Fatal("range exceeds 30d")
	}
	if _, err := v.Logs(t.Context(), LogQuery{HostID: id.HostID, From: f.now.Add(-15 * 24 * time.Hour), To: f.now}); err == nil {
		t.Fatal("logs exceed retention")
	}
	if hits.Load() != 0 {
		t.Fatal("arbitrary query reached backend")
	}
	for _, path := range []string{"series?metric=cpu_percent", "logs?service=core"} {
		w := get(path, 200)
		for _, key := range []string{`"items":[]`, `"next_cursor":""`, `"observed_at":`, `"stale":false`} {
			if !strings.Contains(w.Body.String(), key) {
				t.Fatal(w.Body)
			}
		}
	}
	w := get("logs/export?text=request", 200)
	if w.Body.Len() > 10<<20 || w.Body.Len() < 9<<20 || w.Header().Get("X-Sylph-Truncated") != "true" || !bytes.HasSuffix(w.Body.Bytes(), []byte("\n")) {
		t.Fatalf("export: bytes=%d header=%v", w.Body.Len(), w.Header())
	}
	for line := range bytes.SplitSeq(bytes.TrimSpace(w.Body.Bytes()), []byte("\n")) {
		if !json.Valid(line) || bytes.Contains(line, []byte("host_id")) {
			t.Fatal("bad export row")
		}
	}
	if w := get("logs/export?service=bot", 200); w.Header().Get("X-Sylph-Truncated") != "false" || w.Body.Len() != 0 {
		t.Fatal("empty export")
	}
	registryExec(t, f.api.reg, `UPDATE hosts SET logs_allowed=0`)
	before := hits.Load()
	get("logs?", 403)
	get("logs/export?", 403)
	if _, err := v.Logs(t.Context(), LogQuery{HostID: id.HostID, From: f.now.Add(-time.Minute), To: f.now}); err == nil {
		t.Fatal("missing policy check")
	}
	if hits.Load() != before {
		t.Fatal("disabled logs read")
	}
	get("series?metric=cpu_percent", 200)
	recoveryOK(t, f.api.reg.Close())
	get("logs?", 503)
	get("logs/export?", 503)
}

func TestQueryBoundsWithdrawal(t *testing.T) {
	f := setupEnrollment(t)
	_, id := f.enroll(t, "")
	for _, path := range []string{"logs?", "logs/export?"} {
		registryExec(t, f.api.reg, "UPDATE hosts SET logs_allowed=1")
		start, release := make(chan struct{}), make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(start)
			<-release
			fmt.Fprintf(w, `{"_time":%q,"host_id":%q,"id":"%064x","_msg":"starting","level":"INFO","service":"core"}`+"\n", f.now.Add(-time.Minute).Format(time.RFC3339), id.HostID, 1)
		}))
		v, err := NewVictoria(f.api.reg, server.URL, server.URL)
		recoveryOK(t, err)
		f.api.SetSink(v)
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- historyRequest(f, f.panel, path, id.HostID) }()
		select {
		case <-start:
		case <-time.After(2 * time.Second):
			close(release)
			t.Fatal("no storage read")
		}
		registryExec(t, f.api.reg, "UPDATE hosts SET logs_allowed=0")
		close(release)
		w := <-done
		server.Close()
		if w.Code != 403 || strings.Contains(w.Body.String(), "starting") {
			t.Fatal("policy changed during read", w.Code)
		}
	}
}

func TestQueryBoundsConcurrency(t *testing.T) {
	f := setupEnrollment(t)
	_, id := f.enroll(t, "")
	start, release := make(chan struct{}, 8), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start <- struct{}{}
		<-release
		if r.URL.Path == "/api/v1/query_range" {
			fmt.Fprint(w, `{"status":"success","data":{"resultType":"matrix","result":[]}}`)
		}
	}))
	defer server.Close()
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	v, err := NewVictoria(f.api.reg, server.URL, server.URL)
	recoveryOK(t, err)
	f.api.SetSink(v)
	done := make(chan int, 9)
	for _, path := range []string{"logs?", "series?metric=cpu_percent"} {
		for range 4 {
			go func() { done <- historyRequest(f, f.panel, path, id.HostID).Code }()
			select {
			case <-start:
			case <-time.After(2 * time.Second):
				t.Fatal("per-store requests blocked")
			}
		}
		go func() { done <- historyRequest(f, f.panel, path, id.HostID).Code }()
		select {
		case code := <-done:
			if code != 429 {
				t.Fatal("busy", code)
			}
		case <-start:
			t.Fatal("fifth simultaneous request")
		case <-time.After(2 * time.Second):
			t.Fatal("unbounded wait")
		}
	}
	resume()
	for range 8 {
		if code := <-done; code != 200 {
			t.Errorf("admitted read failed: %d", code)
		}
	}
}

func TestQueryBoundsSharedReadLimit(t *testing.T) {
	for _, stream := range []string{"metrics", "logs"} {
		t.Run(stream, func(t *testing.T) {
			f := setupEnrollment(t)
			_, id := f.enroll(t, "")
			ctx, cancel := context.WithCancel(t.Context())
			var inserted atomic.Bool
			confirm := make(chan struct{}, 1)
			start := make(chan struct{}, 4)
			release := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/metrics":
					stats := healthyStats
					if inserted.Load() {
						stats = strings.ReplaceAll(stats, `vm_rows_inserted_total{type="vmimport"} 0`, `vm_rows_inserted_total{type="vmimport"} 100`)
						stats = strings.ReplaceAll(stats, `vl_rows_ingested_total{type="jsonline"} 0`, `vl_rows_ingested_total{type="jsonline"} 100`)
					}
					fmt.Fprint(w, stats)
					return
				case "/api/v1/import", "/insert/jsonline":
					inserted.Store(true)
					if r.URL.Path == "/api/v1/import" {
						w.WriteHeader(204)
					}
					return
				}
				if r.URL.Path == "/api/v1/export" || strings.Contains(r.FormValue("query"), "id:in(") {
					confirm <- struct{}{}
					<-r.Context().Done()
					return
				}
				start <- struct{}{}
				<-release
				if r.URL.Path == "/api/v1/query_range" {
					fmt.Fprint(w, `{"status":"success","data":{"resultType":"matrix","result":[]}}`)
				}
			}))
			defer server.Close()
			var wg sync.WaitGroup
			defer wg.Wait()
			defer cancel()
			defer close(release)
			v, err := NewVictoria(f.api.reg, server.URL, server.URL)
			recoveryOK(t, err)
			f.api.SetSink(v)
			b, path, other := testMetrics(f.now), "series?metric=cpu_percent", "logs"
			if stream == "logs" {
				b, path, other = testLogs(f.now), "logs?", "metrics"
			}
			write := make(chan error, 1)
			wg.Go(func() { write <- v.Write(ctx, id, b) })
			select {
			case <-confirm:
			case <-time.After(3 * time.Second):
				t.Fatal("confirmation not started")
			}
			done := make(chan int, 4)
			for i := range 4 {
				wg.Go(func() { done <- historyRequest(f, f.panel, path, id.HostID).Code })
				select {
				case <-start:
					if i == 3 {
						t.Fatal("five simultaneous reads including confirmation")
					}
				case code := <-done:
					if code != 429 || i != 3 {
						t.Fatalf("request %d: unexpected %d", i, code)
					}
				case <-time.After(time.Second):
					t.Fatal("admin read blocked")
				}
			}
			if _, err := v.Health(t.Context(), stream); err == nil {
				t.Fatal("fifth health read")
			}
			if _, err := v.Health(t.Context(), other); err != nil {
				t.Fatal("other store blocked", err)
			}
			cancel()
			if <-write == nil {
				t.Fatal("cancelled write acknowledged")
			}
		})
	}
}
