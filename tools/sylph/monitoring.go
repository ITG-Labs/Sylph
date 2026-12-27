package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/ITG-Labs/sylph/tools/sylph/internal/bundle"
	"github.com/ITG-Labs/sylph/tools/sylph/internal/compose"
	"github.com/ITG-Labs/sylph/tools/sylph/internal/envfile"
	"github.com/ITG-Labs/sylph/tools/sylph/internal/role"
	"github.com/ITG-Labs/sylph/tools/sylph/internal/ui"
)

func extended(env *envfile.Env) bool { return env.Get("SYLPH_MONITOR_EXTENDED") == "true" }

func installedTrust(in installed) error {
	if in.Role.Name == "collector" {
		return verifyBinding(filepath.Join(in.Dir, "binding"), in.Env)
	}
	if in.Role.Name == "monitor" && extended(in.Env) || in.Role.Name == "core" && in.Env.Get("SYLPH_WATCH_ENABLED") == "true" {
		leaves, err := currentCerts(in.Dir, in.Role, role.DefaultCoreName, time.Now())
		if err != nil {
			return err
		}
		return validateMonitoring(in.Role, in.Env, leaves)
	}
	return nil
}

func validateMonitoring(r *role.Role, env *envfile.Env, leaves []bundle.Leaf) error {
	var required string
	switch {
	case r.Name == "monitor" && extended(env):
		required = "server/cert.pem"
	case r.Name == "core" && env.Get("SYLPH_WATCH_ENABLED") == "true":
		required = "watch/cert.pem"
	default:
		return nil
	}
	for _, l := range leaves {
		if l.Path == required {
			return nil
		}
	}
	return fmt.Errorf("нужен расширенный пакет: sylph certs bundle %s --monitoring", r.Name)
}

func (p *plan) probeMonitor(ctx context.Context) error {
	var endpoint, prefix, path, name string
	switch {
	case p.r.Name == "panel" && p.env.Get("SYLPH_MONITOR_URL") != "":
		endpoint, path, name = p.env.Get("SYLPH_MONITOR_URL"), "/v1/admin/overview", bundle.MonitorServerName
	case p.r.Name == "core" && p.env.Get("SYLPH_WATCH_ENABLED") == "true":
		endpoint, prefix, path, name = p.env.Get("SYLPH_WATCH_URL"), "watch/", "/v1/watch/status", p.env.Get("SYLPH_WATCH_SERVER_NAME")
	default:
		return nil
	}
	files := map[string][]byte{}
	if p.newBundle != nil {
		files = p.newBundle.Files
	} else {
		for _, k := range []string{"ca.pem", prefix + "cert.pem", prefix + "key.pem"} {
			b, err := os.ReadFile(filepath.Join(p.dir, "certs", k))
			if err != nil {
				return err
			}
			files[k] = b
		}
	}
	cert, err := tls.X509KeyPair(files[prefix+"cert.pem"], files[prefix+"key.pem"])
	if err != nil {
		return err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(files["ca.pem"]) {
		return errors.New("неверный CA Monitor")
	}
	client := http.Client{Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}, ServerName: name}}}
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(endpoint, "/")+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Sylph-Actor", "sylph-install")
	res, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("проверка mTLS Monitor: %w", err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("проверка mTLS Monitor: HTTP %d; проверьте готовность Monitor и отзыв сертификатов", res.StatusCode)
	}
	return nil
}

func prepareCompose(dir, out string, r *role.Role, env *envfile.Env) error {
	if r.Name != "collector" && r.Name != "monitor" {
		return prepareEgressIn(dir, out, r, env)
	}
	if r.Name == "collector" {
		if err := prepareCollector(dir, out, env); err != nil {
			return err
		}
	}
	files := compose.RoleFiles(dir, r.Name, env)
	env.Set(keyComposeFile, strings.Join(files, ":"))
	return nil
}

func monitorData(dir string) string { return filepath.Join(dir, "data", "monitor") }
func registryDir(dir string) string { return filepath.Join(monitorData(dir), "registry") }

