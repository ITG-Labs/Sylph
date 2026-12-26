package role

import (
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"strconv"
	"strings"

	"github.com/ITG-Labs/sylph/deploy/prod"
	"github.com/ITG-Labs/sylph/tools/sylph/internal/envfile"
)

type Kind int

const (
	Text Kind = iota
	Secret
	Bool
	Choice
)

type Field struct {
	Key         string
	Title       string
	Description string
	Kind        Kind
	Choices     []string
	Optional    bool
	Advanced    bool
	Toggle      string
	Example     bool
	Validate    func(string) error
}

type Toggle struct {
	Name        string
	Title       string
	Description string
}

type Role struct {
	Name        string
	Title       string
	DomainKey   string
	TokenKey    string
	CertReaders []string
	Admins      bool
	Toggles     []Toggle
	Fields      []Field
	check       func(*envfile.Env) []error
}

const (
	KeyVersion      = "SYLPH_VERSION"
	KeyCaddyVersion = "CADDY_VERSION"
	KeyXrayVersion  = "XRAY_VERSION"
	KeyCoreURL      = "SYLPH_CORE_URL"
	KeyCoreName     = "SYLPH_CORE_NAME"
	KeyPort         = "SYLPH_HTTPS_PORT"
	KeyPassword     = "POSTGRES_PASSWORD"

	DefaultCoreName = "core.sylph.internal"
)

var (
	coreURL = Field{
		Key:         KeyCoreURL,
		Title:       "Адрес ядра",
		Description: "IP-адрес или домен сервера ядра и порт: https://203.0.113.10:443",
		Example:     true,
		Validate:    CoreURL,
	}
	coreName = Field{
		Key:         KeyCoreName,
		Title:       "Имя в сертификате ядра",
		Description: "DNS-запись не требуется; изменяйте, только если сертификат ядра выпущен для другого имени",
		Advanced:    true,
		Validate:    Hostname,
	}
	httpsPort = Field{
		Key:         KeyPort,
		Title:       "Внешний порт",
		Description: "единственный порт, доступный извне",
		Advanced:    true,
		Validate:    Port,
	}
	subnet = Field{
		Key:         "SYLPH_SUBNET",
		Title:       "Подсеть compose",
		Description: "изменяйте, только если подсеть пересекается с сетями сервера",
		Advanced:    true,
		Validate:    IPv4Subnet,
	}
	caddyIP = Field{
		Key:         "SYLPH_CADDY_IP",
		Title:       "Адрес Caddy в подсети",
		Description: "сервис принимает X-Forwarded-For только с этого адреса",
		Advanced:    true,
		Validate:    IPv4,
	}
	logLevel = Field{
		Key:      "SYLPH_LOG_LEVEL",
		Title:    "Уровень журналирования",
		Kind:     Choice,
		Choices:  []string{"debug", "info", "warn", "error"},
		Advanced: true,
	}
)

func tz(key string, desc string) Field {
	return Field{Key: key, Title: "Часовой пояс", Description: desc, Validate: TimeZone}
}

func domain(key string, title string, desc string) Field {
	return Field{Key: key, Title: title, Description: desc, Example: true, Validate: Domain}
}

