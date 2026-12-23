package monitor

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ITG-Labs/sylph/pkg/telemetry"
	"github.com/google/uuid"
)

type RangeQuery struct {
	HostID    string    `json:"host_id"`
	Container string    `json:"container"`
	Metric    string    `json:"metric"`
	From      time.Time `json:"from"`
	To        time.Time `json:"to"`
}

type Series struct {
	Label  string  `json:"label"`
	Points []Point `json:"points"`
}

type Point struct {
	At  time.Time `json:"at"`
	Min *float64  `json:"min"`
	Avg *float64  `json:"avg"`
	Max *float64  `json:"max"`
}

type LogQuery struct {
	HostID    string    `json:"host_id"`
	Service   string    `json:"service"`
	Level     string    `json:"level"`
	Text      string    `json:"text"`
	RequestID string    `json:"request_id"`
	Cursor    string    `json:"cursor"`
	From      time.Time `json:"from"`
	To        time.Time `json:"to"`
}

type LogPage struct {
	Items      []telemetry.Record `json:"items"`
	NextCursor string             `json:"next_cursor"`
}

var (
	labelName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	recordID  = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

func validUUID(id string) bool {
	u, err := uuid.Parse(id)
	return err == nil && u.String() == id
}

func validWindow(from, to time.Time, span time.Duration) bool {
	return from.Unix() >= 1_000_000_000 && to.Unix() < 9_000_000_000 && to.After(from) && to.Sub(from) <= span
}

type rangeResponse struct {
	Status  string `json:"status"`
	Partial bool   `json:"isPartial"`
	Data    struct {
		ResultType string `json:"resultType"`
		Result     []struct {
			Metric map[string]string `json:"metric"`
			Values [][]json.Number   `json:"values"`
		} `json:"result"`
	} `json:"data"`
}

func (v *Victoria) Range(ctx context.Context, q RangeQuery) ([]Series, error) {
	items, _, err := v.RangePage(ctx, q, "")
	return items, err
}

const seriesPageSize = 64

func (v *Victoria) RangePage(ctx context.Context, q RangeQuery, cursor string) ([]Series, string, error) {
	if !validUUID(q.HostID) || !telemetry.ValidMetric(q.Metric) || q.Container != "" && !labelName.MatchString(q.Container) ||
		!validWindow(q.From, q.To, 30*24*time.Hour) {
		return nil, "", errInvalidData
	}
	ctx, done, err := startStorage(ctx, v.metrics.reads)
	if err != nil {
		return nil, "", err
	}
	defer done()
	from, end := q.From.Add(time.Millisecond-time.Nanosecond).UnixMilli(), q.To.Add(time.Millisecond-time.Nanosecond).UnixMilli()
	if end <= from {
		return nil, "", errInvalidData
	}
	selector, next, err := v.pageSelector(ctx, q, from, end, cursor)
	if err != nil {
		return nil, "", err
	}
	if selector == "" {
		return []Series{}, "", nil
	}
	step := max(int64(10_000), (end-from+719)/720)
	count := int((end - from + step - 1) / step)
	series := make(map[string][]Point)
	for start := from; start < end; {
		width := min(step, end-start)
		stop := start + (end-start)/width*width
		if err := v.readWindow(ctx, q, selector, start+width-1, stop-1, width, from, step, count, series); err != nil {
			return nil, "", err
		}
		start = stop
	}
	out := make([]Series, 0, len(series))
	for label, points := range series {
		out = append(out, Series{label, points})
	}
	slices.SortFunc(out, func(a, b Series) int { return strings.Compare(a.Label, b.Label) })
	return out, next, nil
}

func (v *Victoria) pageSelector(ctx context.Context, q RangeQuery, from, end int64, cursor string) (string, string, error) {
	selector := fmt.Sprintf(`%s{host_id=%q,_read_slot!=%q`, q.Metric, q.HostID, lookupSlot())
	dimension := ""
	if q.Container != "" {
		selector += fmt.Sprintf(`,container=%q`, q.Container)
	} else if strings.HasPrefix(q.Metric, "container_") {
		dimension = "container"
	} else if strings.HasPrefix(q.Metric, "disk_") || strings.HasPrefix(q.Metric, "net_") {
		dimension = "device"
	}
	offset := 0
	if cursor != "" {
		n, err := strconv.ParseUint(cursor, 10, 31)
		if err != nil || n == 0 || n%seriesPageSize != 0 || dimension == "" || strconv.FormatUint(n, 10) != cursor {
			return "", "", errInvalidData
		}
		offset = int(n)
	}
	if dimension == "" {
		return selector + "}", "", nil
	}
	query := fmt.Sprintf(`limit_offset(%d,%d,sort_by_label(count_over_time(%s}[%dms]),%q))`, seriesPageSize+1, offset, selector, end-from, dimension)
	page, err := v.matrix(ctx, query, end-1, end-1, 61_000)
	if err != nil {
		return "", "", err
	}
	var names []string
	next := ""
	for _, r := range page.Data.Result {
		name := r.Metric[dimension]
		if r.Metric["host_id"] != q.HostID || !labelName.MatchString(name) {
			return "", "", errStorage
		}
		if len(names) == seriesPageSize {
			next = strconv.Itoa(offset + seriesPageSize)
			break
		}
		names = append(names, regexp.QuoteMeta(name))
	}
	if len(names) == 0 {
		return "", "", nil
	}
	return fmt.Sprintf(`%s,%s=~%q}`, selector, dimension, strings.Join(names, "|")), next, nil
}

func (v *Victoria) matrix(ctx context.Context, query string, start, end, width int64) (rangeResponse, error) {
	params := url.Values{"query": {query}, "start": {time.UnixMilli(start).UTC().Format(time.RFC3339Nano)},
		"end": {time.UnixMilli(end).UTC().Format(time.RFC3339Nano)}, "step": {fmt.Sprintf("%dms", width)}, "nocache": {"1"}, "deny_partial_response": {"1"}, "latency_offset": {"1ms"}}
	data, err := v.metrics.get(ctx, "/api/v1/query_range?"+params.Encode(), 8<<20)
	if err != nil {
		return rangeResponse{}, err
	}
	var resp rangeResponse
	if json.Unmarshal(data, &resp) != nil || resp.Status != "success" || resp.Partial || resp.Data.ResultType != "matrix" || resp.Data.Result == nil || len(resp.Data.Result) > seriesPageSize*3 {
		return rangeResponse{}, errStorage
	}
	return resp, nil
}

func (v *Victoria) readWindow(ctx context.Context, q RangeQuery, selector string, start, end, width, from, step int64, count int, series map[string][]Point) error {
	query := fmt.Sprintf(`aggr_over_time(("min_over_time","avg_over_time","max_over_time"),%s[%dms])`, selector, width)
	stride := width
	if start == end {
		stride = max(stride, 61_000)
	}
	resp, err := v.matrix(ctx, query, start, end, stride)
	if err != nil {
		return err
	}
	for _, row := range resp.Data.Result {
		m := row.Metric
		if m["host_id"] != q.HostID || q.Container != "" && m["container"] != q.Container || len(row.Values) > count {
			return errStorage
		}
		label := m["container"]
		if label == "" {
			label = m["device"]
		}
		if label == "" {
			label = q.HostID
		}
		if !labelName.MatchString(label) {
			return errStorage
		}
		points := series[label]
		if points == nil {
			if len(series) >= seriesPageSize {
				return errStorage
			}
			points = make([]Point, count)
			for i := range points {
				points[i].At = time.UnixMilli(from + step*int64(i)).UTC()
			}
			series[label] = points
		}
		for _, value := range row.Values {
			if len(value) != 2 {
				return errStorage
			}
			ts, err := value[0].Float64()
			at := int64(math.Round(ts * 1e3))
			if err != nil || at < start || at > end || (at-start)%width != 0 {
				return errStorage
			}
			num, err := value[1].Float64()
			if err != nil || math.IsNaN(num) || math.IsInf(num, 0) {
				return errStorage
			}
			p := &points[(at-from)/step]
			switch m["rollup"] {
			case "min_over_time":
				p.Min = &num
			case "avg_over_time":
				p.Avg = &num
			case "max_over_time":
				p.Max = &num
			default:
				return errStorage
			}
		}
	}
	return nil
}

const (
	pageSize    = 200
	exportBytes = 10 << 20
	exportRows  = 80_000
)

func logKey(at time.Time, id string) string {
	return strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r - '0' + 'a'
		}
		if r >= 'a' && r <= 'f' {
			return r - 'a' + 'k'
		}
		return r
	}, strconv.FormatInt(at.UnixNano(), 10)+":"+id)
}

