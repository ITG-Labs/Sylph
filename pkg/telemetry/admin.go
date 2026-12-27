package telemetry

import (
	"encoding/json/v2"
	"net/url"
	"slices"
	"strings"
)

type AdminRoute struct {
	Pattern string
	Query   string
	Fields  string
}

const probeFields = "name kind target expected interval_sec timeout_sec failures max_ms enabled"
const logParams = "host_id from to cursor service level text request_id"

func AdminRoutes() []AdminRoute {
	return []AdminRoute{
		{"GET /v1/admin/overview", "", ""},
		{"GET /v1/admin/hosts", "host_id cursor", ""},
		{"GET /v1/admin/hosts/{id}", "", ""},
		{"GET /v1/admin/containers", "host_id cursor", ""},
		{"GET /v1/admin/containers/{id}", "host_id", ""},
		{"GET /v1/admin/services", "host_id cursor", ""},
		{"GET /v1/admin/certificates", "host_id cursor", ""},
		{"GET /v1/admin/checks", "cursor", ""},
		{"GET /v1/admin/incidents", "host_id check_id status from to cursor", ""},
		{"GET /v1/admin/incidents/{id}", "", ""},
		{"GET /v1/admin/rules", "", ""},
		{"GET /v1/admin/audit", "target from to cursor", ""},
		{"PATCH /v1/admin/hosts/{id}", "", "name logs_allowed role cn confirmed unbind check_id"},
		{"POST /v1/admin/checks", "", probeFields},
		{"PATCH /v1/admin/checks/{id}", "", "revision " + probeFields},
		{"DELETE /v1/admin/checks/{id}", "", "revision"},
		{"PUT /v1/admin/rules", "", "id enabled threshold delay_sec threshold_sec revision"},
		{"POST /v1/admin/incidents/{id}/take", "", ""},
		{"POST /v1/admin/incidents/{id}/comments", "", "body"},
		{"POST /v1/admin/incidents/{id}/mute", "", ""},
		{"GET /v1/admin/series", "host_id from to cursor metric container", ""},
		{"GET /v1/admin/logs", logParams, ""},
		{"GET /v1/admin/logs/export", logParams, ""},
	}
}

func (route AdminRoute) ValidQuery(raw string) bool {
	if len(raw) > 4096 || raw != "" && route.Query == "" {
		return false
	}
	q, err := url.ParseQuery(raw)
	if err != nil {
		return false
	}
	allowed := strings.Fields(route.Query)
	for k, v := range q {
		if len(v) != 1 || !slices.Contains(allowed, k) {
			return false
		}
	}
	return true
}

func (route AdminRoute) ValidBody(data []byte) bool {
	if strings.HasPrefix(route.Pattern, "GET ") {
		return len(data) == 0
	}
	if len(data) == 0 {
		return route.Fields == ""
	}
	var fields map[string]any
	if json.Unmarshal(data, &fields) != nil || fields == nil || len(fields) == 0 && route.Fields != "" {
		return false
	}
	allowed := strings.Fields(route.Fields)
	for key, value := range fields {
		if !slices.Contains(allowed, key) {
			return false
		}
		switch key {
		case "name", "kind", "target", "expected", "role", "cn", "id", "body", "check_id":
			if _, ok := value.(string); !ok {
				return false
			}
		case "enabled", "logs_allowed", "confirmed", "unbind":
			if _, ok := value.(bool); !ok {
				return false
			}
		default:
			if _, ok := value.(float64); !ok {
				return false
			}
		}
	}
	return true
}
