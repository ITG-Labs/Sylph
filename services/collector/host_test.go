package collector

import (
	"fmt"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/ITG-Labs/sylph/internal/version"
	"github.com/ITG-Labs/sylph/pkg/telemetry"
)

func source(text string) *fstest.MapFile {
	return &fstest.MapFile{Data: []byte(text + "\n")}
}

func network(sys fstest.MapFS, device string, counters ...int) {
	for i, name := range []string{"rx_bytes", "tx_bytes", "rx_errors", "tx_errors", "rx_dropped", "tx_dropped"} {
		sys["class/net/"+device+"/statistics/"+name] = source(fmt.Sprint(counters[i]))
	}
}

type observation struct {
	values map[string]float64
	status map[string]string
}

func observe(t *testing.T, s *Sampler, at time.Time) observation {
	t.Helper()
	samples, events := s.Read(at)
	b := telemetry.Batch{Version: 1, Generation: 1, Seq: 1, ID: "test", Stream: "metrics", At: at.UTC(), Samples: samples, Events: events}
	if err := telemetry.Validate(b, at); err != nil {
		t.Fatal(err)
	}
	o := observation{make(map[string]float64), make(map[string]string)}
	for _, sample := range samples {
		o.values[sample.Metric+":"+sample.Device] = sample.Value
	}
	for _, e := range events {
		if !e.At.Equal(at) || e.At.Location() != time.UTC {
			t.Fatalf("wrong event time %v", e)
		}
		if e.Kind == "source_status" {
			o.status[e.Fields["source"]+":"+e.Fields["device"]] = e.Fields["status"]
		}
		if e.Kind == "collector" && e.Fields["os"] == "linux" && e.Fields["version"] == version.Version && e.Fields["renewal"] == "unknown" {
			o.status["collector"] = "ok"
		}
	}
	if o.status["collector"] != "ok" {
		t.Error("missing collector identity")
	}
	return o
}

func (o observation) absent(t *testing.T, metrics ...string) {
	t.Helper()
	for _, key := range metrics {
		if value, ok := o.values[key]; ok {
			t.Errorf("unexpected %s = %v", key, value)
		}
	}
}

func TestHostCounters(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 123, time.FixedZone("MSK", 10800))
	proc := fstest.MapFS{
		"stat":      source("cpu 100 0 20 100 5 1 4 0 0 0\ncpu0 0 0 0 0 0 0 0 0"),
		"loadavg":   source("0.25 1.5 2.0 1/300 400"),
		"meminfo":   source("MemTotal: 1024 kB\nMemFree: 1 kB\nMemAvailable: 256 kB\nSwapTotal: 128 kB\nSwapFree: 32 kB"),
		"uptime":    source("111.25 300.12"),
		"diskstats": source("252 0 vda 20 0 200 0 50 0 100 0 0 0 0"),
	}
	sys := fstest.MapFS{"fs/cgroup/cpu.stat": source("usage_usec 0")}
	network(sys, "eth0", 50, 20, 1, 2, 3, 4)
	network(sys, "veth123", 0, 0, 0, 0, 0, 0)
	s := Sampler{Proc: proc, Sys: sys, Interfaces: []string{"eth0", "eth0"}, Filesystems: []string{"root"},
		Disk: func(string) (DiskUsage, error) {
			return DiskUsage{Total: 10000, Free: 4000, Available: 3500}, nil
		}}
	first := observe(t, &s, now)
	first.absent(t, "cpu_percent:", "net_rx_bytes_per_second:eth0", "disk_reads_per_second:vda")
	proc["stat"] = source("cpu 120 2 30 150 10 3 10 5 18 2")
	proc["diskstats"] = source("252 0 vda 30 0 220 0 70 0 140 0 0 0 0 0 0 0 0 0 0")
	sys["fs/cgroup/cpu.stat"] = source("usage_usec 9000000")
	network(sys, "eth0", 10050, 20020, 11, 22, 33, 44)
	network(sys, "veth123", 10000, 20000, 0, 0, 0, 0)
	got := observe(t, &s, now.Add(10*time.Second))
	for key, want := range map[string]float64{
		"cpu_percent:": 40, "cpu_iowait_percent:": 5, "cpu_steal_percent:": 5,
		"load1:": 0.25, "load5:": 1.5, "load15:": 2, "uptime_seconds:": 111.25,
		"memory_total_bytes:": 1048576, "memory_available_bytes:": 262144, "memory_used_bytes:": 786432,
		"memory_used_percent:": 75, "swap_total_bytes:": 131072, "swap_used_bytes:": 98304,
		"disk_total_bytes:root": 10000, "disk_used_bytes:root": 6000, "disk_available_bytes:root": 3500, "disk_used_percent:root": 60,
		"disk_read_bytes_per_second:vda": 1024, "disk_write_bytes_per_second:vda": 2048,
		"disk_reads_per_second:vda": 1, "disk_writes_per_second:vda": 2,
		"net_rx_bytes_per_second:eth0": 1000, "net_tx_bytes_per_second:eth0": 2000,
		"net_rx_errors_per_second:eth0": 1, "net_tx_errors_per_second:eth0": 2,
		"net_rx_drops_per_second:eth0": 3, "net_tx_drops_per_second:eth0": 4,
	} {
		if value, ok := got.values[key]; !ok || value != want {
			t.Errorf("%s = %v (present %t), want %v", key, value, ok, want)
		}
	}
	for key := range got.values {
		if strings.Contains(key, "veth") {
			t.Errorf("double-counted %s", key)
		}
	}
	for _, key := range []string{"cpu:", "load:", "memory:", "swap:", "uptime:", "disk:root", "disk_io:vda", "network:eth0"} {
		if got.status[key] != "ok" {
			t.Errorf("%s status %q", key, got.status[key])
		}
	}

	proc["stat"] = source("cpu 0 2 30 350 10 3 10 5")
	proc["diskstats"] = source("252 0 vda 1 0 5 0 70 0 140 0 0 0 0")
	network(sys, "eth0", 2, 20020, 11, 22, 33, 44)
	reset := observe(t, &s, now.Add(20*time.Second))
	reset.absent(t, "cpu_percent:", "net_rx_bytes_per_second:eth0", "disk_read_bytes_per_second:vda", "disk_reads_per_second:vda")
	for _, key := range []string{"cpu:", "network:eth0", "disk_io:vda"} {
		if reset.status[key] != "reset" {
			t.Errorf("%s reset not reported: %v", key, reset.status)
		}
	}
	network(sys, "eth0", 1002, 20020, 11, 22, 33, 44)
	if rate := observe(t, &s, now.Add(22500*time.Millisecond)).values["net_rx_bytes_per_second:eth0"]; rate != 400 {
		t.Fatalf("rate after reset over 2.5 seconds = %v", rate)
	}
}

