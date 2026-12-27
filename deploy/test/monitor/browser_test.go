package acceptance

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ITG-Labs/sylph/services/panel"
)

func TestBrowserReport(t *testing.T) {
	const pass = `{"stats":{"expected":1},"suites":[{"specs":[{"title":"monitor live 390","tests":[{"results":[{"status":"passed"}]}]}]}]}`
	const name = "monitor live 390"
	if err := validateBrowser([]byte(pass), name); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		"{}",
		strings.Replace(pass, "passed", "skipped", 1),
		strings.Replace(pass, "390", "1440", 1),
		strings.Replace(pass, `"expected":1`, `"expected":1,"skipped":1`, 1),
		strings.Replace(pass, `"expected":1`, `"expected":2`, 1),
	} {
		if validateBrowser([]byte(bad), name) == nil {
			t.Fatal("accepted invalid browser selection", bad)
		}
	}
}

func (l *lab) startBrowserMonitor() {
	bin := l.bin
	l.bin += "/browser"
	l.startMonitor()
	l.bin = bin
}

func (l *lab) browser() {
	_, err := os.Stat(l.dir + "/isolated-dns")
	check(l.t, err)
	stop := l.collectors()
	for _, width := range []int{390, 1440} {
		var probe struct {
			ID      string
			Enabled bool
		}
		l.api("POST", "checks", map[string]any{
			"name": fmt.Sprintf("DNS-%d", width), "kind": "dns", "target": "catalog.test",
			"expected": "93.184.216.34", "interval_sec": 30, "timeout_sec": 5, "failures": 3, "enabled": true,
		}, 201, &probe)
		if !probe.Enabled || probe.ID == "" {
			l.t.Fatal("expected an enabled DNS check")
		}
		l.play("live", width)
		var page struct {
			Items []struct {
				ID       string
				Enabled  bool
				Revision int
				Signal   struct{ Status string }
			}
		}
		l.api("GET", "checks", nil, 200, &page)
		paused := false
		for _, item := range page.Items {
			if item.ID == probe.ID {
				paused = !item.Enabled && item.Revision == 2 && item.Signal.Status == "paused"
			}
		}
		if !paused {
			l.t.Fatal("pause did not persist for the original DNS check")
		}
		l.t.Logf("DNS-%d: enabled → PATCH → paused after reload, revision=2", width)
	}
	stop()
	l.t.Log("loggedInWithCoreDown=true")
	l.stop("monitor")
	l.startCore()
	for _, mode := range []string{"offline", "plain"} {
		for _, width := range []int{390, 1440} {
			l.play(mode, width)
		}
	}
}

func (l *lab) play(mode string, width int) {
	t := l.t
	name := fmt.Sprintf("monitor %s %d", mode, width)
	t.Log("Playwright:", name)
	account, password, _, err := panel.NewAdmin("operator")
	check(t, err)
	data, err := json.Marshal([]panel.AdminRecord{account})
	check(t, err)
	check(t, os.WriteFile(l.dir+"/admins.json", data, 0600))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	check(t, err)
	addr := ln.Addr().String()
	check(t, ln.Close())
	upstream := l.core
	var blocked atomic.Bool
	if mode == "offline" {
		target, err := url.Parse(l.core)
		check(t, err)
		proxy := httputil.NewSingleHostReverseProxy(target)
		proxy.Transport = &http.Transport{TLSClientConfig: l.clientTLS("panel", "core")}
		upstream = l.serveTLS("core", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/services/heartbeat" {
				blocked.Store(true)
				w.WriteHeader(503)
				return
			}
			proxy.ServeHTTP(w, r)
		}))
	}
	env := []string{"SYLPH_LISTEN=" + addr, "SYLPH_CORE_URL=" + upstream, "SYLPH_PANEL_ADMINS_FILE=admins.json"}
	if mode != "plain" {
		env = append(env, "SYLPH_MONITOR_URL="+l.monitor)
	}
	l.start("panel", env...)
	defer l.stop("panel")
	if mode == "offline" {
		wait(t, "Panel heartbeat failure", 10*time.Second, blocked.Load)
	}
	wait(t, "Panel", 20*time.Second, func() bool { status, _ := get(localHTTP, "http://"+addr+"/healthz"); return status == 200 })
	if mode == "live" {
		status, _ := get(localHTTP, "http://"+l.health+"/health")
		if status != 0 {
			t.Fatal("Core is still reachable")
		}
	}
	dir, err := os.MkdirTemp(l.dir, "exchange-")
	check(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "npm", "run", "e2e", "--", "monitor.spec.ts", "--reporter=json", "--output="+dir+"/results")
	cmd.Dir = "../../../services/panel/web"
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "PANEL_URL=http://" + addr, "PANEL_ADMIN=" + account.Name, "PANEL_PASSWORD=" + password, "PANEL_TOTP_SECRET=" + account.TOTPSecret,
		"LAB_MODE=" + mode, fmt.Sprintf("LAB_WIDTH=%d", width), "LAB_EXCHANGE=" + dir, "PLAYWRIGHT_JSON_OUTPUT_FILE=" + dir + "/report.json"}
	if channel := os.Getenv("PANEL_BROWSER_CHANNEL"); channel != "" {
		cmd.Env = append(cmd.Env, "PANEL_BROWSER_CHANNEL="+channel)
	}
	check(t, cmd.Start())
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var enrolled bool
	tick := time.NewTicker(150 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
			if mode != "live" || enrolled {
				continue
			}
			data, err := os.ReadFile(dir + "/invitation")
			var i invitation
			if err != nil || json.Unmarshal(data, &i) != nil {
				continue
			}
			if i.URL != l.monitor {
				t.Fatal("unexpected Monitor invitation")
			}
			check(t, l.claim(i, dir+"/keys", func(pin string) { check(t, os.WriteFile(dir+"/pin", []byte(pin), 0600)) }))
			enrolled = true
		case err := <-done:
			raw, readErr := os.ReadFile(dir + "/report.json")
			check(t, readErr)
			check(t, validateBrowser(raw, name))
			check(t, err)
			if enrolled != (mode == "live") {
				t.Fatal("wrong enrollment state", name)
			}
			t.Log("PASS", name)
			return
		}
	}
}

func validateBrowser(raw []byte, name string) error {
	var report struct {
		Stats  struct{ Expected, Skipped, Unexpected, Flaky int }
		Suites []struct {
			Specs []struct {
				Title string
				Tests []struct {
					Results []struct {
						Status string
						Error  struct{ Stack string }
					}
				}
			}
		}
	}
	if err := json.Unmarshal(raw, &report); err != nil {
		return err
	}
	if len(report.Suites) != 1 || len(report.Suites[0].Specs) != 1 {
		return fmt.Errorf("missing Playwright scenario: %s", name)
	}
	spec := report.Suites[0].Specs[0]
	if spec.Title != name || len(spec.Tests) != 1 || len(spec.Tests[0].Results) != 1 {
		return fmt.Errorf("incorrect Playwright selection: %s", name)
	}
	result := spec.Tests[0].Results[0]
	stats := report.Stats
	if result.Status != "passed" || stats.Expected != 1 || stats.Skipped != 0 || stats.Unexpected != 0 || stats.Flaky != 0 {
		locations := regexp.MustCompile(`monitor\.spec\.ts:\d+:\d+`).FindAllString(result.Error.Stack, 3)
		return fmt.Errorf("%s: %s (%+v) %v", name, result.Status, stats, locations)
	}
	return nil
}
