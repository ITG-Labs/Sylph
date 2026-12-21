package store

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ITG-Labs/sylph/pkg/clientroute"
)

type ClientRouting struct {
	Rules     json.RawMessage
	Revision  int64
	UpdatedAt *time.Time
	Geo       GeoCatalogs
	SRS       *clientroute.Tags
	SRSFailed bool
}

func (s *Store) GetClientRouting(ctx context.Context) (ClientRouting, error) {
	return readClientRouting(ctx, s.pool, false)
}

func (s *Store) ClientRoutingAdmin(ctx context.Context) (ClientRouting, error) {
	return readClientRouting(ctx, s.pool, true)
}

func readClientRouting(ctx context.Context, q querier, full bool) (ClientRouting, error) {
	var cr ClientRouting
	fields := ""
	if full {
		fields = ",'catalog',x.catalog"
	}
	err := q.QueryRow(ctx, `SELECT client_rules,client_rules_revision,client_rules_updated_at,client_geo_tags,client_srs_error<>'',
		(SELECT jsonb_object_agg(g.name,jsonb_build_object('url',x.url,'sha256',x.sha256,'size',x.size`+fields+`))
		 FROM geo_sources g JOIN geo_snapshots x ON x.id=g.active_id JOIN geo_scopes c ON c.scope=g.scope
		 WHERE g.scope='client' AND c.activated_at IS NOT NULL) FROM settings`).
		Scan(&cr.Rules, &cr.Revision, &cr.UpdatedAt, &cr.SRS, &cr.SRSFailed, &cr.Geo)
	return cr, err
}

const nextClientTime = `greatest(date_trunc('second',clock_timestamp()),date_trunc('second',client_rules_updated_at)+interval '1 second')`

func (c GeoCatalogs) ClientTags() *clientroute.Tags {
	return &clientroute.Tags{
		Geoip:   slices.Sorted(maps.Keys(c["geoip"].Catalog.Categories)),
		Geosite: slices.Sorted(maps.Keys(c["geosite"].Catalog.Categories)),
	}
}

func applyClientGeo(ctx context.Context, tx pgx.Tx, catalogs GeoCatalogs, activating bool) error {
	var rules []clientroute.Rule
	var legacy *clientroute.Tags
	if err := tx.QueryRow(ctx, `SELECT client_rules,CASE WHEN $1 THEN client_geo_tags END
		FROM settings FOR UPDATE`, activating).Scan(&rules, &legacy); err != nil {
		return err
	}
	var legacyChangedAt *time.Time
	tags := catalogs.ClientTags()
	changed := false
	for i, r := range rules {
		if r.Disabled {
			continue
		}
		if legacy != nil && legacyChangedAt == nil && len(legacy.Missing(r)) > 0 {
			legacyChangedAt = &legacy.ChangedAt
		}
		if len(tags.Missing(r)) > 0 {
			rules[i].Disabled, rules[i].DisabledReason = true, "missing_geo"
			changed = true
		}
	}
	_, err := tx.Exec(ctx, `UPDATE settings SET client_rules_updated_at=greatest(`+nextClientTime+`,
		date_trunc('second',$3::timestamptz)+interval '1 second'),
		client_rules=CASE WHEN $1 THEN $2 ELSE client_rules END,
		client_rules_revision=client_rules_revision+CASE WHEN $1 THEN 1 ELSE 0 END`, changed, rules, legacyChangedAt)
	return err
}

func (s *Store) PutClientRouting(ctx context.Context, rules json.RawMessage, revision int64) (ClientRouting, error) {
	var cr ClientRouting
	err := s.withTx(ctx, func(tx pgx.Tx) error {
		active, err := s.lockRouting(ctx, tx, "client")
		if err != nil {
			return err
		}
		var prev []clientroute.Rule
		if err := tx.QueryRow(ctx, `SELECT client_rules,client_rules_revision FROM settings FOR UPDATE`).Scan(&prev, &cr.Revision); err != nil {
			return err
		}
		if cr.Revision != revision {
			return ErrStaleRevision
		}
		if active {
			catalogs, err := geoCatalogs(ctx, tx, "client", true)
			if err != nil {
				return err
			}
			var next []clientroute.Rule
			if err := json.Unmarshal(rules, &next); err != nil {
				return err
			}
			next, err = clientroute.Validate(next, catalogs.ClientTags())
			if err != nil {
				return err
			}
			for i, r := range next {
				next[i].DisabledReason = ""
				if r.Disabled && r.DisabledReason == "missing_geo" && slices.ContainsFunc(prev, func(old clientroute.Rule) bool {
					return old.Disabled && old.DisabledReason == "missing_geo" && slices.Equal(old.Domain, r.Domain) && slices.Equal(old.IP, r.IP)
				}) {
					next[i].DisabledReason = "missing_geo"
				}
			}
			rules, err = json.Marshal(next)
			if err != nil {
				return err
			}
		}
		return tx.QueryRow(ctx, `UPDATE settings SET client_rules=$1,client_rules_revision=client_rules_revision+1,client_rules_updated_at=`+nextClientTime+`
			RETURNING client_rules,client_rules_revision,client_rules_updated_at`, rules).
			Scan(&cr.Rules, &cr.Revision, &cr.UpdatedAt)
	})
	return cr, err
}

func (s *Store) GetClientGeoTags(ctx context.Context) (json.RawMessage, error) {
	var raw json.RawMessage
	err := s.pool.QueryRow(ctx, `SELECT client_geo_tags FROM settings`).Scan(&raw)
	return raw, err
}

func (s *Store) PutClientGeoTags(ctx context.Context, tags json.RawMessage) error {
	return s.withTx(ctx, func(tx pgx.Tx) error {
		active, err := lockGeo(ctx, tx, "client")
		if err != nil {
			return err
		}
		return putClientGeoTags(ctx, tx, tags, active)
	})
}

func putClientGeoTags(ctx context.Context, tx pgx.Tx, tags json.RawMessage, active bool) error {
	changed := false
	if active {
		var prev, next *clientroute.Tags
		var rules []clientroute.Rule
		if err := tx.QueryRow(ctx, `SELECT client_geo_tags,client_rules FROM settings FOR UPDATE`).Scan(&prev, &rules); err != nil {
			return err
		}
		if err := json.Unmarshal(tags, &next); err != nil {
			return err
		}
		for _, r := range rules {
			if !r.Disabled && (len(prev.Missing(r)) == 0) != (len(next.Missing(r)) == 0) {
				changed = true
				break
			}
		}
	}
	_, err := tx.Exec(ctx, `UPDATE settings SET client_geo_tags=$1,client_srs_checked_at=now(),client_srs_error='',
			client_rules_updated_at=CASE WHEN $2 THEN `+nextClientTime+` ELSE client_rules_updated_at END`, tags, changed)
	return err
}
