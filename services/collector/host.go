package collector

import (
	"crypto/rand"
	"io/fs"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ITG-Labs/sylph/internal/version"
	"github.com/ITG-Labs/sylph/pkg/telemetry"
)

type DiskUsage struct {
	Total, Free, Available uint64
}

type Sampler struct {
	Proc, Sys   fs.FS
	Interfaces  []string
	Filesystems []string
	Disk        func(device string) (DiskUsage, error)
	previous    baseline
}

type baseline struct {
	at       time.Time
	cpu      []uint64
	counters map[series]uint64
}

type series struct {
	metric, device string
}

type hostTick struct {
	previous, current baseline
	samples           []telemetry.Sample
	events            []telemetry.Event
}

func (s *Sampler) Read(now time.Time) ([]telemetry.Sample, []telemetry.Event) {
	t := hostTick{previous: s.previous, current: baseline{at: now, counters: make(map[series]uint64)}}
	t.events = append(t.events, telemetry.Event{
		ID: rand.Text(), Kind: "collector", At: now.UTC(),
		Fields: map[string]string{"version": version.Version, "os": "linux", "renewal": "unknown"},
	})
	t.cpu(read(s.Proc, "stat"))
	t.gauges("load", read(s.Proc, "loadavg"), "load1", "load5", "load15")
	t.gauges("uptime", read(s.Proc, "uptime"), "uptime_seconds")
	t.memory(read(s.Proc, "meminfo"))
	t.diskIO(read(s.Proc, "diskstats"))
	t.devices("disk", s.Filesystems, func(device string) string {
		if s.Disk == nil {
			return "unavailable"
		}
		d, err := s.Disk(device)
		if err != nil || d.Total == 0 || d.Free > d.Total || d.Available > d.Free {
			return "unavailable"
		}
		used := float64(d.Total - d.Free)
		t.add("disk_total_bytes", device, float64(d.Total))
		t.add("disk_used_bytes", device, used)
		t.add("disk_available_bytes", device, float64(d.Available))
		t.add("disk_used_percent", device, used/float64(d.Total)*100)
		return "ok"
	})
	t.devices("network", s.Interfaces, func(device string) string {
		return t.network(s.Sys, device)
	})
	s.previous = t.current
	return t.samples, t.events
}

