LOCK TABLE geo_scopes IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM geo_scopes WHERE activated_at IS NOT NULL) THEN
        RAISE EXCEPTION 'Geo routing has been activated; restore the pre-activation backup to roll back safely';
    END IF;
END;
$$;

DROP TRIGGER trg_guard_geo_source ON geo_sources;
DROP FUNCTION guard_geo_source();
DROP TABLE geo_jobs;
ALTER TABLE geo_sources DROP COLUMN active_id, DROP COLUMN previous_id;
DROP TABLE geo_snapshots;
DELETE FROM geo_sources WHERE name IN ('geoip', 'geosite');
ALTER TABLE geo_sources
    DROP CONSTRAINT geo_sources_geoip_kind,
    DROP CONSTRAINT geo_sources_geosite_kind,
    DROP COLUMN scope,
    DROP COLUMN label,
    DROP COLUMN revision,
    DROP COLUMN checked_at,
    DROP COLUMN last_error,
    ADD UNIQUE (name);
DROP TABLE geo_scopes;
ALTER TABLE settings DROP COLUMN client_srs_checked_at, DROP COLUMN client_srs_error;
ALTER TABLE nodes DROP COLUMN agent_geo_v2;
