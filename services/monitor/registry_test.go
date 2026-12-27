package monitor

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

const testHostID = "7e66753b-44ed-4063-80c3-85effffa7752"

func testRegistry(t *testing.T, dir string) *Registry {
	t.Helper()
	reg, err := OpenRegistry(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reg.Close() })
	return reg
}

func registryExec(t *testing.T, reg *Registry, query string, args ...any) {
	t.Helper()
	err := reg.writeTrust(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), query, args...)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestRegistryReopen(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state ?#")
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	reg := testRegistry(t, dir)
	registryID := reg.id
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0700 {
		t.Fatalf("insecure registry directory: %v, %v", info, err)
	}
	var journal string
	if err := reg.db.QueryRow("PRAGMA journal_mode").Scan(&journal); err != nil || journal != "wal" {
		t.Fatalf("journal = %q: %v", journal, err)
	}
	if _, err := reg.db.Exec("INSERT INTO bindings(host_id, role, cn) VALUES ('missing','panel','panel')"); err == nil {
		t.Fatal("orphaned binding accepted")
	}
	registryExec(t, reg, "INSERT INTO hosts(id, name) VALUES (?, 'alpha')", testHostID)
	registryExec(t, reg, "INSERT INTO bindings(host_id, role, cn) VALUES (?, 'panel','panel')", testHostID)
	if err := reg.Close(); err != nil {
		t.Fatal(err)
	}
	reg = testRegistry(t, dir)
	var id string
	var schemaVersion, stateVersion int
	err := reg.db.QueryRow(`SELECT h.id, v.version, v.state_version FROM hosts h
		JOIN bindings b ON b.host_id=h.id CROSS JOIN schema_version v WHERE h.name='alpha'`).Scan(&id, &schemaVersion, &stateVersion)
	if err != nil || id != testHostID || registryID == "" || reg.id != registryID || schemaVersion != 1 || stateVersion < 2 {
		t.Fatalf("id=%q schema=%d state=%d err=%v", id, schemaVersion, stateVersion, err)
	}
	if _, err := reg.db.Exec("UPDATE schema_version SET version=2"); err != nil {
		t.Fatal(err)
	}
	if err := reg.Close(); err != nil {
		t.Fatal(err)
	}
	if newer, err := OpenRegistry(t.Context(), dir); err == nil {
		newer.Close()
		t.Fatal("newer schema accepted")
	}

	t.Run("canceled first open", func(t *testing.T) {
		dir := t.TempDir()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if reg, err := OpenRegistry(ctx, dir); err == nil {
			reg.Close()
			t.Fatal("canceled open succeeded")
		}
		testRegistry(t, dir)
	})
	for name, damage := range map[string]string{
		"missing table":   "DROP TABLE credentials",
		"missing trigger": "DROP TRIGGER credentials_UPDATE",
		"replaced trigger": `DROP TRIGGER credentials_UPDATE;
			CREATE TRIGGER unrelated AFTER UPDATE ON credentials BEGIN SELECT 1; END`,
		"no-op trigger": `DROP TRIGGER credentials_UPDATE;
			CREATE TRIGGER credentials_UPDATE AFTER UPDATE ON credentials BEGIN SELECT 1; END`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			reg := testRegistry(t, dir)
			if _, err := reg.db.Exec(damage); err != nil {
				t.Fatal(err)
			}
			if err := reg.Close(); err != nil {
				t.Fatal(err)
			}
			if reg, err := OpenRegistry(t.Context(), dir); err == nil {
				reg.Close()
				t.Fatal("incomplete schema accepted")
			}
		})
	}
	for name, data := range map[string][]byte{"truncated": {}, "corrupt": bytes.Repeat([]byte("damaged registry"), 256)} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			file := filepath.Join(dir, "registry.db")
			if err := os.WriteFile(file, data, 0600); err != nil {
				t.Fatal(err)
			}
			if reg, err := OpenRegistry(t.Context(), dir); err == nil {
				reg.Close()
				t.Fatal("damaged registry accepted")
			}
			if got, err := os.ReadFile(file); err != nil || !bytes.Equal(got, data) {
				t.Fatalf("damaged file changed: %q, %v", got, err)
			}
		})
	}
}
