package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	return TestEmptyPool(t)
}

func TestApplyMigrations(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public;`); err != nil {
		t.Fatal(err)
	}
	if err := ApplyMigrations(ctx, pool); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.tables WHERE table_schema='public' AND table_name <> 'schema_migrations'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 48 {
		t.Fatalf("tables = %d, want 48", count)
	}
}

func TestMigration031MonitorWatch(t *testing.T) {
	pool := testPool(t)
	ctx := t.Context()
	m, closeDB, err := newMigrator(pool)
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	if err := m.Migrate(30); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO services(cert_cn,role,version,last_seen) VALUES('monitor','monitor','v1',now())`); err != nil {
		t.Fatal(err)
	}
	for _, step := range []int{1, -1, 1} {
		if err := m.Steps(step); err != nil {
			t.Fatal(err)
		}
		for _, table := range []string{"monitor_watch", "monitor_watch_events", "monitor_watch_delivery"} {
			if tableExists(t, pool, table) != (step == 1) {
				t.Fatalf("unexpected %s after step %d", table, step)
			}
		}
		var version string
		if err := pool.QueryRow(ctx, `SELECT version FROM services WHERE cert_cn='monitor'`).Scan(&version); err != nil || version != "v1" {
			t.Fatalf("legacy heartbeat: %q, %v", version, err)
		}
		if step == 1 {
			var count int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM monitor_watch_events`).Scan(&count); err != nil || count != 0 {
				t.Fatalf("unexpected watch events: %d, %v", count, err)
			}
		}
	}
}

func TestMigration030ServiceActivity(t *testing.T) {
	pool := testPool(t)
	ctx := t.Context()
	m, closeDB, err := newMigrator(pool)
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	if err := m.Migrate(29); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO services (cert_cn, role, version, last_seen) VALUES ('old','bot','v1',now())`); err != nil {
		t.Fatal(err)
	}
	for _, step := range []int{1, -1, 1} {
		if err := m.Steps(step); err != nil {
			t.Fatal(err)
		}
		if tableExists(t, pool, "service_activity") != (step == 1) {
			t.Fatalf("unexpected service_activity after step %d", step)
		}
		var version string
		if err := pool.QueryRow(ctx, `SELECT version FROM services WHERE cert_cn='old'`).Scan(&version); err != nil || version != "v1" {
			t.Fatalf("legacy heartbeat: %q, %v", version, err)
		}
		if step == 1 {
			var count int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM service_activity`).Scan(&count); err != nil || count != 0 {
				t.Fatalf("migration invented activity: %d, %v", count, err)
			}
		}
	}
}

func TestGeoMigration(t *testing.T) {
	pool := testPool(t)
	ctx := t.Context()
	m, closeDB, err := newMigrator(pool)
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	if err := m.Migrate(28); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO geo_sources (name, kind, url, sha256_url) VALUES
			('local', 'domain', 'https://example.org/a.dat', 'https://example.org/a.sha'),
			('extra', 'ip', 'https://example.org/b.dat', '');
		INSERT INTO routing_profiles (name, doc, revision)
			VALUES ('p', '{"rules":[{"domain":["local:abc","geosite:xyz"],"outbound":"block"}]}', 7);
		INSERT INTO nodes (name, cert_cn, profile_id, users_version) SELECT 'n','n',id,42 FROM routing_profiles;
		UPDATE settings SET client_geo_tags='{"geosite":["abc"],"geoip":["ru"],"release":"r1"}',
			client_rules='[{"action":"direct","ip":["geoip:ru"]}]', client_rules_revision=6`); err != nil {
		t.Fatal(err)
	}
	legacy := func() string {
		t.Helper()
		var data string
		err := pool.QueryRow(ctx, `SELECT jsonb_build_array(
			(SELECT jsonb_agg(jsonb_build_array(id,name,kind,url,sha256_url,created_at,updated_at) ORDER BY id)
			 FROM geo_sources WHERE name IN ('local','extra')),
			p, n.id, n.profile_id, n.users_version, s.client_geo_tags, s.client_rules, s.client_rules_revision)::text
			FROM nodes n JOIN routing_profiles p ON p.id=n.profile_id CROSS JOIN settings s`).Scan(&data)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	before := legacy()
	if err := m.Steps(1); err != nil {
		t.Fatal(err)
	}
	if legacy() != before {
		t.Fatal("029 changed legacy sources, assignments, profiles or client routing")
	}
	var slots []string
	err = pool.QueryRow(ctx, `SELECT array_agg(scope||':'||name||':'||kind ORDER BY scope,name)
		FROM geo_sources WHERE url='https://github.com/runetfreedom/russia-v2ray-rules-dat/releases/latest/download/'||name||'.dat'
		AND sha256_url=url||'.sha256sum' AND label<>'' AND active_id IS NULL AND checked_at IS NULL`).Scan(&slots)
	if err != nil || !slices.Equal(slots, []string{"client:geoip:ip", "client:geosite:domain", "server:geoip:ip", "server:geosite:domain"}) {
		t.Fatalf("standard slots = %v, %v", slots, err)
	}
	var jobs, pending int
	err = pool.QueryRow(ctx, `SELECT count(*), (SELECT count(*) FROM geo_scopes WHERE activated_at IS NULL)
		FROM geo_jobs j JOIN geo_sources g ON g.id=j.source_id
		WHERE j.operation='initial' AND j.state='queued' AND j.expected_revision=g.revision
		AND j.url=g.url AND j.sha256_url=g.sha256_url`).Scan(&jobs, &pending)
	if err != nil || jobs != 6 || pending != 2 {
		t.Fatalf("initial jobs = %d, pending scopes = %d, %v", jobs, pending, err)
	}
	s := NewStore(pool)
	custom, err := s.ListGeoSources(ctx)
	if err != nil || len(custom) != 2 || custom[0].Name != "extra" || custom[1].Name != "local" {
		t.Fatalf("legacy sources = %+v, %v", custom, err)
	}
	var id int64
	if err := pool.QueryRow(ctx, `SELECT id FROM geo_sources WHERE scope='server' AND name='geoip'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetGeoSource(ctx, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("legacy read standard: %v", err)
	}
	if _, err := s.UpdateGeoSource(ctx, GeoSource{ID: id, Name: "renamed", Kind: "ip", URL: "https://example.org"}, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("legacy update standard: %v", err)
	}
	if err := s.DeleteGeoSource(ctx, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("legacy delete standard: %v", err)
	}
	for _, q := range []string{
		`INSERT INTO geo_sources(scope,name,kind,label,url) VALUES ('client','extra','ip','test','https://example.org')`,
		`UPDATE geo_sources SET kind='ip' WHERE name='geosite'`,
		`DELETE FROM geo_sources WHERE name='geoip'`,
	} {
		if _, err := pool.Exec(ctx, q); err == nil {
			t.Fatalf("accepted %s", q)
		}
	}
	if err := m.Steps(-1); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM geo_sources`).Scan(&n); err != nil || n != 2 || legacy() != before {
		t.Fatalf("rollback: sources=%d, %v", n, err)
	}
	if err := m.Steps(1); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE geo_scopes SET activated_at=now() WHERE scope='client'`); err != nil {
		t.Fatal(err)
	}
	if err := m.Steps(-1); err == nil || !strings.Contains(err.Error(), "restore") {
		t.Fatalf("rollback after activation: %v", err)
	}
}

func TestMigration028KeepsSelfstealAndRefreshesAffectedNodes(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	m, closeDB, err := newMigrator(pool)
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	if err := m.Migrate(27); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO nodes (cert_cn, name) VALUES ('source','source'), ('target','target'), ('other','other');
		INSERT INTO node_links (from_node_id, to_node_id, key_uuid)
			SELECT a.id, b.id, 'link' FROM nodes a, nodes b WHERE a.name='source' AND b.name='target';
		INSERT INTO node_inbounds (node_id, tag, port, protocol, transport, security, settings)
			SELECT id, 'local', 443, 'vless', 'tcp', 'reality', '{"dest":"selfsteal","private_key":"keep","server_names":["local.example.com"],"short_ids":["ab12"]}'
			FROM nodes WHERE name='target';
		INSERT INTO location_groups (name) VALUES ('legacy');
		INSERT INTO group_inbounds (group_id, inbound_id)
			SELECT g.id, i.id FROM location_groups g, node_inbounds i WHERE g.name='legacy';
		INSERT INTO plans (name, price_rub, period_days, location_group_id)
			SELECT 'legacy', 100, 30, id FROM location_groups WHERE name='legacy';
		INSERT INTO plan_pools (plan_id, position, name) SELECT id, 0, 'saved' FROM plans WHERE name='legacy';
		INSERT INTO plan_pool_inbounds (plan_id, pool_id, inbound_id)
			SELECT pp.plan_id, pp.id, i.id FROM plan_pools pp, node_inbounds i WHERE pp.name='saved';
		UPDATE nodes SET users_version=42, agent_selfsteal=true, agent_tcp_selfsteal=true`); err != nil {
		t.Fatal(err)
	}
	snapshot := func() string {
		t.Helper()
		var saved string
		err := pool.QueryRow(ctx, `
			SELECT jsonb_build_array(i.id, i.settings, pi.plan_id, pi.pool_id, l.from_node_id, l.to_node_id, l.key_uuid)::text
			FROM node_inbounds i JOIN plan_inbounds pi ON pi.inbound_id=i.id
			JOIN node_links l ON l.to_node_id=i.node_id WHERE i.tag='local' AND pi.pool_id IS NOT NULL`).Scan(&saved)
		if err != nil {
			t.Fatal(err)
		}
		return saved
	}
	before := snapshot()
	if err := m.Steps(1); err != nil {
		t.Fatal(err)
	}
	if snapshot() != before {
		t.Fatal("upgrade changed the saved inbound, pool or cascade")
	}
	var changed []string
	if err := pool.QueryRow(ctx, `SELECT ARRAY(SELECT name FROM nodes WHERE users_version <> 42 ORDER BY name)`).Scan(&changed); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(changed, []string{"source", "target"}) {
		t.Fatalf("nodes requesting a fresh sync: %v", changed)
	}
	var advertised bool
	if err := pool.QueryRow(ctx, `SELECT bool_or(agent_selfsteal OR agent_tcp_selfsteal) FROM nodes`).Scan(&advertised); err != nil || advertised {
		t.Fatalf("v0.6.0 rollback: advertised = %v, err = %v", advertised, err)
	}
	if err := m.Steps(-1); err != nil {
		t.Fatal(err)
	}
	if snapshot() != before {
		t.Fatal("rollback changed the saved inbound, pool or cascade")
	}
	if !columnExists(t, pool, "nodes", "agent_selfsteal") || !columnExists(t, pool, "nodes", "agent_tcp_selfsteal") {
		t.Fatal("rollback lost capability columns")
	}
	if err := m.Steps(1); err != nil {
		t.Fatal(err)
	}
}

func TestStartupAfterBinaryRollbackRefreshesLegacyNodesOnce(t *testing.T) {
	pool := TestMigratedPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		INSERT INTO nodes (cert_cn, name) VALUES ('source','source'), ('target','target');
		INSERT INTO node_links (from_node_id, to_node_id, key_uuid)
			SELECT a.id, b.id, 'link' FROM nodes a, nodes b WHERE a.name='source' AND b.name='target';
		INSERT INTO node_inbounds (node_id, tag, port, protocol, transport, security, settings)
			SELECT id, 'local', 443, 'vless', 'tcp', 'reality', '{"dest":"selfsteal"}'
			FROM nodes WHERE name='target';
		UPDATE nodes SET users_version=42, agent_selfsteal=(name='target')`); err != nil {
		t.Fatal(err)
	}
	var versions []int64
	for range 2 {
		if err := ApplyMigrations(ctx, pool); err != nil {
			t.Fatal(err)
		}
		var got []int64
		if err := pool.QueryRow(ctx, `SELECT array_agg(users_version ORDER BY id) FROM nodes WHERE NOT agent_selfsteal`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 || slices.Contains(got, 42) || versions != nil && !slices.Equal(versions, got) {
			t.Fatalf("versions = %v, previous = %v", got, versions)
		}
		versions = got
	}
}

func TestApplyMigrationsIdempotent(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public;`); err != nil {
		t.Fatal(err)
	}
	if err := ApplyMigrations(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := ApplyMigrations(ctx, pool); err != nil {
		t.Fatal(err)
	}
}

func tableExists(t *testing.T, pool *pgxpool.Pool, name string) bool {
	t.Helper()
	var exists bool
	if err := pool.QueryRow(context.Background(), `SELECT to_regclass($1) IS NOT NULL`, name).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	return exists
}

func TestMigration003DownAndUpAgain(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public;`); err != nil {
		t.Fatal(err)
	}
	if err := ApplyMigrations(ctx, pool); err != nil {
		t.Fatal(err)
	}
	m, closeDB, err := newMigrator(pool)
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	if err := m.Migrate(2); err != nil {
		t.Fatalf("down to 002: %v", err)
	}
	if tableExists(t, pool, "traffic_batches") {
		t.Fatal("traffic_batches survived down migration")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO nodes (cert_cn, name) VALUES ('n1', 'n1')`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO users (telegram_id, sub_token) VALUES (1, 't1')`); err != nil {
		t.Fatalf("bump after down must work without next_users_version: %v", err)
	}
	var v int64
	if err := pool.QueryRow(ctx, `SELECT users_version FROM nodes WHERE cert_cn = 'n1'`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	if v != 1 {
		t.Fatalf("version after down = %d, want 1 (+1 counter)", v)
	}
	if err := m.Up(); err != nil {
		t.Fatalf("up from 002 again: %v", err)
	}
	if !tableExists(t, pool, "traffic_batches") {
		t.Fatal("traffic_batches missing after up")
	}
}

func columnExists(t *testing.T, pool *pgxpool.Pool, table, column string) bool {
	t.Helper()
	var exists bool
	if err := pool.QueryRow(context.Background(),
		`SELECT EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = $1 AND column_name = $2)`,
		table, column).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	return exists
}

func TestMigration004DownAndUpAgain(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public;`); err != nil {
		t.Fatal(err)
	}
	if err := ApplyMigrations(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if columnExists(t, pool, "nodes", "config") || !columnExists(t, pool, "nodes", "address") || !columnExists(t, pool, "nodes", "config_error") ||
		!columnExists(t, pool, "devices", "device_os") || !columnExists(t, pool, "devices", "device_model") {
		t.Fatal("004 did not reshape nodes and devices")
	}
	m, closeDB, err := newMigrator(pool)
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	if err := m.Migrate(3); err != nil {
		t.Fatalf("down to 003: %v", err)
	}
	if tableExists(t, pool, "node_inbounds") || columnExists(t, pool, "nodes", "address") || !columnExists(t, pool, "nodes", "config") ||
		columnExists(t, pool, "devices", "device_os") {
		t.Fatal("down 004 did not restore nodes and devices")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO nodes (cert_cn, name) VALUES ('n1', 'n1')`); err != nil {
		t.Fatal(err)
	}
	var before, after int64
	if err := pool.QueryRow(ctx, `SELECT users_version FROM nodes WHERE cert_cn = 'n1'`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE nodes SET config = '{"a":1}' WHERE cert_cn = 'n1'`); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT users_version FROM nodes WHERE cert_cn = 'n1'`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after <= before {
		t.Fatalf("config bump trigger not restored by down: %d -> %d", before, after)
	}
	if err := m.Up(); err != nil {
		t.Fatalf("up from 003 again: %v", err)
	}
	if !tableExists(t, pool, "node_inbounds") || columnExists(t, pool, "nodes", "config") {
		t.Fatal("up 004 again did not reshape nodes")
	}
}

func TestMigration005DownAndUpAgain(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public;`); err != nil {
		t.Fatal(err)
	}
	m, closeDB, err := newMigrator(pool)
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	if err := m.Steps(4); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO nodes (cert_cn, name) VALUES ('n1', 'n1')`,
		`INSERT INTO plans (name, price_rub, period_days) VALUES ('p', 1, 30)`,
		`INSERT INTO users (telegram_id, sub_token, status) VALUES (1, 't1', 'expired_traffic')`,
		`INSERT INTO user_keys (user_id, uuid) VALUES (1, 'k1')`,
		`INSERT INTO subscriptions (user_id, plan_id, starts_at, expires_at) VALUES (1, 1, now(), now() + interval '30 days')`,
		`INSERT INTO traffic_deltas (node_id, key_uuid, bytes_up, bytes_down) VALUES (1, 'k1', 5, 5)`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := m.Steps(1); err != nil {
		t.Fatalf("up 005: %v", err)
	}
	var status string
	var owner *int64
	if err := pool.QueryRow(ctx, `SELECT (SELECT status FROM users WHERE id = 1), (SELECT user_id FROM traffic_deltas LIMIT 1)`).Scan(&status, &owner); err != nil {
		t.Fatal(err)
	}
	if status != "active" || owner == nil || *owner != 1 {
		t.Fatalf("status = %q, delta owner = %v", status, owner)
	}
	if _, err := pool.Exec(ctx, `UPDATE user_keys SET revoked_at = now() WHERE uuid = 'k1'`); err != nil {
		t.Fatal(err)
	}
	if err := m.Steps(-1); err != nil {
		t.Fatalf("down 005: %v", err)
	}
	if columnExists(t, pool, "user_keys", "revoked_at") || columnExists(t, pool, "traffic_deltas", "user_id") {
		t.Fatal("down 005 left its columns")
	}
	var keys int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM user_keys`).Scan(&keys); err != nil || keys != 0 {
		t.Fatalf("revoked key survived down 005: %d, %v", keys, err)
	}
	var before, after int64
	if err := pool.QueryRow(ctx, `SELECT users_version FROM nodes WHERE id = 1`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE subscriptions SET traffic_used_bytes = 7`); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT users_version FROM nodes WHERE id = 1`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after <= before {
		t.Fatal("down 005 did not restore the old subscriptions trigger")
	}
	if err := m.Steps(1); err != nil {
		t.Fatalf("up 005 again: %v", err)
	}
}