var all = []*Role{
	{
		Name:        "core",
		Title:       "core — ядро, Postgres и cron",
		CertReaders: []string{"core", "cron"},
		Toggles: []Toggle{{
			Name:        "yookassa",
			Title:       "Подключить оплату ЮKassa?",
			Description: "без неё ядро работает, но оплата в боте недоступна",
		}, {Name: "alerts", Title: "Разрешить ядру отправлять алерты в Telegram?", Description: "только для обратного контроля; копия токена даёт полные права бота"}},
		Fields: []Field{
			{Key: "SYLPH_WATCH_ENABLED", Title: "Включить обратный контроль Monitor?", Kind: Bool, Description: "нужен пакет core --monitoring"},
			{Key: "SYLPH_WATCH_URL", Title: "HTTPS-адрес Monitor для обратного контроля", Optional: true, Validate: CoreURL},
			{Key: "SYLPH_WATCH_BOT_TOKEN", Title: "Токен бота алертов", Kind: Secret, Toggle: "alerts", Validate: BotToken},
			{Key: "SYLPH_WATCH_CHAT_IDS", Title: "Получатели алертов", Toggle: "alerts", Validate: ChatIDs},
			{Key: "SYLPH_YOOKASSA_SHOP_ID", Title: "ЮKassa: shop ID", Description: "в личном кабинете ЮKassa, раздел «Интеграция»", Toggle: "yookassa", Validate: ShopID},
			{Key: "SYLPH_YOOKASSA_SECRET_KEY", Title: "ЮKassa: секретный ключ", Description: "live_… для рабочего магазина, test_… для тестового", Kind: Secret, Toggle: "yookassa", Validate: SecretKey},
			{Key: "SYLPH_YOOKASSA_RETURN_URL", Title: "ЮKassa: адрес возврата", Description: "куда перенаправить пользователя после оплаты, например https://t.me/<бот>", Toggle: "yookassa", Validate: HTTPSURL},
			{Key: "SYLPH_BOT_USERNAME", Title: "Имя клиентского бота", Description: "без @; используется в ссылках-приглашениях в приватные тарифы, можно не заполнять", Optional: true, Validate: BotUsername},
			tz("SYLPH_STATS_TZ", "часовой пояс суток статистики"),
			httpsPort,
			logLevel,
		},
		check: checkCore,
	},
	{
		Name:        "panel",
		Title:       "panel — панель управления",
		DomainKey:   "SYLPH_PANEL_DOMAIN",
		CertReaders: []string{"panel"},
		Admins:      true,
		Fields: []Field{
			domain("SYLPH_PANEL_DOMAIN", "Домен панели", "DNS-запись указывает на этот сервер; сертификат выпустит Caddy"),
			{Key: "SYLPH_MONITOR_URL", Title: "HTTPS-адрес Monitor", Description: "оставьте пустым, чтобы скрыть раздел мониторинга", Optional: true, Validate: CoreURL},
			coreURL,
			{Key: "SYLPH_PANEL_SESSION_HOURS", Title: "Сессия после входа, часов", Description: "от 1 до 168", Validate: Hours},
			coreName, subnet, caddyIP, httpsPort, logLevel,
		},
		check: checkCaddyIP,
	},
	{
		Name:        "bot",
		Title:       "bot — клиентский бот и уведомления ЮKassa",
		DomainKey:   "SYLPH_BOT_DOMAIN",
		TokenKey:    "SYLPH_BOT_TOKEN",
		CertReaders: []string{"bot"},
		Fields: []Field{
			{Key: "SYLPH_BOT_TOKEN", Title: "Токен бота", Description: "выдаётся в @BotFather", Kind: Secret, Validate: BotToken},
			domain("SYLPH_BOT_DOMAIN", "Домен вебхука", "DNS-запись указывает на этот сервер; в ЮKassa указывается https://<домен>/yookassa"),
			{Key: "SYLPH_SUBS_URL", Title: "Адрес subs", Description: "ссылка пользователя имеет вид <адрес>/<токен>, например https://sub.example.com", Example: true, Validate: HTTPSURL},
			coreURL,
			{Key: "SYLPH_BOT_CUSTOM_EMOJI", Title: "Иконки из пака tgiosicons?", Description: "требуется Telegram Premium у владельца бота", Kind: Bool},
			tz("SYLPH_BOT_TZ", "часовой пояс дат в сообщениях бота"),
			coreName, subnet, caddyIP, httpsPort, logLevel,
		},
		check: checkCaddyIP,
	},
	{
		Name:        "subs",
		Title:       "subs — подписки для клиентов",
		DomainKey:   "SYLPH_SUBS_DOMAIN",
		CertReaders: []string{"subs"},
		Fields: []Field{
			domain("SYLPH_SUBS_DOMAIN", "Домен subs", "DNS-запись указывает на этот сервер; этот же адрес указывается в SYLPH_SUBS_URL бота"),
			coreURL,
			{Key: "SYLPH_SUBS_UPDATE_HOURS", Title: "Интервал обновления подписки в клиенте, часов", Description: "от 1 до 168", Validate: Hours},
			tz("SYLPH_SUBS_TZ", "часовой пояс даты «оплачено до» на странице подписки"),
			coreName, subnet, caddyIP, httpsPort, logLevel,
		},
		check: checkCaddyIP,
	},
	{
		Name:        "node",
		Title:       "node — нода: Caddy, xray и агент",
		CertReaders: []string{"agent"},
		Fields: []Field{
			coreURL,
			coreName, httpsPort, logLevel,
		},
		check: checkNode,
	},
	{
		Name:        "monitor",
		Title:       "monitor — бот уведомлений мониторинга",
		TokenKey:    "SYLPH_MONITOR_BOT_TOKEN",
		CertReaders: []string{"monitor"},
		Fields: []Field{
			{Key: "SYLPH_MONITOR_EXTENDED", Kind: Bool, Title: "Включить расширенный мониторинг?", Description: "HTTPS, реестр, VictoriaMetrics и VictoriaLogs; нужен пакет monitor --monitoring"},
			{Key: "SYLPH_MONITOR_PORT", Title: "Внешний порт Monitor", Advanced: true, Validate: Port},
			coreURL,
			{Key: "SYLPH_MONITOR_BOT_TOKEN", Title: "Токен бота мониторинга", Description: "отдельный бот, созданный в @BotFather, не клиентский", Kind: Secret, Validate: BotToken},
			{Key: "SYLPH_MONITOR_CHAT_IDS", Title: "Получатели уведомлений", Description: "Telegram ID через запятую; каждый получатель должен отправить боту /start", Validate: ChatIDs},
			{Key: "SYLPH_MONITOR_PANEL_URL", Title: "Адрес панели", Description: "необязательно: в уведомлениях появятся ссылки", Optional: true, Example: true, Validate: HTTPSURL},
			tz("SYLPH_MONITOR_TZ", "часовой пояс времени в сообщениях"),
			coreName, logLevel,
		},
	},
	{Name: "collector", Title: "collector — сбор метрик и разрешённых журналов", CertReaders: []string{"collector"}},
}