func (q LogQuery) filter(limit int) (string, string, error) {
	if !validUUID(q.HostID) || !validWindow(q.From, q.To, telemetry.LogRetention) ||
		q.Service != "" && !telemetry.ValidService(q.Service) || q.Level != "" && q.Level != "INFO" && q.Level != "WARN" && q.Level != "ERROR" ||
		q.RequestID != "" && !validUUID(q.RequestID) || len(q.Text) > 256 || !utf8.ValidString(q.Text) {
		return "", "", errInvalidData
	}
	query := fmt.Sprintf(`host_id:=%q`, q.HostID)
	for _, field := range []struct{ name, value string }{{"service", q.Service}, {"level", q.Level}, {"request_id", q.RequestID}} {
		if field.value != "" {
			query += fmt.Sprintf(` %s:=%q`, field.name, field.value)
		}
	}
	if q.Text != "" {
		query += fmt.Sprintf(` _msg:~%q`, regexp.QuoteMeta(q.Text))
	}
	var before string
	if q.Cursor != "" {
		ts, id, ok := strings.Cut(q.Cursor, ":")
		n, err := strconv.ParseInt(ts, 10, 64)
		at := time.Unix(0, n)
		if !ok || err != nil || len(ts) != 19 || at.Before(q.From) || !at.Before(q.To) || !validUUID(id) && !recordID.MatchString(id) {
			return "", "", errInvalidData
		}
		before = logKey(at, id)
		query += fmt.Sprintf(` sort_key:string_range("", %q)`, before)
	}
	query += fmt.Sprintf(` | sort by (sort_key desc) limit %d`, limit+1)
	params := url.Values{"query": {query}, "start": {q.From.UTC().Format(time.RFC3339Nano)}, "end": {q.To.UTC().Format(time.RFC3339Nano)}}
	return "/select/logsql/query?" + params.Encode(), before, nil
}