func TestMigration005DownKeepsLimitsForQueuedPeriods(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public;`); err != nil {
		t.Fatal(err)
	}
	m, closeDB, err := newMigrator(pool)
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	if err := m.Migrate(17); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO location_groups (name) VALUES ('g')`,
		`INSERT INTO plans (name, price_rub, period_days, traffic_limit_bytes, location_group_id) SELECT 'p', 1, 30, 1000, id FROM location_groups`,
		`INSERT INTO users (telegram_id, sub_token, status) VALUES (1, 't1', 'active'), (2, 't2', 'active')`,
		`INSERT INTO subscriptions (user_id, plan_id, starts_at, expires_at, traffic_used_bytes) VALUES
		     (1, 1, now() - interval '1 day', now() + interval '29 days', 1500),
		     (1, 1, now() + interval '29 days', now() + interval '59 days', 0),
		     (1, 1, now() - interval '40 days', now() - interval '10 days', 700),
		     (2, 1, now() - interval '1 day', now() + interval '29 days', 300),
		     (2, 1, now() + interval '29 days', now() + interval '59 days', 0)`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := m.Migrate(4); err != nil {
		t.Fatalf("down to 004: %v", err)
	}
	type row struct {
		starts, expires string
		used            int64
	}
	for user, want := range map[int]struct {
		status string
		used   int64
	}{1: {"expired_traffic", 1500}, 2: {"active", 300}} {
		var status string
		var live int
		var r row
		if err := pool.QueryRow(ctx, `SELECT status FROM users WHERE id = $1`, user).Scan(&status); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(ctx,
			`SELECT count(*), min(starts_at)::date::text, max(expires_at)::date::text, max(traffic_used_bytes)
			 FROM subscriptions WHERE user_id = $1 AND NOT canceled AND expires_at > now()`, user).Scan(&live, &r.starts, &r.expires, &r.used); err != nil {
			t.Fatal(err)
		}
		var wantStart, wantEnd string
		if err := pool.QueryRow(ctx, `SELECT (now() - interval '1 day')::date::text, (now() + interval '59 days')::date::text`).Scan(&wantStart, &wantEnd); err != nil {
			t.Fatal(err)
		}
		if status != want.status || live != 1 || r.starts != wantStart || r.expires != wantEnd || r.used != want.used {
			t.Fatalf("user %d after down: status %q, live rows %d, %+v; want %s, one row %s..%s used %d", user, status, live, r, want.status, wantStart, wantEnd, want.used)
		}
	}
	if err := m.Up(); err != nil {
		t.Fatalf("up from 004 again: %v", err)
	}
}

