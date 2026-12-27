package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ITG-Labs/sylph/tools/sylph/internal/bundle"
	"github.com/ITG-Labs/sylph/tools/sylph/internal/compose"
	"github.com/ITG-Labs/sylph/tools/sylph/internal/envfile"
	"github.com/ITG-Labs/sylph/tools/sylph/internal/machine"
	"github.com/ITG-Labs/sylph/tools/sylph/internal/role"
	"github.com/ITG-Labs/sylph/tools/sylph/internal/ui"
	"github.com/ITG-Labs/sylph/tools/sylph/internal/wizard"
)

const (
	minCompose    = "2.24.0"
	healthTimeout = 3 * time.Minute
	stableFor     = 15 * time.Second
	acmeTimeout   = 2 * time.Minute
)

type installOpts struct {
	role      string
	dir       string
	envFile   string
	certs     string
	admins    []string
	yes       bool
	version   string
	extended  bool
	collector collectorOptions
}

func cmdInstall(ctx context.Context, u *ui.UI, args []string) error {
	fs := newFlags(u, "install", "sudo ./sylph install [роль] [флаги]")
	dir := fs.String("dir", "", "каталог роли (по умолчанию ./sylph-<роль>)")
	envFile := fs.String("env", "", "файл с настройками роли для установки без вопросов")
	certs := fs.String("certs", "", "пакет сертификатов: файл .sylph-certs, строка sylph-certs:… или - (чтение из stdin)")
	var admins multiFlag
	fs.Var(&admins, "admin", "имя нового администратора панели (флаг можно повторять)")
	yes := fs.Bool("yes", false, "не запрашивать подтверждение; предупреждения не прерывают установку")
	ver := fs.String("version", "", "тег образов вместо версии sylph")
	extended := fs.Bool("extended", false, "включить расширенный Monitor")
	offline := fs.Bool("offline", false, "использовать только локальные образы")
	var c collectorOptions
	fs.StringVar(&c.url, "monitor", "", "HTTPS-адрес Monitor")
	fs.StringVar(&c.name, "server-name", "", "имя Monitor в сертификате")
	fs.StringVar(&c.pin, "ca-fingerprint", "", "SHA-256 DER SPKI корня Sylph")
	fs.StringVar(&c.interfaces, "interfaces", "", "физические интерфейсы через запятую")
	fs.StringVar(&c.host, "host-id", "", "ожидаемый UUID карточки Collector")
	fs.BoolVar(&c.rebind, "rebind", false, "зарегистрировать новый ключ Collector")
	fs.StringVar(&c.retry, "retry-binding", "", "повторить запуск с одобренной привязкой .sylph-binding-…")
	fs.BoolVar(&c.discard, "discard-queue", false, "подтвердить потерю прежней очереди при перепривязке")
	fs.BoolVar(&c.noLogs, "no-logs", false, "запретить сбор журналов на хосте")
	pos, err := parseWithArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return fmt.Errorf("лишние аргументы: %s", strings.Join(pos[1:], " "))
	}
	o := installOpts{dir: *dir, envFile: *envFile, certs: *certs, admins: admins, yes: *yes, version: *ver}
	if *offline {
		ctx = compose.Offline(ctx)
	}
	o.extended, o.collector = *extended, c
	if len(pos) == 1 {
		o.role = pos[0]
	}
	return install(ctx, u, o)
}

type plan struct {
	r            *role.Role
	dir          string
	env          *envfile.Env
	prevVersion  string
	prevCaddy    string
	prevXray     string
	firstInstall bool
	newBundle    *bundle.Bundle
	leaves       []bundle.Leaf
	newAdmins    []string
	admins       []adminRecord
	adminNames   []string
}

func (p *plan) coreName() string {
	if p.r.Name == "core" {
		return role.DefaultCoreName
	}
	if n := p.env.Get(role.KeyCoreName); n != "" {
		return n
	}
	return role.DefaultCoreName
}

