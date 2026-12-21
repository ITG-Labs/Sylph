package store

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ITG-Labs/sylph/pkg/noderoute"
	"github.com/ITG-Labs/sylph/services/core/internal/model"
)

const nodeColumns = `id, cert_cn, name, ARRAY(SELECT gn.group_id FROM group_nodes gn WHERE gn.node_id = nodes.id ORDER BY gn.group_id), address, users_version, enabled, config_error, last_heartbeat, agent_version, xray_version,
	active_users, agent_uptime_sec, xray_uptime_sec, last_sync_at, agent_per_inbound, agent_xhttp, agent_geo_v2, profile_id, geo_status, routing_error, cert_not_after, tls_status, created_at`

func (s *Store) scanNode(row pgxRow) (*model.Node, error) {
	n := &model.Node{}
	err := row.Scan(&n.ID, &n.CertCN, &n.Name, &n.GroupIDs, &n.Address, &n.UsersVersion, &n.Enabled, &n.ConfigError, &n.LastHeartbeat, &n.AgentVersion, &n.XrayVersion,
		&n.ActiveUsers, &n.AgentUptimeSec, &n.XrayUptimeSec, &n.LastSyncAt, &n.AgentPerInbound, &n.AgentXHTTP, &n.AgentGeoV2, &n.ProfileID, &n.GeoStatus, &n.RoutingError, &n.CertNotAfter, &n.TLSStatus, &n.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return n, nil
}

func (s *Store) UpsertNode(ctx context.Context, n *model.Node) error {
	return s.pool.QueryRow(ctx,
		`INSERT INTO nodes (cert_cn, name, address)
		 VALUES ($1, $2, $3)
		 ON CONFLICT (cert_cn) DO UPDATE SET name = $2, address = $3
		 RETURNING id, users_version, enabled, created_at`,
		n.CertCN, n.Name, n.Address,
	).Scan(&n.ID, &n.UsersVersion, &n.Enabled, &n.CreatedAt)
}

func (s *Store) CreateNode(ctx context.Context, n *model.Node) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	err = tx.QueryRow(ctx,
		`INSERT INTO nodes (cert_cn, name, address, enabled)
		 VALUES ($1, $2, $3, $4)
		 RETURNING id, users_version, created_at`,
		n.CertCN, n.Name, n.Address, n.Enabled,
	).Scan(&n.ID, &n.UsersVersion, &n.CreatedAt)
	if err != nil {
		return mapWriteErr(err)
	}
	if n.GroupIDs != nil {
		if err := setNodeGroups(ctx, tx, n.ID, n.GroupIDs); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

type NodeEffects struct {
	RefreshLinks      bool
	BumpCascading     bool
	ConfirmUnassign   bool
	CheckProfile      bool
	PreviousProfileID *int64
}

func (s *Store) UpdateNode(ctx context.Context, n *model.Node) error {
	return s.UpdateNodeWith(ctx, n, NodeEffects{})
}

func (s *Store) UpdateNodeWith(ctx context.Context, n *model.Node, fx NodeEffects) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	active, err := lockGeo(ctx, tx, "server")
	if err != nil {
		return err
	}
	if active || s.managedGeo || fx.RefreshLinks || fx.BumpCascading {
		if err := lockLinks(ctx, tx); err != nil {
			return err
		}
	}
	if active || s.managedGeo {
		var current *int64
		var compatible bool
		err = tx.QueryRow(ctx, `SELECT profile_id,agent_geo_v2 FROM nodes WHERE id=$1 FOR UPDATE`, n.ID).Scan(&current, &compatible)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if fx.CheckProfile && !sameProfile(current, fx.PreviousProfileID) {
			return ErrStaleRevision
		}
		if !sameProfile(current, n.ProfileID) {
			if !active && (n.ProfileID != nil || !fx.ConfirmUnassign) {
				return ErrGeoPending
			}
			if n.ProfileID != nil {
				if !compatible {
					return ErrGeoAgent
				}
				if err := checkAssignment(ctx, tx, n.ID, *n.ProfileID); err != nil {
					return err
				}
			}
			fx.RefreshLinks = true
		}
	}
	if n.GroupIDs != nil {
		if err := setNodeGroups(ctx, tx, n.ID, n.GroupIDs); err != nil {
			return err
		}
	}
	err = tx.QueryRow(ctx,
		`UPDATE nodes SET name = $2, address = $3, enabled = $4, profile_id = $5
		 WHERE id = $1
		 RETURNING users_version`,
		n.ID, n.Name, n.Address, n.Enabled, n.ProfileID,
	).Scan(&n.UsersVersion)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return mapWriteErr(err)
	}
	if fx.RefreshLinks {
		if err := refreshLinks(ctx, tx); err != nil {
			return err
		}
	}
	if fx.BumpCascading {
		if _, err := tx.Exec(ctx, `SELECT bump_nodes_ordered(ARRAY(SELECT from_node_id FROM node_links WHERE to_node_id = $1))`, n.ID); err != nil {
			return err
		}
	}
	if !active && s.managedGeo && fx.ConfirmUnassign && n.ProfileID == nil {
		if _, err := activateGeo(ctx, tx, "server"); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func sameProfile(a, b *int64) bool {
	return a == b || a != nil && b != nil && *a == *b
}

func checkAssignment(ctx context.Context, tx pgx.Tx, nodeID, profileID int64) error {
	var p noderoute.Profile
	err := tx.QueryRow(ctx, `SELECT doc FROM routing_profiles WHERE id=$1 FOR UPDATE`, profileID).Scan(&p)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrInvalidReference
	}
	if err != nil {
		return err
	}
	if slices.Contains(p.CascadeNodes(), nodeID) {
		return ErrConflict
	}
	p.DropNegatedDomains()
	return validateProfileGeo(ctx, tx, &p, true)
}

func (s *Store) GetNode(ctx context.Context, id int64) (*model.Node, error) {
	return s.scanNode(s.pool.QueryRow(ctx, `SELECT `+nodeColumns+` FROM nodes WHERE id = $1`, id))
}

func (s *Store) GetNodeByCN(ctx context.Context, cn string) (*model.Node, error) {
	return s.scanNode(s.pool.QueryRow(ctx, `SELECT `+nodeColumns+` FROM nodes WHERE cert_cn = $1`, cn))
}

func (s *Store) ListNodes(ctx context.Context) ([]model.Node, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+nodeColumns+` FROM nodes ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var nodes []model.Node
	for rows.Next() {
		n, err := s.scanNode(rows)
		if err != nil {
			return nil, err
		}
		nodes = append(nodes, *n)
	}
	return nodes, rows.Err()
}

func (s *Store) TouchNodeHeartbeat(ctx context.Context, nodeID int64, hb model.NodeHeartbeat) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE nodes SET last_heartbeat = now(), agent_version = $2, xray_version = NULLIF($3, ''),
		 agent_uptime_sec = $4, xray_uptime_sec = $5, active_users = $6, config_error = $7, geo_status = $8, routing_error = $9,
		 cert_not_after = COALESCE($10, cert_not_after), tls_status = $11::jsonb, applied_inbounds = $12,
		 tls_ready = CASE WHEN jsonb_typeof($11::jsonb) = 'object' THEN ARRAY(
		     SELECT e.key FROM jsonb_each($11::jsonb) e
		     WHERE (e.value->>'not_after' IS NOT NULL AND coalesce(e.value->>'error', '') = '' AND (e.value->>'not_after')::timestamptz > now())
		        OR (e.value->>'not_after' IS NULL AND e.key = ANY(coalesce(nodes.tls_ready, '{}')))) END
		 WHERE id = $1`,
		nodeID, hb.AgentVersion, hb.XrayVersion, hb.AgentUptimeSec, hb.XrayUptimeSec, hb.ActiveUsers, hb.ConfigError, nullJSON(hb.GeoStatus), hb.RoutingError, hb.CertNotAfter, nullJSON(hb.TLSStatus), hb.Applied)
	return err
}