func TestMigration006DownAndUpAgain(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public;`); err != nil {
		t.Fatal(err)
	}
	m, closeDB, err := newMigrator(pool)
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	if err := m.Steps(5); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO plans (name, price_rub, period_days) VALUES ('p', 1, 30)`,
		`INSERT INTO users (telegram_id, sub_token) VALUES (1, 't1')`,
		`INSERT INTO payments (payment_id, user_id, plan_id, amount_rub, status) VALUES ('old-ok', 1, 1, 1, 'succeeded'), ('old-wait', 1, 1, 1, 'pending')`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := m.Steps(1); err != nil {
		t.Fatalf("up 006: %v", err)
	}
	var source string
	var paid bool
	var onSale bool
	if err := pool.QueryRow(ctx, `SELECT source, paid_at IS NOT NULL, (SELECT on_sale FROM plans WHERE id = 1) FROM payments WHERE payment_id = 'old-ok'`).Scan(&source, &paid, &onSale); err != nil {
		t.Fatal(err)
	}
	if source != "manual" || !paid || !onSale {
		t.Fatalf("old payment after up 006: source %q, paid %v, plan on sale %v", source, paid, onSale)
	}
	if _, err := pool.Exec(ctx, `UPDATE payments SET status = 'weird' WHERE payment_id = 'old-wait'`); err == nil {
		t.Fatal("unknown payment status accepted")
	}
	if _, err := pool.Exec(ctx, `UPDATE payments SET source = 'cash' WHERE payment_id = 'old-wait'`); err == nil {
		t.Fatal("unknown payment source accepted")
	}
	if err := m.Steps(-1); err != nil {
		t.Fatalf("down 006: %v", err)
	}
	for _, c := range [][2]string{{"payments", "source"}, {"payments", "confirmation_url"}, {"payments", "paid_at"}, {"plans", "on_sale"}} {
		if columnExists(t, pool, c[0], c[1]) {
			t.Fatalf("down 006 left %s.%s", c[0], c[1])
		}
	}
	if err := m.Steps(1); err != nil {
		t.Fatalf("up 006 again: %v", err)
	}
}

