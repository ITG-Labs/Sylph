package monitor

import (
	"bytes"
	"context"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ITG-Labs/sylph/pkg/mtls"
)

func recoveryOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (f *enrollmentFixture) enroll(t *testing.T, host string) (*x509.Certificate, Identity) {
	t.Helper()
	_, csr := collectorCSR(t)
	p := f.claim(t, f.invite(t, host), csr)
	recoveryOK(t, f.api.Approve(t.Context(), "admin", p.ID, p.Fingerprint))
	cert, err := mtls.ParseCertPEM(f.poll(t, p, 200).CertPEM)
	recoveryOK(t, err)
	id, err := f.api.reg.Active(t.Context(), cert)
	recoveryOK(t, err)
	return cert, id
}

func (f *enrollmentFixture) reopen(t *testing.T) *Registry {
	t.Helper()
	reg := testRegistry(t, f.api.reg.dir)
	reg.now = func() time.Time { return f.now }
	recoveryOK(t, reg.Ready(t.Context()))
	var err error
	f.api, err = NewAPI(reg, f.cfg)
	recoveryOK(t, err)
	return reg
}

func assertBlocked(t *testing.T, dir string) {
	t.Helper()
	if reg, err := OpenRegistry(t.Context(), dir); err == nil {
		reg.Close()
		t.Fatal("unsafe registry reopened")
	}
}

func TestInterruptedTrustCommit(t *testing.T) {
	ctx := t.Context()
	f := setupEnrollment(t)
	cert, _ := f.enroll(t, "")
	dir := f.api.reg.dir
	dst := filepath.Join(t.TempDir(), "backup.db")
	recoveryOK(t, f.api.reg.Close())
	recoveryOK(t, Backup(ctx, dir, dst))
	reg := f.reopen(t)
	before, err := readStamp(dir)
	recoveryOK(t, err)
	err = reg.writeTrust(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `PRAGMA defer_foreign_keys=ON;
			INSERT INTO bindings(host_id,role,cn) VALUES ('missing','panel','panel')`)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "FOREIGN KEY") {
		t.Fatalf("expected deferred constraint failure, got %v", err)
	}
	after, err := readStamp(dir)
	recoveryOK(t, err)
	if after.State != before.State+1 {
		t.Fatal("commit did not fail after publication")
	}
	if err := reg.Ready(ctx); err == nil {
		t.Error("uncommitted state trusted on live connection")
	}
	recoveryOK(t, reg.Close())
	if opened, err := OpenRegistry(ctx, dir); err == nil {
		opened.Close()
		t.Fatal("unsafe registry reopened")
	} else if !strings.Contains(err.Error(), "offline restore") || strings.Contains(err.Error(), before.ID) {
		t.Errorf("unsafe or missing operator diagnostic: %v", err)
	}
	assertBlocked(t, dir)
	rt := testRuntime(t, f, &runtimeMessages{})
	rt.cfg.RegistryDir = dir
	var logs bytes.Buffer
	rt.log = slog.New(slog.NewTextHandler(&logs, nil))
	rt.fail(errors.New("registry startup still pending"))
	rt.checkRegistry(ctx)
	rt.checkRegistry(ctx)
	if rt.lock != nil {
		recoveryOK(t, rt.lock.Close())
	}
	if strings.Count(logs.String(), "offline restore") != 1 || strings.Contains(logs.String(), before.ID) {
		t.Errorf("missing or repeated late mismatch diagnostic: %s", logs.String())
	}
	recoveryOK(t, Restore(ctx, dir, dst))
	reg = f.reopen(t)
	if _, err := reg.Active(ctx, cert); !errors.Is(err, errInactive) {
		t.Fatalf("old certificate after recovery: %v", err)
	}
}

