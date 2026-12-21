package clientroute

import "strings"

func unsupportedIncyCondition(r Rule) string {
	for _, v := range r.Domain {
		prefix, _, ok := strings.Cut(v, ":")
		if !ok {
			continue
		}
		switch prefix {
		case "domain", "geosite":
		case "full", "keyword", "regexp":
			return prefix
		default:
			return "prefix"
		}
	}
	for _, v := range r.IP {
		if !strings.HasPrefix(v, "geoip:") && !isAddress(v) {
			return "prefix"
		}
	}
	return ""
}

func renderIncy(in Input, rules []Resolved) (string, error) {
	p := newRoutingProfile(in)
	for _, r := range rules {
		domains := make([]string, len(r.Domain))
		for i, v := range r.Domain {
			domains[i] = strings.TrimPrefix(v, "domain:")
		}
		p.add(r.Action, domains, r.IP)
	}
	return p.link(Incy)
}