func All() []*Role {
	return all
}

func Get(name string) (*Role, error) {
	for _, r := range all {
		if r.Name == name {
			return r, nil
		}
	}
	return nil, fmt.Errorf("роль %q не существует: допустимы %s", name, strings.Join(Names(), ", "))
}

func Names() []string {
	names := make([]string, len(all))
	for i, r := range all {
		names[i] = r.Name
	}
	return names
}

func (r *Role) File(name string) ([]byte, error) {
	return fs.ReadFile(prod.Files, r.Name+"/"+name)
}

func (r *Role) DeployFiles() []string {
	files := []string{"compose.yml"}
	if r.Name == "monitor" {
		files = append(files, "extended.yml")
	}
	if _, err := fs.Stat(prod.Files, r.Name+"/Caddyfile"); err == nil {
		files = append(files, "Caddyfile")
	}
	return files
}

func (r *Role) Template() (*envfile.Env, []byte, error) {
	raw, err := r.File(".env.example")
	if err != nil {
		return nil, nil, err
	}
	env, err := envfile.Parse(raw)
	if err != nil {
		return nil, nil, fmt.Errorf("%s/.env.example: %w", r.Name, err)
	}
	return env, raw, nil
}

func (r *Role) Defaults() (*envfile.Env, []byte, error) {
	env, raw, err := r.Template()
	if err != nil {
		return nil, nil, err
	}
	for _, f := range r.Fields {
		if f.Example {
			env.Set(f.Key, "")
		}
	}
	return env, raw, nil
}

func (r *Role) Pin(env *envfile.Env, version string) error {
	tmpl, _, err := r.Template()
	if err != nil {
		return err
	}
	env.Set(KeyVersion, version)
	for k, v := range PinsOf(tmpl) {
		env.Set(k, v)
	}
	return nil
}

var pinnedKeys = []string{KeyCaddyVersion, KeyXrayVersion}