func TestRestoreRequiresAll(t *testing.T) {
	ctx := t.Context()
	f := setupEnrollment(t)
	oldRoot, sylph := f.api.collectorCA, f.api.sylphCA
	a, aid := f.enroll(t, "")
	b, bid := f.enroll(t, "")
	f.now = b.NotAfter.Add(-24 * time.Hour)
	_, csr := collectorCSR(t)
	p := f.claim(t, f.invite(t, ""), csr)
	inv := f.invite(t, "")
	reg := f.api.reg
	dir := reg.dir
	registryExec(t, reg, "INSERT INTO bindings(host_id,role,cn) VALUES (?, 'panel','panel')", bid.HostID)
	history := func() string {
		t.Helper()
		var got string
		recoveryOK(t, reg.db.QueryRow(`SELECT group_concat(id||':'||at||':'||actor||':'||action||':'||target||':'||outcome ORDER BY id)
			FROM audit WHERE target=? OR target IN (SELECT id FROM requests WHERE host_id=?)`, bid.HostID, bid.HostID).Scan(&got))
		return got
	}
	original := history()
	dst := filepath.Join(t.TempDir(), "snap ?#.db")
	if Backup(ctx, dir, dst) == nil || Restore(ctx, dir, dst) == nil {
		t.Fatal("offline operation allowed with active Monitor")
	}
	recoveryOK(t, reg.Close())
	recoveryOK(t, Backup(ctx, dir, dst))
	if Backup(ctx, dir, dst) == nil {
		t.Fatal("overwrote backup")
	}
	data, err := os.ReadFile(dst)
	recoveryOK(t, err)
	if info, err := os.Stat(dst); err != nil || info.Mode().Perm() != 0600 || bytes.Contains(data, []byte("PRIVATE KEY")) {
		t.Fatal("unsafe backup")
	}
	reg = f.reopen(t)
	if Restore(ctx, dir, dst) == nil {
		t.Fatal("restore of valid backup acquired live registry")
	}
	recoveryOK(t, f.api.Revoke(ctx, aid.HostID, "admin"))
	recoveryOK(t, reg.Close())
	recoveryOK(t, Restore(ctx, dir, dst))
	reg = f.reopen(t)
	if oldRoot.Equal(f.api.collectorCA) || !sylph.Equal(f.api.sylphCA) || original != history() {
		t.Fatal("wrong root rotation or lost history")
	}
	for query, want := range map[string]int{
		"SELECT count(*) FROM credentials WHERE revoked_at IS NULL":                                                            0,
		"SELECT count(*) FROM requests WHERE token_hash IS NOT NULL OR secret_hash IS NOT NULL":                                0,
		"SELECT count(*) FROM bindings":                                                                                        0,
		"SELECT count(*) FROM hosts WHERE status='reenroll_required'":                                                          4,
		"SELECT count(*) FROM recovery_events WHERE delivered_at IS NULL AND hosts=4":                                          1,
		"SELECT count(*) FROM audit JOIN recovery_events ON target=recovery_events.id WHERE action='restore' AND outcome='ok'": 1,
	} {
		var n int
		recoveryOK(t, reg.db.QueryRow(query).Scan(&n))
		if n != want {
			t.Fatalf("%s = %d, want %d", query, n, want)
		}
	}
	checkOld := func() {
		t.Helper()
		for cert, id := range map[*x509.Certificate]Identity{a: aid, b: bid} {
			f.call(t, "/collector/metrics", nil, cert, 403, nil)
			f.call(t, "/collector/renew", nil, cert, 403, nil)
			if _, err := reg.Active(ctx, cert); !errors.Is(err, errInactive) {
				t.Fatalf("old active: %v", err)
			}
			if _, err := f.api.renew(context.WithValue(ctx, identityKey{}, id), cert); !errors.Is(err, errInactive) {
				t.Fatalf("stale authorization renewed: %v", err)
			}
		}
	}
	checkOld()
	f.poll(t, p, 410)
	f.call(t, "/admin/requests/"+p.ID+"/approve", map[string]string{"fingerprint": p.Fingerprint}, nil, 410, nil)
	f.call(t, "/enroll/claim", map[string]any{"token": inv.Token, "csr": csr}, nil, 410, nil)
	c, id := f.enroll(t, bid.HostID)
	if id.HostID != bid.HostID || id.Generation <= bid.Generation || c.CheckSignatureFrom(oldRoot) == nil {
		t.Fatal("identity changed, generation reused or old root trusted")
	}
	if !bytes.HasPrefix([]byte(history()), []byte(original+",")) {
		t.Fatal("lost original history after re-enrollment")
	}
	checkOld()
	recoveryOK(t, reg.Close())
	reg = f.reopen(t)
	got, err := reg.Active(ctx, c)
	if err != nil || got != id {
		t.Fatalf("restored trust lost on restart: %+v %v", got, err)
	}
	checkOld()
}

