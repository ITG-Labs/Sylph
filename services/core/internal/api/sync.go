package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/ITG-Labs/sylph/pkg/logging"
	"github.com/ITG-Labs/sylph/pkg/mtls"
	"github.com/ITG-Labs/sylph/services/core/internal/model"
	"github.com/ITG-Labs/sylph/services/core/internal/service"
	"github.com/ITG-Labs/sylph/services/core/internal/store"
)

const maxDeltaBytes = 1 << 50

const maxConfigErrorRunes = 512

const (
	maxTLSDomains      = 64
	maxAppliedInbounds = 256
	maxAppliedTag      = 64
)

const (
	maxHeartbeatBytes  = 4 << 20
	maxOnlineReports   = 20000
	maxOnlineIPsPerKey = 32
	maxOnlineAgeSec    = 30 * 24 * 3600
)

func truncateRunes(s *string, n int) *string {
	if s == nil {
		return nil
	}
	r := []rune(*s)
	if len(r) <= n {
		return s
	}
	out := string(r[:n])
	return &out
}

func (s *Server) registerSyncRoutes(mux *http.ServeMux) {
	s.route(mux, "POST /v1/sync/users", s.handleSyncUsers, mtls.RoleNode)
	s.route(mux, "GET /v1/sync/geo/{sha256}", s.handleSyncGeo, mtls.RoleNode)
	s.route(mux, "POST /v1/sync/deltas", s.handleSyncDeltas, mtls.RoleNode)
	s.route(mux, "POST /v1/sync/heartbeat", s.handleSyncHeartbeat, mtls.RoleNode)
}

