package telemetry

import (
	"errors"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	MaxCompressed   = 1 << 20
	MaxDecoded      = 4 << 20
	MaxSamples      = 4096
	MaxRecords      = 500
	MaxFragments    = 128
	MetricRetention = 90 * 24 * time.Hour
	LogRetention    = 14 * 24 * time.Hour
)

type Batch struct {
	Version    int       `json:"version"`
	Generation uint64    `json:"generation"`
	Seq        uint64    `json:"seq"`
	ID         string    `json:"id"`
	Stream     string    `json:"stream"`
	At         time.Time `json:"at"`
	Fragment   *Fragment `json:"fragment,omitempty"`
	Samples    []Sample  `json:"samples,omitempty"`
	Events     []Event   `json:"events,omitempty"`
	Logs       []Record  `json:"logs,omitempty"`
}

type Sample struct {
	Metric    string  `json:"metric"`
	Container string  `json:"container,omitempty"`
	Device    string  `json:"device,omitempty"`
	Value     float64 `json:"value"`
}

type Event struct {
	ID        string            `json:"id"`
	Kind      string            `json:"kind"`
	Container string            `json:"container,omitempty"`
	At        time.Time         `json:"at"`
	Fields    map[string]string `json:"fields,omitempty"`
}

type Record struct {
	ID        string            `json:"id"`
	Service   string            `json:"service"`
	Level     string            `json:"level"`
	Message   string            `json:"message"`
	RequestID string            `json:"request_id,omitempty"`
	At        time.Time         `json:"at"`
	Fields    map[string]string `json:"fields,omitempty"`
}

type Ack struct {
	ID          string    `json:"id"`
	LogsAllowed bool      `json:"logs_allowed"`
	PolicyUntil time.Time `json:"policy_until"`
}

