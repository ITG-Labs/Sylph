package monitor

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ITG-Labs/sylph/pkg/telemetry"
)

type Sink interface {
	Write(context.Context, Identity, telemetry.Batch) error
}

func (api *API) SetSink(sink Sink) {
	api.sink = sink
	api.history = nil
	if v, ok := sink.(*Victoria); ok && v != nil && v.reg == api.reg {
		api.history = v
	}
}

type ingestLimits struct {
	rate    enrollmentLimits
	mu      sync.Mutex
	active  map[string]int
	total   int
	writing map[string]inFlight
}

type inFlight struct {
	generation uint64
	id         string
	digest     [sha256.Size]byte
}

func (l *ingestLimits) enter(host string, now func() time.Time) bool {
	if !l.rate.allow(now, host, 30) {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.active == nil {
		l.active = make(map[string]int)
		l.writing = make(map[string]inFlight)
	}
	if l.active[host] >= 2 || l.total >= 8 {
		return false
	}
	l.active[host]++
	l.total++
	return true
}

func (l *ingestLimits) leave(host string) {
	l.mu.Lock()
	l.total--
	l.active[host]--
	if l.active[host] == 0 {
		delete(l.active, host)
	}
	l.mu.Unlock()
}

func (l *ingestLimits) claim(host string, key inFlight) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if current, ok := l.writing[host]; ok {
		if current.generation == key.generation && current.id == key.id && current.digest != key.digest {
			return errBatchConflict
		}
		return errInFlight
	}
	l.writing[host] = key
	return nil
}

func (l *ingestLimits) release(host string) {
	l.mu.Lock()
	delete(l.writing, host)
	l.mu.Unlock()
}

var errTooManyItems = errors.New("batch item limit exceeded")

func boundedArray[T any](limit int) *jsonv2.Unmarshalers {
	return jsonv2.UnmarshalFromFunc(func(d *jsontext.Decoder, items *[]T) error {
		if d.PeekKind() != '[' {
			return errors.New("array required")
		}
		if _, err := d.ReadToken(); err != nil {
			return err
		}
		for d.PeekKind() != ']' {
			if len(*items) >= limit {
				return errTooManyItems
			}
			var item T
			if err := jsonv2.UnmarshalDecode(d, &item); err != nil {
				return err
			}
			*items = append(*items, item)
		}
		_, err := d.ReadToken()
		return err
	})
}

var strictBatch = jsonv2.WithUnmarshalers(jsonv2.JoinUnmarshalers(
	boundedArray[telemetry.Sample](telemetry.MaxSamples),
	boundedArray[telemetry.Event](telemetry.MaxRecords),
	boundedArray[telemetry.Record](telemetry.MaxRecords),
	jsonv2.UnmarshalFunc(decodeSample),
))

func decodeSample(data []byte, sample *telemetry.Sample) error {
	var s struct {
		Metric    string   `json:"metric"`
		Device    string   `json:"device"`
		Container string   `json:"container"`
		Value     *float64 `json:"value"`
	}
	if err := jsonv2.Unmarshal(data, &s, jsonv2.RejectUnknownMembers(true)); err != nil {
		return err
	}
	if s.Value == nil {
		return errors.New("missing sample value")
	}
	*sample = telemetry.Sample{Metric: s.Metric, Device: s.Device, Container: s.Container, Value: *s.Value}
	return nil
}

func decodeBatch(r *http.Request, b *telemetry.Batch) int {
	if !strings.EqualFold(r.Header.Get("Content-Encoding"), "gzip") {
		return http.StatusUnsupportedMediaType
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, telemetry.MaxCompressed+1))
	if len(raw) > telemetry.MaxCompressed {
		return http.StatusRequestEntityTooLarge
	}
	if err != nil {
		return http.StatusBadRequest
	}
	reader := bytes.NewReader(raw)
	z, err := gzip.NewReader(reader)
	if err != nil {
		return http.StatusBadRequest
	}
	defer z.Close()
	z.Multistream(false)
	data, err := io.ReadAll(io.LimitReader(z, telemetry.MaxDecoded+1))
	if len(data) > telemetry.MaxDecoded {
		return http.StatusRequestEntityTooLarge
	}
	if err != nil || reader.Len() != 0 {
		return http.StatusBadRequest
	}
	err = jsonv2.Unmarshal(data, b, jsonv2.RejectUnknownMembers(true), strictBatch)
	if errors.Is(err, errTooManyItems) {
		return http.StatusRequestEntityTooLarge
	}
	if err != nil {
		return http.StatusBadRequest
	}
	return 0
}