func TestMigration007DownAndUpAgain(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public;`); err != nil {
		t.Fatal(err)
	}
	m, closeDB, err := newMigrator(pool)
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	if err := m.Steps(6); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO plans (name, price_rub, period_days, device_limit) VALUES ('limited', 1, 30, 3)`,
		`INSERT INTO plans (name, price_rub, period_days) VALUES ('open', 1, 30)`,
		`INSERT INTO users (telegram_id, sub_token) VALUES (1, 't1')`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := m.Steps(1); err != nil {
		t.Fatalf("up 007: %v", err)
	}
	var limitedHWID, openHWID, trial bool
	var visibility string
	if err := pool.QueryRow(ctx,
		`SELECT (SELECT hwid_required FROM plans WHERE name = 'limited'), (SELECT hwid_required FROM plans WHERE name = 'open'),
		        (SELECT trial FROM plans WHERE name = 'open'), (SELECT visibility FROM plans WHERE name = 'open')`).
		Scan(&limitedHWID, &openHWID, &trial, &visibility); err != nil {
		t.Fatal(err)
	}
	if !limitedHWID || openHWID || trial || visibility != "public" {
		t.Fatalf("after up 007: limited hwid %v, open hwid %v, trial %v, visibility %q", limitedHWID, openHWID, trial, visibility)
	}
	for _, q := range []string{
		`UPDATE plans SET hwid_required = FALSE WHERE name = 'limited'`,
		`UPDATE plans SET trial = TRUE WHERE name = 'open'`,
		`UPDATE plans SET visibility = 'secret' WHERE name = 'open'`,
	} {
		if _, err := pool.Exec(ctx, q); err == nil {
			t.Fatalf("accepted: %s", q)
		}
	}
	if _, err := pool.Exec(ctx, `INSERT INTO plans (name, price_rub, period_days, trial) VALUES ('t1', 0, 3, TRUE)`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO plans (name, price_rub, period_days, trial) VALUES ('t2', 0, 3, TRUE)`); err == nil {
		t.Fatal("second trial on sale accepted")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO plans (name, price_rub, period_days, trial, on_sale) VALUES ('t3', 0, 3, TRUE, FALSE)`); err != nil {
		t.Fatalf("trial off sale rejected: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO plans (name, price_rub, period_days, visibility) VALUES ('vip', 99, 30, 'private')`); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"trials", "trial_devices", "plan_invites", "plan_access", "traffic_daily"} {
		if !tableExists(t, pool, table) {
			t.Fatalf("up 007 did not create %s", table)
		}
	}
	if err := m.Steps(-1); err != nil {
		t.Fatalf("down 007: %v", err)
	}
	var vipOnSale, openOnSale bool
	if err := pool.QueryRow(ctx, `SELECT (SELECT on_sale FROM plans WHERE name = 'vip'), (SELECT on_sale FROM plans WHERE name = 'open')`).Scan(&vipOnSale, &openOnSale); err != nil {
		t.Fatal(err)
	}
	if vipOnSale || !openOnSale {
		t.Fatalf("after down 007: private plan on sale %v, public plan on sale %v", vipOnSale, openOnSale)
	}
	for _, c := range []string{"hwid_required", "trial", "visibility"} {
		if columnExists(t, pool, "plans", c) {
			t.Fatalf("down 007 left plans.%s", c)
		}
	}
	for _, table := range []string{"trials", "trial_devices", "plan_invites", "plan_access", "traffic_daily"} {
		if tableExists(t, pool, table) {
			t.Fatalf("down 007 left %s", table)
		}
	}
	if err := m.Steps(1); err != nil {
		t.Fatalf("up 007 again: %v", err)
	}
}

func nodesVersion(t *testing.T, pool *pgxpool.Pool) int64 {
	t.Helper()
	var v int64
	if err := pool.QueryRow(context.Background(), `SELECT users_version FROM nodes WHERE cert_cn = 'n1'`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestMigration008DownAndUpAgain(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public;`); err != nil {
		t.Fatal(err)
	}
	m, closeDB, err := newMigrator(pool)
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	if err := m.Steps(7); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO nodes (cert_cn, name) VALUES ('n1', 'n1')`,
		`INSERT INTO plans (name, price_rub, period_days, traffic_limit_bytes) VALUES ('p', 1, 30, 100)`,
		`INSERT INTO users (telegram_id, sub_token) VALUES (1, 't1')`,
		`INSERT INTO subscriptions (user_id, plan_id, starts_at, expires_at) VALUES (1, 1, now(), now() + interval '30 days')`,
		`INSERT INTO payments (payment_id, user_id, plan_id, amount_rub, status) VALUES ('pay-1', 1, 1, 1, 'succeeded')`,
		`INSERT INTO payments (payment_id, user_id, plan_id, amount_rub, status) VALUES ('pay-2', 1, 1, 1, 'mismatch')`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := m.Steps(1); err != nil {
		t.Fatalf("up 008: %v", err)
	}
	for _, c := range [][2]string{{"users", "banned_at"}, {"users", "ban_reason"}, {"subscriptions", "traffic_bonus_bytes"},
		{"payments", "period_id"}, {"payments", "note"}, {"payments", "refunded_at"}} {
		if !columnExists(t, pool, c[0], c[1]) {
			t.Fatalf("up 008 did not add %s.%s", c[0], c[1])
		}
	}
	if !tableExists(t, pool, "admin_audit") {
		t.Fatal("up 008 did not create admin_audit")
	}
	for _, q := range []string{
		`UPDATE users SET status = 'weird' WHERE id = 1`,
		`UPDATE subscriptions SET traffic_bonus_bytes = -1 WHERE id = 1`,
		`UPDATE payments SET status = 'lost' WHERE payment_id = 'pay-1'`,
	} {
		if _, err := pool.Exec(ctx, q); err == nil {
			t.Fatalf("accepted: %s", q)
		}
	}
	for _, q := range []string{
		`UPDATE users SET status = 'banned', banned_at = now() WHERE id = 1`,
		`UPDATE payments SET status = 'refunded', refunded_at = now(), period_id = 1 WHERE payment_id = 'pay-1'`,
		`UPDATE payments SET status = 'rejected', note = 'bad amount' WHERE payment_id = 'pay-2'`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	before := nodesVersion(t, pool)
	if _, err := pool.Exec(ctx, `UPDATE plans SET name = 'renamed', on_sale = FALSE, visibility = 'private' WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if v := nodesVersion(t, pool); v != before {
		t.Fatalf("renaming a plan bumped nodes: %d -> %d", before, v)
	}
	if _, err := pool.Exec(ctx, `UPDATE plans SET traffic_limit_bytes = traffic_limit_bytes WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if v := nodesVersion(t, pool); v != before {
		t.Fatalf("unchanged limit bumped nodes: %d -> %d", before, v)
	}
	if _, err := pool.Exec(ctx, `UPDATE plans SET traffic_limit_bytes = 200 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	afterLimit := nodesVersion(t, pool)
	if afterLimit == before {
		t.Fatal("changing traffic limit did not bump nodes")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO location_groups (name) VALUES ('g')`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE plans SET location_group_id = 1 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	afterGroup := nodesVersion(t, pool)
	if afterGroup == afterLimit {
		t.Fatal("changing plan group did not bump nodes")
	}
	if _, err := pool.Exec(ctx, `UPDATE subscriptions SET traffic_bonus_bytes = 50 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if nodesVersion(t, pool) == afterGroup {
		t.Fatal("traffic bonus did not bump nodes")
	}
	if !tableExists(t, pool, "idx_payments_period") {
		t.Fatal("up 008 did not index payments.period_id")
	}
	beforeDown := nodesVersion(t, pool)
	if err := m.Steps(-1); err != nil {
		t.Fatalf("down 008: %v", err)
	}
	if nodesVersion(t, pool) == beforeDown {
		t.Fatal("down 008 did not bump the nodes after dropping the bonuses")
	}
	var status1, status2, userStatus string
	if err := pool.QueryRow(ctx,
		`SELECT (SELECT status FROM payments WHERE payment_id = 'pay-1'), (SELECT status FROM payments WHERE payment_id = 'pay-2'),
		        (SELECT status FROM users WHERE id = 1)`).Scan(&status1, &status2, &userStatus); err != nil {
		t.Fatal(err)
	}
	if status1 != "canceled" || status2 != "canceled" || userStatus != "banned" {
		t.Fatalf("after down 008: payments %q %q, user %q", status1, status2, userStatus)
	}
	for _, c := range [][2]string{{"users", "banned_at"}, {"users", "ban_reason"}, {"subscriptions", "traffic_bonus_bytes"},
		{"payments", "period_id"}, {"payments", "note"}, {"payments", "refunded_at"}} {
		if columnExists(t, pool, c[0], c[1]) {
			t.Fatalf("down 008 left %s.%s", c[0], c[1])
		}
	}
	if tableExists(t, pool, "admin_audit") {
		t.Fatal("down 008 left admin_audit")
	}
	before = nodesVersion(t, pool)
	if _, err := pool.Exec(ctx, `UPDATE plans SET name = 'again' WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if nodesVersion(t, pool) == before {
		t.Fatal("down 008 did not restore the plans trigger")
	}
	if err := m.Steps(1); err != nil {
		t.Fatalf("up 008 again: %v", err)
	}
}

func TestMigration009DownAndUpAgain(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public;`); err != nil {
		t.Fatal(err)
	}
	m, closeDB, err := newMigrator(pool)
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	if err := m.Steps(8); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO nodes (cert_cn, name) VALUES ('n1', 'n1')`,
		`INSERT INTO users (telegram_id, sub_token) VALUES (1, 't1')`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := m.Steps(1); err != nil {
		t.Fatalf("up 009: %v", err)
	}
	for _, name := range []string{"telegram_profiles", "settings", "idx_traffic_daily_node_day"} {
		if !tableExists(t, pool, name) {
			t.Fatalf("up 009 did not create %s", name)
		}
	}
	var title, support string
	if err := pool.QueryRow(ctx, `SELECT subs_title, subs_support_url FROM settings`).Scan(&title, &support); err != nil {
		t.Fatal(err)
	}
	if title != "Sylph" || support != "" {
		t.Fatalf("default settings = %q %q", title, support)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO settings (id) VALUES (FALSE)`); err == nil {
		t.Fatal("a second settings row was accepted")
	}
	before := nodesVersion(t, pool)
	if _, err := pool.Exec(ctx, `INSERT INTO telegram_profiles (user_id, username, first_name) VALUES (1, 'ivan', 'Иван')`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE telegram_profiles SET username = 'ivan2' WHERE user_id = 1`); err != nil {
		t.Fatal(err)
	}
	if v := nodesVersion(t, pool); v != before {
		t.Fatalf("a telegram profile bumped nodes: %d -> %d", before, v)
	}
	if err := m.Steps(-1); err != nil {
		t.Fatalf("down 009: %v", err)
	}
	for _, name := range []string{"telegram_profiles", "settings", "idx_traffic_daily_node_day"} {
		if tableExists(t, pool, name) {
			t.Fatalf("down 009 left %s", name)
		}
	}
	if err := m.Steps(1); err != nil {
		t.Fatalf("up 009 again: %v", err)
	}
}

func TestMigration010DownAndUpAgain(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public;`); err != nil {
		t.Fatal(err)
	}
	m, closeDB, err := newMigrator(pool)
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	if err := m.Steps(9); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO nodes (cert_cn, name) VALUES ('n1', 'n1'), ('n2', 'n2')`); err != nil {
		t.Fatal(err)
	}
	if err := m.Steps(1); err != nil {
		t.Fatalf("up 010: %v", err)
	}
	for _, name := range []string{"routing_profiles", "node_links", "geo_sources"} {
		if !tableExists(t, pool, name) {
			t.Fatalf("up 010 did not create %s", name)
		}
	}
	for _, c := range [][2]string{{"nodes", "profile_id"}, {"nodes", "geo_status"}, {"nodes", "routing_error"}, {"settings", "geo_generation"}} {
		if !columnExists(t, pool, c[0], c[1]) {
			t.Fatalf("up 010 did not add %s.%s", c[0], c[1])
		}
	}
	if _, err := pool.Exec(ctx, `INSERT INTO routing_profiles (name, doc) VALUES ('p', '{}')`); err != nil {
		t.Fatal(err)
	}
	before := nodesVersion(t, pool)
	var v1, v2 int64
	if err := pool.QueryRow(ctx, `SELECT users_version FROM nodes WHERE cert_cn = 'n2'`).Scan(&v2); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE nodes SET profile_id = 1 WHERE cert_cn = 'n1'`); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT users_version FROM nodes WHERE cert_cn = 'n1'`).Scan(&v1); err != nil {
		t.Fatal(err)
	}
	var after2 int64
	if err := pool.QueryRow(ctx, `SELECT users_version FROM nodes WHERE cert_cn = 'n2'`).Scan(&after2); err != nil {
		t.Fatal(err)
	}
	if v1 <= before || after2 != v2 {
		t.Fatalf("profile change bumped wrong nodes: n1 %d (before %d), n2 %d -> %d", v1, before, v2, after2)
	}
	for _, q := range []string{
		`INSERT INTO node_links (from_node_id, to_node_id, key_uuid) VALUES (1, 1, 'k')`,
		`INSERT INTO geo_sources (name, kind, url) VALUES ('x', 'other', 'https://x.example.com/a.dat')`,
	} {
		if _, err := pool.Exec(ctx, q); err == nil {
			t.Fatalf("accepted: %s", q)
		}
	}
	if err := m.Steps(-1); err != nil {
		t.Fatalf("down 010: %v", err)
	}
	for _, name := range []string{"routing_profiles", "node_links", "geo_sources"} {
		if tableExists(t, pool, name) {
			t.Fatalf("down 010 left %s", name)
		}
	}
	if columnExists(t, pool, "nodes", "profile_id") || columnExists(t, pool, "settings", "geo_generation") {
		t.Fatal("down 010 left columns")
	}
	if err := m.Steps(1); err != nil {
		t.Fatalf("up 010 again: %v", err)
	}
}

func TestMigration011DownAndUpAgain(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public;`); err != nil {
		t.Fatal(err)
	}
	m, closeDB, err := newMigrator(pool)
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	if err := m.Steps(10); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO nodes (cert_cn, name) VALUES ('n1', 'n1')`); err != nil {
		t.Fatal(err)
	}
	if err := m.Steps(1); err != nil {
		t.Fatalf("up 011: %v", err)
	}
	for _, name := range []string{"services", "health_marks"} {
		if !tableExists(t, pool, name) {
			t.Fatalf("up 011 did not create %s", name)
		}
	}
	if !columnExists(t, pool, "nodes", "cert_not_after") {
		t.Fatal("up 011 did not add nodes.cert_not_after")
	}
	before := nodesVersion(t, pool)
	for _, q := range []string{
		`UPDATE nodes SET cert_not_after = now() + interval '1 year' WHERE cert_cn = 'n1'`,
		`INSERT INTO services (cert_cn, role, last_seen) VALUES ('bot', 'bot', now())`,
		`INSERT INTO health_marks (name, ok_at) VALUES ('cron_expire', now())`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if v := nodesVersion(t, pool); v != before {
		t.Fatalf("monitoring writes bumped nodes: %d -> %d", before, v)
	}
	for _, q := range []string{
		`INSERT INTO services (cert_cn, role, last_seen) VALUES ('x', 'admin', now())`,
		`INSERT INTO health_marks (name) VALUES ('unknown')`,
	} {
		if _, err := pool.Exec(ctx, q); err == nil {
			t.Fatalf("accepted: %s", q)
		}
	}
	if err := m.Steps(-1); err != nil {
		t.Fatalf("down 011: %v", err)
	}
	for _, name := range []string{"services", "health_marks"} {
		if tableExists(t, pool, name) {
			t.Fatalf("down 011 left %s", name)
		}
	}
	if columnExists(t, pool, "nodes", "cert_not_after") {
		t.Fatal("down 011 left nodes.cert_not_after")
	}
	if err := m.Steps(1); err != nil {
		t.Fatalf("up 011 again: %v", err)
	}
}

func TestMigration012DownAndUpAgain(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public;`); err != nil {
		t.Fatal(err)
	}
	m, closeDB, err := newMigrator(pool)
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	if err := m.Steps(11); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE settings SET subs_title = 'Нора'`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO users (telegram_id, sub_token) VALUES (1, 'tok')`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO nodes (cert_cn, name) VALUES ('n1', 'n1')`); err != nil {
		t.Fatal(err)
	}
	if err := m.Steps(1); err != nil {
		t.Fatalf("up 012: %v", err)
	}
	if !tableExists(t, pool, "notifications_sent") || !columnExists(t, pool, "subscriptions", "closed_manually") {
		t.Fatal("up 012 did not create notifications_sent or subscriptions.closed_manually")
	}
	var traffic, expiry, trial bool
	var title string
	if err := pool.QueryRow(ctx, `SELECT notify_traffic, notify_expiry, notify_trial, subs_title FROM settings`).Scan(&traffic, &expiry, &trial, &title); err != nil {
		t.Fatal(err)
	}
	if !traffic || !expiry || !trial || title != "Нора" {
		t.Fatalf("settings after 012: %v %v %v %q", traffic, expiry, trial, title)
	}
	before := nodesVersion(t, pool)
	if _, err := pool.Exec(ctx,
		`INSERT INTO notifications_sent (user_id, kind, ref, paid_until, outcome) SELECT id, 'expired', 'r', now(), 'sent' FROM users
		 UNION ALL SELECT id, 'expired', 'rf', now(), 'failed' FROM users`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE settings SET notify_trial = FALSE`); err != nil {
		t.Fatal(err)
	}
	if v := nodesVersion(t, pool); v != before {
		t.Fatalf("notification writes bumped nodes: %d -> %d", before, v)
	}
	for _, q := range []string{
		`INSERT INTO notifications_sent (user_id, kind, ref, paid_until, outcome) SELECT id, 'traffic_50', 'r2', now(), 'sent' FROM users`,
		`INSERT INTO notifications_sent (user_id, kind, ref, paid_until, outcome) SELECT id, 'expired', 'r3', now(), 'maybe' FROM users`,
		`INSERT INTO notifications_sent (user_id, kind, ref, outcome) SELECT id, 'expired', 'r4', 'sent' FROM users`,
		`INSERT INTO notifications_sent (user_id, kind, ref, period_id, paid_until, outcome) SELECT id, 'expired', 'r5', 1, now(), 'sent' FROM users`,
	} {
		if _, err := pool.Exec(ctx, q); err == nil {
			t.Fatalf("accepted: %s", q)
		}
	}
	if err := m.Steps(-1); err != nil {
		t.Fatalf("down 012: %v", err)
	}
	if tableExists(t, pool, "notifications_sent") {
		t.Fatal("down 012 left notifications_sent")
	}
	for _, c := range []string{"notify_traffic", "notify_expiry", "notify_trial"} {
		if columnExists(t, pool, "settings", c) {
			t.Fatalf("down 012 left settings.%s", c)
		}
	}
	if columnExists(t, pool, "subscriptions", "closed_manually") {
		t.Fatal("down 012 left subscriptions.closed_manually")
	}
	if err := m.Steps(1); err != nil {
		t.Fatalf("up 012 again: %v", err)
	}
}

func nodeVersionOf(t *testing.T, pool *pgxpool.Pool, cn string) int64 {
	t.Helper()
	var v int64
	if err := pool.QueryRow(context.Background(), `SELECT users_version FROM nodes WHERE cert_cn = $1`, cn).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestMigration013DownAndUpAgain(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public;`); err != nil {
		t.Fatal(err)
	}
	m, closeDB, err := newMigrator(pool)
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	if err := m.Steps(12); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO users (telegram_id, sub_token) VALUES (1, 'tok1'), (2, 'tok2')`,
		`INSERT INTO nodes (cert_cn, name) VALUES ('n1', 'n1'), ('n2', 'n2')`,
		`INSERT INTO plans (name, price_rub, period_days) VALUES ('p', 100, 30)`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.Steps(1); err != nil {
		t.Fatalf("up 013: %v", err)
	}
	if !tableExists(t, pool, "node_addresses") || !tableExists(t, pool, "address_assignments") || !columnExists(t, pool, "plans", "dedicated_ip") {
		t.Fatal("up 013 did not create node_addresses, address_assignments or plans.dedicated_ip")
	}
	var dedicated bool
	if err := pool.QueryRow(ctx, `SELECT dedicated_ip FROM plans`).Scan(&dedicated); err != nil || dedicated {
		t.Fatalf("existing plan dedicated_ip = %v, %v", dedicated, err)
	}

	bumps := func(t *testing.T, q string, n1, n2 bool) {
		t.Helper()
		b1, b2 := nodeVersionOf(t, pool, "n1"), nodeVersionOf(t, pool, "n2")
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if got := nodeVersionOf(t, pool, "n1") != b1; got != n1 {
			t.Fatalf("%s: n1 bumped = %v, want %v", q, got, n1)
		}
		if got := nodeVersionOf(t, pool, "n2") != b2; got != n2 {
			t.Fatalf("%s: n2 bumped = %v, want %v", q, got, n2)
		}
	}
	n1 := `(SELECT id FROM nodes WHERE cert_cn = 'n1')`
	bumps(t, `INSERT INTO node_addresses (node_id, ip, status) VALUES (`+n1+`, '203.0.113.7', 'ok')`, true, false)
	bumps(t, `UPDATE node_addresses SET last_seen_at = now() + interval '1 minute'`, false, false)
	bumps(t, `UPDATE node_addresses SET status = 'ok', last_seen_at = now(), error = NULL`, false, false)
	bumps(t, `UPDATE node_addresses SET status = 'error', error = 'x'`, true, false)
	bumps(t, `UPDATE node_addresses SET status = 'error', error = 'y'`, false, false)
	bumps(t, `INSERT INTO address_assignments (address_id, node_id, user_id) SELECT id, node_id, (SELECT id FROM users WHERE telegram_id = 1) FROM node_addresses`, true, false)
	bumps(t, `UPDATE address_assignments SET note = 'клиент'`, false, false)
	bumps(t, `UPDATE address_assignments SET user_id = user_id`, false, false)
	bumps(t, `UPDATE address_assignments SET user_id = (SELECT id FROM users WHERE telegram_id = 2)`, true, false)
	bumps(t, `UPDATE address_assignments SET user_id = (SELECT id FROM users WHERE telegram_id = 1)`, true, false)
	bumps(t, `UPDATE plans SET dedicated_ip = TRUE`, true, true)
	bumps(t, `UPDATE plans SET name = 'p2'`, false, false)

	for _, q := range []string{
		`INSERT INTO node_addresses (node_id, ip, status) VALUES (` + n1 + `, '203.0.113.7', 'ok')`,
		`INSERT INTO node_addresses (node_id, ip, status) VALUES (` + n1 + `, '', 'ok')`,
		`INSERT INTO node_addresses (node_id, ip, status) VALUES (` + n1 + `, '203.0.113.8', 'gone')`,
		`INSERT INTO address_assignments (address_id, node_id, user_id) SELECT id, node_id, (SELECT id FROM users WHERE telegram_id = 2) FROM node_addresses`,
		`INSERT INTO address_assignments (address_id, node_id, user_id) SELECT id, (SELECT id FROM nodes WHERE cert_cn = 'n2'), (SELECT id FROM users WHERE telegram_id = 2) FROM node_addresses`,
		`UPDATE address_assignments SET source = 'gift'`,
	} {
		if _, err := pool.Exec(ctx, q); err == nil {
			t.Fatalf("accepted: %s", q)
		}
	}
	if _, err := pool.Exec(ctx, `INSERT INTO node_addresses (node_id, ip, status) VALUES (`+n1+`, '203.0.113.8', 'ok')`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO address_assignments (address_id, node_id, user_id) SELECT id, node_id, (SELECT id FROM users WHERE telegram_id = 1) FROM node_addresses WHERE ip = '203.0.113.8'`); err == nil {
		t.Fatal("second address for the same user on the same node accepted")
	}
	bumps(t, `DELETE FROM node_addresses WHERE ip = '203.0.113.7'`, true, false)
	var left int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM address_assignments`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("assignment survived its address: %d, %v", left, err)
	}

	if err := m.Steps(-1); err != nil {
		t.Fatalf("down 013: %v", err)
	}
	if tableExists(t, pool, "node_addresses") || tableExists(t, pool, "address_assignments") || columnExists(t, pool, "plans", "dedicated_ip") {
		t.Fatal("down 013 left its tables or plans.dedicated_ip")
	}
	bumps(t, `UPDATE plans SET traffic_limit_bytes = 1`, true, true)
	if err := m.Steps(1); err != nil {
		t.Fatalf("up 013 again: %v", err)
	}
}

func TestMigration014DownAndUpAgain(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public;`); err != nil {
		t.Fatal(err)
	}
	m, closeDB, err := newMigrator(pool)
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	if err := m.Steps(13); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`UPDATE settings SET subs_title = 'Нора'`,
		`INSERT INTO users (telegram_id, sub_token) VALUES (1, 'tok1')`,
		`INSERT INTO nodes (cert_cn, name) VALUES ('n1', 'n1')`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.Steps(1); err != nil {
		t.Fatalf("up 014: %v", err)
	}
	if !tableExists(t, pool, "terms_acceptances") {
		t.Fatal("up 014 did not create terms_acceptances")
	}
	var terms, channel, help bool
	var version int
	var buttons, title string
	if err := pool.QueryRow(ctx, `SELECT terms_enabled, channel_enabled, help_enabled, terms_version, help_buttons::text, subs_title FROM settings`).
		Scan(&terms, &channel, &help, &version, &buttons, &title); err != nil {
		t.Fatal(err)
	}
	if terms || channel || help || version != 1 || buttons != "[]" || title != "Нора" {
		t.Fatalf("defaults: %v %v %v %d %s %s", terms, channel, help, version, buttons, title)
	}
	for _, q := range []string{
		`UPDATE settings SET terms_enabled = TRUE`,
		`UPDATE settings SET channel_enabled = TRUE, channel_chat = '@x'`,
		`UPDATE settings SET channel_enabled = TRUE, channel_url = 'https://t.me/x'`,
		`UPDATE settings SET help_enabled = TRUE`,
		`UPDATE settings SET terms_version = 0`,
		`UPDATE settings SET help_buttons = '{}'`,
		`INSERT INTO terms_acceptances (user_id, version) SELECT id, 0 FROM users`,
	} {
		if _, err := pool.Exec(ctx, q); err == nil {
			t.Fatalf("accepted: %s", q)
		}
	}
	before := nodeVersionOf(t, pool, "n1")
	for _, q := range []string{
		`UPDATE settings SET terms_enabled = TRUE, terms_url = 'https://telegra.ph/x', terms_version = 2`,
		`UPDATE settings SET channel_enabled = TRUE, channel_chat = '@x', channel_url = 'https://t.me/x'`,
		`UPDATE settings SET help_enabled = TRUE, help_text = 'помощь', help_buttons = '[{"label":"a","url":"https://a.example"}]'`,
		`INSERT INTO terms_acceptances (user_id, version) SELECT id, 2 FROM users`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if nodeVersionOf(t, pool, "n1") != before {
		t.Fatal("bot settings or a terms acceptance bumped the node version")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO terms_acceptances (user_id, version) SELECT id, 2 FROM users`); err == nil {
		t.Fatal("same version accepted twice")
	}
	if err := m.Steps(-1); err != nil {
		t.Fatalf("down 014: %v", err)
	}
	if tableExists(t, pool, "terms_acceptances") || columnExists(t, pool, "settings", "help_buttons") {
		t.Fatal("down 014 left its table or columns")
	}
	if err := m.Steps(1); err != nil {
		t.Fatalf("up 014 again: %v", err)
	}
}

func TestMigration015DownAndUpAgain(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public;`); err != nil {
		t.Fatal(err)
	}
	m, closeDB, err := newMigrator(pool)
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	if err := m.Steps(14); err != nil {
		t.Fatal(err)
	}
	if err := m.Steps(1); err != nil {
		t.Fatalf("up 015: %v", err)
	}
	for _, table := range []string{"online_now", "ip_history", "user_presence"} {
		if !tableExists(t, pool, table) {
			t.Fatalf("up 015 did not create %s", table)
		}
	}
	for _, q := range []string{
		`INSERT INTO users (telegram_id, sub_token) VALUES (1, 'tok1')`,
		`INSERT INTO nodes (cert_cn, name) VALUES ('n1', 'n1')`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, `INSERT INTO online_now (node_id, user_id, ip, since, seen_at) SELECT n.id, u.id, '', now(), now() FROM nodes n, users u`); err == nil {
		t.Fatal("empty ip accepted")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO user_presence (user_id, last_seen, last_node_id) SELECT u.id, now(), n.id FROM nodes n, users u`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM nodes`); err != nil {
		t.Fatal(err)
	}
	var node *int64
	if err := pool.QueryRow(ctx, `SELECT last_node_id FROM user_presence`).Scan(&node); err != nil || node != nil {
		t.Fatalf("presence after node delete: %v, %v", node, err)
	}
	if err := m.Steps(-1); err != nil {
		t.Fatalf("down 015: %v", err)
	}
	if tableExists(t, pool, "online_now") || tableExists(t, pool, "ip_history") || tableExists(t, pool, "user_presence") {
		t.Fatal("down 015 left its tables")
	}
	if err := m.Steps(1); err != nil {
		t.Fatalf("up 015 again: %v", err)
	}
}

func TestMigration016DownAndUpAgain(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public;`); err != nil {
		t.Fatal(err)
	}
	m, closeDB, err := newMigrator(pool)
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	if err := m.Steps(15); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO location_groups (name) VALUES ('g1')`,
		`INSERT INTO nodes (cert_cn, name, group_id) SELECT 'n1', 'n1', id FROM location_groups WHERE name = 'g1'`,
		`INSERT INTO nodes (cert_cn, name) VALUES ('n2', 'n2')`,
		`INSERT INTO node_inbounds (node_id, tag, port, protocol, transport, security) SELECT id, 'a', 443, 'vless', 'tcp', 'reality' FROM nodes`,
		`INSERT INTO plans (name, price_rub, period_days, traffic_limit_bytes, location_group_id) SELECT 'p1', 100, 30, 1000, id FROM location_groups WHERE name = 'g1'`,
		`INSERT INTO plans (name, price_rub, period_days) VALUES ('p2', 100, 30)`,
		`INSERT INTO users (telegram_id, sub_token) VALUES (1, 'tok1')`,
		`INSERT INTO subscriptions (user_id, plan_id, starts_at, expires_at, traffic_used_bytes) SELECT u.id, p.id, now() - interval '1 day', now() + interval '1 day', 10 FROM users u, plans p WHERE p.name = 'p1'`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := m.Steps(1); err != nil {
		t.Fatalf("up 016: %v", err)
	}
	for _, table := range []string{"group_nodes", "group_inbounds", "plan_pools", "period_pool_usage"} {
		if !tableExists(t, pool, table) {
			t.Fatalf("up 016 did not create %s", table)
		}
	}
	var members int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM group_nodes gn JOIN nodes n ON n.id = gn.node_id JOIN location_groups g ON g.id = gn.group_id WHERE n.name = 'n1' AND g.name = 'g1'`).Scan(&members); err != nil || members != 1 {
		t.Fatalf("n1 membership = %d, %v", members, err)
	}
	var p2Group *int64
	var groups int
	if err := pool.QueryRow(ctx, `SELECT location_group_id, (SELECT count(*) FROM location_groups) FROM plans WHERE name = 'p2'`).Scan(&p2Group, &groups); err != nil || p2Group != nil || groups != 1 {
		t.Fatalf("a plan without a group must stay so: group %v, groups %d, %v", p2Group, groups, err)
	}
	seen := func(plan string) []string {
		t.Helper()
		rows, err := pool.Query(ctx, `SELECT n.name FROM plan_inbounds pi JOIN plans p ON p.id = pi.plan_id JOIN nodes n ON n.id = pi.node_id WHERE p.name = $1 ORDER BY n.name`, plan)
		if err != nil {
			t.Fatal(err)
		}
		names, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return names
	}
	if got := seen("p1"); !slices.Equal(got, []string{"n1", "n2"}) {
		t.Fatalf("p1 sees %v", got)
	}
	if got := seen("p2"); !slices.Equal(got, []string{"n2"}) {
		t.Fatalf("p2 sees %v", got)
	}
	var exhausted bool
	if err := pool.QueryRow(ctx, `SELECT period_exhausted(id) FROM subscriptions`).Scan(&exhausted); err != nil || exhausted {
		t.Fatalf("exhausted = %v, %v", exhausted, err)
	}
	for _, q := range []string{
		`INSERT INTO location_groups (name) VALUES ('g2')`,
		`INSERT INTO group_inbounds (group_id, inbound_id) SELECT g.id, i.id FROM location_groups g, node_inbounds i JOIN nodes n ON n.id = i.node_id WHERE g.name = 'g2' AND n.name = 'n2'`,
		`INSERT INTO plan_pools (plan_id, position, node_id, traffic_limit_bytes) SELECT p.id, 0, n.id, 500 FROM plans p, nodes n WHERE p.name = 'p1' AND n.name = 'n1'`,
		`INSERT INTO period_pool_usage (period_id, pool_id, used_bytes) SELECT s.id, pp.id, 7 FROM subscriptions s, plan_pools pp`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if got := seen("p1"); !slices.Equal(got, []string{"n1"}) {
		t.Fatalf("p1 after n2 moved into g2 sees %v", got)
	}
	if err := m.Steps(-1); err != nil {
		t.Fatalf("down 016: %v", err)
	}
	if tableExists(t, pool, "group_nodes") || tableExists(t, pool, "plan_pools") || tableExists(t, pool, "period_pool_usage") {
		t.Fatal("down 016 left its tables")
	}
	var g1, g2 string
	if err := pool.QueryRow(ctx,
		`SELECT (SELECT g.name FROM nodes n JOIN location_groups g ON g.id = n.group_id WHERE n.name = 'n1'),
		        (SELECT g.name FROM nodes n JOIN location_groups g ON g.id = n.group_id WHERE n.name = 'n2')`).Scan(&g1, &g2); err != nil || g1 != "g1" || g2 != "g2" {
		t.Fatalf("groups after down: n1=%q n2=%q, %v", g1, g2, err)
	}
	var used int64
	if err := pool.QueryRow(ctx, `SELECT traffic_used_bytes FROM subscriptions`).Scan(&used); err != nil || used != 17 {
		t.Fatalf("used after down = %d, %v (pool usage must fold into the period)", used, err)
	}
	if err := m.Steps(1); err != nil {
		t.Fatalf("up 016 again: %v", err)
	}
}

func TestMigration017DownAndUpAgain(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public;`); err != nil {
		t.Fatal(err)
	}
	m, closeDB, err := newMigrator(pool)
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	if err := m.Steps(17); err != nil {
		t.Fatalf("up to 017: %v", err)
	}
	for _, q := range []string{
		`INSERT INTO nodes (cert_cn, name) VALUES ('n1', 'n1')`,
		`UPDATE nodes SET agent_xhttp = true, tls_status = '{"a.example.com":{"error":"x"}}'`,
		`INSERT INTO node_inbounds (node_id, tag, port, protocol, transport, security, settings) SELECT id, 'tcp', 443, 'vless', 'tcp', 'reality', '{"dest":"a.com:443"}' FROM nodes`,
		`INSERT INTO node_inbounds (node_id, tag, port, protocol, transport, security, settings) SELECT id, 'rx', 443, 'vless', 'xhttp', 'reality', '{"dest":"b.com:443","xhttp":{"path":"/a"}}' FROM nodes`,
		`INSERT INTO node_inbounds (node_id, tag, port, protocol, transport, security, settings) SELECT id, 'cdn', 443, 'vless', 'xhttp', 'tls', '{"xhttp":{"path":"/b"},"tls":{"domain":"c.com"}}' FROM nodes`,
		`INSERT INTO location_groups (name) VALUES ('g')`,
		`INSERT INTO group_inbounds (group_id, inbound_id) SELECT g.id, i.id FROM location_groups g, node_inbounds i`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := m.Steps(-1); err != nil {
		t.Fatalf("down 017: %v", err)
	}
	var tags []string
	rows, err := pool.Query(ctx, `SELECT i.tag FROM node_inbounds i ORDER BY i.tag`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var tag string
		if err := rows.Scan(&tag); err != nil {
			t.Fatal(err)
		}
		tags = append(tags, tag)
	}
	if len(tags) != 1 || tags[0] != "tcp" {
		t.Fatalf("inbounds after down 017 = %v", tags)
	}
	var members int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM group_inbounds`).Scan(&members); err != nil || members != 1 {
		t.Fatalf("group members after down = %d, %v", members, err)
	}
	if err := m.Steps(1); err != nil {
		t.Fatalf("up 017 again: %v", err)
	}
	var xhttp bool
	if err := pool.QueryRow(ctx, `SELECT agent_xhttp FROM nodes`).Scan(&xhttp); err != nil || xhttp {
		t.Fatalf("agent_xhttp after up again = %v, %v", xhttp, err)
	}
}

func TestMigration018KeepsAccessAndUsage(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public;`); err != nil {
		t.Fatal(err)
	}
	m, closeDB, err := newMigrator(pool)
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	if err := m.Steps(17); err != nil {
		t.Fatalf("up to 017: %v", err)
	}
	inbound := `INSERT INTO node_inbounds (node_id, tag, port, protocol, transport, security, settings) SELECT id, $2, 443, 'vless', 'tcp', 'reality', '{}' FROM nodes WHERE name = $1`
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s %v: %v", q, args, err)
		}
	}
	for _, n := range []string{"A", "B", "C", "D"} {
		exec(`INSERT INTO nodes (cert_cn, name) VALUES ($1, $1)`, n)
	}
	for _, in := range [][2]string{{"A", "a1"}, {"A", "a2"}, {"B", "b1"}, {"B", "b2"}, {"C", "c1"}} {
		exec(inbound, in[0], in[1])
	}
	exec(`INSERT INTO location_groups (name) VALUES ('gA'), ('gB')`)
	exec(`INSERT INTO group_nodes (group_id, node_id) SELECT g.id, n.id FROM location_groups g, nodes n WHERE g.name = 'gA' AND n.name = 'A'`)
	exec(`INSERT INTO group_inbounds (group_id, inbound_id) SELECT g.id, i.id FROM location_groups g, node_inbounds i WHERE g.name = 'gB' AND i.tag = 'b1'`)
	plan := `INSERT INTO plans (name, price_rub, period_days, traffic_limit_bytes, location_group_id) VALUES ($1, 100, 30, $2, (SELECT id FROM location_groups WHERE name = $3))`
	exec(plan, "p1", 1000, "gA")
	exec(plan, "p2", nil, "gB")
	exec(plan, "p3", 300, nil)
	exec(plan, "p4", 500, "gA")
	poolSQL := `INSERT INTO plan_pools (plan_id, position, name, node_id, group_id, traffic_limit_bytes) VALUES ((SELECT id FROM plans WHERE name = $1), $2, $3, (SELECT id FROM nodes WHERE name = $4), (SELECT id FROM location_groups WHERE name = $5), $6)`
	exec(poolSQL, "p1", 0, "X", "A", nil, 100)
	exec(poolSQL, "p2", 0, "Y", nil, "gB", 50)
	exec(poolSQL, "p4", 0, "", nil, "gB", 40)
	exec(poolSQL, "p4", 1, "", "C", nil, 70)
	for i, p := range []string{"p1", "p3", "p2", "p4"} {
		exec(`INSERT INTO users (telegram_id, sub_token) VALUES ($1, $2)`, i+1, "tok"+p)
		exec(`INSERT INTO subscriptions (user_id, plan_id, starts_at, expires_at, traffic_used_bytes, traffic_bonus_bytes)
		      SELECT u.id, p.id, now() - interval '1 day', now() + interval '1 day', $2, $3 FROM users u, plans p WHERE u.sub_token = 'tok' || $1 AND p.name = $1`,
			p, map[string]int{"p1": 10, "p3": 300, "p2": 7, "p4": 0}[p], map[string]int{"p1": 5}[p])
	}
	exec(`INSERT INTO period_pool_usage (period_id, pool_id, used_bytes, bonus_bytes)
	      SELECT s.id, pp.id, 3, 2 FROM subscriptions s JOIN plan_pools pp ON pp.plan_id = s.plan_id WHERE pp.name = 'X'`)
	exec(`INSERT INTO notifications_sent (user_id, kind, ref, period_id, outcome)
	      SELECT s.user_id, 'traffic_80', s.id || ':5', s.id, 'sent' FROM subscriptions s JOIN plans p ON p.id = s.plan_id WHERE p.name = 'p1'`)

	type row struct {
		Plan, Tag string
		Used      int64
		Limit     *int64
	}
	access := func() []row {
		t.Helper()
		rows, err := pool.Query(ctx,
			`SELECT p.name, i.tag, x.used_bytes, x.limit_bytes
			 FROM plan_inbounds pi JOIN plans p ON p.id = pi.plan_id JOIN node_inbounds i ON i.id = pi.inbound_id
			 JOIN subscriptions s ON s.plan_id = p.id
			 JOIN period_pools x ON x.period_id = s.id AND x.pool_id IS NOT DISTINCT FROM pi.pool_id
			 ORDER BY 1, 2`)
		if err != nil {
			t.Fatal(err)
		}
		out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[row])
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	exhausted := func() []string {
		t.Helper()
		rows, err := pool.Query(ctx, `SELECT p.name FROM subscriptions s JOIN plans p ON p.id = s.plan_id WHERE period_exhausted(s.id) ORDER BY 1`)
		if err != nil {
			t.Fatal(err)
		}
		out, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	before, spentBefore := access(), exhausted()
	if !slices.Equal(spentBefore, []string{"p3"}) {
		t.Fatalf("fixture: exhausted before = %v", spentBefore)
	}

	if err := m.Steps(1); err != nil {
		t.Fatalf("up 018: %v", err)
	}
	if got := access(); !slices.EqualFunc(got, before, sameRow) {
		t.Fatalf("access changed by up 018:\nbefore %v\nafter  %v", fmtRows(before), fmtRows(got))
	}
	if got := exhausted(); !slices.Equal(got, spentBefore) {
		t.Fatalf("exhausted after up = %v, want %v", got, spentBefore)
	}
	var names []string
	rows, err := pool.Query(ctx, `SELECT p.name || ':' || pp.position || ':' || pp.name FROM plan_pools pp JOIN plans p ON p.id = pp.plan_id ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	if names, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
		t.Fatal(err)
	}
	if want := []string{"p1:0:Основной", "p1:1:X", "p2:0:Y", "p3:0:Основной", "p4:0:Основной", "p4:2:C"}; !slices.Equal(names, want) {
		t.Fatalf("pools after up = %v, want %v", names, want)
	}
	var carried int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM notifications_sent n JOIN plan_pools pp ON n.ref = n.period_id || ':5:' || pp.id
		 WHERE pp.name = 'Основной' AND n.kind = 'traffic_80'`).Scan(&carried); err != nil || carried != 1 {
		t.Fatalf("a traffic notice sent for the old main limit must carry over to the main pool: %d, %v", carried, err)
	}
	var p3Group string
	if err := pool.QueryRow(ctx, `SELECT g.name FROM plans p JOIN location_groups g ON g.id = p.location_group_id WHERE p.name = 'p3'`).Scan(&p3Group); err != nil || p3Group != "Общие входы" {
		t.Fatalf("p3 group = %q, %v", p3Group, err)
	}
	exec(inbound, "D", "d1")
	var seeD1 int
	if err := pool.QueryRow(ctx, `SELECT count(DISTINCT pi.plan_id) FROM plan_inbounds pi JOIN node_inbounds i ON i.id = pi.inbound_id WHERE i.tag = 'd1'`).Scan(&seeD1); err != nil || seeD1 != 4 {
		t.Fatalf("a new inbound on a node every plan used to see must stay visible to all 4 plans: %d, %v", seeD1, err)
	}
	exec(`DELETE FROM node_inbounds WHERE tag = 'd1'`)
	exec(inbound, "B", "b3")
	var seeB3 int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM plan_inbounds pi JOIN node_inbounds i ON i.id = pi.inbound_id WHERE i.tag = 'b3'`).Scan(&seeB3); err != nil || seeB3 != 0 {
		t.Fatalf("a new inbound outside every group must stay hidden: seen by %d, %v", seeB3, err)
	}
	after := access()

	if err := m.Steps(-1); err != nil {
		t.Fatalf("down 018: %v", err)
	}
	if got := access(); !slices.EqualFunc(got, after, sameRow) {
		t.Fatalf("access changed by down 018:\nup   %v\ndown %v", fmtRows(after), fmtRows(got))
	}
	exec(inbound, "B", "b4")
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM plan_inbounds pi JOIN node_inbounds i ON i.id = pi.inbound_id WHERE i.tag = 'b4'`).Scan(&seeB3); err != nil || seeB3 != 0 {
		t.Fatalf("after down a new inbound on a partly grouped node must stay hidden: seen by %d, %v", seeB3, err)
	}
	exec(`DELETE FROM node_inbounds WHERE tag = 'b4'`)
	if err := m.Steps(1); err != nil {
		t.Fatalf("up 018 again: %v", err)
	}
	if got := access(); !slices.EqualFunc(got, after, sameRow) {
		t.Fatalf("access changed by up 018 again:\nfirst  %v\nsecond %v", fmtRows(after), fmtRows(got))
	}
}

