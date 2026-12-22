package panel

import (
	"bytes"
	"crypto/tls"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

const (
	monitorProxyPrefix = "/api/monitor"
	monitorServerName  = "monitor.sylph.internal"
	monitorBodyLimit   = 16 << 10
	monitorUUID        = `[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`
)

var monitorFingerprint = regexp.MustCompile(`^([0-9A-F]{2}:){31}[0-9A-F]{2}$`)

var monitorRoutes = []struct {
	method string
	path   *regexp.Regexp
	action string
}{
	{"POST", regexp.MustCompile(`^/v1/admin/hosts$`), "create"},
	{"POST", regexp.MustCompile(`^/v1/admin/hosts/` + monitorUUID + `/enroll$`), "enroll"},
	{"POST", regexp.MustCompile(`^/v1/admin/hosts/` + monitorUUID + `/revoke$`), "revoke"},
	{"GET", regexp.MustCompile(`^/v1/admin/requests/` + monitorUUID + `$`), "request"},
	{"POST", regexp.MustCompile(`^/v1/admin/requests/` + monitorUUID + `/approve$`), "approve"},
	{"POST", regexp.MustCompile(`^/v1/admin/requests/` + monitorUUID + `/reject$`), "reject"},
}

type monitorProxy struct {
	base   string
	client *http.Client
}

func (s *Server) ConfigureMonitor(base string, credentials *tls.Config) error {
	base, err := monitorURL(base)
	if err != nil {
		return err
	}
	if base == "" {
		s.monitor = nil
		return nil
	}
	if credentials == nil || credentials.RootCAs == nil || len(credentials.Certificates) == 0 {
		return errors.New("monitor requires panel mTLS credentials")
	}
	cfg := &tls.Config{
		MinVersion:   tls.VersionTLS12,
		ServerName:   monitorServerName,
		RootCAs:      credentials.RootCAs.Clone(),
		Certificates: credentials.Certificates,
	}
	s.monitor = &monitorProxy{base: base, client: &http.Client{
		Timeout:       15 * time.Second,
		Transport:     &http.Transport{TLSClientConfig: cfg, ForceAttemptHTTP2: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	return nil
}

func (s *Server) handleMonitor(w http.ResponseWriter, r *http.Request) {
	if s.monitor == nil || r.URL.EscapedPath() != r.URL.Path {
		notFound(w, r)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, monitorProxyPrefix)
	action := ""
	for _, route := range monitorRoutes {
		if r.Method == route.method && route.path.MatchString(path) {
			action = route.action
			break
		}
	}
	if action == "" {
		notFound(w, r)
		return
	}
	if r.URL.RawQuery != "" || r.URL.ForceQuery {
		monitorError(w, http.StatusBadRequest, "bad_request", "")
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, monitorBodyLimit))
	if err != nil {
		if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
			monitorError(w, http.StatusRequestEntityTooLarge, "too_large", "")
		} else {
			monitorError(w, http.StatusBadRequest, "bad_request", "")
		}
		return
	}
	actor, ok := s.sessionAdmin(r)
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "log in first")
		return
	}
	body, code, ok := monitorPayload(action, data)
	if !ok {
		monitorError(w, http.StatusBadRequest, "bad_request", "")
		return
	}
	if action == "approve" {
		if err := s.auth.Confirm(actor, code, s.trust.clientIP(r)); err != nil {
			if errors.Is(err, errTooManyAttempts) {
				monitorError(w, http.StatusTooManyRequests, "too_many_attempts", "code")
			} else {
				monitorError(w, http.StatusForbidden, "invalid_code", "code")
			}
			return
		}
	}
	s.monitor.serve(w, r, actor, path, action, body)
}

