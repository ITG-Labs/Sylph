package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ITG-Labs/sylph/pkg/mtls"
	"github.com/ITG-Labs/sylph/pkg/telemetry"
	"github.com/ITG-Labs/sylph/tools/sylph/internal/bundle"
	"github.com/ITG-Labs/sylph/tools/sylph/internal/compose"
	"github.com/ITG-Labs/sylph/tools/sylph/internal/envfile"
	"github.com/ITG-Labs/sylph/tools/sylph/internal/role"
	"github.com/ITG-Labs/sylph/tools/sylph/internal/ui"
	"github.com/ITG-Labs/sylph/tools/sylph/internal/wizard"
)

func TestMonitorWizardDeclinesExtendedFlag(t *testing.T) {
	r, _ := role.Get("monitor")
	p := plan{r: r, dir: t.TempDir()}
	if err := p.load("local"); err != nil {
		t.Fatal(err)
	}
	o := installOpts{role: "monitor", extended: true}
	_, err := p.configure(o, "local", "", func(req wizard.Request) (*wizard.Answers, error) {
		if !extended(req.Env) {
			t.Fatal("flag missing from wizard defaults")
		}
		env := req.Env.Clone()
		env.Set("SYLPH_MONITOR_EXTENDED", "false")
		return &wizard.Answers{Env: env}, nil
	})
	if err != nil || extended(p.env) {
		t.Fatalf("decline ignored: %v", err)
	}
	o.envFile = filepath.Join(p.dir, "script.env")
	if err := os.WriteFile(o.envFile, []byte("SYLPH_MONITOR_EXTENDED=false\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := p.configure(o, "local", "", nil); err != nil || !extended(p.env) {
		t.Fatalf("script flag ignored: %v", err)
	}
}

func TestMonitoringInstall(t *testing.T) {
	dir := t.TempDir()
	r, _ := role.Get("monitor")
	p := plan{r: r, dir: dir}
	if err := p.load("old"); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(r.DeployFiles(), "extended.yml") {
		t.Fatal("missing extended resource")
	}
	if _, err := writeDeployFiles(dir, r); err != nil {
		t.Fatal(err)
	}
	if err := writeEnv(dir, r, p.env); err != nil {
		t.Fatal(err)
	}
	if got := composeFiles(dir, p.env); !slices.Equal(got, []string{"compose.yml"}) {
		t.Fatal(got)
	}
	p.env.Set("SYLPH_MONITOR_EXTENDED", "true")
	stage, files, err := stageRole(installed{r, dir, p.env}, p.env.Clone())
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(stage)
	if len(files.Files) != 2 || files.Files[1] != filepath.Join(stage, "extended.yml") {
		t.Fatal("extended stage lost")
	}
	before, _ := os.ReadFile(filepath.Join(dir, ".env"))
	p.env.Set(role.KeyVersion, "bad")
	old := compose.Exec
	defer func() { compose.Exec = old }()
	compose.Exec = func(ctx context.Context, dir string, args ...string) ([]byte, error) {
		if slices.Contains(args, "up") {
			return nil, errors.New("failed update")
		}
		return nil, nil
	}
	prev, err := readEnv(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := applyUpdate(t.Context(), &ui.UI{Out: io.Discard}, &rolePlan{in: installed{r, dir, prev}, env: p.env}, "bad"); err == nil {
		t.Fatal("ignored failed update")
	}
	if !sameFile(filepath.Join(dir, ".env"), before) {
		t.Fatal("failed update changed legacy environment")
	}
}

func reviewRole(t *testing.T, name string) installed {
	t.Helper()
	r, err := role.Get(name)
	if err != nil {
		t.Fatal(err)
	}
	env, _, err := r.Defaults()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if _, err := writeDeployFiles(dir, r); err != nil {
		t.Fatal(err)
	}
	if err := writeEnv(dir, r, env); err != nil {
		t.Fatal(err)
	}
	return installed{r, dir, env}
}

func TestMonitoringInstallCopiedUpdate(t *testing.T) {
	in := reviewRole(t, "monitor")
	other := t.TempDir()
	old := compose.Exec
	defer func() { compose.Exec = old }()
	compose.Exec = func(ctx context.Context, d string, args ...string) ([]byte, error) {
		if d != "" {
			t.Fatalf("entered copied project %s", args[0])
		}
		switch args[0] {
		case "version":
			return []byte("29.9.2|amd64"), nil
		case "compose":
			if args[1] == "version" {
				return []byte("5.6.1"), nil
			}
			if args[1] == "ls" {
				return []byte(fmt.Sprintf(`[{"Name":"sylph-monitor","ConfigFiles":"%s/compose.yml,%s/extended.yml"}]`, other, other)), nil
			}
		}
		return nil, errors.New("unexpected command")
	}
	u := &ui.UI{Out: io.Discard}
	if os.Geteuid() == 0 {
		err := cmdUpdate(t.Context(), u, []string{"--offline", "--yes", "--dir", in.Dir, "--version", "next"})
		if err == nil || !strings.Contains(err.Error(), other) {
			t.Errorf("missing update guard: %v", err)
		}
	}
	if err := applyUpdate(t.Context(), u, &rolePlan{in: in, env: in.Env}, "next"); err == nil || !strings.Contains(err.Error(), other) {
		t.Errorf("missing execution guard: %v", err)
	}
}

func TestMonitoringInstallConfigTrust(t *testing.T) {
	for _, name := range []string{".env", "compose.yml", "extended.yml", "compose.override.yml", "extra.yml", "parent", "symlink", "cert", "admins.json", "ancestor"} {
		t.Run(name, func(t *testing.T) {
			roleName := "monitor"
			if name == "admins.json" {
				roleName = "panel"
			}
			in := reviewRole(t, roleName)
			path := filepath.Join(in.Dir, name)
			switch name {
			case "parent", "symlink", "extra.yml":
				folder := t.TempDir()
				path = filepath.Join(folder, "extra.yml")
				if err := os.WriteFile(path, []byte("services: {}\n"), 0600); err != nil {
					t.Fatal(err)
				}
				if name == "parent" {
					if err := os.Chmod(folder, 0777); err != nil {
						t.Fatal(err)
					}
				} else if name == "symlink" {
					link := filepath.Join(in.Dir, "link")
					if err := os.Symlink(folder, link); err != nil {
						t.Fatal(err)
					}
					path = filepath.Join(link, "extra.yml")
				} else if err := os.Chmod(path, 0666); err != nil {
					t.Fatal(err)
				}
				in.Env.Set(keyComposeFile, "compose.yml:"+path)
				if err := writeEnv(in.Dir, in.Role, in.Env); err != nil {
					t.Fatal(err)
				}
			case "ancestor":
				root := t.TempDir()
				dir := filepath.Join(root, "safe", "sylph-monitor")
				if err := os.MkdirAll(dir, 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(root, 0777); err != nil {
					t.Fatal(err)
				}
				in.Dir = dir
			default:
				if name == "cert" {
					if _, err := writeCerts(in.Dir, newBundle(t, "monitor", "monitor")); err != nil {
						t.Fatal(err)
					}
					path = filepath.Join(in.Dir, "certs", "key.pem")
				}
				if !exists(path) {
					if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.Chmod(path, 0666); err != nil {
					t.Fatal(err)
				}
			}
			old := compose.Exec
			defer func() { compose.Exec = old }()
			compose.Exec = func(ctx context.Context, d string, args ...string) ([]byte, error) {
				if d != "" {
					t.Fatalf("untrusted configuration reached %v", args)
				}
				return nil, nil
			}
			if name != "ancestor" {
				if _, err := findRoles(t.Context(), in.Dir); err == nil {
					t.Error("discovered unsafe role")
				}
			}
			if err := changeRole(t.Context(), &ui.UI{Out: io.Discard}, in, nil, func() error { t.Fatal("applied unsafe role"); return nil }); err == nil {
				t.Fatal("accepted unsafe config")
			}
		})
	}
}

func TestMonitoringInstallStoppedMonitor(t *testing.T) {
	in := reviewRole(t, "monitor")
	old := compose.Exec
	defer func() { compose.Exec = old }()
	var resumed []string
	compose.Exec = func(ctx context.Context, d string, args ...string) ([]byte, error) {
		switch args[1] {
		case "ps":
			return []byte(`[{"ID":"1","Service":"monitor","State":"exited"},{"ID":"2","Service":"vm","State":"running"},{"ID":"3","Service":"vl","State":"running"}]`), nil
		case "up", "start":
			resumed = args
		}
		return nil, nil
	}
	failed := errors.New("failed after compose up")
	err := changeRole(t.Context(), &ui.UI{Out: io.Discard}, in, nil, func() error { return failed })
	if !errors.Is(err, failed) || !slices.Contains(resumed, "vm") || !slices.Contains(resumed, "vl") || slices.Contains(resumed, "monitor") || !slices.Contains(resumed, "--no-deps") {
		t.Fatalf("unsafe rollback %v: %v", resumed, err)
	}
}

func TestMonitoringInstallCertTreeRollback(t *testing.T) {
	in := reviewRole(t, "monitor")
	before := newBundle(t, "monitor", "monitor")
	if _, err := writeCerts(in.Dir, before); err != nil {
		t.Fatal(err)
	}
	certs := filepath.Join(in.Dir, "certs")
	prev, err := os.Stat(certs)
	if err != nil {
		t.Fatal(err)
	}
	old := compose.Exec
	defer func() { compose.Exec = old }()
	replaced := false
	compose.Exec = func(ctx context.Context, d string, args ...string) ([]byte, error) {
		if args[1] == "pull" {
			st, err := os.Stat(certs)
			if err != nil {
				t.Fatal(err)
			}
			replaced = !os.SameFile(prev, st)
			return nil, errors.New("disk full")
		}
		return nil, nil
	}
	p := plan{r: in.Role, dir: in.Dir, env: in.Env, newBundle: newBundle(t, "monitor", "monitor")}
	u := &ui.UI{Out: io.Discard}
	err = changeRole(t.Context(), u, in, p.newBundle, func() error { return p.apply(t.Context(), u, wizardFor(u), false) })
	st, statErr := os.Stat(certs)
	if err == nil || !replaced || statErr != nil || !os.SameFile(prev, st) {
		t.Fatalf("previous tree not exchanged back: %v", err)
	}
	for path, data := range before.Files {
		if !sameFile(filepath.Join(certs, path), data) {
			t.Fatalf("lost %s", path)
		}
	}
}

func TestMonitoringInstallConsent(t *testing.T) {
	r, _ := role.Get("core")
	env, _, _ := r.Defaults()
	env.Set(role.KeyPassword, strings.Repeat("x", 20))
	env.Set("SYLPH_WATCH_ENABLED", "true")
	if len(r.Validate(env)) == 0 {
		t.Fatal("empty watch URL")
	}
	env.Set("SYLPH_WATCH_URL", "https://monitor.example:9443")
	if err := validateMonitoring(r, env, []bundle.Leaf{{Path: "core/cert.pem"}}); err == nil {
		t.Fatal("legacy core bundle")
	}
	env.Set("SYLPH_WATCH_CHAT_IDS", "11")
	if len(r.Validate(env)) == 0 {
		t.Fatal("partial bot consent")
	}
	env.Set("SYLPH_WATCH_BOT_TOKEN", "123456789:AAEabcdefghijklmnopqrstuvwxyz012345")
	next, err := updatedEnv(&ui.UI{Out: io.Discard}, installed{r, t.TempDir(), env}, "next")
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range env.Keys() {
		if key != role.KeyVersion && next.Get(key) != env.Get(key) {
			t.Fatalf("update changed %s", key)
		}
	}
	r, _ = role.Get("monitor")
	env = envfile.New()
	env.Set("SYLPH_MONITOR_EXTENDED", "true")
	if err := validateMonitoring(r, env, []bundle.Leaf{{Path: "cert.pem"}}); err == nil {
		t.Fatal("legacy monitor bundle")
	}
}

func TestCollectorLifecycleIdentity(t *testing.T) {
	dir := t.TempDir()
	r, _ := role.Get("panel")
	env, _, _ := r.Defaults()
	env.Set(role.KeyVersion, "local")
	if _, err := writeDeployFiles(dir, r); err != nil {
		t.Fatal(err)
	}
	if err := writeEnv(dir, r, env); err != nil {
		t.Fatal(err)
	}
	labels := map[string]string{"com.docker.compose.project": "sylph-panel", "com.docker.compose.service": "panel", "com.docker.compose.project.working_dir": dir, "com.docker.compose.project.config_files": filepath.Join(dir, "compose.yml"), "com.docker.compose.container-number": "1", "com.docker.compose.oneoff": "False", "io.sylph.logs": "true"}
	id, image, name := strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64), "/sylph-panel-panel-1"
	pin := image
	collector := t.TempDir()
	cr, _ := role.Get("collector")
	ce, _, _ := cr.Defaults()
	if _, err := writeDeployFiles(collector, cr); err != nil {
		t.Fatal(err)
	}
	if err := writeEnv(collector, cr, ce); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(collector, "manifest"), 0755); err != nil {
		t.Fatal(err)
	}
	old := compose.Exec
	defer func() { compose.Exec = old }()
	compose.Exec = func(ctx context.Context, d string, args ...string) ([]byte, error) {
		if strings.Join(args, " ") == "compose ls -a --format json" {
			return []byte(fmt.Sprintf(`[{"Name":"sylph-panel","ConfigFiles":"%s/compose.yml"},{"Name":"sylph-collector","ConfigFiles":"%s/compose.yml"}]`, dir, collector)), nil
		}
		if args[0] == "image" && args[len(args)-1] == "ghcr.io/itg-labs/sylph-panel:local" {
			return []byte(pin), nil
		}
		if args[0] != "container" || args[len(args)-1] != "sylph-panel-panel-1" {
			return nil, errors.New("unexpected lookup")
		}
		data, _ := json.Marshal(labels)
		return []byte(strings.Join([]string{id, image, name, string(data)}, "\n")), nil
	}
	lookup := func() string { return trustedInstance(t.Context(), installed{r, dir, env}, "panel").Instance }
	if lookup() != id {
		t.Fatal("missing installation")
	}
	refresh := func(want string) {
		t.Helper()
		if err := refreshManifest(t.Context(), collector, ""); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(collector, "manifest", "installed.json")
		st, err := os.Stat(path)
		if err != nil || st.Mode().Perm() != 0444 {
			t.Fatal("manifest must be readable, immutable to both readers")
		}
		var m manifest
		data, err := os.ReadFile(path)
		if err != nil || json.Unmarshal(data, &m) != nil || m.Version != 1 || !m.Logs {
			t.Fatal("missing manifest")
		}
		if want == "" {
			if len(m.Containers) != 0 {
				t.Fatal("untrusted replacement persisted")
			}
			return
		}
		if len(m.Containers) != 1 || m.Containers[0].Instance != want {
			t.Fatal("wrong manifest instance")
		}
	}
	refresh(id)
	id = strings.Repeat("c", 64)
	refresh(id)
	if lookup() != id {
		t.Fatal("stale replacement")
	}
	name = "/copy"
	refresh("")
	if lookup() != "" {
		t.Fatal("copied labels")
	}
	name = "/sylph-panel-panel-1"
	for k, v := range labels {
		labels[k] = v + "x"
		if lookup() != "" {
			t.Fatalf("ignored %s", k)
		}
		labels[k] = v
	}
	pin = "sha256:" + strings.Repeat("d", 64)
	if lookup() != "" {
		t.Fatal("untrusted image")
	}
	pin = image
	if err := os.Chmod(dir, 0777); err != nil {
		t.Fatal(err)
	}
	if lookup() != "" {
		t.Fatal("untrusted role directory")
	}
}

func TestMonitoringInstallStagedOffline(t *testing.T) {
	dir := t.TempDir()
	r, _ := role.Get("monitor")
	env, _, _ := r.Defaults()
	env.Set("SYLPH_MONITOR_BOT_TOKEN", "synthetic")
	env.Set("SYLPH_MONITOR_CHAT_IDS", "11")
	env.Set("SYLPH_CORE_URL", "https://core.example.com")
	env.Set("SYLPH_MONITOR_EXTENDED", "true")
	env.Set(role.KeyVersion, "vmcheck")
	if err := os.WriteFile(filepath.Join(dir, operatorOverride), []byte("services:\n  perms:\n    image: alpine:3.25.1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	stage, files, err := stageRole(installed{r, dir, env}, env.Clone())
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(stage)
	if _, err := writeDeployFiles(dir, r); err != nil {
		t.Fatal(err)
	}
	if err := prepareCompose(dir, dir, r, env); err != nil {
		t.Fatal(err)
	}
	if err := writeEnv(dir, r, env); err != nil {
		t.Fatal(err)
	}
	real := compose.Exec
	defer func() { compose.Exec = real }()
	var refs []string
	compose.Exec = func(ctx context.Context, dir string, args ...string) ([]byte, error) {
		switch {
		case slices.Contains(args, "--images"):
			return real(ctx, dir, args...)
		case args[0] == "image":
			refs = append(refs, args[len(args)-1])
			return nil, nil
		}
		t.Fatalf("unexpected docker operation %v", args)
		return nil, nil
	}
	ctx := compose.Offline(t.Context())
	if err := compose.PullFiles(ctx, files); err != nil {
		t.Fatal(err)
	}
	planned := slices.Clone(refs)
	refs = nil
	if err := compose.Pull(ctx, dir); err != nil {
		t.Fatal(err)
	}
	slices.Sort(refs)
	slices.Sort(planned)
	if !slices.Equal(refs, planned) || len(refs) != 4 || !slices.Contains(refs, "ghcr.io/itg-labs/sylph-monitor:vmcheck") || !slices.Contains(refs, "alpine:3.25.1") {
		t.Fatalf("images mismatch: %v %v", refs, planned)
	}
}

func TestMonitoringInstallOldModeRollback(t *testing.T) {
	dir := t.TempDir()
	r, _ := role.Get("monitor")
	env, _, _ := r.Defaults()
	env.Set(role.KeyVersion, "old")
	env.Delete("SYLPH_MONITOR_EXTENDED")
	env.Set("SYLPH_MONITOR_BOT_TOKEN", "123456789:AAEabcdefghijklmnopqrstuvwxyz012345")
	env.Set("SYLPH_MONITOR_CHAT_IDS", "11")
	env.Set("SYLPH_MONITOR_INTERVAL", "3m")
	env.Set("SYLPH_CORE_URL", "https://core.example.com")
	if err := os.WriteFile(filepath.Join(dir, "compose.yml"), []byte("name: sylph-monitor\nservices: {}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	raw, err := envfile.Render(nil, env)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".env"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	u := &ui.UI{Out: io.Discard}
	in := installed{r, dir, env}
	next, err := updatedEnv(u, in, "bad")
	if err != nil || extended(next) || next.Get("SYLPH_MONITOR_INTERVAL") != "3m" || next.Get("SYLPH_MONITOR_BOT_TOKEN") != env.Get("SYLPH_MONITOR_BOT_TOKEN") {
		t.Fatal("old parameters lost")
	}
	before := compose.Exec
	defer func() { compose.Exec = before }()
	running, attempts := true, 0
	compose.Exec = func(ctx context.Context, d string, args ...string) ([]byte, error) {
		switch strings.Join(args, " ") {
		case "compose ps -a --format json":
			return []byte(`{"ID":"123","Service":"monitor","State":"running"}`), nil
		case "compose stop monitor", "compose stop":
			running = false
		case "compose up -d --remove-orphans", "compose up -d --no-deps --pull never -- monitor":
			if running {
				t.Fatal("two pollers")
			}
			attempts++
			now, err := readEnv(dir)
			if err != nil {
				t.Fatal(err)
			}
			if now.Get(role.KeyVersion) == "bad" {
				return nil, errors.New("bad image")
			}
			running = true
		}
		return nil, nil
	}
	if err := applyUpdate(t.Context(), u, &rolePlan{in: in, env: next}, "bad"); err == nil {
		t.Fatal("ignored startup failure")
	}
	if !running || attempts != 2 || !sameFile(filepath.Join(dir, ".env"), raw) || exists(filepath.Join(dir, "extended.yml")) {
		t.Fatal("failed to restore old installation")
	}
}

func TestMonitoringInstallUpdateTrust(t *testing.T) {
	for _, name := range []string{"monitor", "core"} {
		r, _ := role.Get(name)
		env, _, _ := r.Defaults()
		if name == "monitor" {
			env.Set("SYLPH_MONITOR_EXTENDED", "true")
		} else {
			env.Set("SYLPH_WATCH_ENABLED", "true")
		}
		dir := t.TempDir()
		if _, err := writeCerts(dir, newBundle(t, name, name)); err != nil {
			t.Fatal(err)
		}
		if err := installedTrust(installed{r, dir, env}); err == nil {
			t.Fatalf("%s: started extended mode on legacy credentials", name)
		}
	}
}

func TestCollectorLifecycle(t *testing.T) {
	r, err := role.Get("collector")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for range 2 {
		if _, err := writeDeployFiles(dir, r); err != nil {
			t.Fatal(err)
		}
		env, _, err := r.Defaults()
		if err != nil {
			t.Fatal(err)
		}
		if err := writeEnv(dir, r, env); err != nil {
			t.Fatal(err)
		}
	}
	fakeDocker(t, map[string]string{"compose ls -a --format json": strings.ReplaceAll(`[{"Name":"sylph-collector","ConfigFiles":"DIR/compose.yml"},{"Name":"sylph-collector","ConfigFiles":"DIR/compose.yml"}]`, "DIR", dir)})
	roles, err := findRoles(t.Context(), "")
	if installTwiceCount := len(roles); err != nil || installTwiceCount != 1 {
		t.Fatal("duplicate install")
	}
	if err := cmdCollector(t.Context(), &ui.UI{Out: io.Discard}, []string{"remove", "collector", "--dir", dir}); err == nil {
		t.Fatal("removed without confirmation")
	}
	if !exists(filepath.Join(dir, ".env")) || !exists(filepath.Join(dir, "compose.yml")) {
		t.Fatal("lost cancelled removal")
	}
	if err := checkBinding(true, "https://old:9443", "https://new:9443", false); err == nil {
		t.Fatal("rebind without consent")
	}
	data, err := hostSources(dir, "../../etc")
	if err == nil || data != nil {
		t.Fatal("host path injection")
	}
	data, err = hostSources(dir, "missing0")
	if err != nil || strings.Contains(string(data), "missing0") || strings.Contains(string(data), "/host/proc/1") {
		t.Fatal("unavailable source exposed")
	}
}

func TestCollectorLifecycleSavedBinding(t *testing.T) {
	dir, err := os.MkdirTemp(".", ".retained-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	dir, err = filepath.Abs(dir)
	if err != nil {
		t.Fatal(err)
	}
	r, _ := role.Get("collector")
	env, _, _ := r.Defaults()
	env.Set("SYLPH_MONITOR_URL", "https://monitor.example:9443")
	env.Set("SYLPH_CA_FINGERPRINT", strings.Repeat("AB:", 31)+"AB")
	env.Set("SYLPH_COLLECTOR_LOGS", "false")
	if _, err := writeDeployFiles(dir, r); err != nil {
		t.Fatal(err)
	}
	if err := writeEnv(dir, r, env); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"binding/spool", "manifest", "socket"} {
		if err := os.MkdirAll(filepath.Join(dir, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	packet := filepath.Join(dir, "binding", "spool", "pending")
	if err := os.WriteFile(packet, []byte("pending"), 0600); err != nil {
		t.Fatal(err)
	}
	u := &ui.UI{Out: io.Discard}
	old := compose.Exec
	defer func() { compose.Exec = old }()
	downs := 0
	compose.Exec = func(ctx context.Context, d string, args ...string) ([]byte, error) {
		if d != dir || strings.Join(args, " ") != "compose down" {
			t.Fatalf("unexpected %s %v", d, args)
		}
		downs++
		return nil, nil
	}
	if err := installCollector(t.Context(), u, dir, "new", collectorOptions{rebind: true}, true); err == nil || !strings.Contains(err.Error(), "подтверждение") {
		t.Fatalf("implicit queue loss: %v", err)
	}
	if downs != 0 || !sameFile(packet, []byte("pending")) {
		t.Fatal("cancelled rebind changed queue")
	}
	if err := removeCollector(t.Context(), u, installed{r, dir, env}, true, false); err != nil {
		t.Fatal(err)
	}
	retained, err := readEnv(filepath.Join(dir, "binding"))
	if err != nil || retained.Get("SYLPH_COLLECTOR_LOGS") != "false" || downs != 1 || !sameFile(packet, []byte("pending")) || exists(filepath.Join(dir, "compose.yml")) {
		t.Fatal("lost retained settings")
	}
	if err := checkInstallDir(dir, r); err != nil {
		t.Fatalf("cannot reinstall in custom directory: %v", err)
	}
	other, _ := role.Get("panel")
	if err := checkInstallDir(dir, other); err == nil {
		t.Fatal("overwriting saved Collector")
	}
}

func TestCollectorLifecycleBeforeStart(t *testing.T) {
	dir := t.TempDir()
	r, _ := role.Get("collector")
	env, _, _ := r.Defaults()
	if _, err := writeDeployFiles(dir, r); err != nil {
		t.Fatal(err)
	}
	if err := writeEnv(dir, r, env); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "manifest"), 0755); err != nil {
		t.Fatal(err)
	}
	fakeDocker(t, map[string]string{})
	if err := prepareCollectorStart(t.Context(), installed{r, dir, env}); err != nil {
		t.Fatal(err)
	}
	var m manifest
	data, err := os.ReadFile(filepath.Join(dir, "manifest", "installed.json"))
	if err != nil || json.Unmarshal(data, &m) != nil || !m.Logs || len(m.Containers) != 0 {
		t.Fatal("missing policy before sender starts")
	}
}

func TestCollectorLifecycleComposeFiles(t *testing.T) {
	dir := t.TempDir()
	r, _ := role.Get("collector")
	env, _, _ := r.Defaults()
	env.Set(role.KeyVersion, "guest")
	env.Set("SYLPH_DOCKER_GID", "996")
	env.Set("SYLPH_INTERFACES", "missing0")
	if err := os.Mkdir(filepath.Join(dir, "sample"), 0755); err != nil {
		t.Fatal(err)
	}
	data, err := hostSources(dir, "missing0")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "host.yml"), data, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := writeDeployFiles(dir, r); err != nil {
		t.Fatal(err)
	}
	if err := writeEnv(dir, r, env); err != nil {
		t.Fatal(err)
	}
	out, err := compose.Exec(t.Context(), dir, "compose", "config", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Services map[string]struct {
			Command []string
			Volumes []struct {
				Source, Target string
				ReadOnly       bool `json:"read_only"`
			}
		}
	}
	if err := json.Unmarshal(out, &cfg); err != nil {
		t.Fatal(err)
	}
	s := cfg.Services["collector"]
	if !slices.Equal(s.Command, []string{"run", "-interfaces=missing0", "-filesystems=root"}) || len(cfg.Services["adapter"].Volumes) != 3 {
		t.Fatal("generated compose changed the adapter or collection options")
	}
	found := false
	for _, v := range s.Volumes {
		if strings.HasPrefix(v.Target, "/host/") && !v.ReadOnly {
			t.Fatal("writable host source")
		}
		if v.Target == "/host/proc/stat" && v.Source == "/proc/stat" {
			found = true
		}
	}
	if !found {
		t.Fatal("missing host overlay")
	}
}

func TestMonitoringInstallNoSilentDowngrade(t *testing.T) {
	dir := t.TempDir()
	r, _ := role.Get("monitor")
	env, _, _ := r.Defaults()
	env.Set(role.KeyVersion, "1.2.0")
	env.Set("SYLPH_MONITOR_EXTENDED", "true")
	if _, err := writeDeployFiles(dir, r); err != nil {
		t.Fatal(err)
	}
	if err := writeEnv(dir, r, env); err != nil {
		t.Fatal(err)
	}
	p := plan{r: r, dir: dir}
	if err := p.load("1.1.0"); err == nil || !strings.Contains(err.Error(), "monitor legacy") {
		t.Fatalf("reinstall bypassed export: %v", err)
	}
}

func TestMonitoringInstallRestoreFailure(t *testing.T) {
	old := compose.Exec
	defer func() { compose.Exec = old }()
	var calls []string
	compose.Exec = func(ctx context.Context, dir string, args ...string) ([]byte, error) {
		if args[0] == "run" {
			calls = append(calls, "restore")
			return nil, errors.New("invalid database")
		}
		calls = append(calls, strings.Join(args, " "))
		if args[1] == "ps" {
			return []byte(`{"ID":"123","Service":"monitor","State":"running"}`), nil
		}
		return nil, nil
	}
	job := &offlineJob{image: "local", op: "restore", reg: "/registry", stage: "/stage"}
	if err := job.runStopped(t.Context(), t.TempDir()); err == nil || !strings.Contains(err.Error(), "остановленной") {
		t.Fatal("missing recovery guidance")
	}
	if !slices.Equal(calls[len(calls)-2:], []string{"compose stop monitor", "restore"}) {
		t.Fatalf("unsafe restart %v", calls)
	}
}

func TestMonitorReenableImportsAfterStop(t *testing.T) {
	dir := t.TempDir()
	r, _ := role.Get("monitor")
	env, _, _ := r.Defaults()
	env.Set(role.KeyVersion, "legacy")
	next := env.Clone()
	next.Set(role.KeyVersion, "next")
	next.Set("SYLPH_MONITOR_EXTENDED", "true")
	reg := registryDir(dir)
	if err := os.MkdirAll(reg, 0700); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() == 0 {
		if err := os.Chown(reg, 65532, 65532); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(reg, "registry.db"), make([]byte, 4096), 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(monitorData(dir), "state.json")
	before := compose.Exec
	defer func() { compose.Exec = before }()
	stopped, imports := false, 0
	failed := errors.New("invalid legacy state")
	compose.Exec = func(ctx context.Context, d string, args ...string) ([]byte, error) {
		switch args[0] {
		case "image":
			return nil, nil
		case "compose":
			if strings.Join(args, " ") != "compose stop monitor" {
				t.Fatal(args)
			}
			return nil, os.WriteFile(path, []byte(`{"current":true}`), 0600)
		case "run":
			if !stopped || !slices.Contains(args, "import-legacy") || !slices.Contains(args, "ghcr.io/itg-labs/sylph-monitor:next") {
				t.Fatal(args)
			}
			for _, arg := range args {
				if stage, ok := strings.CutSuffix(arg, ",dst=/offline,readonly"); ok {
					if !sameFile(filepath.Join(strings.TrimPrefix(stage, "type=bind,src="), "file"), []byte(`{"current":true}`)) {
						t.Fatal("wrong state")
					}
					imports++
					return nil, failed
				}
			}
		}
		t.Fatal(args)
		return nil, nil
	}
	err := prepareMonitorChange(t.Context(), &ui.UI{Out: io.Discard}, installed{r, dir, env}, next, &stopped)
	if os.Geteuid() != 0 {
		if err == nil || imports != 0 {
			t.Fatal("accepted unprivileged registry transition", err)
		}
		return
	}
	if !errors.Is(err, failed) || imports != 1 {
		t.Fatal("started with stale registry", err, imports)
	}
	old := installed{r, dir, next}
	attempted := installed{r, dir, env}
	exported, err := readLegacyState(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := rollbackMonitorState(t.Context(), old, attempted, exported); err != nil || imports != 1 {
		t.Fatal("unchanged export replaced pending deliveries", err)
	}
	if err := os.WriteFile(path, []byte(`{"current":true} `), 0600); err != nil {
		t.Fatal(err)
	}
	compose.Exec = func(ctx context.Context, d string, args ...string) ([]byte, error) {
		if args[0] == "image" {
			return nil, nil
		}
		if args[0] != "run" || !slices.Contains(args, "ghcr.io/itg-labs/sylph-monitor:next") {
			t.Fatal(args)
		}
		if slices.Contains(args, "import-legacy") {
			return nil, failed
		}
		if slices.Contains(args, "export-legacy") {
			for _, arg := range args {
				if stage, ok := strings.CutSuffix(arg, ",dst=/offline"); ok {
					return nil, os.WriteFile(filepath.Join(strings.TrimPrefix(stage, "type=bind,src="), "file"), []byte("latest"), 0600)
				}
			}
		}
		t.Fatal(args)
		return nil, nil
	}
	if err := rollbackMonitorState(t.Context(), old, attempted, exported); !errors.Is(err, failed) {
		t.Fatal("ignored state change during failed switch", err)
	}
	if err := rollbackMonitorState(t.Context(), attempted, old, nil); err != nil || !sameFile(path, []byte("latest")) {
		t.Fatal("rollback resumed legacy with old state", err)
	}
}

func TestMonitoringInstallRecovery(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "standalone")
	if err := os.WriteFile(path, make([]byte, 4096), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := backupSource(path); err == nil {
		t.Fatal("accepted invalid backup")
	}
	data := make([]byte, 4096)
	copy(data, "SQLite format 3\x00")
	data[16], data[31] = 16, 1
	copy(data[68:], "SYLB")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := backupSource(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+"-wal", nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := backupSource(path); err == nil {
		t.Fatal("accepted live sidecars")
	}
	old := compose.Exec
	defer func() { compose.Exec = old }()
	var got string
	compose.Exec = func(ctx context.Context, dir string, args ...string) ([]byte, error) {
		got = strings.Join(args, " ")
		return nil, nil
	}
	if err := offlineRun(t.Context(), "local", "restore", dir, dir); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"--network none", "--user 65532:65532", "--read-only", "--cap-drop ALL", "--security-opt no-new-privileges", "restore -dir /registry /offline/file", "readonly"} {
		if !strings.Contains(got, s) {
			t.Fatalf("missing %s", s)
		}
	}
	if strings.Contains(got, "/certs") || strings.Contains(got, ".env") {
		t.Fatal("exposed credentials")
	}
}

func TestMonitoringInstallAtomicCredentials(t *testing.T) {
	dir := t.TempDir()
	initial := newBundle(t, "monitor", "monitor")
	if _, err := writeCerts(dir, initial); err != nil {
		t.Fatal(err)
	}
	certs := filepath.Join(dir, "certs")
	if err := os.WriteFile(filepath.Join(certs, "server"), []byte("conflict"), 0600); err != nil {
		t.Fatal(err)
	}
	next := newBundle(t, "monitor", "monitor")
	next.Files["server/cert.pem"] = []byte("fixture")
	if _, err := writeCerts(dir, next); err == nil {
		t.Fatal("did not detect blocked credential path")
	}
	for _, name := range []string{"ca.pem", "cert.pem", "key.pem"} {
		if !sameFile(filepath.Join(certs, name), initial.Files[name]) {
			t.Fatalf("partial credential update: %s", name)
		}
	}
}

func TestMonitoringInstallOlderCompose(t *testing.T) {
	dir := t.TempDir()
	r, _ := role.Get("monitor")
	env, _, _ := r.Defaults()
	env.Set("SYLPH_MONITOR_BOT_TOKEN", "synthetic")
	env.Set("SYLPH_MONITOR_CHAT_IDS", "1")
	env.Set("SYLPH_CORE_URL", "https://core.example.com")
	env.Set("SYLPH_MONITOR_EXTENDED", "true")
	if _, err := writeDeployFiles(dir, r); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COMPOSE_FILE", "untrusted.yml")
	t.Setenv("SYLPH_VERSION", "wrong")
	for _, enabled := range []bool{true, false} {
		if !enabled {
			env.Set("SYLPH_MONITOR_EXTENDED", "false")
			env.Set("COMPOSE_FILE", "compose.yml:extended.yml")
		}
		if err := writeEnv(dir, r, env); err != nil {
			t.Fatal(err)
		}
		svcs, err := compose.Services(t.Context(), dir)
		if err != nil {
			t.Fatal(err)
		}
		if slices.ContainsFunc(svcs, func(s compose.Service) bool { return s.Name == "vm" }) != enabled {
			t.Fatalf("older installation: extended=%t, services=%v", enabled, svcs)
		}
	}
}

func TestMonitoringInstallRejectSymlink(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	b := newBundle(t, "monitor", "monitor")
	if _, err := writeCerts(dir, b); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "certs", "server")); err != nil {
		t.Fatal(err)
	}
	b.Files["server/key.pem"] = []byte("synthetic")
	if _, err := writeCerts(dir, b); err == nil || exists(filepath.Join(outside, "key.pem")) {
		t.Fatal("followed cert symlink")
	}
}

func TestCollectorLifecycleSwap(t *testing.T) {
	root := t.TempDir()
	binding, staged := filepath.Join(root, "binding"), filepath.Join(root, "new")
	for _, d := range []string{binding, staged} {
		if err := os.Mkdir(d, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "key"), []byte(d), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := swapBinding(binding, staged, true); err != nil {
		t.Fatal(err)
	}
	if !sameFile(filepath.Join(binding, "key"), []byte(staged)) || !sameFile(filepath.Join(staged, "key"), []byte(binding)) {
		t.Fatal("missing swapped binding")
	}
	if err := swapBinding(binding, staged, true); err != nil {
		t.Fatal(err)
	}
	if !sameFile(filepath.Join(binding, "key"), []byte(binding)) {
		t.Fatal("failed rollback")
	}
}

func TestCollectorLifecycleApprovedRetry(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprint(existing), func(t *testing.T) {
			dir := t.TempDir()
			live := filepath.Join(dir, "binding")
			private, err := os.MkdirTemp(dir, ".sylph-binding-")
			if err != nil {
				t.Fatal(err)
			}
			next := filepath.Join(private, "binding")
			seed := func(root, key string) {
				if err := os.MkdirAll(filepath.Join(root, "keys"), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, "keys", "current"), []byte(key), 0600); err != nil {
					t.Fatal(err)
				}
			}
			seed(next, "approved-canary")
			if existing {
				seed(live, "old-canary")
			}
			var out bytes.Buffer
			u := &ui.UI{Out: &out}
			sentinel := errors.New("failed startup")
			err = activateBinding(u, dir, private, existing, func() error {
				if !sameFile(filepath.Join(live, "keys", "current"), []byte("approved-canary")) {
					t.Fatal("did not activate")
				}
				return shown(sentinel)
			})
			if !errors.Is(err, sentinel) || !strings.Contains(out.String(), private) || strings.Contains(out.String(), "canary") {
				t.Fatalf("missing private retry instructions: %v", err)
			}
			if !sameFile(filepath.Join(next, "keys", "current"), []byte("approved-canary")) {
				t.Fatal("lost approval")
			}
			if exists(live) != existing || existing && !sameFile(filepath.Join(live, "keys", "current"), []byte("old-canary")) {
				t.Fatal("lost original")
			}
			retry, err := retryDir(dir, filepath.Base(private))
			if err != nil || retry != private {
				t.Fatal("cannot retry")
			}
			if err := activateBinding(u, dir, retry, existing, func() error { return nil }); err != nil {
				t.Fatal(err)
			}
			if exists(private) || !sameFile(filepath.Join(live, "keys", "current"), []byte("approved-canary")) {
				t.Fatal("retry failed")
			}
		})
	}
}

func TestCollectorLifecycleUnsafeRetry(t *testing.T) {
	dir := t.TempDir()
	foreign := t.TempDir()
	link := filepath.Join(dir, ".sylph-binding-123")
	if err := os.Symlink(foreign, link); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{filepath.Base(link), foreign, "../.sylph-binding-123", "binding", ".sylph-binding-123/binding"} {
		if _, err := retryDir(dir, name); err == nil {
			t.Fatalf("accepted %q", name)
		}
	}
}

func TestCollectorLifecycleRetryAfterRevocation(t *testing.T) {
	in := reviewRole(t, "collector")
	root, err := mtls.NewCA("test root", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	issuer, err := mtls.NewCA("test collector", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	pin, err := telemetry.Fingerprint(root.Cert.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	const host = "01234567-1234-4567-89ab-000000000003"
	cfg := telemetry.Enrollment{URL: "https://monitor.example:9443", ServerName: bundle.MonitorServerName, RootFingerprint: pin}
	in.Env.Set("SYLPH_MONITOR_URL", cfg.URL)
	in.Env.Set("SYLPH_CA_FINGERPRINT", pin)
	in.Env.Set("SYLPH_COLLECTOR_HOST_ID", host)
	in.Env.Set("SYLPH_COLLECTOR_LOGS", "false")
	leaf, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now().UTC().Truncate(time.Second).Add(-time.Minute)
	tmpl := &x509.Certificate{
		Subject:      pkix.Name{CommonName: host, SerialNumber: "3", OrganizationalUnit: []string{"collector"}},
		SerialNumber: big.NewInt(3), NotBefore: start, NotAfter: start.Add(7 * 24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, issuer.Cert, leaf.Public(), issuer.Key)
	if err != nil {
		t.Fatal(err)
	}
	key, err := mtls.EncodeKeyPEM(leaf)
	if err != nil {
		t.Fatal(err)
	}
	cred := telemetry.Credential{HostID: host, Generation: 3, CertPEM: mtls.EncodeCertPEM(&x509.Certificate{Raw: der}), IssuerPEM: mtls.EncodeCertPEM(issuer.Cert), ExpiresAt: tmpl.NotAfter}
	data, err := json.Marshal(map[string]any{"Config": cfg, "RootPEM": mtls.EncodeCertPEM(root.Cert), "KeyPEM": key, "Credential": cred})
	if err != nil {
		t.Fatal(err)
	}
	private, err := os.MkdirTemp(in.Dir, ".sylph-binding-")
	if err != nil {
		t.Fatal(err)
	}
	next := filepath.Join(private, "binding")
	old := filepath.Join(in.Dir, "binding")
	for _, path := range []string{old, next} {
		keys := filepath.Join(path, "keys")
		if err := os.MkdirAll(filepath.Join(keys, "v-generation"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(keys, "current"), []byte("v-generation"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(next, "keys", "v-generation", "bundle.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeEnv(next, in.Role, in.Env); err != nil {
		t.Fatal(err)
	}
	if installedTrust(in) == nil {
		t.Fatal("old credential already removed")
	}
	u := &ui.UI{Out: io.Discard}
	o := collectorOptions{rebind: true, discard: true, host: host, retry: filepath.Base(private), url: cfg.URL, pin: pin}
	in.Env.Set("SYLPH_COLLECTOR_LOGS", "true")
	if err := selectBinding(u, old, private, true, in.Env, &o); err != nil {
		t.Fatal(err)
	}
	if in.Env.Get("SYLPH_COLLECTOR_LOGS") != "false" {
		t.Fatal("retry restored logs")
	}
	if err := activateBinding(u, in.Dir, private, true, func() error { return installedTrust(in) }); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"SYLPH_MONITOR_URL", "SYLPH_MONITOR_SERVER_NAME", "SYLPH_CA_FINGERPRINT", "SYLPH_COLLECTOR_HOST_ID"} {
		edited := in.Env.Clone()
		edited.Set(key, "changed")
		if err := selectBinding(u, old, "", true, edited, &collectorOptions{}); err == nil {
			t.Fatalf("reused edited %s", key)
		}
	}
}

func TestMonitoringInstallAppOwnership(t *testing.T) {
	for _, name := range []string{"node", "panel", "monitor"} {
		t.Run(name, func(t *testing.T) {
			in := reviewRole(t, name)
			certs := filepath.Join(in.Dir, "certs")
			if err := os.Mkdir(certs, 0700); err != nil {
				t.Fatal(err)
			}
			paths := []string{filepath.Join(certs, "key.pem")}
			uid := 65532
			if name == "node" {
				uid = 65533
			}
			if name == "panel" {
				paths = append(paths, filepath.Join(in.Dir, "admins.json"))
			}
			for _, p := range paths {
				if err := os.WriteFile(p, []byte("{}"), 0400); err != nil {
					t.Fatal(err)
				}
				if os.Geteuid() == 0 {
					if err := os.Chown(p, uid, 65532); err != nil {
						t.Fatal(err)
					}
				}
			}
			if os.Geteuid() == 0 {
				if err := os.Chown(certs, uid, 65532); err != nil {
					t.Fatal(err)
				}
			}
			if err := checkRoleInputs(in); err != nil {
				t.Fatal(err)
			}
			if os.Geteuid() == 0 {
				for _, p := range append(paths, filepath.Join(in.Dir, "compose.yml")) {
					if err := os.Chown(p, 22222, 22222); err != nil {
						t.Fatal(err)
					}
					if err := checkRoleInputs(in); err == nil {
						t.Fatalf("unexpected owner accepted: %s", p)
					}
					if err := os.Chown(p, 0, 0); err != nil {
						t.Fatal(err)
					}
				}
			}
		})
	}
}

func TestMonitoringInstallOverrideOnce(t *testing.T) {
	in := reviewRole(t, "monitor")
	override := "compose.override.yaml"
	if err := os.WriteFile(filepath.Join(in.Dir, override), []byte("services: {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := prepareCompose(in.Dir, in.Dir, in.Role, in.Env); err != nil {
			t.Fatal(err)
		}
		if got := in.Env.Get(keyComposeFile); got != "compose.yml:"+override {
			t.Fatalf("repeated override: %s", got)
		}
	}
}

func TestMonitoringInstallBundleTrust(t *testing.T) {
	in := reviewRole(t, "monitor")
	b := newBundle(t, "monitor", "monitor")
	path := filepath.Join(in.Dir, "monitor.sylph-certs")
	data, err := b.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadBundle(path, in.Role, role.DefaultCoreName, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0666); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadBundle(path, in.Role, role.DefaultCoreName, time.Now()); err == nil {
		t.Fatal("accepted writable certificate bundle")
	}
}