func (api *API) serveIngest(w http.ResponseWriter, r *http.Request) {
	id := r.Context().Value(identityKey{}).(Identity)
	stream := strings.TrimPrefix(r.URL.Path, "/v1/collector/")
	limits := &api.reg.metrics
	if stream == "logs" {
		limits = &api.reg.logs
	}
	if !limits.enter(id.HostID, api.reg.now) {
		writeAPIError(w, http.StatusTooManyRequests, "")
		return
	}
	defer limits.leave(id.HostID)
	var b telemetry.Batch
	if code := decodeBatch(r, &b); code != 0 {
		writeAPIError(w, code, "")
		return
	}
	if b.Generation != id.Generation {
		writeAPIError(w, http.StatusForbidden, "")
		return
	}
	if b.Stream != stream || telemetry.Validate(b, api.reg.now()) != nil {
		writeAPIError(w, http.StatusBadRequest, "")
		return
	}
	for i, r := range b.Logs {
		safe, ok := telemetry.SafeRecord(r)
		if !ok {
			writeAPIError(w, http.StatusBadRequest, "")
			return
		}
		b.Logs[i] = safe
	}
	ack, err := api.ingest(r.Context(), limits, id, b)
	switch {
	case errors.Is(err, errInFlight):
		writeAPIError(w, http.StatusTooManyRequests, "")
	case errors.Is(err, errBatchExpired):
		writeAPIError(w, http.StatusBadRequest, "")
	case errors.Is(err, errInactive):
		writeAPIError(w, http.StatusForbidden, "")
	case errors.Is(err, errBatchConflict):
		writeAPIError(w, http.StatusConflict, "")
	case err != nil:
		writeAPIError(w, http.StatusServiceUnavailable, "")
	default:
		writeEnrollmentJSON(w, http.StatusOK, ack)
	}
}

var errBatchConflict = errors.New("batch ID reused")
var errInFlight = errors.New("collector stream busy")
var errBatchExpired = errors.New("batch expired")

type metricRetryKey struct{}

type receiptReservation struct {
	at    time.Time
	retry bool
}

func (api *API) ingest(ctx context.Context, limits *ingestLimits, id Identity, b telemetry.Batch) (telemetry.Ack, error) {
	data, err := json.Marshal(b)
	if err != nil {
		return telemetry.Ack{}, err
	}
	digest := sha256.Sum256(data)
	if err := limits.claim(id.HostID, inFlight{id.Generation, b.ID, digest}); err != nil {
		return telemetry.Ack{}, err
	}
	defer limits.release(id.HostID)
	ack, reservation, err := api.engine.receipt(ctx, id, b, digest[:], nil)
	if err != nil || ack.ID != "" {
		return ack, err
	}
	if api.sink == nil {
		return telemetry.Ack{}, errors.New("sink unavailable")
	}
	if reservation.retry && b.Stream == "metrics" {
		ctx = context.WithValue(ctx, metricRetryKey{}, true)
	}
	if err := api.sink.Write(ctx, id, b); err != nil {
		return telemetry.Ack{}, err
	}
	ack, _, err = api.engine.receipt(ctx, id, b, digest[:], &reservation)
	return ack, err
}

func (e *Engine) receipt(ctx context.Context, id Identity, b telemetry.Batch, digest []byte, reserved *receiptReservation) (telemetry.Ack, receiptReservation, error) {
	reg := e.reg
	var ack telemetry.Ack
	var reservation receiptReservation
	if err := reg.Ready(ctx); err != nil {
		return ack, reservation, err
	}
	err := reg.writeTrust(ctx, func(tx *sql.Tx) error {
		now := reg.now().UTC()
		var allowed bool
		err := tx.QueryRowContext(ctx, `SELECT h.logs_allowed FROM hosts h JOIN credentials c ON h.id=c.host_id
			WHERE h.id=? AND h.status='active' AND h.generation=? AND c.generation=h.generation
			AND c.serial=? AND c.revoked_at IS NULL AND c.expires_at>?
			AND (c.request_id IS NULL OR EXISTS (SELECT 1 FROM requests r WHERE r.id=c.request_id AND r.status='issued'))`,
			id.HostID, id.Generation, id.Serial, now.Unix()).Scan(&allowed)
		if errors.Is(err, sql.ErrNoRows) {
			return errInactive
		}
		if err != nil {
			return err
		}
		if b.Stream == "logs" && !allowed {
			return errInactive
		}
		var committed sql.NullInt64
		if reserved == nil {
			reservation.at = now
			committed, reservation.retry, err = reg.reserveReceipt(ctx, tx, id, b, digest, now)
			if err != nil || !committed.Valid {
				return err
			}
		} else {
			err := tx.QueryRowContext(ctx, `UPDATE receipts SET committed_at=?
				WHERE host_id=? AND generation=? AND stream=? AND id=? AND digest=? AND committed_at IS NULL
				RETURNING committed_at`, now.UnixNano(), id.HostID, id.Generation, b.Stream, b.ID, digest).Scan(&committed)
			if err != nil {
				return err
			}
			if err := e.commitCollector(ctx, tx, id, b, reserved.at, now); err != nil {
				return err
			}
		}
		until := time.Unix(0, committed.Int64).UTC().Add(24 * time.Hour)
		ack = telemetry.Ack{ID: b.ID, LogsAllowed: allowed && now.Before(until), PolicyUntil: until}
		return nil
	})
	return ack, reservation, err
}

