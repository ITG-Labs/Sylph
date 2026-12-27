package monitor

import (
	"context"
	"crypto/x509"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/google/uuid"
	_ "modernc.org/sqlite"
)

type Identity struct {
	HostID     string
	Generation uint64
	Serial     string
}

type Registry struct {
	db         *sql.DB
	dir        string
	file       *os.File
	lock       *os.File
	id         string
	now        func() time.Time
	metrics    ingestLimits
	logs       ingestLimits
	delivering atomic.Bool
}

const (
	DefaultRegistryDir = "/data/registry"
	registryFile       = "registry.db"
	sqliteHeaderSize   = 100
)

var errInactive = errors.New("inactive collector credential")
var errTrustMismatch = errors.New("registry trust mismatch: possible rollback or interrupted commit; isolate Monitor and use offline restore")

func OpenRegistry(ctx context.Context, dir string) (*Registry, error) {
	return openRegistry(ctx, dir, true)
}

func openRegistry(ctx context.Context, dir string, initialize bool) (*Registry, error) {
	lock, err := lockRegistry(ctx, dir, initialize)
	if err != nil {
		return nil, err
	}
	dir = lock.Name()
	reg, err := openLocked(ctx, dir, initialize)
	if err != nil {
		lock.Close()
		return nil, err
	}
	reg.lock = lock
	return reg, nil
}

func lockRegistry(ctx context.Context, dir string, create bool) (*os.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if dir == "" {
		return nil, errors.New("registry directory required")
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if create {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return nil, err
		}
	}
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() || dir == "/" {
		return nil, errors.New("invalid registry directory")
	}
	lock, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return nil, fmt.Errorf("lock registry (stop Monitor first): %w", err)
	}
	if err := lock.Chmod(0700); err != nil {
		lock.Close()
		return nil, err
	}
	return lock, nil
}

func openLocked(ctx context.Context, dir string, initialize bool) (*Registry, error) {
	if err := checkMarker(dir); err != nil {
		return nil, err
	}
	if initialize {
		if err := initializeRegistry(ctx, dir); err != nil {
			return nil, err
		}
	}
	if _, err := liveRegistryFile(dir); err != nil {
		return nil, err
	}
	reg, err := openDatabase(ctx, dir, liveDatabase)
	if err != nil {
		return nil, err
	}
	if err := reg.Ready(ctx); err != nil {
		reg.Close()
		return nil, err
	}
	if err := os.RemoveAll(filepath.Join(dir, initialStage)); err != nil {
		reg.Close()
		return nil, err
	}
	return reg, nil
}

type databaseMode uint8

const (
	liveDatabase databaseMode = iota
	newDatabase
	restoreSource
)

func openDatabase(ctx context.Context, dir string, mode databaseMode) (*Registry, error) {
	path := filepath.Join(dir, registryFile)
	flags := os.O_RDONLY
	if mode == newDatabase {
		flags |= os.O_CREATE | os.O_EXCL
	} else if info, err := os.Lstat(path); err != nil {
		return nil, err
	} else if !info.Mode().IsRegular() || info.Size() < sqliteHeaderSize {
		return nil, errors.New("invalid registry file")
	}
	file, err := os.OpenFile(path, flags, 0600)
	if err != nil {
		return nil, err
	}
	if mode != newDatabase {
		info, err := file.Stat()
		if err == nil {
			err = checkPageLayout(file, info.Size(), mode)
		}
		if err != nil {
			file.Close()
			return nil, err
		}
	}
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: "mode=rw&_pragma=foreign_keys(1)&_pragma=busy_timeout(3000)&_txlock=immediate"}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		file.Close()
		return nil, err
	}
	db.SetMaxOpenConns(1)
	reg := &Registry{db: db, dir: dir, file: file, now: time.Now}
	if err := reg.migrate(ctx, mode == newDatabase); err != nil {
		reg.Close()
		return nil, fmt.Errorf("open registry: %w", err)
	}
	return reg, nil
}

func (reg *Registry) Close() error {
	dbErr := reg.db.Close()
	fileErr := reg.file.Close()
	if errors.Is(fileErr, os.ErrClosed) {
		fileErr = nil
	}
	var lockErr error
	if reg.lock != nil {
		lockErr = reg.lock.Close()
		if errors.Is(lockErr, os.ErrClosed) {
			lockErr = nil
		}
	}
	return errors.Join(dbErr, fileErr, lockErr)
}

