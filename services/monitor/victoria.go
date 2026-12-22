package monitor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ITG-Labs/sylph/pkg/telemetry"
)

var (
	errStorage = errors.New("telemetry storage unavailable")
	errBusy    = errors.New("storage busy")
)

type Victoria struct {
	reg     *Registry
	metrics *victoriaStore
	logs    *victoriaStore
}

type victoriaStore struct {
	base, prefix string
	client       *http.Client
	reads        chan struct{}
	writes       chan struct{}
}

func NewVictoria(reg *Registry, metricsURL, logsURL string) (*Victoria, error) {
	if reg == nil {
		return nil, errors.New("missing registry")
	}
	newStore := func(base, prefix string) (*victoriaStore, error) {
		u, err := url.Parse(base)
		if err != nil || u.Hostname() == "" || u.Scheme != "http" && u.Scheme != "https" ||
			u.User != nil || u.Path != "" && u.Path != "/" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
			return nil, errors.New("invalid storage origin")
		}
		client := &http.Client{
			Transport:     &http.Transport{IdleConnTimeout: time.Minute, MaxIdleConnsPerHost: 8},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
		return &victoriaStore{base: u.Scheme + "://" + u.Host, prefix: prefix, client: client,
			reads: make(chan struct{}, 4), writes: make(chan struct{}, 8)}, nil
	}
	vm, err := newStore(metricsURL, "vm")
	if err != nil {
		return nil, err
	}
	vl, err := newStore(logsURL, "vl")
	if err != nil {
		return nil, err
	}
	return &Victoria{reg: reg, metrics: vm, logs: vl}, nil
}

func startStorage(ctx context.Context, slots chan struct{}) (context.Context, func(), error) {
	select {
	case slots <- struct{}{}:
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		return ctx, func() {
			cancel()
			<-slots
		}, nil
	default:
		return nil, nil, errBusy
	}
}

func (s *victoriaStore) request(ctx context.Context, path string, body io.Reader, status int) (io.ReadCloser, error) {
	method := http.MethodGet
	contentType := "application/x-ndjson"
	if body == nil && len(path) > 4096 {
		var form string
		path, form, _ = strings.Cut(path, "?")
		body, contentType = strings.NewReader(form), "application/x-www-form-urlencoded"
	}
	if body != nil {
		method = http.MethodPost
	}
	req, err := http.NewRequestWithContext(ctx, method, s.base+path, body)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != status {
		resp.Body.Close()
		return nil, errStorage
	}
	return resp.Body, nil
}

func (s *victoriaStore) get(ctx context.Context, path string, limit int64) ([]byte, error) {
	body, err := s.request(ctx, path, nil, http.StatusOK)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, errStorage
	}
	return data, nil
}

type StorageHealth struct {
	FreeBytes    uint64 `json:"free_bytes"`
	ReserveBytes uint64 `json:"reserve_bytes"`
	ReadOnly     bool   `json:"read_only"`
	Rejected     uint64 `json:"rejected"`
	Inserted     uint64 `json:"inserted"`
}

func (v *Victoria) Health(ctx context.Context, stream string) (StorageHealth, error) {
	store := v.metrics
	switch stream {
	case "logs":
		store = v.logs
	case "metrics":
	default:
		return StorageHealth{}, errStorage
	}
	ctx, done, err := startStorage(ctx, store.reads)
	if err != nil {
		return StorageHealth{}, err
	}
	defer done()
	return store.health(ctx)
}

func (s *victoriaStore) health(ctx context.Context) (StorageHealth, error) {
	data, err := s.get(ctx, "/metrics", 4<<20)
	if err != nil {
		return StorageHealth{}, err
	}
	h := StorageHealth{ReserveBytes: 100_000_000}
	var disk, mode, drops, invalid, inserted bool
	for line := range strings.SplitSeq(string(data), "\n") {
		if !strings.HasPrefix(line, s.prefix+"_") {
			continue
		}
		at := strings.LastIndexByte(line, ' ')
		if at < 0 {
			continue
		}
		key := line[:at]
		name, _, _ := strings.Cut(key, "{")
		value, err := strconv.ParseUint(line[at+1:], 10, 64)
		switch {
		case name == "vm_free_disk_space_limit_bytes":
			h.ReserveBytes = max(h.ReserveBytes, value)
		case name == s.prefix+"_free_disk_space_bytes":
			disk, h.FreeBytes = true, value
		case name == s.prefix+"_storage_is_read_only":
			mode, h.ReadOnly = true, value != 0
		case name == "vm_rows_ignored_total", name == "vl_rows_dropped_total":
			drops = true
			h.Rejected += value
		case key == `vm_rows_invalid_total{type="vmimport"}`, key == `vl_http_errors_total{path="/insert/jsonline"}`:
			invalid = true
			h.Rejected += value
		case key == `vm_rows_inserted_total{type="vmimport"}`, key == `vl_rows_ingested_total{type="jsonline"}`:
			inserted, h.Inserted = true, value
		default:
			continue
		}
		if err != nil {
			return h, errStorage
		}
	}
	if !disk || !mode || !drops || !invalid || s.prefix == "vm" && !inserted || h.ReadOnly || h.FreeBytes < h.ReserveBytes {
		return h, errStorage
	}
	return h, nil
}