type AgentCaps struct {
	PerInbound bool
	XHTTP      bool
	GeoV2      bool
}

type NodeSyncState struct {
	ID           int64
	UsersVersion int64
	ProfileID    int64
	GeoActive    bool
	AgentCaps
}

func (s *Store) NodeSync(ctx context.Context, cn string) (NodeSyncState, error) {
	var n NodeSyncState
	err := s.pool.QueryRow(ctx, `SELECT n.id,n.users_version,coalesce(n.profile_id,0),c.activated_at IS NOT NULL,
		n.agent_per_inbound,n.agent_xhttp,n.agent_geo_v2
		FROM nodes n CROSS JOIN geo_scopes c WHERE n.cert_cn=$1 AND c.scope='server'`, cn).
		Scan(&n.ID, &n.UsersVersion, &n.ProfileID, &n.GeoActive, &n.PerInbound, &n.XHTTP, &n.GeoV2)
	if errors.Is(err, pgx.ErrNoRows) {
		return n, ErrNotFound
	}
	return n, err
}

func (s *Store) RegisterNodeGeo(ctx context.Context, id int64, capable bool) error {
	_, err := s.pool.Exec(ctx, `UPDATE nodes SET agent_geo_v2=$2,users_version=next_users_version(users_version)
		WHERE id=$1 AND agent_geo_v2<>$2`, id, capable)
	return err
}

