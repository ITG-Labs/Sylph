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
	f := b.Fragment
	if _, err := tx.ExecContext(ctx, `DELETE FROM collector_parts WHERE host_id=? AND (generation!=? OR at<?)`,
		id.HostID, id.Generation, b.At.UnixNano()); err != nil {
		return nil, err
	}
	var snapshot string
	var at int64
	var size, count int
	err := tx.QueryRowContext(ctx, `SELECT snapshot,at,sum(length(data)),count(*) FROM collector_parts
		WHERE host_id=? GROUP BY snapshot,at`, id.HostID).Scan(&snapshot, &at, &size, &count)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if count > 0 && (snapshot != f.ID || at != b.At.UnixNano()) {
		return nil, nil
	}
	raw, err := json.Marshal(b)
	if err != nil {
		return nil, err
	}
	if size+len(raw) > 2*telemetry.MaxDecoded || count >= f.Count {
		return nil, errBatchConflict
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO collector_parts(host_id,generation,snapshot,at,part,data) VALUES(?,?,?,?,?,?)`,
		id.HostID, id.Generation, f.ID, b.At.UnixNano(), f.Index, raw); err != nil {
		return nil, err
	}
	if count+1 != f.Count {
		return nil, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT data FROM collector_parts WHERE host_id=? ORDER BY part`, id.HostID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	parts := make([]telemetry.Batch, 0, f.Count)
	for rows.Next() {
		var part telemetry.Batch
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &part); err != nil {
			return nil, err
		}
		parts = append(parts, part)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	measurement, err := telemetry.JoinMetrics(parts, now)
	if err != nil {
		return nil, errBatchConflict
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM collector_parts WHERE host_id=?", id.HostID)
	return &measurement, err
}
