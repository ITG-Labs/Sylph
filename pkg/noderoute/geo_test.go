package noderoute

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"github.com/ITG-Labs/sylph/pkg/geodb"
)

func TestGeoActiveRules(t *testing.T) {
	p := goodProfile()
	p.Rules = []Rule{
		{Disabled: true, DisabledReason: "missing_geo", To: "block", Domain: []string{"geosite:google@ads", "geosite:google@ads@cn", "sites:Geolocation-!CN@cn"}, IP: []string{"geoip:!ru"}},
		{To: "direct", Domain: []string{"example.org", "regexp:^x:y", "keyword:news", "full:a.ru"}, IP: []string{"ips:!Office", "ips:!office", "2001:db8::1", "2001:db8::/32"}},
	}
	if err := Validate(&p); err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"geosite": {"google@ads", "google@ads@cn"}, "sites": {"geolocation-!cn@cn"},
		"geoip": {"!ru"}, "ips": {"!office"},
	}
	refs := p.GeoRefs()
	if !reflect.DeepEqual(refs, want) {
		t.Fatalf("refs = %v", refs)
	}
	catalog := geodb.Catalog{Kind: "domain", Categories: map[string]geodb.Category{
		"google": {Count: 2, AttributeSets: map[string]int{"ads": 1, "cn": 1}},
	}}
	if !catalog.Has(refs["geosite"][0]) || catalog.Has(refs["geosite"][1]) {
		t.Fatalf("lost selector attributes: %v", refs)
	}
	if domain, ip := p.Sources(); !slices.Equal(domain, []string{"sites"}) || !slices.Equal(ip, []string{"ips"}) {
		t.Fatalf("legacy sources = %v, %v", domain, ip)
	}
	if got := p.SourceCodes(); !reflect.DeepEqual(got, map[string][]string{"sites": {"GEOLOCATION-!CN"}, "ips": {"OFFICE"}}) {
		t.Fatalf("legacy codes = %v", got)
	}
	before, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	var stored Profile
	if err := json.Unmarshal(before, &stored); err != nil || !stored.Rules[0].Disabled || stored.Rules[0].DisabledReason != "missing_geo" {
		t.Fatalf("disabled state lost: %v, %v", stored.Rules, err)
	}
	active := p.Active()
	if len(active.Rules) != 1 || active.Rules[0].To != "direct" || !reflect.DeepEqual(active.GeoRefs(), map[string][]string{"ips": {"!office"}}) {
		t.Fatalf("active rules = %+v", active.Rules)
	}
	active.Rules[0].Domain[0] = "changed"
	active.Rules[0].IP[0] = "changed"
	active.Outbounds[2].Proxy.UUID = "changed"
	active.Balancers[0].Outbounds[0] = "changed"
	after, err := json.Marshal(p)
	if err != nil || string(before) != string(after) {
		t.Fatalf("active copy changed source: %s (%v)", after, err)
	}
}

func TestGeoManagedRender(t *testing.T) {
	p := resolvedProfile()
	p.Rules = []Rule{
		{Disabled: true, Domain: []string{"missing:x"}, To: "block"},
		{Domain: []string{"geosite:google@ads@cn", "sites:ru", "example.org"}, IP: []string{"geoip:!!ru", "ips:!!!cn", "2001:db8::1", "2001:db8::/32"}, To: "direct"},
		{Disabled: true, Plans: []int64{7}, To: "block"},
		{Plans: []int64{7}, To: "best"},
	}
	if codes := p.SourceCodes()["ips"]; !slices.Equal(codes, []string{"CN"}) {
		t.Errorf("legacy dependency: %v", codes)
	}
	for _, managed := range []bool{false, true} {
		in := RenderInput{Profile: &p, ManagedGeo: managed, GeoFile: func(source string) string {
			if source == "missing" || !managed && (source == "geosite" || source == "geoip") {
				t.Fatalf("unexpected resolution of %q", source)
			}
			return geoFile(source)
		}, Egress: []Egress{{Name: "eu", Users: map[int64][]string{7: {"u"}}}}}
		s, err := Render(in)
		if err != nil {
			t.Fatal(err)
		}
		domain := []string{"geosite:google@ads@cn", "ext:sylph/sites.dat:ru", "domain:example.org"}
		ip := []string{"geoip:!!ru", "ext:sylph/ips.dat:!!!cn", "2001:db8::1", "2001:db8::/32"}
		if managed {
			domain[0], ip[0] = "ext:sylph/geosite.dat:google@ads@cn", "ext:sylph/geoip.dat:!!ru"
		}
		rules := s.Routing["rules"].([]any)
		if len(rules) != 5 || s.Routing["domainStrategy"] != "IPIfNonMatch" {
			t.Fatalf("routing = %+v", s.Routing)
		}
		for i, tag := range map[int]string{2: "sylph-eeu-p7-r2", 4: "sylph-r2"} {
			r := rules[i].(map[string]any)
			if r["ruleTag"] != tag || !reflect.DeepEqual(r["ip"], ip) || !reflect.DeepEqual(r["domain"], domain) {
				t.Fatalf("managed=%v rule %d = %+v", managed, i, r)
			}
		}
		if plan := rules[3].(map[string]any); plan["ruleTag"] != "sylph-eeu-p7-r4" || plan["balancerTag"] != "best" {
			t.Fatalf("egress plan = %+v", plan)
		}
	}
	if tail := Tail(&p, map[int64][]string{7: {"u"}}, 9); len(tail) != 1 || tail[0].Tag != "sylph-p9-r4" || tail[0].BalancerTag != "best" {
		t.Fatalf("tail = %+v", tail)
	}
	for _, resolve := range []func(string) string{nil, func(string) string { return "" }} {
		if _, err := Render(RenderInput{Profile: &p, ManagedGeo: true, GeoFile: resolve}); err == nil || fieldOf(t, err) != "rules[1].domain" {
			t.Fatalf("missing managed file: %v", err)
		}
	}
}

