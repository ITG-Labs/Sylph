package monitor

import (
	"bytes"
	"context"
	"crypto/x509"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
	_, err := reg.db.Exec("INSERT INTO bindings(host_id,role,cn) VALUES (?, 'panel','panel')", bid.HostID)
	recoveryOK(t, err)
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
	for _, step := range []string{"marked", "staged", "sidecars", "database", "issuer", "stamp", "verified"} {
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
	recoveryOK(t, os.WriteFile(path, backup, 0600))
	assertBlocked(t, dir)
	recoveryOK(t, os.WriteFile(path, snapshot, 0600))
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
	for n := 0; n <= 3; n++ {
		t.Run(fmt.Sprintf("partially published %d", n), func(t *testing.T) {
			dir := t.TempDir()
			stage := filepath.Join(dir, ".initializing")
			if n == 0 {
				recoveryOK(t, os.Mkdir(stage, 0700))
				recoveryOK(t, os.WriteFile(filepath.Join(stage, registryFile), nil, 0600))
			} else {
				staged := testRegistry(t, stage)
				recoveryOK(t, staged.Close())
				for _, name := range []string{"collector-ca.pem", "registry.trust", "registry.db"}[:n] {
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
	_, id := f.enroll(t, "")
	dir := t.TempDir()
	for _, name := range []string{registryFile, registryFile + "-wal", issuerFile, stampFile} {
		b, err := os.ReadFile(filepath.Join(f.api.reg.dir, name))
		recoveryOK(t, err)
		recoveryOK(t, os.WriteFile(filepath.Join(dir, name), b, 0600))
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
	for _, name := range []string{stampFile, issuerFile} {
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