func install(ctx context.Context, u *ui.UI, o installOpts) error {
	if err := machine.Root(); err != nil {
		return err
	}
	imgVer, err := imageVersion(o.version)
	if err != nil {
		return err
	}
	interactive := u.TTY && o.envFile == ""
	if o.envFile == "" && !u.TTY && o.role != "collector" && (o.role != "monitor" || !o.extended) {
		return errors.New("нет терминала для мастера установки: передайте настройки через --env <файл>")
	}
	if api := os.Getenv("SYLPH_TELEGRAM_API"); api != "" {
		machine.TelegramAPI = strings.TrimRight(api, "/")
	}
	wz := wizardFor(u)
	sub := "образы " + imgVer
	if u.Sink == nil {
		sub += " · Ctrl+C — выход"
	}
	u.Banner("установка роли", sub)
	u.Section("Docker")
	if err := dockerChecks(ctx, u); err != nil {
		return shown(err)
	}

	p := &plan{}
	switch {
	case o.role != "":
		p.r, err = role.Get(o.role)
	case interactive:
		p.r, err = wz.ChooseRole()
	default:
		err = errors.New("укажите роль: sudo ./sylph install <роль> --env …")
	}
	if err != nil {
		return err
	}
	if p.dir, err = roleDir(o.dir, p.r); err != nil {
		return err
	}
	if err := checkInstallTarget(p.dir, p.r, o.collector.retry); err != nil {
		return err
	}
	if err := notInstalledElsewhere(ctx, p.r, p.dir); err != nil {
		return err
	}
	if o.extended && p.r.Name != "monitor" {
		return errors.New("--extended используется только для monitor")
	}
	if p.r.Name == "collector" {
		return installCollector(ctx, u, p.dir, imgVer, o.collector, o.yes)
	}
	if err := p.load(imgVer); err != nil {
		return err
	}
	now := time.Now()
	curLeaves, curErr := currentCerts(p.dir, p.r, p.coreName(), now)
	certsUntil := ""
	if curErr == nil {
		certsUntil = bundle.Earliest(curLeaves).NotAfter.Local().Format("02.01.2006")
		p.leaves = curLeaves
	}

	var ask func(wizard.Request) (*wizard.Answers, error)
	if interactive {
		ask = wz.Ask
	}
	bundleIn, err := p.configure(o, imgVer, certsUntil, ask)
	if err != nil {
		return err
	}
	if !interactive && bundleIn == "" && curErr != nil {
		return errors.New("укажите пакет сертификатов: --certs <файл или строка sylph-certs:…>")
	}
	if p.r.Admins && len(p.adminNames) == 0 && len(p.newAdmins) == 0 {
		return errors.New("у панели нет администраторов: добавьте хотя бы одного")
	}
	if errs := p.r.Validate(p.env); len(errs) > 0 {
		u.Section("Настройки с ошибками")
		for _, e := range errs {
			u.Fail(e.Error())
		}
		return shown(errors.New("настройки с ошибками"))
	}
	switch {
	case bundleIn == "-":
		b, err := bundle.Read(os.Stdin)
		if err != nil {
			return err
		}
		if p.leaves, err = b.Verify(p.r.Name, p.coreName(), now); err != nil {
			return err
		}
		p.newBundle = b
	case bundleIn != "":
		if p.newBundle, p.leaves, err = loadBundle(bundleIn, p.r, p.coreName(), now); err != nil {
			return err
		}
	}

	if err := validateMonitoring(p.r, p.env, p.leaves); err != nil {
		return err
	}
	if err := checkRoleInputs(installed{p.r, p.dir, p.env}); err != nil {
		return err
	}
	if err := p.probeMonitor(ctx); err != nil {
		return err
	}
	u.Section("Проверка сервера")
	warnings, err := p.checks(ctx, u, now)
	if err != nil {
		return shown(err)
	}

	u.Section("Параметры установки")
	u.Box(p.r.Title, p.summary(), ui.Accent)
	if warnings > 0 {
		u.Warn(fmt.Sprintf("предупреждений: %d (см. выше)", warnings))
	}
	switch {
	case interactive && !o.yes:
		ok, err := wz.Confirm("Выполнить установку?", "будут записаны файлы роли, запущены контейнеры и проверено их состояние", true)
		if err != nil {
			return err
		}
		if !ok {
			return wizard.ErrAborted
		}
	case !interactive && warnings > 0 && !o.yes:
		return errors.New("есть предупреждения: проверьте их и повторите запуск с --yes")
	}

	u.Section("Установка")
	if err := changeRole(ctx, u, installed{p.r, p.dir, p.env}, p.newBundle, func() error { return p.apply(ctx, u, wz, interactive) }); err != nil {
		return err
	}
	if interactive && !o.yes {
		return offerCollector(ctx, u, imgVer, p.dir)
	}
	return nil
}