func runningServices(cs []compose.Container) []string {
	var names []string
	for _, c := range cs {
		if (c.State == "running" || c.State == "restarting") && c.Service != "" && !slices.Contains(names, c.Service) {
			names = append(names, c.Service)
		}
	}
	return names
}

func resumeServices(ctx context.Context, dir string, services []string) error {
	if len(services) == 0 {
		return nil
	}
	args := []string{"compose", "up", "-d", "--no-deps", "--pull", "never", "--"}
	_, err := compose.Exec(ctx, dir, append(args, services...)...)
	return err
}

func changeRole(ctx context.Context, u *ui.UI, in installed, certs *bundle.Bundle, apply func() error) (result error) {
	dir, r := in.Dir, in.Role
	if err := checkRoleInputs(in); err != nil {
		return err
	}
	if err := notInstalledElsewhere(ctx, r, dir); err != nil {
		return err
	}
	previous := exists(filepath.Join(dir, ".env"))
	var old *envfile.Env
	var running []string
	if previous {
		var err error
		old, err = readEnv(dir)
		if err != nil {
			return err
		}
		if err := checkRoleInputs(installed{r, dir, old}); err != nil {
			return err
		}
		cs, err := compose.Snapshot(ctx, dir)
		if err != nil {
			return err
		}
		running = runningServices(cs)
	}
	names := append(r.DeployFiles(), ".env")
	switch r.Name {
	case "collector":
		names = append(names, "host.yml")
	case "panel":
		names = append(names, "admins.json")
	case "node":
		names = append(names, egressFile)
	}
	saved := saveFiles(dir, names...)
	for _, f := range saved {
		if !f.had && exists(f.path) {
			return fmt.Errorf("не удалось сохранить %s", f.path)
		}
	}
	if err := refreshManifest(ctx, "", r.Name); err != nil {
		return err
	}
	var stopped, started bool
	modeChange := previous && r.Name == "monitor" && extended(old) != extended(in.Env)
	var exported []byte
	var exchanged certExchange
	defer func() {
		cleanup := context.WithoutCancel(ctx)
		if result == nil {
			if err := exchanged.finish(false); err != nil {
				u.Warn(err.Error())
			}
			return
		}
		var stopErr error
		if started {
			if exists(filepath.Join(dir, "compose.yml")) && exists(filepath.Join(dir, ".env")) {
				if previous {
					stopErr = compose.Stop(cleanup, dir)
					result = errors.Join(result, stopErr)
				} else {
					_, err := compose.Exec(cleanup, dir, "compose", "down")
					result = errors.Join(result, err)
				}
			}
		}
		certErr := exchanged.finish(true)
		if certErr != nil {
			u.Fail(certErr.Error())
			result = errors.Join(result, certErr)
		}
		if started {
			if err := restoreFiles(saved); err != nil {
				result = errors.Join(result, err)
				u.Fail("не удалось восстановить файлы роли")
				return
			}
			if r.Admins && exists(filepath.Join(dir, "admins.json")) {
				result = errors.Join(result, os.Chown(filepath.Join(dir, "admins.json"), panelUID, panelUID))
			}
			if modeChange {
				if stopErr != nil {
					return
				}
				if err := rollbackMonitorState(cleanup, installed{r, dir, old}, in, exported); err != nil {
					result = errors.Join(result, fmt.Errorf("не удалось перенести состояние при откате, Monitor остановлен: %w", err))
					return
				}
			}
		}
		if certErr == nil && (stopped || started) {
			if err := resumeServices(cleanup, dir, running); err != nil {
				u.Fail("не удалось запустить прежнюю конфигурацию")
				result = errors.Join(result, err)
			}
		}
		result = errors.Join(result, refreshManifest(cleanup, "", ""))
	}()
	if previous && r.Name == "monitor" {
		if err := prepareMonitorChange(ctx, u, installed{r, dir, old}, in.Env, &stopped); err != nil {
			return err
		}
		if modeChange && extended(old) {
			var err error
			exported, err = readLegacyState(filepath.Join(monitorData(dir), "state.json"))
			if err != nil {
				return err
			}
		}
	} else if previous && certs != nil {
		if err := compose.Stop(ctx, dir); err != nil {
			return err
		}
		stopped = true
	}
	if !exists(dir) {
		if err := os.Mkdir(dir, 0755); err != nil {
			return err
		}
		if err := chownToSudoUser(dir); err != nil {
			return err
		}
	}
	if certs != nil {
		if _, err := u.Step(ctx, "Сертификаты", func(context.Context, func(string)) (string, error) {
			changed, err := exchanged.install(dir, certs)
			if err != nil {
				return "", err
			}
			if !changed {
				return "без изменений", nil
			}
			return "записаны в certs/", nil
		}); err != nil {
			return shown(err)
		}
	}
	started = true
	if err := apply(); err != nil {
		return err
	}
	return refreshManifest(ctx, "", "")
}