func TestRestoreInterrupted(t *testing.T) {
	ctx := t.Context()
	f := setupEnrollment(t)
	cert, _ := f.enroll(t, "")
	dir := f.api.reg.dir
	recoveryOK(t, f.api.reg.Close())
	src := filepath.Join(t.TempDir(), "backup.db")
	recoveryOK(t, Backup(ctx, dir, src))
	for _, step := range []string{"marked", "staged", "sidecars", "database", "issuer", "stamp", "identity", "verified"} {
		t.Run(step, func(t *testing.T) {
			err := restore(ctx, dir, src, func(phase string) error {
				if phase == step {
					assertBlocked(t, dir)
					return context.Canceled
				}
				return nil
			})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("did not interrupt at %s: %v", step, err)
			}
			assertBlocked(t, dir)
			if Backup(ctx, dir, filepath.Join(t.TempDir(), "bad")) == nil {
				t.Fatal("backed up interrupted restore")
			}
			recoveryOK(t, Restore(ctx, dir, src))
			reg := f.reopen(t)
			if _, err := reg.Active(ctx, cert); !errors.Is(err, errInactive) {
				t.Fatal("old certificate accepted")
			}
			var n int
			recoveryOK(t, reg.db.QueryRow("SELECT count(*) FROM recovery_events").Scan(&n))
			if n != 1 {
				t.Fatalf("recovery events: %d", n)
			}
			recoveryOK(t, reg.Close())
		})
	}
}

func TestRestartKeepsTrust(t *testing.T) {
	ctx := t.Context()
	f := setupEnrollment(t)
	b, bid := f.enroll(t, "")
	dir := f.api.reg.dir
	assertBlocked(t, dir)
	recoveryOK(t, f.api.reg.Close())
	reg := f.reopen(t)
	got, err := reg.Active(ctx, b)
	if err != nil || got != bid {
		t.Fatalf("trust lost: %+v %v", got, err)
	}
	path := filepath.Join(dir, registryFile)
	recoveryOK(t, reg.Close())
	snapshot, err := os.ReadFile(path)
	recoveryOK(t, err)
	dst := filepath.Join(t.TempDir(), "snapshot")
	recoveryOK(t, Backup(ctx, dir, dst))
	backup, err := os.ReadFile(dst)
	recoveryOK(t, err)
	reg = f.reopen(t)
	_, newer := f.enroll(t, bid.HostID)
	recoveryOK(t, reg.Close())
	beforeRevoke, err := os.ReadFile(path)
	recoveryOK(t, err)
	reg = f.reopen(t)
	recoveryOK(t, f.api.Revoke(ctx, bid.HostID, "admin"))
	recoveryOK(t, reg.Close())
	for _, raw := range [][]byte{beforeRevoke, snapshot, backup} {
		recoveryOK(t, os.WriteFile(path, raw, 0600))
		assertBlocked(t, dir)
	}
	recoveryOK(t, Restore(ctx, dir, dst))
	reg = f.reopen(t)
	if _, err := reg.Active(ctx, b); !errors.Is(err, errInactive) {
		t.Fatal("revocation rolled back")
	}
	if _, got := f.enroll(t, bid.HostID); got.Generation <= newer.Generation {
		t.Fatal("reused a post-snapshot generation")
	}
}

