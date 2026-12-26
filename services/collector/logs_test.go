package collector

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ITG-Labs/sylph/pkg/logging"
	"github.com/ITG-Labs/sylph/pkg/telemetry"
)

func installFixture(t *testing.T, path string, allow bool, cs ...fixtureContainer) {
	t.Helper()
	var entries []map[string]string
	for _, c := range cs {
		entries = append(entries, map[string]string{"project": c.project, "service": c.service, "name": c.name, "instance": c.id, "image_id": c.image})
	}
	data, err := json.Marshal(map[string]any{"version": 1, "logs_allowed": allow, "containers": entries})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".tmp", data, 0444); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		t.Fatal(err)
	}
}

func fixtureFrames(lines ...string) []byte {
	var data []byte
	for _, line := range lines {
		data = append(data, fixtureFrame(1, dockerTime.Add(-time.Second), line)...)
	}
	return data
}

func fixtureFrame(stream byte, at time.Time, line string) []byte {
	payload := at.Format(time.RFC3339Nano) + " " + line + "\n"
	header := binary.BigEndian.AppendUint32([]byte{stream, 0, 0, 0}, uint32(len(payload)))
	return append(header, payload...)
}

func TestLogIdentityStdoutQuery(t *testing.T) {
	c := containerFixture("a", "collector")
	f, s, manifest := startFixture(t, c)
	installFixture(t, manifest, true, c)
	s.PolicyUntil = dockerTime.Add(time.Hour)
	since := dockerTime.Add(-time.Second)
	s.Cursors = map[string]LogCursor{c.id: {At: since}}
	if _, _, _, err := s.Read(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.edit(func() {
		q := f.logQuery
		if q.Get("stdout") != "1" || q.Get("timestamps") != "1" || q.Has("stderr") ||
			q.Get("since") != fmt.Sprintf("%d.123456789", since.Unix()) || q.Get("until") != fmt.Sprintf("%d.123456789", dockerTime.Unix()) {
			t.Fatal("unexpected log query", q)
		}
	})
}

func TestLogIdentityMixedStreams(t *testing.T) {
	c := containerFixture("a", "collector")
	f, s, manifest := startFixture(t, c)
	installFixture(t, manifest, true, c)
	s.PolicyUntil = dockerTime.Add(time.Hour)
	const start = `{"time":"2026-12-22T11:59:58Z","level":"INFO","msg":"starting","service":"collector","error":"canary"}`
	const stop = `{"time":"2026-12-22T11:59:59Z","level":"INFO","msg":"stopped","service":"collector"}`
	at := dockerTime.Add(-time.Second)
	read := func(t *testing.T, diagnostic []byte) []telemetry.Record {
		t.Helper()
		f.edit(func() {
			f.logs = bytes.Join([][]byte{fixtureFrames(start), diagnostic, fixtureFrames(stop)}, nil)
		})
		_, _, logs, err := s.Read(t.Context())
		if err != nil || len(logs) != 2 || logs[0].Message != "starting" || logs[1].Message != "stopped" ||
			len(logs[0].Fields) != 0 || logs[0].ID == logs[1].ID || !s.NextCursors[c.id].At.Equal(dockerTime) {
			t.Fatalf("unexpected page: %v %v %v", err, logs, s.NextCursors)
		}
		return logs
	}
	original := read(t, nil)
	for name, diagnostic := range map[string][]byte{
		"earlier": fixtureFrame(2, at.Add(-time.Microsecond), "diagnostic"),
		"json":    fixtureFrame(2, at, start),
	} {
		t.Run(name, func(t *testing.T) {
			replay := read(t, diagnostic)
			if replay[0].ID != original[0].ID || replay[1].ID != original[1].ID {
				t.Fatal("stderr changed stdout IDs", replay)
			}
		})
	}
}

func TestLogIdentityDiagnosticBudget(t *testing.T) {
	id := installedContainer{Instance: strings.Repeat("a", 64), Service: "core"}
	at := dockerTime.Add(-time.Second)
	cursor := LogCursor{At: at}
	line := fixtureFrames(`{"time":"2026-12-22T11:59:58Z","level":"INFO","msg":"starting","service":"core"}`)
	diagnostic := fixtureFrame(2, at, strings.Repeat("x", 64000))
	flood := bytes.Repeat(diagnostic, 70)
	body := bytes.NewReader(bytes.Join([][]byte{line, flood, line}, nil))
	page, pos, ok := parseFrames(body, id, cursor, dockerTime, 500)
	if !ok || len(page) != 1 || pos != (LogCursor{At: at, Offset: 1}) || body.Len() <= len(line) {
		t.Fatal("diagnostics exceeded budget or advanced cursor", ok, pos, body.Len())
	}
	tail, next, ok := parseFrames(bytes.NewReader(bytes.Join([][]byte{line, line}, nil)), id, pos, dockerTime, 500)
	if !ok || len(tail) != 1 || tail[0].ID == page[0].ID || !next.At.Equal(dockerTime) {
		t.Fatal("lost same-timestamp stdout after diagnostics", ok, tail, next)
	}
}

func TestLogIdentityMalformedFrames(t *testing.T) {
	at := dockerTime.Add(-time.Second)
	cursor := LogCursor{At: at.Add(-time.Second)}
	diagnostic := fixtureFrame(2, at, "diagnostic")
	badStamp := bytes.Clone(diagnostic)
	badStamp[8] = 'x'
	for _, bad := range [][]byte{diagnostic[:5], diagnostic[:len(diagnostic)-1], badStamp, fixtureFrame(3, at, "unknown"), fixtureFrame(1, cursor.At, "earlier")} {
		frames := append(fixtureFrames("filtered"), bad...)
		_, next, ok := parseFrames(bytes.NewReader(frames), installedContainer{}, cursor, dockerTime, 500)
		if ok || next != cursor {
			t.Fatal("accepted malformed frame", bad, next)
		}
	}
}

func TestLogIdentity(t *testing.T) {
	core, fake := containerFixture("a", "core"), containerFixture("b", "core")
	fake.name = "other"
	f, s, manifest := startFixture(t, core, fake)
	const line = `{"time":"2026-12-22T11:59:58Z","level":"INFO","msg":"starting","service":"core","error":"canary"}`
	f.edit(func() { f.logs = fixtureFrames(line) })
	read := func(want int) []telemetry.Record {
		t.Helper()
		_, _, logs, err := s.Read(t.Context())
		if err != nil || len(logs) != want {
			t.Fatalf("want %d records; got %v %v", want, logs, err)
		}
		return logs
	}
	read(0)
	installFixture(t, manifest, true, core)
	read(0)
	s.PolicyUntil = dockerTime
	read(0)
	s.PolicyUntil = dockerTime.Add(time.Hour)
	installFixture(t, manifest, true, core, core)
	read(0)
	if err := os.Rename(manifest, manifest+".old"); err != nil {
		t.Fatal(err)
	}
	installFixture(t, manifest+".old", true, core)
	if err := os.Symlink(manifest+".old", manifest); err != nil {
		t.Fatal(err)
	}
	read(0)
	installFixture(t, manifest, false, core)
	read(0)
	installFixture(t, manifest, true, core)
	if err := os.Chmod(manifest, 0666); err != nil {
		t.Fatal(err)
	}
	read(0)
	installFixture(t, manifest, true, core)
	for _, change := range []func(*fixtureContainer){
		func(c *fixtureContainer) { c.project = "other" },
		func(c *fixtureContainer) { c.service = "cron" },
		func(c *fixtureContainer) { c.image = "sha256:" + strings.Repeat("b", 64) },
		func(c *fixtureContainer) { c.label = "" },
		func(c *fixtureContainer) { c.name = "replaced" },
		func(c *fixtureContainer) { c.driver = "none" },
	} {
		f.edit(func() { f.containers[0] = core; change(&f.containers[0]) })
		read(0)
	}
	if !strings.Contains(rawRead(t, s.Socket, "/v1/read", `{"policy_until":"2026-12-22T13:00:00Z"}`, 200), `"logs":"unsupported"`) {
		t.Fatal("missing driver status")
	}
	f.edit(func() {
		if len(f.reads) != 0 {
			t.Fatal("denied instance read", f.reads)
		}
		f.containers[0] = core
		f.inspects[core.id] = 0
		f.onInspect = func(c *fixtureContainer, n int) {
			if c.id == core.id && n == 2 {
				c.name = "replaced"
			}
		}
	})
	read(0)
	f.edit(func() {
		oldIDLogReadsAfterReplace := f.reads[core.id]
		if oldIDLogReadsAfterReplace != 0 {
			t.Fatal(oldIDLogReadsAfterReplace)
		}
		f.onInspect = nil
		f.containers[0] = core
		f.onLogs = func(c *fixtureContainer) { c.name = "replaced" }
	})
	_, events, logs, err := s.Read(t.Context())
	if err != nil || len(logs) != 0 {
		t.Fatal(err, logs)
	}
	for _, e := range events {
		if e.Kind == "docker_snapshot" && e.Fields["status"] != "partial" {
			t.Error("stale snapshot marked complete")
		}
	}
	newCore := containerFixture("c", "core")
	f.edit(func() { f.onLogs = nil; f.containers[0] = newCore })
	read(0)
	installFixture(t, manifest, true, newCore)
	read(1)
	f.edit(func() {
		fakeLabelLogReads := f.reads[fake.id]
		if fakeLabelLogReads != 0 || f.reads[core.id] != 1 || f.reads[newCore.id] != 1 {
			t.Fatal(f.reads)
		}
	})
	for _, svc := range []string{"bootstrap", "adapter", "caddy"} {
		c := containerFixture("d", svc)
		installFixture(t, manifest, true, c)
		f.edit(func() { f.containers[0] = c })
		read(0)
		f.edit(func() {
			if f.reads[c.id] != 0 {
				t.Fatal(svc)
			}
		})
	}
}

func TestLogIdentitySlog(t *testing.T) {
	monitor := containerFixture("a", "monitor")
	f, s, manifest := startFixture(t, monitor)
	installFixture(t, manifest, true, monitor)
	s.PolicyUntil = dockerTime.Add(time.Hour)
	var out bytes.Buffer
	logger := logging.NewWithWriter("monitor", "info", &out)
	handler := logging.Middleware(logger)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		logging.RecordError(w, fmt.Errorf("raw error canary"))
		w.WriteHeader(503)
	}))
	req := httptest.NewRequest("GET", "/sub/canary", nil)
	req.Header.Set("X-Request-ID", "token-canary")
	req.RemoteAddr = "192.0.2.1:123"
	handler.ServeHTTP(httptest.NewRecorder(), req)
	var obj map[string]any
	if err := json.Unmarshal(out.Bytes(), &obj); err != nil {
		t.Fatal(err)
	}
	obj["time"] = "2026-12-22T11:59:55.123Z"
	raw, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	line := string(raw)
	f.edit(func() {
		f.logs = fixtureFrames(line, line, strings.Replace(line, "monitor", "core", 1), strings.Replace(line, "http_request", "logs_sent", 1),
			strings.Replace(line, "/sub/canary", "/v1/collector/logs", 1), `{"msg":"canary"}`, `canary`)
	})
	encoded := rawRead(t, s.Socket, "/v1/read", `{"policy_until":"2026-12-22T13:00:00Z"}`, 200)
	if strings.Contains(encoded, "192.0.2.1") || strings.Contains(encoded, "raw error") {
		t.Fatal(encoded)
	}
	_, _, records, err := s.Read(t.Context())
	if err != nil || len(records) != 2 || records[0].ID == records[1].ID || records[0].Fields["status"] != "503" ||
		records[0].Fields["method"] != "GET" || records[0].Fields["duration"] == "" || records[0].RequestID != "" ||
		records[0].At.Format(time.RFC3339Nano) != "2026-12-22T11:59:55.123Z" {
		t.Fatal(err, records)
	}
	b := telemetry.Batch{Version: 1, ID: "logs", Generation: 1, Seq: 1, Stream: "logs", At: dockerTime, Logs: records}
	if err := telemetry.Validate(b, dockerTime); err != nil {
		t.Fatal(err)
	}
	_, _, retry, err := s.Read(t.Context())
	if err != nil || len(retry) != 2 || retry[1].ID != records[1].ID {
		t.Fatal(err, retry)
	}
	s.Cursors = s.NextCursors
	_, _, next, err := s.Read(t.Context())
	if err != nil || len(next) != 0 || s.Cursors[monitor.id].At.IsZero() {
		t.Fatal(err, next, s.Cursors)
	}
}

