package subs

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ITG-Labs/sylph/pkg/apiclient"
	"github.com/ITG-Labs/sylph/pkg/logging"
	"github.com/ITG-Labs/sylph/pkg/mtls"
)

const liveTargetBody = "sylph-e2e-ok"

type liveEnv struct {
	panel  *apiclient.Client
	subs   string
	node   string
	target string
}

type liveUser struct {
	ID       int64  `json:"id"`
	SubToken string `json:"sub_token"`
}

func TestSubsLive(t *testing.T) {
	if os.Getenv("SYLPH_TEST_SUBS") == "" {
		t.Skip("SYLPH_TEST_SUBS not set, run make test-subs")
	}
	env := &liveEnv{
		panel:  livePanel(t, ""),
		subs:   os.Getenv("SYLPH_E2E_SUBS"),
		node:   os.Getenv("SYLPH_E2E_NODE"),
		target: "http://" + os.Getenv("SYLPH_E2E_TARGET") + "/",
	}
	serveLiveMaskSite(t)
	serveLiveTarget(t)
	ctx := context.Background()
	liveEventually(t, 60*time.Second, "core is up", func() error {
		_, err := env.panel.Health(ctx)
		return err
	})

	var node struct {
		ID int64 `json:"id"`
	}
	env.call(t, http.MethodPost, "/v1/admin/nodes", map[string]any{"cert_cn": "node-1", "name": "E2E", "address": env.node}, &node)
	var open, hidden struct {
		ID int64 `json:"id"`
	}
	env.call(t, http.MethodPost, fmt.Sprintf("/v1/admin/nodes/%d/inbounds", node.ID), map[string]any{
		"tag": "reality", "port": 443, "reality": map[string]any{"dest": "mask.test:443", "server_names": []string{"mask.test"}},
	}, &open)
	env.call(t, http.MethodPost, fmt.Sprintf("/v1/admin/nodes/%d/inbounds", node.ID), map[string]any{
		"tag": "service", "port": 443, "reality": map[string]any{"dest": "mask.test:443", "server_names": []string{"hidden.test"}},
	}, &hidden)
	var group, service struct {
		ID int64 `json:"id"`
	}
	env.call(t, http.MethodPost, "/v1/admin/groups", map[string]any{"name": "E2E"}, &group)
	env.call(t, http.MethodPost, "/v1/admin/groups", map[string]any{"name": "Служебная"}, &service)
	env.call(t, http.MethodPut, fmt.Sprintf("/v1/admin/groups/%d/members", group.ID), map[string]any{"inbound_ids": []int64{open.ID}}, nil)
	env.call(t, http.MethodPut, fmt.Sprintf("/v1/admin/groups/%d/members", service.ID), map[string]any{"inbound_ids": []int64{hidden.ID}}, nil)
	var plan, devicePlan struct {
		ID int64 `json:"id"`
	}
	env.call(t, http.MethodPost, "/v1/admin/plans", map[string]any{"name": "Месяц", "price_rub": 199, "period_days": 30, "location_group_id": group.ID}, &plan)
	env.call(t, http.MethodPost, "/v1/admin/plans", map[string]any{"name": "Одно устройство", "price_rub": 99, "period_days": 30, "device_limit": 1, "location_group_id": group.ID}, &devicePlan)
	clashUser := env.user(t, 1001, plan.ID)
	linksUser := env.user(t, 1002, plan.ID)
	expiredUser := env.user(t, 1003, 0)
	deviceUser := env.user(t, 1004, devicePlan.ID)

	liveEventually(t, 60*time.Second, "node applied its inbound and took the users", func() error {
		var nodes []struct {
			ID          int64   `json:"id"`
			ActiveUsers *int    `json:"active_users"`
			ConfigError *string `json:"config_error"`
		}
		if err := env.panel.Do(ctx, http.MethodGet, "/v1/admin/nodes", nil, &nodes); err != nil {
			return err
		}
		for _, n := range nodes {
			if n.ID == node.ID && n.ConfigError == nil && n.ActiveUsers != nil && *n.ActiveUsers == 3 {
				return nil
			}
		}
		return fmt.Errorf("nodes = %+v", nodes)
	})

	t.Run("an inbound in a group no plan uses stays out of subscriptions", func(t *testing.T) {
		links := liveLinks(t, env, linksUser, nil)
		if len(links) != 1 || strings.Contains(links[0], "hidden.test") || !strings.Contains(links[0], "mask.test") {
			t.Fatalf("links = %q", links)
		}
	})

	t.Run("health and unknown tokens", func(t *testing.T) {
		if code, _, _ := env.fetch(t, "/health", nil); code != http.StatusOK {
			t.Fatalf("health = %d", code)
		}
		for _, path := range []string{"/" + strings.Repeat("0", 32), "/not-a-token"} {
			if code, _, _ := env.fetch(t, path, nil); code != http.StatusNotFound {
				t.Fatalf("%s = %d", path, code)
			}
		}
	})

	t.Run("brand from the panel reaches clients without a restart", func(t *testing.T) {
		happ := map[string]string{"User-Agent": "Happ/3.6.1"}
		title := func(v string) string { return "base64:" + base64.StdEncoding.EncodeToString([]byte(v)) }
		_, hdr, _ := env.fetch(t, "/"+linksUser.SubToken, happ)
		if hdr.Get("Profile-Title") != title("Sylph") || hdr.Get("Support-Url") != "" {
			t.Fatalf("default brand = %q %q", hdr.Get("Profile-Title"), hdr.Get("Support-Url"))
		}
		env.call(t, http.MethodPatch, "/v1/admin/settings", map[string]any{"subs_title": "Sylph E2E", "subs_support_url": "https://t.me/sylph_support"}, nil)
		_, hdr, _ = env.fetch(t, "/"+linksUser.SubToken, happ)
		if hdr.Get("Profile-Title") != title("Sylph E2E") || hdr.Get("Support-Url") != "https://t.me/sylph_support" {
			t.Fatalf("brand = %q %q", hdr.Get("Profile-Title"), hdr.Get("Support-Url"))
		}
	})

	t.Run("statuses become stubs with a reason", func(t *testing.T) {
		happ := map[string]string{"User-Agent": "Happ/3.6.1"}
		if got := liveStub(t, env, expiredUser, happ); got != StubExpired {
			t.Fatalf("expired user got %q", got)
		}
		if got := liveStub(t, env, deviceUser, happ); got != StubHWIDRequired {
			t.Fatalf("device plan without hwid got %q", got)
		}
		first := map[string]string{"User-Agent": "Happ/3.6.1", "x-hwid": "e2e-device-0001", "x-device-os": "iOS", "x-ver-os": "18.3", "x-device-model": "iPhone"}
		if links := liveLinks(t, env, deviceUser, first); len(links) != 1 {
			t.Fatalf("first device got %q", links)
		}
		second := map[string]string{"User-Agent": "Happ/3.6.1", "x-hwid": "e2e-device-0002"}
		if got := liveStub(t, env, deviceUser, second); got != StubDeviceLimit {
			t.Fatalf("second device got %q", got)
		}
		if links := liveLinks(t, env, deviceUser, first); len(links) != 1 {
			t.Fatalf("known device lost access: %q", links)
		}
	})

	t.Run("sing-box accepts both profiles", func(t *testing.T) {
		code, _, body := env.fetch(t, "/"+clashUser.SubToken, map[string]string{"User-Agent": "SFA/1.14.3"})
		if code != http.StatusOK || !bytes.Contains(body, []byte(StubSingBox)) {
			t.Fatalf("sing-box got %d %s", code, body)
		}
		singBoxCheck(t, body)
		var view View
		env.call(t, http.MethodPost, "/v1/subscription", Request{SubToken: clashUser.SubToken, UserAgent: "SFA/1.14.3"}, &view)
		full, err := RenderSingBox(view.Connections)
		if err != nil {
			t.Fatal(err)
		}
		singBoxCheck(t, full)
	})

	t.Run("mihomo runs our YAML profile through the node", func(t *testing.T) {
		code, hdr, body := env.fetch(t, "/"+clashUser.SubToken, map[string]string{"User-Agent": "clash-verge/v2.4.2"})
		if code != http.StatusOK || hdr.Get("Content-Type") != "text/yaml; charset=utf-8" {
			t.Fatalf("clash got %d %s", code, hdr.Get("Content-Type"))
		}
		proxy := startMihomo(t, body, 7890)
		liveEventually(t, 30*time.Second, "target reached through mihomo YAML", func() error { return env.probe(proxy) })
		env.waitTraffic(t, clashUser)
		env.waitOnline(t, clashUser, proxy)
	})

	t.Run("mihomo reads our base64 subscription through the node", func(t *testing.T) {
		cfg := fmt.Sprintf(`mixed-port: 7891
mode: rule
log-level: info
proxy-providers:
  subs:
    type: http
    url: %s/%s?format=base64
    interval: 3600
proxy-groups:
  - name: e2e
    type: select
    use: [subs]
rules:
  - MATCH,e2e
`, env.subs, linksUser.SubToken)
		proxy := startMihomo(t, []byte(cfg), 7891)
		liveEventually(t, 30*time.Second, "target reached through mihomo base64", func() error { return env.probe(proxy) })
		env.waitTraffic(t, linksUser)
	})

	server := liveGeoCatalog(t, "server")
	client := liveGeoCatalog(t, "client")
	t.Run("Incy subscription drops the whole block rule after client category loss", func(t *testing.T) {
		const path = "/v1/admin/client-routing"
		var routing struct {
			Revision int64
			Rules    []liveRuleState
		}
		env.call(t, http.MethodGet, path, nil, &routing)
		env.call(t, http.MethodPut, path, map[string]any{"revision": routing.Revision, "rules": []any{
			map[string]any{"name": "block", "action": "block", "ip": []string{"geoip:ru", "192.0.2.1"}},
			map[string]any{"name": "direct", "action": "direct", "domain": []string{"domain:direct.example"}},
			map[string]any{"name": "proxy", "action": "proxy", "domain": []string{"geosite:ru"}},
		}}, &routing)
		before := env.importIncy(t, linksUser)
		if !slices.Equal(before.BlockIP, []string{"geoip:ru", "192.0.2.1"}) || before.GeoIPURL != client["geoip"].URL || before.LastUpdated <= 0 {
			t.Fatalf("initial block = %v, URL = %s", before.BlockIP, before.GeoIPURL)
		}
		env.replaceGeoIP(t, client["geoip"])
		revision := routing.Revision
		env.call(t, http.MethodGet, path, nil, &routing)
		if routing.Revision <= revision || len(routing.Rules) != 3 || !routing.Rules[0].Disabled || routing.Rules[0].Reason != "missing_geo" {
			t.Fatalf("client rules after category loss: %+v", routing)
		}
		after := env.importIncy(t, linksUser)
		if len(after.BlockIP) != 0 || after.GeoIPURL != replacementIP || after.LastUpdated <= before.LastUpdated {
			t.Fatalf("subscription after category loss: %+v", after)
		}
	})

	t.Run("a plan rule sends traffic out through the second node", func(t *testing.T) {
		exitAddr := os.Getenv("SYLPH_E2E_NODE2")
		var exitGroup, exit, profile, exitProfile, other struct {
			ID int64 `json:"id"`
		}
		env.call(t, http.MethodPost, "/v1/admin/groups", map[string]any{"name": "Выход"}, &exitGroup)
		env.call(t, http.MethodPost, "/v1/admin/nodes", map[string]any{"cert_cn": "node-2", "name": "Exit", "address": exitAddr, "group_ids": []int64{exitGroup.ID}}, &exit)
		env.call(t, http.MethodPost, fmt.Sprintf("/v1/admin/nodes/%d/inbounds", exit.ID), map[string]any{
			"tag": "reality", "port": 443, "reality": map[string]any{"dest": "mask.test:443", "server_names": []string{"mask.test"}},
		}, nil)
		env.call(t, http.MethodPost, "/v1/admin/plans", map[string]any{"name": "Без выхода", "price_rub": 149, "period_days": 30, "location_group_id": group.ID}, &other)
		cascaded := env.user(t, 1005, plan.ID)
		direct := env.user(t, 1006, other.ID)
		env.call(t, http.MethodPost, "/v1/admin/profiles", map[string]any{"name": "Выход", "doc": map[string]any{
			"outbounds": []any{map[string]any{"tag": "direct", "kind": "direct"}, map[string]any{"tag": "block", "kind": "block"}},
			"rules":     []any{map[string]any{"domain": []string{"geosite:ru"}, "to": "block"}},
			"default":   "direct",
		}}, &exitProfile)
		env.call(t, http.MethodPost, "/v1/admin/profiles", map[string]any{"name": "Через выход", "doc": map[string]any{
			"outbounds": []any{
				map[string]any{"tag": "direct", "kind": "direct", "direct": map[string]any{"ip": "auto"}},
				map[string]any{"tag": "block", "kind": "block"},
				map[string]any{"tag": "exit", "kind": "cascade", "cascade": map[string]any{"node_id": exit.ID}},
			},
			"rules":   []any{map[string]any{"ip": []string{"geoip:ru"}, "to": "block"}, map[string]any{"plans": []int64{plan.ID}, "to": "exit"}},
			"default": "direct",
		}}, &profile)
		liveEventually(t, 60*time.Second, "exit supports managed geo", func() error {
			var nodes []struct {
				ID         int64
				Compatible bool `json:"agent_geo_v2"`
			}
			env.call(t, http.MethodGet, "/v1/admin/nodes", nil, &nodes)
			for _, n := range nodes {
				if n.ID == exit.ID && n.Compatible {
					return nil
				}
			}
			return errors.New("exit has not synced")
		})
		env.call(t, http.MethodPatch, fmt.Sprintf("/v1/admin/nodes/%d", exit.ID), map[string]any{"profile_id": exitProfile.ID}, nil)
		env.call(t, http.MethodPatch, fmt.Sprintf("/v1/admin/nodes/%d", node.ID), map[string]any{"profile_id": profile.ID}, nil)
		viaCascade := startMihomo(t, []byte(base64Mihomo(env, cascaded, 7892)), 7892)
		viaDirect := startMihomo(t, []byte(base64Mihomo(env, direct, 7893)), 7893)
		liveEventually(t, 60*time.Second, "the plan user leaves through the second node", func() error {
			return env.sourceIs(viaCascade, exitAddr)
		})
		liveEventually(t, 30*time.Second, "a user of another plan still leaves through the first node", func() error {
			return env.sourceIs(viaDirect, env.node)
		})
		t.Run("assigned nodes can download only their own geo files over mTLS", func(t *testing.T) {
			for _, tc := range []struct{ node, own, other string }{
				{"node-1", "geoip", "geosite"},
				{"node-2", "geosite", "geoip"},
			} {
				t.Run(tc.node, func(t *testing.T) {
					dir := filepath.Join(filepath.Dir(os.Getenv("SYLPH_E2E_CA")), "certs", tc.node)
					api := liveCore(t, filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem"), "")
					const path = "/v1/sync/geo/"
					own, other := server[tc.own], server[tc.other]
					hash := sha256.New()
					n, err := api.Download(t.Context(), path+own.SHA256, hash, own.Size)
					if err != nil || n != own.Size || fmt.Sprintf("%x", hash.Sum(nil)) != own.SHA256 {
						t.Fatalf("assigned %s: %d bytes, digest %x, error %v", tc.own, n, hash.Sum(nil), err)
					}
					n, err = api.Download(t.Context(), path+other.SHA256, io.Discard, other.Size)
					var denied *apiclient.APIError
					if n != 0 || !errors.As(err, &denied) || denied.StatusCode != http.StatusNotFound {
						t.Fatalf("unassigned %s: %d bytes, error %v, want 404", tc.other, n, err)
					}
				})
			}
		})
		t.Run("separate profiles apply only their own SHA and isolate server category loss", func(t *testing.T) {
			env.waitGeo(t, node.ID, profile.ID, server["geoip"])
			env.waitGeo(t, exit.ID, exitProfile.ID, server["geosite"])
			env.replaceGeoIP(t, server["geoip"])
			var saved struct {
				Doc struct {
					Rules []liveRuleState
				}
			}
			env.call(t, http.MethodGet, fmt.Sprintf("/v1/admin/profiles/%d", profile.ID), nil, &saved)
			rules := saved.Doc.Rules
			if len(rules) != 2 || !rules[0].Disabled || rules[0].Reason != "missing_geo" || rules[1].Disabled {
				t.Fatalf("server rules after category loss: %+v", rules)
			}
			env.waitGeo(t, node.ID, profile.ID, liveGeoSource{})
			env.waitGeo(t, exit.ID, exitProfile.ID, server["geosite"])
			liveEventually(t, 30*time.Second, "cascade after category loss", func() error { return env.sourceIs(viaCascade, exitAddr) })
		})
	})
}

type liveGeoSource struct {
	ID, Revision, Size int64
	Name, SHA256, URL  string
}

type liveRuleState struct {
	Disabled bool
	Reason   string `json:"disabled_reason"`
}

func liveGeoCatalog(t *testing.T, scope string) map[string]liveGeoSource {
	t.Helper()
	api := livePanel(t, "?scope="+url.QueryEscape(scope))
	sources := map[string]liveGeoSource{}
	liveEventually(t, 30*time.Second, scope+" geo activation", func() error {
		var list struct {
			Ready   bool
			Sources []liveGeoSource
			SRS     struct{ Status string }
		}
		if err := api.Do(t.Context(), http.MethodGet, "/v1/admin/geo-sources", nil, &list); err != nil {
			return err
		}
		if !list.Ready || scope == "client" && list.SRS.Status != "loaded" {
			return fmt.Errorf("ready = %v, SRS = %s", list.Ready, list.SRS.Status)
		}
		for _, src := range list.Sources {
			sources[src.Name] = src
		}
		return nil
	})
	if len(sources["geoip"].SHA256) != 64 || len(sources["geosite"].SHA256) != 64 {
		t.Fatal("incomplete geo catalog")
	}
	return sources
}

const replacementIP = "https://github.com/fixtures/geoip.dat"

func (e *liveEnv) replaceGeoIP(t *testing.T, source liveGeoSource) {
	t.Helper()
	path := fmt.Sprintf("/v1/admin/geo-sources/%d", source.ID)
	e.call(t, http.MethodPatch, path, map[string]any{"revision": source.Revision, "url": replacementIP, "sha256_url": replacementIP + ".sha256sum"}, nil)
	liveEventually(t, 30*time.Second, "replacement published", func() error {
		var current liveGeoSource
		e.call(t, http.MethodGet, path, nil, &current)
		if current.Revision <= source.Revision || current.URL != replacementIP || current.SHA256 == source.SHA256 {
			return fmt.Errorf("source %d still at revision %d", source.ID, current.Revision)
		}
		return nil
	})
}

func (e *liveEnv) waitGeo(t *testing.T, node, profile int64, source liveGeoSource) {
	t.Helper()
	liveEventually(t, 60*time.Second, "managed geo heartbeat", func() error {
		var nodes []struct {
			ID           int64
			Profile      int64   `json:"profile_id"`
			ConfigError  *string `json:"config_error"`
			RoutingError *string `json:"routing_error"`
			Geo          map[string]struct {
				Applied string `json:"applied_sha256"`
				Error   string
			} `json:"geo_status"`
		}
		e.call(t, http.MethodGet, "/v1/admin/nodes", nil, &nodes)
		for _, n := range nodes {
			if n.ID != node {
				continue
			}
			st := n.Geo[source.Name]
			matches := len(n.Geo) == 1 && st.Applied == source.SHA256 && st.Error == ""
			if source.Name == "" {
				matches = len(n.Geo) == 0
			}
			if n.Profile == profile && n.ConfigError == nil && n.RoutingError == nil && matches {
				return nil
			}
			return fmt.Errorf("node %d: profile %d, geo = %+v", node, n.Profile, n.Geo)
		}
		return fmt.Errorf("no node %d", node)
	})
}

type liveIncy struct {
	GeoIPURL                         string
	LastUpdated                      int64 `json:"LastUpdated,string"`
	BlockIP, DirectSites, ProxySites []string
}

func (e *liveEnv) importIncy(t *testing.T, u liveUser) liveIncy {
	t.Helper()
	code, headers, body := e.fetch(t, "/"+u.SubToken, map[string]string{"User-Agent": "INCY/1"})
	links, err := base64.StdEncoding.DecodeString(string(body))
	encoded, ok := strings.CutPrefix(headers.Get("Routing"), "incy://routing/onadd/")
	if code != http.StatusOK || !ok || err != nil || !bytes.HasPrefix(links, []byte("vless://")) || !bytes.Contains(links, []byte("@"+e.node+":443")) {
		t.Fatalf("invalid Incy subscription: status %d, routing present = %v", code, ok)
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	var p liveIncy
	if err != nil || json.Unmarshal(raw, &p) != nil || !slices.Equal(p.DirectSites, []string{"direct.example"}) || !slices.Equal(p.ProxySites, []string{"geosite:ru"}) {
		t.Fatal("Incy routing lost direct or proxy settings")
	}
	return p
}

func base64Mihomo(e *liveEnv, u liveUser, port int) string {
	return fmt.Sprintf(`mixed-port: %d
mode: rule
log-level: info
proxy-providers:
  subs:
    type: http
    url: %s/%s?format=base64
    interval: 3600
proxy-groups:
  - name: e2e
    type: select
    use: [subs]
rules:
  - MATCH,e2e
`, port, e.subs, u.SubToken)
}

func (e *liveEnv) sourceIs(proxy *url.URL, want string) error {
	c := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: http.ProxyURL(proxy)}}
	resp, err := c.Get(strings.TrimSuffix(e.target, "/") + "/ip")
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != want {
		return fmt.Errorf("target saw %q, want %q", body, want)
	}
	return nil
}