func TestRestartKeepsTrustFreshness(t *testing.T) {
	for _, action := range []string{"audit-denial", "audit-transition", "backup", "backup-header", "physical-replacement", "same-database"} {
		t.Run(action, func(t *testing.T) {
			ctx := t.Context()
			f := setupEnrollment(t)
			cert, id := f.enroll(t, "")
			reg := f.api.reg
			dir := reg.dir
			path := filepath.Join(dir, registryFile)
			_, err := reg.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
			recoveryOK(t, err)
			recoveryOK(t, reg.Close())
			snapshot, err := os.ReadFile(path)
			recoveryOK(t, err)
			info, err := os.Stat(path)
			recoveryOK(t, err)
			switch action {
			case "audit-denial", "audit-transition":
				reg = f.reopen(t)
				if action == "audit-denial" {
					recoveryOK(t, reg.auditDenial(ctx, "unknown", "approve"))
				} else {
					var request string
					recoveryOK(t, reg.db.QueryRow("SELECT request_id FROM credentials WHERE serial=?", id.Serial).Scan(&request))
					_, err := f.api.request(ctx, "admin", request)
					recoveryOK(t, err)
				}
				recoveryOK(t, reg.Close())
				recoveryOK(t, os.WriteFile(path, snapshot, 0600))
			case "backup":
				recoveryOK(t, Backup(ctx, dir, filepath.Join(t.TempDir(), "snapshot")))
				recoveryOK(t, os.WriteFile(path, snapshot, 0600))
			case "backup-header":
				db, err := sql.Open("sqlite", path)
				recoveryOK(t, err)
				_, err = db.Exec("PRAGMA application_id=0x53594c42")
				recoveryOK(t, err)
				recoveryOK(t, db.Close())
			case "physical-replacement":
				recoveryOK(t, os.WriteFile(path+".copy", snapshot, 0600))
				recoveryOK(t, os.Rename(path+".copy", path))
			case "same-database":
				recoveryOK(t, os.Rename(path, path+".offline"))
				assertBlocked(t, dir)
				recoveryOK(t, os.Rename(path+".offline", path))
				changed := info.ModTime().Add(-time.Hour)
				recoveryOK(t, os.Chtimes(path, changed, changed))
				reg = f.reopen(t)
				got, err := reg.Active(ctx, cert)
				if err != nil || got != id {
					t.Fatalf("same database lost trust: %+v %v", got, err)
				}
				return
			}
			recoveryOK(t, os.Chtimes(path, info.ModTime(), info.ModTime()))
			assertBlocked(t, dir)
		})
	}
}

func TestRestartKeepsTrustIncompleteStamp(t *testing.T) {
	t.Run("zero state", func(t *testing.T) {
		dir := t.TempDir()
		reg := testRegistry(t, dir)
		recoveryOK(t, reg.Close())
		path := filepath.Join(dir, stampFile)
		full, err := os.ReadFile(path)
		recoveryOK(t, err)
		var fields map[string]json.RawMessage
		recoveryOK(t, json.Unmarshal(full, &fields))
		delete(fields, "State")
		partial, err := json.Marshal(fields)
		recoveryOK(t, err)
		recoveryOK(t, os.WriteFile(path, partial, 0600))
		assertBlocked(t, dir)
	})
	f := setupEnrollment(t)
	_, id := f.enroll(t, "")
	dir := f.api.reg.dir
	path := filepath.Join(dir, registryFile)
	stamp := filepath.Join(dir, stampFile)
	recoveryOK(t, f.api.reg.Close())
	before, err := os.ReadFile(path)
	recoveryOK(t, err)
	reg := f.reopen(t)
	recoveryOK(t, f.api.Revoke(t.Context(), id.HostID, "admin"))
	recoveryOK(t, reg.Close())
	full, err := os.ReadFile(stamp)
	recoveryOK(t, err)
	for _, field := range []string{"Generation", "State"} {
		t.Run(field, func(t *testing.T) {
			if field == "State" {
				recoveryOK(t, os.WriteFile(path, before, 0600))
			}
			var fields map[string]json.RawMessage
			recoveryOK(t, json.Unmarshal(full, &fields))
			delete(fields, field)
			for _, null := range []bool{false, true} {
				if null {
					fields[field] = json.RawMessage("null")
				}
				partial, err := json.Marshal(fields)
				recoveryOK(t, err)
				recoveryOK(t, os.WriteFile(stamp, partial, 0600))
				assertBlocked(t, dir)
			}
		})
	}
}

