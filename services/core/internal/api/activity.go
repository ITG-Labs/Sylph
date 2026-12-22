package api

import (
	"context"
	"maps"
	"net/http"
	"sync"
	"time"

	"github.com/ITG-Labs/sylph/pkg/mtls"
)

const (
	activityQueueSize     = 128
	activityIdentityLimit = 1024
	activityInterval      = 30 * time.Second
	activityTimeout       = 2 * time.Second
)

type activityIdentity struct {
	cn, role string
}

type activity struct {
	id activityIdentity
	at time.Time
}

type activityQueue struct {
	mu      sync.Mutex
	recent  map[activityIdentity]time.Time
	pending []activity
	running bool
	record  func(context.Context, string, string, time.Time) error
}

func (q *activityQueue) enqueue(cn, role string) {
	now := time.Now()
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.record == nil || len(q.pending) >= activityQueueSize {
		return
	}
	id := activityIdentity{cn, role}
	if now.Sub(q.recent[id]) < activityInterval {
		return
	}
	if q.recent == nil {
		q.recent = make(map[activityIdentity]time.Time)
	}
	if len(q.recent) >= activityIdentityLimit {
		maps.DeleteFunc(q.recent, func(_ activityIdentity, at time.Time) bool {
			return now.Sub(at) >= activityInterval
		})
		if len(q.recent) >= activityIdentityLimit {
			return
		}
	}
	q.recent[id] = now
	q.pending = append(q.pending, activity{id, now})
	if !q.running {
		q.running = true
		go q.drain()
	}
}

func (q *activityQueue) drain() {
	for {
		q.mu.Lock()
		if len(q.pending) == 0 {
			q.running = false
			q.mu.Unlock()
			return
		}
		a := q.pending[0]
		q.pending = q.pending[1:]
		if time.Since(a.at) >= activityTimeout {
			q.mu.Unlock()
			continue
		}
		q.recent[a.id] = time.Now()
		q.mu.Unlock()

		ctx, cancel := context.WithDeadline(context.Background(), a.at.Add(activityTimeout))
		_ = q.record(ctx, a.id.cn, a.id.role, a.at.UTC())
		cancel()
	}
}

func serviceRequest(r *http.Request, role string) bool {
	if r.Pattern == "DELETE /v1/admin/services/{cn}" && r.PathValue("cn") == clientCN(r) {
		return false
	}
	switch role {
	case mtls.RoleBot, mtls.RoleSubs, mtls.RoleCron, mtls.RolePanel, mtls.RoleMonitor:
		return r.Pattern != "POST /v1/services/heartbeat"
	}
	return false
}

type activityWriter struct {
	statusWriter
	failed bool
}

func (w *activityWriter) WriteHeader(code int) {
	if code >= 100 && code < 200 && code != http.StatusSwitchingProtocols {
		w.ResponseWriter.WriteHeader(code)
		return
	}
	w.statusWriter.WriteHeader(code)
}

func (w *activityWriter) Write(b []byte) (int, error) {
	n, err := w.statusWriter.Write(b)
	if err != nil || n != len(b) {
		w.failed = true
	}
	return n, err
}

func (w *activityWriter) successful() bool {
	return !w.failed && (w.status == 0 || w.status >= 200 && w.status < 300)
}