func (e *liveEnv) waitTraffic(t *testing.T, u liveUser) {
	t.Helper()
	download := regexp.MustCompile(`download=(\d+);`)
	liveEventually(t, 60*time.Second, "user traffic came back in the subscription header", func() error {
		code, hdr, _, err := e.tryFetch("/"+u.SubToken, map[string]string{"User-Agent": "Happ/3.6.1"})
		if err != nil {
			return err
		}
		m := download.FindStringSubmatch(hdr.Get("Subscription-Userinfo"))
		if code != http.StatusOK || m == nil {
			return fmt.Errorf("subs = %d, userinfo = %q", code, hdr.Get("Subscription-Userinfo"))
		}
		if n, _ := strconv.ParseInt(m[1], 10, 64); n == 0 {
			return errors.New("no traffic counted yet")
		}
		return nil
	})
}

func (e *liveEnv) waitOnline(t *testing.T, u liveUser, proxy *url.URL) {
	t.Helper()
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: http.ProxyURL(proxy)}}
	defer client.CloseIdleConnections()
	liveEventually(t, 60*time.Second, "user shown online with an IP while connected", func() error {
		resp, err := client.Get(e.target)
		if err != nil {
			return err
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		var card struct {
			Presence struct {
				Online bool `json:"online"`
				Now    []struct {
					NodeName string `json:"node_name"`
					IPs      []struct {
						IP string `json:"ip"`
					} `json:"ips"`
				} `json:"now"`
			} `json:"presence"`
		}
		if err := e.panel.Do(context.Background(), http.MethodGet, fmt.Sprintf("/v1/admin/users/%d", u.ID), nil, &card); err != nil {
			return err
		}
		if !card.Presence.Online || len(card.Presence.Now) == 0 || len(card.Presence.Now[0].IPs) == 0 {
			return fmt.Errorf("presence = %+v", card.Presence)
		}
		var hist struct {
			Total int `json:"total"`
		}
		if err := e.panel.Do(context.Background(), http.MethodGet, fmt.Sprintf("/v1/admin/users/%d/ips", u.ID), nil, &hist); err != nil {
			return err
		}
		if hist.Total == 0 {
			return errors.New("no IP history yet")
		}
		t.Logf("online on %s from %s", card.Presence.Now[0].NodeName, card.Presence.Now[0].IPs[0].IP)
		return nil
	})
}