func (reg *Registry) reserveReceipt(ctx context.Context, tx *sql.Tx, id Identity, b telemetry.Batch, digest []byte, now time.Time) (sql.NullInt64, bool, error) {
	var committed sql.NullInt64
	retention := telemetry.MetricRetention
	if b.Stream == "logs" {
		retention = telemetry.LogRetention
	}
	if b.At.Add(retention).Before(now) {
		return committed, false, errBatchExpired
	}
	if _, err := reg.pruneReceipts(ctx, tx, now); err != nil {
		return committed, false, err
	}
	var stored []byte
	err := tx.QueryRowContext(ctx, `SELECT digest,committed_at FROM receipts
		WHERE host_id=? AND generation=? AND stream=? AND id=?`,
		id.HostID, id.Generation, b.Stream, b.ID).Scan(&stored, &committed)
	missing := errors.Is(err, sql.ErrNoRows)
	if !missing {
		if err != nil {
			return committed, false, err
		}
		if !bytes.Equal(stored, digest) {
			return committed, false, errBatchConflict
		}
		if committed.Valid {
			return committed, false, nil
		}
	}
	if b.Fragment != nil {
		if _, _, err := checkFragments(ctx, tx, id, b, now); err != nil {
			return committed, false, err
		}
	}
	if missing {
		latest := b.At
		for _, record := range b.Logs {
			if record.At.After(latest) {
				latest = record.At
			}
		}
		for _, event := range b.Events {
			if event.At.After(latest) {
				latest = event.At
			}
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO receipts(host_id,generation,stream,id,digest,expires_at)
			VALUES(?,?,?,?,?,?)`, id.HostID, id.Generation, b.Stream, b.ID, digest, latest.Add(retention).UnixNano())
		if err == nil && freshMetrics(b, now) {
			err = recordContact(ctx, tx, id, b, now)
		}
		return committed, false, err
	}
	return committed, true, nil
}

func recordContact(ctx context.Context, tx *sql.Tx, id Identity, b telemetry.Batch, now time.Time) error {
	var seq uint64
	var at int64
	err := tx.QueryRowContext(ctx, `SELECT seq,measured_at FROM collector_contact WHERE host_id=? AND generation=?`,
		id.HostID, id.Generation).Scan(&seq, &at)
	if errors.Is(err, sql.ErrNoRows) {
		var data []byte
		err = tx.QueryRowContext(ctx, currentCollector, id.HostID).Scan(&data)
		if err == nil {
			var state CollectorState
			if err := json.Unmarshal(data, &state); err != nil {
				return err
			}
			seq, at = state.Batch.Seq, state.Batch.At.UnixNano()
		}
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if b.Seq <= seq || b.At.UnixNano() <= at {
		return nil
	}
	fresh := len(b.Samples) != 0
	for _, ev := range b.Events {
		if ev.At.UnixNano() > at && !ev.At.Before(now.Add(-30*time.Second)) {
			fresh = true
			break
		}
	}
	if !fresh {
		return nil
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO collector_contact(host_id,generation,seq,measured_at,seen_at) VALUES(?,?,?,?,?)
		ON CONFLICT(host_id) DO UPDATE SET generation=excluded.generation,seq=excluded.seq,
		measured_at=excluded.measured_at,seen_at=excluded.seen_at`,
		id.HostID, id.Generation, strconv.FormatUint(b.Seq, 10), b.At.UnixNano(), min(now.UnixNano(), b.At.UnixNano()))
	return err
}

func (s CollectorState) lastContact(contact sql.NullInt64) time.Time {
	if contact.Valid {
		return time.Unix(0, contact.Int64).UTC()
	}
	return s.SeenAt
}

func (reg *Registry) pruneReceipts(ctx context.Context, tx *sql.Tx, now time.Time) (int64, error) {
	if _, err := tx.ExecContext(ctx, `DELETE FROM collector_parts WHERE rowid IN
		(SELECT rowid FROM collector_parts WHERE at<? ORDER BY at LIMIT 256)`, now.Add(-30*time.Second).UnixNano()); err != nil {
		return 0, err
	}
	args := []any{now.UnixNano()}
	for _, limits := range []*ingestLimits{&reg.metrics, &reg.logs} {
		limits.mu.Lock()
		for host, key := range limits.writing {
			args = append(args, host, key.digest[:])
		}
		limits.mu.Unlock()
	}
	exclude := strings.Repeat(" AND (host_id,digest) != (?,?)", (len(args)-1)/2)
	res, err := tx.ExecContext(ctx, `DELETE FROM receipts WHERE rowid IN (
		SELECT rowid FROM receipts WHERE expires_at<?`+exclude+` ORDER BY expires_at LIMIT 256)`, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (reg *Registry) PruneReceipts(ctx context.Context) (int64, error) {
	if err := reg.Ready(ctx); err != nil {
		return 0, err
	}
	var n int64
	err := reg.writeTrust(ctx, func(tx *sql.Tx) error {
		var err error
		n, err = reg.pruneReceipts(ctx, tx, reg.now())
		return err
	})
	return n, err
}

type CollectorState struct {
	SeenAt      time.Time         `json:"seen_at"`
	Batch       telemetry.Batch   `json:"batch"`
	InventoryAt time.Time         `json:"inventory_at"`
	Inventory   []telemetry.Event `json:"inventory"`
}

const currentCollector = `SELECT l.state FROM collector_live l JOIN hosts h ON h.id=l.host_id
	WHERE h.id=? AND h.status='active' AND h.generation=l.generation`

func (reg *Registry) CollectorState(ctx context.Context, host string) (CollectorState, error) {
	var state CollectorState
	if err := reg.Ready(ctx); err != nil {
		return state, err
	}
	var data []byte
	if err := reg.db.QueryRowContext(ctx, currentCollector, host).Scan(&data); err != nil {
		return state, err
	}
	err := json.Unmarshal(data, &state)
	return state, err
}

func freshMetrics(b telemetry.Batch, now time.Time) bool {
	return b.Stream == "metrics" && !b.At.Before(now.Add(-30*time.Second))
}

func (engine *Engine) commitCollector(ctx context.Context, tx *sql.Tx, id Identity, b telemetry.Batch, reservedAt, now time.Time) error {
	if b.Fragment != nil {
		if !freshMetrics(b, now) {
			return nil
		}
		measurement, err := assembleMetrics(ctx, tx, id, b, reservedAt)
		if err != nil || measurement == nil {
			return err
		}
		b = *measurement
	}
	return engine.updateCollector(ctx, tx, id, b, now)
}

func (engine *Engine) updateCollector(ctx context.Context, tx *sql.Tx, id Identity, b telemetry.Batch, now time.Time) error {
	if !freshMetrics(b, now) {
		return nil
	}
	cutoff := now.Add(-30 * time.Second)
	var state CollectorState
	var data []byte
	err := tx.QueryRowContext(ctx, currentCollector, id.HostID).Scan(&data)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil {
		if err := json.Unmarshal(data, &state); err != nil {
			return err
		}
		if b.Seq <= state.Batch.Seq || !b.At.After(state.Batch.At) {
			return nil
		}
	}
	complete := false
	var events, inventory []telemetry.Event
	for _, e := range b.Events {
		if e.At.Before(cutoff) || !e.At.After(state.Batch.At) {
			continue
		}
		events = append(events, e)
		switch e.Kind {
		case "docker_snapshot":
			complete = e.Fields["status"] == "complete"
		case "container":
			inventory = append(inventory, e)
		}
	}
	if len(events)+len(b.Samples) == 0 {
		return nil
	}
	b.Events = events
	state.Batch = b
	state.SeenAt = b.At
	if state.SeenAt.After(now) {
		state.SeenAt = now
	}
	if complete {
		state.InventoryAt, state.Inventory = b.At, inventory
	}
	data, err = json.Marshal(state)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO collector_live(host_id,generation,state) VALUES(?,?,?)
		ON CONFLICT(host_id) DO UPDATE SET generation=excluded.generation,state=excluded.state`, id.HostID, id.Generation, data)
	if err != nil {
		return err
	}
	return engine.evaluateCollectorTx(ctx, tx, id.HostID)
}
