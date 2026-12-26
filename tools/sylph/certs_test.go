package main

import (
	"bytes"
	"context"
	"crypto/x509"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ITG-Labs/sylph/pkg/castore"
	"github.com/ITG-Labs/sylph/pkg/mtls"
	"github.com/ITG-Labs/sylph/tools/sylph/internal/bundle"
	"github.com/ITG-Labs/sylph/tools/sylph/internal/role"
	"github.com/ITG-Labs/sylph/tools/sylph/internal/ui"
)

func newCA(t *testing.T, issued time.Time) string {
	t.Helper()
	ca := t.TempDir()
	if err := castore.Init(ca, "CA", issued); err != nil {
		t.Fatal(err)
	}
	return ca
}

func runCerts(t *testing.T, args ...string) error {
	t.Helper()
	return cmdCerts(context.Background(), &ui.UI{Out: io.Discard}, args)
}

func TestMonitorExtras(t *testing.T) {
	for _, tc := range []struct {
		role, extra, base string
		baseLeaves        int
	}{
		{"monitor", "server/", "", 1},
		{"core", "watch/", "core/", 2},
	} {
		t.Run(tc.role, func(t *testing.T) {
			ca := newCA(t, time.Now())
			out := t.TempDir()
			load := func(flags ...string) *bundle.Bundle {
				t.Helper()
				args := []string{"bundle", tc.role, "--ca", ca, "--file", "--out", out}
				if err := runCerts(t, append(args, flags...)...); err != nil {
					t.Fatal(err)
				}
				b, err := bundle.Load(filepath.Join(out, tc.role+bundle.Ext))
				if err != nil {
					t.Fatal(err)
				}
				if _, err := b.Verify(tc.role, role.DefaultCoreName, b.Manifest.Created); err != nil {
					t.Fatal(err)
				}
				return b
			}
			old := load()
			if old.Manifest.Version != 1 || len(old.Files) != 1+2*tc.baseLeaves {
				t.Fatalf("unexpected default V1 bundle: %+v, %d files", old.Manifest, len(old.Files))
			}
			b := load("--monitoring")
			if !bytes.Equal(old.Files[tc.base+"key.pem"], b.Files[tc.base+"key.pem"]) ||
				bytes.Equal(b.Files[tc.extra+"key.pem"], b.Files[tc.base+"key.pem"]) {
				t.Fatal("expected a dedicated key and unchanged base key")
			}
			cert, err := mtls.ParseCertPEM(b.Files[tc.extra+"cert.pem"])
			if err != nil {
				t.Fatal(err)
			}
			if tc.role == "monitor" {
				if len(cert.DNSNames) != 1 || cert.DNSNames[0] != "monitor.sylph.internal" ||
					len(cert.ExtKeyUsage) != 1 || cert.ExtKeyUsage[0] != x509.ExtKeyUsageServerAuth || len(b.Files["revoked.json"]) == 0 {
					t.Fatal("expected monitor server certificate and revocation list")
				}
			} else if r, ok := mtls.RoleOf(cert); !ok || r != "core-watch" || cert.Subject.CommonName != "core-watch" ||
				len(cert.ExtKeyUsage) != 1 || cert.ExtKeyUsage[0] != x509.ExtKeyUsageClientAuth {
				t.Fatal("expected core-watch client certificate")
			}
			if err := runCerts(t, "renew", tc.role, "--ca", ca); err != nil {
				t.Fatal(err)
			}
			if len(load().Files) != len(old.Files) || !bytes.Equal(load("--monitoring").Files[tc.extra+"key.pem"], b.Files[tc.extra+"key.pem"]) {
				t.Fatal("default mode included or rotated monitoring credentials")
			}
			var output bytes.Buffer
			args := []string{"revoke", cert.Subject.CommonName, "--ca", ca, "--yes"}
			if err := cmdCerts(t.Context(), &ui.UI{Out: &output}, args); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(output.String(), "certs renew "+tc.role+" --monitoring") {
				t.Errorf("missing renewal hint: %s", output.String())
			}
			if tc.role == "core" && !strings.Contains(output.String(), "certs bundle monitor --monitoring") {
				t.Errorf("missing watch revocation delivery hint: %s", output.String())
			}
			err = runCerts(t, "bundle", tc.role, "--ca", ca, "--monitoring", "--file", "--out", out)
			if err == nil || !strings.Contains(err.Error(), "certs renew "+tc.role+" --monitoring") {
				t.Fatalf("expected monitoring renewal hint, got %v", err)
			}
			if err := runCerts(t, "renew", tc.role, "--ca", ca, "--monitoring"); err != nil {
				t.Fatal(err)
			}
			renewed := load("--monitoring")
			if bytes.Equal(renewed.Files[tc.extra+"key.pem"], b.Files[tc.extra+"key.pem"]) ||
				!bytes.Contains(renewed.Files["revoked.json"], []byte(cert.SerialNumber.String())) {
				t.Fatal("missing replacement key or revoked serial")
			}
			dir := t.TempDir()
			if _, err := writeCerts(dir, renewed); err != nil {
				t.Fatal(err)
			}
			r, err := role.Get(tc.role)
			if err != nil {
				t.Fatal(err)
			}
			if leaves, err := currentCerts(dir, r, role.DefaultCoreName, renewed.Manifest.Created); err != nil || len(leaves) != tc.baseLeaves+1 {
				t.Fatalf("installed leaves = %+v, %v", leaves, err)
			}
		})
	}
	ca := newCA(t, time.Now())
	if err := runCerts(t, "bundle", "panel", "--monitoring", "--ca", ca, "--file", "--out", t.TempDir()); err == nil {
		t.Fatal("accepted --monitoring for panel")
	}
}

