package clientroute

import (
	"net/netip"
	"regexp"
	"strings"
)

type Client string

const (
	Happ       Client = "happ"
	ITGRay     Client = "itgray"
	SimpleXray Client = "simplexray"
	Incy       Client = "incy"
)

var Clients = []Client{Happ, ITGRay, SimpleXray, Incy}

type Issue struct {
	Client Client `json:"client"`
	Skip   bool   `json:"skip"`
	Reason string `json:"reason"`
}

type Overlap struct {
	Rule    int    `json:"rule"`
	Earlier int    `json:"earlier"`
	Value   string `json:"value"`
}

var simpleXrayCategory = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,79}$`)

func isAddress(v string) bool {
	if _, err := netip.ParsePrefix(v); err == nil {
		return true
	}
	_, err := netip.ParseAddr(v)
	return err == nil
}

func hasPrefix(list []string, prefix string) bool {
	for _, v := range list {
		if strings.HasPrefix(v, prefix) {
			return true
		}
	}
	return false
}

func badSimpleXrayCategory(r Rule) bool {
	for _, v := range append(append([]string{}, r.Domain...), r.IP...) {
		if !category(v) {
			continue
		}
		_, code, _ := strings.Cut(v, ":")
		if !simpleXrayCategory.MatchString(code) {
			return true
		}
	}
	return false
}

func numericDomain(r Rule) bool {
	for _, v := range r.Domain {
		_, host, _ := strings.Cut(v, ":")
		if (strings.HasPrefix(v, "domain:") || strings.HasPrefix(v, "full:")) && strings.Trim(host, "0123456789.") == "" {
			return true
		}
	}
	return false
}

func Issues(r Rule) []Issue {
	return IssuesFor(r, GeoConfig{})
}

func usesCustomGeo(r Rule, geo GeoConfig) bool {
	return geo.GeositeURL != GeositeURL && hasPrefix(r.Domain, "geosite:") ||
		geo.GeoipURL != GeoipURL && hasPrefix(r.IP, "geoip:")
}

func IssuesFor(r Rule, geo GeoConfig) []Issue {
	if r.Disabled {
		return nil
	}
	geo = geo.withDefaults()
	var out []Issue
	for _, c := range Clients {
		if c == ITGRay && usesCustomGeo(r, geo) {
			out = append(out, Issue{Client: c, Reason: "srs_source"})
		}
		if issue, ok := issueOf(r, c, geo); ok {
			out = append(out, issue)
		}
	}
	return out
}

func issueOf(r Rule, c Client, geo GeoConfig) (Issue, bool) {
	skip := func(reason string) (Issue, bool) { return Issue{Client: c, Skip: true, Reason: reason}, true }
	if c == Happ || c == Incy || c == SimpleXray {
		if r.Port != "" {
			return skip("port")
		}
		if r.Network != "" {
			return skip("network")
		}
	}
	switch c {
	case Happ, Incy:
		if c == Incy {
			if reason := unsupportedIncyCondition(r); reason != "" {
				return skip(reason)
			}
		}
		if r.Action == ActionNode {
			return Issue{Client: c, Reason: "node_via_active"}, true
		}
	case SimpleXray:
		switch {
		case hasPrefix(r.Domain, "keyword:"):
			return skip("keyword")
		case hasPrefix(r.Domain, "regexp:"):
			return skip("regexp")
		case badSimpleXrayCategory(r):
			return skip("category_format")
		case numericDomain(r):
			return skip("domain_format")
		}
	case ITGRay:
		if !hasPrefix(r.Domain, "geosite:") && !hasPrefix(r.IP, "geoip:") {
			return Issue{}, false
		}
		if geo.SRSStatus == SRSUnavailable {
			return Issue{Client: c, Reason: "srs_unavailable"}, true
		}
		for _, code := range geo.MissingSRS {
			if contains(r.Domain, code) || contains(r.IP, code) {
				return skip("srs_missing")
			}
		}
		if geo.SRSStatus == SRSStale {
			return Issue{Client: c, Reason: "srs_stale"}, true
		}
	}
	return Issue{}, false
}

func skipped(r Rule, c Client, geo GeoConfig) bool {
	if r.Disabled {
		return true
	}
	issue, ok := issueOf(r, c, geo)
	return ok && issue.Skip
}

func sameAction(a, b string) bool {
	norm := func(s string) string {
		if s == ActionNode {
			return ActionProxy
		}
		return s
	}
	return norm(a) == norm(b)
}

func matchValues(r Rule) []string {
	out := append(append([]string{}, r.Domain...), r.IP...)
	if r.Port != "" {
		out = append(out, "port:"+r.Port)
	}
	return out
}

func Overlaps(rules []Rule) []Overlap {
	var out []Overlap
	for i, r := range rules {
		if r.Disabled {
			continue
		}
		seen := map[int]bool{}
		for _, v := range matchValues(r) {
			for j := i - 1; j >= 0; j-- {
				if rules[j].Disabled || sameAction(rules[j].Action, r.Action) || !containsValue(rules[j], v) {
					continue
				}
				if !seen[j] {
					seen[j] = true
					out = append(out, Overlap{Rule: i, Earlier: j, Value: v})
				}
				break
			}
		}
	}
	return out
}

func containsValue(r Rule, v string) bool {
	for _, x := range matchValues(r) {
		if x == v {
			return true
		}
	}
	return false
}
