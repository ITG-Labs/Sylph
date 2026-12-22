package telemetry

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"
	"time"
)

func TestSafeRecord(t *testing.T) {
	const id = "45b8ada9-42d2-48bd-92ef-e07f6326719b"
	r := Record{ID: strings.Repeat("a", 64), At: time.Unix(100, 0).UTC(), Level: "ERROR", Service: "core",
		Message: "http_panic", RequestID: id, Fields: map[string]string{
			"status": "500", "duration": "16000", "method": "POST", "peer": "canary",
			"path": "/sub/canary", "error": "raw error", "remote": "192.0.2.1", "token": "canary",
		}}
	safe, ok := SafeRecord(r)
	if !ok || safe.RequestID != id || !maps.Equal(safe.Fields, map[string]string{"status": "500", "duration": "16000", "method": "POST"}) {
		t.Fatal(safe)
	}
	r.Fields["method"] = "canary"
	if safe.Fields["method"] != "POST" || validRecord(r) {
		t.Fatal("filter aliased input or wire accepted unsafe record")
	}
	r.RequestID = "canary"
	r.Fields["duration"], r.Fields["status"] = "-1", "999"
	for _, msg := range []string{"http_request", "starting", "listening", "shutdown_signal", "stopped", "fatal", "db_ready", "tls_ready", "health_db_unavailable"} {
		r.Message = msg
		got, ok := SafeRecord(r)
		encoded, err := json.Marshal(got)
		if !ok || err != nil || len(got.Fields) != 0 || got.RequestID != "" || strings.Contains(string(encoded), "canary") || !validRecord(got) {
			t.Fatalf("%s: %s", msg, encoded)
		}
	}
	for _, change := range []func(*Record){
		func(r *Record) { r.Service = "adapter" }, func(r *Record) { r.Level = "DEBUG" },
		func(r *Record) { r.Message = "logs_sent" }, func(r *Record) { r.ID = "canary" },
		func(r *Record) { r.At = time.Time{} }, func(r *Record) { r.Message = strings.Repeat("x", 1025) },
	} {
		bad := r
		change(&bad)
		if _, ok := SafeRecord(bad); ok {
			t.Fatalf("accepted unsafe %v", bad)
		}
	}
}
