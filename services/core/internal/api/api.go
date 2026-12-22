package api

import (
	"crypto/tls"
	"log/slog"
	"net/http"

	"github.com/ITG-Labs/sylph/internal/version"
	"github.com/ITG-Labs/sylph/pkg/mtls"
	"github.com/ITG-Labs/sylph/services/core/internal/service"
)

type Server struct {
	svc      *service.Service
	log      *slog.Logger
	revoked  *mtls.RevocationList
	machine  map[string]bool
	activity activityQueue
}

func NewServer(svc *service.Service, log *slog.Logger, revoked *mtls.RevocationList) *Server {
	s := &Server{svc: svc, log: log, revoked: revoked, machine: map[string]bool{}}
	if svc != nil {
		s.activity.record = svc.RecordActivity
	}
	return s
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "version": version.Version})
	})
	s.registerSyncRoutes(mux)
	s.registerServiceRoutes(mux)
	s.registerAdminRoutes(mux)
	s.registerMonitorRoutes(mux)
	s.registerPrivateRoutes(mux)
	s.registerUserAdminRoutes(mux)
	s.registerAddressRoutes(mux)
	s.registerPaymentAdminRoutes(mux)
	s.registerNotificationRoutes(mux)
	s.registerBotRoutes(mux)
	s.registerOnlineRoutes(mux)
	return s.middleware(mux)
}

func (s *Server) ListenAndServe(addr string, tlsConfig *tls.Config) error {
	srv := &http.Server{Addr: addr, Handler: s.Handler(), TLSConfig: tlsConfig}
	return srv.ListenAndServeTLS("", "")
}
