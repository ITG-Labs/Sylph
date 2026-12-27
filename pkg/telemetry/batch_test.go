package telemetry

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
)

func TestMeasurementLimits(t *testing.T) {
	now := time.Now().UTC()
	b := Batch{Version: 1, ID: "a", Stream: "metrics", Generation: 1, At: now, Seq: 1}
	for i := range MaxRecords + 1 {
		b.Events = append(b.Events, Event{ID: fmt.Sprintf("e%d", i), Kind: "oom", Container: "svc", At: now})
	}
	parts := SplitMetrics(b)
	if len(parts) != 2 || Validate(b, now) == nil {
		t.Fatal("wire limit bypassed")
	}
	for _, p := range parts {
		if err := Validate(p, now); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := JoinMetrics(parts, now); err != nil {
		t.Fatal(err)
	}
	parts[1].Events[0].ID = "e0"
	if _, err := JoinMetrics(parts, now); err == nil {
		t.Fatal("duplicate across parts")
	}
	parts[1].Fragment.Count = 10000
	if Validate(parts[1], now) == nil {
		t.Fatal("unbounded fragment count")
	}
	parts[0].Fragment.Index = -1
	if Validate(parts[0], now) == nil {
		t.Fatal("invalid index")
	}
}

func TestMeasurementPartialSequence(t *testing.T) {
	now := time.Now().UTC()
	part := func(index int, seq uint64) Batch {
		return Batch{Version: 1, Generation: 1, Stream: "metrics", ID: fmt.Sprintf("group-%d", index), At: now, Seq: seq,
			Fragment: &Fragment{ID: "group", Index: index, Count: 4},
			Events:   []Event{{ID: fmt.Sprintf("event%d", index), Kind: "oom", Container: "svc", At: now}}}
	}
	sparse := []Batch{part(1, 12), part(3, 14)}
	if b, err := AssembleMetrics(sparse, now); err != nil || b != nil {
		t.Fatal("incomplete group", b, err)
	}
	if _, err := JoinMetrics(sparse, now); err == nil {
		t.Fatal("partial measurement published")
	}
	for _, invalid := range [][]Batch{
		{part(1, 12), part(3, 13)},
		{part(1, 12), part(1, 12)},
		{part(1, math.MaxUint64)},
	} {
		if _, err := AssembleMetrics(invalid, now); err == nil {
			t.Errorf("accepted impossible sequence %v", invalid)
		}
	}
}

func TestBatchLimits(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	metrics := func() Batch {
		return Batch{Version: 1, Generation: 1, Seq: 1, Stream: "metrics", ID: "b-1", At: now,
			Samples: []Sample{{Metric: "cpu_percent", Value: 12}, {Metric: "net_rx_bytes_per_second", Device: "eth0", Value: 1000},
				{Metric: "container_memory_bytes", Container: "prod.core.1", Value: 1234}},
			Events: []Event{{ID: "event1", At: now, Kind: "source_status", Fields: map[string]string{"source": "disk", "status": "unavailable"}}}}
	}
	logs := func() Batch {
		return Batch{Version: 1, Generation: 1, Seq: 1, Stream: "logs", ID: "b-1", At: now,
			Logs: []Record{{ID: strings.Repeat("a", 64), At: now, Service: "core", Level: "ERROR", Message: "http_request",
				RequestID: "45b8ada9-42d2-48bd-92ef-e07f6326719b", Fields: map[string]string{"method": "GET", "status": "503", "duration": "5000000"}}}}
	}
	check := func(b Batch, valid bool) {
		t.Helper()
		if err := Validate(b, now); (err == nil) != valid {
			t.Fatalf("valid=%t: %v", valid, err)
		}
	}
	check(metrics(), true)
	check(logs(), true)
	for name, change := range map[string]func(*Batch){
		"version":          func(b *Batch) { b.Version++ },
		"id":               func(b *Batch) { b.ID = "" },
		"generation":       func(b *Batch) { b.Generation = 0 },
		"sequence":         func(b *Batch) { b.Seq = 0 },
		"stream":           func(b *Batch) { b.Stream = "logs" },
		"mixed":            func(b *Batch) { b.Logs = logs().Logs },
		"empty":            func(b *Batch) { b.Samples, b.Events = nil, nil },
		"future":           func(b *Batch) { b.At = now.Add(60*time.Second + 1) },
		"expired":          func(b *Batch) { b.At = now.Add(-90*24*time.Hour - 1) },
		"nan":              func(b *Batch) { b.Samples[0].Value = math.NaN() },
		"infinite":         func(b *Batch) { b.Samples[0].Value = math.Inf(1) },
		"unknown":          func(b *Batch) { b.Samples[0].Metric = "arbitrary" },
		"device":           func(b *Batch) { b.Samples[1].Device = "../etc" },
		"host scope":       func(b *Batch) { b.Samples[0].Container = "prod.core.1" },
		"container scope":  func(b *Batch) { b.Samples[2].Container = "" },
		"expired event":    func(b *Batch) { b.Events[0].At = now.Add(-91 * 24 * time.Hour) },
		"unknown event":    func(b *Batch) { b.Events[0].Kind = "exec" },
		"unknown field":    func(b *Batch) { b.Events[0].Fields["path"] = "/etc" },
		"event value":      func(b *Batch) { b.Events[0].Fields["status"] = "secret" },
		"duplicate series": func(b *Batch) { b.Samples = append(b.Samples, b.Samples[0]) },
	} {
		t.Run(name, func(t *testing.T) {
			b := metrics()
			change(&b)
			if Validate(b, now) == nil {
				t.Fatal("invalid batch accepted")
			}
		})
	}
	for name, change := range map[string]func(*Record){
		"old log":       func(r *Record) { r.At = now.Add(-14*24*time.Hour - 1) },
		"future log":    func(r *Record) { r.At = now.Add(61 * time.Second) },
		"level":         func(r *Record) { r.Level = "DEBUG" },
		"service":       func(r *Record) { r.Service = "adapter" },
		"message":       func(r *Record) { r.Message = "<script>" },
		"size":          func(r *Record) { r.Message = strings.Repeat("a", 1025) },
		"request id":    func(r *Record) { r.RequestID = "token" },
		"record id":     func(r *Record) { r.ID = "token" },
		"private field": func(r *Record) { r.Fields["remote"] = "127.0.0.1" },
		"field value":   func(r *Record) { r.Fields["status"] = "token" },
	} {
		t.Run(name, func(t *testing.T) {
			b := logs()
			change(&b.Logs[0])
			if Validate(b, now) == nil {
				t.Fatal("unsafe record accepted")
			}
		})
	}
	b := metrics()
	b.Events, b.Samples = nil, nil
	for i := range 4096 {
		b.Samples = append(b.Samples, Sample{Metric: "container_cpu_percent", Container: fmt.Sprintf("svc-%d", i)})
	}
	b.At = now.Add(-90 * 24 * time.Hour)
	check(b, true)
	b.At = now.Add(time.Minute)
	check(b, true)
	b.Samples = append(b.Samples, Sample{Metric: "cpu_percent"})
	check(b, false)
	b = logs()
	b.At = now.Add(-14 * 24 * time.Hour)
	for i := range 500 {
		r := b.Logs[0]
		r.ID = fmt.Sprintf("%064x", i)
		b.Logs = append(b.Logs, r)
	}
	check(b, false)
	b.Logs = b.Logs[:500]
	check(b, true)
	b.At = b.At.Add(-1)
	check(b, false)
}