func (reg *Registry) migrate(ctx context.Context, fresh bool) error {
	if !fresh {
		var result string
		if err := reg.db.QueryRowContext(ctx, "PRAGMA quick_check").Scan(&result); err != nil {
			return err
		}
		if result != "ok" {
			return errors.New("registry integrity check failed")
		}
		var version int
		if err := reg.db.QueryRowContext(ctx, "SELECT version, id FROM schema_version").Scan(&version, &reg.id); err != nil {
			return err
		}
		if version != 1 || uuid.Validate(reg.id) != nil {
			return fmt.Errorf("unsupported registry schema or identity (version %d)", version)
		}
		var revision int
		if err := reg.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&revision); err != nil {
			return err
		}
		if revision < 0 || revision >= len(registrySchemas) {
			return errors.New("unsupported registry revision")
		}
		var tables []string
		for _, schema := range registrySchemas[:revision+1] {
			for _, name := range schema.tables {
				var found bool
				if err := reg.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name=?)`, name).Scan(&found); err != nil || !found {
					return fmt.Errorf("incomplete registry schema: %s", name)
				}
			}
			tables = append(tables, schema.tables...)
		}
		triggers := tableTriggers(tables)
		var count int
		if err := reg.db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema WHERE type='trigger'`).Scan(&count); err != nil {
			return err
		}
		if count != len(triggers) {
			return errors.New("unexpected registry triggers")
		}
		for name, want := range triggers {
			var sqlText string
			if err := reg.db.QueryRowContext(ctx, `SELECT sql FROM sqlite_schema
				WHERE type='trigger' AND name=?`, name).Scan(&sqlText); err != nil {
				return fmt.Errorf("registry trigger %s: %w", name, err)
			}
			if strings.Join(strings.Fields(sqlText), " ") != want {
				return fmt.Errorf("invalid registry trigger %s", name)
			}
		}
		if revision+1 < len(registrySchemas) {
			tx, err := reg.db.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback() }()
			for _, schema := range registrySchemas[revision+1:] {
				if _, err := tx.ExecContext(ctx, schema.ddl); err != nil {
					return err
				}
				for _, stmt := range tableTriggers(schema.tables) {
					if _, err := tx.ExecContext(ctx, stmt); err != nil {
						return err
					}
				}
			}
			if err := tx.Commit(); err != nil {
				return err
			}
		}
	}
	var journal string
	if err := reg.db.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&journal); err != nil {
		return err
	}
	if journal != "wal" {
		return errors.New("registry requires WAL")
	}
	if !fresh {
		return nil
	}
	tx, err := reg.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, schema := range registrySchemas {
		if _, err := tx.ExecContext(ctx, schema.ddl); err != nil {
			return err
		}
	}
	reg.id = uuid.NewString()
	hash, err := createIssuer(reg.dir, reg.now())
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO schema_version(id,version,state_version,issuer_hash) VALUES (?,1,0,?)", reg.id, hash); err != nil {
		return err
	}
	for _, stmt := range stateTriggers() {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	return tx.Commit()
}

var baseTables = []string{"hosts", "bindings", "requests", "credentials", "audit", "recovery_events", "receipts", "collector_live"}
var incidentTables = []string{"incident_rules", "incident_snapshots", "incidents", "incident_history", "incident_comments", "outbox", "legacy_import", "incident_imports"}
var probeTables = []string{"probes"}
var registrySchemas = []struct {
	tables []string
	ddl    string
}{
	{baseTables, schemaV1},
	{incidentTables, incidentSchema},
	{probeTables, probeSchema},
	{[]string{"collector_contact"}, contactSchema},
	{[]string{"collector_parts"}, fragmentSchema},
}

func stateTriggers() map[string]string {
	var tables []string
	for _, schema := range registrySchemas {
		tables = append(tables, schema.tables...)
	}
	return tableTriggers(tables)
}