func TestBundleRefusesRevokedLeafAndPointsToRenew(t *testing.T) {
	now := time.Now()
	ca := newCA(t, now)
	if err := castore.Issue(ca, "node-1", mtls.ClientUsage, mtls.RoleNode, certTTL, now); err != nil {
		t.Fatal(err)
	}
	if err := castore.Revoke(ca, "node-1"); err != nil {
		t.Fatal(err)
	}
	err := runCerts(t, "bundle", "node", "--name", "node-1", "--ca", ca, "--file", "--out", t.TempDir())
	if err == nil {
		t.Fatal("bundle must refuse a revoked leaf")
	}
	if !strings.Contains(err.Error(), "отозван") || !strings.Contains(err.Error(), "certs renew node --name node-1") {
		t.Fatalf("error = %v, want revoked hint with renew command", err)
	}
}

func TestBundleRefusesExpiredLeafAndPointsToRenew(t *testing.T) {
	past := time.Now().Add(-2 * certTTL)
	ca := newCA(t, past)
	if err := castore.Issue(ca, "bot", mtls.ClientUsage, mtls.RoleBot, certTTL, past); err != nil {
		t.Fatal(err)
	}
	err := runCerts(t, "bundle", "bot", "--ca", ca, "--file", "--out", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "истёк") || !strings.Contains(err.Error(), "certs renew bot") {
		t.Fatalf("error = %v, want expired hint with renew command", err)
	}
}

func TestMonitoringInstallExpiredLegacy(t *testing.T) {
	for _, name := range []string{"monitor", "core"} {
		t.Run(name, func(t *testing.T) {
			past := time.Now().Add(-2 * certTTL)
			dir := newCA(t, past)
			for _, leaf := range bundle.LeafNames(name, name, role.DefaultCoreName) {
				usage, kind := mtls.ClientUsage, leaf
				if leaf == role.DefaultCoreName {
					usage, kind = mtls.ServerUsage, ""
				}
				if err := castore.Issue(dir, leaf, usage, kind, certTTL, past); err != nil {
					t.Fatal(err)
				}
			}
			err := runCerts(t, "bundle", name, "--ca", dir, "--monitoring", "--file", "--out", t.TempDir())
			if err == nil || !strings.Contains(err.Error(), "certs renew "+name+"`") || !strings.Contains(err.Error(), "certs bundle "+name+" --monitoring") {
				t.Fatalf("unusable legacy recovery hint: %v", err)
			}
		})
	}
}

