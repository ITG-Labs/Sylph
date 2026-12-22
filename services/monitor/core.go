package monitor

import (
	"context"
	"net/http"
	"strconv"

	"github.com/ITG-Labs/sylph/pkg/apiclient"
	"github.com/ITG-Labs/sylph/pkg/telemetry"
)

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