func tableTriggers(tables []string) map[string]string {
	triggers := make(map[string]string)
	for _, table := range tables {
		update := "state_version=state_version+1"
		switch table {
		case "hosts", "bindings", "requests", "credentials":
			update += ",trust_version=state_version+1"
		}
		for _, op := range []string{"INSERT", "UPDATE", "DELETE"} {
			name := table + "_" + op
			triggers[name] = fmt.Sprintf("CREATE TRIGGER %s AFTER %s ON %s BEGIN UPDATE schema_version SET %s; END", name, op, table, update)
		}
	}
	return triggers
}

const schemaV1 = `
CREATE TABLE schema_version (
	singleton INTEGER PRIMARY KEY CHECK(singleton=1), id TEXT NOT NULL,
	version INTEGER NOT NULL, state_version INTEGER NOT NULL CHECK(state_version>=0), issuer_hash BLOB NOT NULL,
	trust_version INTEGER NOT NULL DEFAULT 0 CHECK(trust_version BETWEEN 0 AND state_version)
) STRICT;
CREATE TABLE hosts (
	id TEXT PRIMARY KEY, name TEXT NOT NULL, location TEXT NOT NULL DEFAULT '',
	logs_allowed INTEGER NOT NULL DEFAULT 0 CHECK(logs_allowed IN (0,1)),
	generation INTEGER NOT NULL DEFAULT 0 CHECK(generation>=0),
	status TEXT NOT NULL DEFAULT 'pending'
) STRICT;
CREATE INDEX hosts_generation ON hosts(generation);
CREATE TABLE bindings (
	host_id TEXT NOT NULL REFERENCES hosts(id), role TEXT NOT NULL, cn TEXT NOT NULL,
	PRIMARY KEY(role,cn)
) STRICT;
CREATE TABLE requests (
	id TEXT PRIMARY KEY, host_id TEXT NOT NULL REFERENCES hosts(id),
	token_hash BLOB UNIQUE, secret_hash BLOB UNIQUE, csr BLOB, fingerprint TEXT,
	actor TEXT NOT NULL, status TEXT NOT NULL, expires_at INTEGER NOT NULL
) STRICT;
CREATE TABLE credentials (
	serial TEXT PRIMARY KEY, host_id TEXT NOT NULL REFERENCES hosts(id),
	generation INTEGER NOT NULL CHECK(generation>0), cert_der BLOB NOT NULL,
	request_id TEXT REFERENCES requests(id), expires_at INTEGER NOT NULL, revoked_at INTEGER
) STRICT;
CREATE INDEX credentials_host ON credentials(host_id, generation);
CREATE UNIQUE INDEX credentials_request ON credentials(request_id);
CREATE INDEX requests_host ON requests(host_id);
CREATE INDEX requests_expiring ON requests(expires_at) WHERE token_hash IS NOT NULL OR secret_hash IS NOT NULL;
CREATE TABLE audit (
	id INTEGER PRIMARY KEY, at INTEGER NOT NULL, actor TEXT NOT NULL,
	action TEXT NOT NULL, target TEXT NOT NULL, outcome TEXT NOT NULL
) STRICT;
CREATE TABLE recovery_events (
	id TEXT PRIMARY KEY, at INTEGER NOT NULL, hosts INTEGER NOT NULL, delivered_at INTEGER
) STRICT;
CREATE TABLE receipts (
	host_id TEXT NOT NULL REFERENCES hosts(id), generation INTEGER NOT NULL,
	stream TEXT NOT NULL, id TEXT NOT NULL, digest BLOB NOT NULL,
	expires_at INTEGER NOT NULL, committed_at INTEGER,
	PRIMARY KEY(host_id,generation,stream,id)
) STRICT;
CREATE INDEX receipts_expiry ON receipts(expires_at);
CREATE TABLE collector_live (
	host_id TEXT PRIMARY KEY REFERENCES hosts(id), generation INTEGER NOT NULL, state BLOB NOT NULL
) STRICT;`