func (p *plan) load(imgVer string) error {
	defaults, _, err := p.r.Defaults()
	if err != nil {
		return err
	}
	p.env = defaults.Clone()
	envPath := filepath.Join(p.dir, ".env")
	p.firstInstall = !exists(envPath)
	if !p.firstInstall {
		if existing, err := roleOfDir(p.dir); err == nil && existing.Name != p.r.Name {
			return fmt.Errorf("в %s установлена роль %s, а не %s", p.dir, existing.Name, p.r.Name)
		}
		old, err := readEnv(p.dir)
		if err != nil {
			return err
		}
		if err := checkMonitorTarget(p.r, old, imgVer); err != nil {
			return err
		}
		p.prevVersion = old.Get(role.KeyVersion)
		p.prevCaddy = old.Get(role.KeyCaddyVersion)
		p.prevXray = old.Get(role.KeyXrayVersion)
		p.env.Merge(old)
	}
	if p.r.Name == "core" && exists(filepath.Join(p.dir, "data", "postgres")) && p.env.Get(role.KeyPassword) == "" {
		return fmt.Errorf("в %s есть база Postgres, но в .env нет её пароля: пароль базы восстановить невозможно, верните прежний .env", p.dir)
	}
	if err := p.r.Pin(p.env, imgVer); err != nil {
		return err
	}
	if p.r.Name == "core" && p.env.Get(role.KeyPassword) == "" {
		pw, err := randomHex(32)
		if err != nil {
			return err
		}
		p.env.Set(role.KeyPassword, pw)
	}
	if p.r.Admins {
		if p.admins, p.adminNames, err = readAdmins(p.dir); err != nil {
			return err
		}
	}
	return nil
}

func (p *plan) configure(o installOpts, imgVer, certsUntil string, ask func(wizard.Request) (*wizard.Answers, error)) (string, error) {
	if o.envFile != "" {
		if err := p.fromFile(o, imgVer); err != nil {
			return "", err
		}
	}
	if o.extended {
		p.env.Set("SYLPH_MONITOR_EXTENDED", "true")
	}
	if ask == nil {
		return o.certs, nil
	}
	_, examples, err := p.r.Template()
	if err != nil {
		return "", err
	}
	exampleEnv, err := envfile.Parse(examples)
	if err != nil {
		return "", err
	}
	ans, err := ask(wizard.Request{
		Role:           p.r,
		Env:            p.env,
		Examples:       exampleEnv,
		FirstInstall:   p.firstInstall,
		CertsUntil:     certsUntil,
		ExistingAdmins: p.adminNames,
		CheckBundle: func(s string) error {
			_, _, err := loadBundle(s, p.r, p.coreName(), time.Now())
			return err
		},
	})
	if err != nil {
		return "", err
	}
	p.env, p.newAdmins = ans.Env, ans.NewAdmins
	return ans.Bundle, nil
}