func PinsOf(env *envfile.Env) map[string]string {
	pins := map[string]string{}
	for _, k := range pinnedKeys {
		if v, ok := env.Lookup(k); ok {
			pins[k] = v
		}
	}
	return pins
}

func (r *Role) Pins() map[string]string {
	tmpl, _, err := r.Template()
	if err != nil {
		return map[string]string{}
	}
	return PinsOf(tmpl)
}

func (r *Role) Field(key string) (Field, bool) {
	for _, f := range r.Fields {
		if f.Key == key {
			return f, true
		}
	}
	return Field{}, false
}

func (r *Role) ToggleOn(name string, env *envfile.Env) bool {
	for _, f := range r.Fields {
		if f.Toggle == name && env.Get(f.Key) != "" {
			return true
		}
	}
	return false
}

func (r *Role) Validate(env *envfile.Env) []error {
	var errs []error
	for _, f := range r.Fields {
		v := env.Get(f.Key)
		if err := envfile.ValidValue(v); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", f.Key, err))
			continue
		}
		if f.Toggle != "" && !r.ToggleOn(f.Toggle, env) {
			continue
		}
		if v == "" {
			if !f.Optional && f.Kind != Bool {
				errs = append(errs, fmt.Errorf("%s: не заполнено", f.Key))
			}
			continue
		}
		if err := f.Check(v); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", f.Key, err))
		}
	}
	if r.check != nil {
		errs = append(errs, r.check(env)...)
	}
	return errs
}

func (f Field) Check(v string) error {
	switch f.Kind {
	case Bool:
		if v != "true" && v != "false" {
			return errors.New("допустимы значения true или false")
		}
		return nil
	case Choice:
		for _, c := range f.Choices {
			if v == c {
				return nil
			}
		}
		return fmt.Errorf("допустимые значения: %s", strings.Join(f.Choices, ", "))
	}
	if f.Validate != nil {
		return f.Validate(v)
	}
	return nil
}

func checkCore(env *envfile.Env) []error {
	if env.Get("SYLPH_WATCH_ENABLED") == "true" {
		if env.Get("SYLPH_WATCH_URL") == "" {
			return []error{errors.New("укажите SYLPH_WATCH_URL")}
		}
		for _, id := range strings.Split(env.Get("SYLPH_WATCH_CHAT_IDS"), ",") {
			if env.Get("SYLPH_WATCH_CHAT_IDS") == "" {
				continue
			}
			n, err := strconv.ParseInt(strings.TrimSpace(id), 10, 64)
			if err != nil || n == 0 {
				return []error{errors.New("недопустимый SYLPH_WATCH_CHAT_IDS")}
			}
		}
	} else if env.Get("SYLPH_WATCH_BOT_TOKEN") != "" || env.Get("SYLPH_WATCH_CHAT_IDS") != "" {
		return []error{errors.New("для алертов ядра включите обратный контроль или уберите токен и получателей")}
	}
	if err := ValidPassword(env.Get(KeyPassword)); err != nil {
		return []error{fmt.Errorf("%s: %w", KeyPassword, err)}
	}
	return nil
}

func checkNode(env *envfile.Env) []error {
	if err := XrayVersion(env.Get(KeyXrayVersion)); err != nil {
		return []error{fmt.Errorf("%s: %w", KeyXrayVersion, err)}
	}
	return nil
}

func ValidPassword(s string) error {
	if len(s) < 16 {
		return errors.New("пароль базы должен содержать не менее 16 символов")
	}
	for _, c := range s {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
			return errors.New("пароль базы может содержать только буквы и цифры, так как он используется в DSN ядра")
		}
	}
	return nil
}

func checkCaddyIP(env *envfile.Env) []error {
	p, err1 := netip.ParsePrefix(env.Get("SYLPH_SUBNET"))
	a, err2 := netip.ParseAddr(env.Get("SYLPH_CADDY_IP"))
	if err1 != nil || err2 != nil {
		return nil
	}
	if !p.Contains(a) || a == p.Addr() {
		return []error{errors.New("SYLPH_CADDY_IP должен быть внутри SYLPH_SUBNET")}
	}
	return nil
}