func monitorPayload(action string, data []byte) ([]byte, string, bool) {
	if action != "create" && action != "approve" && len(data) == 0 {
		return nil, "", true
	}
	var fields map[string]any
	if json.Unmarshal(data, &fields) != nil || fields == nil {
		return nil, "", false
	}
	switch action {
	case "create":
		name, _ := fields["name"].(string)
		if name == "" {
			return nil, "", false
		}
		for key, value := range fields {
			switch key {
			case "name", "location":
				if _, ok := value.(string); !ok {
					return nil, "", false
				}
			case "logs_allowed":
				if _, ok := value.(bool); !ok {
					return nil, "", false
				}
			default:
				return nil, "", false
			}
		}
		body, err := json.Marshal(fields)
		return body, "", err == nil
	case "approve":
		fingerprint, _ := fields["fingerprint"].(string)
		code, _ := fields["code"].(string)
		if len(fields) != 2 || !monitorFingerprint.MatchString(fingerprint) || code == "" {
			return nil, "", false
		}
		body, err := json.Marshal(map[string]string{"fingerprint": fingerprint})
		return body, code, err == nil
	default:
		return nil, "", len(fields) == 0
	}
}

func monitorError(w http.ResponseWriter, status int, code, field string) {
	writeJSON(w, status, map[string]string{"code": code, "field": field, "message": http.StatusText(status)})
}

func (p *monitorProxy) serve(w http.ResponseWriter, r *http.Request, actor, path, action string, body []byte) {
	unavailable := func() { monitorError(w, http.StatusBadGateway, "monitor_unavailable", "") }
	req, err := http.NewRequestWithContext(r.Context(), r.Method, p.base+path, bytes.NewReader(body))
	if err != nil {
		unavailable()
		return
	}
	req.Header.Set("X-Sylph-Actor", actor)
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		unavailable()
		return
	}
	defer resp.Body.Close()
	switch status := resp.StatusCode; status {
	case http.StatusNoContent:
		if action == "approve" || action == "reject" || action == "revoke" {
			w.WriteHeader(status)
			return
		}
	case http.StatusCreated, http.StatusOK:
		reply, err := io.ReadAll(io.LimitReader(resp.Body, monitorBodyLimit+1))
		if err == nil && len(reply) <= monitorBodyLimit && p.writeEnrollment(w, action, status, reply) {
			return
		}
	case http.StatusConflict:
		monitorError(w, status, "conflict", "fingerprint")
		return
	case http.StatusBadRequest, http.StatusNotFound, http.StatusGone, http.StatusRequestEntityTooLarge,
		http.StatusTooManyRequests, http.StatusServiceUnavailable:
		code := strings.ToLower(strings.ReplaceAll(http.StatusText(status), " ", "_"))
		monitorError(w, status, code, "")
		return
	}
	unavailable()
}

type monitorRequest struct {
	ID          string    `json:"id"`
	HostID      string    `json:"host_id"`
	Status      string    `json:"status"`
	ExpiresAt   time.Time `json:"expires_at"`
	Fingerprint string    `json:"fingerprint,omitempty"`
}

func (p *monitorProxy) writeEnrollment(w http.ResponseWriter, action string, status int, reply []byte) bool {
	if action == "request" && status == http.StatusOK {
		var details monitorRequest
		if json.Unmarshal(reply, &details) != nil || details.ID == "" || details.HostID == "" || details.Status == "" || details.ExpiresAt.IsZero() {
			return false
		}
		writeJSON(w, status, details)
		return true
	}
	if (action == "create" || action == "enroll") && status == http.StatusCreated {
		var invitation struct {
			monitorRequest
			Token           string `json:"token"`
			ServerName      string `json:"server_name"`
			RootFingerprint string `json:"root_fingerprint"`
			MonitorURL      string `json:"monitor_url"`
		}
		if json.Unmarshal(reply, &invitation) != nil || invitation.ID == "" || invitation.HostID == "" ||
			invitation.Status != "pending" || invitation.ExpiresAt.IsZero() || invitation.Token == "" ||
			invitation.ServerName != monitorServerName || !monitorFingerprint.MatchString(invitation.RootFingerprint) {
			return false
		}
		invitation.MonitorURL = p.base
		writeJSON(w, status, invitation)
		return true
	}
	return false
}
