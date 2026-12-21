package clientroute

import (
	"slices"
	"testing"
)

func issueFor(issues []Issue, c Client) (Issue, bool) {
	for _, i := range issues {
		if i.Client == c {
			return i, true
		}
	}
	return Issue{}, false
}

func TestIssuesPort(t *testing.T) {
	issues := Issues(Rule{Name: "smtp", Action: ActionBlock, Port: "25", Domain: []string{"full:smtp.x.ru"}})
	if got, _ := issueFor(issues, Happ); got != (Issue{Client: Happ, Skip: true, Reason: "port"}) {
		t.Fatalf("happ = %+v", got)
	}
	if got, _ := issueFor(issues, SimpleXray); got != (Issue{Client: SimpleXray, Skip: true, Reason: "port"}) {
		t.Fatalf("simplexray = %+v", got)
	}
	if _, ok := issueFor(issues, ITGRay); ok {
		t.Fatal("itgray must have no issue")
	}
}

func TestIssuesNetwork(t *testing.T) {
	issues := Issues(Rule{Action: ActionDirect, Network: "udp", Domain: []string{"a.ru"}})
	if got, _ := issueFor(issues, Happ); got.Reason != "network" || !got.Skip {
		t.Fatalf("happ = %+v", got)
	}
}

func TestIssuesKeywordSimpleXrayAndIncy(t *testing.T) {
	for _, v := range []string{"keyword:ads", "regexp:^ads\\."} {
		issues := Issues(Rule{Action: ActionBlock, Domain: []string{v}})
		if len(issues) != 2 {
			t.Fatalf("%s: issues = %+v", v, issues)
		}
		want := "keyword"
		if v[0] == 'r' {
			want = "regexp"
		}
		for _, c := range []Client{SimpleXray, Incy} {
			if got, _ := issueFor(issues, c); got != (Issue{Client: c, Skip: true, Reason: want}) {
				t.Fatalf("%s: issue = %+v", v, got)
			}
		}
	}
}

func TestIssuesNodeHappAndIncy(t *testing.T) {
	issues := Issues(Rule{Action: ActionNode, NodeID: 1, Domain: []string{"openai.com"}})
	if !slices.Equal(issues, []Issue{{Client: Happ, Reason: "node_via_active"}, {Client: Incy, Reason: "node_via_active"}}) {
		t.Fatalf("issues = %+v", issues)
	}
}

func TestIncySkipsWholeRule(t *testing.T) {
	for reason, r := range map[string]Rule{
		"full":    {Domain: []string{"domain:ok.ru", "full:smtp.example"}},
		"keyword": {Domain: []string{"domain:ok.ru", "keyword:ads"}},
		"regexp":  {Domain: []string{"domain:ok.ru", "regexp:^ads"}},
		"prefix":  {Domain: []string{"domain:ok.ru", "ext:custom.dat:ads"}},
		"port":    {IP: []string{"192.0.2.1"}, Port: "443"},
		"network": {Domain: []string{"domain:ok.ru"}, Network: "udp"},
	} {
		r.Action, r.NodeID = ActionNode, 1
		if issue, _ := issueFor(Issues(r), Incy); issue.Reason != reason || !issue.Skip {
			t.Errorf("%s: %+v", reason, issue)
		}
		if link, ok, err := Render(Incy, Input{Rules: []Resolved{{Rule: r}}}); err != nil || ok || link != "" {
			t.Errorf("%s: %.40s %v %v", reason, link, ok, err)
		}
	}
	r := Rule{Action: ActionBlock, IP: []string{"192.0.2.1", "custom:ru"}}
	if issue, _ := issueFor(Issues(r), Incy); !issue.Skip || issue.Reason != "prefix" {
		t.Errorf("unsupported IP prefix: %+v", issue)
	}
}

func TestIssuesPortWinsOverNode(t *testing.T) {
	issues := Issues(Rule{Action: ActionNode, NodeID: 1, Port: "443"})
	if got, _ := issueFor(issues, Happ); got.Reason != "port" || !got.Skip {
		t.Fatalf("happ = %+v", got)
	}
}