func (s *Store) ConfirmNodeSync(ctx context.Context, cn string, n NodeSyncState, caps AgentCaps) (bool, error) {
	tag, err := s.pool.Exec(ctx, `UPDATE nodes SET last_sync_at=clock_timestamp(),agent_per_inbound=$1,agent_xhttp=$2
		WHERE id=$3 AND cert_cn=$4 AND users_version=$5 AND coalesce(profile_id,0)=$6
		AND agent_geo_v2=$7 AND agent_per_inbound=$8 AND agent_xhttp=$9
		AND (SELECT activated_at IS NOT NULL FROM geo_scopes WHERE scope='server')=$10`,
		caps.PerInbound, caps.XHTTP, n.ID, cn, n.UsersVersion, n.ProfileID,
		n.GeoV2, n.PerInbound, n.XHTTP, n.GeoActive)
	return tag.RowsAffected() == 1, err
}

type GeoFile struct {
	Name   string
	Kind   string
	SHA256 string
	Size   int64
}

func (s *Store) SyncProfile(ctx context.Context, id int64) (*ProfileRow, bool, error) {
	p := &ProfileRow{ID: id}
	var active bool
	err := s.pool.QueryRow(ctx, `SELECT p.doc,p.revision,c.activated_at IS NOT NULL
		FROM routing_profiles p CROSS JOIN geo_scopes c WHERE p.id=$1 AND c.scope='server'`, id).
		Scan(&p.Doc, &p.Revision, &active)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, ErrNotFound
	}
	return p, active, err
}

func (s *Store) ServerGeoFiles(ctx context.Context, profileID, revision int64, names []string) ([]GeoFile, error) {
	rows, err := s.pool.Query(ctx, `SELECT g.name,g.kind,x.sha256,x.size
		FROM geo_sources g JOIN geo_snapshots x ON x.id=g.active_id
		WHERE g.scope='server' AND g.name=ANY($1)
		AND EXISTS (SELECT 1 FROM routing_profiles WHERE id=$2 AND revision=$3)
		ORDER BY g.name`, names, profileID, revision)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[GeoFile])
}

func (s *Store) TouchNodeSync(ctx context.Context, nodeID int64, caps AgentCaps) error {
	_, err := s.pool.Exec(ctx, `UPDATE nodes SET last_sync_at = now(), agent_per_inbound = $2, agent_xhttp = $3, agent_geo_v2 = $4 WHERE id = $1`,
		nodeID, caps.PerInbound, caps.XHTTP, caps.GeoV2)
	return err
}

func (s *Store) ListNodeUserKeys(ctx context.Context, nodeID int64) ([]string, error) {
	keys, err := s.ListNodeKeys(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k.UUID)
	}
	return out, nil
}

func (s *Store) DBNow(ctx context.Context) (time.Time, error) {
	var now time.Time
	err := s.pool.QueryRow(ctx, `SELECT now()`).Scan(&now)
	return now, err
}

func bumpNodes(ctx context.Context, q querier, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	_, err := q.Exec(ctx, `SELECT bump_nodes_ordered($1::bigint[])`, ids)
	return err
}