func TestLogIdentityCursor(t *testing.T) {
	core := containerFixture("a", "core")
	f, s, manifest := startFixture(t, core)
	installFixture(t, manifest, true, core)
	s.PolicyUntil = dockerTime.Add(time.Hour)
	line := `{"time":"2026-12-22T11:59:58Z","level":"INFO","msg":"starting","service":"core"}`
	f.edit(func() { f.logs = bytes.Repeat(fixtureFrames(line), 501) })
	_, _, first, err := s.Read(t.Context())
	if err != nil || len(first) != 500 || s.NextCursors[core.id].Offset != 500 {
		t.Fatal(err, len(first), s.NextCursors)
	}
	s.Cursors = s.NextCursors
	_, _, second, err := s.Read(t.Context())
	if err != nil || len(second) != 1 || first[499].ID == second[0].ID {
		t.Fatal(err, second)
	}
	f.edit(func() { f.logs = append(f.logs, 1, 0) })
	_, _, bad, err := s.Read(t.Context())
	if err != nil || len(bad) != 0 || len(s.NextCursors) != 0 {
		t.Fatal("accepted truncated stream", err, bad)
	}
	s.Cursors = nil
	f.edit(func() {
		f.logs = append(fixtureFrames(line), bytes.Repeat(fixtureFrames(strings.Repeat("x", 16000)), 300)...)
		f.logs = append(f.logs, fixtureFrames(line)...)
	})
	_, _, page, err := s.Read(t.Context())
	pos := s.NextCursors[core.id]
	if err != nil || len(page) != 1 || pos.Offset <= 1 || pos.Offset >= 301 {
		t.Fatal("large backlog stalled", err, len(page), pos)
	}
	s.Cursors = s.NextCursors
	_, _, tail, err := s.Read(t.Context())
	if err != nil || len(tail) != 1 || tail[0].ID == page[0].ID || !s.NextCursors[core.id].At.Equal(dockerTime) {
		t.Fatal("cursor did not cross replayed prefix", err, tail, s.NextCursors)
	}
	_, _, replay, err := s.Read(t.Context())
	if err != nil || len(replay) != 1 || replay[0].ID != tail[0].ID {
		t.Fatal("unstable second page", err, replay)
	}
}

