package monitor

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/ITG-Labs/sylph/pkg/apiclient"
	"github.com/ITG-Labs/sylph/pkg/telemetry"
)

func cacheCore(ctx context.Context, tx *sql.Tx, at time.Time, state *State) error {
	view := *state
	view.WatchEvents = nil
	raw, err := json.Marshal(view)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO incident_snapshots(source,at,complete,cursor,data) VALUES('core-view',?,1,0,?)
		ON CONFLICT(source) DO UPDATE SET at=excluded.at,data=excluded.data WHERE excluded.at>incident_snapshots.at`, at.UnixNano(), raw)
	return err
}

func (l *liveStatus) loadCore(ctx context.Context, reg *Registry) error {
	var at int64
	var raw []byte
	err := reg.db.QueryRowContext(ctx, `SELECT at,data FROM incident_snapshots WHERE source='core-view'`).Scan(&at, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var state State
	if err := json.Unmarshal(raw, &state); err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if t := time.Unix(0, at).UTC(); t.After(l.core.at) {
		l.core.state, l.core.at, l.core.incomplete = &state, t, true
	}
	return nil
}

type CoreClient struct {
	api *apiclient.Client
}

func NewCoreClient(api *apiclient.Client) *CoreClient {
	return &CoreClient{api: api}
}

func (c *CoreClient) State(ctx context.Context) (*State, error) {
	return c.state(ctx, nil)
}

func (c *CoreClient) StateAfter(ctx context.Context, after int64) (*State, error) {
	if after < 0 {
		return nil, errInvalidData
	}
	return c.state(ctx, http.Header{telemetry.WatchAfterHeader: {strconv.FormatInt(after, 10)}})
}

func (c *CoreClient) state(ctx context.Context, headers http.Header) (*State, error) {
	var st State
	if err := c.api.DoWith(ctx, http.MethodGet, "/v1/monitor/state", headers, nil, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

func (c *CoreClient) PollWatch(ctx context.Context, e *Engine) (*State, error) {
	after, cursorErr := e.Cursor(ctx, watchSource)
	st, err := c.StateAfter(ctx, after)
	if err != nil {
		return nil, err
	}
	if cursorErr != nil {
		return st, cursorErr
	}
	return st, e.ImportWatch(ctx, st.WatchEvents)
}
