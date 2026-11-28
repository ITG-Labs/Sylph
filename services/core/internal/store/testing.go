package store

import (
	"context"
	"fmt"
	neturl "net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const testDBPrefix = "sylph_tpl_"

var (
	testDBStamp  = fmt.Sprintf("%s%d_%d", testDBPrefix, time.Now().Unix(), os.Getpid())
	sweepOnce    sync.Once
	sweepErr     error
	templateOnce sync.Once
	templateName string
	templateErr  error
	cloneSeq     atomic.Int64
	serialTests  sync.Map
	activeTests  sync.Map
	cloneSlots   = make(chan struct{}, testDBParallel())
)

func testDBParallel() int {
	if n, err := strconv.Atoi(os.Getenv("SYLPH_TEST_DB_PARALLEL")); err == nil && n > 0 {
		return n
	}
	return 4
}

func SerialTest(t *testing.T) {
	t.Helper()
	serialTests.Store(t, true)
	t.Cleanup(func() { serialTests.Delete(t) })
}

func TestMigratedPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	url := testDBURL(t)
	templateOnce.Do(func() {
		templateName, templateErr = buildTestTemplate(url)
	})
	if templateErr != nil {
		t.Fatalf("build template database: %v", templateErr)
	}
	return newTestDatabase(t, url, " TEMPLATE "+pgx.Identifier{templateName}.Sanitize())
}

func TestEmptyPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	return newTestDatabase(t, testDBURL(t), "")
}

func RunTestsWithTemplate(m *testing.M) int {
	code := m.Run()
	if templateName != "" {
		if err := dropDatabase(os.Getenv("SYLPH_TEST_DB"), templateName); err != nil {
			fmt.Fprintf(os.Stderr, "drop template %s: %v\n", templateName, err)
		}
	}
	return code
}

func testDBURL(t *testing.T) string {
	t.Helper()
	url := os.Getenv("SYLPH_TEST_DB")
	if url == "" {
		t.Skip("SYLPH_TEST_DB not set")
	}
	if _, again := activeTests.LoadOrStore(t, true); !again {
		if _, serial := serialTests.Load(t); !serial {
			t.Parallel()
		}
		cloneSlots <- struct{}{}
		t.Cleanup(func() {
			<-cloneSlots
			activeTests.Delete(t)
		})
	}
	sweepOnce.Do(func() {
		sweepErr = dropStaleTestDatabases(url, time.Hour)
	})
	if sweepErr != nil {
		t.Fatalf("drop stale test databases: %v", sweepErr)
	}
	return url
}

func newTestDatabase(t *testing.T, url, from string) *pgxpool.Pool {
	t.Helper()
	name := fmt.Sprintf("%s_%d", testDBStamp, cloneSeq.Add(1))
	if err := adminExec(url, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()+from); err != nil {
		t.Fatalf("create test database: %v", err)
	}
	t.Cleanup(func() {
		if err := dropDatabase(url, name); err != nil {
			t.Errorf("drop %s: %v", name, err)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool, err := poolForDatabase(ctx, url, name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func buildTestTemplate(url string) (string, error) {
	name := testDBStamp
	if err := adminExec(url, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	pool, err := poolForDatabase(ctx, url, name)
	if err != nil {
		return name, err
	}
	defer pool.Close()
	if err := ApplyMigrations(ctx, pool); err != nil {
		return name, err
	}
	if _, err := ShareForTests(ctx, pool); err != nil {
		return name, err
	}
	return name, nil
}

func dropStaleTestDatabases(url string, age time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		return err
	}
	rows, err := conn.Query(ctx, `SELECT datname FROM pg_database WHERE starts_with(datname, $1)`, testDBPrefix)
	if err != nil {
		conn.Close(context.Background())
		return err
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	conn.Close(context.Background())
	if err != nil {
		return err
	}
	cutoff := time.Now().Add(-age).Unix()
	for _, name := range names {
		stamp, _, _ := strings.Cut(strings.TrimPrefix(name, testDBPrefix), "_")
		created, err := strconv.ParseInt(stamp, 10, 64)
		if err != nil || created >= cutoff {
			continue
		}
		if err := dropDatabase(url, name); err != nil {
			return err
		}
	}
	return nil
}

func adminExec(url, sql string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	_, err = conn.Exec(ctx, sql)
	return err
}

func dropDatabase(url, name string) error {
	return adminExec(url, "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)")
}

func withDatabase(dsn, database string) (string, error) {
	u, err := neturl.Parse(dsn)
	if err == nil && (u.Scheme == "postgres" || u.Scheme == "postgresql") {
		u.Path = "/" + database
		return u.String(), nil
	}
	if strings.Contains(dsn, "://") {
		return "", fmt.Errorf("unsupported test database url")
	}
	return dsn + " dbname='" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(database) + "'", nil
}

func poolForDatabase(ctx context.Context, url, database string) (*pgxpool.Pool, error) {
	dsn, err := withDatabase(url, database)
	if err != nil {
		return nil, err
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	cfg.MaxConns = 4
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}

const (
	TestSharedGroup = "test-shared"
	TestMainPool    = "test-main"
)

func ShareForTests(ctx context.Context, pool *pgxpool.Pool) (int64, error) {
	var id int64
	if err := pool.QueryRow(ctx, `INSERT INTO location_groups (name) VALUES ($1) RETURNING id`, TestSharedGroup).Scan(&id); err != nil {
		return 0, err
	}
	_, err := pool.Exec(ctx, `
CREATE FUNCTION test_share_node() RETURNS trigger AS $$
BEGIN
    INSERT INTO group_nodes (group_id, node_id) SELECT g.id, NEW.id FROM location_groups g WHERE g.name = '`+TestSharedGroup+`';
    RETURN NULL;
END $$ LANGUAGE plpgsql;
CREATE TRIGGER test_share_node AFTER INSERT ON nodes FOR EACH ROW EXECUTE FUNCTION test_share_node();
CREATE FUNCTION test_fill_main_pools() RETURNS trigger AS $$
BEGIN
    INSERT INTO plan_pool_inbounds (plan_id, pool_id, inbound_id)
    SELECT pp.plan_id, pp.id, NEW.id FROM plan_pools pp WHERE pp.name = '`+TestMainPool+`'
    ON CONFLICT DO NOTHING;
    RETURN NULL;
END $$ LANGUAGE plpgsql;
CREATE TRIGGER test_fill_main_pools AFTER INSERT ON node_inbounds FOR EACH ROW EXECUTE FUNCTION test_fill_main_pools();`)
	return id, err
}

func LimitAllForTests(ctx context.Context, pool *pgxpool.Pool, planID, limit int64) (int64, error) {
	var id int64
	err := pool.QueryRow(ctx,
		`WITH p AS (INSERT INTO plan_pools (plan_id, position, name, traffic_limit_bytes) VALUES ($1, -1, $2, $3) RETURNING id),
		 m AS (INSERT INTO plan_pool_inbounds (plan_id, pool_id, inbound_id)
		       SELECT $1, p.id, i.id FROM p, node_inbounds i ON CONFLICT DO NOTHING)
		 SELECT id FROM p`, planID, TestMainPool, limit).Scan(&id)
	return id, err
}
