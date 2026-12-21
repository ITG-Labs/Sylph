package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/ITG-Labs/sylph/pkg/logging"
	"github.com/ITG-Labs/sylph/pkg/mtls"
	"github.com/ITG-Labs/sylph/pkg/noderoute"
)

func (s *Server) registerRoutingRoutes(mux *http.ServeMux) {
	s.route(mux, "GET /v1/admin/profiles", s.handleProfileList, mtls.RolePanel)
	s.route(mux, "POST /v1/admin/profiles", s.handleProfileCreate, mtls.RolePanel)
	s.route(mux, "GET /v1/admin/profiles/{id}", s.handleProfileGet, mtls.RolePanel)
	s.route(mux, "PUT /v1/admin/profiles/{id}", s.handleProfileUpdate, mtls.RolePanel)
	s.route(mux, "DELETE /v1/admin/profiles/{id}", s.handleProfileDelete, mtls.RolePanel)
	s.route(mux, "GET /v1/admin/profiles/{id}/preview", s.handleProfilePreview, mtls.RolePanel)
	s.route(mux, "GET /v1/admin/geo-sources", s.handleGeoList, mtls.RolePanel)
	s.route(mux, "POST /v1/admin/geo-sources", s.handleGeoCreate, mtls.RolePanel)
	s.route(mux, "PATCH /v1/admin/geo-sources/{id}", s.handleGeoUpdate, mtls.RolePanel)
	s.route(mux, "DELETE /v1/admin/geo-sources/{id}", s.handleGeoDelete, mtls.RolePanel)
	s.route(mux, "GET /v1/admin/geo-sources/{id}", s.handleGeoGet, mtls.RolePanel)
	s.route(mux, "GET /v1/admin/geo-sources/{id}/categories", s.handleGeoCategories, mtls.RolePanel)
	s.route(mux, "POST /v1/admin/geo-sources/{id}/refresh", s.handleGeoRefresh, mtls.RolePanel)
}

func (s *Server) handleProfileList(w http.ResponseWriter, r *http.Request) {
	list, err := s.svc.ListProfiles(r.Context())
	if err != nil {
		s.writeServiceError(w, err, "profiles")
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleProfileCreate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string          `json:"name"`
		Doc  json.RawMessage `json:"doc"`
	}
	if !decodeJSON(w, r, &body, noderoute.MaxProfileRequestBytes, true) {
		return
	}
	v, err := s.svc.CreateProfile(r.Context(), body.Name, body.Doc)
	if err != nil {
		s.writeServiceError(w, err, "profile")
		return
	}
	s.logChange(r, "profile", "create", v.ID)
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) handleProfileGet(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	v, err := s.svc.GetProfile(r.Context(), id)
	if err != nil {
		s.writeServiceError(w, err, "profile")
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) handleProfileUpdate(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var body struct {
		Name     string          `json:"name"`
		Doc      json.RawMessage `json:"doc"`
		Revision int64           `json:"revision"`
	}
	if !decodeJSON(w, r, &body, noderoute.MaxProfileRequestBytes, true) {
		return
	}
	v, err := s.svc.UpdateProfile(r.Context(), id, body.Name, body.Doc, body.Revision)
	if err != nil {
		s.writeServiceError(w, err, "profile")
		return
	}
	s.logChange(r, "profile", "update", id)
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) handleProfileDelete(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if err := s.svc.DeleteProfile(r.Context(), id); err != nil {
		s.writeServiceError(w, err, "profile")
		return
	}
	s.logChange(r, "profile", "delete", id)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleProfilePreview(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	q, ok := readQuery(w, r, "node_id")
	if !ok {
		return
	}
	nodeID := q.optID("node_id")
	if !q.ok() {
		return
	}
	raw, err := s.svc.PreviewProfile(r.Context(), id, nodeID)
	if err != nil {
		s.writeServiceError(w, err, "profile")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(raw); err != nil {
		logging.RecordError(w, fmt.Errorf("write response: %w", err))
	}
}

func geoStatusOf(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 || len(raw) > maxHeartbeatBytes {
		return nil
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' || !json.Valid(raw) {
		return nil
	}
	return raw
}
