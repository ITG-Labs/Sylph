package monitor

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	stampFile     = "registry.trust"
	identityFile  = "registry.db.identity"
	restoreMarker = ".restoring"
	initialStage  = ".initializing"
	restoreStage  = ".restore"
	backupID      = 0x53594c42
)

var registryFiles = []string{registryFile, issuerFile, stampFile, identityFile}
var sidecars = []string{"-wal", "-shm", "-journal"}

type trustStamp struct {
	ID         string
	Issuer     []byte
	State      int64
	Generation int64
}

func syncPath(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

func readStamp(dir string) (trustStamp, error) {
	stamp := trustStamp{State: -1, Generation: -1}
	path := filepath.Join(dir, stampFile)
	info, err := os.Lstat(path)
	if err != nil {
		return stamp, err
	}
	if !info.Mode().IsRegular() || info.Size() > 1024 {
		return stamp, errors.New("invalid trust stamp")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return stamp, err
	}
	if err := json.Unmarshal(b, &stamp); err != nil || uuid.Validate(stamp.ID) != nil ||
		len(stamp.Issuer) != 32 || stamp.State < 0 || stamp.Generation < 0 {
		return trustStamp{}, errors.New("invalid trust stamp")
	}
	return stamp, nil
}

func writeStamp(dir string, stamp trustStamp) error {
	data, err := json.Marshal(stamp)
	if err != nil {
		return err
	}
	path := filepath.Join(dir, stampFile)
	temp := path + ".new"
	if err := os.Remove(temp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(temp, path); err != nil {
		return err
	}
	return syncPath(dir)
}

const stampQuery = `SELECT id,issuer_hash,state_version,coalesce((SELECT max(generation) FROM hosts),0) FROM schema_version`

func scanStamp(row *sql.Row) (trustStamp, error) {
	var stamp trustStamp
	err := row.Scan(&stamp.ID, &stamp.Issuer, &stamp.State, &stamp.Generation)
	return stamp, err
}

func (reg *Registry) writeTrust(ctx context.Context, change func(*sql.Tx) error) error {
	conn, err := reg.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	tx, err := conn.BeginTx(context.WithoutCancel(ctx), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	prev, err := readStamp(reg.dir)
	if err != nil {
		return err
	}
	current, err := scanStamp(tx.QueryRowContext(ctx, stampQuery))
	if err != nil {
		return err
	}
	if prev.ID != reg.id || current.ID != reg.id || current.State != prev.State || !bytes.Equal(current.Issuer, prev.Issuer) {
		return errTrustMismatch
	}
	if err := change(tx); err != nil {
		return err
	}
	stamp, err := scanStamp(tx.QueryRowContext(ctx, stampQuery))
	if err != nil {
		return err
	}
	if stamp.State != prev.State {
		stamp.Generation = max(prev.Generation, stamp.Generation)
		if err := writeStamp(reg.dir, stamp); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func checkMarker(dir string) error {
	if _, err := os.Lstat(filepath.Join(dir, restoreMarker)); !errors.Is(err, os.ErrNotExist) {
		return errors.New("registry restore incomplete; repeat offline restore")
	}
	return nil
}

func checkSidecars(path string) error {
	for _, suffix := range sidecars {
		if _, err := os.Lstat(path + suffix); !errors.Is(err, os.ErrNotExist) {
			return errors.New("unexpected SQLite sidecar")
		}
	}
	return nil
}

func initializeRegistry(ctx context.Context, dir string) error {
	path := filepath.Join(dir, registryFile)
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() != initialStage && entry.Name() != issuerFile && entry.Name() != stampFile && entry.Name() != identityFile {
			return errors.New("refusing to initialize a nonempty registry directory")
		}
	}
	stage := filepath.Join(dir, initialStage)
	if info, err := os.Lstat(stage); err == nil && !info.IsDir() {
		return errors.New("invalid registry staging directory")
	}
	var partial []string
	for _, name := range registryFiles[1:] {
		live := filepath.Join(dir, name)
		info, err := os.Lstat(live)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		src, srcErr := os.Lstat(filepath.Join(stage, name))
		if err != nil || srcErr != nil || !info.Mode().IsRegular() || !os.SameFile(info, src) {
			return errors.New("missing registry with existing state")
		}
		partial = append(partial, live)
	}
	for _, live := range partial {
		if err := os.Remove(live); err != nil {
			return err
		}
	}
	if err := syncPath(dir); err != nil {
		return err
	}
	if err := os.RemoveAll(stage); err != nil {
		return err
	}
	if err := os.Mkdir(stage, 0700); err != nil {
		return err
	}
	reg, err := openDatabase(ctx, stage, newDatabase)
	if err != nil {
		return err
	}
	if err := reg.finishStage(ctx); err != nil {
		return err
	}
	if err := syncPath(dir); err != nil {
		return err
	}
	for _, name := range registryFiles[1:] {
		if err := os.Link(filepath.Join(stage, name), filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	if err := syncPath(dir); err != nil {
		return err
	}
	if err := os.Link(filepath.Join(stage, registryFile), path); err != nil {
		return err
	}
	return syncPath(dir)
}

func (reg *Registry) finishStage(ctx context.Context) error {
	stamp, err := scanStamp(reg.db.QueryRowContext(ctx, stampQuery))
	if err := errors.Join(err, reg.Close()); err != nil {
		return err
	}
	path := filepath.Join(reg.dir, registryFile)
	if err := checkSidecars(path); err != nil {
		return err
	}
	if err := syncPath(path); err != nil {
		return err
	}
	if err := os.Link(path, filepath.Join(reg.dir, identityFile)); err != nil {
		return err
	}
	return writeStamp(reg.dir, stamp)
}

func externalPath(dir, path string) (string, error) {
	base, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(abs))
	if err != nil {
		return "", err
	}
	abs = filepath.Join(parent, filepath.Base(abs))
	if path == "" || abs == base || strings.HasPrefix(abs, base+"/") {
		return "", errors.New("use a standalone backup outside the registry directory")
	}
	return abs, checkSidecars(abs)
}

func ReconcileLegacy(ctx context.Context, dir, src string) error {
	reg, err := openRegistry(ctx, dir, false)
	if err != nil {
		return err
	}
	defer reg.Close()
	src, err = externalPath(reg.dir, src)
	if err != nil {
		return err
	}
	if info, err := os.Lstat(src); err != nil || !info.Mode().IsRegular() {
		return errInvalidData
	}
	return NewEngine(reg, nil, Config{}).importLegacy(ctx, src, true)
}

func ExportLegacy(ctx context.Context, dir, dst string) error {
	reg, err := openRegistry(ctx, dir, false)
	if err != nil {
		return err
	}
	defer reg.Close()
	dst, err = externalPath(reg.dir, dst)
	if err != nil {
		return err
	}
	parent := filepath.Dir(dst)
	stage, err := os.MkdirTemp(parent, ".legacy-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	path := filepath.Join(stage, "state.json")
	if err := NewEngine(reg, nil, Config{}).ExportLegacy(ctx, path); err != nil {
		return err
	}
	if err := os.Chmod(path, 0600); err != nil {
		return err
	}
	if err := syncPath(path); err != nil {
		return err
	}
	if err := os.Rename(path, dst); err != nil {
		return err
	}
	return syncPath(parent)
}

func Backup(ctx context.Context, dir, dst string) error {
	reg, err := openRegistry(ctx, dir, false)
	if err != nil {
		return err
	}
	defer reg.Close()
	dst, err = externalPath(reg.dir, dst)
	if err != nil {
		return err
	}
	parent := filepath.Dir(dst)
	stage, err := os.MkdirTemp(parent, ".backup-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	path := filepath.Join(stage, registryFile)
	if _, err := reg.db.ExecContext(ctx, "VACUUM INTO ?", path); err != nil {
		return err
	}
	if err := os.Chmod(path, 0600); err != nil {
		return err
	}
	snapshot, err := openDatabase(ctx, stage, liveDatabase)
	if err != nil {
		return err
	}
	_, err = snapshot.db.ExecContext(ctx, fmt.Sprintf("PRAGMA application_id=%d", backupID))
	if err := errors.Join(err, snapshot.integrity(ctx), snapshot.Close()); err != nil {
		return err
	}
	if err := checkSidecars(path); err != nil {
		return err
	}
	if err := syncPath(path); err != nil {
		return err
	}
	if err := os.Link(path, dst); err != nil {
		return err
	}
	if err := syncPath(parent); err != nil {
		return err
	}
	return reg.writeTrust(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, insertAudit, reg.now().Unix(), "offline", "backup", reg.id, "ok")
		return err
	})
}

func (reg *Registry) integrity(ctx context.Context) error {
	var result string
	if err := reg.db.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&result); err != nil {
		return err
	}
	if result != "ok" {
		return errors.New("registry integrity check failed")
	}
	var invalid bool
	if err := reg.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_foreign_key_check)").Scan(&invalid); err != nil {
		return err
	}
	if invalid {
		return errors.New("registry foreign key check failed")
	}
	return nil
}

func Restore(ctx context.Context, dir, src string) error {
	return restore(ctx, dir, src, func(string) error { return ctx.Err() })
}

func restore(ctx context.Context, dir, src string, checkpoint func(string) error) error {
	lock, err := lockRegistry(ctx, dir, true)
	if err != nil {
		return err
	}
	defer lock.Close()
	dir = lock.Name()
	marker := filepath.Join(dir, restoreMarker)
	f, err := os.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err == nil {
		if err := errors.Join(f.Sync(), f.Close()); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrExist) {
		return err
	}
	if err := lock.Sync(); err != nil {
		return err
	}
	if err := checkpoint("marked"); err != nil {
		return err
	}
	src, err = externalPath(dir, src)
	if err != nil {
		return err
	}
	if info, err := os.Lstat(src); err != nil || !info.Mode().IsRegular() || info.Size() < sqliteHeaderSize {
		return errors.New("invalid registry backup")
	}
	stage := filepath.Join(dir, restoreStage)
	if err := os.RemoveAll(stage); err != nil {
		return err
	}
	if err := os.Mkdir(stage, 0700); err != nil {
		return err
	}
	prev, _ := readStamp(dir)
	if err := stageRestore(ctx, stage, src, prev.Generation); err != nil {
		return err
	}
	if err := checkpoint("staged"); err != nil {
		return err
	}
	for _, suffix := range sidecars {
		if err := os.Remove(filepath.Join(dir, registryFile+suffix)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if err := checkpoint("sidecars"); err != nil {
		return err
	}
	for i, name := range registryFiles {
		if err := os.Rename(filepath.Join(stage, name), filepath.Join(dir, name)); err != nil {
			return err
		}
		if err := checkpoint([]string{"database", "issuer", "stamp", "identity"}[i]); err != nil {
			return err
		}
	}
	if err := os.Remove(stage); err != nil {
		return err
	}
	if err := os.RemoveAll(filepath.Join(dir, initialStage)); err != nil {
		return err
	}
	if err := lock.Sync(); err != nil {
		return err
	}
	reg, err := openDatabase(ctx, dir, liveDatabase)
	if err != nil {
		return err
	}
	if err := errors.Join(reg.verifyRestore(ctx), reg.Close()); err != nil {
		return err
	}
	if err := lock.Sync(); err != nil {
		return err
	}
	if err := checkpoint("verified"); err != nil {
		return err
	}
	if err := os.Remove(marker); err != nil {
		return err
	}
	return lock.Sync()
}

func stageRestore(ctx context.Context, dir, src string, generation int64) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(filepath.Join(dir, registryFile), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err := errors.Join(err, out.Close()); err != nil {
		return err
	}
	reg, err := openDatabase(ctx, dir, restoreSource)
	if err != nil {
		return err
	}
	defer reg.Close()
	if err := reg.integrity(ctx); err != nil {
		return err
	}
	now := time.Now().UTC()
	hash, err := createIssuer(dir, now)
	if err != nil {
		return err
	}
	tx, err := reg.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `PRAGMA application_id=0;
		DELETE FROM bindings;
		DELETE FROM collector_contact;
		DELETE FROM collector_parts;
		UPDATE credentials SET revoked_at=?1 WHERE revoked_at IS NULL;
		UPDATE requests SET status='revoked', token_hash=NULL, secret_hash=NULL
			WHERE status IN ('pending','claimed','approved') OR token_hash IS NOT NULL OR secret_hash IS NOT NULL;
		UPDATE hosts SET status='reenroll_required',generation=max(generation,?2);
		UPDATE schema_version SET issuer_hash=?3;
		DELETE FROM outbox WHERE sent_at IS NULL;
		DELETE FROM incident_snapshots WHERE source GLOB 'host:*' OR source GLOB 'collector:*';
		INSERT INTO incident_history(incident_id,at,kind,level,problem)
			SELECT id,?1*1000000000,'restore',0,problem FROM incidents
			WHERE closed_at IS NULL AND (source GLOB 'host:*' OR source GLOB 'collector:*');
		UPDATE incidents SET closed_at=?1*1000000000,reason='restore',status='resolved'
			WHERE closed_at IS NULL AND (source GLOB 'host:*' OR source GLOB 'collector:*');
		DELETE FROM recovery_events WHERE delivered_at IS NULL`, now.Unix(), max(generation, now.UnixMilli()), hash); err != nil {
		return err
	}
	id := uuid.NewString()
	if _, err := tx.ExecContext(ctx, "INSERT INTO recovery_events(id,at,hosts) SELECT ?,?,count(*) FROM hosts", id, now.Unix()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, insertAudit, now.Unix(), "offline", "restore", id, "ok"); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return reg.finishStage(ctx)
}

func (reg *Registry) verifyRestore(ctx context.Context) error {
	if err := checkDatabaseFile(reg); err != nil {
		return err
	}
	stamp, err := readStamp(reg.dir)
	if err != nil {
		return err
	}
	current, err := scanStamp(reg.db.QueryRowContext(ctx, stampQuery))
	if err != nil {
		return err
	}
	if stamp.ID != current.ID || stamp.State != current.State || stamp.Generation != current.Generation || !bytes.Equal(stamp.Issuer, current.Issuer) {
		return errors.New("restored registry trust mismatch")
	}
	if _, err := reg.parseIssuer(current.Issuer, nil); err != nil {
		return err
	}
	var unsafe bool
	if err := reg.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM credentials WHERE revoked_at IS NULL)
		OR EXISTS(SELECT 1 FROM requests WHERE token_hash IS NOT NULL OR secret_hash IS NOT NULL OR status IN ('pending','claimed','approved'))
		OR EXISTS(SELECT 1 FROM hosts WHERE status!='reenroll_required') OR EXISTS(SELECT 1 FROM bindings)
		OR EXISTS(SELECT 1 FROM outbox WHERE sent_at IS NULL)
		OR (SELECT count(*) FROM recovery_events WHERE delivered_at IS NULL)!=1`).Scan(&unsafe); err != nil {
		return err
	}
	if unsafe {
		return errors.New("incomplete registry reset")
	}
	return reg.integrity(ctx)
}