var (
	token    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	name     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	version  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.+-]{0,63}$`)
	image    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:/@-]{0,254}$`)
	instance = regexp.MustCompile(`^[a-f0-9]{64}$`)
	uuid     = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-4[a-f0-9]{3}-[89ab][a-f0-9]{3}-[a-f0-9]{12}$`)
)

func Validate(b Batch, now time.Time) error {
	if f := b.Fragment; f != nil {
		if b.Stream != "metrics" || !token.MatchString(f.ID) || f.Count < 2 || f.Count > MaxFragments ||
			f.Index < 0 || f.Index >= f.Count || b.Seq <= uint64(f.Index) || b.ID != f.ID+"-"+strconv.Itoa(f.Index) {
			return errors.New("invalid measurement fragment")
		}
	}
	return validate(b, now, 1)
}

func validate(b Batch, now time.Time, parts int) error {
	if b.Version != 1 || b.Generation == 0 || b.Seq == 0 || !token.MatchString(b.ID) {
		return errors.New("invalid batch header")
	}
	retention := MetricRetention
	switch b.Stream {
	case "metrics":
		if len(b.Logs) != 0 || len(b.Samples)+len(b.Events) == 0 || len(b.Samples) > parts*MaxSamples || len(b.Events) > parts*MaxRecords {
			return errors.New("invalid metrics batch")
		}
	case "logs":
		retention = LogRetention
		if len(b.Samples)+len(b.Events) != 0 || len(b.Logs) == 0 || len(b.Logs) > MaxRecords {
			return errors.New("invalid logs batch")
		}
	default:
		return errors.New("invalid stream")
	}
	inWindow := func(at time.Time) bool {
		_, offset := at.Zone()
		return offset == 0 && !at.IsZero() && !at.Before(now.Add(-retention)) && !at.After(now.Add(time.Minute))
	}
	if !inWindow(b.At) {
		return errors.New("invalid batch time")
	}
	series := make(map[[3]string]bool, len(b.Samples))
	for _, s := range b.Samples {
		key := [3]string{s.Metric, s.Container, s.Device}
		if series[key] || !validSample(s) {
			return errors.New("invalid or duplicate sample")
		}
		series[key] = true
	}
	ids := make(map[string]bool)
	snapshots := make(map[string]bool)
	for _, e := range b.Events {
		if ids[e.ID] || !token.MatchString(e.ID) || !inWindow(e.At) || !validEvent(e) {
			return errors.New("invalid or duplicate event")
		}
		ids[e.ID] = true
		switch e.Kind {
		case "docker_snapshot", "container", "collector":
			key := e.Kind + ":" + e.Container
			if !e.At.Equal(b.At) || snapshots[key] {
				return errors.New("inconsistent snapshot")
			}
			snapshots[key] = true
		}
	}
	for _, r := range b.Logs {
		if ids[r.ID] || !inWindow(r.At) || !validRecord(r) {
			return errors.New("invalid or duplicate record")
		}
		ids[r.ID] = true
	}
	return nil
}

func ValidMetric(metric string) bool {
	return metricScope(metric) != ""
}

func metricScope(metric string) string {
	switch metric {
	case "cpu_percent", "cpu_iowait_percent", "cpu_steal_percent", "load1", "load5", "load15",
		"memory_total_bytes", "memory_available_bytes", "memory_used_bytes", "memory_used_percent",
		"swap_total_bytes", "swap_used_bytes", "uptime_seconds", "collector_queue_bytes", "collector_losses_total":
		return "host"
	case "disk_total_bytes", "disk_used_bytes", "disk_available_bytes", "disk_used_percent",
		"disk_read_bytes_per_second", "disk_write_bytes_per_second", "disk_reads_per_second", "disk_writes_per_second",
		"net_rx_bytes_per_second", "net_tx_bytes_per_second", "net_rx_errors_per_second", "net_tx_errors_per_second",
		"net_rx_drops_per_second", "net_tx_drops_per_second":
		return "device"
	case "container_cpu_percent", "container_cpu_limit_cores", "container_memory_bytes", "container_memory_limit_bytes",
		"container_read_bytes_per_second", "container_write_bytes_per_second", "container_rx_bytes_per_second",
		"container_tx_bytes_per_second", "container_restarts_total":
		return "container"
	}
	return ""
}

func validSample(s Sample) bool {
	if math.IsNaN(s.Value) || math.IsInf(s.Value, 0) || s.Value < 0 {
		return false
	}
	if strings.HasSuffix(s.Metric, "_percent") && s.Metric != "container_cpu_percent" && s.Value > 100 {
		return false
	}
	if strings.HasSuffix(s.Metric, "_total") || s.Metric == "collector_queue_bytes" {
		if math.Trunc(s.Value) != s.Value || s.Value > 1<<53 || s.Metric == "collector_queue_bytes" && s.Value > 256<<20 {
			return false
		}
	}
	switch metricScope(s.Metric) {
	case "host":
		return s.Device == "" && s.Container == ""
	case "device":
		return s.Container == "" && len(s.Device) <= 64 && name.MatchString(s.Device)
	case "container":
		return s.Device == "" && name.MatchString(s.Container)
	}
	return false
}

type fieldCheck func(string) bool

func oneOf(values ...string) fieldCheck {
	return func(s string) bool { return slices.Contains(values, s) }
}

func unsigned(s string) bool {
	n, err := strconv.ParseUint(s, 10, 64)
	return err == nil && strconv.FormatUint(n, 10) == s
}

func validFields(fields map[string]string, allowed map[string]fieldCheck) bool {
	for key, value := range fields {
		if check := allowed[key]; check == nil || len(value) > 1024 || !check(value) {
			return false
		}
	}
	return true
}

var sourceFields = map[string]fieldCheck{
	"source": oneOf("cpu", "load", "memory", "swap", "uptime", "disk", "disk_io", "network", "docker", "stats", "logs"),
	"status": oneOf("ok", "unavailable", "unsupported", "reset", "disabled", "shared"),
	"device": func(s string) bool { return len(s) <= 64 && name.MatchString(s) },
}

var collectorFields = map[string]fieldCheck{
	"version": version.MatchString,
	"os":      name.MatchString,
	"renewal": oneOf("ok", "pending", "failed", "unknown"),
}

var containerFields = map[string]fieldCheck{
	"instance": instance.MatchString,
	"project":  name.MatchString,
	"service":  name.MatchString,
	"name":     name.MatchString,
	"image":    image.MatchString,
	"image_id": func(s string) bool { return instance.MatchString(strings.TrimPrefix(s, "sha256:")) },
	"state":    oneOf("created", "running", "paused", "restarting", "removing", "exited", "dead", "unknown"),
	"health":   oneOf("none", "starting", "healthy", "unhealthy", "unknown"),
	"started_at": func(s string) bool {
		_, err := time.Parse(time.RFC3339Nano, s)
		return err == nil && strings.HasSuffix(s, "Z")
	},
	"exit_code": unsigned,
	"oom":       oneOf("true", "false"),
	"restarts":  unsigned,
	"trusted":   oneOf("true", "false"),
	"one_shot":  oneOf("true", "false"),
	"logs":      oneOf("eligible", "disabled", "unsupported", "unavailable", "untrusted"),
}

func validEvent(e Event) bool {
	f := e.Fields
	if e.Container != "" && !name.MatchString(e.Container) {
		return false
	}
	switch e.Kind {
	case "source_status":
		return f["source"] != "" && f["status"] != "" && validFields(f, sourceFields)
	case "collector":
		return e.Container == "" && len(f) != 0 && validFields(f, collectorFields)
	case "docker_snapshot":
		return e.Container == "" && len(f) == 1 && (f["status"] == "complete" || f["status"] == "partial")
	case "container":
		return e.Container != "" && f["instance"] != "" && f["state"] != "" && validFields(f, containerFields) &&
			(f["logs"] != "eligible" || f["trusted"] == "true" && ValidService(f["service"]))
	case "start", "stop", "restart", "exit", "oom", "health":
		return e.Container != "" && validFields(f, map[string]fieldCheck{
			"instance": instance.MatchString, "exit_code": unsigned, "health": containerFields["health"],
		})
	}
	return false
}

func ValidService(s string) bool {
	switch s {
	case "core", "panel", "agent", "bot", "subs", "cron", "monitor", "collector":
		return true
	}
	return false
}

var httpFields = map[string]fieldCheck{
	"method":   oneOf("GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"),
	"status":   func(s string) bool { return len(s) == 3 && s[0] >= '1' && s[0] <= '5' && unsigned(s) },
	"duration": unsigned,
}

func validRecord(r Record) bool {
	if !ValidService(r.Service) || len(r.Message) > 1024 || !instance.MatchString(r.ID) && !uuid.MatchString(r.ID) ||
		r.RequestID != "" && !uuid.MatchString(r.RequestID) {
		return false
	}
	switch r.Level {
	case "INFO", "WARN", "ERROR":
	default:
		return false
	}
	switch r.Message {
	case "http_request", "http_panic":
		return validFields(r.Fields, httpFields)
	case "starting", "listening", "shutdown_signal", "stopped", "fatal", "db_ready", "tls_ready", "health_db_unavailable":
		return len(r.Fields) == 0
	}
	return false
}