func (v *Victoria) authorizeLogs(ctx context.Context, host string) error {
	if err := v.reg.Ready(ctx); err != nil {
		return errStorage
	}
	var allowed bool
	err := v.reg.db.QueryRowContext(ctx, "SELECT logs_allowed FROM hosts WHERE id=?", host).Scan(&allowed)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !allowed {
		return errInactive
	}
	return err
}

func (row logRow) record(q LogQuery) (telemetry.Record, error) {
	if row.HostID != q.HostID || row.At.Before(q.From) || !row.At.Before(q.To) ||
		q.Service != "" && q.Service != row.Service || q.Level != "" && q.Level != row.Level ||
		q.RequestID != "" && q.RequestID != row.RequestID || !strings.Contains(row.Message, q.Text) {
		return telemetry.Record{}, errStorage
	}
	r, ok := telemetry.SafeRecord(telemetry.Record{ID: row.ID, At: row.At, Service: row.Service, Level: row.Level, Message: row.Message,
		RequestID: row.RequestID, Fields: map[string]string{"method": row.Method, "status": row.Status, "duration": row.Duration}})
	if !ok {
		return telemetry.Record{}, errStorage
	}
	return r, nil
}

func (v *Victoria) readLogs(ctx context.Context, q LogQuery, limit int, add func(telemetry.Record) bool) (bool, error) {
	path, before, err := q.filter(limit)
	if err != nil {
		return false, err
	}
	ctx, done, err := startStorage(ctx, v.logs.reads)
	if err != nil {
		return false, err
	}
	defer done()
	if err := v.authorizeLogs(ctx, q.HostID); err != nil {
		return false, err
	}
	body, err := v.logs.request(ctx, path, nil, http.StatusOK)
	if err != nil {
		return false, err
	}
	defer body.Close()
	scan := bufio.NewScanner(body)
	scan.Buffer(nil, 4096)
	var prev string
	more := false
	for i := 0; scan.Scan(); i++ {
		if i >= limit {
			more = true
			break
		}
		var row logRow
		if json.Unmarshal(scan.Bytes(), &row) != nil {
			return false, errStorage
		}
		r, err := row.record(q)
		if err != nil {
			return false, err
		}
		key := logKey(r.At, r.ID)
		if before != "" && key >= before || prev != "" && key > prev {
			return false, errStorage
		}
		if key == prev {
			continue
		}
		prev = key
		if !add(r) {
			more = true
			break
		}
	}
	if scan.Err() != nil {
		return false, errStorage
	}
	return more, v.authorizeLogs(ctx, q.HostID)
}

func (v *Victoria) Logs(ctx context.Context, q LogQuery) (LogPage, error) {
	page := LogPage{Items: make([]telemetry.Record, 0)}
	more, err := v.readLogs(ctx, q, pageSize, func(r telemetry.Record) bool {
		page.Items = append(page.Items, r)
		return true
	})
	if err != nil {
		return LogPage{}, err
	}
	if more {
		last := page.Items[len(page.Items)-1]
		page.NextCursor = strconv.FormatInt(last.At.UnixNano(), 10) + ":" + last.ID
	}
	return page, nil
}

