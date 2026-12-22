package monitor

import (
	"strings"
	"testing"
	"time"
)

func setBase(t *testing.T) {
	t.Helper()
	t.Setenv("SYLPH_MONITOR_EXTENDED", "")
	t.Setenv("SYLPH_MONITOR_LISTEN", "")
	t.Setenv("SYLPH_CORE_URL", "https://core.example:443")
	t.Setenv("SYLPH_TLS_CERT", "/certs/cert.pem")
	t.Setenv("SYLPH_TLS_KEY", "/certs/key.pem")
	t.Setenv("SYLPH_CA_CERT", "/certs/ca.pem")
	t.Setenv("SYLPH_MONITOR_BOT_TOKEN", "123:secret")
	t.Setenv("SYLPH_MONITOR_CHAT_IDS", "111, 222")
}

func TestLegacyMonitor(t *testing.T) {
	setBase(t)
	for _, v := range []string{"", "false"} {
		t.Setenv("SYLPH_MONITOR_EXTENDED", v)
		t.Setenv("SYLPH_MONITOR_LISTEN", ":8443")
		legacy, err := LoadConfig()
		if err != nil || legacy.Extended || legacy.Listen != "" {
			t.Fatalf("legacy config enabled API or failed: %v", err)
		}
	}
	t.Setenv("SYLPH_MONITOR_EXTENDED", "true")
	for addr, want := range map[string]string{"": ":9443", "127.0.0.1:8443": "127.0.0.1:8443"} {
		t.Setenv("SYLPH_MONITOR_LISTEN", addr)
		cfg, err := LoadConfig()
		if err != nil || !cfg.Extended || cfg.Listen != want {
			t.Fatalf("extended listen %q: want %q, err=%v", addr, want, err)
		}
	}
	t.Setenv("SYLPH_MONITOR_EXTENDED", "typo")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("invalid opt-in accepted")
	}
}

func TestLoadConfigDefaults(t *testing.T) {
	setBase(t)
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.ChatIDs) != 2 || cfg.ChatIDs[0] != 111 || cfg.ChatIDs[1] != 222 {
		t.Fatalf("chats = %v", cfg.ChatIDs)
	}
	if cfg.Interval != time.Minute || cfg.StatePath != "state.json" || cfg.Location.String() != "Europe/Moscow" ||
		cfg.TelegramAPI != "https://api.telegram.org" || cfg.ServerName != "core.sylph.internal" || cfg.PanelURL != "" {
		t.Fatalf("cfg = %+v", cfg)
	}
}

func TestLoadConfigRejectsBadValues(t *testing.T) {
	cases := map[string][2]string{
		"no token":     {"SYLPH_MONITOR_BOT_TOKEN", ""},
		"no chats":     {"SYLPH_MONITOR_CHAT_IDS", ""},
		"bad chat":     {"SYLPH_MONITOR_CHAT_IDS", "111,abc"},
		"bad interval": {"SYLPH_MONITOR_INTERVAL", "1s"},
		"bad tz":       {"SYLPH_MONITOR_TZ", "Mars/Olympus"},
		"bad panel":    {"SYLPH_MONITOR_PANEL_URL", "panel.example.com"},
		"no core":      {"SYLPH_CORE_URL", ""},
	}
	for name, kv := range cases {
		t.Run(name, func(t *testing.T) {
			setBase(t)
			t.Setenv(kv[0], kv[1])
			if _, err := LoadConfig(); err == nil {
				t.Fatalf("%s=%q accepted", kv[0], kv[1])
			} else if strings.Contains(err.Error(), "secret") {
				t.Fatalf("error leaks the token: %v", err)
			}
		})
	}
}

func TestLoadConfigPanelURLTrimsSlash(t *testing.T) {
	setBase(t)
	t.Setenv("SYLPH_MONITOR_PANEL_URL", "https://panel.example.com/")
	cfg, err := LoadConfig()
	if err != nil || cfg.PanelURL != "https://panel.example.com" {
		t.Fatalf("panel = %q, %v", cfg.PanelURL, err)
	}
}
