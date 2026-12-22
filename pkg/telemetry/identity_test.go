package telemetry

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ITG-Labs/sylph/pkg/mtls"
)

func TestMonitorIdentity(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	ca, err := mtls.NewCA("test", now)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := ca.Issue("monitor", mtls.ClientUsage, mtls.RoleMonitor, now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, leaf.Key)
	if err != nil {
		t.Fatal(err)
	}
	csr, err := x509.ParseCertificateRequest(der)
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256(csr.RawSubjectPublicKeyInfo)
	var octets []string
	for _, v := range hash {
		octets = append(octets, fmt.Sprintf("%02X", v))
	}
	want := strings.Join(octets, ":")
	for _, pub := range []any{csr.PublicKey, leaf.Cert.PublicKey} {
		if got, err := Fingerprint(pub); err != nil || got != want {
			t.Fatalf("fingerprint = %q, %v; want %q", got, err, want)
		}
	}
	if _, err := Fingerprint(leaf.Key); err == nil {
		t.Fatal("accepted private key")
	}
}
