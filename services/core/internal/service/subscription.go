package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/ITG-Labs/sylph/services/core/internal/inbound"
	"github.com/ITG-Labs/sylph/services/core/internal/model"
	"github.com/ITG-Labs/sylph/services/core/internal/store"
)

const (
	StatusOK              = "ok"
	StatusExpired         = "expired"
	StatusTrafficExceeded = "traffic_exceeded"
	StatusHWIDRequired    = "hwid_required"
	StatusDeviceLimit     = "device_limit"
	StatusTrialUsed       = "trial_used"
)

const trafficHistoryDays = 30

type SubscriptionRequest struct {
	SubToken    string
	HWID        string
	UserAgent   string
	DeviceOS    string
	DeviceModel string
	XHTTP       bool
	Daily       bool
}

type Connection struct {
	Name        string          `json:"name"`
	NodeID      int64           `json:"node_id"`
	Address     string          `json:"address"`
	Port        int             `json:"port"`
	UUID        string          `json:"uuid"`
	Flow        string          `json:"flow"`
	Transport   string          `json:"transport"`
	Security    string          `json:"security"`
	SNI         string          `json:"sni"`
	PublicKey   string          `json:"public_key"`
	ShortID     string          `json:"short_id"`
	Fingerprint string          `json:"fingerprint"`
	Path        string          `json:"path,omitempty"`
	Host        string          `json:"host,omitempty"`
	Mode        string          `json:"mode,omitempty"`
	Extra       json.RawMessage `json:"extra,omitempty"`
	ALPN        []string        `json:"alpn,omitempty"`
}

type SubscriptionView struct {
	Status            string             `json:"status"`
	TrafficUsedBytes  int64              `json:"traffic_used_bytes"`
	TrafficLimitBytes *int64             `json:"traffic_limit_bytes"`
	RemainingBytes    *int64             `json:"traffic_remaining_bytes,omitempty"`
	ExpiresAt         *time.Time         `json:"expires_at"`
	Connections       []Connection       `json:"connections"`
	Daily             []store.DayTraffic `json:"daily,omitempty"`
	Title             string             `json:"title"`
	SupportURL        string             `json:"support_url"`
	ClientRouting     *ClientRoutingFeed `json:"client_routing,omitempty"`
}

func (s *Service) Subscription(ctx context.Context, req SubscriptionRequest) (*SubscriptionView, error) {
	u, err := s.store.GetUserBySubToken(ctx, req.SubToken)
	if err != nil {
		return nil, err
	}
	if u.Status == model.UserBanned {
		s.log.LogAttrs(ctx, slog.LevelInfo, "subscription_view",
			slog.Int64("user_id", u.ID),
			slog.String("status", model.UserBanned),
			slog.String("client", clientFamily(req.UserAgent)))
		return nil, store.ErrNotFound
	}
	view, err := s.subscriptionView(ctx, u, req)
	if err != nil {
		return nil, err
	}
	view.Title = defaultSubsTitle
	if brand, err := s.store.GetSettings(ctx); err != nil {
		s.log.LogAttrs(ctx, slog.LevelWarn, "settings_unavailable", slog.String("error", err.Error()))
	} else {
		view.Title, view.SupportURL = brand.SubsTitle, brand.SubsSupportURL
	}
	if feed, err := s.clientRoutingFeed(ctx); err != nil {
		s.log.LogAttrs(ctx, slog.LevelWarn, "client_routing_unavailable", slog.String("error", err.Error()))
	} else {
		view.ClientRouting = feed
	}
	s.log.LogAttrs(ctx, slog.LevelInfo, "subscription_view",
		slog.Int64("user_id", u.ID),
		slog.String("status", view.Status),
		slog.String("client", clientFamily(req.UserAgent)),
		slog.Int("connections", len(view.Connections)))
	return view, nil
}

