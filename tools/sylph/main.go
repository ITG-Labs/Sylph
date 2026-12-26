package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	_ "time/tzdata"

	"github.com/ITG-Labs/sylph/internal/version"
	"github.com/ITG-Labs/sylph/tools/sylph/internal/ui"
	"github.com/ITG-Labs/sylph/tools/sylph/internal/wizard"
)

const usage = `sylph — установка и обслуживание ролей Sylph

На сервере роли (от root):
  sudo ./sylph install [роль]   мастер установки: настройки, сертификаты, запуск, проверка состояния
  sudo ./sylph install monitor --extended
  sudo ./sylph monitor backup|restore <файл>
  sudo ./sylph monitor legacy   вернуться к Telegram с текущим состоянием
  sudo ./sylph install collector --monitor <url> --server-name <имя> --ca-fingerprint <pin>
  sudo ./sylph collector refresh
  sudo ./sylph remove collector
  sudo ./sylph update           обновить sylph и роли сервера до последнего релиза
  sudo ./sylph status           состояние ролей сервера
  sudo ./sylph start [роль]     запустить роль и дождаться готовности
  sudo ./sylph stop [роль]      остановить роль
  sudo ./sylph ip [list]        дополнительные IP ноды для выделенных адресов
  sudo ./sylph ip add <IPv4>    подключить дополнительный IP к ноде (ip remove — отключить)
  sudo ./sylph                  интерактивный режим

На компьютере с CA (не на сервере):
  ./sylph certs bundle <роль>   пакет сертификатов роли (при первом запуске создаётся CA)
  ./sylph certs renew <роль>    выпустить сертификат роли заново (истекает или отозван)
  ./sylph certs list            сертификаты CA и сроки их действия
  ./sylph certs revoke <имя>    отозвать сертификат

  ./sylph version               версия бинаря и образов

Роли: core, panel, bot, subs, node, monitor, collector.
Справка по флагам: sylph <команда> -h`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	code := run(ctx, os.Args[1:])
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string) int {
	u := ui.New()
	if len(args) == 0 {
		if u.TTY {
			return runShell(ctx, u)
		}
		u.Line(usage)
		return 2
	}
	return dispatch(ctx, u, args)
}

func dispatch(ctx context.Context, u *ui.UI, args []string) int {
	code, err := command(ctx, u, args)
	var restart *restartRequest
	if errors.As(err, &restart) {
		return restart.run(u)
	}
	return finish(u, code, err)
}

func command(ctx context.Context, u *ui.UI, args []string) (int, error) {
	switch args[0] {
	case "install", "update", "start", "stop", "remove", "monitor", "collector", "ip":
		if os.Geteuid() == 0 {
			lock, err := os.OpenFile("/run/sylph-install.lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
			if err != nil {
				return 1, err
			}
			defer lock.Close()
			if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
				return 1, errors.New("уже выполняется другая операция sylph")
			}
		}
	}
	switch args[0] {
	case "monitor":
		return 0, cmdMonitor(ctx, u, args[1:])
	case "remove", "collector":
		return 0, cmdCollector(ctx, u, args)
	case "install":
		return 0, cmdInstall(ctx, u, args[1:])
	case "update":
		return 0, cmdUpdate(ctx, u, args[1:])
	case "status":
		return cmdStatus(ctx, u, args[1:]), nil
	case "start":
		return 0, cmdStart(ctx, u, args[1:])
	case "stop":
		return 0, cmdStop(ctx, u, args[1:])
	case "certs":
		return 0, cmdCerts(ctx, u, args[1:])
	case "ip":
		return 0, cmdIP(ctx, u, args[1:])
	case "version", "--version", "-v":
		u.Line(fmt.Sprintf("sylph %s (образы: %s)", version.Version, imageVersionOrDev()))
		return 0, nil
	case "help", "-h", "--help":
		u.Line(usage)
		return 0, nil
	}
	u.Fail(fmt.Sprintf("неизвестная команда %q", args[0]))
	u.Line(usage)
	return 2, nil
}

func finish(u *ui.UI, code int, err error) int {
	switch {
	case err == nil:
		return code
	case errors.Is(err, flag.ErrHelp):
		return 0
	case errors.Is(err, wizard.ErrAborted), errors.Is(err, context.Canceled):
		u.Warn("отменено")
		return 130
	}
	var shown shownError
	if !errors.As(err, &shown) {
		u.Fail(err.Error())
	}
	return 1
}

type shownError struct{ error }

func (s shownError) Unwrap() error { return s.error }

func shown(err error) error { return shownError{err} }

var tagPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)

func imageVersion(override string) (string, error) {
	if override != "" {
		if !tagPattern.MatchString(override) {
			return "", fmt.Errorf("--version %q: некорректный тег образа", override)
		}
		return override, nil
	}
	v := version.Version
	switch {
	case v == "" || v == "dev":
		return "", errors.New("это локальная сборка без версии: укажите тег образов через --version (например, 0.1.0)")
	case strings.HasPrefix(v, "edge-"):
		return "sha-" + strings.TrimPrefix(v, "edge-"), nil
	}
	return v, nil
}

func imageVersionOrDev() string {
	v, err := imageVersion("")
	if err != nil {
		return "не заданы"
	}
	return v
}

func wizardFor(u *ui.UI) wizard.Wizard {
	return wizard.Wizard{Run: u.Form}
}

func newFlags(u *ui.UI, name string, short string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(u.Writer())
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "%s\n\nФлаги:\n", short)
		fs.PrintDefaults()
	}
	return fs
}

func parseWithArgs(fs *flag.FlagSet, args []string) ([]string, error) {
	var positional []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			return positional, nil
		}
		positional = append(positional, args[0])
		args = args[1:]
	}
}

type multiFlag []string

func (m *multiFlag) String() string { return strings.Join(*m, ",") }

func (m *multiFlag) Set(v string) error {
	*m = append(*m, v)
	return nil
}