func read(files fs.FS, name string) string {
	if files == nil {
		return ""
	}
	data, err := fs.ReadFile(files, name)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func (t *hostTick) add(metric, device string, value float64) {
	t.samples = append(t.samples, telemetry.Sample{Metric: metric, Device: device, Value: value})
}

func (t *hostTick) status(source, device, status string) {
	fields := map[string]string{"source": source, "status": status}
	if device != "" {
		fields["device"] = device
	}
	t.events = append(t.events, telemetry.Event{ID: rand.Text(), Kind: "source_status", At: t.current.at.UTC(), Fields: fields})
}

func (t *hostTick) cpu(stat string) {
	line, _, _ := strings.Cut(stat, "\n")
	fields := strings.Fields(line)
	if len(fields) < 9 || fields[0] != "cpu" {
		t.status("cpu", "", "unavailable")
		return
	}
	ticks := make([]uint64, 8)
	for i := range ticks {
		n, err := strconv.ParseUint(fields[i+1], 10, 64)
		if err != nil {
			t.status("cpu", "", "unavailable")
			return
		}
		ticks[i] = n
	}
	t.current.cpu = ticks
	if t.previous.cpu != nil && t.current.at.After(t.previous.at) {
		var delta [8]float64
		for i, n := range ticks {
			if n < t.previous.cpu[i] {
				t.status("cpu", "", "reset")
				return
			}
			delta[i] = float64(n - t.previous.cpu[i])
		}
		busy := delta[0] + delta[1] + delta[2] + delta[5] + delta[6]
		total := busy + delta[3] + delta[4] + delta[7]
		if total > 0 {
			t.add("cpu_percent", "", busy/total*100)
			t.add("cpu_iowait_percent", "", delta[4]/total*100)
			t.add("cpu_steal_percent", "", delta[7]/total*100)
		}
	}
	t.status("cpu", "", "ok")
}

func (t *hostTick) gauges(source, data string, metrics ...string) {
	fields := strings.Fields(data)
	if len(fields) < len(metrics) {
		t.status(source, "", "unavailable")
		return
	}
	values := make([]float64, len(metrics))
	for i := range metrics {
		value, err := strconv.ParseFloat(fields[i], 64)
		if err != nil || value < 0 || math.IsNaN(value) || math.IsInf(value, 0) {
			t.status(source, "", "unavailable")
			return
		}
		values[i] = value
	}
	for i, metric := range metrics {
		t.add(metric, "", values[i])
	}
	t.status(source, "", "ok")
}

func (t *hostTick) memory(data string) {
	values := make(map[string]uint64)
	for line := range strings.SplitSeq(data, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 3 || fields[2] != "kB" {
			continue
		}
		n, err := strconv.ParseUint(fields[1], 10, 54)
		if err == nil {
			values[fields[0]] = n * 1024
		}
	}
	total := values["MemTotal:"]
	available, ok := values["MemAvailable:"]
	if ok && total > 0 && available <= total {
		used := float64(total - available)
		t.add("memory_total_bytes", "", float64(total))
		t.add("memory_available_bytes", "", float64(available))
		t.add("memory_used_bytes", "", used)
		t.add("memory_used_percent", "", used/float64(total)*100)
		t.status("memory", "", "ok")
	} else {
		t.status("memory", "", "unavailable")
	}
	swap, hasTotal := values["SwapTotal:"]
	free, hasFree := values["SwapFree:"]
	if hasTotal && hasFree && free <= swap {
		t.add("swap_total_bytes", "", float64(swap))
		t.add("swap_used_bytes", "", float64(swap-free))
		t.status("swap", "", "ok")
	} else {
		t.status("swap", "", "unavailable")
	}
}

const maxDevicesPerSource = 128

var deviceName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

func (t *hostTick) devices(source string, names []string, collect func(string) string) {
	if len(names) == 0 {
		t.status(source, "", "disabled")
		return
	}
	seen := make(map[string]bool)
	unsupported := false
	for _, name := range names {
		if seen[name] {
			continue
		}
		if !deviceName.MatchString(name) || len(seen) >= maxDevicesPerSource {
			unsupported = true
			continue
		}
		seen[name] = true
		t.status(source, name, collect(name))
	}
	if unsupported {
		t.status(source, "", "unsupported")
	}
}

func (t *hostTick) rate(metric, device, raw string, scale float64, status string) string {
	value, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return "unavailable"
	}
	key := series{metric, device}
	t.current.counters[key] = value
	before, ok := t.previous.counters[key]
	elapsed := t.current.at.Sub(t.previous.at).Seconds()
	if !ok || elapsed <= 0 {
		return status
	}
	if value < before {
		if status == "unavailable" {
			return status
		}
		return "reset"
	}
	t.add(metric, device, float64(value-before)*scale/elapsed)
	return status
}

func (t *hostTick) diskIO(data string) {
	if data == "" {
		t.status("disk_io", "", "unavailable")
		return
	}
	var names []string
	rows := make(map[string][]string)
	for line := range strings.SplitSeq(data, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			names = append(names, "")
			continue
		}
		name := fields[2]
		names = append(names, name)
		rows[name] = fields
	}
	t.devices("disk_io", names, func(device string) string {
		fields := rows[device]
		if len(fields) < 14 {
			return "unavailable"
		}
		status := t.rate("disk_reads_per_second", device, fields[3], 1, "ok")
		status = t.rate("disk_read_bytes_per_second", device, fields[5], 512, status)
		status = t.rate("disk_writes_per_second", device, fields[7], 1, status)
		return t.rate("disk_write_bytes_per_second", device, fields[9], 512, status)
	})
}

func (t *hostTick) network(sys fs.FS, device string) string {
	status := "ok"
	for _, field := range []string{"rx_bytes", "tx_bytes", "rx_errors", "tx_errors", "rx_dropped", "tx_dropped"} {
		raw := read(sys, "class/net/"+device+"/statistics/"+field)
		metric := "net_" + strings.Replace(field, "dropped", "drops", 1) + "_per_second"
		status = t.rate(metric, device, raw, 1, status)
	}
	return status
}
