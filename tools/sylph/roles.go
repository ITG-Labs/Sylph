package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/ITG-Labs/sylph/tools/sylph/internal/bundle"
	"github.com/ITG-Labs/sylph/tools/sylph/internal/compose"
	"github.com/ITG-Labs/sylph/tools/sylph/internal/envfile"
	"github.com/ITG-Labs/sylph/tools/sylph/internal/role"
)

type installed struct {
	Role *role.Role
	Dir  string
	Env  *envfile.Env
}

func roleDir(dir string, r *role.Role) (string, error) {
	if dir == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(cwd, "sylph-"+r.Name)
	}
	return filepath.Abs(dir)
}

func checkRoleDir(dir string) error {
	return checkInstallDir(dir, nil)
}

func checkInstallDir(dir string, r *role.Role) error {
	return checkInstallTarget(dir, r, "")
}

func checkInstallTarget(dir string, r *role.Role, retry string) error {
	if retry != "" {
		if r == nil || r.Name != "collector" {
			return errors.New("--retry-binding только для Collector")
		}
		if _, err := retryDir(dir, retry); err != nil {
			return err
		}
	}
	for _, tmp := range []string{"/tmp", "/var/tmp", "/dev/shm", "/run"} {
		if dir == tmp || strings.HasPrefix(dir, tmp+"/") {
			return fmt.Errorf("каталог роли %s находится во временном каталоге и будет удалён после перезагрузки: запустите sylph из домашнего каталога или укажите --dir", dir)
		}
	}
	if onTmpfs(filepath.Dir(dir)) {
		return fmt.Errorf("каталог роли %s находится на tmpfs и будет удалён после перезагрузки: укажите --dir на диске", dir)
	}
	if err := trustedDir(filepath.Dir(dir)); err != nil {
		return err
	}
	if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err := trustedDir(dir); err != nil {
		return err
	}
	if r != nil {
		if err := checkRoleInputs(installed{r, dir, envfile.New()}); err != nil {
			return err
		}
		if exists(filepath.Join(dir, ".env")) {
			prev, err := readEnv(dir)
			if err != nil {
				return err
			}
			if err := checkRoleInputs(installed{r, dir, prev}); err != nil {
				return err
			}
		}
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if exists(filepath.Join(dir, "binding", ".env")) {
		if r == nil || r.Name != "collector" {
			return errors.New("в каталоге сохранена привязка Collector")
		}
		return trustedDir(filepath.Join(dir, "binding"))
	}
	if retry != "" || len(entries) == 0 || exists(filepath.Join(dir, "compose.yml")) || strings.HasPrefix(filepath.Base(dir), "sylph-") {
		return nil
	}
	return fmt.Errorf("каталог %s не пуст и не является каталогом роли: укажите новый или пустой каталог через --dir", dir)
}

func onTmpfs(dir string) bool {
	var st syscall.Statfs_t
	for {
		if err := syscall.Statfs(dir, &st); err == nil {
			return st.Type == 0x01021994
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		dir = parent
	}
}

func notInstalledElsewhere(ctx context.Context, r *role.Role, dir string) error {
	projects, err := compose.Ls(ctx)
	if err != nil {
		return err
	}
	for _, p := range projects {
		if p.Name == "sylph-"+r.Name && p.Dir != dir {
			return fmt.Errorf("роль %s уже установлена в %s: запустите sylph из этого каталога или укажите --dir %s", r.Name, p.Dir, p.Dir)
		}
	}
	return nil
}

func trustedDir(dir string) error {
	return compose.CheckDir(dir)
}

func checkRoleInputs(in installed) error {
	dir, r := in.Dir, in.Role
	if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		if err := trustedDir(filepath.Dir(dir)); err != nil {
			return err
		}
	} else if err := trustedDir(dir); err != nil {
		return err
	}
	names := append(r.DeployFiles(), ".env", operatorOverride)
	switch r.Name {
	case "node":
		names = append(names, egressFile)
	case "collector":
		names = append(names, "host.yml")
		if _, err := os.Lstat(filepath.Join(dir, "binding")); !errors.Is(err, fs.ErrNotExist) {
			if err := trustedDir(filepath.Join(dir, "binding")); err != nil {
				return err
			}
			names = append(names, "binding/.env")
		}
	case "panel":
		path := filepath.Join(dir, "admins.json")
		st, err := os.Lstat(path)
		if !errors.Is(err, fs.ErrNotExist) {
			if err != nil || !st.Mode().IsRegular() {
				return errors.New("недопустимый admins.json")
			}
			if err := compose.CheckOwner(path, st, panelUID); err != nil {
				return err
			}
		}
	}
	for _, name := range names {
		path := filepath.Join(dir, name)
		if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err := compose.CheckFile(path); err != nil {
			return err
		}
	}
	for _, name := range compose.RoleFiles(dir, r.Name, in.Env) {
		if slices.Contains(names, name) {
			continue
		}
		if err := compose.CheckFile(compose.FilePath(dir, name)); err != nil {
			return err
		}
	}
	return checkCertTree(filepath.Join(dir, "certs"), r.Name)
}

func roleOfDir(dir string) (*role.Role, error) {
	f, err := os.Open(filepath.Join(dir, "compose.yml"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if name, ok := strings.CutPrefix(strings.TrimSpace(sc.Text()), "name: sylph-"); ok {
			return role.Get(strings.TrimSpace(name))
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("%s: это не каталог роли sylph", dir)
}

func readEnv(dir string) (*envfile.Env, error) {
	data, err := os.ReadFile(filepath.Join(dir, ".env"))
	if err != nil {
		return nil, err
	}
	env, err := envfile.Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s/.env: %w", dir, err)
	}
	return env, nil
}

func findRoles(ctx context.Context, dir string) ([]installed, error) {
	var dirs []string
	projectsByDir := map[string]string{}
	if dir != "" {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return nil, err
		}
		if err := trustedDir(abs); err != nil {
			return nil, err
		}
		dirs = append(dirs, abs)
	} else {
		projects, err := compose.Ls(ctx)
		if err != nil {
			return nil, err
		}
		for _, p := range projects {
			if strings.HasPrefix(p.Name, "sylph-") && filepath.IsAbs(p.Dir) {
				dirs = append(dirs, p.Dir)
				projectsByDir[p.Dir] = p.Name
			}
		}
	}
	seen := map[string]bool{}
	var found []installed
	for _, d := range dirs {
		abs, err := filepath.Abs(d)
		if err != nil || seen[abs] {
			continue
		}
		seen[abs] = true
		if !trustedInstallation(abs) {
			if dir != "" {
				return nil, fmt.Errorf("проверьте владельца и права каталога, .env и compose.yml в %s", abs)
			}
			continue
		}
		r, err := roleOfDir(abs)
		if err != nil {
			if dir != "" {
				return nil, err
			}
			continue
		}
		if dir == "" && projectsByDir[abs] != "sylph-"+r.Name {
			continue
		}
		env, err := readEnv(abs)
		if err != nil {
			if dir != "" {
				return nil, err
			}
			continue
		}
		in := installed{Role: r, Dir: abs, Env: env}
		if err := checkRoleInputs(in); err != nil {
			if dir != "" {
				return nil, err
			}
			continue
		}
		found = append(found, in)
	}
	order := map[string]int{}
	for i, n := range []string{"core", "node", "panel", "bot", "subs", "monitor", "collector"} {
		order[n] = i
	}
	sort.SliceStable(found, func(i, j int) bool { return order[found[i].Role.Name] < order[found[j].Role.Name] })
	return found, nil
}

func trustedInstallation(dir string) bool {
	return trustedDir(dir) == nil && compose.CheckFile(filepath.Join(dir, ".env")) == nil && compose.CheckFile(filepath.Join(dir, "compose.yml")) == nil
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	return writeFileAtomicOwned(path, data, mode, -1, -1)
}

func writeFileAtomicOwned(path string, data []byte, mode os.FileMode, uid, gid int) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	err = tmp.Chmod(mode)
	if err == nil && (uid >= 0 || gid >= 0) && os.Geteuid() == 0 {
		err = tmp.Chown(uid, gid)
	}
	if err == nil {
		_, err = tmp.Write(data)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(name, path)
	}
	if err != nil {
		os.Remove(name)
	}
	return err
}

func sameFile(path string, data []byte) bool {
	cur, err := os.ReadFile(path)
	return err == nil && bytes.Equal(cur, data)
}

func writeDeployFiles(dir string, r *role.Role) ([]string, error) {
	var backups []string
	for _, name := range r.DeployFiles() {
		data, err := r.File(name)
		if err != nil {
			return nil, err
		}
		path := filepath.Join(dir, name)
		if sameFile(path, data) {
			continue
		}
		if _, err := os.Stat(path); err == nil {
			bak := name + ".bak-" + time.Now().Format("20060102-150405")
			if err := os.Rename(path, filepath.Join(dir, bak)); err != nil {
				return nil, err
			}
			backups = append(backups, bak)
		}
		if err := writeFileAtomic(path, data, 0o644); err != nil {
			return nil, err
		}
	}
	return backups, nil
}

func writeEnv(dir string, r *role.Role, env *envfile.Env) error {
	_, tmpl, err := r.Template()
	if err != nil {
		return err
	}
	data, err := envfile.Render(tmpl, env)
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(dir, ".env"), data, 0o600)
}