func sameRow[T any](a, b T) bool {
	return fmtRows([]T{a}) == fmtRows([]T{b})
}

func fmtRows[T any](rows []T) string {
	var b strings.Builder
	for _, r := range rows {
		v := reflect.ValueOf(r)
		b.WriteString("\n  ")
		for i := range v.NumField() {
			f := v.Field(i)
			if f.Kind() == reflect.Pointer {
				if f.IsNil() {
					b.WriteString("nil ")
					continue
				}
				f = f.Elem()
			}
			fmt.Fprintf(&b, "%v ", f.Interface())
		}
	}
	return b.String()
}

func TestMigration019DownFoldsInbounds(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public;`); err != nil {
		t.Fatal(err)
	}
	m, closeDB, err := newMigrator(pool)
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	if err := m.Steps(19); err != nil {
		t.Fatalf("up to 019: %v", err)
	}
	for _, q := range []string{
		`INSERT INTO nodes (cert_cn, name) VALUES ('n1', 'n1')`,
		`INSERT INTO users (telegram_id, sub_token) VALUES (1, 'tok1')`,
		`INSERT INTO traffic_daily (user_id, node_id, day, period_id, inbound_tag, bytes_up, bytes_down) SELECT u.id, n.id, current_date, 0, t, 10, 1 FROM users u, nodes n, unnest(ARRAY['', 'main', 'cdn']) t`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := m.Steps(-1); err != nil {
		t.Fatalf("down 019: %v", err)
	}
	var rows, up, down int64
	if err := pool.QueryRow(ctx, `SELECT count(*), sum(bytes_up), sum(bytes_down) FROM traffic_daily`).Scan(&rows, &up, &down); err != nil || rows != 1 || up != 30 || down != 3 {
		t.Fatalf("after down: rows %d, up %d, down %d, %v", rows, up, down, err)
	}
	if columnExists(t, pool, "traffic_daily", "inbound_tag") {
		t.Fatal("down 019 left the column")
	}
	if err := m.Steps(1); err != nil {
		t.Fatalf("up 019 again: %v", err)
	}
	var tag string
	if err := pool.QueryRow(ctx, `SELECT inbound_tag FROM traffic_daily`).Scan(&tag); err != nil || tag != "" {
		t.Fatalf("old rows after up = %q, %v", tag, err)
	}
}

func TestMigration021DownAndUpAgain(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public;`); err != nil {
		t.Fatal(err)
	}
	m, closeDB, err := newMigrator(pool)
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	if err := m.Steps(21); err != nil {
		t.Fatalf("up to 021: %v", err)
	}
	if !columnExists(t, pool, "payments", "last_polled_at") {
		t.Fatal("up 021 did not add last_polled_at")
	}
	if err := m.Steps(-1); err != nil {
		t.Fatalf("down 021: %v", err)
	}
	if columnExists(t, pool, "payments", "last_polled_at") {
		t.Fatal("down 021 left the column")
	}
	if err := m.Steps(1); err != nil {
		t.Fatalf("up 021 again: %v", err)
	}
}

