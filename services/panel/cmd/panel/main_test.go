package main

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ITG-Labs/sylph/pkg/apiclient"
	"github.com/ITG-Labs/sylph/pkg/castore"
	"github.com/ITG-Labs/sylph/pkg/mtls"
	"github.com/ITG-Labs/sylph/pkg/pulse"
	"github.com/ITG-Labs/sylph/services/panel"
)

func TestHeartbeatAfterHTTP2ProxyRequest(t *testing.T) {
	dir, now := t.TempDir(), time.Now()
	const name = "core.sylph.internal"
	if err := castore.Init(dir, "test", now); err != nil {
		t.Fatal(err)
	}
	if err := castore.Issue(dir, name, mtls.ServerUsage, "", time.Hour, now); err != nil {
		t.Fatal(err)
	}
	if err := castore.Issue(dir, "panel", mtls.ClientUsage, mtls.RolePanel, time.Hour, now); err != nil {
		t.Fatal(err)
	}
	cert, key := castore.LeafPaths(dir, "panel")
	proxy, heartbeatTLS, err := coreHTTPClient(&panel.Config{
		TLSCert: cert, TLSKey: key, CACert: castore.CACertPath(dir), ServerName: name,
	})
	if err != nil {
		t.Fatal(err)
	}
	serverCert, err := tls.LoadX509KeyPair(castore.LeafPaths(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	core := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	core.EnableHTTP2 = true
	core.TLS = &tls.Config{
		Certificates: []tls.Certificate{serverCert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    heartbeatTLS.RootCAs,
	}
	core.StartTLS()
	defer core.Close()
	api, err := apiclient.New("panel", core.URL, heartbeatTLS, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := proxy.Get(core.URL + "/v1/admin/overview")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.ProtoMajor != 2 || res.StatusCode != http.StatusNoContent {
		t.Fatalf("proxy: got %s %s", res.Proto, res.Status)
	}
	if err := api.Do(t.Context(), http.MethodPost, "/v1/services/heartbeat", pulse.Body{Version: "test"}, nil); err != nil {
		t.Fatalf("heartbeat after HTTP/2 request: %v", err)
	}
}

func TestNewAdminJSON(t *testing.T) {
	var out bytes.Buffer
	if err := newAdmin([]string{"--name", "owner", "--json"}, &out); err != nil {
		t.Fatal(err)
	}
	var got struct {
		Record   panel.AdminRecord `json:"record"`
		Password string            `json:"password"`
		TOTPURI  string            `json:"totp_uri"`
	}
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("output is not one JSON object: %v\n%s", err, out.String())
	}
	if got.Record.Name != "owner" || got.Record.PasswordHash == "" || got.Record.TOTPSecret == "" {
		t.Fatalf("record = %+v", got.Record)
	}
	if got.Password == "" || !strings.HasPrefix(got.TOTPURI, "otpauth://totp/") || !strings.Contains(got.TOTPURI, got.Record.TOTPSecret) {
		t.Fatalf("password = %q, uri = %q", got.Password, got.TOTPURI)
	}
}

func TestNewAdminHumanOutputUnchanged(t *testing.T) {
	var out bytes.Buffer
	if err := newAdmin([]string{"--name", "owner"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.String(), "Запись для файла администраторов") {
		t.Fatalf("output = %q", out.String())
	}
}
