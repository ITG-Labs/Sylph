DROP FUNCTION retire_selfsteal();

CREATE OR REPLACE FUNCTION period_exhausted(period BIGINT) RETURNS BOOLEAN AS $$
    WITH rel AS (
        SELECT DISTINCT pi.pool FROM plan_inbounds pi JOIN subscriptions s ON s.plan_id = pi.plan_id WHERE s.id = period)
    SELECT EXISTS (SELECT 1 FROM rel)
       AND NOT EXISTS (
           SELECT 1 FROM rel
           LEFT JOIN period_pools x ON x.period_id = period AND COALESCE(x.pool_id, 0) = rel.pool
           WHERE x.limit_bytes IS NULL OR x.used_bytes < x.limit_bytes)
$$ LANGUAGE sql STABLE;

DROP VIEW active_plan_inbounds;
DROP VIEW active_node_inbounds;
