CREATE TABLE service_activity (
    cert_cn         TEXT NOT NULL,
    role            TEXT NOT NULL,
    last_request_at TIMESTAMPTZ,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (cert_cn, role),
    CHECK ((role IN ('bot', 'subs', 'cron', 'panel', 'monitor') AND last_request_at IS NOT NULL)
        OR (role = '' AND last_request_at IS NULL))
);

CREATE INDEX service_activity_last_request ON service_activity (last_request_at);
