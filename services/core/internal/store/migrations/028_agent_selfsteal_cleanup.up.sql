CREATE VIEW active_node_inbounds AS
    SELECT * FROM node_inbounds WHERE settings->>'dest' IS DISTINCT FROM 'selfsteal';

CREATE VIEW active_plan_inbounds AS
    SELECT pi.* FROM plan_inbounds pi JOIN active_node_inbounds i ON i.id = pi.inbound_id;

CREATE OR REPLACE FUNCTION period_exhausted(period BIGINT) RETURNS BOOLEAN AS $$
    WITH rel AS (
        SELECT DISTINCT pi.pool FROM active_plan_inbounds pi JOIN subscriptions s ON s.plan_id = pi.plan_id WHERE s.id = period)
    SELECT EXISTS (SELECT 1 FROM rel)
       AND NOT EXISTS (
           SELECT 1 FROM rel
           LEFT JOIN period_pools x ON x.period_id = period AND COALESCE(x.pool_id, 0) = rel.pool
           WHERE x.limit_bytes IS NULL OR x.used_bytes < x.limit_bytes)
$$ LANGUAGE sql STABLE;

CREATE FUNCTION retire_selfsteal() RETURNS void AS $$
    WITH affected AS (
        SELECT DISTINCT node_id FROM node_inbounds WHERE settings->>'dest' = 'selfsteal'
    )
    SELECT bump_nodes_ordered(ARRAY(
        SELECT node_id FROM affected
        UNION
        SELECT from_node_id FROM node_links WHERE to_node_id IN (SELECT node_id FROM affected)
    ));

    UPDATE nodes SET agent_selfsteal = false, agent_tcp_selfsteal = false
    WHERE agent_selfsteal OR agent_tcp_selfsteal;
$$ LANGUAGE sql;

SELECT retire_selfsteal();