func TestMissingSources(t *testing.T) {
	now := time.Unix(1800000000, 0)
	proc := fstest.MapFS{
		"stat":      source("cpu0 100 0 10 50 1 0 0 0"),
		"loadavg":   source("NaN -1 1"),
		"uptime":    source("123 234"),
		"meminfo":   source("MemTotal: 100 kB\nMemAvailable: 101 kB\nSwapTotal: 0 kB\nSwapFree: 0 kB"),
		"diskstats": source("252 0 vda invalid"),
	}
	sys := fstest.MapFS{}
	network(sys, "eth0", 50, 20, 0, 0, 0, 0)
	s := Sampler{Proc: proc, Sys: sys, Interfaces: []string{"eth0", "eth1", "../self"}, Filesystems: []string{"root", "data"},
		Disk: func(device string) (DiskUsage, error) {
			if device == "data" {
				return DiskUsage{Total: 100, Free: 50, Available: 50}, nil
			}
			return DiskUsage{}, fs.ErrNotExist
		}}
	observe(t, &s, now)
	delete(sys, "class/net/eth0/statistics/rx_bytes")
	sys["class/net/eth0/statistics/tx_bytes"] = source("40")
	got := observe(t, &s, now.Add(time.Second))
	got.absent(t, "disk_used_percent:root", "disk_total_bytes:root", "net_rx_bytes_per_second:eth0", "net_rx_bytes_per_second:eth1",
		"memory_used_percent:", "cpu_percent:", "disk_reads_per_second:vda", "load1:")
	for _, key := range []string{"cpu:", "load:", "memory:", "disk:root", "network:eth0", "network:eth1", "disk_io:vda"} {
		if got.status[key] != "unavailable" {
			t.Errorf("%s missing status: %v", key, got.status)
		}
	}
	if got.values["uptime_seconds:"] != 123 || got.values["disk_used_percent:data"] != 50 || got.status["swap:"] != "ok" || got.values["net_tx_bytes_per_second:eth0"] != 20 {
		t.Fatalf("lost independent sources: %+v", got)
	}
	network(sys, "eth0", 1050, 30, 0, 0, 0, 0)
	observe(t, &s, now.Add(2*time.Second)).absent(t, "net_rx_bytes_per_second:eth0")
	s.Interfaces = nil
	network(sys, "eth0", 2050, 50, 0, 0, 0, 0)
	disabled := observe(t, &s, now.Add(3*time.Second))
	disabled.absent(t, "net_rx_bytes_per_second:eth0")
	if disabled.status["network:"] != "disabled" {
		t.Error("no explicit interfaces must disable network sampling")
	}
	empty := observe(t, &Sampler{}, now)
	if len(empty.values) != 0 {
		t.Fatalf("container fallback: %v", empty.values)
	}
}

func TestHostCountersBounded(t *testing.T) {
	var disks strings.Builder
	for i := range telemetry.MaxRecords + 1 {
		fmt.Fprintf(&disks, "252 %d disk%d 30 0 220 0 70 0 140 0 0 0 0\n", i, i)
	}
	s := Sampler{Proc: fstest.MapFS{"diskstats": source(disks.String())}}
	now := time.Unix(1800000000, 0)
	observe(t, &s, now)
	got := observe(t, &s, now.Add(time.Second))
	if got.status["disk_io:"] != "unsupported" {
		t.Error("unreported diskstats truncation")
	}
}
