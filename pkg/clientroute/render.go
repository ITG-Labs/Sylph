package clientroute

import (
	"cmp"
	"fmt"
	"strings"
	"time"
)

const (
	GeoipURL   = "https://github.com/runetfreedom/russia-v2ray-rules-dat/releases/latest/download/geoip.dat"
	GeositeURL = "https://github.com/runetfreedom/russia-v2ray-rules-dat/releases/latest/download/geosite.dat"

	SRSLoaded      = "loaded"
	SRSStale       = "stale"
	SRSUnavailable = "unavailable"
)

type GeoConfig struct {
	GeoipURL   string   `json:"geoip_url"`
	GeositeURL string   `json:"geosite_url"`
	MissingSRS []string `json:"missing_srs,omitempty"`
	SRSStatus  string   `json:"srs_status"`
}

func (g GeoConfig) withDefaults() GeoConfig {
	g.GeoipURL = cmp.Or(g.GeoipURL, GeoipURL)
	g.GeositeURL = cmp.Or(g.GeositeURL, GeositeURL)
	return g
}

type Resolved struct {
	Rule
	ServerName string
}

type Input struct {
	Title     string
	UpdatedAt time.Time
	Rules     []Resolved
	Geo       GeoConfig `json:"geo,omitzero"`
}

var agents = []struct {
	prefix string
	client Client
}{
	{"happ/", Happ},
	{"itgray/", ITGRay},
	{"simplexray/", SimpleXray},
	{"incy/", Incy},
}

func DetectRequest(userAgent, xClient string) (Client, bool) {
	if strings.EqualFold(xClient, "INCY") {
		return Incy, true
	}
	return DetectClient(userAgent)
}

func DetectClient(userAgent string) (Client, bool) {
	ua := strings.ToLower(userAgent)
	for _, a := range agents {
		if strings.HasPrefix(ua, a.prefix) {
			return a.client, true
		}
	}
	return "", false
}

func Render(c Client, in Input) (string, bool, error) {
	in.Geo = in.Geo.withDefaults()
	var rules []Resolved
	for _, r := range in.Rules {
		if !skipped(r.Rule, c, in.Geo) {
			rules = append(rules, r)
		}
	}
	if len(rules) == 0 {
		return "", false, nil
	}
	var (
		link string
		err  error
	)
	switch c {
	case Happ:
		link, err = renderHapp(in, rules)
	case ITGRay:
		link, err = renderITGRay(in, rules)
	case SimpleXray:
		link, err = renderSimpleXray(in.Geo, rules)
	case Incy:
		link, err = renderIncy(in, rules)
	default:
		return "", false, fmt.Errorf("unknown client %q", c)
	}
	if err != nil || link == "" {
		return "", false, err
	}
	return link, true, nil
}

func uniqueAppend(list []string, values ...string) []string {
	for _, v := range values {
		if !contains(list, v) {
			list = append(list, v)
		}
	}
	return list
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}
