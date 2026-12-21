package service

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/ITG-Labs/sylph/pkg/clientroute"
	"github.com/ITG-Labs/sylph/pkg/noderoute"
	"github.com/ITG-Labs/sylph/services/core/internal/store"
)

type GeoDependency struct {
	ProfileID   int64    `json:"profile_id,omitempty"`
	ProfileName string   `json:"profile_name,omitempty"`
	RuleIndex   int      `json:"rule_index"`
	RuleName    string   `json:"rule_name"`
	Disabled    bool     `json:"disabled"`
	Missing     []string `json:"missing"`
	NodeIDs     []int64  `json:"node_ids"`
}

type GeoSourceView struct {
	store.GeoRecord
	Ready        bool            `json:"ready"`
	Protected    bool            `json:"protected"`
	Dependencies []GeoDependency `json:"dependencies"`
	Nodes        []GeoNodeStatus `json:"nodes"`
}

type GeoSRSStatus struct {
	Status    string     `json:"status"`
	Release   string     `json:"release"`
	FetchedAt *time.Time `json:"fetched_at"`
	CheckedAt *time.Time `json:"checked_at"`
	Error     string     `json:"error"`
}

type GeoIncompatibleNode struct {
	NodeID    int64  `json:"node_id"`
	Name      string `json:"name"`
	ProfileID int64  `json:"profile_id"`
}

type GeoList struct {
	Ready             bool                  `json:"ready"`
	Sources           []GeoSourceView       `json:"sources"`
	Problems          []GeoDependency       `json:"problems"`
	IncompatibleNodes []GeoIncompatibleNode `json:"incompatible_nodes"`
	SRS               *GeoSRSStatus         `json:"srs"`
}

func protectedGeo(name string) bool { return name == "geoip" || name == "geosite" }

func (s *Service) GeoSourceStatus(ctx context.Context, id int64) (store.GeoSourceStatus, error) {
	v, err := s.store.GeoSourceStatus(ctx, id)
	if err != nil {
		return store.GeoSourceStatus{}, err
	}
	v.LastError = publicGeoError(v.LastError)
	if v.Job != nil {
		v.Job.Error = publicGeoError(v.Job.Error)
	}
	return v, nil
}

func publicGeoError(reason string) string {
	switch reason {
	case geoDownloadFailed, geoPublicationFailed, geoRevisionChanged, "interrupted":
		return reason
	}
	return ""
}

func (s *Service) GeoList(ctx context.Context, scope string, id int64) (*GeoList, error) {
	if id == 0 && scope != "client" && scope != "server" {
		return nil, fieldErr("scope", "must be server or client")
	}
	data, err := s.store.GeoOverview(ctx, scope, id)
	if err != nil {
		return nil, err
	}
	out := &GeoList{Ready: data.Ready, Sources: make([]GeoSourceView, len(data.Sources)), Problems: []GeoDependency{}, IncompatibleNodes: []GeoIncompatibleNode{}}
	byName := map[string]*GeoSourceView{}
	for i, src := range data.Sources {
		scope = src.Scope
		out.Sources[i] = GeoSourceView{GeoRecord: src, Ready: data.Ready, Protected: protectedGeo(src.Name), Dependencies: []GeoDependency{}, Nodes: []GeoNodeStatus{}}
		byName[src.Name] = &out.Sources[i]
	}
	if scope == "client" {
		err = out.clientDependencies(data, byName)
	} else {
		err = s.serverDependencies(out, data, byName)
	}
	return out, err
}

func (out *GeoList) clientDependencies(data store.GeoOverview, byName map[string]*GeoSourceView) error {
	cr := data.Client
	status := &GeoSRSStatus{Status: clientroute.SRSUnavailable, CheckedAt: data.SRSCheckedAt, Error: data.SRSError}
	if cr.SRS.Loaded() {
		status.Status = clientroute.SRSLoaded
		if cr.SRSFailed {
			status.Status = clientroute.SRSStale
		}
		status.Release, status.FetchedAt = cr.SRS.Release, &cr.SRS.FetchedAt
	}
	out.SRS = status
	var rules []clientroute.Rule
	if err := json.Unmarshal(cr.Rules, &rules); err != nil {
		return err
	}
	tags := clientValidationTags(cr)
	for i, r := range rules {
		d := GeoDependency{RuleIndex: i, RuleName: r.Name, Disabled: r.Disabled, Missing: append([]string{}, tags.Missing(r)...), NodeIDs: []int64{}}
		if r.Disabled && r.DisabledReason == "missing_geo" {
			out.Problems = append(out.Problems, d)
		}
		for name, src := range byName {
			values := r.Domain
			if src.Kind == "ip" {
				values = r.IP
			}
			if slices.ContainsFunc(values, func(value string) bool { return strings.HasPrefix(value, name+":") }) {
				src.Dependencies = append(src.Dependencies, d)
			}
		}
	}
	return nil
}

