package collector

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ITG-Labs/sylph/pkg/telemetry"
)

var dockerTime = time.Date(2026, 12, 22, 12, 0, 0, 123456789, time.UTC)

var imageID = "sha256:" + strings.Repeat("e", 64)

type fixtureContainer struct {
	id, project, name, service, image, label, driver, network, state string
}

func containerFixture(id, service string) fixtureContainer {
	return fixtureContainer{strings.Repeat(id, 64), "prod", "prod-" + service + "-1", service, imageID, "true", "json-file", "bridge", "running"}
}

type engineFixture struct {
	mu              sync.Mutex
	containers      []fixtureContainer
	reads, inspects map[string]int
	onInspect       func(*fixtureContainer, int)
	onLogs          func(*fixtureContainer)
	logQuery        url.Values
	logs            []byte
	requests, tick  int
	fail, redirect  bool
}

func (f *engineFixture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests++
	if r.Method != "GET" {
		http.Error(w, "canary", http.StatusForbidden)
		return
	}
	if r.URL.Path == "/version" {
		fmt.Fprint(w, `{"ApiVersion":"1.53","MinAPIVersion":"1.44"}`)
		return
	}
	if !strings.HasPrefix(r.URL.Path, "/v1.53/") {
		http.Error(w, "unsupported API", http.StatusBadRequest)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/v1.53/")
	switch path {
	case "containers/json":
		if f.redirect {
			http.Redirect(w, r, "/secrets", http.StatusFound)
			return
		}
		if f.fail || r.URL.Query().Get("all") != "1" {
			http.Error(w, "canary", http.StatusServiceUnavailable)
			return
		}
		f.tick++
		rows := []map[string]string{}
		for _, c := range f.containers {
			rows = append(rows, map[string]string{"Id": c.id, "Command": "canary"})
		}
		_ = json.NewEncoder(w).Encode(rows)
		return
	case "events":
		if !strings.HasSuffix(r.URL.Query().Get("until"), ".123456789") || r.URL.Query().Get("since") == "" {
			http.Error(w, "unbounded", http.StatusBadRequest)
			return
		}
		for i, action := range []string{"restart", "die", "oom", "health_status: unhealthy", "exec_create: canary"} {
			fmt.Fprintf(w, `{"Type":"container","Action":%q,"timeNano":%d,"Actor":{"ID":%q,"Attributes":{"name":"prod-caddy-1","exitCode":"137","private":"canary"}}}`+"\n", action, dockerTime.Add(-2*time.Second).UnixNano()+int64(i), strings.Repeat("a", 64))
		}
		return
	}
	id, _, _ := strings.Cut(strings.TrimPrefix(path, "containers/"), "/")
	for i := range f.containers {
		c := &f.containers[i]
		if id != c.id {
			continue
		}
		switch path {
		case "containers/" + c.id + "/json":
			f.inspects[c.id]++
			if f.onInspect != nil {
				f.onInspect(c, f.inspects[c.id])
			}
			fmt.Fprintf(w, `{"Id":%q,"Name":"/%s","Image":%q,"RestartCount":3,"Args":["canary"],
			"Config":{"Image":"ghcr.io/itg-labs/sylph-agent:1","Env":["SECRET=canary"],"Labels":{"com.docker.compose.project":%q,"com.docker.compose.service":%q,"io.sylph.logs":%q,"secret":"canary"}},
			"State":{"Status":%q,"OOMKilled":true,"StartedAt":"2026-12-22T11:00:00Z","ExitCode":0,"Health":{"Status":"healthy","Log":["canary"]}},
			"HostConfig":{"LogConfig":{"Type":%q},"NetworkMode":%q,"CpuQuota":50000,"CpuPeriod":100000,"Memory":4096}}`, c.id, c.name, c.image, c.project, c.service, c.label, c.state, c.driver, c.network)
			return
		case "containers/" + c.id + "/stats":
			if r.URL.Query().Get("stream") != "false" || r.URL.Query().Get("one-shot") != "true" {
				http.Error(w, "streaming", http.StatusBadRequest)
				return
			}
			fmt.Fprintf(w, `{"id":%q,"read":%q,"cpu_stats":{"cpu_usage":{"total_usage":%d}},"memory_stats":{"usage":2000},
			"blkio_stats":{"io_service_bytes_recursive":[{"op":"Read","value":%d},{"op":"Write","value":%d}]},"networks":{"eth0":{"rx_bytes":%d,"tx_bytes":%d}}}`,
				c.id, dockerTime.Add(time.Duration(f.tick)*10*time.Second).Format(time.RFC3339Nano), f.tick*2500000000, f.tick*200, f.tick*100, f.tick*300, f.tick*400)
			return
		case "containers/" + c.id + "/logs":
			f.reads[c.id]++
			if f.onLogs != nil {
				f.onLogs(c)
			}
			q := r.URL.Query()
			f.logQuery = q
			if q.Get("timestamps") != "1" || q.Get("stdout") != "1" || q.Has("stderr") || q.Get("since") == "" || q.Get("until") == "" || q.Get("follow") != "" {
				http.Error(w, "unsafe", http.StatusBadRequest)
				return
			}
			_, _ = w.Write(f.logs)
			return
		}
	}
	http.Error(w, "canary", http.StatusNotFound)
}

func startFixture(t *testing.T, containers ...fixtureContainer) (*engineFixture, *DockerSource, string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0750); err != nil {
		t.Fatal(err)
	}
	engine, socket, manifest := filepath.Join(dir, "e"), filepath.Join(dir, "s"), filepath.Join(dir, "installed.json")
	f := &engineFixture{containers: containers, reads: map[string]int{}, inspects: map[string]int{}}
	ln, err := net.Listen("unix", engine)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: f, ReadHeaderTimeout: time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	ctx, cancel := context.WithCancel(t.Context())
	a := Adapter{EngineSocket: engine, ManifestPath: manifest, now: func() time.Time { return dockerTime }}
	done := make(chan error, 1)
	go func() { done <- a.Serve(ctx, socket) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	for deadline := time.Now().Add(2 * time.Second); ; {
		info, err := os.Stat(socket)
		if err == nil && info.Mode()&os.ModeSocket != 0 && info.Mode().Perm() == 0660 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("socket not ready: %v %v", info, err)
		}
		time.Sleep(time.Millisecond)
	}
	return f, &DockerSource{Socket: socket}, manifest
}