func livePanel(t *testing.T, query string) *apiclient.Client {
	t.Helper()
	return liveCore(t, os.Getenv("SYLPH_E2E_PANEL_CERT"), os.Getenv("SYLPH_E2E_PANEL_KEY"), query)
}

func liveCore(t *testing.T, cert, key, query string) *apiclient.Client {
	t.Helper()
	read := func(path string) []byte {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	tlsCfg, err := mtls.NewClientTLSConfig(mtls.ClientConfig{
		CertPEM: read(cert), KeyPEM: read(key), CAPEM: read(os.Getenv("SYLPH_E2E_CA")), ServerName: "core.sylph.internal",
	})
	if err != nil {
		t.Fatal(err)
	}
	api, err := apiclient.New("e2e", os.Getenv("SYLPH_E2E_CORE")+query, tlsCfg, logging.NewWithWriter("e2e", "error", io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	return api
}

func (e *liveEnv) call(t *testing.T, method, path string, in, out any) {
	t.Helper()
	if err := e.panel.Do(context.Background(), method, path, in, out); err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
}

func (e *liveEnv) user(t *testing.T, telegramID int64, planID int64) liveUser {
	t.Helper()
	var u liveUser
	e.call(t, http.MethodPost, "/v1/users", map[string]any{"telegram_id": telegramID}, &u)
	if planID != 0 {
		e.call(t, http.MethodPost, "/v1/payments", map[string]any{"payment_id": fmt.Sprintf("e2e-%d", telegramID), "user_id": u.ID, "plan_id": planID, "amount_rub": 199}, nil)
	}
	return u
}

func (e *liveEnv) fetch(t *testing.T, path string, header map[string]string) (int, http.Header, []byte) {
	t.Helper()
	code, hdr, body, err := e.tryFetch(path, header)
	if err != nil {
		t.Fatal(err)
	}
	return code, hdr, body
}

func (e *liveEnv) tryFetch(path string, header map[string]string) (int, http.Header, []byte, error) {
	req, err := http.NewRequest(http.MethodGet, e.subs+path, nil)
	if err != nil {
		return 0, nil, nil, err
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, body, err
}

func (e *liveEnv) probe(proxy *url.URL) error {
	c := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: http.ProxyURL(proxy)}}
	resp, err := c.Get(e.target)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != liveTargetBody {
		return fmt.Errorf("target answered %d %q", resp.StatusCode, body)
	}
	return nil
}

func liveLinks(t *testing.T, e *liveEnv, u liveUser, header map[string]string) []string {
	t.Helper()
	code, _, body := e.fetch(t, "/"+u.SubToken, header)
	if code != http.StatusOK {
		t.Fatalf("subs = %d %s", code, body)
	}
	raw, err := base64.StdEncoding.DecodeString(string(body))
	if err != nil {
		t.Fatalf("not base64: %s", body)
	}
	return strings.Split(string(raw), "\n")
}

func liveStub(t *testing.T, e *liveEnv, u liveUser, header map[string]string) string {
	t.Helper()
	links := liveLinks(t, e, u, header)
	if len(links) != 1 || !strings.Contains(links[0], "@127.0.0.1:1?") {
		return strings.Join(links, "\n")
	}
	name, err := url.PathUnescape(links[0][strings.Index(links[0], "#")+1:])
	if err != nil {
		t.Fatal(err)
	}
	return name
}

func singBoxCheck(t *testing.T, profile []byte) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "profile.json")
	if err := os.WriteFile(path, profile, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("sing-box", "check", "-c", path).CombinedOutput(); err != nil {
		t.Fatalf("sing-box check: %v\n%s\n%s", err, out, profile)
	}
}

func startMihomo(t *testing.T, config []byte, port int) *url.URL {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, config, 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	cmd := exec.Command("/mihomo", "-d", dir, "-f", path)
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if t.Failed() {
			t.Logf("mihomo log:\n%s", out.String())
		}
	})
	return &url.URL{Scheme: "http", Host: net.JoinHostPort("127.0.0.1", strconv.Itoa(port))}
}

func serveLiveMaskSite(t *testing.T) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "mask.test"}, DNSNames: []string{"mask.test"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := tls.Listen("tcp", ":443", &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}, MinVersion: tls.VersionTLS13, NextProtos: []string{"h2", "http/1.1"}})
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{
		Handler:           http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "mask") }),
		ReadHeaderTimeout: 5 * time.Second,
		ErrorLog:          log.New(io.Discard, "", 0),
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
}

func serveLiveTarget(t *testing.T) {
	t.Helper()
	ln, err := net.Listen("tcp", ":80")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/ip" {
				host, _, _ := net.SplitHostPort(r.RemoteAddr)
				_, _ = io.WriteString(w, host)
				return
			}
			_, _ = io.WriteString(w, liveTargetBody)
		}),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
}

func liveEventually(t *testing.T, timeout time.Duration, what string, f func() error) {
	t.Helper()
	var err error
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
		if err = f(); err == nil {
			return
		}
	}
	t.Fatalf("%s: %v", what, err)
}