func TestGeoDisabledDependencies(t *testing.T) {
	p := resolvedProfile()
	p.Default = "block"
	p.Rules = []Rule{
		{Disabled: true, IP: []string{"geoip:ru"}, To: "direct"},
		{Disabled: true, Plans: []int64{7}, To: "best"},
		{Disabled: true, Plans: []int64{8}, To: "direct"},
	}
	if p.BalancesDirect() || p.ReachesDirect(8) || p.ReachesDirectAny() || HasPlanRules(&p) || len(p.Plans()) != 0 {
		t.Fatal("disabled rules affect routing")
	}
	p.Default = "best"
	if got := Tail(&p, map[int64][]string{7: {"u"}}, 1); len(got) != 0 {
		t.Fatalf("tail = %+v", got)
	}
	s, err := Render(RenderInput{Profile: &p, ManagedGeo: true})
	if err != nil || s.Routing["domainStrategy"] != "AsIs" {
		t.Fatalf("disabled IP changed routing: %v, %v", s.Routing, err)
	}
}

func TestGeoDisabledLimits(t *testing.T) {
	p := goodProfile()
	r := Rule{Disabled: true, DisabledReason: "missing_geo", Domain: []string{"geosite:gone"}, To: "block"}
	p.Rules = slices.Repeat([]Rule{r}, 200)
	if err := Validate(&p); err != nil {
		t.Fatal(err)
	}
	p.Rules = append(p.Rules, r)
	if err := Validate(&p); err == nil || fieldOf(t, err) != "rules" {
		t.Fatalf("201 rules: %v", err)
	}
}

func TestGeoDisabledValidation(t *testing.T) {
	for _, tc := range []struct {
		rule  Rule
		field string
	}{
		{Rule{Domain: []string{"geosite:@ads"}, To: "block"}, "domain"},
		{Rule{Domain: []string{"sites:google@@cn"}, To: "block"}, "domain"},
		{Rule{Domain: []string{"geosite:google@"}, To: "block"}, "domain"},
		{Rule{Domain: []string{"geosite:!ru"}, To: "block"}, "domain"},
		{Rule{Domain: []string{"geoip:ru"}, To: "block"}, "domain"},
		{Rule{IP: []string{"geosite:google"}, To: "block"}, "ip"},
		{Rule{IP: []string{"geoip:!"}, To: "block"}, "ip"},
		{Rule{IP: []string{"geoip:!!!"}, To: "block"}, "ip"},
		{Rule{IP: []string{"ips:ru@cn"}, To: "block"}, "ip"},
		{Rule{Domain: []string{"geosite:gone"}, To: "missing"}, "to"},
		{Rule{IP: []string{"geoip:ru"}, To: "block", DisabledReason: "other"}, "disabled_reason"},
	} {
		p := resolvedProfile()
		tc.rule.Disabled = true
		p.Rules = []Rule{{Disabled: true, Port: "443", To: "direct"}, tc.rule}
		if _, err := Render(RenderInput{Profile: &p}); err == nil || fieldOf(t, err) != "rules[1]."+tc.field {
			t.Errorf("%+v: %v", tc.rule, err)
		}
	}
}