func (s *Service) serverDependencies(out *GeoList, data store.GeoOverview, byName map[string]*GeoSourceView) error {
	nodeIndexes := map[int64][]int{}
	for i, n := range data.Nodes {
		pid := *n.ProfileID
		nodeIndexes[pid] = append(nodeIndexes[pid], i)
		if !n.AgentGeoV2 {
			out.IncompatibleNodes = append(out.IncompatibleNodes, GeoIncompatibleNode{NodeID: n.ID, Name: n.Name, ProfileID: pid})
		}
	}
	for _, row := range data.Profiles {
		p, err := parseProfile(row.Doc)
		if err != nil {
			return err
		}
		active := p.Active()
		active.DropNegatedDomains()
		for name := range active.GeoRefs() {
			if src := byName[name]; src != nil {
				for _, idx := range nodeIndexes[row.ID] {
					src.Nodes = append(src.Nodes, s.GeoNodeStatus(&data.Nodes[idx], name, src.SHA256, data.Now))
				}
			}
		}
		for i, r := range p.Rules {
			d := GeoDependency{ProfileID: row.ID, ProfileName: row.Name, RuleIndex: i, RuleName: r.Name, Disabled: r.Disabled, NodeIDs: row.NodeIDs, Missing: []string{}}
			if data.Ready {
				d.Missing = data.Catalogs.Missing(r)
			}
			if r.Disabled && r.DisabledReason == "missing_geo" {
				out.Problems = append(out.Problems, d)
			}
			single := noderoute.Profile{Rules: []noderoute.Rule{r}}
			for name := range single.GeoRefs() {
				if src := byName[name]; src != nil {
					src.Dependencies = append(src.Dependencies, d)
				}
			}
		}
	}
	return nil
}

type GeoCategory struct {
	Code  string `json:"code"`
	Count int    `json:"count"`
}

type GeoCategories struct {
	Revision   int64         `json:"revision"`
	Categories []GeoCategory `json:"categories"`
}

func (s *Service) GeoCategories(ctx context.Context, id int64) (GeoCategories, error) {
	scope, rev, cat, err := s.store.GeoCategories(ctx, id)
	out := GeoCategories{Revision: rev, Categories: []GeoCategory{}}
	if err != nil {
		return out, err
	}
	normalize, prefix := noderoute.NormalizeDomain, "geosite:"
	if cat.Kind == "ip" {
		normalize, prefix = noderoute.NormalizeIP, "geoip:"
	}
	for _, code := range slices.Sorted(maps.Keys(cat.Categories)) {
		if strings.Contains(code, "@") || strings.HasPrefix(code, "!") || scope == "client" && strings.Contains(code, "!") {
			continue
		}
		if value, err := normalize(prefix + code); err == nil && value == prefix+code {
			out.Categories = append(out.Categories, GeoCategory{Code: code, Count: cat.Categories[code].Count})
		}
	}
	return out, nil
}

type GeoPatch struct {
	Revision  int64   `json:"revision"`
	Label     *string `json:"label"`
	URL       *string `json:"url"`
	SHA256URL *string `json:"sha256_url"`
}

func (s *Service) ChangeGeo(ctx context.Context, id int64, patch GeoPatch, refresh bool) (int64, error) {
	if patch.Revision <= 0 {
		return 0, fieldErr("revision", "a positive revision is required")
	}
	in := store.GeoJobInput{SourceID: id, ExpectedRevision: patch.Revision, Operation: "refresh"}
	var label string
	if !refresh {
		current, err := s.store.GeoRecord(ctx, id)
		if err != nil {
			return 0, err
		}
		if current.Revision != patch.Revision {
			return 0, geoWriteError(store.ErrStaleRevision)
		}
		if patch.Label == nil && patch.URL == nil && patch.SHA256URL == nil {
			return 0, fieldErr("source", "no changes supplied")
		}
		if patch.Label != nil {
			label = *patch.Label
			if err := validName("label", label); err != nil {
				return 0, err
			}
		}
		in.Operation = "edit"
		in.URL, in.SHA256URL = current.URL, current.SHA256URL
		if current.ActiveID != nil {
			in.URL, in.SHA256URL = current.VerifiedURL, current.VerifiedSHA256URL
		}
		if patch.URL != nil {
			in.URL = *patch.URL
		}
		if patch.SHA256URL != nil {
			in.SHA256URL = *patch.SHA256URL
		}
		if patch.URL != nil || patch.SHA256URL != nil {
			if err := validSourceURL("url", in.URL, true); err != nil {
				return 0, err
			}
			if err := validSourceURL("sha256_url", in.SHA256URL, false); err != nil {
				return 0, err
			}
		}
	}
	jobID, err := s.store.ChangeGeo(ctx, in, label)
	return jobID, geoWriteError(conflictOr(err, "job", "a download is already queued or running"))
}

func (s *Service) DeleteGeoRevision(ctx context.Context, id, revision int64) error {
	if revision <= 0 {
		return fieldErr("revision", "a positive revision is required")
	}
	g, err := s.store.GeoRecord(ctx, id)
	if err != nil {
		return err
	}
	if g.Revision != revision {
		return geoWriteError(store.ErrStaleRevision)
	}
	if protectedGeo(g.Name) {
		return &ConflictError{Field: "name", Message: "standard geo slots cannot be deleted"}
	}
	if g.Job != nil && (g.Job.State == "queued" || g.Job.State == "running") {
		return &ConflictError{Field: "job", Message: "wait for the download to finish"}
	}
	return geoWriteError(conflictOr(s.store.DeleteGeoSourceRevision(ctx, id, revision), "name", "source is in use: check dependencies and pending jobs"))
}
