package telemetry

import "time"

type Pending struct {
	ID          string    `json:"id"`
	Secret      string    `json:"secret"`
	Fingerprint string    `json:"fingerprint"`
	ExpiresAt   time.Time `json:"expires_at"`
}

type Credential struct {
	HostID     string    `json:"host_id"`
	Generation uint64    `json:"generation"`
	CertPEM    []byte    `json:"cert_pem"`
	IssuerPEM  []byte    `json:"issuer_pem"`
	ExpiresAt  time.Time `json:"expires_at"`
}