func TestMigration022DownAndUpAgain(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public;`); err != nil {
		t.Fatal(err)
	}
	m, closeDB, err := newMigrator(pool)
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	if err := m.Steps(21); err != nil {
		t.Fatalf("up to 021: %v", err)
	}
	for _, q := range []string{
		`INSERT INTO location_groups (name) VALUES ('g')`,
		`INSERT INTO plans (name, price_rub, period_days, location_group_id) SELECT 'p', 100, 30, id FROM location_groups`,
		`INSERT INTO users (telegram_id, sub_token) VALUES (1, 'tok1')`,
		`INSERT INTO payments (payment_id, user_id, plan_id, amount_rub, status, source, paid_at) SELECT 'old-paid', u.id, p.id, 100, 'succeeded', 'yookassa', now() FROM users u, plans p`,
		`INSERT INTO payments (payment_id, user_id, plan_id, amount_rub, status, source) SELECT 'waiting', u.id, p.id, 100, 'pending', 'yookassa' FROM users u, plans p`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := m.Steps(1); err != nil {
		t.Fatalf("up 022: %v", err)
	}
	if !columnExists(t, pool, "payments", "notified_at") {
		t.Fatal("up 022 did not add notified_at")
	}
	var oldMarked, waitingMarked bool
	if err := pool.QueryRow(ctx, `SELECT (SELECT notified_at IS NOT NULL FROM payments WHERE payment_id = 'old-paid'), (SELECT notified_at IS NOT NULL FROM payments WHERE payment_id = 'waiting')`).Scan(&oldMarked, &waitingMarked); err != nil || !oldMarked || waitingMarked {
		t.Fatalf("backfill: paid before the migration marked %v, still pending marked %v, %v", oldMarked, waitingMarked, err)
	}
	if err := m.Steps(-1); err != nil {
		t.Fatalf("down 022: %v", err)
	}
	if columnExists(t, pool, "payments", "notified_at") {
		t.Fatal("down 022 left the column")
	}
	if err := m.Steps(1); err != nil {
		t.Fatalf("up 022 again: %v", err)
	}
}

func slowMigrations() fstest.MapFS {
	return fstest.MapFS{
		"m/001_a.up.sql":   {Data: []byte(`CREATE TABLE gs_a (id int);`)},
		"m/001_a.down.sql": {Data: []byte(`DROP TABLE gs_a;`)},
		"m/002_b.up.sql":   {Data: []byte(`SELECT pg_sleep(1.5); CREATE TABLE gs_b (id int);`)},
		"m/002_b.down.sql": {Data: []byte(`DROP TABLE gs_b;`)},
		"m/003_c.up.sql":   {Data: []byte(`CREATE TABLE gs_c (id int);`)},
		"m/003_c.down.sql": {Data: []byte(`DROP TABLE gs_c;`)},
	}
}

func resetSchema(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `DROP SCHEMA public CASCADE; CREATE SCHEMA public;`); err != nil {
		t.Fatal(err)
	}
}

func TestApplyMigrationsFinishesTheCurrentFileOnShutdown(t *testing.T) {
	pool := testPool(t)
	resetSchema(t, pool)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for ctx.Err() == nil {
			var n int
			err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND query LIKE '%pg_sleep(1.5)%' AND pid <> pg_backend_pid()`).Scan(&n)
			if err == nil && n > 0 {
				cancel()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	err := applyMigrations(ctx, pool, slowMigrations(), "m")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	st, err := MigrationState(pool)
	if err != nil || st.Dirty || st.Version != 2 {
		t.Fatalf("state = %+v, %v; want clean version 2", st, err)
	}
	if !tableExists(t, pool, "gs_b") || tableExists(t, pool, "gs_c") {
		t.Fatalf("gs_b = %v, gs_c = %v; want the running file finished and the next one not started", tableExists(t, pool, "gs_b"), tableExists(t, pool, "gs_c"))
	}
	if err := applyMigrations(context.Background(), pool, slowMigrations(), "m"); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if st, err := MigrationState(pool); err != nil || st.Dirty || st.Version != 3 {
		t.Fatalf("after resume = %+v, %v", st, err)
	}
}