func (p *plan) fromFile(o installOpts, imgVer string) error {
	abs, err := filepath.Abs(o.envFile)
	if err != nil {
		return err
	}
	if err := compose.CheckFile(abs); err != nil {
		return err
	}
	data, err := os.ReadFile(abs)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("файл %s не найден", o.envFile)
	}
	if err != nil {
		return err
	}
	file, err := envfile.Parse(data)
	if err != nil {
		return fmt.Errorf("%s: %w", o.envFile, err)
	}
	password := p.env.Get(role.KeyPassword)
	if v, ok := file.Lookup(role.KeyPassword); ok && v == "" {
		file.Delete(role.KeyPassword)
	}
	p.env.Merge(file)
	if err := p.r.Pin(p.env, imgVer); err != nil {
		return err
	}
	if p.r.Name == "core" && !p.firstInstall && p.env.Get(role.KeyPassword) != password {
		return errors.New("POSTGRES_PASSWORD нельзя изменить: база создана с прежним паролем")
	}
	if p.r.Name == "core" && p.env.Get(role.KeyPassword) == "" {
		p.env.Set(role.KeyPassword, password)
	}
	if !p.r.Admins {
		if len(o.admins) > 0 {
			return fmt.Errorf("--admin используется только для панели")
		}
		return nil
	}
	names, err := role.AdminNames(strings.Join(o.admins, ","))
	if err != nil {
		return err
	}
	for _, n := range names {
		for _, e := range p.adminNames {
			if n == e {
				return fmt.Errorf("администратор %q уже существует", n)
			}
		}
	}
	p.newAdmins = names
	return nil
}

func loadBundle(input string, r *role.Role, coreName string, now time.Time) (*bundle.Bundle, []bundle.Leaf, error) {
	input = strings.TrimSpace(input)
	if input != "" && !strings.HasPrefix(input, bundle.Prefix) {
		path, err := filepath.Abs(input)
		if err != nil {
			return nil, nil, err
		}
		if err := compose.CheckFile(path); err != nil {
			return nil, nil, err
		}
		input = path
	}
	b, err := bundle.Load(input)
	if err != nil {
		return nil, nil, err
	}
	leaves, err := b.Verify(r.Name, coreName, now)
	if err != nil {
		return nil, nil, err
	}
	return b, leaves, nil
}