func TestLogIdentityFairness(t *testing.T) {
	core, panel := containerFixture("a", "core"), containerFixture("b", "panel")
	f, s, manifest := startFixture(t, core, panel)
	installFixture(t, manifest, true, core, panel)
	s.PolicyUntil = dockerTime.Add(time.Hour)
	streams := map[string][]byte{}
	for _, c := range []fixtureContainer{core, panel} {
		line := fmt.Sprintf(`{"time":"2026-12-22T11:59:58Z","level":"INFO","msg":"starting","service":%q}`, c.service)
		streams[c.id] = bytes.Repeat(fixtureFrames(line), 2001)
	}
	f.edit(func() {
		f.onLogs = func(c *fixtureContainer) { f.logs = streams[c.id] }
	})
	ids := map[string]bool{}
	for round := range 2 {
		counts := map[string]int{}
		for range 2 {
			_, _, logs, err := s.Read(t.Context())
			if err != nil || len(logs) != 500 {
				t.Fatal(err, len(logs))
			}
			for _, r := range logs {
				if ids[r.ID] {
					t.Fatal("duplicate across pages", r.ID)
				}
				ids[r.ID] = true
				counts[r.Service]++
			}
			s.Cursors = s.NextCursors
		}
		if counts["core"] != 500 || counts["panel"] != 500 {
			t.Fatalf("round %d: source starved: %v", round, counts)
		}
	}
}
