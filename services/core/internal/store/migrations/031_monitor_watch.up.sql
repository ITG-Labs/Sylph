CREATE TABLE monitor_watch (
    cert_cn TEXT PRIMARY KEY,
    checked_at TIMESTAMPTZ,
    heartbeat_since TIMESTAMPTZ,
    awaiting_heartbeat BOOLEAN NOT NULL DEFAULT FALSE,
    api_since TIMESTAMPTZ,
    revision BIGINT NOT NULL DEFAULT 0 CHECK (revision >= 0),
    enabled BOOLEAN NOT NULL DEFAULT TRUE,
    threshold_sec INTEGER NOT NULL DEFAULT 180 CHECK (threshold_sec BETWEEN 1 AND 86400),
    level INTEGER NOT NULL DEFAULT 0 CHECK (level BETWEEN 0 AND 2)
);

CREATE TABLE monitor_watch_events (
    id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    cert_cn TEXT NOT NULL REFERENCES monitor_watch(cert_cn),
    source TEXT NOT NULL CHECK (source IN ('heartbeat','api','both')),
    state TEXT NOT NULL CHECK (state IN ('warning','critical','recovered','disabled')),
    at TIMESTAMPTZ NOT NULL
);
CREATE INDEX monitor_watch_stream ON monitor_watch_events(cert_cn, id);

CREATE TABLE monitor_watch_delivery (
    event_id BIGINT NOT NULL REFERENCES monitor_watch_events(id) ON DELETE CASCADE,
    chat_id BIGINT NOT NULL,
    lease_until TIMESTAMPTZ,
    sent_at TIMESTAMPTZ,
    PRIMARY KEY (event_id, chat_id)
);
CREATE INDEX monitor_watch_pending ON monitor_watch_delivery(chat_id, event_id) WHERE sent_at IS NULL;