func (f *engineFixture) edit(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

func rawRead(t *testing.T, socket, path, body string, status int) string {
	t.Helper()
	client := http.Client{Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}, Timeout: 3 * time.Second}
	res, err := client.Post("http://adapter"+path, "application/json", bytes.NewBufferString(body))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil || res.StatusCode != status || strings.Contains(string(b), "canary") {
		t.Fatalf("socket response %d %q %v", res.StatusCode, b, err)
	}
	return string(b)
}

func TestDockerScope(t *testing.T) {
	caddy, agent, xray := containerFixture("a", "caddy"), containerFixture("b", "agent"), containerFixture("c", "xray")
	agent.network, xray.network = "container:"+caddy.id, "container:"+caddy.id
	bootstrap, perms, host := containerFixture("d", "bootstrap"), containerFixture("e", "perms"), containerFixture("f", "host")
	bootstrap.state, perms.state, host.network = "exited", "exited", "host"
	f, s, _ := startFixture(t, caddy, agent, xray, bootstrap, perms, host)
	rawRead(t, s.Socket, "/containers/json", "{}", 404)
	rawRead(t, s.Socket, "/v1/read", `{"path":"/containers/json"}`, 400)
	f.edit(func() {
		if f.requests != 0 {
			t.Fatal("proxied caller input")
		}
	})
	rawRead(t, s.Socket, "/v1/read", "{}", 200)
	samples, events, logs, err := s.Read(t.Context())
	if err != nil || len(logs) != 0 {
		t.Fatal(err, logs)
	}
	check := telemetry.Batch{Version: 1, ID: "docker", Seq: 1, Generation: 1, Stream: "metrics", At: dockerTime, Samples: samples, Events: events}
	if err := telemetry.Validate(check, dockerTime); err != nil {
		t.Fatal(err, events)
	}
	sharedNetworkCount := 0
	values := map[string]float64{}
	for _, s := range samples {
		if s.Metric == "container_rx_bytes_per_second" {
			sharedNetworkCount++
		}
		if s.Container == caddy.name {
			values[s.Metric] = s.Value
		}
	}
	if sharedNetworkCount != 1 || values["container_cpu_percent"] != 25 || values["container_memory_bytes"] != 2000 ||
		values["container_cpu_limit_cores"] != 0.5 || values["container_memory_limit_bytes"] != 4096 ||
		values["container_restarts_total"] != 3 || values["container_read_bytes_per_second"] != 20 ||
		values["container_write_bytes_per_second"] != 10 || values["container_rx_bytes_per_second"] != 30 || values["container_tx_bytes_per_second"] != 40 {
		t.Fatal(sharedNetworkCount, values)
	}
	counts := map[string]int{}
	for _, e := range events {
		counts[e.Kind]++
		if e.Kind == "container" && (e.Fields["project"] != "prod" || e.Fields["health"] != "healthy" || e.Fields["oom"] != "true" ||
			e.Fields["started_at"] != "2026-12-22T11:00:00Z" || e.Fields["exit_code"] != "0" || e.Fields["image_id"] != imageID ||
			e.Fields["one_shot"] != fmt.Sprint(e.Container == bootstrap.name || e.Container == perms.name)) {
			t.Fatal(e)
		}
		if e.Kind == "restart" && (!e.At.Equal(dockerTime.Add(-2*time.Second)) || e.Container != caddy.name) {
			t.Fatal(e)
		}
		if e.Kind == "docker_snapshot" && e.Fields["status"] != "complete" {
			t.Fatal(e)
		}
	}
	if counts["container"] != 6 || counts["restart"] != 1 || counts["oom"] != 1 || counts["health"] != 1 || counts["exit"] != 1 || counts["docker_snapshot"] != 1 {
		t.Fatal(counts)
	}
	f.edit(func() { f.redirect = true; f.requests = 0 })
	encoded := rawRead(t, s.Socket, "/v1/read", "{}", 200)
	f.edit(func() {
		if f.requests != 2 || !strings.Contains(encoded, `"partial"`) || !strings.Contains(encoded, `"unavailable"`) {
			t.Fatal(f.requests, encoded)
		}
		f.redirect, f.fail = false, true
	})
	if !strings.Contains(rawRead(t, s.Socket, "/v1/read", "{}", 200), `"partial"`) {
		t.Fatal("failed list cleared inventory")
	}
}

func TestDockerScopeLargeInventory(t *testing.T) {
	var containers []fixtureContainer
	for i := range 501 {
		c := containerFixture("a", fmt.Sprintf("svc-%d", i))
		c.id = fmt.Sprintf("%064x", i)
		c.state = "exited"
		containers = append(containers, c)
	}
	_, s, _ := startFixture(t, containers...)
	samples, events, _, err := s.Read(t.Context())
	count := 0
	complete := false
	for _, e := range events {
		if e.Kind == "container" {
			count++
		}
		if e.Kind == "docker_snapshot" && e.Fields["status"] == "complete" {
			complete = true
		}
	}
	if err != nil || count != 501 || len(samples) < 501 || !complete {
		t.Fatal(err, count, len(samples), complete)
	}
}
