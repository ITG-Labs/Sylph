package monitor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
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
			reads: make(chan struct{}, 4), writes: make(chan struct{}, 4)}, nil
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
	if body != nil {
		method = http.MethodPost
	}
	req, err := http.NewRequestWithContext(ctx, method, s.base+path, body)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/x-ndjson")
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

func (s *victoriaStore) insert(ctx context.Context, encode func(*json.Encoder) error, rows int) error {
	ctx, done, err := startStorage(ctx, s.writes)
	if err != nil {
		return err
	}
	defer done()
	var buf bytes.Buffer
	if err := encode(json.NewEncoder(&buf)); err != nil {
		return err
	}
	before, err := s.health(ctx)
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
	after, err := s.health(ctx)
	if err != nil {
		return err
	}
	if before.Rejected != after.Rejected || after.Inserted < before.Inserted+uint64(rows) {
		return errStorage
	}
	return ctx.Err()
}

type metricRow struct {
	Metric     map[string]string `json:"metric"`
	Values     [1]float64        `json:"values"`
	Timestamps [1]int64          `json:"timestamps"`
}

func encodeMetric(enc *json.Encoder, labels map[string]string, at time.Time, value float64) error {
	return enc.Encode(metricRow{labels, [1]float64{value}, [1]int64{at.UnixMilli()}})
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

func (v *Victoria) Write(ctx context.Context, id Identity, b telemetry.Batch) error {
	if !validUUID(id.HostID) || id.Generation != b.Generation || telemetry.Validate(b, v.reg.now()) != nil {
		return errInvalidData
	}
	if b.Stream == "logs" {
		return v.logs.insert(ctx, func(enc *json.Encoder) error {
			for _, r := range b.Logs {
				row := logRow{r.At.UTC(), id.HostID, logKey(r.At, r.ID), r.ID, r.Service, r.Level,
					r.Message, r.RequestID, r.Fields["method"], r.Fields["status"], r.Fields["duration"]}
				if err := enc.Encode(row); err != nil {
					return err
				}
			}
			return nil
		}, len(b.Logs))
	}
	return v.metrics.insert(ctx, func(enc *json.Encoder) error {
		for _, sample := range b.Samples {
			labels := map[string]string{"__name__": sample.Metric, "host_id": id.HostID}
			if sample.Container != "" {
				labels["container"] = sample.Container
			}
			if sample.Device != "" {
				labels["device"] = sample.Device
			}
			if err := encodeMetric(enc, labels, b.At, sample.Value); err != nil {
				return err
			}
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
			if err := encodeMetric(enc, labels, e.At, 1); err != nil {
				return err
			}
		}
		return nil
	}, len(b.Samples)+len(b.Events))
}
