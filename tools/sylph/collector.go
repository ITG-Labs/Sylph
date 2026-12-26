package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ITG-Labs/sylph/pkg/telemetry"
	"github.com/ITG-Labs/sylph/tools/sylph/internal/bundle"
	"github.com/ITG-Labs/sylph/tools/sylph/internal/compose"
	"github.com/ITG-Labs/sylph/tools/sylph/internal/envfile"
	"github.com/ITG-Labs/sylph/tools/sylph/internal/role"
	"github.com/ITG-Labs/sylph/tools/sylph/internal/ui"
	"github.com/ITG-Labs/sylph/tools/sylph/internal/wizard"
)

type collectorOptions struct {
	url, name, pin, interfaces, host string
	retry                            string
	rebind, discard, noLogs          bool
}

type grant struct {
	Project  string `json:"project"`
	Service  string `json:"service"`
	Name     string `json:"name"`
	Instance string `json:"instance"`
	Image    string `json:"image_id"`
}

type manifest struct {
	Version    int     `json:"version"`
	Logs       bool    `json:"logs_allowed"`
	Containers []grant `json:"containers"`
}

var dockerID = regexp.MustCompile(`^[0-9a-f]{64}$`)
var ifaceName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,14}$`)

func trustedInstance(ctx context.Context, in installed, service string) grant {
	if !trustedInstallation(in.Dir) || !slices.Contains(in.Role.CertReaders, service) || !telemetry.ValidService(service) {
		return grant{}
	}
	tag := in.Env.Get(role.KeyVersion)
	if !tagPattern.MatchString(tag) {
		return grant{}
	}
	project := "sylph-" + in.Role.Name
	name := project + "-" + service + "-1"
	ref := "ghcr.io/itg-labs/sylph-" + service + ":" + tag
	image, err := compose.Exec(ctx, "", "image", "inspect", "--format", "{{.Id}}", ref)
	if err != nil {
		return grant{}
	}
	out, err := compose.Exec(ctx, "", "container", "inspect", "--format", "{{.Id}}\n{{.Image}}\n{{.Name}}\n{{json .Config.Labels}}", name)
	if err != nil {
		return grant{}
	}
	fields := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(fields) != 4 || !dockerID.MatchString(fields[0]) || fields[1] != strings.TrimSpace(string(image)) || !strings.HasPrefix(fields[1], "sha256:") || !dockerID.MatchString(fields[1][7:]) || fields[2] != "/"+name {
		return grant{}
	}
	var labels map[string]string
	if json.Unmarshal([]byte(fields[3]), &labels) != nil {
		return grant{}
	}
	files := composeFiles(in.Dir, in.Env)
	if in.Role.Name == "monitor" || in.Role.Name == "collector" {
		files = compose.RoleFiles(in.Dir, in.Role.Name, in.Env)
	}
	for i, path := range files {
		if !filepath.IsAbs(path) {
			files[i] = filepath.Join(in.Dir, path)
		}
		if compose.CheckFile(files[i]) != nil {
			return grant{}
		}
	}
	for k, v := range map[string]string{
		"io.sylph.logs": "true", "com.docker.compose.project": project, "com.docker.compose.service": service,
		"com.docker.compose.project.working_dir": in.Dir, "com.docker.compose.project.config_files": strings.Join(files, ","),
		"com.docker.compose.container-number": "1", "com.docker.compose.oneoff": "False",
	} {
		if labels[k] != v {
			return grant{}
		}
	}
	return grant{project, service, name, fields[0], fields[1]}
}

func refreshManifest(ctx context.Context, dir, exclude string) error {
	roles, err := findRoles(ctx, "")
	if err != nil {
		return err
	}
	var collector installed
	for _, in := range roles {
		if in.Role.Name == "collector" {
			collector = in
		}
	}
	if dir != "" && collector.Dir != dir {
		if collector.Dir != "" {
			return errors.New("найден другой Collector")
		}
		local, err := findRoles(ctx, dir)
		if err != nil {
			return err
		}
		if len(local) != 1 || local[0].Role.Name != "collector" {
			return errors.New("каталог Collector не найден")
		}
		collector = local[0]
		roles = append(roles, collector)
	}
	if collector.Dir == "" {
		return nil
	}
	root := filepath.Join(collector.Dir, "manifest")
	if err := trustedDir(root); err != nil {
		return err
	}
	m := manifest{1, collector.Env.Get("SYLPH_COLLECTOR_LOGS") == "true", []grant{}}
	for _, in := range roles {
		if in.Role.Name == exclude {
			continue
		}
		for _, service := range in.Role.CertReaders {
			if c := trustedInstance(ctx, in, service); c.Instance != "" {
				m.Containers = append(m.Containers, c)
			}
		}
	}
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(root, "installed.json"), data, 0444)
}

func prepareCollectorStart(ctx context.Context, in installed) error {
	if in.Role.Name != "collector" {
		return nil
	}
	return refreshManifest(ctx, in.Dir, "collector")
}

func offerCollector(ctx context.Context, u *ui.UI, version, dir string) error {
	roles, err := findRoles(ctx, "")
	if err != nil {
		return err
	}
	for _, in := range roles {
		if in.Role.Name == "collector" || exists(filepath.Join(in.Dir, ".collector-offered")) {
			return nil
		}
	}
	ok, err := wizardFor(u).Confirm("Установить Collector на этой машине?", "один на все роли; потребуется одноразовый токен из панели", false)
	if err != nil {
		return err
	}
	if !ok {
		return writeFileAtomic(filepath.Join(dir, ".collector-offered"), nil, 0600)
	}
	return install(ctx, u, installOpts{role: "collector", version: version})
}

func prepareCollector(dir, out string, env *envfile.Env) error {
	if !exists("/sys/fs/cgroup/cgroup.controllers") {
		return errors.New("для Collector нужен Linux с cgroup v2")
	}
	st, err := os.Stat("/var/run/docker.sock")
	if err != nil || st.Mode()&os.ModeSocket == 0 {
		return errors.New("требуется локальный Docker Engine")
	}
	gid := st.Sys().(*syscall.Stat_t).Gid
	if gid == 0 || gid == 65532 || st.Mode().Perm()&0060 != 0060 {
		return errors.New("нужна отдельная группа Docker с доступом к сокету")
	}
	env.Set("SYLPH_DOCKER_GID", strconv.Itoa(int(gid)))
	list := env.Get("SYLPH_INTERFACES")
	if list == "" {
		devices, err := net.Interfaces()
		if err != nil {
			return err
		}
		var names []string
		for _, dev := range devices {
			if ifaceName.MatchString(dev.Name) && exists("/sys/class/net/"+dev.Name+"/device") {
				names = append(names, dev.Name)
			}
		}
		list = strings.Join(names, ",")
		env.Set("SYLPH_INTERFACES", list)
	}
	data, err := hostSources(dir, list)
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(out, "host.yml"), data, 0644)
}

func hostSources(dir, list string) ([]byte, error) {
	type mount struct {
		Type   string          `json:"type"`
		Source string          `json:"source"`
		Target string          `json:"target"`
		RO     bool            `json:"read_only"`
		Bind   map[string]bool `json:"bind"`
	}
	var sources []mount
	add := func(path, target string) {
		sources = append(sources, mount{"bind", path, "/host" + target, true, map[string]bool{"create_host_path": false}})
	}
	for _, name := range []string{"stat", "meminfo", "loadavg", "uptime", "diskstats"} {
		path := "/proc/" + name
		if st, err := os.Stat(path); err == nil && st.Mode().IsRegular() {
			add(path, path)
		}
	}
	seen := map[string]bool{}
	if list != "" {
		for _, name := range strings.Split(list, ",") {
			if !ifaceName.MatchString(name) || seen[name] {
				return nil, errors.New("укажите уникальные имена физических сетевых интерфейсов")
			}
			seen[name] = true
			path := "/sys/class/net/" + name
			if exists(path+"/device") && exists(path+"/statistics") {
				add(path+"/statistics", path+"/statistics")
			}
		}
	}
	point := filepath.Join(dir, "sample")
	files, err := os.ReadDir(point)
	root, rootErr := os.Stat("/")
	st, statErr := os.Lstat(point)
	if err == nil && len(files) == 0 && rootErr == nil && statErr == nil && st.IsDir() && st.Sys().(*syscall.Stat_t).Dev == root.Sys().(*syscall.Stat_t).Dev {
		add("./sample", "/fs/root")
	}
	return json.Marshal(map[string]any{"services": map[string]any{"collector": map[string]any{"volumes": sources}}})
}

func ownedDir(path string, uid, gid int, mode os.FileMode) error {
	if err := os.Mkdir(path, mode); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if st, err := os.Lstat(path); err != nil || !st.IsDir() {
		return fmt.Errorf("недопустимый каталог %s", path)
	}
	if err := os.Chown(path, uid, gid); err != nil {
		return err
	}
	return os.Chmod(path, mode)
}

func confirmAction(u *ui.UI, yes bool, title, details string) error {
	u.Warn(details)
	if yes {
		return nil
	}
	if !u.TTY {
		return errors.New("нужно явное подтверждение: " + title)
	}
	ok, err := wizardFor(u).Confirm(title, details, false)
	if err != nil {
		return err
	}
	if !ok {
		return wizard.ErrAborted
	}
	return nil
}

func checkBinding(existing bool, prev, next string, rebind bool) error {
	if existing && !rebind && prev != next {
		return errors.New("смена привязки требует --rebind")
	}
	return nil
}

func verifyBinding(binding string, env *envfile.Env) error {
	cfg := telemetry.Enrollment{URL: env.Get("SYLPH_MONITOR_URL"), ServerName: env.Get("SYLPH_MONITOR_SERVER_NAME"), RootFingerprint: env.Get("SYLPH_CA_FINGERPRINT")}
	client, err := telemetry.LoadClient(filepath.Join(binding, "keys"))
	if err != nil || client.CheckBinding(cfg, env.Get("SYLPH_COLLECTOR_HOST_ID")) != nil {
		return errors.New("проверьте адрес, имя, отпечаток CA, UUID и срок привязки Collector; для смены нужен --rebind")
	}
	return nil
}

func retryDir(dir, name string) (string, error) {
	if !regexp.MustCompile(`^\.sylph-binding-[0-9]+$`).MatchString(name) {
		return "", errors.New("укажите имя .sylph-binding-… из каталога Collector")
	}
	private := filepath.Join(dir, name)
	for _, path := range []string{private, filepath.Join(private, "binding")} {
		if err := trustedDir(path); err != nil {
			return "", err
		}
		st, err := os.Lstat(path)
		if err != nil || st.Mode().Perm() != 0700 || int(st.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() {
			return "", errors.New("нужен закрытый каталог привязки владельца root с правами 0700")
		}
	}
	return private, nil
}

func retryHint(u *ui.UI, private string) {
	u.Warn("Одобренная привязка сохранена в " + private + ". Исправьте причину сбоя. Сверьте параметры в панели и повторите install collector в том же каталоге с --monitor, --ca-fingerprint, --host-id и --retry-binding " + filepath.Base(private) + ". При замене добавьте --rebind. Старый ключ может быть отозван. Новый токен не нужен.")
}

func activateBinding(u *ui.UI, dir, private string, existing bool, apply func() error) error {
	binding, next := filepath.Join(dir, "binding"), filepath.Join(private, "binding")
	if err := swapBinding(binding, next, existing); err != nil {
		retryHint(u, private)
		return err
	}
	if err := apply(); err != nil {
		if rollback := swapBinding(next, binding, existing); rollback != nil {
			u.Fail("Не запускайте Collector: проверьте новую привязку в " + binding + " и прежнюю в " + private)
			return errors.Join(err, rollback)
		}
		retryHint(u, private)
		return err
	}
	if err := os.RemoveAll(private); err != nil {
		u.Warn("проверьте остатки прежней привязки в " + private)
	}
	return nil
}

func selectBinding(u *ui.UI, binding, private string, existing bool, env *envfile.Env, o *collectorOptions) error {
	if existing && !o.rebind {
		if o.host != "" && env.Get("SYLPH_COLLECTOR_HOST_ID") != o.host {
			return errors.New("другой UUID Collector")
		}
		return verifyBinding(binding, env)
	}
	if existing {
		if o.host == "" {
			o.host = env.Get("SYLPH_COLLECTOR_HOST_ID")
		}
		if err := confirmAction(u, o.discard, "Удалить прежние ключи и очередь?", "Непереданные пакеты старого поколения будут потеряны. Проверьте UUID карточки в панели."); err != nil {
			return err
		}
	}
	if private == "" {
		return nil
	}
	env.Set("SYLPH_COLLECTOR_HOST_ID", o.host)
	next := filepath.Join(private, "binding")
	if err := verifyBinding(next, env); err != nil {
		return err
	}
	if err := compose.CheckFile(filepath.Join(next, ".env")); errors.Is(err, os.ErrNotExist) {
		env.Set("SYLPH_COLLECTOR_LOGS", "false")
		return nil
	} else if err != nil {
		return err
	}
	saved, err := readEnv(next)
	if err != nil {
		return err
	}
	if saved.Get("SYLPH_COLLECTOR_LOGS") != "true" {
		env.Set("SYLPH_COLLECTOR_LOGS", "false")
	}
	return nil
}

func installCollector(ctx context.Context, u *ui.UI, dir, version string, o collectorOptions, yes bool) error {
	r, _ := role.Get("collector")
	env, _, err := r.Defaults()
	if err != nil {
		return err
	}
	binding := filepath.Join(dir, "binding")
	existing := exists(binding)
	if err := checkRoleInputs(installed{r, dir, env}); err != nil {
		return err
	}
	var private string
	if o.retry != "" {
		if o.host == "" || o.url == "" || o.pin == "" || existing && !o.rebind {
			return errors.New("для --retry-binding укажите --host-id, --monitor, --ca-fingerprint и при замене --rebind")
		}
		private, err = retryDir(dir, o.retry)
		if err != nil {
			return err
		}
	}
	if exists(filepath.Join(dir, ".env")) {
		found, err := findRoles(ctx, dir)
		if err != nil {
			return err
		}
		if len(found) != 1 || found[0].Role.Name != "collector" {
			return errors.New("каталог другой роли")
		}
		env.Merge(found[0].Env)
		if !existing && !o.rebind {
			return errors.New("привязка потеряна: нужен --rebind")
		}
	} else if existing {
		old, err := readEnv(binding)
		if err != nil {
			return errors.New("нет параметров сохранённой привязки")
		}
		env.Merge(old)
	}
	w := wizardFor(u)
	for _, f := range []struct {
		value      *string
		key, title string
	}{
		{&o.url, "SYLPH_MONITOR_URL", "HTTPS-адрес Monitor"},
		{&o.name, "SYLPH_MONITOR_SERVER_NAME", "Имя Monitor в сертификате"},
		{&o.pin, "SYLPH_CA_FINGERPRINT", "SHA-256 DER SPKI корня Sylph"},
	} {
		prev := env.Get(f.key)
		if *f.value == "" {
			*f.value = prev
		}
		if *f.value == "" && u.TTY {
			*f.value, err = w.Input(f.title, "из панели", func(s string) error {
				if s == "" {
					return errors.New("обязательное поле")
				}
				return nil
			})
			if err != nil {
				return err
			}
		}
		if err := checkBinding(existing, prev, *f.value, o.rebind); err != nil {
			return err
		}
		env.Set(f.key, *f.value)
	}
	if role.CoreURL(o.url) != nil || o.name != bundle.MonitorServerName || !regexp.MustCompile(`^([0-9A-F]{2}:){31}[0-9A-F]{2}$`).MatchString(o.pin) {
		return errors.New("проверьте --monitor, --server-name и --ca-fingerprint из панели")
	}
	if o.interfaces != "" {
		env.Set("SYLPH_INTERFACES", o.interfaces)
	}
	if o.noLogs {
		env.Set("SYLPH_COLLECTOR_LOGS", "false")
	}
	env.Set(role.KeyVersion, version)
	if err := selectBinding(u, binding, private, existing, env, &o); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	for _, sub := range []string{"manifest", "sample"} {
		if err := ownedDir(filepath.Join(dir, sub), 0, 0, 0755); err != nil {
			return err
		}
	}
	if err := ownedDir(filepath.Join(dir, "socket"), 65531, 65532, 0750); err != nil {
		return err
	}
	in := installed{r, dir, env}
	stage, files, err := stageRole(in, env)
	if stage != "" {
		defer os.RemoveAll(stage)
	}
	if err != nil {
		return err
	}
	if err := compose.PullFiles(ctx, files); err != nil {
		return err
	}
	if existing && !o.rebind {
		return applyUpdate(ctx, u, &rolePlan{in: in, env: env}, version)
	}
	active := exists(filepath.Join(dir, "compose.yml"))
	var resume []string
	if active {
		cs, err := compose.Snapshot(ctx, dir)
		if err != nil {
			return err
		}
		resume = runningServices(cs)
		if err := compose.Stop(ctx, dir); err != nil {
			return err
		}
	}
	approved := private != ""
	defer func() {
		if existing && len(resume) > 0 && !approved {
			cleanup := context.WithoutCancel(ctx)
			if err := resumeServices(cleanup, dir, resume); err != nil {
				u.Fail("не удалось перезапустить прежний Collector")
			}
			if err := refreshManifest(cleanup, dir, ""); err != nil {
				u.Warn("повторите sylph collector refresh")
			}
		}
	}()
	if !approved {
		private, err = enrollBinding(ctx, u, dir, o, env, yes)
		approved = private != ""
		if err != nil {
			return err
		}
	}
	next := filepath.Join(private, "binding")
	if err := prepareApproved(next, r, env); err != nil {
		retryHint(u, private)
		return err
	}
	return activateBinding(u, dir, private, existing, func() error {
		return applyUpdate(ctx, u, &rolePlan{in: in, env: env}, version)
	})
}

func enrollBinding(ctx context.Context, u *ui.UI, dir string, o collectorOptions, env *envfile.Env, yes bool) (string, error) {
	var token string
	var err error
	if u.TTY {
		token, err = wizardFor(u).Secret("Одноразовый токен Collector")
	} else {
		if st, e := os.Stdin.Stat(); !yes || e != nil || st.Mode()&os.ModeNamedPipe == 0 {
			return "", errors.New("без терминала передайте токен через канал stdin и --yes")
		}
		token, err = bufio.NewReader(io.LimitReader(os.Stdin, 45)).ReadString('\n')
		if errors.Is(err, io.EOF) {
			err = nil
		}
		token = strings.TrimSpace(token)
	}
	if err != nil {
		return "", err
	}
	private, err := os.MkdirTemp(dir, ".sylph-binding-")
	if err != nil {
		return "", err
	}
	next := filepath.Join(private, "binding")
	keys := filepath.Join(next, "keys")
	cred, err := telemetry.Enroll(ctx, telemetry.Enrollment{URL: o.url, ServerName: o.name, RootFingerprint: o.pin, KeyDir: keys}, token, func(fp string) {
		u.Line("SHA-256 DER SPKI: " + fp)
		u.Info("Сверьте отпечаток в панели и подтвердите новым TOTP. Ожидание решения…")
	})
	if err != nil {
		if exists(filepath.Join(keys, "current")) {
			retryHint(u, private)
			return private, err
		}
		os.RemoveAll(private)
		return "", err
	}
	if o.host != "" && cred.HostID != o.host {
		return private, fmt.Errorf("получен другой UUID, отзовите ключ в панели и удалите привязку из %s", private)
	}
	u.Info("Collector: " + cred.HostID)
	env.Set("SYLPH_COLLECTOR_HOST_ID", cred.HostID)
	return private, nil
}

func prepareApproved(next string, r *role.Role, env *envfile.Env) error {
	keys := filepath.Join(next, "keys")
	if err := filepath.WalkDir(keys, func(path string, d os.DirEntry, e error) error {
		if e != nil {
			return e
		}
		st, err := d.Info()
		if err != nil {
			return err
		}
		if st.Mode().Perm()&0077 != 0 || !st.IsDir() && (!st.Mode().IsRegular() || st.Sys().(*syscall.Stat_t).Nlink != 1) {
			return errors.New("недопустимый путь ключа Collector")
		}
		return os.Lchown(path, 65532, 65532)
	}); err != nil {
		return err
	}
	if err := ownedDir(filepath.Join(next, "spool"), 65532, 65532, 0700); err != nil {
		return err
	}
	return writeEnv(next, r, env)
}

func cmdCollector(ctx context.Context, u *ui.UI, args []string) error {
	remove := args[0] == "remove"
	fs := newFlags(u, args[0], "sylph collector refresh | sylph remove collector")
	dir := fs.String("dir", "", "каталог Collector")
	yes := fs.Bool("yes", false, "подтвердить удаление роли")
	purge := fs.Bool("purge", false, "отдельно подтвердить удаление очереди и ключей")
	pos, err := parseWithArgs(fs, args[1:])
	if err != nil {
		return err
	}
	if len(pos) != 1 || remove && pos[0] != "collector" || !remove && pos[0] != "refresh" {
		return errors.New("sylph collector refresh | sylph remove collector")
	}
	in, err := pickRole(ctx, u, []string{"collector"}, *dir)
	if err != nil {
		return err
	}
	if !remove {
		return refreshManifest(ctx, in.Dir, "")
	}
	return removeCollector(ctx, u, in, *yes, *purge)
}

func removeCollector(ctx context.Context, u *ui.UI, in installed, yes, purge bool) error {
	if err := confirmAction(u, yes, "Удалить Collector?", "Будут удалены только Collector и его адаптер. Отзовите сертификат в панели."); err != nil {
		return err
	}
	if !purge && u.TTY && !yes {
		var err error
		purge, err = wizardFor(u).Confirm("Удалить также ключи и очередь?", "Непереданные пакеты будут потеряны", false)
		if err != nil {
			return err
		}
	}
	if purge {
		u.Warn("Удаление ключей и очереди: непереданные пакеты будут потеряны")
	} else {
		binding := filepath.Join(in.Dir, "binding")
		if err := trustedDir(binding); err != nil {
			return err
		}
		if err := writeEnv(binding, in.Role, in.Env); err != nil {
			return err
		}
	}
	for _, sub := range []string{"socket", "manifest"} {
		st, err := os.Lstat(filepath.Join(in.Dir, sub))
		if err != nil || !st.IsDir() {
			return errors.New("повреждён каталог Collector")
		}
	}
	if _, err := compose.Exec(ctx, in.Dir, "compose", "down"); err != nil {
		return err
	}
	if purge {
		if err := os.RemoveAll(filepath.Join(in.Dir, "binding")); err != nil {
			return err
		}
	}
	for _, name := range []string{"manifest/installed.json", "socket/adapter.sock", "host.yml", "compose.yml", ".env"} {
		if err := os.Remove(filepath.Join(in.Dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func collectorStatus(dir string, now time.Time) ([]string, bool) {
	c, err := telemetry.LoadClient(filepath.Join(dir, "binding", "keys"))
	if err != nil || c.Check() != nil {
		return []string{"требуется повторная регистрация (--rebind)"}, false
	}
	cred := c.Credential()
	detail := fmt.Sprintf("%s · поколение %d · до %s", cred.HostID, cred.Generation, cred.ExpiresAt.UTC().Format(time.RFC3339))
	if !now.Before(cred.RenewAt()) {
		detail += " · ожидается продление"
	}
	return []string{detail}, true
}