func TestClientGeoIssuesAndDelivery(t *testing.T) {
	site := Rule{Name: "site", Action: ActionBlock, Domain: []string{"domain:also.ru", "geosite:google"}}
	ip := Rule{Name: "ip", Action: ActionDirect, IP: []string{"192.0.2.1", "geoip:ru"}}
	for _, tc := range []struct {
		name   string
		rule   Rule
		geo    GeoConfig
		reason string
		skip   bool
	}{
		{"unverified", site, GeoConfig{SRSStatus: "unavailable"}, "srs_unavailable", false},
		{"stale present", site, GeoConfig{SRSStatus: "stale", MissingSRS: []string{"geoip:ru"}}, "srs_stale", false},
		{"stale missing", ip, GeoConfig{SRSStatus: "stale", MissingSRS: []string{"geoip:ru"}}, "srs_missing", true},
		{"missing", site, GeoConfig{SRSStatus: "loaded", MissingSRS: []string{"geosite:google"}}, "srs_missing", true},
		{"custom site", site, GeoConfig{SRSStatus: "loaded", GeositeURL: "https://example.org/geo"}, "srs_source", false},
		{"custom ip", ip, GeoConfig{SRSStatus: "loaded", GeoipURL: "https://example.org/geo"}, "srs_source", false},
		{"other source", ip, GeoConfig{SRSStatus: "loaded", GeositeURL: "https://example.org/geo"}, "", false},
		{"literal", Rule{Name: "plain", Action: ActionDirect, Domain: []string{"domain:a.ru"}}, GeoConfig{SRSStatus: "unavailable"}, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var want []Issue
			if tc.reason != "" {
				want = []Issue{{Client: ITGRay, Skip: tc.skip, Reason: tc.reason}}
			}
			if issues := IssuesFor(tc.rule, tc.geo); !slices.Equal(issues, want) {
				t.Fatalf("issues: %+v", issues)
			}
			in := Input{Geo: tc.geo, Rules: []Resolved{{Rule: tc.rule}}}
			for _, c := range Clients {
				link, ok, err := Render(c, in)
				wantLink := c != ITGRay || !tc.skip
				if err != nil || ok != wantLink || (link != "") != wantLink {
					t.Errorf("%s: %.40s %v %v", c, link, ok, err)
				}
			}
		})
	}
}

