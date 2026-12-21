package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"

	"github.com/ITG-Labs/sylph/pkg/clientroute"
	"github.com/ITG-Labs/sylph/services/core/internal/store"
)

const maxGeoTags = 20000

var geoTagPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,79}$`)

type GeoTagsStatus struct {
	Loaded    bool       `json:"loaded"`
	Release   string     `json:"release"`
	FetchedAt *time.Time `json:"fetched_at"`
	SRSStatus string     `json:"srs_status,omitempty"`
}

type ClientRoutingView struct {
	Rules     []clientroute.Rule    `json:"rules"`
	Revision  int64                 `json:"revision"`
	UpdatedAt *time.Time            `json:"updated_at"`
	Geo       GeoTagsStatus         `json:"geo"`
	Issues    [][]clientroute.Issue `json:"issues"`
	Missing   [][]string            `json:"missing"`
	Overlaps  []clientroute.Overlap `json:"overlaps"`
}

type ClientRoutingFeed struct {
	UpdatedAt time.Time             `json:"updated_at"`
	Rules     []clientroute.Rule    `json:"rules"`
	Geo       clientroute.GeoConfig `json:"geo,omitzero"`
}

func (s *Service) ClientGeoTags(ctx context.Context) (*clientroute.Tags, error) {
	raw, err := s.store.GetClientGeoTags(ctx)
	if err != nil || raw == nil {
		return nil, err
	}
	var t clientroute.Tags
	if err := json.Unmarshal(raw, &t); err != nil {
		return nil, err
	}
	return &t, nil
}

func cleanTags(in []string) []string {
	out := []string{}
	for _, v := range in {
		if geoTagPattern.MatchString(v) {
			out = append(out, v)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func (s *Service) PutClientGeoTags(ctx context.Context, t clientroute.Tags) (bool, error) {
	raw, changed, err := s.prepareClientTags(ctx, t)
	if err != nil {
		return false, err
	}
	return changed, s.store.PutClientGeoTags(ctx, raw)
}

func (s *Service) prepareClientTags(ctx context.Context, t clientroute.Tags) (json.RawMessage, bool, error) {
	if len(t.Geosite) > maxGeoTags || len(t.Geoip) > maxGeoTags {
		return nil, false, fieldErr("tags", fmt.Sprintf("at most %d tags per list", maxGeoTags))
	}
	next := clientroute.Tags{Release: t.Release, Geosite: cleanTags(t.Geosite), Geoip: cleanTags(t.Geoip), FetchedAt: time.Now().UTC()}
	if len(next.Geosite) == 0 || len(next.Geoip) == 0 {
		return nil, false, fieldErr("tags", "geosite and geoip lists must not be empty")
	}
	prev, err := s.ClientGeoTags(ctx)
	if err != nil {
		return nil, false, err
	}
	listsChanged := prev == nil || !slices.Equal(prev.Geosite, next.Geosite) || !slices.Equal(prev.Geoip, next.Geoip)
	changed := listsChanged || prev.Release != next.Release
	next.ChangedAt = next.FetchedAt
	if !listsChanged {
		next.ChangedAt = prev.ChangedAt
	}
	raw, err := json.Marshal(next)
	return raw, changed, err
}

func clientRules(cr store.ClientRouting, err error) (store.ClientRouting, []clientroute.Rule, error) {
	if err != nil {
		return cr, nil, err
	}
	rules := []clientroute.Rule{}
	if err := json.Unmarshal(cr.Rules, &rules); err != nil {
		return cr, nil, err
	}
	return cr, rules, nil
}

func clientGeoConfig(cr store.ClientRouting, rules []clientroute.Rule) clientroute.GeoConfig {
	if cr.Geo == nil {
		return clientroute.GeoConfig{}
	}
	geo := clientroute.GeoConfig{
		GeoipURL: cr.Geo["geoip"].URL, GeositeURL: cr.Geo["geosite"].URL,
		SRSStatus: clientroute.SRSLoaded,
	}
	if !cr.SRS.Loaded() {
		geo.SRSStatus = clientroute.SRSUnavailable
		return geo
	}
	if cr.SRSFailed {
		geo.SRSStatus = clientroute.SRSStale
	}
	for _, r := range rules {
		if r.Disabled {
			continue
		}
		for _, code := range cr.SRS.Missing(r) {
			if !slices.Contains(geo.MissingSRS, code) {
				geo.MissingSRS = append(geo.MissingSRS, code)
			}
		}
	}
	return geo
}

func clientValidationTags(cr store.ClientRouting) *clientroute.Tags {
	if cr.Geo == nil {
		return cr.SRS
	}
	return cr.Geo.ClientTags()
}

func (s *Service) ClientRoutingIssues(ctx context.Context, rule clientroute.Rule) ([]clientroute.Issue, error) {
	issues, err := s.ClientDraftIssues(ctx, []clientroute.Rule{rule})
	if err != nil {
		return nil, err
	}
	return issues[0], nil
}

func (s *Service) ClientDraftIssues(ctx context.Context, draft []clientroute.Rule) ([][]clientroute.Issue, error) {
	cr, err := s.store.ClientRoutingAdmin(ctx)
	if err != nil {
		return nil, err
	}
	tags := clientValidationTags(cr)
	rules, err := clientroute.Validate(draft, tags)
	if err != nil {
		return nil, geoWriteError(err)
	}
	return clientIssues(rules, clientGeoConfig(cr, rules)), nil
}

func clientIssues(rules []clientroute.Rule, geo clientroute.GeoConfig) [][]clientroute.Issue {
	issues := make([][]clientroute.Issue, len(rules))
	for i, r := range rules {
		issues[i] = append([]clientroute.Issue{}, clientroute.IssuesFor(r, geo)...)
	}
	for _, i := range clientroute.SimpleXrayTruncated(rules) {
		issues[i] = append(issues[i], clientroute.Issue{Client: clientroute.SimpleXray, Skip: true, Reason: "limits"})
	}
	return issues
}

func (s *Service) GetClientRouting(ctx context.Context) (*ClientRoutingView, error) {
	cr, rules, err := clientRules(s.store.ClientRoutingAdmin(ctx))
	if err != nil {
		return nil, err
	}
	tags := clientValidationTags(cr)
	geo := clientGeoConfig(cr, rules)
	v := &ClientRoutingView{
		Rules: rules, Revision: cr.Revision, UpdatedAt: cr.UpdatedAt,
		Issues: clientIssues(rules, geo), Missing: make([][]string, len(rules)),
		Overlaps: clientroute.Overlaps(rules),
	}
	if v.Overlaps == nil {
		v.Overlaps = []clientroute.Overlap{}
	}
	v.Geo.Loaded = tags.Loaded()
	v.Geo.SRSStatus = geo.SRSStatus
	if cr.SRS.Loaded() {
		v.Geo.Release, v.Geo.FetchedAt = cr.SRS.Release, &cr.SRS.FetchedAt
	}
	for i, r := range rules {
		v.Missing[i] = tags.Missing(r)
		if v.Missing[i] == nil {
			v.Missing[i] = []string{}
		}
	}
	return v, nil
}

func (s *Service) PutClientRouting(ctx context.Context, rules []clientroute.Rule, revision int64) (*ClientRoutingView, error) {
	cr, err := s.store.GetClientRouting(ctx)
	if err != nil {
		return nil, err
	}
	norm := rules
	if cr.Geo == nil {
		if s.store.ManagedGeo() {
			return nil, geoWriteError(store.ErrGeoPending)
		}
		norm, err = clientroute.Validate(rules, cr.SRS)
		if err != nil {
			return nil, geoWriteError(err)
		}
	}
	for i, r := range norm {
		if r.Action != clientroute.ActionNode {
			continue
		}
		if _, err := s.store.GetNode(ctx, r.NodeID); errors.Is(err, store.ErrNotFound) {
			return nil, fieldErr(fmt.Sprintf("rules[%d].node_id", i), "node not found")
		} else if err != nil {
			return nil, err
		}
	}
	raw, err := json.Marshal(norm)
	if err != nil {
		return nil, err
	}
	if _, err := s.store.PutClientRouting(ctx, raw, revision); errors.Is(err, store.ErrStaleRevision) {
		return nil, &ConflictError{Field: "revision", Message: "client routing was changed by someone else: reload it"}
	} else if err != nil {
		return nil, geoWriteError(err)
	}
	return s.GetClientRouting(ctx)
}

func (s *Service) clientRoutingFeed(ctx context.Context) (*ClientRoutingFeed, error) {
	cr, rules, err := clientRules(s.store.GetClientRouting(ctx))
	if err != nil || len(rules) == 0 || cr.UpdatedAt == nil {
		return nil, err
	}
	tags := cr.SRS
	feed := &ClientRoutingFeed{UpdatedAt: *cr.UpdatedAt, Rules: []clientroute.Rule{}}
	for _, r := range clientroute.Active(rules) {
		if cr.Geo != nil || len(tags.Missing(r)) == 0 {
			feed.Rules = append(feed.Rules, r)
		} else if tags.ChangedAt.After(feed.UpdatedAt) {
			feed.UpdatedAt = tags.ChangedAt
		}
	}
	if len(feed.Rules) == 0 {
		return nil, nil
	}
	feed.Geo = clientGeoConfig(cr, feed.Rules)
	return feed, nil
}