func (v *Victoria) export(ctx context.Context, q LogQuery) ([]byte, bool, error) {
	var buf bytes.Buffer
	more, err := v.readLogs(ctx, q, exportRows, func(r telemetry.Record) bool {
		line, err := json.Marshal(r)
		if err != nil || buf.Len()+len(line)+1 > exportBytes {
			return false
		}
		buf.Write(line)
		buf.WriteByte('\n')
		return true
	})
	if err != nil {
		return nil, false, err
	}
	return buf.Bytes(), more, nil
}

func (api *API) serveHistory(w http.ResponseWriter, r *http.Request) {
	if api.history == nil {
		writeAPIError(w, 503, "")
		return
	}
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(r.URL.RawQuery) > 4096 || r.ContentLength != 0 {
		writeAPIError(w, 400, "")
		return
	}
	for k, vs := range values {
		if len(vs) != 1 {
			writeAPIError(w, 400, k)
			return
		}
		switch k {
		case "host_id", "from", "to", "cursor":
		case "metric", "container":
			if r.URL.Path != "/v1/admin/series" {
				writeAPIError(w, 400, k)
				return
			}
		case "service", "level", "text", "request_id":
			if r.URL.Path == "/v1/admin/series" {
				writeAPIError(w, 400, k)
				return
			}
		default:
			writeAPIError(w, 400, "")
			return
		}
	}
	from, e1 := time.Parse(time.RFC3339Nano, values.Get("from"))
	to, e2 := time.Parse(time.RFC3339Nano, values.Get("to"))
	if e1 != nil || e2 != nil {
		writeAPIError(w, 400, "")
		return
	}
	ctx, host := r.Context(), values.Get("host_id")
	result := map[string]any{"next_cursor": "", "observed_at": api.reg.now().UTC(), "stale": false}
	if r.URL.Path == "/v1/admin/series" {
		result["items"], result["next_cursor"], err = api.history.RangePage(ctx, RangeQuery{host, values.Get("container"), values.Get("metric"), from, to}, values.Get("cursor"))
		if api.offline.Load() || api.reg.Ready(ctx) != nil {
			result["stale"], result["registry_unavailable"] = true, true
		}
	} else {
		q := LogQuery{host, values.Get("service"), values.Get("level"), values.Get("text"), values.Get("request_id"), values.Get("cursor"), from, to}
		if r.URL.Path == "/v1/admin/logs/export" {
			actor := r.Header.Get("X-Sylph-Actor")
			if api.admin == nil && len(r.Header.Values("X-Sylph-Actor")) == 0 {
				actor = "panel"
			} else if !validText(actor, 64) || len(r.Header.Values("X-Sylph-Actor")) != 1 {
				writeAPIError(w, 400, "")
				return
			}
			if !api.adminLimits.allow(api.reg.now, "exports", 10) || !api.exporting.CompareAndSwap(false, true) {
				writeAPIError(w, 429, "")
				return
			}
			defer api.exporting.Store(false)
			var data []byte
			var more bool
			data, more, err = api.history.export(ctx, q)
			if validUUID(host) {
				if auditErr := api.reg.transition(ctx, actor, "logs_export", &host, func(tx *sql.Tx, _ time.Time) error {
					if err != nil {
						return errInvalidData
					}
					var allowed bool
					if e := tx.QueryRowContext(ctx, `SELECT logs_allowed FROM hosts WHERE id=?`, host).Scan(&allowed); e != nil {
						return e
					}
					if !allowed {
						return errInactive
					}
					return nil
				}); auditErr != nil && (err == nil || !errors.Is(auditErr, errInvalidData)) {
					err = auditErr
				}
			}
			if err == nil {
				w.Header().Set("Content-Type", "application/x-ndjson")
				w.Header().Set("Content-Disposition", `attachment; filename="logs.jsonl"`)
				w.Header().Set("X-Sylph-Truncated", strconv.FormatBool(more))
				_, _ = w.Write(data)
				return
			}
		} else {
			var page LogPage
			page, err = api.history.Logs(ctx, q)
			result["items"], result["next_cursor"] = page.Items, page.NextCursor
		}
	}
	switch {
	case errors.Is(err, errInvalidData):
		writeAPIError(w, 400, "")
	case errors.Is(err, errInactive):
		writeAPIError(w, 403, "host_id")
	case errors.Is(err, errBusy):
		writeAPIError(w, 429, "")
	case err != nil:
		writeAPIError(w, 503, "")
	default:
		writeEnrollmentJSON(w, 200, result)
	}
}