func TestRestoreInterruptedEarlySource(t *testing.T) {
	for _, kind := range []string{"missing", "short", "wal", "inside-registry"} {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			f := setupEnrollment(t)
			cert, _ := f.enroll(t, "")
			dir := f.api.reg.dir
			recoveryOK(t, f.api.reg.Close())
			good := filepath.Join(t.TempDir(), "snapshot")
			recoveryOK(t, Backup(ctx, dir, good))
			src := good + ".bad"
			switch kind {
			case "short":
				recoveryOK(t, os.WriteFile(src, []byte("SQLite"), 0600))
			case "wal":
				recoveryOK(t, os.Link(good, src))
				recoveryOK(t, os.WriteFile(src+"-wal", []byte("WAL"), 0600))
			case "inside-registry":
				src = filepath.Join(dir, registryFile)
			}
			if Restore(ctx, dir, src) == nil {
				t.Fatal("invalid source accepted")
			}
			assertBlocked(t, dir)
			recoveryOK(t, Restore(ctx, dir, good))
			reg := f.reopen(t)
			if _, err := reg.Active(ctx, cert); !errors.Is(err, errInactive) {
				t.Fatalf("old certificate accepted after retry: %v", err)
			}
		})
	}
}

func TestRestoreInterruptedInvalidSource(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	reg := testRegistry(t, dir)
	recoveryOK(t, reg.Close())
	src := filepath.Join(t.TempDir(), "backup")
	recoveryOK(t, Backup(ctx, dir, src))
	for i, stmt := range []string{"UPDATE schema_version SET version=99", "DROP TRIGGER hosts_UPDATE", "DROP TABLE requests", "PRAGMA application_id=999",
		`CREATE TRIGGER undo_reset AFTER INSERT ON audit BEGIN UPDATE credentials SET revoked_at=NULL; END`} {
		dst := filepath.Join(t.TempDir(), fmt.Sprint(i))
		recoveryOK(t, Backup(ctx, dir, dst))
		db, err := sql.Open("sqlite", dst)
		recoveryOK(t, err)
		_, err = db.Exec(stmt)
		recoveryOK(t, err)
		recoveryOK(t, db.Close())
		if Restore(ctx, dir, dst) == nil {
			t.Fatal("invalid schema accepted")
		}
		assertBlocked(t, dir)
		recoveryOK(t, Restore(ctx, dir, src))
	}
}

func TestRestartKeepsTrustRenewal(t *testing.T) {
	ctx := t.Context()
	f := setupEnrollment(t)
	old, id := f.enroll(t, "")
	f.now = old.NotAfter.Add(-time.Hour)
	next, err := f.api.renew(context.WithValue(ctx, identityKey{}, id), old)
	recoveryOK(t, err)
	cert, err := mtls.ParseCertPEM(next.CertPEM)
	recoveryOK(t, err)
	dir := f.api.reg.dir
	path := filepath.Join(dir, registryFile)
	recoveryOK(t, f.api.reg.Close())
	before, err := os.ReadFile(path)
	recoveryOK(t, err)
	reg := f.reopen(t)
	_, err = reg.Active(ctx, cert)
	recoveryOK(t, err)
	recoveryOK(t, reg.Close())
	reg = f.reopen(t)
	if _, err := f.api.renew(context.WithValue(ctx, identityKey{}, id), old); !errors.Is(err, errInactive) {
		t.Fatalf("retired credential renewed: %v", err)
	}
	recoveryOK(t, reg.Close())
	recoveryOK(t, os.WriteFile(path, before, 0600))
	assertBlocked(t, dir)
}