func writeRead[T any](ctx context.Context, s *victoriaStore, read func(context.Context) (T, error)) (T, error) {
	select {
	case s.reads <- struct{}{}:
		defer func() { <-s.reads }()
		return read(ctx)
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

func insertRows[T metricRow | logRow](ctx context.Context, s *victoriaStore, rows []T, confirm func(context.Context, []T) (bool, error)) error {
	ctx, cancel := context.WithTimeout(ctx, 7*time.Second)
	defer cancel()
	ctx, done, err := startStorage(ctx, s.writes)
	if err != nil {
		return err
	}
	defer done()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for _, row := range rows {
		if err := enc.Encode(row); err != nil {
			return err
		}
	}
	before, err := writeRead(ctx, s, s.health)
	if err != nil {
		return err
	}
	path, status := "/api/v1/import", http.StatusNoContent
	if s.prefix == "vl" {
		path, status = "/insert/jsonline?_stream_fields=host_id,service", http.StatusOK
	}
	body, err := s.request(ctx, path, &buf, status)
	if err != nil {
		return err
	}
	n, err := io.Copy(io.Discard, io.LimitReader(body, 1))
	body.Close()
	if err != nil || n != 0 {
		return errStorage
	}
	const metricsCacheTTL = time.Second
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(metricsCacheTTL + 50*time.Millisecond):
	}
	after, err := writeRead(ctx, s, s.health)
	if err != nil {
		return err
	}
	if before.Rejected != after.Rejected || after.Inserted < before.Inserted+uint64(len(rows)) {
		return errStorage
	}
	for {
		ok, err := writeRead(ctx, s, func(ctx context.Context) (bool, error) { return confirm(ctx, rows) })
		if err != nil {
			return err
		}
		if ok {
			return ctx.Err()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
}

type metricRow struct {
	Metric     map[string]string `json:"metric"`
	Values     [1]float64        `json:"values"`
	Timestamps [1]int64          `json:"timestamps"`
}

func newMetric(labels map[string]string, at time.Time, value float64) metricRow {
	return metricRow{labels, [1]float64{value}, [1]int64{at.UnixMilli()}}
}

func lookupSlot() string {
	return strconv.FormatInt((time.Now().UnixMilli()/250)%64, 10)
}

type sampleKey struct {
	labels string
	at     int64
	value  float64
}

func metricMatches(rows []metricRow) []string {
	groups := make(map[string][]string)
	slot := lookupSlot()
	for _, row := range rows {
		m := row.Metric
		var selector strings.Builder
		selector.WriteString(m["__name__"])
		selector.WriteString(`{_read_slot!="` + slot + `"`)
		dimension := "container"
		if m["container"] == "" && m["device"] != "" {
			dimension = "device"
		}
		for _, k := range []string{"host_id", "probe_id", "container", "device", "state", "health", "source", "status", "renewal"} {
			if k != dimension && (m[k] != "" || strings.HasPrefix(m["__name__"], "event_") && k != "probe_id") {
				selector.WriteString("," + k + "=" + strconv.Quote(m[k]))
			}
		}
		selector.WriteString("," + dimension + "=~")
		prefix := selector.String()
		groups[prefix] = append(groups[prefix], regexp.QuoteMeta(m[dimension]))
	}
	var matches []string
	for prefix, names := range groups {
		slices.Sort(names)
		for chunk := range slices.Chunk(slices.Compact(names), 64) {
			matches = append(matches, prefix+strconv.Quote(strings.Join(chunk, "|"))+"}")
		}
	}
	return matches
}

func matchExport(data []byte, want map[sampleKey]int, fractional map[sampleKey]float64) error {
	for line := range bytes.Lines(data) {
		var raw struct {
			Metric     map[string]string `json:"metric"`
			Values     []float64         `json:"values"`
			Timestamps []int64           `json:"timestamps"`
		}
		if json.Unmarshal(line, &raw) != nil || len(raw.Values) != len(raw.Timestamps) {
			return errStorage
		}
		labels, _ := json.Marshal(raw.Metric)
		for i, t := range raw.Timestamps {
			k := sampleKey{labels: string(labels), at: t}
			got := raw.Values[i]
			if value, ok := fractional[k]; ok && math.Abs(got-value) <= value*1e-11 {
				got = value
			}
			k.value = got
			switch want[k] {
			case 0:
			case 1:
				delete(want, k)
			default:
				want[k]--
			}
		}
	}
	return nil
}

func (s *victoriaStore) confirmMetrics(ctx context.Context, rows []metricRow) (bool, error) {
	windows := make(map[int64][]metricRow)
	for _, row := range rows {
		second := row.Timestamps[0] / 1000
		windows[second] = append(windows[second], row)
	}
	for _, group := range windows {
		from, to := group[0].Timestamps[0], group[0].Timestamps[0]
		want := make(map[sampleKey]int, len(group))
		fractional := make(map[sampleKey]float64)
		for _, row := range group {
			t := row.Timestamps[0]
			from, to = min(from, t), max(to, t)
			key, _ := json.Marshal(row.Metric)
			k := sampleKey{labels: string(key), at: t}
			value := row.Values[0]
			if math.Trunc(value) != value {
				fractional[k] = value
			}
			k.value = value
			want[k]++
		}
		matches := metricMatches(group)
		for len(matches) > 0 {
			n, size := 0, 0
			for n < len(matches) && n < 64 && (n == 0 || size+len(matches[n]) <= 16<<10) {
				size += len(matches[n])
				n++
			}
			params := url.Values{"match[]": matches[:n], "start": {time.UnixMilli(from).UTC().Format(time.RFC3339Nano)}, "end": {time.UnixMilli(to).UTC().Format(time.RFC3339Nano)}}
			data, err := s.get(ctx, "/api/v1/export?"+params.Encode(), 8<<20)
			if err != nil {
				return false, err
			}
			if err := matchExport(data, want, fractional); err != nil {
				return false, err
			}
			matches = matches[n:]
		}
		if len(want) != 0 {
			return false, nil
		}
	}
	return true, nil
}

type logRow struct {
	At        time.Time `json:"_time"`
	HostID    string    `json:"host_id"`
	Key       string    `json:"sort_key"`
	ID        string    `json:"id"`
	Service   string    `json:"service"`
	Level     string    `json:"level"`
	Message   string    `json:"_msg"`
	RequestID string    `json:"request_id,omitempty"`
	Method    string    `json:"method,omitempty"`
	Status    string    `json:"status,omitempty"`
	Duration  string    `json:"duration,omitempty"`
}

func (v *Victoria) confirmLogs(ctx context.Context, rows []logRow) (bool, error) {
	host := rows[0].HostID
	if err := v.authorizeLogs(ctx, host); err != nil {
		return false, err
	}
	want := make(map[logRow]bool, len(rows))
	ids := make([]string, 0, len(rows))
	from, to := rows[0].At, rows[0].At
	for _, r := range rows {
		if r.At.Before(from) {
			from = r.At
		}
		if r.At.After(to) {
			to = r.At
		}
		want[r] = true
		ids = append(ids, strconv.Quote(r.ID))
	}
	query := `host_id:=` + strconv.Quote(host) + ` id:in(` + strings.Join(ids, ",") + `) | uniq by (_time,host_id,id,sort_key,_msg,service,level,request_id,method,status,duration) | limit 501`
	params := url.Values{"query": {query}, "start": {from.Format(time.RFC3339Nano)}, "end": {to.Add(time.Nanosecond).Format(time.RFC3339Nano)}}
	data, err := v.logs.get(ctx, "/select/logsql/query?"+params.Encode(), 1<<20)
	if err != nil {
		return false, err
	}
	for line := range bytes.Lines(data) {
		var row logRow
		if json.Unmarshal(line, &row) != nil {
			return false, errStorage
		}
		row.At = row.At.UTC()
		delete(want, row)
	}
	return len(want) == 0, v.authorizeLogs(ctx, host)
}

func (v *Victoria) Write(ctx context.Context, id Identity, b telemetry.Batch) error {
	if !validUUID(id.HostID) || id.Generation != b.Generation || telemetry.Validate(b, v.reg.now()) != nil {
		return errInvalidData
	}
	if b.Stream == "logs" {
		rows := make([]logRow, 0, len(b.Logs))
		for _, r := range b.Logs {
			row := logRow{r.At.UTC(), id.HostID, logKey(r.At, r.ID), r.ID, r.Service, r.Level,
				r.Message, r.RequestID, r.Fields["method"], r.Fields["status"], r.Fields["duration"]}
			rows = append(rows, row)
		}
		return insertRows(ctx, v.logs, rows, v.confirmLogs)
	}
	rows := make([]metricRow, 0, len(b.Samples)+4*len(b.Events))
	for _, sample := range b.Samples {
		labels := map[string]string{"__name__": sample.Metric, "host_id": id.HostID}
		if sample.Container != "" {
			labels["container"] = sample.Container
		}
		if sample.Device != "" {
			labels["device"] = sample.Device
		}
		rows = append(rows, newMetric(labels, b.At, sample.Value))
	}
	for _, e := range b.Events {
		labels := map[string]string{"__name__": "event_" + e.Kind, "host_id": id.HostID}
		if e.Container != "" {
			labels["container"] = e.Container
		}
		for _, key := range []string{"state", "health", "source", "status", "device", "renewal"} {
			if val := e.Fields[key]; val != "" {
				labels[key] = val
			}
		}
		digest := sha256.Sum256([]byte(e.ID))
		primary := binary.BigEndian.Uint64(digest[24:]) >> 11
		rows = append(rows, newMetric(labels, e.At, float64(primary)))
		identity := maps.Clone(labels)
		identity["__name__"] += "_identity"
		for part := range 3 {
			value := uint64(part)<<48 | binary.BigEndian.Uint64(digest[part*8:])>>16
			rows = append(rows, newMetric(identity, e.At, float64(value)))
		}
	}
	return insertRows(ctx, v.metrics, rows, v.metrics.confirmMetrics)
}
