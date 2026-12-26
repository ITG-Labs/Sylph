package collector

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	jsonv2 "encoding/json/v2"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ITG-Labs/sylph/pkg/telemetry"
)

type LogCursor struct {
	At     time.Time `json:"at"`
	Offset uint64    `json:"offset"`
}

type installedContainer struct {
	Project  string `json:"project"`
	Service  string `json:"service"`
	Name     string `json:"name"`
	Instance string `json:"instance"`
	ImageID  string `json:"image_id"`
}

type installation struct {
	Version     int                  `json:"version"`
	LogsAllowed bool                 `json:"logs_allowed"`
	Containers  []installedContainer `json:"containers"`
}

func (a *Adapter) installation() installation {
	file, err := os.OpenFile(a.ManifestPath, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return installation{}
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0222 != 0 {
		return installation{}
	}
	if uid := info.Sys().(*syscall.Stat_t).Uid; uid != 0 && uid != uint32(os.Geteuid()) {
		return installation{}
	}
	data, err := boundedRead(file, 256<<10)
	var m installation
	if err != nil || jsonv2.Unmarshal(data, &m, jsonv2.RejectUnknownMembers(true)) != nil || m.Version != 1 {
		return installation{}
	}
	names, ids := map[string]bool{}, map[string]bool{}
	for _, c := range m.Containers {
		if !dockerName.MatchString(c.Name) || !dockerName.MatchString(c.Project) || !dockerName.MatchString(c.Service) ||
			!fullID.MatchString(c.Instance) || !strings.HasPrefix(c.ImageID, "sha256:") || !fullID.MatchString(c.ImageID[7:]) || names[c.Name] || ids[c.Instance] {
			return installation{}
		}
		names[c.Name], ids[c.Instance] = true, true
	}
	return m
}

func (c dockerContainer) identity() installedContainer {
	labels := c.Config.Labels
	return installedContainer{labels["com.docker.compose.project"], labels["com.docker.compose.service"], c.Name, c.ID, c.Image}
}

func (a *Adapter) logStatus(c dockerContainer, m installation, until time.Time) (bool, string) {
	id := c.identity()
	for _, entry := range m.Containers {
		if entry != id {
			continue
		}
		if !telemetry.ValidService(id.Service) || c.Config.Labels["io.sylph.logs"] != "true" {
			return true, "untrusted"
		}
		if c.Config.Tty || c.HostConfig.LogConfig.Type != "json-file" && c.HostConfig.LogConfig.Type != "local" {
			return true, "unsupported"
		}
		now := a.clock()
		if !m.LogsAllowed || !until.After(now) || until.After(now.Add(24*time.Hour)) {
			return true, "disabled"
		}
		return true, "eligible"
	}
	return false, "untrusted"
}

func (e *engineReader) verified(ctx context.Context, c dockerContainer, until time.Time) bool {
	live, ok := e.inspect(ctx, c.ID)
	if !ok || live.identity() != c.identity() {
		return false
	}
	_, status := e.logStatus(live, e.installation(), until)
	return status == "eligible"
}

func dockerTimestamp(t time.Time) string {
	return fmt.Sprintf("%d.%09d", t.Unix(), t.Nanosecond())
}

func (e *engineReader) readLogs(ctx context.Context, r *dockerResult, c dockerContainer, q dockerRequest) (string, bool) {
	now := e.clock()
	cursor := q.Cursors[c.ID]
	if cursor.At.IsZero() {
		cursor = LogCursor{At: now.Add(-10 * time.Second)}
	}
	if cursor.At.Before(now.Add(-telemetry.LogRetention)) || cursor.At.After(now) {
		return "unavailable", true
	}
	if len(r.Logs) >= telemetry.MaxRecords {
		r.Cursors[c.ID] = cursor
		return "eligible", true
	}
	path := "/containers/" + c.ID + "/logs?stdout=1&timestamps=1&since=" + dockerTimestamp(cursor.At) + "&until=" + dockerTimestamp(now)
	if !e.verified(ctx, c, q.PolicyUntil) {
		return "unavailable", false
	}
	body, err := e.open(ctx, path)
	if err != nil {
		return "unavailable", e.verified(ctx, c, q.PolicyUntil)
	}
	records, next, ok := parseFrames(body, c.identity(), cursor, now, telemetry.MaxRecords-len(r.Logs))
	_ = body.Close()
	if !e.verified(ctx, c, q.PolicyUntil) {
		return "unavailable", false
	}
	if !ok {
		return "unavailable", true
	}
	r.Logs = append(r.Logs, records...)
	r.Cursors[c.ID] = next
	return "eligible", true
}

func parseFrames(body io.Reader, id installedContainer, cursor LogCursor, now time.Time, limit int) ([]telemetry.Record, LogCursor, bool) {
	var records []telemetry.Record
	var pos LogCursor
	next := cursor
	var header [8]byte
	buf := make([]byte, 64<<10)
	for consumed := 0; ; {
		if len(records) >= limit || consumed >= telemetry.MaxDecoded {
			return records, next, next != cursor
		}
		_, err := io.ReadFull(body, header[:])
		if err == io.EOF {
			break
		}
		if err != nil || (header[0] != 1 && header[0] != 2) || header[1] != 0 || header[2] != 0 || header[3] != 0 {
			return nil, cursor, false
		}
		size := int(binary.BigEndian.Uint32(header[4:]))
		if size <= 0 || size > len(buf) {
			return nil, cursor, false
		}
		frame := buf[:size]
		if _, err := io.ReadFull(body, frame); err != nil {
			return nil, cursor, false
		}
		stamp, line, found := bytes.Cut(frame, []byte(" "))
		at, err := time.Parse(time.RFC3339Nano, string(stamp))
		if !found || err != nil {
			return nil, cursor, false
		}
		if header[0] == 2 {
			consumed += len(header) + size
			continue
		}
		if at.Before(pos.At) {
			return nil, cursor, false
		}
		if at.After(now) {
			break
		}
		if !at.Equal(pos.At) {
			pos = LogCursor{At: at.UTC()}
		}
		pos.Offset++
		if at.Before(cursor.At) || at.Equal(cursor.At) && pos.Offset <= cursor.Offset {
			continue
		}
		consumed += len(header) + size
		next = pos
		if len(line) > 16<<10 || !bytes.HasSuffix(line, []byte("\n")) {
			continue
		}
		if record, ok := parseRecord(line, id, pos, now); ok {
			records = append(records, record)
		}
	}
	if next.At.Before(now) {
		next = LogCursor{At: now}
	}
	return records, next, true
}

func parseRecord(line []byte, id installedContainer, pos LogCursor, now time.Time) (telemetry.Record, bool) {
	var row struct {
		At        time.Time `json:"time"`
		Message   string    `json:"msg"`
		Level     string    `json:"level"`
		Service   string    `json:"service"`
		RequestID string    `json:"request_id"`
		Method    string    `json:"method"`
		Status    *uint64   `json:"status"`
		Duration  *uint64   `json:"duration"`
		Path      string    `json:"path"`
	}
	if jsonv2.Unmarshal(line, &row) != nil || row.Service != id.Service || row.At.Before(now.Add(-telemetry.LogRetention)) || row.At.After(now.Add(time.Minute)) {
		return telemetry.Record{}, false
	}
	if row.Service == "monitor" && strings.HasPrefix(row.Path, "/v1/collector/") {
		return telemetry.Record{}, false
	}
	key := fmt.Sprintf("%s:%d:%d", id.Instance, pos.At.UnixNano(), pos.Offset)
	r := telemetry.Record{ID: fmt.Sprintf("%x", sha256.Sum256([]byte(key))), Service: row.Service, Level: row.Level, Message: row.Message,
		RequestID: row.RequestID, At: row.At, Fields: map[string]string{"method": row.Method}}
	if row.Status != nil {
		r.Fields["status"] = strconv.FormatUint(*row.Status, 10)
	}
	if row.Duration != nil {
		r.Fields["duration"] = strconv.FormatUint(*row.Duration, 10)
	}
	return telemetry.SafeRecord(r)
}