func swapBinding(current, next string, existing bool) error {
	flags := uint(unix.RENAME_NOREPLACE)
	if existing {
		flags = unix.RENAME_EXCHANGE
	}
	return unix.Renameat2(unix.AT_FDCWD, next, unix.AT_FDCWD, current, flags)
}

func checkCertTree(certs, roleName string) error {
	uid := 65532
	if roleName == "node" {
		uid = 65533
	}
	return filepath.WalkDir(certs, func(path string, d fs.DirEntry, err error) error {
		if path == certs && errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !d.IsDir() && (path == certs || !d.Type().IsRegular()) {
			return fmt.Errorf("недопустимый путь сертификатов: %s", path)
		}
		st, err := d.Info()
		if err != nil {
			return err
		}
		return compose.CheckOwner(path, st, uid)
	})
}

type certExchange struct {
	live, stage string
	previous    bool
}

func (c *certExchange) finish(rollback bool) error {
	if c.stage == "" {
		return nil
	}
	if rollback {
		if err := swapBinding(c.stage, c.live, c.previous); err != nil {
			return fmt.Errorf("не удалось вернуть сертификаты, проверьте %s и %s: %w", c.live, c.stage, err)
		}
	}
	return os.RemoveAll(c.stage)
}

func writeCerts(dir string, b *bundle.Bundle) (bool, error) {
	var c certExchange
	changed, err := c.install(dir, b)
	return changed, errors.Join(err, c.finish(false))
}