const recoveryWarning = "Остановка может занять десятки минут. Полный откат диска локально не обнаруживается. Не подключайте снимок VPS к сети до restore: сменится Collector CA, потребуется перерегистрация всех Collector."

func prepareMonitorChange(ctx context.Context, u *ui.UI, old installed, next *envfile.Env, stopped *bool) error {
	dir := old.Dir
	var backup *offlineJob
	if extended(old.Env) {
		u.Warn(recoveryWarning)
		backups := filepath.Join(dir, "backups")
		if err := ownedDir(backups, 0, 0, 0700); err != nil {
			return err
		}
		job, err := prepareOffline(old, "backup", filepath.Join(backups, time.Now().UTC().Format("20060102T150405.000000000Z")+".db"))
		if err != nil {
			return err
		}
		defer job.clean()
		backup = job
	}
	if _, err := compose.Exec(ctx, dir, "compose", "stop", "monitor"); err != nil {
		return err
	}
	*stopped = true
	if err := backupState(dir); err != nil {
		return err
	}
	if backup != nil {
		if err := backup.run(ctx); err != nil {
			return err
		}
		u.Info("Копия реестра: " + backup.path)
		if !extended(next) {
			return transferLegacy(ctx, old, "export-legacy")
		}
	} else if extended(next) && exists(filepath.Join(registryDir(dir), "registry.db")) {
		return transferLegacy(ctx, installed{old.Role, dir, next}, "import-legacy")
	}
	return nil
}

func rollbackMonitorState(ctx context.Context, old, attempted installed, exported []byte) error {
	if extended(old.Env) {
		current, err := readLegacyState(filepath.Join(monitorData(old.Dir), "state.json"))
		if err != nil || bytes.Equal(exported, current) {
			return err
		}
		return transferLegacy(compose.Offline(ctx), old, "import-legacy")
	}
	if exists(filepath.Join(registryDir(old.Dir), "registry.db")) {
		return transferLegacy(ctx, attempted, "export-legacy")
	}
	return nil
}

func transferLegacy(ctx context.Context, in installed, op string) error {
	job, err := prepareOffline(in, op, filepath.Join(monitorData(in.Dir), "state.json"))
	if err != nil {
		return err
	}
	defer job.clean()
	if op == "import-legacy" && !compose.ImageExists(ctx, job.image) {
		stage, files, err := stageRole(in, in.Env.Clone())
		if stage != "" {
			defer os.RemoveAll(stage)
		}
		if err != nil {
			return err
		}
		if err := compose.PullFiles(ctx, files); err != nil {
			return err
		}
	}
	return job.run(ctx)
}

func readLegacyState(path string) ([]byte, error) {
	st, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, errors.New("недопустимый state.json")
	}
	return os.ReadFile(path)
}