func TestRestartKeepsTrustGuardedCreation(t *testing.T) {
	ctx := t.Context()
	for _, name := range []string{"registry.trust", "registry.db-wal", "collector-ca.pem", "state.json"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, name)
			recoveryOK(t, os.WriteFile(path, []byte("existing"), 0600))
			assertBlocked(t, dir)
			data, err := os.ReadFile(path)
			if err != nil || string(data) != "existing" {
				t.Fatal("damaged preexisting state")
			}
		})
	}
	for n := 0; n <= 4; n++ {
		t.Run(fmt.Sprintf("partially published %d", n), func(t *testing.T) {
			dir := t.TempDir()
			stage := filepath.Join(dir, ".initializing")
			if n == 0 {
				recoveryOK(t, os.Mkdir(stage, 0700))
				recoveryOK(t, os.WriteFile(filepath.Join(stage, registryFile), nil, 0600))
			} else {
				staged := testRegistry(t, stage)
				recoveryOK(t, staged.Close())
				for _, name := range []string{"collector-ca.pem", "registry.trust", "registry.db.identity", "registry.db"}[:n] {
					recoveryOK(t, os.Link(filepath.Join(stage, name), filepath.Join(dir, name)))
				}
			}
			reg := testRegistry(t, dir)
			recoveryOK(t, reg.Ready(ctx))
			if _, err := os.Stat(stage); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("initial staging artifacts left behind")
			}
			recoveryOK(t, reg.Close())
			recoveryOK(t, os.Remove(filepath.Join(dir, registryFile)))
			assertBlocked(t, dir)
		})
	}
}

func TestRestoreRequiresAllWAL(t *testing.T) {
	ctx := t.Context()
	f := setupEnrollment(t)
	dir := f.api.reg.dir
	reader, err := sql.Open("sqlite", filepath.Join(dir, registryFile))
	recoveryOK(t, err)
	defer reader.Close()
	tx, err := reader.BeginTx(ctx, nil)
	recoveryOK(t, err)
	defer func() { _ = tx.Rollback() }()
	var n int
	recoveryOK(t, tx.QueryRow("SELECT count(*) FROM hosts").Scan(&n))
	_, id := f.enroll(t, "")
	recoveryOK(t, f.api.reg.Close())
	if info, err := os.Stat(filepath.Join(dir, registryFile+"-wal")); err != nil || info.Size() == 0 {
		t.Fatal("expected uncheckpointed WAL")
	}
	src := filepath.Join(t.TempDir(), "standalone")
	recoveryOK(t, Backup(ctx, dir, src))
	target := filepath.Join(t.TempDir(), "new")
	recoveryOK(t, Restore(ctx, target, src))
	reg := testRegistry(t, target)
	var status string
	recoveryOK(t, reg.db.QueryRow("SELECT status FROM hosts WHERE id=?", id.HostID).Scan(&status))
	if status != "reenroll_required" {
		t.Fatalf("wrong status %q for WAL-only host", status)
	}
}

func TestRestartKeepsTrustOutage(t *testing.T) {
	f := setupEnrollment(t)
	c, _ := f.enroll(t, "")
	reg := f.api.reg
	marker := filepath.Join(reg.dir, ".restoring")
	recoveryOK(t, os.WriteFile(marker, nil, 0600))
	if reg.Ready(t.Context()) == nil {
		t.Fatal("ready despite restore marker")
	}
	f.call(t, "/collector/metrics", nil, c, 503, nil)
	f.call(t, "/enroll/claim", nil, nil, 503, nil)
	recoveryOK(t, os.Remove(marker))
	for _, name := range []string{stampFile, issuerFile, identityFile} {
		path := filepath.Join(reg.dir, name)
		recoveryOK(t, os.Rename(path, path+".offline"))
		if reg.Ready(t.Context()) == nil {
			t.Fatalf("ready without %s", name)
		}
		f.call(t, "/collector/renew", nil, c, 503, nil)
		recoveryOK(t, os.Rename(path+".offline", path))
		recoveryOK(t, reg.Ready(t.Context()))
	}
}
