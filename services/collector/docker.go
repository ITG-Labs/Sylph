package collector

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ITG-Labs/sylph/pkg/telemetry"
)

type Adapter struct {
	EngineSocket string
	ManifestPath string
	now          func() time.Time
}

type DockerSource struct {
	Socket      string
	PolicyUntil time.Time
	Since       time.Time
	Cursors     map[string]LogCursor
	NextCursors map[string]LogCursor
}

type dockerRequest struct {
	PolicyUntil time.Time            `json:"policy_until"`
	Since       time.Time            `json:"since"`
	Cursors     map[string]LogCursor `json:"cursors"`
}

type dockerResult struct {
	Samples []telemetry.Sample   `json:"samples"`
	Events  []telemetry.Event    `json:"events"`
	Logs    []telemetry.Record   `json:"logs"`
	Cursors map[string]LogCursor `json:"cursors"`
}

var (
	apiVersion = regexp.MustCompile(`^1\.[0-9]{2,3}$`)
	fullID     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	dockerName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)
	imageName  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9:_.@/-]{0,254}$`)
	errDocker  = errors.New("docker source unavailable")
)

func unixClient(socket string, timeout time.Duration) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", socket)
			},
			DisableCompression: true,
		},
		Timeout:       timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func boundedRead(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, errDocker
	}
	return data, nil
}

func (s *DockerSource) Read(ctx context.Context) ([]telemetry.Sample, []telemetry.Event, []telemetry.Record, error) {
	s.NextCursors = nil
	body, err := json.Marshal(dockerRequest{s.PolicyUntil, s.Since, s.Cursors})
	if err != nil {
		return nil, nil, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://adapter/v1/read", bytes.NewReader(body))
	if err != nil {
		return nil, nil, nil, err
	}
	client := unixClient(s.Socket, 9*time.Second)
	defer client.CloseIdleConnections()
	res, err := client.Do(req)
	if err != nil {
		return nil, nil, nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, nil, nil, errDocker
	}
	data, err := boundedRead(res.Body, telemetry.MaxDecoded)
	var result dockerResult
	if err != nil || jsonv2.Unmarshal(data, &result, jsonv2.RejectUnknownMembers(true)) != nil || len(result.Events) == 0 {
		return nil, nil, nil, errDocker
	}
	s.NextCursors = result.Cursors
	return result.Samples, result.Events, result.Logs, nil
}

func listenAdapter(socket string) (net.Listener, error) {
	dir, err := os.Lstat(filepath.Dir(socket))
	if err != nil || !dir.IsDir() || dir.Mode().Perm()&0022 != 0 || dir.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return nil, errors.New("adapter requires a private socket directory owned by its user")
	}
	if info, err := os.Lstat(socket); err == nil && info.Mode()&os.ModeSocket != 0 {
		conn, err := net.DialTimeout("unix", socket, time.Second)
		if err == nil {
			_ = conn.Close()
			return nil, errors.New("adapter already running")
		}
		if errors.Is(err, syscall.ECONNREFUSED) {
			if err := os.Remove(socket); err != nil {
				return nil, err
			}
		}
	}
	ln, err := net.Listen("unix", socket)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(socket, 0660); err != nil {
		_ = ln.Close()
		return nil, err
	}
	return ln, nil
}

func (a *Adapter) clock() time.Time {
	if a.now != nil {
		return a.now().UTC()
	}
	return time.Now().UTC()
}

func (a *Adapter) Serve(ctx context.Context, socket string) error {
	ln, err := listenAdapter(socket)
	if err != nil {
		return err
	}
	client := unixClient(a.EngineSocket, 2*time.Second)
	defer client.CloseIdleConnections()
	engine := engineReader{Adapter: a, client: client}
	busy := make(chan struct{}, 1)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.RequestURI != "/v1/read" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		data, err := boundedRead(r.Body, 128<<10)
		var query dockerRequest
		if err != nil || !bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")) || jsonv2.Unmarshal(data, &query, jsonv2.RejectUnknownMembers(true)) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		select {
		case busy <- struct{}{}:
			defer func() { <-busy }()
		default:
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
		defer cancel()
		result := engine.collect(ctx, query)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(result)
	})
	srv := http.Server{Handler: handler, ReadTimeout: 2 * time.Second, WriteTimeout: 9 * time.Second, IdleTimeout: 2 * time.Second, MaxHeaderBytes: 4096,
		BaseContext: func(net.Listener) context.Context { return ctx }}
	stop := context.AfterFunc(ctx, func() { _ = srv.Close() })
	defer stop()
	err = srv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

type engineReader struct {
	*Adapter
	client       *http.Client
	prefix       string
	previous     map[string]dockerStats
	lastLogFirst string
}

func (e *engineReader) open(ctx context.Context, path string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker"+e.prefix+path, nil)
	if err != nil {
		return nil, errDocker
	}
	res, err := e.client.Do(req)
	if err != nil {
		return nil, errDocker
	}
	if res.StatusCode != http.StatusOK {
		_ = res.Body.Close()
		return nil, errDocker
	}
	return res.Body, nil
}

func (e *engineReader) get(ctx context.Context, path string) ([]byte, error) {
	body, err := e.open(ctx, path)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	return boundedRead(body, telemetry.MaxDecoded)
}

func (e *engineReader) readJSON(ctx context.Context, path string, dst any) bool {
	data, err := e.get(ctx, path)
	return err == nil && json.Unmarshal(data, dst) == nil
}

type dockerContainer struct {
	ID, Name, Image string
	RestartCount    uint64
	Config          struct {
		Labels map[string]string
		Image  string
		Tty    bool
	}
	State struct {
		Status, StartedAt string
		OOMKilled         bool
		ExitCode          int
		Health            *struct{ Status string }
	}
	HostConfig struct {
		NetworkMode                           string
		LogConfig                             struct{ Type string }
		Memory, NanoCpus, CpuQuota, CpuPeriod int64
	}
}

func (e *engineReader) inspect(ctx context.Context, id string) (dockerContainer, bool) {
	var c dockerContainer
	ok := fullID.MatchString(id) && e.readJSON(ctx, "/containers/"+id+"/json", &c) && c.ID == id && c.Name != "" && c.State.Status != ""
	c.Name = strings.TrimPrefix(c.Name, "/")
	return c, ok
}

func seriesName(name, id string) string {
	if dockerName.MatchString(name) {
		return name
	}
	if name == "" {
		return id
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(name)))
}

func (r *dockerResult) event(at time.Time, kind, key string, fields map[string]string) {
	r.Events = append(r.Events, telemetry.Event{At: at, ID: rand.Text(), Kind: kind, Container: key, Fields: fields})
}

func (r *dockerResult) status(at time.Time, key, source, status string) {
	r.event(at, "source_status", key, map[string]string{"source": source, "status": status})
}

func (e *engineReader) collect(ctx context.Context, q dockerRequest) (r dockerResult) {
	now := e.clock()
	snapshot, status := "partial", "unavailable"
	defer func() {
		r.event(now, "docker_snapshot", "", map[string]string{"status": snapshot})
		r.status(now, "", "docker", status)
	}()
	e.prefix = ""
	var version struct{ ApiVersion string }
	if !e.readJSON(ctx, "/version", &version) || !apiVersion.MatchString(version.ApiVersion) {
		return
	}
	e.prefix = "/v" + version.ApiVersion
	type containerRef struct{ ID string }
	var rows []containerRef
	if !e.readJSON(ctx, "/containers/json?all=1", &rows) || rows == nil {
		return
	}
	manifest := e.installation()
	seen := map[string]bool{}
	current := map[string]dockerStats{}
	r.Cursors = map[string]LogCursor{}
	snapshot, status = "complete", "ok"
	if len(rows) >= telemetry.MaxRecords {
		snapshot = "partial"
	}
	slices.SortFunc(rows, func(a, b containerRef) int { return strings.Compare(a.ID, b.ID) })
	start := 0
	for start < len(rows) && rows[start].ID <= e.lastLogFirst {
		start++
	}
	firstLog := true
	for i := range rows {
		row := rows[(start+i)%len(rows)]
		if ctx.Err() != nil {
			snapshot, status = "partial", "unavailable"
			break
		}
		c, ok := e.inspect(ctx, row.ID)
		key := seriesName(c.Name, c.ID)
		if !ok || seen[key] {
			snapshot, status = "partial", "unavailable"
			continue
		}
		seen[key] = true
		fields := c.fields()
		e.metrics(ctx, &r, now, key, c, current)
		trusted, logs := e.logStatus(c, manifest, q.PolicyUntil)
		if logs == "eligible" {
			if firstLog {
				e.lastLogFirst = c.ID
				firstLog = false
			}
			var verified bool
			logs, verified = e.readLogs(ctx, &r, c, q)
			if !verified {
				trusted = false
				snapshot, status = "partial", "unavailable"
			}
		}
		if logs == "unavailable" || logs == "unsupported" {
			r.status(now, key, "logs", logs)
		}
		fields["trusted"], fields["logs"] = strconv.FormatBool(trusted), logs
		r.event(now, "container", key, fields)
	}
	e.previous = current
	if !e.transitions(ctx, &r, q.Since, now) {
		status = "unavailable"
	}
	if len(r.Cursors) > 0 {
		live := e.installation()
		if !live.LogsAllowed || !q.PolicyUntil.After(e.clock()) || !slices.Equal(manifest.Containers, live.Containers) {
			r.Logs, r.Cursors = nil, nil
			snapshot, status = "partial", "unavailable"
			for _, event := range r.Events {
				if event.Fields["logs"] == "eligible" {
					event.Fields["logs"] = "unavailable"
				}
			}
		}
	}
	return
}

func (c dockerContainer) fields() map[string]string {
	state := c.State.Status
	switch state {
	case "created", "running", "paused", "restarting", "removing", "exited", "dead":
	default:
		state = "unknown"
	}
	health := "none"
	if h := c.State.Health; h != nil {
		health = healthState(h.Status)
	}
	f := map[string]string{"instance": c.ID, "state": state, "health": health, "oom": strconv.FormatBool(c.State.OOMKilled), "restarts": strconv.FormatUint(c.RestartCount, 10)}
	for k, v := range map[string]string{"name": c.Name, "project": c.Config.Labels["com.docker.compose.project"], "service": c.Config.Labels["com.docker.compose.service"]} {
		if dockerName.MatchString(v) {
			f[k] = v
		}
	}
	f["one_shot"] = strconv.FormatBool(f["service"] == "perms" || f["service"] == "bootstrap")
	if c.State.ExitCode >= 0 {
		f["exit_code"] = strconv.Itoa(c.State.ExitCode)
	}
	if at, err := time.Parse(time.RFC3339Nano, c.State.StartedAt); err == nil && !at.IsZero() {
		f["started_at"] = at.UTC().Format(time.RFC3339Nano)
	}
	if imageName.MatchString(c.Config.Image) && !strings.Contains(c.Config.Image, "://") {
		f["image"] = c.Config.Image
	}
	if fullID.MatchString(strings.TrimPrefix(c.Image, "sha256:")) {
		f["image_id"] = c.Image
	}
	return f
}

func healthState(s string) string {
	switch s {
	case "starting", "healthy", "unhealthy":
		return s
	}
	return "unknown"
}

type dockerStats struct {
	ID   string
	Read time.Time
	CPU  struct {
		Usage struct {
			Total *uint64 `json:"total_usage"`
		} `json:"cpu_usage"`
	} `json:"cpu_stats"`
	Memory struct{ Usage *uint64 } `json:"memory_stats"`
	Blkio  struct {
		Bytes []struct {
			Op    string
			Value uint64
		} `json:"io_service_bytes_recursive"`
	} `json:"blkio_stats"`
	Networks map[string]struct {
		RX uint64 `json:"rx_bytes"`
		TX uint64 `json:"tx_bytes"`
	}
}

func (s dockerStats) counters(network bool) map[string]uint64 {
	m := map[string]uint64{}
	if n := s.CPU.Usage.Total; n != nil {
		m["cpu_percent"] = *n
	}
	for _, v := range s.Blkio.Bytes {
		switch strings.ToLower(v.Op) {
		case "read":
			m["read_bytes_per_second"] += v.Value
		case "write":
			m["write_bytes_per_second"] += v.Value
		}
	}
	if network {
		for _, v := range s.Networks {
			m["rx_bytes_per_second"] += v.RX
			m["tx_bytes_per_second"] += v.TX
		}
	}
	return m
}

func (e *engineReader) metrics(ctx context.Context, r *dockerResult, now time.Time, key string, c dockerContainer, current map[string]dockerStats) {
	add := func(metric string, n float64) {
		r.Samples = append(r.Samples, telemetry.Sample{Container: key, Metric: "container_" + metric, Value: n})
	}
	if c.RestartCount <= 1<<53 {
		add("restarts_total", float64(c.RestartCount))
	}
	h := c.HostConfig
	if h.Memory > 0 {
		add("memory_limit_bytes", float64(h.Memory))
	}
	if h.NanoCpus > 0 {
		add("cpu_limit_cores", float64(h.NanoCpus)/1e9)
	} else if h.CpuQuota > 0 {
		if h.CpuPeriod <= 0 {
			h.CpuPeriod = 100000
		}
		add("cpu_limit_cores", float64(h.CpuQuota)/float64(h.CpuPeriod))
	}
	if c.State.Status != "running" && c.State.Status != "paused" {
		return
	}
	var stats dockerStats
	if !e.readJSON(ctx, "/containers/"+c.ID+"/stats?stream=false&one-shot=true", &stats) || stats.ID != c.ID || stats.Read.IsZero() {
		r.status(now, key, "stats", "unavailable")
		return
	}
	current[c.ID] = stats
	if stats.Memory.Usage != nil {
		add("memory_bytes", float64(*stats.Memory.Usage))
	}
	network := h.NetworkMode != "host" && !strings.HasPrefix(h.NetworkMode, "container:") && !strings.HasPrefix(h.NetworkMode, "service:")
	if !network {
		r.status(now, key, "network", "shared")
	}
	prev := e.previous[c.ID]
	dt := stats.Read.Sub(prev.Read).Seconds()
	status := "ok"
	old := prev.counters(network)
	for metric, n := range stats.counters(network) {
		if last, ok := old[metric]; ok {
			if dt <= 0 || n < last {
				status = "reset"
				continue
			}
			value := float64(n-last) / dt
			if metric == "cpu_percent" {
				value /= 1e7
			}
			add(metric, value)
		}
	}
	if stats.Memory.Usage == nil || stats.CPU.Usage.Total == nil {
		status = "unavailable"
	}
	r.status(now, key, "stats", status)
}

func (e *engineReader) transitions(ctx context.Context, r *dockerResult, since, now time.Time) bool {
	if since.IsZero() {
		since = now.Add(-10 * time.Second)
	}
	if since.Before(now.Add(-telemetry.MetricRetention)) || since.After(now) {
		return false
	}
	data, err := e.get(ctx, "/events?since="+dockerTimestamp(since)+"&until="+dockerTimestamp(now))
	if err != nil {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	seen := map[string]bool{}
	for {
		var event struct {
			Type, Action string
			TimeNano     int64
			Actor        struct {
				ID         string
				Attributes map[string]string
			}
		}
		if err := dec.Decode(&event); err != nil {
			return err == io.EOF
		}
		id, attrs := event.Actor.ID, event.Actor.Attributes
		at := time.Unix(0, event.TimeNano).UTC()
		if event.Type != "container" || !fullID.MatchString(id) || at.Before(since) || at.After(now) {
			continue
		}
		fields := map[string]string{"instance": id}
		kind := event.Action
		switch kind {
		case "start", "stop", "restart", "oom":
		case "die":
			kind = "exit"
			if code, err := strconv.ParseUint(attrs["exitCode"], 10, 64); err == nil {
				fields["exit_code"] = strconv.FormatUint(code, 10)
			}
		case "health_status: healthy", "health_status: unhealthy", "health_status: starting":
			fields["health"] = strings.TrimPrefix(kind, "health_status: ")
			kind = "health"
		default:
			continue
		}
		key := fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%s:%s:%d", id, kind, event.TimeNano))))
		if !seen[key] {
			seen[key] = true
			r.Events = append(r.Events, telemetry.Event{ID: key, Kind: kind, Container: seriesName(attrs["name"], id), Fields: fields, At: at})
		}
	}
}
