package telemetry

import "time"

const (
	WatchAfterHeader = "X-Sylph-Watch-After"
	WatchPageSize    = 100
)

type WatchStatus struct {
	At           time.Time `json:"at"`
	Healthy      bool      `json:"healthy"`
	ThresholdSec int       `json:"threshold_sec"`
	Enabled      bool      `json:"enabled"`
	Revision     int64     `json:"revision"`
}

type WatchEvent struct {
	ID     int64     `json:"id"`
	Source string    `json:"source"`
	State  string    `json:"state"`
	At     time.Time `json:"at"`
}

func (e WatchEvent) Text() string {
	switch e.State {
	case "warning":
		switch e.Source {
		case "heartbeat":
			return "Core: нет heartbeat Monitor"
		case "api":
			return "Core: API Monitor недоступен"
		}
	case "critical":
		if e.Source == "both" {
			return "Core: потеряна связь с Monitor (heartbeat и API)"
		}
	case "recovered":
		if e.Source == "both" {
			return "Core: связь с Monitor восстановлена"
		}
	case "disabled":
		if e.Source == "both" {
			return "Core: контроль Monitor отключён"
		}
	}
	return ""
}
