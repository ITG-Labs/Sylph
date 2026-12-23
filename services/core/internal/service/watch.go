package service

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ITG-Labs/sylph/pkg/mtls"
	"github.com/ITG-Labs/sylph/pkg/telemetry"
	"github.com/ITG-Labs/sylph/services/core/internal/store"
)

type WatchConfig struct {
	URL, ServerName, MonitorCN, CertPath, KeyPath, CAPath, Token string
	ChatIDs                                                      []int64
}

type watcher struct {
	svc              *Service
	cfg              WatchConfig
	client, telegram *http.Client
	sendURL          string
}

func (s *Service) RunWatch(ctx context.Context, cfg WatchConfig) error {
	w, err := s.newWatcher(cfg, os.Getenv("SYLPH_WATCH_TELEGRAM_API"))
	if err != nil {
		return err
	}
	defer w.client.CloseIdleConnections()
	defer w.telegram.CloseIdleConnections()
	now := time.Now()
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		step, cancel := context.WithTimeout(ctx, 25*time.Second)
		err = w.tick(step, now.UTC())
		cancel()
		if err != nil && ctx.Err() == nil {
			s.log.Warn("monitor_watch_failed", "error", err.Error())
		}
		select {
		case <-ctx.Done():
			return nil
		case now = <-ticker.C:
		}
	}
	return nil
}

func (s *Service) newWatcher(cfg WatchConfig, telegramAPI string) (*watcher, error) {
	u, err := url.Parse(cfg.URL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		(u.Path != "" && u.Path != "/") || cfg.ServerName == "" || strings.TrimSpace(cfg.MonitorCN) == "" {
		return nil, errors.New("invalid Monitor watch endpoint or identity")
	}
	cfg.URL = u.JoinPath("/v1/watch/status").String()
	if (cfg.Token == "") != (len(cfg.ChatIDs) == 0) || strings.ContainsAny(cfg.Token, "/?#%\\ \t\r\n") || slices.Contains(cfg.ChatIDs, 0) {
		return nil, errors.New("invalid Monitor watch Telegram configuration")
	}
	cfg.ChatIDs = slices.Clone(cfg.ChatIDs)
	slices.Sort(cfg.ChatIDs)
	cfg.ChatIDs = slices.Compact(cfg.ChatIDs)
	if telegramAPI == "" {
		telegramAPI = "https://api.telegram.org"
	} else {
		local, err := url.Parse(telegramAPI)
		if err != nil || local.Scheme != "http" || !net.ParseIP(local.Hostname()).IsLoopback() || local.User != nil ||
			local.Path != "" || local.RawQuery != "" || local.ForceQuery || local.Fragment != "" {
			return nil, errors.New("watch Telegram override must be an HTTP loopback origin")
		}
	}
	cert, err := tls.LoadX509KeyPair(cfg.CertPath, cfg.KeyPath)
	if err != nil {
		return nil, err
	}
	leaf := cert.Leaf
	if role, ok := mtls.RoleOf(leaf); !ok || role != mtls.RoleCoreWatch || leaf.Subject.CommonName != mtls.RoleCoreWatch ||
		leaf.IsCA || len(leaf.ExtKeyUsage) != 1 || leaf.ExtKeyUsage[0] != x509.ExtKeyUsageClientAuth {
		return nil, errors.New("expected dedicated core-watch client certificate")
	}
	data, err := os.ReadFile(cfg.CAPath)
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(data) {
		return nil, errors.New("invalid Monitor watch CA")
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		return nil, err
	}
	tc := &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}, RootCAs: roots, ServerName: cfg.ServerName}
	stop := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &watcher{
		svc: s, cfg: cfg,
		client:   &http.Client{Timeout: 7 * time.Second, CheckRedirect: stop, Transport: &http.Transport{TLSClientConfig: tc, DisableKeepAlives: true}},
		telegram: &http.Client{Timeout: 10 * time.Second, CheckRedirect: stop, Transport: &http.Transport{}},
		sendURL:  telegramAPI + "/bot" + cfg.Token + "/sendMessage",
	}, nil
}

