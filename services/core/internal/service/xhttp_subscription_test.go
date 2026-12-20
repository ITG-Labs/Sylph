package service

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/ITG-Labs/sylph/services/core/internal/inbound"
)

func xhttpSubFixture(t *testing.T) (*subFixture, int64) {
	t.Helper()
	f := newSubFixture(t, nil, nil)
	ctx := context.Background()
	n := f.node(t, "nl", &f.group.ID, true, "main")
	cdn := inbound.Spec{Tag: "cdn", Port: 443, Transport: "xhttp", Security: "tls", Label: "CDN",
		XHTTP: &inbound.XHTTP{Path: "/api/v2/catalog/sync.json", ClientMode: "packet-up", Extra: inbound.Extra{
			NoSSEHeader: true, XPaddingObfsMode: true, XPaddingMethod: "tokenish", XPaddingPlacement: "cookie", XPaddingKey: "_ym_d",
			SeqPlacement: "query", SeqKey: "part", UplinkDataPlacement: "body", SessionIDPlacement: "query", SessionIDKey: "sid",
		}},
		TLS: &inbound.TLS{Domain: "static.example.ru", Address: "185.31.114.248", SNI: "9i2kmuhlma.cdn.twcstorage.ru", ALPN: []string{"h2"}},
	}
	if _, err := f.svc.CreateInbound(ctx, n.ID, cdn); err != nil {
		t.Fatal(err)
	}
	rx := inbound.Spec{Tag: "rx", Port: 443, Transport: "xhttp", Label: "XHTTP",
		Reality: &inbound.Reality{Dest: "www.example.org:443", ServerNames: []string{"rx.example.org"}}, XHTTP: &inbound.XHTTP{Path: "/sync"}}
	if _, err := f.svc.CreateInbound(ctx, n.ID, rx); err != nil {
		t.Fatal(err)
	}
	f.beat(t, "nl", nil, `{"static.example.ru":{"not_after":"`+time.Now().Add(60*24*time.Hour).UTC().Format(time.RFC3339)+`"}}`)
	return f, n.ID
}

func (f *subFixture) viewXHTTP(t *testing.T, xhttp bool) map[string]Connection {
	t.Helper()
	v, err := f.svc.Subscription(context.Background(), SubscriptionRequest{SubToken: f.user.SubToken, UserAgent: "Happ/1.6.0", XHTTP: xhttp})
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]Connection{}
	for _, c := range v.Connections {
		out[c.Name] = c
	}
	return out
}

func TestSubscriptionXHTTPConnections(t *testing.T) {
	f, _ := xhttpSubFixture(t)
	conns := f.viewXHTTP(t, true)
	if len(conns) != 3 {
		t.Fatalf("connections = %+v", conns)
	}
	c := conns["nl · CDN"]
	if c.Address != "185.31.114.248" || c.Port != 443 || c.Transport != "xhttp" || c.Security != "tls" || c.Flow != "" ||
		c.SNI != "9i2kmuhlma.cdn.twcstorage.ru" || c.Host != "9i2kmuhlma.cdn.twcstorage.ru" || c.Fingerprint != "chrome" ||
		!reflect.DeepEqual(c.ALPN, []string{"h2"}) || c.Path != "/api/v2/catalog/sync.json" || c.Mode != "packet-up" || c.PublicKey != "" {
		t.Fatalf("cdn connection = %+v", c)
	}
	var extra map[string]any
	if err := json.Unmarshal(c.Extra, &extra); err != nil {
		t.Fatal(err)
	}
	if len(extra) != 11 || extra["xPaddingKey"] != "_ym_d" || extra["noSSEHeader"] != nil {
		t.Fatalf("extra = %s", c.Extra)
	}
	if extra["sessionIDPlacement"] != "query" || extra["sessionIDKey"] != "sid" || extra["sessionPlacement"] != "query" || extra["sessionKey"] != "sid" {
		t.Fatalf("extra must carry the session fields under both the new and the pre-rename names: %s", c.Extra)
	}
	r := conns["nl · XHTTP"]
	if r.Address != "nl.example.com" || r.Transport != "xhttp" || r.Security != "reality" || r.Flow != "" || r.Path != "/sync" ||
		r.Mode != "auto" || r.SNI != "rx.example.org" || r.PublicKey == "" || r.ShortID == "" || r.Host != "" || r.Extra != nil {
		t.Fatalf("reality xhttp connection = %+v", r)
	}
	if m := conns["nl · L-main"]; m.Path != "" || m.Extra != nil || m.Flow != "xtls-rprx-vision" {
		t.Fatalf("tcp connection changed: %+v", m)
	}
}

func TestSubscriptionHidesXHTTPFromOldSubsAndOldAgents(t *testing.T) {
	f, nodeID := xhttpSubFixture(t)
	if got := f.viewXHTTP(t, false); len(got) != 1 {
		t.Fatalf("old subs got %+v", got)
	}
	if err := f.svc.store.TouchNodeSync(context.Background(), nodeID, AgentCaps{PerInbound: true}); err != nil {
		t.Fatal(err)
	}
	got := f.viewXHTTP(t, true)
	if _, ok := got["nl"]; len(got) != 1 || !ok {
		t.Fatalf("node with an old agent showed %+v", got)
	}
	if err := f.svc.store.TouchNodeSync(context.Background(), nodeID, AgentCaps{PerInbound: true, XHTTP: true}); err != nil {
		t.Fatal(err)
	}
	if got := f.viewXHTTP(t, true); len(got) != 3 {
		t.Fatalf("node with a new agent showed %+v", got)
	}
}

func TestCascadeSkipsLegacySelfsteal(t *testing.T) {
	f := setupCascade(t)
	ctx := context.Background()
	list, err := f.svc.store.ListNodeInbounds(ctx, f.y.ID)
	if err != nil || len(list) != 1 {
		t.Fatalf("exit inbounds: %v, %v", list, err)
	}
	old := list[0]
	old.Tag = "a-local"
	spec, err := SpecOf(&old)
	if err != nil {
		t.Fatal(err)
	}
	spec.Reality.Dest = "selfsteal"
	spec.Reality.ServerNames = []string{"old.example.com"}
	legacy, err := modelOf(f.y.ID, &spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.svc.store.CreateInbound(ctx, legacy, nil); err != nil {
		t.Fatal(err)
	}
	proxy, problem, err := f.svc.cascadeTarget(ctx, f.x.ID, f.y.ID)
	if err != nil || proxy == nil || proxy.SNI != "www.microsoft.com" {
		t.Fatalf("cascade target = %+v, problem = %q, err = %v", proxy, problem, err)
	}
}

func TestCascadeGoesOnlyToTCPReality(t *testing.T) {
	f := setupCascade(t)
	ctx := context.Background()
	if _, err := f.svc.CreateInbound(ctx, f.y.ID, inbound.Spec{Tag: "a-xhttp", Port: 443, Transport: "xhttp",
		Reality: &inbound.Reality{Dest: "www.example.org:443", ServerNames: []string{"a.example.org"}}, XHTTP: &inbound.XHTTP{Path: "/a"}}); err != nil {
		t.Fatal(err)
	}
	resp, err := f.svc.SyncNodeUsers(ctx, f.x.CertCN, -1, AgentCaps{PerInbound: true, XHTTP: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range resp.Routing.Outbounds {
		if o.Tag == "to-exit" && (o.Proxy == nil || o.Proxy.SNI != "www.microsoft.com" || o.Proxy.Flow != inbound.FlowVision) {
			t.Fatalf("cascade went to the xhttp inbound: %+v %+v", o, o.Proxy)
		}
	}
}