func clientCN(r *http.Request) string {
	if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		return ""
	}
	return r.TLS.PeerCertificates[0].Subject.CommonName
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		logging.RecordError(w, fmt.Errorf("encode response: %w", err))
		status = http.StatusInternalServerError
		b = []byte(`{"code":"internal","message":"encode failed"}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if _, err := w.Write(append(b, '\n')); err != nil {
		logging.RecordError(w, fmt.Errorf("write response: %w", err))
	}
}

func writeError(w http.ResponseWriter, status int, code string, message string) {
	writeJSON(w, status, map[string]string{"code": code, "message": message})
}

func (s *Server) handleSyncUsers(w http.ResponseWriter, r *http.Request) {
	cn := clientCN(r)
	if cn == "" {
		writeError(w, http.StatusForbidden, "forbidden", "client certificate required")
		return
	}
	var body struct {
		KnownVersion int64 `json:"known_version"`
		PerInbound   bool  `json:"per_inbound"`
		XHTTP        bool  `json:"xhttp"`
		GeoV2        bool  `json:"geo_v2"`
	}
	if !decodeJSON(w, r, &body, maxBodyBytes, false) {
		return
	}
	caps := service.AgentCaps{
		PerInbound: body.PerInbound,
		XHTTP:      body.XHTTP,
		GeoV2:      body.GeoV2,
	}
	resp, err := s.svc.SyncNodeUsers(r.Context(), cn, body.KnownVersion, caps)
	if err != nil {
		if errors.Is(err, store.ErrGeoAgent) {
			writeError(w, http.StatusConflict, "geo_v2_required", "assigned profile requires a geo_v2 agent")
			return
		}
		if errors.Is(err, store.ErrConflict) {
			writeError(w, http.StatusConflict, "conflict", "node assignment changed, retry sync")
			return
		}
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusForbidden, "unknown_node", "node not registered")
			return
		}
		s.log.Error("sync_users_failed", "error", err.Error(), "node", cn)
		writeError(w, http.StatusInternalServerError, "internal", "sync failed")
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleSyncGeo(w http.ResponseWriter, r *http.Request) {
	file, err := s.svc.OpenNodeGeo(r.Context(), clientCN(r), r.PathValue("sha256"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "geo file unavailable")
		return
	}
	if err != nil {
		logging.RecordError(w, err)
		writeError(w, http.StatusInternalServerError, "internal", "geo download failed")
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		logging.RecordError(w, err)
		writeError(w, http.StatusInternalServerError, "internal", "geo download failed")
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodHead {
		return
	}
	if _, err := io.CopyN(w, file, info.Size()); err != nil {
		logging.RecordError(w, err)
	}
}

func (s *Server) handleSyncDeltas(w http.ResponseWriter, r *http.Request) {
	cn := clientCN(r)
	if cn == "" {
		writeError(w, http.StatusForbidden, "forbidden", "client certificate required")
		return
	}
	var body struct {
		BatchID string    `json:"batch_id"`
		From    time.Time `json:"from"`
		Deltas  []struct {
			KeyUUID   string `json:"key_uuid"`
			Inbound   string `json:"inbound"`
			BytesUp   int64  `json:"bytes_up"`
			BytesDown int64  `json:"bytes_down"`
		} `json:"deltas"`
	}
	if !decodeJSON(w, r, &body, maxDeltasBytes, false) {
		return
	}
	if body.BatchID == "" || len(body.BatchID) > 64 {
		writeError(w, http.StatusBadRequest, "bad_request", "batch_id must be 1-64 characters")
		return
	}
	deltas := make([]service.TrafficDeltaInput, 0, len(body.Deltas))
	for _, d := range body.Deltas {
		if d.BytesUp < 0 || d.BytesDown < 0 || d.BytesUp > maxDeltaBytes || d.BytesDown > maxDeltaBytes {
			writeError(w, http.StatusBadRequest, "bad_request", "traffic bytes must be between 0 and 1 PiB")
			return
		}
		if len(d.Inbound) > 64 {
			writeError(w, http.StatusBadRequest, "bad_request", "inbound must be at most 64 characters")
			return
		}
		deltas = append(deltas, service.TrafficDeltaInput{KeyUUID: d.KeyUUID, Inbound: d.Inbound, BytesUp: d.BytesUp, BytesDown: d.BytesDown})
	}
	duplicate, err := s.svc.RecordNodeDeltasInput(r.Context(), cn, body.BatchID, body.From, deltas)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusForbidden, "unknown_node", "node not registered")
			return
		}
		s.log.Error("sync_deltas_failed", "error", err.Error(), "node", cn)
		writeError(w, http.StatusInternalServerError, "internal", "deltas failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"accepted": true, "duplicate": duplicate})
}

func (s *Server) handleSyncHeartbeat(w http.ResponseWriter, r *http.Request) {
	cn := clientCN(r)
	if cn == "" {
		writeError(w, http.StatusForbidden, "forbidden", "client certificate required")
		return
	}
	var body struct {
		AgentVersion   string          `json:"agent_version"`
		XrayVersion    string          `json:"xray_version"`
		AgentUptimeSec int64           `json:"agent_uptime_sec"`
		XrayUptimeSec  *int64          `json:"xray_uptime_sec"`
		ActiveUsers    *int            `json:"active_users"`
		ConfigError    *string         `json:"config_error"`
		GeoStatus      json.RawMessage `json:"geo_status"`
		RoutingError   *string         `json:"routing_error"`
		TLSStatus      map[string]struct {
			NotAfter *time.Time `json:"not_after,omitempty"`
			Error    string     `json:"error,omitempty"`
		} `json:"tls_status"`
		Applied   *[]string `json:"applied_inbounds"`
		Addresses *[]struct {
			IP    string `json:"ip"`
			OK    bool   `json:"ok"`
			Error string `json:"error"`
		} `json:"addresses"`
		Online *[]struct {
			Key string `json:"key"`
			IPs []struct {
				IP     string `json:"ip"`
				AgeSec int64  `json:"age_sec"`
			} `json:"ips"`
		} `json:"online"`
	}
	if !decodeJSON(w, r, &body, maxHeartbeatBytes, false) {
		return
	}
	if body.AgentUptimeSec < 0 ||
		(body.XrayUptimeSec != nil && *body.XrayUptimeSec < 0) ||
		(body.ActiveUsers != nil && (*body.ActiveUsers < 0 || *body.ActiveUsers > math.MaxInt32)) {
		writeError(w, http.StatusBadRequest, "bad_request", "uptime and active_users must be non-negative")
		return
	}
	hb := model.NodeHeartbeat{
		AgentVersion:   body.AgentVersion,
		XrayVersion:    body.XrayVersion,
		AgentUptimeSec: body.AgentUptimeSec,
		XrayUptimeSec:  body.XrayUptimeSec,
		ActiveUsers:    body.ActiveUsers,
		ConfigError:    truncateRunes(body.ConfigError, maxConfigErrorRunes),
		GeoStatus:      geoStatusOf(body.GeoStatus),
		RoutingError:   truncateRunes(body.RoutingError, maxConfigErrorRunes),
	}
	if body.TLSStatus != nil {
		if len(body.TLSStatus) > maxTLSDomains {
			writeError(w, http.StatusBadRequest, "bad_request", "too many tls_status domains")
			return
		}
		for domain, st := range body.TLSStatus {
			if len(domain) > 253 {
				writeError(w, http.StatusBadRequest, "bad_request", "tls_status domain too long")
				return
			}
			st.Error = *truncateRunes(&st.Error, maxConfigErrorRunes)
			body.TLSStatus[domain] = st
		}
		hb.TLSStatus, _ = json.Marshal(body.TLSStatus)
	}
	if body.Applied != nil {
		if len(*body.Applied) > maxAppliedInbounds {
			writeError(w, http.StatusBadRequest, "bad_request", "too many applied_inbounds")
			return
		}
		for _, tag := range *body.Applied {
			if tag == "" || len(tag) > maxAppliedTag {
				writeError(w, http.StatusBadRequest, "bad_request", "applied_inbounds tag must be 1 to 64 bytes")
				return
			}
		}
		hb.Applied = body.Applied
	}
	if body.Addresses != nil {
		list := *body.Addresses
		if len(list) > store.MaxNodeAddresses {
			s.log.Warn("heartbeat_addresses_truncated", "node", cn, "count", len(list))
			list = list[:store.MaxNodeAddresses]
		}
		reports := make([]model.AddressReport, 0, len(list))
		seen := map[string]bool{}
		for _, a := range list {
			ip, err := netip.ParseAddr(a.IP)
			if err != nil || !ip.Is4() || ip.String() != a.IP || seen[a.IP] {
				writeError(w, http.StatusBadRequest, "bad_request", "addresses must be distinct IPv4 addresses")
				return
			}
			seen[a.IP] = true
			msg := ""
			if !a.OK {
				msg = *truncateRunes(&a.Error, maxConfigErrorRunes)
			}
			reports = append(reports, model.AddressReport{IP: a.IP, OK: a.OK, Error: msg})
		}
		hb.Addresses = &reports
	}
	if body.Online != nil {
		now := time.Now()
		reports := []model.OnlineReport{}
		skipped := 0
		for _, o := range *body.Online {
			if len(reports) >= maxOnlineReports {
				s.log.Warn("heartbeat_online_truncated", "node", cn, "keys", len(*body.Online))
				break
			}
			if o.Key == "" || len(o.Key) > 64 {
				skipped += len(o.IPs)
				continue
			}
			for i, ip := range o.IPs {
				if i >= maxOnlineIPsPerKey {
					break
				}
				addr, ok := onlineAddr(ip.IP)
				if !ok {
					skipped++
					continue
				}
				age := min(max(ip.AgeSec, 0), maxOnlineAgeSec)
				reports = append(reports, model.OnlineReport{Key: o.Key, IP: addr, Since: now.Add(-time.Duration(age) * time.Second)})
			}
		}
		if skipped > 0 {
			s.log.Warn("heartbeat_online_skipped", "node", cn, "entries", skipped)
		}
		hb.Online = &reports
	}
	if cert := peerCert(r); cert != nil {
		hb.CertNotAfter = &cert.NotAfter
	}
	if err := s.svc.NodeHeartbeat(r.Context(), cn, hb); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusForbidden, "unknown_node", "node not registered")
			return
		}
		s.log.Error("heartbeat_failed", "error", err.Error(), "node", cn)
		writeError(w, http.StatusInternalServerError, "internal", "heartbeat failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func onlineAddr(raw string) (string, bool) {
	addr, err := netip.ParseAddr(strings.TrimSuffix(strings.TrimPrefix(raw, "["), "]"))
	if err != nil {
		return "", false
	}
	return addr.WithZone("").Unmap().String(), true
}
