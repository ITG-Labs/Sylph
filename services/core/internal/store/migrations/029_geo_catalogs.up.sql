CREATE TABLE geo_scopes (
    scope TEXT PRIMARY KEY CHECK (scope IN ('server', 'client')),
    activated_at TIMESTAMPTZ
);
INSERT INTO geo_scopes (scope) VALUES ('server'), ('client');

ALTER TABLE nodes ADD COLUMN agent_geo_v2 BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE settings
    ADD COLUMN client_srs_checked_at TIMESTAMPTZ,
    ADD COLUMN client_srs_error TEXT NOT NULL DEFAULT '';

ALTER TABLE geo_sources
    DROP CONSTRAINT geo_sources_name_key,
    ADD COLUMN scope TEXT NOT NULL DEFAULT 'server' REFERENCES geo_scopes(scope),
    ADD COLUMN label TEXT,
    ADD COLUMN revision BIGINT NOT NULL DEFAULT 1 CHECK (revision > 0),
    ADD COLUMN active_id BIGINT,
    ADD COLUMN previous_id BIGINT,
    ADD COLUMN checked_at TIMESTAMPTZ,
    ADD COLUMN last_error TEXT NOT NULL DEFAULT '',
    ADD UNIQUE (scope, name),
    ADD CHECK (scope = 'server' OR name IN ('geoip', 'geosite')),
    ADD CONSTRAINT geo_sources_geoip_kind CHECK (name <> 'geoip' OR kind = 'ip'),
    ADD CONSTRAINT geo_sources_geosite_kind CHECK (name <> 'geosite' OR kind = 'domain');

UPDATE geo_sources SET label = name;
ALTER TABLE geo_sources ALTER COLUMN label SET NOT NULL;

INSERT INTO geo_sources (scope, name, kind, label, url, sha256_url)
SELECT scope, name, kind, 'runetfreedom', url, url || '.sha256sum'
FROM geo_scopes CROSS JOIN (VALUES
    ('geoip', 'ip', 'https://github.com/runetfreedom/russia-v2ray-rules-dat/releases/latest/download/geoip.dat'),
    ('geosite', 'domain', 'https://github.com/runetfreedom/russia-v2ray-rules-dat/releases/latest/download/geosite.dat')
) AS defaults(name, kind, url);

CREATE TABLE geo_snapshots (
    id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    source_id BIGINT NOT NULL REFERENCES geo_sources(id) ON DELETE CASCADE,
    url TEXT NOT NULL,
    sha256_url TEXT NOT NULL DEFAULT '',
    sha256 TEXT NOT NULL CHECK (sha256 ~ '^[0-9a-f]{64}$'),
    size BIGINT NOT NULL CHECK (size > 0 AND size <= 209715200),
    catalog JSONB NOT NULL CHECK (jsonb_typeof(catalog->'categories') IS NOT DISTINCT FROM 'object'
        AND catalog->'categories' <> '{}'),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (source_id, id)
);

ALTER TABLE geo_sources
    ADD FOREIGN KEY (id, active_id) REFERENCES geo_snapshots(source_id, id),
    ADD FOREIGN KEY (id, previous_id) REFERENCES geo_snapshots(source_id, id);

CREATE FUNCTION guard_geo_source() RETURNS trigger AS $$
BEGIN
    IF OLD.name IN ('geoip', 'geosite') AND
       (TG_OP = 'DELETE' OR (NEW.scope, NEW.name) IS DISTINCT FROM (OLD.scope, OLD.name)) THEN
        RAISE EXCEPTION 'standard geo slots are protected';
    END IF;
    IF TG_OP = 'DELETE' THEN
        RETURN OLD;
    END IF;
    IF NEW.active_id IS DISTINCT FROM OLD.active_id THEN
        NEW.previous_id := OLD.active_id;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
CREATE TRIGGER trg_guard_geo_source BEFORE DELETE OR UPDATE OF scope, name, active_id ON geo_sources
FOR EACH ROW EXECUTE FUNCTION guard_geo_source();

CREATE TABLE geo_jobs (
    id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    source_id BIGINT NOT NULL REFERENCES geo_sources(id) ON DELETE CASCADE,
    expected_revision BIGINT NOT NULL CHECK (expected_revision > 0),
    operation TEXT NOT NULL CHECK (operation IN ('initial', 'replace', 'refresh')),
    url TEXT NOT NULL CHECK (operation <> 'replace' OR btrim(url) <> ''),
    sha256_url TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL DEFAULT 'queued' CHECK (state IN ('queued', 'running', 'succeeded', 'failed')),
    error TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    started_at TIMESTAMPTZ,
    finished_at TIMESTAMPTZ
);
CREATE UNIQUE INDEX geo_jobs_active ON geo_jobs (source_id) WHERE state IN ('queued', 'running');
CREATE UNIQUE INDEX geo_jobs_initial ON geo_jobs (source_id) WHERE operation = 'initial';
CREATE INDEX geo_jobs_queue ON geo_jobs (id) WHERE state = 'queued';
CREATE INDEX geo_jobs_history ON geo_jobs (source_id, id DESC);

INSERT INTO geo_jobs (source_id, expected_revision, operation, url, sha256_url)
SELECT id, revision, 'initial', url, sha256_url FROM geo_sources ORDER BY id;