func TestClientGeoSourceAndSRS(t *testing.T) {
	const custom = "https://db.example/custom.dat"
	site := Rule{Domain: []string{"domain:also.ru", "geosite:google", "geosite:google"}}
	ip := Rule{IP: []string{"geoip:ru", "geoip:de"}}
	source := Issue{Client: ITGRay, Reason: "srs_source"}
	stale := Issue{Client: ITGRay, Reason: "srs_stale"}
	unavailable := Issue{Client: ITGRay, Reason: "srs_unavailable"}
	missing := Issue{Client: ITGRay, Skip: true, Reason: "srs_missing"}
	for _, tc := range []struct {
		name string
		rule Rule
		geo  GeoConfig
		want []Issue
	}{
		{"custom stale", site, GeoConfig{GeositeURL: custom, SRSStatus: "stale"}, []Issue{source, stale}},
		{"custom unavailable", ip, GeoConfig{GeoipURL: custom, SRSStatus: "unavailable"}, []Issue{source, unavailable}},
		{"custom missing", ip, GeoConfig{GeoipURL: custom, SRSStatus: "loaded", MissingSRS: []string{"geoip:ru", "geoip:de"}}, []Issue{source, missing}},
		{"other site", ip, GeoConfig{GeositeURL: custom, SRSStatus: "stale"}, []Issue{stale}},
		{"other ip", site, GeoConfig{GeoipURL: custom, SRSStatus: "unavailable"}, []Issue{unavailable}},
		{"literal", Rule{Domain: []string{"domain:also.ru"}}, GeoConfig{GeositeURL: custom, SRSStatus: "stale"}, nil},
		{"disabled", Rule{Disabled: true, Domain: site.Domain}, GeoConfig{GeositeURL: custom, SRSStatus: "unavailable"}, nil},
		{"legacy", site, GeoConfig{}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := IssuesFor(tc.rule, tc.geo); !slices.Equal(got, tc.want) {
				t.Fatalf("issues = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestIssuesCategoryFormat(t *testing.T) {
	issues := Issues(Rule{Action: ActionDirect, Domain: []string{"geosite:a.b"}})
	if len(issues) != 1 || issues[0] != (Issue{Client: SimpleXray, Skip: true, Reason: "category_format"}) {
		t.Fatalf("issues = %+v", issues)
	}
}

func TestIssuesNone(t *testing.T) {
	if issues := Issues(Rule{Action: ActionDirect, IP: []string{"geoip:ru", "10.0.0.0/8"}}); len(issues) != 0 {
		t.Fatalf("issues = %+v", issues)
	}
}

func TestOverlaps(t *testing.T) {
	got := Overlaps([]Rule{
		{Action: ActionDirect, Domain: []string{"geosite:google"}},
		{Action: ActionBlock, Domain: []string{"geosite:google"}},
	})
	if !slices.Equal(got, []Overlap{{Rule: 1, Earlier: 0, Value: "geosite:google"}}) {
		t.Fatalf("overlaps = %+v", got)
	}
	if got := Overlaps([]Rule{
		{Action: ActionProxy, Domain: []string{"domain:x.ru"}},
		{Action: ActionNode, NodeID: 3, Domain: []string{"domain:x.ru"}},
	}); len(got) != 0 {
		t.Fatalf("proxy and node are one action: %+v", got)
	}
	if got := Overlaps([]Rule{
		{Action: ActionDirect, Port: "25"},
		{Action: ActionBlock, Port: "25"},
	}); !slices.Equal(got, []Overlap{{Rule: 1, Earlier: 0, Value: "port:25"}}) {
		t.Fatalf("port overlaps = %+v", got)
	}
	if got := Overlaps([]Rule{
		{Action: ActionDirect, Domain: []string{"geosite:a"}},
		{Action: ActionBlock, Domain: []string{"geosite:a"}},
		{Action: ActionBlock, Domain: []string{"geosite:a"}},
	}); !slices.Equal(got, []Overlap{{Rule: 1, Earlier: 0, Value: "geosite:a"}, {Rule: 2, Earlier: 0, Value: "geosite:a"}}) {
		t.Fatalf("nearest different-action earlier rule: %+v", got)
	}
	if got := Overlaps([]Rule{
		{Action: ActionDirect, Domain: []string{"geosite:a"}},
		{Action: ActionProxy, Domain: []string{"geosite:a"}},
		{Action: ActionBlock, Domain: []string{"geosite:a"}},
	}); !slices.Equal(got, []Overlap{{Rule: 1, Earlier: 0, Value: "geosite:a"}, {Rule: 2, Earlier: 1, Value: "geosite:a"}}) {
		t.Fatalf("only the nearest earlier rule is reported: %+v", got)
	}
}

func TestSimpleXrayTruncated(t *testing.T) {
	var rules []Rule
	for i := range 40 {
		rules = append(rules, Rule{Name: "n", Action: ActionNode, NodeID: int64(i + 1), Domain: []string{"domain:a.ru"}})
	}
	got := SimpleXrayTruncated(rules)
	if len(got) != 8 || got[0] != 32 || got[7] != 39 {
		t.Fatalf("truncated = %v", got)
	}
	if got := SimpleXrayTruncated(rules[:5]); len(got) != 0 {
		t.Fatalf("small set truncated = %v", got)
	}
	mixed := append([]Rule{{Name: "p", Action: ActionBlock, Port: "25"}}, rules...)
	if got := SimpleXrayTruncated(mixed); len(got) != 8 || got[0] != 33 {
		t.Fatalf("skipped rules must not count: %v", got)
	}
}
