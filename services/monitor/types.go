package monitor

import (
	"time"

	"github.com/ITG-Labs/sylph/pkg/telemetry"
)

type Problem struct {
	Key        string     `json:"key"`
	Category   string     `json:"category"`
	Level      int        `json:"level"`
	Text       string     `json:"text"`
	Since      *time.Time `json:"since,omitempty"`
	DelaySec   int        `json:"delay_sec"`
	Suppresses string     `json:"suppresses,omitempty"`
}

type Service struct {
	CertCN        string     `json:"cert_cn"`
	Role          string     `json:"role"`
	Version       string     `json:"version"`
	UptimeSec     int64      `json:"uptime_sec"`
	CertNotAfter  *time.Time `json:"cert_not_after"`
	LastSeen      time.Time  `json:"last_seen,omitzero"`
	LastRequestAt *time.Time `json:"last_request_at"`
	Alive         bool       `json:"alive"`
}

type State struct {
	GeneratedAt         time.Time              `json:"generated_at"`
	Problems            []Problem              `json:"problems"`
	Nodes               map[string]int         `json:"nodes"`
	Services            []Service              `json:"services"`
	CertificateExpiries map[string]time.Time   `json:"certificate_expiries,omitempty"`
	WatchEvents         []telemetry.WatchEvent `json:"watch_events,omitempty"`
	Core                struct {
		Version      string     `json:"version"`
		CertNotAfter *time.Time `json:"cert_not_after,omitempty"`
		CANotAfter   *time.Time `json:"ca_not_after,omitempty"`
	} `json:"core"`
}

const CoreUnreachableKey = "core:unreachable"
