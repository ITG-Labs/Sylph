package monitor

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/ITG-Labs/sylph/pkg/telemetry"
)

func assembleMetrics(ctx context.Context, tx *sql.Tx, id Identity, b telemetry.Batch, now time.Time) (*telemetry.Batch, error) {
	raw, measurement, err := checkFragments(ctx, tx, id, b, now)
	if err != nil || raw == nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM collector_parts WHERE host_id=? AND (generation!=? OR at<?)`,
		id.HostID, id.Generation, b.At.UnixNano()); err != nil {
		return nil, err
	}
	if measurement != nil {
		_, err = tx.ExecContext(ctx, "DELETE FROM collector_parts WHERE host_id=?", id.HostID)
		return measurement, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO collector_parts(host_id,generation,snapshot,at,part,data) VALUES(?,?,?,?,?,?)`,
		id.HostID, id.Generation, b.Fragment.ID, b.At.UnixNano(), b.Fragment.Index, raw)
	return nil, err
}

func checkFragments(ctx context.Context, tx *sql.Tx, id Identity, b telemetry.Batch, now time.Time) ([]byte, *telemetry.Batch, error) {
	f := b.Fragment
	var snapshot string
	var at int64
	var size, count int
	err := tx.QueryRowContext(ctx, `SELECT snapshot,at,sum(length(data)),count(*) FROM collector_parts
		WHERE host_id=? AND generation=? GROUP BY snapshot,at`, id.HostID, id.Generation).Scan(&snapshot, &at, &size, &count)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, nil, err
	}
	if snapshot == f.ID && at != b.At.UnixNano() {
		return nil, nil, errBatchConflict
	}
	if count > 0 && snapshot != f.ID && at >= b.At.UnixNano() {
		return nil, nil, nil
	}
	raw, err := json.Marshal(b)
	if err != nil {
		return nil, nil, err
	}
	if snapshot != f.ID {
		if _, err := telemetry.AssembleMetrics([]telemetry.Batch{b}, now); err != nil {
			return nil, nil, errBatchConflict
		}
		return raw, nil, nil
	}
	if size+len(raw) > 2*telemetry.MaxDecoded || count >= f.Count {
		return nil, nil, errBatchConflict
	}
	rows, err := tx.QueryContext(ctx, `SELECT part,data FROM collector_parts WHERE host_id=? AND generation=? AND snapshot=? ORDER BY part`, id.HostID, id.Generation, f.ID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	parts := make([]telemetry.Batch, 0, count+1)
	inserted := false
	for rows.Next() {
		var index int
		var data []byte
		var part telemetry.Batch
		if err := rows.Scan(&index, &data); err != nil {
			return nil, nil, err
		}
		if err := json.Unmarshal(data, &part); err != nil {
			return nil, nil, err
		}
		if !inserted && index > f.Index {
			parts = append(parts, b)
			inserted = true
		}
		parts = append(parts, part)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	if !inserted {
		parts = append(parts, b)
	}
	measurement, err := telemetry.AssembleMetrics(parts, now)
	if err != nil {
		return nil, nil, errBatchConflict
	}
	return raw, measurement, nil
}