func TestApplyMigrationsDoesNotStartOnCancelledContext(t *testing.T) {
	pool := testPool(t)
	resetSchema(t, pool)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := applyMigrations(ctx, pool, slowMigrations(), "m"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if tableExists(t, pool, "gs_a") {
		t.Fatal("a migration ran under a cancelled context")
	}
}

func TestApplyMigrationsReportsDirtyVersionAndForceRecovers(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	resetSchema(t, pool)
	if err := ApplyMigrations(ctx, pool); err != nil {
		t.Fatal(err)
	}
	var latest uint
	if err := pool.QueryRow(ctx, `SELECT version FROM schema_migrations`).Scan(&latest); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE schema_migrations SET dirty = true`); err != nil {
		t.Fatal(err)
	}
	err := ApplyMigrations(ctx, pool)
	var dirty *DirtyMigrationError
	if !errors.As(err, &dirty) || dirty.Version != latest {
		t.Fatalf("err = %v, want DirtyMigrationError at %d", err, latest)
	}
	if !strings.Contains(err.Error(), "migrate force") || !strings.Contains(err.Error(), "migrate status") {
		t.Fatalf("message gives no way out: %v", err)
	}
	st, err := MigrationState(pool)
	if err != nil || !st.Dirty || st.Version != latest {
		t.Fatalf("state = %+v, %v", st, err)
	}
	if err := ForceMigrationVersion(pool, int(latest), false); err != nil {
		t.Fatal(err)
	}
	if st, err := MigrationState(pool); err != nil || st.Dirty || st.Version != latest {
		t.Fatalf("after force = %+v, %v", st, err)
	}
	if err := ApplyMigrations(ctx, pool); err != nil {
		t.Fatalf("apply after force: %v", err)
	}
}

func TestApplyMigrationsReportsADatabaseAheadOfTheBinary(t *testing.T) {
	pool := testPool(t)
	resetSchema(t, pool)
	if err := applyMigrations(context.Background(), pool, slowMigrations(), "m"); err != nil {
		t.Fatal(err)
	}
	older := fstest.MapFS{}
	for name, f := range slowMigrations() {
		if !strings.Contains(name, "003_") {
			older[name] = f
		}
	}
	err := applyMigrations(context.Background(), pool, older, "m")
	var ahead *SchemaAheadError
	if !errors.As(err, &ahead) || ahead.Database != 3 || ahead.Known != 2 {
		t.Fatalf("err = %v, want SchemaAheadError database 3, known 2", err)
	}
	if st, err := MigrationState(pool); err != nil || st.Dirty || st.Version != 3 {
		t.Fatalf("state = %+v, %v: an older binary must leave the schema alone", st, err)
	}
	if !tableExists(t, pool, "gs_c") {
		t.Fatal("the newer schema was changed")
	}
}

func TestApplyMigrationsDirtyDatabaseAheadStaysDirty(t *testing.T) {
	pool := testPool(t)
	resetSchema(t, pool)
	if err := applyMigrations(context.Background(), pool, slowMigrations(), "m"); err != nil {
		t.Fatal(err)
	}
	setDirty(t, pool, true)
	older := fstest.MapFS{}
	for name, f := range slowMigrations() {
		if !strings.Contains(name, "003_") {
			older[name] = f
		}
	}
	err := applyMigrations(context.Background(), pool, older, "m")
	var dirty *DirtyMigrationError
	if !errors.As(err, &dirty) {
		t.Fatalf("err = %v, want DirtyMigrationError", err)
	}
}

func TestMigrationStateOfAnEmptyDatabase(t *testing.T) {
	pool := testPool(t)
	resetSchema(t, pool)
	st, err := MigrationState(pool)
	if err != nil || st.Dirty || st.Version != 0 {
		t.Fatalf("state = %+v, %v", st, err)
	}
}

func latestVersion(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	var v int
	if err := pool.QueryRow(context.Background(), `SELECT version FROM schema_migrations`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func setDirty(t *testing.T, pool *pgxpool.Pool, dirty bool) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `UPDATE schema_migrations SET dirty = $1`, dirty); err != nil {
		t.Fatal(err)
	}
}

func TestForceMigrationVersionRefusesACleanDatabase(t *testing.T) {
	pool := testPool(t)
	resetSchema(t, pool)
	if err := ApplyMigrations(context.Background(), pool); err != nil {
		t.Fatal(err)
	}
	latest := latestVersion(t, pool)
	for _, v := range []int{latest - 2, latest - 1, latest, 0} {
		err := ForceMigrationVersion(pool, v, false)
		if !errors.Is(err, ErrForceRefused) || !strings.Contains(err.Error(), "--unsafe") {
			t.Errorf("force %d on a clean database: err = %v, want ErrForceRefused mentioning --unsafe", v, err)
		}
	}
	if got := latestVersion(t, pool); got != latest {
		t.Fatalf("version = %d after refused forces, want %d", got, latest)
	}
	if err := ForceMigrationVersion(pool, latest-2, true); err != nil {
		t.Fatalf("unsafe force: %v", err)
	}
	if got := latestVersion(t, pool); got != latest-2 {
		t.Fatalf("version = %d after unsafe force, want %d", got, latest-2)
	}
}

func TestForceMigrationVersionOnADirtyDatabaseAllowsOnlyTheVersionOrItsPredecessor(t *testing.T) {
	pool := testPool(t)
	resetSchema(t, pool)
	if err := ApplyMigrations(context.Background(), pool); err != nil {
		t.Fatal(err)
	}
	latest := latestVersion(t, pool)
	setDirty(t, pool, true)
	for _, v := range []int{latest - 2, latest + 1, 0} {
		if err := ForceMigrationVersion(pool, v, false); !errors.Is(err, ErrForceRefused) {
			t.Errorf("force %d on a database dirty at %d: err = %v, want ErrForceRefused", v, latest, err)
		}
	}
	if st, err := MigrationState(pool); err != nil || !st.Dirty || int(st.Version) != latest {
		t.Fatalf("state after refused forces = %+v, %v", st, err)
	}
	if err := ForceMigrationVersion(pool, latest-1, false); err != nil {
		t.Fatalf("force predecessor: %v", err)
	}
	if st, err := MigrationState(pool); err != nil || st.Dirty || int(st.Version) != latest-1 {
		t.Fatalf("state after force predecessor = %+v, %v", st, err)
	}
}

func TestForceMigrationVersionRejectsUnknownVersionsEvenWhenUnsafe(t *testing.T) {
	pool := testPool(t)
	resetSchema(t, pool)
	if err := ApplyMigrations(context.Background(), pool); err != nil {
		t.Fatal(err)
	}
	latest := latestVersion(t, pool)
	for _, dirty := range []bool{false, true} {
		setDirty(t, pool, dirty)
		for _, unsafe := range []bool{false, true} {
			for _, v := range []int{latest + 1, 99999, -1, -2} {
				err := ForceMigrationVersion(pool, v, unsafe)
				if !errors.Is(err, ErrForceRefused) || !strings.Contains(err.Error(), "no migration") {
					t.Errorf("force %d (dirty %v, unsafe %v): err = %v, want an unknown version refusal", v, dirty, unsafe, err)
				}
			}
		}
	}
	if got := latestVersion(t, pool); got != latest {
		t.Fatalf("version = %d, want %d", got, latest)
	}
}

func TestForceMigrationVersionToZeroOnDatabaseDirtyAtTheFirstMigration(t *testing.T) {
	pool := testPool(t)
	resetSchema(t, pool)
	if err := ApplyMigrations(context.Background(), pool); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(context.Background(), `UPDATE schema_migrations SET version = 1, dirty = true`); err != nil {
		t.Fatal(err)
	}
	if err := ForceMigrationVersion(pool, 0, false); err != nil {
		t.Fatalf("force 0 on a database dirty at 1: %v", err)
	}
	if st, err := MigrationState(pool); err != nil || st.Dirty || st.Version != 0 {
		t.Fatalf("state = %+v, %v", st, err)
	}
}