func (w *watcher) status(ctx context.Context, now time.Time) *telemetry.WatchStatus {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, w.cfg.URL, nil)
	if err != nil {
		return nil
	}
	resp, err := w.client.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4097))
	var status struct {
		At           time.Time `json:"at"`
		Healthy      *bool     `json:"healthy"`
		Enabled      *bool     `json:"enabled"`
		ThresholdSec int       `json:"threshold_sec"`
		Revision     int64     `json:"revision"`
	}
	if err != nil || len(data) > 4096 || json.Unmarshal(data, &status) != nil || status.Healthy == nil || status.Enabled == nil ||
		status.Revision < 1 || status.ThresholdSec < 1 || status.ThresholdSec > 86400 ||
		status.At.Before(now.Add(-time.Minute)) || status.At.After(now.Add(time.Minute)) {
		return nil
	}
	return &telemetry.WatchStatus{At: status.At, Healthy: *status.Healthy, Enabled: *status.Enabled, ThresholdSec: status.ThresholdSec, Revision: status.Revision}
}

func (s *Service) observeWatch(ctx context.Context, cfg WatchConfig, at time.Time, status *telemetry.WatchStatus) error {
	return s.store.UpdateWatch(ctx, cfg.MonitorCN, cfg.ChatIDs, at, func(st *store.WatchState, seen *time.Time) *telemetry.WatchEvent {
		if status != nil && status.Revision > st.Revision {
			st.Revision, st.Enabled, st.ThresholdSec = status.Revision, status.Enabled, status.ThresholdSec
		}
		if !st.Enabled {
			st.HeartbeatSince, st.APISince = nil, nil
			st.AwaitingHeartbeat = false
			if st.Level == 0 {
				return nil
			}
			st.Level = 0
			return &telemetry.WatchEvent{State: "disabled", Source: "both"}
		}
		if seen != nil && (st.HeartbeatSince == nil || seen.After(*st.HeartbeatSince)) {
			st.HeartbeatSince = seen
			st.AwaitingHeartbeat = false
		} else if st.HeartbeatSince == nil {
			st.HeartbeatSince = &at
		}
		if status != nil && status.Healthy {
			st.APISince = nil
		} else if st.APISince == nil {
			st.APISince = &at
		}
		threshold := time.Duration(st.ThresholdSec) * time.Second
		heartbeatLost := at.Sub(*st.HeartbeatSince) >= threshold
		if heartbeatLost {
			st.AwaitingHeartbeat = true
		}
		apiLost := st.APISince != nil && at.Sub(*st.APISince) >= threshold
		switch {
		case heartbeatLost && apiLost && st.Level < 2:
			st.Level = 2
			return &telemetry.WatchEvent{State: "critical", Source: "both"}
		case (heartbeatLost || apiLost) && st.Level == 0:
			st.Level = 1
			source := "api"
			if heartbeatLost {
				source = "heartbeat"
			}
			return &telemetry.WatchEvent{State: "warning", Source: source}
		case st.Level > 0 && !st.AwaitingHeartbeat && seen != nil && st.APISince == nil:
			st.Level = 0
			return &telemetry.WatchEvent{State: "recovered", Source: "both"}
		}
		return nil
	})
}

func (w *watcher) tick(ctx context.Context, at time.Time) error {
	status := w.status(ctx, at)
	if err := w.svc.observeWatch(ctx, w.cfg, at, status); err != nil {
		return err
	}
	var workers sync.WaitGroup
	errs := make(chan error, len(w.cfg.ChatIDs))
	for _, chat := range w.cfg.ChatIDs {
		workers.Go(func() {
			if err := w.deliver(ctx, chat); err != nil {
				errs <- err
			}
		})
	}
	workers.Wait()
	close(errs)
	return <-errs
}

func (w *watcher) deliver(ctx context.Context, chat int64) error {
	event, err := w.svc.store.ClaimWatch(ctx, w.cfg.MonitorCN, chat)
	if err != nil || event == nil {
		return err
	}
	sent := w.send(ctx, chat, event.Text())
	if err := w.svc.store.FinishWatch(ctx, event.ID, chat, sent); err != nil {
		return err
	}
	if !sent {
		return errors.New("watch Telegram delivery failed")
	}
	return nil
}

func (w *watcher) send(ctx context.Context, chat int64, text string) bool {
	data, err := json.Marshal(map[string]any{"chat_id": chat, "text": text})
	if err != nil {
		return false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.sendURL, bytes.NewReader(data))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := w.telegram.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	var result struct {
		OK bool `json:"ok"`
	}
	return resp.StatusCode == http.StatusOK && json.NewDecoder(io.LimitReader(resp.Body, 65536)).Decode(&result) == nil && result.OK
}
