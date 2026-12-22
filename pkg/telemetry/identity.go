package telemetry

import (
	"crypto/sha256"
	"crypto/x509"
	"fmt"
	"strings"
)

func Fingerprint(pub any) (string, error) {
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(der)
	return strings.ReplaceAll(fmt.Sprintf("% X", sum), " ", ":"), nil
}
