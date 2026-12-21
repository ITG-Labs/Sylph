package api

import (
	"net/http"
	"net/url"

	"github.com/ITG-Labs/sylph/services/core/internal/service"
)

func (s *Server) handleGeoList(w http.ResponseWriter, r *http.Request) {
	q, ok := readQuery(w, r, "scope")
	if !ok {
		return
	}
	var list any
	var err error
	if q.values.Has("scope") {
		list, err = s.svc.GeoList(r.Context(), q.str("scope"), 0)
	} else {
		list, err = s.svc.ListGeoSources(r.Context())
	}
	if err != nil {
		s.writeServiceError(w, err, "geo sources")
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleGeoGet(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if r.URL.RawQuery != "" {
		q, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil || len(q) != 1 || len(q["status"]) != 1 || q.Get("status") != "1" {
			writeFieldError(w, http.StatusBadRequest, "bad_request", "status", "only status=1 is supported")
			return
		}
		status, err := s.svc.GeoSourceStatus(r.Context(), id)
		if err != nil {
			s.writeServiceError(w, err, "geo source")
			return
		}
		writeJSON(w, http.StatusOK, status)
		return
	}
	list, err := s.svc.GeoList(r.Context(), "", id)
	if err != nil {
		s.writeServiceError(w, err, "geo source")
		return
	}
	writeJSON(w, http.StatusOK, list.Sources[0])
}

func (s *Server) handleGeoCategories(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	c, err := s.svc.GeoCategories(r.Context(), id)
	if err != nil {
		s.writeServiceError(w, err, "geo source")
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (s *Server) geoResult(w http.ResponseWriter, r *http.Request, id, job int64, action string) {
	s.logChange(r, "geo_source", action, id)
	if job != 0 {
		writeJSON(w, http.StatusAccepted, map[string]int64{"id": id, "job_id": job})
	} else {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}
}

func (s *Server) handleGeoCreate(w http.ResponseWriter, r *http.Request) {
	var body service.GeoSourceInput
	if !decodeBody(w, r, &body) {
		return
	}
	g, err := s.svc.CreateGeoSource(r.Context(), body)
	if err != nil {
		s.writeServiceError(w, err, "geo source")
		return
	}
	s.geoResult(w, r, g.ID, g.InitialJobID, "create")
}

func (s *Server) handleGeoUpdate(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	var patch service.GeoPatch
	if !ok || !decodeBody(w, r, &patch) {
		return
	}
	job, err := s.svc.ChangeGeo(r.Context(), id, patch, false)
	if err != nil {
		s.writeServiceError(w, err, "geo source")
		return
	}
	s.geoResult(w, r, id, job, "update")
}

func (s *Server) handleGeoRefresh(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	var body struct {
		Revision int64 `json:"revision"`
	}
	if !ok || !decodeBody(w, r, &body) {
		return
	}
	job, err := s.svc.ChangeGeo(r.Context(), id, service.GeoPatch{Revision: body.Revision}, true)
	if err != nil {
		s.writeServiceError(w, err, "geo source")
		return
	}
	s.geoResult(w, r, id, job, "refresh")
}

func (s *Server) handleGeoDelete(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	q, ok := readQuery(w, r, "revision")
	if !ok {
		return
	}
	revision := q.int("revision", 1, 1<<62, 0)
	if !q.ok() {
		return
	}
	if err := s.svc.DeleteGeoRevision(r.Context(), id, revision); err != nil {
		s.writeServiceError(w, err, "geo source")
		return
	}
	s.geoResult(w, r, id, 0, "delete")
}