const incidentSchema = `
CREATE TABLE incident_rules (
	id TEXT PRIMARY KEY, enabled INTEGER NOT NULL CHECK(enabled IN (0,1)),
	threshold INTEGER NOT NULL, delay_sec INTEGER NOT NULL
) STRICT;
INSERT INTO incident_rules VALUES
	('cpu',1,90,300),('memory',1,90,180),('disk',1,85,60),
	('silence',1,0,180),('certificate',1,336,0),('collector_cert',1,24,0),('renewal',1,0,0),
	('exit',1,0,0),('oom',1,0,0),('unhealthy',1,0,120),('restarts',1,3,300),('third_party',0,0,0);
CREATE TABLE incident_snapshots (
	source TEXT PRIMARY KEY, at INTEGER NOT NULL, complete INTEGER NOT NULL, cursor INTEGER NOT NULL,
	data BLOB NOT NULL
) STRICT;
CREATE TABLE incidents (
	id TEXT PRIMARY KEY, source TEXT NOT NULL, object TEXT NOT NULL, rule TEXT NOT NULL,
	opened_at INTEGER NOT NULL, closed_at INTEGER, reason TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL CHECK(status IN ('open','working','resolved')),
	owner TEXT NOT NULL DEFAULT '', muted_until INTEGER NOT NULL DEFAULT 0,
	level INTEGER NOT NULL, delivered_level INTEGER NOT NULL DEFAULT 0, problem BLOB NOT NULL
) STRICT;
CREATE UNIQUE INDEX incident_open ON incidents(source,object,rule) WHERE closed_at IS NULL;
CREATE INDEX incident_closed ON incidents(closed_at);
CREATE TABLE incident_history (
	id INTEGER PRIMARY KEY, incident_id TEXT NOT NULL REFERENCES incidents(id) ON DELETE CASCADE,
	at INTEGER NOT NULL, kind TEXT NOT NULL, level INTEGER NOT NULL, problem BLOB NOT NULL
) STRICT;
CREATE INDEX history_incident ON incident_history(incident_id);
CREATE TABLE incident_comments (
	id INTEGER PRIMARY KEY, incident_id TEXT NOT NULL REFERENCES incidents(id) ON DELETE CASCADE,
	at INTEGER NOT NULL, actor TEXT NOT NULL, body TEXT NOT NULL
) STRICT;
CREATE INDEX comment_incident ON incident_comments(incident_id);
CREATE TABLE outbox (
	id INTEGER PRIMARY KEY AUTOINCREMENT, event TEXT NOT NULL, chat INTEGER NOT NULL,
	incident_id TEXT REFERENCES incidents(id) ON DELETE CASCADE, level INTEGER NOT NULL,
	text TEXT NOT NULL, sent_at INTEGER, UNIQUE(event,chat)
) STRICT;
CREATE INDEX outbox_pending ON outbox(chat,id) WHERE sent_at IS NULL;
CREATE INDEX outbox_incident ON outbox(incident_id);
CREATE TABLE legacy_import (singleton INTEGER PRIMARY KEY CHECK(singleton=1), at INTEGER NOT NULL) STRICT;
CREATE TABLE incident_imports (
	source TEXT NOT NULL, id INTEGER NOT NULL, at INTEGER NOT NULL, problems BLOB NOT NULL,
	PRIMARY KEY(source,id)
) STRICT;
CREATE INDEX incident_import_time ON incident_imports(at);
PRAGMA user_version=1;`

const probeSchema = `
CREATE TABLE probes (
	id TEXT PRIMARY KEY, state BLOB NOT NULL
) STRICT;
PRAGMA user_version=2;`

const contactSchema = `
CREATE TABLE collector_contact (
	host_id TEXT PRIMARY KEY REFERENCES hosts(id), generation INTEGER NOT NULL,
	seq TEXT NOT NULL, measured_at INTEGER NOT NULL, seen_at INTEGER NOT NULL
) STRICT;
PRAGMA user_version=3;`

const fragmentSchema = `
CREATE TABLE collector_parts (
	host_id TEXT NOT NULL REFERENCES hosts(id), generation INTEGER NOT NULL,
	snapshot TEXT NOT NULL, at INTEGER NOT NULL, part INTEGER NOT NULL, data BLOB NOT NULL,
	PRIMARY KEY(host_id,part)
) STRICT;
CREATE INDEX collector_parts_at ON collector_parts(at);
PRAGMA user_version=4;`

