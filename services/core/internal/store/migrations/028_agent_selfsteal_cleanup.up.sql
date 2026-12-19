CREATE VIEW active_node_inbounds AS
    SELECT * FROM node_inbounds WHERE settings->>'dest' IS DISTINCT FROM 'selfsteal';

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