func backupState(dir string) error {
	data, err := readLegacyState(filepath.Join(monitorData(dir), "state.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	root := filepath.Join(dir, "backups")
	if err := ownedDir(root, 0, 0, 0700); err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(root, "state.json."+time.Now().UTC().Format("20060102T150405.000000000Z")), data, 0600)
}

func backupSource(path string) (int64, error) {
	st, err := os.Lstat(path)
	invalid := errors.New("нужна отдельная закрытая копия реестра, созданная sylph monitor backup")
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 || st.Sys().(*syscall.Stat_t).Nlink != 1 {
		return 0, invalid
	}
	for _, suffix := range []string{"-shm", "-wal", "-journal"} {
		if _, err := os.Lstat(path + suffix); !errors.Is(err, os.ErrNotExist) {
			return 0, invalid
		}
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	var header [100]byte
	if _, err := io.ReadFull(f, header[:]); err != nil || string(header[:16]) != "SQLite format 3\x00" || string(header[68:72]) != "SYLB" {
		return 0, invalid
	}
	page := int64(binary.BigEndian.Uint16(header[16:18]))
	if page == 1 {
		page = 65536
	}
	if page < 512 || page&(page-1) != 0 || int64(binary.BigEndian.Uint32(header[28:32]))*page != st.Size() || string(header[24:28]) != string(header[92:96]) {
		return 0, invalid
	}
	return st.Size(), nil
}

type offlineJob struct{ image, op, path, reg, stage string }

func (j *offlineJob) clean() { os.RemoveAll(j.stage) }

func capacity(dir string, n int64) error {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return err
	}
	if st.Bavail*uint64(st.Bsize) < uint64(n)+(256<<20) {
		return fmt.Errorf("недостаточно свободного места в %s", dir)
	}
	return nil
}

func prepareOffline(in installed, op, path string) (*offlineJob, error) {
	reg := registryDir(in.Dir)
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(abs))
	if err != nil {
		return nil, err
	}
	abs = filepath.Join(parent, filepath.Base(abs))
	if path == "" || strings.ContainsAny(reg+parent, ",\n") || abs == reg || strings.HasPrefix(abs, reg+"/") {
		return nil, errors.New("выберите файл вне каталога реестра")
	}
	if err := trustedDir(parent); err != nil && op != "export-legacy" && op != "import-legacy" {
		return nil, err
	}
	for _, d := range []string{filepath.Join(in.Dir, "data"), monitorData(in.Dir), reg} {
		st, err := os.Lstat(d)
		if err != nil || !st.IsDir() {
			return nil, errors.New("нет каталога реестра Monitor")
		}
		if d == reg && (st.Sys().(*syscall.Stat_t).Uid != 65532 || st.Mode().Perm()&0700 != 0700) {
			return nil, errors.New("реестр должен принадлежать UID 65532 с правами 0700")
		}
	}
	if op == "restore" {
		n, err := backupSource(abs)
		if err != nil {
			return nil, err
		}
		if err := capacity(reg, 2*n); err != nil {
			return nil, err
		}
		parent = in.Dir
	} else {
		db, err := os.Lstat(filepath.Join(reg, "registry.db"))
		if err != nil || !db.Mode().IsRegular() || db.Size() < 100 {
			return nil, errors.New("нет действующего реестра Monitor")
		}
		if op == "backup" {
			for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
				if _, err := os.Lstat(abs + suffix); !errors.Is(err, os.ErrNotExist) {
					return nil, errors.New("укажите новый файл копии")
				}
			}
			if err := capacity(parent, db.Size()); err != nil {
				return nil, err
			}
		}
	}
	tag := in.Env.Get(role.KeyVersion)
	if !tagPattern.MatchString(tag) {
		return nil, errors.New("неверный тег Monitor")
	}
	stage, err := os.MkdirTemp(parent, ".sylph-offline-")
	if err != nil {
		return nil, err
	}
	job := &offlineJob{"ghcr.io/itg-labs/sylph-monitor:" + tag, op, abs, reg, stage}
	if err := os.Chown(stage, 65532, 65532); err != nil {
		job.clean()
		return nil, err
	}
	switch op {
	case "restore":
		if err := stageBackup(abs, stage); err != nil {
			job.clean()
			return nil, err
		}
	case "import-legacy":
		data, err := readLegacyState(abs)
		if err == nil {
			err = writeFileAtomicOwned(filepath.Join(stage, "file"), data, 0600, 65532, 65532)
		}
		if err != nil {
			job.clean()
			return nil, err
		}
	}
	return job, nil
}