func (reg *Registry) check(ctx context.Context) error {
	if reg == nil {
		return errors.New("registry unavailable")
	}
	conn, err := reg.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := checkMarker(reg.dir); err != nil {
		return err
	}
	if err := checkDatabaseFile(reg); err != nil {
		return err
	}
	stamp, err := readStamp(reg.dir)
	if err != nil {
		return err
	}
	if stamp.ID != reg.id {
		return errors.New("registry identity changed")
	}
	var state int64
	err = conn.QueryRowContext(ctx, `SELECT state_version FROM schema_version
		WHERE version=1 AND id=? AND state_version=? AND issuer_hash=?`, reg.id, stamp.State, stamp.Issuer).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return errTrustMismatch
	}
	return err
}

func liveRegistryFile(dir string) (os.FileInfo, error) {
	current, err := os.Lstat(filepath.Join(dir, registryFile))
	if err != nil {
		return nil, err
	}
	identity, err := os.Lstat(filepath.Join(dir, identityFile))
	if err != nil || !current.Mode().IsRegular() || !os.SameFile(identity, current) {
		return nil, errors.New("registry file replaced; use offline restore")
	}
	return current, nil
}

func checkDatabaseFile(reg *Registry) error {
	info, err := reg.file.Stat()
	if err != nil {
		return err
	}
	current, err := liveRegistryFile(reg.dir)
	if err != nil || !os.SameFile(info, current) {
		return errors.New("registry file changed")
	}
	return checkPageLayout(reg.file, current.Size(), liveDatabase)
}

func checkPageLayout(file *os.File, size int64, mode databaseMode) error {
	var header [sqliteHeaderSize]byte
	if _, err := file.ReadAt(header[:], 0); err != nil {
		return err
	}
	pageSize := int64(binary.BigEndian.Uint16(header[16:18]))
	if pageSize == 1 {
		pageSize = 65536
	}
	pages := int64(binary.BigEndian.Uint32(header[28:32]))
	appID := binary.BigEndian.Uint32(header[68:72])
	if appID != 0 && (mode != restoreSource || appID != backupID) {
		return errors.New("invalid live registry; use offline restore for backups")
	}
	if string(header[:16]) != "SQLite format 3\x00" || pageSize < 512 || pageSize&(pageSize-1) != 0 ||
		pages == 0 || binary.BigEndian.Uint32(header[24:28]) != binary.BigEndian.Uint32(header[92:96]) ||
		size%pageSize != 0 || size < pages*pageSize {
		return errors.New("invalid registry page layout")
	}
	return nil
}

func (reg *Registry) Active(ctx context.Context, cert *x509.Certificate) (Identity, error) {
	if cert == nil || cert.SerialNumber == nil || len(cert.Subject.OrganizationalUnit) != 1 || cert.Subject.OrganizationalUnit[0] != "collector" {
		return Identity{}, errInactive
	}
	if err := reg.Ready(ctx); err != nil {
		return Identity{}, err
	}
	id := Identity{HostID: cert.Subject.CommonName, Serial: cert.SerialNumber.String()}
	var supersedes bool
	err := reg.db.QueryRowContext(ctx, `SELECT c.generation, EXISTS(
		SELECT 1 FROM credentials old WHERE old.host_id=c.host_id AND old.generation=c.generation
		AND old.expires_at<c.expires_at AND old.revoked_at IS NULL)
		FROM credentials c JOIN hosts h ON h.id=c.host_id
		WHERE c.serial=? AND c.host_id=? AND c.cert_der=? AND c.revoked_at IS NULL AND c.expires_at>?
		AND (c.request_id IS NULL OR EXISTS (SELECT 1 FROM requests r WHERE r.id=c.request_id AND r.status='issued'))
		AND h.status='active' AND h.generation=c.generation`, id.Serial, id.HostID, cert.Raw, reg.now().Unix()).Scan(&id.Generation, &supersedes)
	if errors.Is(err, sql.ErrNoRows) {
		return Identity{}, errInactive
	}
	if err != nil {
		return Identity{}, err
	}
	if cert.Subject.SerialNumber != strconv.FormatUint(id.Generation, 10) {
		return Identity{}, errInactive
	}
	if supersedes {
		err := reg.writeTrust(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE credentials SET revoked_at=?
				WHERE host_id=? AND generation=? AND expires_at<? AND revoked_at IS NULL`,
				reg.now().Unix(), id.HostID, id.Generation, cert.NotAfter.Unix())
			return err
		})
		if err != nil {
			return Identity{}, err
		}
	}
	return id, nil
}
