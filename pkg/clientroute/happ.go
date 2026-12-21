package clientroute

import (
	"encoding/base64"
	"encoding/json"
	"strconv"
)

type routingProfile struct {
	Name              string            `json:"Name"`
	GlobalProxy       string            `json:"GlobalProxy"`
	RemoteDNSType     string            `json:"RemoteDNSType"`
	RemoteDNSDomain   string            `json:"RemoteDNSDomain"`
	RemoteDNSIP       string            `json:"RemoteDNSIP"`
	DomesticDNSType   string            `json:"DomesticDNSType"`
	DomesticDNSDomain string            `json:"DomesticDNSDomain"`
	DomesticDNSIP     string            `json:"DomesticDNSIP"`
	Geoipurl          string            `json:"Geoipurl"`
	Geositeurl        string            `json:"Geositeurl"`
	LastUpdated       string            `json:"LastUpdated"`
	DNSHosts          map[string]string `json:"DnsHosts"`
	DirectSites       []string          `json:"DirectSites"`
	DirectIP          []string          `json:"DirectIp"`
	ProxySites        []string          `json:"ProxySites"`
	ProxyIP           []string          `json:"ProxyIp"`
	BlockSites        []string          `json:"BlockSites"`
	BlockIP           []string          `json:"BlockIp"`
	DomainStrategy    string            `json:"DomainStrategy"`
	FakeDNS           string            `json:"FakeDNS"`
	UseChunkFiles     string            `json:"UseChunkFiles,omitempty"`
}

var happPrivateIPs = []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "169.254.0.0/16", "224.0.0.0/4", "255.255.255.255"}

func newRoutingProfile(in Input) routingProfile {
	return routingProfile{
		Name:            in.Title,
		GlobalProxy:     "true",
		RemoteDNSType:   "DoH",
		RemoteDNSDomain: "https://cloudflare-dns.com/dns-query",
		RemoteDNSIP:     "1.1.1.1",
		DomesticDNSType: "DoU",
		DomesticDNSIP:   "77.88.8.8",
		Geoipurl:        in.Geo.GeoipURL,
		Geositeurl:      in.Geo.GeositeURL,
		LastUpdated:     strconv.FormatInt(in.UpdatedAt.Unix(), 10),
		DNSHosts:        map[string]string{"cloudflare-dns.com": "1.1.1.1"},
		DirectSites:     []string{},
		DirectIP:        append([]string{}, happPrivateIPs...),
		ProxySites:      []string{},
		ProxyIP:         []string{},
		BlockSites:      []string{},
		BlockIP:         []string{},
		DomainStrategy:  "IPIfNonMatch",
		FakeDNS:         "false",
	}
}

func (p *routingProfile) add(action string, domains, addresses []string) {
	sites, ips := &p.ProxySites, &p.ProxyIP
	switch action {
	case ActionDirect:
		sites, ips = &p.DirectSites, &p.DirectIP
	case ActionBlock:
		sites, ips = &p.BlockSites, &p.BlockIP
	}
	*sites = uniqueAppend(*sites, domains...)
	*ips = uniqueAppend(*ips, addresses...)
}

func (p *routingProfile) link(c Client) (string, error) {
	raw, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	return string(c) + "://routing/onadd/" + base64.StdEncoding.EncodeToString(raw), nil
}

func renderHapp(in Input, rules []Resolved) (string, error) {
	p := newRoutingProfile(in)
	p.UseChunkFiles = strconv.FormatBool(in.Geo.GeoipURL == GeoipURL && in.Geo.GeositeURL == GeositeURL)
	for _, r := range rules {
		p.add(r.Action, r.Domain, r.IP)
	}
	return p.link(Happ)
}
