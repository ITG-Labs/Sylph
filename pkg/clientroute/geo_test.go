package clientroute

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestGeoActiveRules(t *testing.T) {
	rules := []Rule{
		{Name: "gone", Action: ActionBlock, Domain: []string{"GEOSITE:Gone", "example.org"}, Disabled: true, DisabledReason: "missing_geo"},
		{Name: "current", Action: ActionDirect, IP: []string{"geoip:ru"}},
		{Name: "off", Action: ActionNode, NodeID: 1, IP: []string{"geoip:zz"}, Disabled: true},
	}
	out, err := Validate(rules, testTags())
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 3 || !out[0].Disabled || out[0].DisabledReason != "missing_geo" || !out[2].Disabled || out[2].DisabledReason != "" ||
		!slices.Equal(out[0].Domain, []string{"geosite:gone", "domain:example.org"}) {
		t.Fatalf("normalized = %+v", out)
	}
	if missing := testTags().Missing(out[0]); !slices.Equal(missing, []string{"geosite:gone"}) {
		t.Fatalf("missing = %v", missing)
	}
	active := Active(out)
	if len(active) != 1 || active[0].Name != "current" {
		t.Fatalf("active = %+v", active)
	}
	active[0].IP[0] = "changed"
	active[0].Name = "changed"
	if out[1].Name != "current" || out[1].IP[0] != "geoip:ru" {
		t.Fatalf("active copy changed source: %+v", out)
	}
	if got := Issues(out[2]); len(got) != 0 {
		t.Fatalf("disabled issues = %+v", got)
	}
	in := Input{Rules: []Resolved{{Rule: out[0]}, {Rule: out[1]}, {Rule: out[2], ServerName: "DE"}}}
	for _, c := range Clients {
		if got, want := mustRender(t, c, in), mustRender(t, c, Input{Rules: in.Rules[1:2]}); got != want {
			t.Errorf("%s rendered disabled rules", c)
		}
		if link, ok, err := Render(c, Input{Rules: in.Rules[:1]}); err != nil || ok || link != "" {
			t.Errorf("%s rendered all-disabled input: %q, %v, %v", c, link, ok, err)
		}
	}
}

func TestGeoDisabledValidation(t *testing.T) {
	first := Rule{Name: "gone", Action: ActionBlock, Disabled: true, Domain: []string{"geosite:gone"}}
	if _, err := Validate([]Rule{first}, nil); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		rule  Rule
		field string
	}{
		{Rule{Domain: []string{"geosite:google@ads"}, Action: ActionDirect}, "domain"},
		{Rule{IP: []string{"geoip:!ru"}, Action: ActionDirect}, "ip"},
		{Rule{IP: []string{"geoip:!!ru"}, Action: ActionDirect}, "ip"},
		{Rule{IP: []string{"geosite:google"}, Action: ActionDirect}, "ip"},
		{Rule{Domain: []string{"custom:example"}, Action: ActionDirect}, "domain"},
		{Rule{IP: []string{"geoip:"}, Action: ActionDirect}, "ip"},
		{Rule{IP: []string{"geoip:gone"}, Action: ActionNode}, "node_id"},
		{Rule{IP: []string{"geoip:gone"}, Action: ActionDirect, NodeID: -1}, "node_id"},
		{Rule{IP: []string{"geoip:gone"}, Action: "bad"}, "action"},
		{Rule{IP: []string{"geoip:gone"}, Action: ActionDirect, DisabledReason: "other"}, "disabled_reason"},
	} {
		tc.rule.Name, tc.rule.Disabled = "off", true
		if _, err := Validate([]Rule{first, tc.rule}, testTags()); err == nil || fieldOf(t, err) != "rules[1]."+tc.field {
			t.Errorf("%+v: %v", tc.rule, err)
		}
	}
	enabled := first
	enabled.Disabled = false
	if _, err := Validate([]Rule{first, enabled}, testTags()); err == nil || fieldOf(t, err) != "rules[1].domain" {
		t.Fatalf("enabled missing category: %v", err)
	}
}

func TestGeoDisabledOverlaps(t *testing.T) {
	rules := []Rule{
		{Action: ActionBlock, Disabled: true, Port: "443"},
		{Action: ActionDirect, Port: "443"},
		{Action: ActionProxy, Disabled: true, Port: "443"},
		{Action: ActionBlock, Port: "443"},
	}
	if got := Overlaps(rules); !slices.Equal(got, []Overlap{{Rule: 3, Earlier: 1, Value: "port:443"}}) {
		t.Fatalf("overlaps = %+v", got)
	}
}

func TestGeoDisabledLimits(t *testing.T) {
	check := func(name string, at, over []Rule) {
		t.Helper()
		if out, err := Validate(at, testTags()); err != nil || !out[0].Disabled || out[0].DisabledReason != "missing_geo" {
			t.Fatalf("%s at limit = %+v, %v", name, out, err)
		}
		if _, err := Validate(over, testTags()); err == nil || fieldOf(t, err) != "rules" {
			t.Fatalf("%s over limit: %v", name, err)
		}
	}
	r := Rule{Name: "r", Action: ActionBlock, IP: []string{"geoip:zz"}, Disabled: true, DisabledReason: "missing_geo"}
	rules := slices.Repeat([]Rule{r}, 65)
	check("rules", rules[:64], rules)
	r.IP = slices.Repeat([]string{"geoip:zz"}, 1000)
	over := r
	over.IP = append(over.IP, "geoip:zz")
	check("values", []Rule{r}, []Rule{over})

	r = Rule{Name: "r", Action: ActionBlock, Domain: slices.Repeat([]string{"keyword:" + strings.Repeat("x", 490)}, 32)}
	r.Domain = append(r.Domain, "keyword:pad", "domain:a.ru")
	raw, err := json.Marshal([]Rule{r})
	if err != nil {
		t.Fatal(err)
	}
	r.Domain[32] += strings.Repeat("x", 16384-len(raw))
	r.Domain[33] = "a.ru"
	r.Disabled, r.DisabledReason = true, "missing_geo"
	over = r
	over.Name += "x"
	check("bytes", []Rule{r}, []Rule{over})
}

func TestGeoDisabledSimpleXrayLimits(t *testing.T) {
	var rules []Rule
	for i := range 34 {
		rules = append(rules, Rule{Name: "node", Action: ActionNode, NodeID: int64(i + 1), Domain: []string{"domain:a.ru", "full:b.ru"}, Disabled: i == 0})
	}
	if got := SimpleXrayTruncated(rules); !slices.Equal(got, []int{33}) {
		t.Fatalf("33 active blocks = %v", got)
	}
	rules = rules[:33]
	if got := SimpleXrayTruncated(rules); len(got) != 0 {
		t.Fatalf("32 blocks, 64 compiled = %v", got)
	}
	rules[1].Domain = append(rules[1].Domain, "geosite:google")
	if got := SimpleXrayTruncated(rules); !slices.Equal(got, []int{32}) {
		t.Fatalf("65 compiled = %v", got)
	}
}