func TestCheckLeafWarnsAboutExpiringCert(t *testing.T) {
	now := time.Now()
	ca := newCA(t, now)
	if err := castore.Issue(ca, "bot", mtls.ClientUsage, mtls.RoleBot, 10*24*time.Hour, now); err != nil {
		t.Fatal(err)
	}
	warn, err := checkLeaf(ca, "bot", "certs renew bot", now)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(warn, "certs renew bot") {
		t.Fatalf("warning = %q, want renew hint", warn)
	}
	if err := castore.Issue(ca, "subs", mtls.ClientUsage, mtls.RoleSubs, certTTL, now); err != nil {
		t.Fatal(err)
	}
	if warn, err := checkLeaf(ca, "subs", "certs renew subs", now); err != nil || warn != "" {
		t.Fatalf("healthy leaf = %q, %v", warn, err)
	}
}

func TestRenewAfterRevokeRestoresNodeBundle(t *testing.T) {
	now := time.Now()
	ca := newCA(t, now)
	if err := castore.Issue(ca, "node-1", mtls.ClientUsage, mtls.RoleNode, certTTL, now); err != nil {
		t.Fatal(err)
	}
	if err := castore.Revoke(ca, "node-1"); err != nil {
		t.Fatal(err)
	}
	if err := runCerts(t, "renew", "node", "--name", "node-1", "--ca", ca); err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	if err := runCerts(t, "bundle", "node", "--name", "node-1", "--ca", ca, "--file", "--out", out); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(out, "node-1"+bundle.Ext))
	if err != nil {
		t.Fatal(err)
	}
	b, err := bundle.Decode(data)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Verify("node", role.DefaultCoreName, time.Now()); err != nil {
		t.Fatal(err)
	}
}

func TestRenewCoreReissuesServerLeafAndCron(t *testing.T) {
	now := time.Now()
	ca := newCA(t, now)
	if err := runCerts(t, "bundle", "core", "--ca", ca, "--file", "--out", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	before, err := castore.List(ca)
	if err != nil || len(before) != 2 {
		t.Fatalf("list = %v, %v", before, err)
	}
	if err := castore.Revoke(ca, "cron"); err != nil {
		t.Fatal(err)
	}
	if err := runCerts(t, "bundle", "core", "--ca", ca, "--file", "--out", t.TempDir()); err == nil {
		t.Fatal("bundle core must refuse the revoked cron leaf")
	}
	if err := runCerts(t, "renew", "core", "--ca", ca); err != nil {
		t.Fatal(err)
	}
	after, err := castore.List(ca)
	if err != nil || len(after) != 2 {
		t.Fatalf("list = %v, %v", after, err)
	}
	for i := range before {
		if before[i].Name != after[i].Name || before[i].Serial == after[i].Serial {
			t.Fatalf("leaf %s was not reissued: %v -> %v", before[i].Name, before[i].Serial, after[i].Serial)
		}
	}
	out := t.TempDir()
	if err := runCerts(t, "bundle", "core", "--ca", ca, "--file", "--out", out); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(out, "core"+bundle.Ext))
	if err != nil {
		t.Fatal(err)
	}
	b, err := bundle.Decode(data)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := b.Files[bundle.RevokedFile]; !ok {
		t.Fatal("core bundle must carry revoked.json")
	}
	if _, err := b.Verify("core", role.DefaultCoreName, time.Now()); err != nil {
		t.Fatal(err)
	}
}

func TestRenewRequiresExistingLeaf(t *testing.T) {
	ca := newCA(t, time.Now())
	if err := runCerts(t, "renew", "bot", "--ca", ca); err == nil || !strings.Contains(err.Error(), "certs bundle bot") {
		t.Fatalf("error = %v, want hint to bundle first", err)
	}
	if err := runCerts(t, "renew", "node", "--ca", ca); err == nil {
		t.Fatal("node renew without --name must fail")
	}
	if err := runCerts(t, "renew", "bot", "--name", "x", "--ca", ca); err == nil {
		t.Fatal("--name is node-only")
	}
}