func randomHex(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func dockerChecks(ctx context.Context, u *ui.UI) error {
	if _, err := u.Step(ctx, "Docker", func(ctx context.Context, set func(string)) (string, error) {
		v, arch, err := compose.DockerInfo(ctx)
		if err != nil {
			return "", errors.New("не отвечает: установите Docker Engine (docs.docker.com/engine/install) и запустите его")
		}
		if arch != "amd64" && arch != "x86_64" {
			return "", fmt.Errorf("образы Sylph собраны только для amd64, а на сервере %s", arch)
		}
		return v, nil
	}); err != nil {
		return err
	}
	_, err := u.Step(ctx, "Docker Compose", func(ctx context.Context, set func(string)) (string, error) {
		v, err := compose.Version(ctx)
		if err != nil {
			return "", errors.New("плагин docker compose не установлен: установите docker-compose-plugin")
		}
		if !compose.AtLeast(v, minCompose) {
			return "", fmt.Errorf("версия compose %s устарела, требуется %s или новее", v, minCompose)
		}
		return v, nil
	})
	return err
}

func result(r machine.Result) (string, error) {
	switch r.Level {
	case machine.Warn:
		return "", ui.WarnError{Msg: r.Detail}
	case machine.Fail:
		return "", errors.New(r.Detail)
	}
	return r.Detail, nil
}

func (p *plan) checks(ctx context.Context, u *ui.UI, now time.Time) (int, error) {
	warnings := 0
	step := func(title string, fn func(ctx context.Context) machine.Result) error {
		_, err := u.Step(ctx, title, func(ctx context.Context, set func(string)) (string, error) {
			return result(fn(ctx))
		})
		if ui.IsWarn(err) {
			warnings++
			return nil
		}
		return err
	}
	running := projectRunning(ctx, p.dir)
	port := p.env.Get(role.KeyPort)
	if p.r.Name == "monitor" && extended(p.env) {
		port = p.env.Get("SYLPH_MONITOR_PORT")
	}
	if port != "" && !running {
		if err := step("Порт "+port, func(context.Context) machine.Result { return machine.PortFree(port) }); err != nil {
			return warnings, err
		}
	}
	if err := step("Системное время", machine.TimeSync); err != nil {
		return warnings, err
	}
	if err := step("Место на диске", func(context.Context) machine.Result { return machine.DiskFree(p.dir) }); err != nil {
		return warnings, err
	}
	if p.r.DomainKey != "" {
		domain := p.env.Get(p.r.DomainKey)
		for _, res := range machine.DNS(ctx, domain, machine.LocalIPs()) {
			if err := step("DNS", func(context.Context) machine.Result { return res }); err != nil {
				return warnings, err
			}
		}
	}
	if port := p.env.Get(role.KeyPort); p.r.DomainKey != "" && port != "443" {
		if err := step("Let's Encrypt", func(context.Context) machine.Result {
			return machine.Result{Level: machine.Warn, Detail: "Let's Encrypt проверяет домен только на порту 443: с портом " + port + " сертификат будет выпущен, если внешний порт 443 перенаправлен на " + port}
		}); err != nil {
			return warnings, err
		}
	}
	if p.r.TokenKey != "" {
		token := p.env.Get(p.r.TokenKey)
		if api := p.env.Get("SYLPH_TELEGRAM_API"); p.r.Name == "monitor" && api != "" {
			prev := machine.TelegramAPI
			defer func() { machine.TelegramAPI = prev }()
			machine.TelegramAPI = strings.TrimRight(api, "/")
		}
		if err := step("Токен бота", func(ctx context.Context) machine.Result { return machine.TelegramGetMe(ctx, token) }); err != nil {
			return warnings, err
		}
	}
	if err := step("Сертификаты", func(context.Context) machine.Result { return p.certsResult(now) }); err != nil {
		return warnings, err
	}
	if p.r.Name != "core" {
		cc, err := p.clientCert()
		if err != nil {
			return warnings, err
		}
		if err := step("Ядро", func(ctx context.Context) machine.Result {
			return machine.ProbeCore(ctx, p.env.Get(role.KeyCoreURL), p.coreName(), cc)
		}); err != nil {
			return warnings, err
		}
	}
	return warnings, nil
}

func (p *plan) certsResult(now time.Time) machine.Result {
	first := bundle.Earliest(p.leaves)
	var names []string
	for _, l := range p.leaves {
		names = append(names, l.Name)
	}
	source := "текущие"
	if p.newBundle != nil {
		source = "новый пакет"
	}
	detail := fmt.Sprintf("%s: %s, до %s", source, strings.Join(names, " + "), first.NotAfter.Local().Format("02.01.2006"))
	if first.NotAfter.Sub(now) < 30*24*time.Hour {
		return machine.Result{Level: machine.Warn, Detail: detail + " — осталось меньше 30 дней, выпустите новые"}
	}
	return machine.Result{Level: machine.OK, Detail: detail}
}

func (p *plan) clientCert() (machine.ClientCert, error) {
	files := map[string][]byte{}
	if p.newBundle != nil {
		files = p.newBundle.Files
	} else {
		for _, name := range []string{"ca.pem", "cert.pem", "key.pem"} {
			data, err := os.ReadFile(filepath.Join(p.dir, "certs", name))
			if err != nil {
				return machine.ClientCert{}, err
			}
			files[name] = data
		}
	}
	return machine.ClientCert{CA: files["ca.pem"], CertPEM: files["cert.pem"], KeyPEM: files["key.pem"]}, nil
}

func (p *plan) summary() string {
	ver := p.env.Get(role.KeyVersion)
	if p.prevVersion != "" && p.prevVersion != ver {
		ver = p.prevVersion + " → " + ver
	}
	rows := [][2]string{{"каталог", p.dir}, {"образы", ver}}
	if p.firstInstall {
		rows[0][1] += ui.Dimmed(" (новая)")
	}
	defaults, _, err := p.r.Defaults()
	if err != nil {
		defaults = envfile.New()
	}
	for _, f := range p.r.Fields {
		if f.Toggle != "" && !p.r.ToggleOn(f.Toggle, p.env) {
			continue
		}
		v := p.env.Get(f.Key)
		if f.Advanced && v == defaults.Get(f.Key) {
			continue
		}
		rows = append(rows, [2]string{f.Title, display(f, v)})
	}
	for _, t := range p.r.Toggles {
		if !p.r.ToggleOn(t.Name, p.env) {
			rows = append(rows, [2]string{t.Title, "нет"})
		}
	}
	if len(p.leaves) > 0 {
		rows = append(rows, [2]string{"сертификаты", p.certsResult(time.Now()).Detail})
	}
	if p.r.Admins {
		admins := strings.Join(p.adminNames, ", ")
		if len(p.newAdmins) > 0 {
			if admins != "" {
				admins += " + "
			}
			admins += "новые: " + strings.Join(p.newAdmins, ", ")
		}
		rows = append(rows, [2]string{"администраторы", admins})
	}
	switch {
	case p.r.Name != "node" || p.firstInstall:
	case p.prevCaddy != p.env.Get(role.KeyCaddyVersion):
		rows = append(rows, [2]string{"Caddy", ui.Colored(ui.Yellow, "новая сборка: Caddy и xray будут пересозданы, подключения клиентов прервутся на несколько секунд")})
	case p.prevXray != p.env.Get(role.KeyXrayVersion):
		rows = append(rows, [2]string{"xray", ui.Colored(ui.Yellow, "новая версия "+p.env.Get(role.KeyXrayVersion)+": xray будет пересоздан, подключения клиентов прервутся на несколько секунд")})
	}
	return ui.KV(rows)
}

func display(f role.Field, v string) string {
	switch {
	case f.Kind == role.Secret:
		return ui.Mask(v)
	case f.Kind == role.Bool && v == "true":
		return "да"
	case f.Kind == role.Bool:
		return "нет"
	case v == "":
		return ui.Dimmed("—")
	}
	return v
}

func (p *plan) apply(ctx context.Context, u *ui.UI, wz wizard.Wizard, interactive bool) error {
	if _, err := u.Step(ctx, "Каталог роли", func(ctx context.Context, set func(string)) (string, error) {
		backups, err := writeDeployFiles(p.dir, p.r)
		if err != nil {
			return "", err
		}
		if err := prepareCompose(p.dir, p.dir, p.r, p.env); err != nil {
			return "", err
		}
		if err := writeEnv(p.dir, p.r, p.env); err != nil {
			return "", err
		}
		if len(backups) > 0 {
			return p.dir + ", резервные копии: " + strings.Join(backups, ", "), nil
		}
		return p.dir, nil
	}); err != nil {
		return shown(err)
	}

	if _, err := u.Step(ctx, "Образы", func(ctx context.Context, set func(string)) (string, error) {
		set("загрузка недостающих")
		if err := compose.Pull(ctx, p.dir); err != nil {
			return "", err
		}
		return "загружены", nil
	}); err != nil {
		return shown(err)
	}

	if len(p.newAdmins) > 0 {
		if err := p.createAdmins(ctx, u, wz, interactive); err != nil {
			return err
		}
	}

	if _, err := u.Step(ctx, "Запуск", func(ctx context.Context, set func(string)) (string, error) {
		return "docker compose up -d", compose.Up(ctx, p.dir)
	}); err != nil {
		return shown(err)
	}

	if stale := staleReaders(ctx, p.dir, p.r); len(stale) > 0 {
		if _, err := u.Step(ctx, "Перезапуск", func(ctx context.Context, set func(string)) (string, error) {
			return strings.Join(stale, ", "), compose.Restart(ctx, p.dir, stale...)
		}); err != nil {
			return shown(err)
		}
	}

	if err := waitHealthy(ctx, u, p.dir); err != nil {
		return err
	}

	if p.r.Name == "core" {
		if _, err := u.Step(ctx, "Внешний доступ к ядру", func(ctx context.Context, set func(string)) (string, error) {
			cc, err := cronCert(p.dir)
			if err != nil {
				return "", err
			}
			res := machine.ProbeCore(ctx, "https://127.0.0.1:"+p.env.Get(role.KeyPort), role.DefaultCoreName, cc)
			if res.Level == machine.OK {
				return "порт " + p.env.Get(role.KeyPort) + " отвечает по mTLS", nil
			}
			return result(res)
		}); err != nil && !ui.IsWarn(err) {
			return shown(err)
		}
	}
	if p.r.DomainKey != "" {
		if _, err := u.Step(ctx, "Сертификат Let's Encrypt", func(ctx context.Context, set func(string)) (string, error) {
			return waitACME(ctx, p.dir, p.env.Get(p.r.DomainKey))
		}); err != nil && !ui.IsWarn(err) {
			return shown(err)
		}
	}

	u.Line("")
	u.Box("Готово 🎉 "+p.r.Title, ui.KV([][2]string{
		{"каталог", p.dir},
		{"образы", p.env.Get(role.KeyVersion)},
		{"состояние", ui.Colored(ui.Green, "все контейнеры работают")},
	})+"\n\n"+ui.Bold("Далее:")+"\n"+strings.Join(p.nextSteps(), "\n"), ui.Green)
	return nil
}

func (p *plan) createAdmins(ctx context.Context, u *ui.UI, wz wizard.Wizard, interactive bool) error {
	image := "ghcr.io/itg-labs/sylph-panel:" + p.env.Get(role.KeyVersion)
	type created struct {
		name, password, uri string
	}
	var made []created
	if _, err := u.Step(ctx, "Администраторы панели", func(ctx context.Context, set func(string)) (string, error) {
		for _, name := range p.newAdmins {
			set(name)
			out, err := compose.Run(ctx, image, "new-admin", "--name", name, "--json")
			if err != nil {
				return "", err
			}
			var res struct {
				Record   json.RawMessage `json:"record"`
				Password string          `json:"password"`
				TOTPURI  string          `json:"totp_uri"`
			}
			if err := json.Unmarshal(out, &res); err != nil || len(res.Record) == 0 || res.Password == "" {
				return "", errors.New("new-admin в образе панели вернул не JSON; возможно, образ старше установщика")
			}
			p.admins = append(p.admins, adminRecord(res.Record))
			made = append(made, created{name, res.Password, res.TOTPURI})
		}
		if err := writeAdmins(p.dir, p.admins); err != nil {
			return "", err
		}
		return strings.Join(p.newAdmins, ", "), nil
	}); err != nil {
		return shown(err)
	}
	for _, a := range made {
		u.Line("")
		u.Box("Администратор "+a.name+" (данные показываются один раз)", ui.KV([][2]string{{"логин", a.name}, {"пароль", ui.Bold(a.password)}}), ui.Yellow)
		qr, err := ui.QR(a.uri)
		if err != nil {
			return err
		}
		u.Line(ui.Dimmed("TOTP: отсканируйте код в приложении-аутентификаторе"))
		u.Line(qr)
		u.Line(ui.Dimmed("или введите вручную: ") + a.uri)
	}
	if interactive {
		title := "Пароль сохранён и TOTP добавлен в приложение?"
		if len(made) > 1 {
			title = "Пароли и TOTP всех новых администраторов сохранены?"
		}
		if err := wz.Pause(title, "повторно они показаны не будут: admins.json содержит только хэш и секрет; для прокрутки вверх используйте PgUp"); err != nil {
			return err
		}
	}
	return nil
}

func cronCert(dir string) (machine.ClientCert, error) {
	var cc machine.ClientCert
	var err error
	if cc.CA, err = os.ReadFile(filepath.Join(dir, "certs", "ca.pem")); err != nil {
		return cc, err
	}
	if cc.CertPEM, err = os.ReadFile(filepath.Join(dir, "certs", "cron", "cert.pem")); err != nil {
		return cc, err
	}
	cc.KeyPEM, err = os.ReadFile(filepath.Join(dir, "certs", "cron", "key.pem"))
	return cc, err
}

func waitHealthy(ctx context.Context, u *ui.UI, dir string) error {
	var verdict compose.Verdict
	_, err := u.Step(ctx, "Состояние", func(ctx context.Context, set func(string)) (string, error) {
		v, err := compose.Wait(ctx, dir, healthTimeout, stableFor, func(v compose.Verdict) {
			set(progress(v))
		})
		verdict = v
		if err != nil {
			if errors.Is(err, compose.ErrTimeout) {
				return "", fmt.Errorf("за %s запустились не все контейнеры: %s", healthTimeout, progress(v))
			}
			return "", err
		}
		if s, failed := v.Failure(); failed {
			return "", fmt.Errorf("%s: %s", s.Name, s.Detail)
		}
		return fmt.Sprintf("%d/%d контейнеров работают", v.Ready(), len(v.States)), nil
	})
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	bad := ""
	if s, failed := verdict.Failure(); failed {
		bad = s.Name
	} else {
		for _, s := range verdict.States {
			if s.Status != compose.Ready {
				bad = s.Name
				break
			}
		}
	}
	if bad != "" {
		u.Box("Журнал "+bad+" (последние 40 строк)", compose.Logs(context.WithoutCancel(ctx), dir, bad, 40), ui.Red)
		u.Info("полный журнал: cd " + dir + " && sudo docker compose logs " + bad)
	}
	return shown(err)
}

func progress(v compose.Verdict) string {
	s := fmt.Sprintf("%d/%d готовы", v.Ready(), len(v.States))
	for _, st := range v.States {
		if st.Status != compose.Ready {
			return s + " · " + st.Name + ": " + st.Detail
		}
	}
	return s
}

func waitACME(ctx context.Context, dir string, domain string) (string, error) {
	pattern := filepath.Join(dir, "data", "caddy", "caddy", "certificates", "*", domain, domain+".crt")
	deadline := time.Now().Add(acmeTimeout)
	for {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			return "", err
		}
		if len(matches) > 0 {
			return "выпущен для " + domain, nil
		}
		if time.Now().After(deadline) {
			return "", ui.WarnError{Msg: "не выпущен за 2 минуты: проверьте DNS и доступность 443/tcp у провайдера; журнал: docker compose logs caddy"}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
}

func (p *plan) nextSteps() []string {
	port := p.env.Get(role.KeyPort)
	if p.r.Name == "monitor" && extended(p.env) {
		port = p.env.Get("SYLPH_MONITOR_PORT")
	}
	addr := "<IP сервера>"
	for _, ip := range machine.LocalIPs() {
		if ip.Is4() {
			addr = ip.String()
			break
		}
	}
	var steps []string
	switch p.r.Name {
	case "core":
		steps = append(steps,
			"• для остальных ролей: SYLPH_CORE_URL=https://"+addr+":"+port,
			"• далее по порядку: ноды → панель → бот и subs → монитор",
		)
	case "panel":
		steps = append(steps,
			"• вход: https://"+p.env.Get(p.r.DomainKey),
			"• в разделе «Настройки» задайте название подписки и ссылку поддержки",
		)
	case "bot":
		steps = append(steps, "• в личном кабинете ЮKassa укажите URL уведомлений: https://"+p.env.Get(p.r.DomainKey)+"/yookassa")
	case "subs":
		steps = append(steps, "• у бота SYLPH_SUBS_URL=https://"+p.env.Get(p.r.DomainKey))
	case "node":
		cn := ""
		if len(p.leaves) > 0 {
			cn = p.leaves[0].Name
		}
		steps = append(steps,
			"• создайте ноду в панели: cert_cn = "+cn+", адрес = "+addr,
			"• профили маршрутизации назначайте после того, как нода выйдет на связь",
		)
	case "monitor":
		steps = append(steps, "• каждый получатель уведомлений должен отправить боту мониторинга /start и проверить /status")
	}
	if port != "" {
		steps = append(steps, "• "+port+"/tcp должен быть открыт у провайдера (Docker публикует порт в обход ufw/firewalld)")
	}
	return steps
}