func (c *certExchange) install(dir string, b *bundle.Bundle) (bool, error) {
	certs := filepath.Join(dir, "certs")
	stage, err := os.MkdirTemp(dir, ".sylph-certs-")
	if err != nil {
		return false, err
	}
	defer func() {
		if c.stage == "" {
			os.RemoveAll(stage)
		}
	}()
	previous := exists(certs)
	if previous {
		if st, err := os.Lstat(certs); err != nil || !st.IsDir() {
			return false, errors.New("недопустимый каталог сертификатов")
		}
		if err := checkCertTree(certs, b.Manifest.Role); err != nil {
			return false, err
		}
		if err := os.CopyFS(stage, os.DirFS(certs)); err != nil {
			return false, err
		}
		if err := filepath.WalkDir(stage, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return os.Chmod(path, 0700)
			}
			return os.Chmod(path, 0600)
		}); err != nil {
			return false, err
		}
	}
	changed := false
	for _, path := range bundle.Paths(b.Manifest.Role) {
		data, ok := b.Files[path]
		if !ok {
			continue
		}
		full := filepath.Join(stage, filepath.FromSlash(path))
		if sameFile(full, data) {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			return false, err
		}
		if err := writeFileAtomic(full, data, 0o600); err != nil {
			return false, err
		}
		changed = true
	}
	if !changed {
		return false, nil
	}
	if err := swapBinding(certs, stage, previous); err != nil {
		return false, err
	}
	*c = certExchange{live: certs, stage: stage, previous: previous}
	return true, nil
}

