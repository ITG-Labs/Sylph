package service

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"regexp"

	"github.com/ITG-Labs/sylph/pkg/noderoute"
	"github.com/ITG-Labs/sylph/services/core/internal/inbound"
	"github.com/ITG-Labs/sylph/services/core/internal/store"
)

type NodeUser struct {
	UUID     string   `json:"uuid"`
	PlanID   int64    `json:"plan_id"`
	EgressIP string   `json:"egress_ip,omitempty"`
	Inbounds []string `json:"inbounds,omitempty"`
}

type SyncGeoSource struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	URL       string `json:"url,omitempty"`
	SHA256URL string `json:"sha256_url,omitempty"`
	SHA256    string `json:"sha256,omitempty"`
	Size      int64  `json:"size,omitempty"`
}

type SyncGeo struct {
	Version    int             `json:"version,omitempty"`
	Generation int64           `json:"generation,omitempty"`
	Sources    []SyncGeoSource `json:"sources"`
}

type SyncInbound struct {
	Tag       string           `json:"tag"`
	Port      int              `json:"port"`
	Protocol  string           `json:"protocol"`
	Transport string           `json:"transport"`
	Security  string           `json:"security"`
	Flow      string           `json:"flow"`
	Reality   *inbound.Reality `json:"reality,omitempty"`
	XHTTP     *inbound.XHTTP   `json:"xhttp,omitempty"`
	TLS       *inbound.TLS     `json:"tls,omitempty"`
}

type AgentCaps = store.AgentCaps

type SyncResponse struct {
	Version     int64              `json:"version"`
	Users       []NodeUser         `json:"users"`
	Inbounds    []SyncInbound      `json:"inbounds"`
	Routing     *noderoute.Profile `json:"routing,omitempty"`
	ServiceKeys []string           `json:"service_keys,omitempty"`
	Geo         *SyncGeo           `json:"geo,omitempty"`
}

func (s *Service) SyncNodeUsers(ctx context.Context, nodeCN string, knownVersion int64, caps AgentCaps) (*SyncResponse, error) {
	node, err := s.store.NodeSync(ctx, nodeCN)
	if err != nil {
		return nil, err
	}
	full := node.AgentCaps != caps
	if node.GeoV2 != caps.GeoV2 {
		if err := s.store.RegisterNodeGeo(ctx, node.ID, caps.GeoV2); err != nil {
			return nil, err
		}
		node, err = s.store.NodeSync(ctx, nodeCN)
		if err != nil {
			return nil, err
		}
	}
	if !node.GeoActive && s.store.ManagedGeo() {
		active, err := s.store.TryActivateGeo(ctx, "server")
		if err != nil {
			return nil, err
		}
		if active {
			node, err = s.store.NodeSync(ctx, nodeCN)
			if err != nil {
				return nil, err
			}
		}
	}
	for range 3 {
		if node.GeoV2 != caps.GeoV2 {
			return nil, store.ErrConflict
		}
		if node.GeoActive && node.ProfileID != 0 && !caps.GeoV2 {
			return nil, store.ErrGeoAgent
		}
		resp := &SyncResponse{Version: node.UsersVersion}
		var buildErr error
		full = full || node.AgentCaps != caps || node.UsersVersion != knownVersion
		if full {
			resp, buildErr = s.syncResponse(ctx, node, caps)
		}
		if buildErr == nil {
			confirmed, err := s.store.ConfirmNodeSync(ctx, nodeCN, node, caps)
			if err != nil {
				return nil, err
			}
			if confirmed {
				return resp, nil
			}
		}
		current, err := s.store.NodeSync(ctx, nodeCN)
		if err != nil {
			return nil, err
		}
		if buildErr != nil && current == node {
			return nil, buildErr
		}
		node = current
	}
	return nil, store.ErrConflict
}

func (s *Service) syncResponse(ctx context.Context, node store.NodeSyncState, caps AgentCaps) (*SyncResponse, error) {
	perInbound := caps.PerInbound
	list := s.store.ListNodeKeysLegacy
	if perInbound {
		list = s.store.ListNodeKeys
	}
	keys, err := list(ctx, node.ID)
	if err != nil {
		return nil, err
	}
	nodeUsers := make([]NodeUser, 0, len(keys))
	for _, k := range keys {
		u := NodeUser{UUID: k.UUID, PlanID: k.PlanID, EgressIP: k.EgressIP}
		if perInbound {
			u.Inbounds = k.Inbounds
		}
		nodeUsers = append(nodeUsers, u)
	}
	stored, err := s.store.ListActiveNodeInbounds(ctx, node.ID)
	if err != nil {
		return nil, err
	}
	inbounds := make([]SyncInbound, 0, len(stored))
	for i := range stored {
		spec, err := SpecOf(&stored[i])
		if err != nil {
			return nil, err
		}
		if spec.Transport != inbound.TransportTCP && !caps.XHTTP {
			continue
		}
		inbounds = append(inbounds, SyncInbound{
			Tag: spec.Tag, Port: spec.Port, Protocol: spec.Protocol, Transport: spec.Transport,
			Security: spec.Security, Flow: inbound.Flow(spec.Transport, spec.Security), Reality: spec.Reality,
			XHTTP: spec.XHTTP, TLS: spec.TLS,
		})
	}
	serviceKeys, err := s.store.ServiceKeys(ctx, node.ID)
	if err != nil {
		return nil, err
	}
	routing, geo, err := s.nodeRouting(ctx, node)
	if err != nil {
		s.log.LogAttrs(ctx, slog.LevelError, "node_routing_failed", slog.Int64("node_id", node.ID), slog.String("error", err.Error()))
		return nil, err
	}
	return &SyncResponse{Version: node.UsersVersion, Users: nodeUsers, Inbounds: inbounds, Routing: routing, ServiceKeys: serviceKeys, Geo: geo}, nil
}

var geoSHA = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (s *Service) OpenNodeGeo(ctx context.Context, cn, sha string) (*os.File, error) {
	if cn == "" || s.geoDir == "" || !geoSHA.MatchString(sha) {
		return nil, store.ErrNotFound
	}
	node, err := s.store.NodeSync(ctx, cn)
	if err != nil {
		return nil, err
	}
	if !node.GeoActive || !node.GeoV2 || node.ProfileID == 0 {
		return nil, store.ErrNotFound
	}
	_, geo, err := s.effectiveProfile(ctx, node.ProfileID, node.ID)
	if errors.Is(err, store.ErrStaleRevision) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if geo == nil {
		return nil, store.ErrNotFound
	}
	var size int64
	for _, src := range geo.Sources {
		if src.SHA256 == sha {
			size = src.Size
			break
		}
	}
	if size == 0 {
		return nil, store.ErrNotFound
	}
	current, err := s.store.NodeSync(ctx, cn)
	if err != nil {
		return nil, err
	}
	if current != node {
		return nil, store.ErrNotFound
	}
	file, err := os.OpenInRoot(s.geoDir, sha+".dat")
	if errors.Is(err, os.ErrNotExist) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() != size {
		file.Close()
		return nil, errors.New("invalid published geo file")
	}
	return file, nil
}
