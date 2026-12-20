package noderoute

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"
)

func splitGeoRef(v string) (string, string, bool) {
	key, selector, ok := splitPrefix(v)
	if !ok || key != "geosite" && slices.Contains(builtinDomain, key) {
		return "", "", false
	}
	if _, err := netip.ParseAddr(v); err == nil {
		return "", "", false
	}
	if _, err := netip.ParsePrefix(v); err == nil {
		return "", "", false
	}
	return key, selector, true
}

func (p *Profile) GeoRefs() map[string][]string {
	out := map[string][]string{}
	for _, r := range p.Rules {
		for _, list := range [][]string{r.Domain, r.IP} {
			for _, v := range list {
				if key, selector, ok := splitGeoRef(v); ok {
					out[key] = append(out[key], strings.ToLower(selector))
				}
			}
		}
	}
	for key, selectors := range out {
		slices.Sort(selectors)
		out[key] = slices.Compact(selectors)
	}
	return out
}

func (in RenderInput) resolveGeo(list []string, index int, field string) error {
	for i, v := range list {
		key, selector, ok := splitGeoRef(v)
		if !ok || !in.ManagedGeo && (key == "geosite" || key == "geoip" || in.GeoFile == nil) {
			continue
		}
		var file string
		if in.GeoFile != nil {
			file = in.GeoFile(key)
		}
		if in.ManagedGeo && file == "" {
			return fieldErr(fmt.Sprintf("rules[%d].%s", index, field), "missing geo file for %q", key)
		}
		list[i] = "ext:" + file + ":" + selector
	}
	return nil
}