func currentCerts(dir string, r *role.Role, coreName string, now time.Time) ([]bundle.Leaf, error) {
	b := &bundle.Bundle{Manifest: bundle.Manifest{Role: r.Name}, Files: map[string][]byte{}}
	for _, path := range bundle.Paths(r.Name) {
		data, err := os.ReadFile(filepath.Join(dir, "certs", filepath.FromSlash(path)))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		b.Files[path] = data
	}
	if len(b.Files) == 0 {
		return nil, fs.ErrNotExist
	}
	return b.Verify(r.Name, coreName, now)
}

const panelUID = 65532

type adminRecord = json.RawMessage

func readAdmins(dir string) ([]adminRecord, []string, error) {
	data, err := os.ReadFile(filepath.Join(dir, "admins.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var records []adminRecord
	if err := json.Unmarshal(data, &records); err != nil {
		return nil, nil, fmt.Errorf("admins.json: %w", err)
	}
	var names []string
	for _, rec := range records {
		var n struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(rec, &n); err != nil {
			return nil, nil, fmt.Errorf("admins.json: %w", err)
		}
		names = append(names, n.Name)
	}
	return records, names, nil
}

func writeAdmins(dir string, records []adminRecord) error {
	data, err := json.MarshalIndent(records, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomicOwned(filepath.Join(dir, "admins.json"), append(data, '\n'), 0o400, panelUID, panelUID)
}

func staleReaders(ctx context.Context, dir string, r *role.Role) []string {
	newest := newestModTime(filepath.Join(dir, "certs"))
	if r.Admins {
		if info, err := os.Stat(filepath.Join(dir, "admins.json")); err == nil && info.ModTime().After(newest) {
			newest = info.ModTime()
		}
	}
	if newest.IsZero() {
		return nil
	}
	containers, err := compose.Snapshot(ctx, dir)
	if err != nil {
		return nil
	}
	var stale []string
	for _, service := range r.CertReaders {
		for _, c := range containers {
			if c.Service == service && c.State == "running" && !c.StartedAt.IsZero() && c.StartedAt.Before(newest) {
				stale = append(stale, service)
				break
			}
		}
	}
	return stale
}

func newestModTime(root string) time.Time {
	var newest time.Time
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil && info.ModTime().After(newest) {
			newest = info.ModTime()
		}
		return nil
	})
	return newest
}

func chownToSudoUser(path string) error {
	uid, err1 := strconv.Atoi(os.Getenv("SUDO_UID"))
	gid, err2 := strconv.Atoi(os.Getenv("SUDO_GID"))
	if err1 != nil || err2 != nil || uid == 0 {
		return nil
	}
	return os.Lchown(path, uid, gid)
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func runningAt(ctx context.Context, dir string, tag string, pins map[string]string) bool {
	containers, err := compose.Snapshot(ctx, dir)
	if err != nil {
		return false
	}
	found := false
	for _, c := range containers {
		t, want, ok := sylphTag(c.Image, tag, pins)
		if !ok || c.State != "running" {
			continue
		}
		if t != want {
			return false
		}
		found = true
	}
	return found
}

func projectRunning(ctx context.Context, dir string) bool {
	containers, err := compose.Snapshot(ctx, dir)
	if err != nil {
		return false
	}
	for _, c := range containers {
		if c.State == "running" {
			return true
		}
	}
	return false
}