func stageBackup(src, stage string) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	path := filepath.Join(stage, "file")
	out, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, f)
	if err = errors.Join(err, out.Sync(), out.Close()); err != nil {
		return err
	}
	if _, err := backupSource(path); err != nil {
		return err
	}
	return os.Chown(path, 65532, 65532)
}

func offlineRun(ctx context.Context, image, op, reg, stage string) error {
	mount := "type=bind,src=" + stage + ",dst=/offline"
	if op == "restore" || op == "import-legacy" {
		mount += ",readonly"
	}
	_, err := compose.Exec(ctx, "", "run", "--rm", "--pull", "never", "--network", "none", "--user", "65532:65532", "--read-only", "--cap-drop", "ALL", "--security-opt", "no-new-privileges:true", "--mount", "type=bind,src="+reg+",dst=/registry", "--mount", mount, image, op, "-dir", "/registry", "/offline/file")
	return err
}

func (j *offlineJob) run(ctx context.Context) error {
	if err := offlineRun(ctx, j.image, j.op, j.reg, j.stage); err != nil {
		return err
	}
	if j.op == "restore" || j.op == "import-legacy" {
		return nil
	}
	file := filepath.Join(j.stage, "file")
	if err := os.Chmod(file, 0600); err != nil {
		return err
	}
	if j.op == "export-legacy" {
		return os.Rename(file, j.path)
	}
	if _, err := backupSource(file); err != nil {
		return err
	}
	if err := os.Chown(file, 0, 0); err != nil {
		return err
	}
	return os.Link(file, j.path)
}

func cmdMonitor(ctx context.Context, u *ui.UI, args []string) error {
	fs := newFlags(u, "monitor", "sylph monitor backup FILE | restore FILE | legacy")
	dir := fs.String("dir", "", "каталог Monitor")
	yes := fs.Bool("yes", false, "подтвердить остановку и операцию")
	pos, err := parseWithArgs(fs, args)
	if err != nil {
		return err
	}
	valid := len(pos) == 2 && (pos[0] == "backup" || pos[0] == "restore") || len(pos) == 1 && pos[0] == "legacy"
	if !valid {
		return errors.New("sylph monitor backup FILE | restore FILE | legacy")
	}
	in, err := pickRole(ctx, u, []string{"monitor"}, *dir)
	if err != nil {
		return err
	}
	if !extended(in.Env) {
		return errors.New("включён только режим Telegram")
	}
	op := pos[0]
	if err := confirmAction(u, *yes, "Выполнить "+op+"?", recoveryWarning); err != nil {
		return err
	}
	if op == "legacy" {
		env := in.Env.Clone()
		env.Set("SYLPH_MONITOR_EXTENDED", "false")
		return applyUpdate(compose.Offline(ctx), u, &rolePlan{in: in, env: env}, env.Get(role.KeyVersion))
	}
	job, err := prepareOffline(in, op, pos[1])
	if err != nil {
		return err
	}
	defer job.clean()
	if !compose.ImageExists(ctx, job.image) {
		return errors.New("нет локального образа Monitor")
	}
	return job.runStopped(ctx, in.Dir)
}

func (job *offlineJob) runStopped(ctx context.Context, dir string) error {
	cs, err := compose.Snapshot(ctx, dir)
	if err != nil {
		return err
	}
	resume := slices.ContainsFunc(cs, func(c compose.Container) bool { return c.Service == "monitor" && c.State == "running" })
	if _, err := compose.Exec(ctx, dir, "compose", "stop", "monitor"); err != nil {
		return err
	}
	err = job.run(ctx)
	if err != nil && job.op == "restore" {
		return fmt.Errorf("роль Monitor оставлена остановленной; повторите restore из исправной копии: %w", err)
	}
	if resume {
		_, startErr := compose.Exec(context.WithoutCancel(ctx), dir, "compose", "start", "monitor")
		err = errors.Join(err, startErr)
	}
	return err
}