func (s *Service) subscriptionView(ctx context.Context, u *model.User, req SubscriptionRequest) (*SubscriptionView, error) {
	view := &SubscriptionView{Connections: []Connection{}}
	sub, err := s.store.GetActiveSubscription(ctx, u.ID)
	if errors.Is(err, store.ErrNotFound) {
		view.Status = StatusExpired
		return view, nil
	}
	if err != nil {
		return nil, err
	}
	plan, err := s.store.GetPlan(ctx, sub.PlanID)
	if err != nil {
		return nil, err
	}
	view.ExpiresAt = sub.PaidUntil
	view.TrafficUsedBytes, view.TrafficLimitBytes = TrafficTotals(sub)
	if req.Daily {
		if view.TrafficLimitBytes != nil {
			var remaining int64
			for _, pool := range sub.Pools {
				remaining = satSum(remaining, max(*pool.TrafficLimitBytes-pool.UsedBytes, 0))
			}
			view.RemainingBytes = &remaining
		}
		daily, err := s.store.UserDailyTraffic(ctx, u.ID, trafficHistoryDays)
		if err != nil {
			s.log.LogAttrs(ctx, slog.LevelWarn, "daily_traffic_unavailable",
				slog.Int64("user_id", u.ID), slog.String("error", err.Error()))
		} else {
			view.Daily = daily
		}
	}
	if sub.TrafficExhausted {
		view.Status = StatusTrafficExceeded
		return view, nil
	}
	if plan.HWIDRequired && req.HWID == "" {
		view.Status = StatusHWIDRequired
		return view, nil
	}
	if req.HWID != "" {
		device := store.DeviceInfo{HWID: req.HWID, UserAgent: req.UserAgent, OS: req.DeviceOS, Model: req.DeviceModel}
		verdict := store.DeviceAllowed
		if plan.Trial && plan.HWIDRequired {
			verdict, err = s.store.RegisterTrialDevice(ctx, u.ID, device, plan.DeviceLimit)
		} else {
			var allowed bool
			allowed, err = s.store.RegisterDevice(ctx, u.ID, device, plan.DeviceLimit)
			if !allowed {
				verdict = store.DeviceOverLimit
			}
		}
		if err != nil {
			return nil, err
		}
		switch verdict {
		case store.DeviceOverLimit:
			view.Status = StatusDeviceLimit
			return view, nil
		case store.DeviceTrialTaken:
			s.log.LogAttrs(ctx, slog.LevelInfo, "trial_device_taken", slog.Int64("user_id", u.ID))
			view.Status = StatusTrialUsed
			return view, nil
		}
	}
	view.Status = StatusOK
	keys, err := s.store.GetUserKeys(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	if len(keys) == 0 {
		return view, nil
	}
	conns, err := s.connections(ctx, sub.ID, keys[0].UUID, req.XHTTP)
	if err != nil {
		return nil, err
	}
	view.Connections = conns
	return view, nil
}

func TrafficTotals(sub *model.Subscription) (used int64, limit *int64) {
	used = sub.TrafficUsedBytes
	if sub.MainIdle && len(sub.Pools) > 0 {
		used, limit = sub.Pools[0].UsedBytes, sub.Pools[0].TrafficLimitBytes
		return addPools(used, limit, sub.Pools[1:])
	}
	return addPools(used, limit, sub.Pools)
}

func addPools(used int64, limit *int64, pools []model.PoolUsage) (int64, *int64) {
	for _, p := range pools {
		used = satSum(used, p.UsedBytes)
		if limit != nil && p.TrafficLimitBytes != nil {
			total := satSum(*limit, *p.TrafficLimitBytes)
			limit = &total
		} else {
			limit = nil
		}
	}
	return used, limit
}

func satSum(a, b int64) int64 {
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

func (s *Service) connections(ctx context.Context, periodID int64, uuid string, xhttp bool) ([]Connection, error) {
	all, err := s.store.ListPeriodEndpoints(ctx, periodID)
	if err != nil {
		return nil, err
	}
	endpoints := all[:0]
	for _, e := range all {
		if e.Inbound.Transport == inbound.TransportTCP || (xhttp && e.NodeXHTTP) {
			endpoints = append(endpoints, e)
		}
	}
	perNode := map[int64]int{}
	for _, e := range endpoints {
		perNode[e.Inbound.NodeID]++
	}
	out := make([]Connection, 0, len(endpoints))
	for _, e := range endpoints {
		spec, err := SpecOf(&e.Inbound)
		if err != nil {
			return nil, err
		}
		c := Connection{
			Name: e.NodeName, NodeID: e.Inbound.NodeID, Address: e.NodeAddress, Port: spec.Port, UUID: uuid,
			Flow: inbound.Flow(spec.Transport, spec.Security), Transport: spec.Transport, Security: spec.Security,
		}
		if perNode[e.Inbound.NodeID] > 1 {
			label := spec.Label
			if label == "" {
				label = spec.Tag
			}
			c.Name = e.NodeName + " · " + label
		}
		if r := spec.Reality; r != nil {
			pub, err := inbound.PublicKey(r.PrivateKey)
			if err != nil {
				return nil, err
			}
			c.PublicKey, c.Fingerprint = pub, r.Fingerprint
			if len(r.ServerNames) > 0 {
				c.SNI = r.ServerNames[0]
			}
			if len(r.ShortIDs) > 0 {
				c.ShortID = r.ShortIDs[0]
			}
		}
		if t := spec.TLS; t != nil {
			ep := t.Client()
			c.Address, c.Port, c.SNI, c.Host = ep.Address, ep.Port, ep.SNI, ep.Host
			c.Fingerprint, c.ALPN = t.Fingerprint, t.ALPN
		}
		if x := spec.XHTTP; x != nil {
			c.Path, c.Mode = x.Path, x.ClientMode
			extra, err := x.LinkExtraJSON()
			if err != nil {
				return nil, err
			}
			if string(extra) != "{}" {
				c.Extra = extra
			}
		}
		out = append(out, c)
	}
	uniqueNames(out)
	return out, nil
}

func uniqueNames(conns []Connection) {
	taken := make(map[string]bool, len(conns))
	for i := range conns {
		name := conns[i].Name
		for n := 2; taken[name]; n++ {
			name = fmt.Sprintf("%s %d", conns[i].Name, n)
		}
		taken[name] = true
		conns[i].Name = name
	}
}

func clientFamily(ua string) string {
	family := ua
	if i := strings.IndexAny(family, "/ ;("); i >= 0 {
		family = family[:i]
	}
	if len(family) > 32 {
		family = family[:32]
	}
	if family == "" {
		return "unknown"
	}
	return family
}
