package monitor

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ITG-Labs/sylph/pkg/mtls"
	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
)

func sampleProbe() Probe {
	return Probe{Name: "API", Kind: "tcp", Target: "api.example.com:443", IntervalSec: 15, TimeoutSec: 2, Failures: 2, Enabled: true}
}

func probeIPs(ips ...string) []netip.Addr {
	var out []netip.Addr
	for _, ip := range ips {
		out = append(out, netip.MustParseAddr(ip))
	}
	return out
}

func probeRunner(t *testing.T) (*Runner, *time.Time) {
	t.Helper()
	e, _, now := incidentFixture(t)
	r := NewRunner(e, nil)
	r.lookup = func(context.Context, string, string) ([]netip.Addr, error) {
		return probeIPs("8.8.8.8"), nil
	}
	r.dial = func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("unavailable")
	}
	r.listen = func(string, string) (net.PacketConn, error) { return nil, syscall.EPERM }
	return r, now
}

func TestTargetPolicy(t *testing.T) {
	r, _ := probeRunner(t)
	ctx := t.Context()
	p := sampleProbe()
	var answers []netip.Addr
	var lookupCount, dialCount int
	var dialed string
	r.lookup = func(_ context.Context, network, host string) ([]netip.Addr, error) {
		if network != "ip" || host != "api.example.com." {
			t.Fatalf("lookup: %s %s", network, host)
		}
		lookupCount++
		return answers, nil
	}
	r.dial = func(_ context.Context, network, address string) (net.Conn, error) {
		dialCount++
		dialed = address
		if network != "tcp" {
			t.Fatal(network)
		}
		a, b := net.Pipe()
		b.Close()
		return a, nil
	}
	for _, ip := range []string{
		"127.0.0.1", "0.1.2.3", "10.0.0.1", "172.16.0.1", "192.168.10.1", "100.100.100.200",
		"169.254.169.254", "168.63.129.16", "192.0.0.1", "192.0.2.1", "192.88.99.1", "198.18.0.1",
		"198.51.100.1", "203.0.113.1", "224.0.0.1", "240.1.2.3", "::", "::1", "fc00::1", "fe80::1",
		"ff02::1", "::ffff:127.0.0.1", "::ffff:169.254.169.254", "64:ff9b::a00:1", "2001::1",
		"2001:db8::1", "2002:a00:1::", "3fff::1", "fec0::1",
	} {
		answers = probeIPs("8.8.8.8", ip)
		if got := r.Check(ctx, p); got.Status != "unknown" || got.Reason != "blocked" || dialCount != 0 {
			t.Fatalf("mixed %s: %+v, dials=%d", ip, got, dialCount)
		}
	}
	before := lookupCount
	for _, tc := range []struct{ ip, addr string }{{"::ffff:8.8.4.4", "8.8.4.4:443"}, {"2606:4700:4700::1111", "[2606:4700:4700::1111]:443"}} {
		answers = probeIPs(tc.ip)
		if got := r.Check(ctx, p); got.Status != "up" || dialed != tc.addr {
			t.Fatalf("%s: %+v, dialed=%s", tc.ip, got, dialed)
		}
	}
	answers = probeIPs("10.0.0.1")
	if got := r.Check(ctx, p); got.Reason != "blocked" || dialCount != 2 || lookupCount != before+3 {
		t.Fatal(got, dialCount, lookupCount)
	}
	for _, target := range []string{
		"http://user:pass@api.example.com", "http://localhost", "http://metadata.google.internal",
		"http://[::ffff:10.1.2.3]", "http://[fe80::1%25eth0]", "http://169.254.169.254",
		"http://api.example.com:0", "http://api.example.com:65536", "http://api.example.com/#foo",
		"http://api.example.com/\r\nAuthorization: hi", "https://api.example.com", "http://api.example.com:",
		"http://2130706433", "http://127.1", "http://core",
	} {
		p.Kind, p.Target, p.Expected = "http", target, "200"
		if got := r.Check(ctx, p); got.Status != "unknown" || dialCount != 2 {
			t.Fatalf("accepted %q: %+v", target, got)
		}
	}
}

func TestTargetPolicyHTTP(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://proxy.invalid:8888")
	r, _ := probeRunner(t)
	p := sampleProbe()
	p.Kind, p.Target, p.Expected = "http", "http://api.example.com:8080/health?ok=1", "200"
	var calls atomic.Int32
	for _, tc := range []struct {
		status int
		size   int
		reason string
	}{{302, 0, "http_302"}, {200, 64 << 10, ""}, {200, (64 << 10) + 1, "response_too_large"}} {
		done := make(chan error, 1)
		r.dial = func(_ context.Context, _, address string) (net.Conn, error) {
			calls.Add(1)
			if address != "8.8.8.8:8080" {
				return nil, errors.New("wrong destination")
			}
			a, b := net.Pipe()
			go func() {
				defer b.Close()
				req, err := http.ReadRequest(bufio.NewReader(b))
				if err == nil && (req.Method != "GET" || req.Host != "api.example.com:8080" || req.RequestURI != "/health?ok=1" || req.Header.Get("Authorization") != "") {
					err = errors.New("unexpected request")
				}
				done <- err
				fmt.Fprintf(b, "HTTP/1.1 %d Test\r\nLocation: http://api.example.com:8080/next\r\nContent-Length: %d\r\n\r\n%s", tc.status, tc.size, strings.Repeat("x", tc.size))
			}()
			return a, nil
		}
		got := r.Check(t.Context(), p)
		if got.Reason != tc.reason || (got.Status == "up") != (tc.reason == "") || calls.Swap(0) != 1 {
			t.Fatal(got)
		}
		recoveryOK(t, <-done)
	}
}

type bufferedProbeConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c bufferedProbeConn) Read(p []byte) (int, error) { return c.reader.Read(p) }

func TestProbeResultsTLS(t *testing.T) {
	r, now := probeRunner(t)
	p := sampleProbe()
	p.Kind = "tls"
	ca, err := mtls.NewCA("test", *now)
	recoveryOK(t, err)
	r.roots = x509.NewCertPool()
	r.roots.AddCert(ca.Cert)
	for _, tc := range []struct {
		name    string
		ttl     time.Duration
		trusted bool
		want    string
	}{{"api.example.com", time.Hour, true, "up"}, {"wrong.example.com", time.Hour, true, "down"}, {"api.example.com", -time.Minute, true, "down"}, {"api.example.com", time.Hour, false, "down"}} {
		leaf, err := ca.Issue(tc.name, mtls.ServerUsage, "", *now, tc.ttl)
		recoveryOK(t, err)
		if !tc.trusted {
			r.roots = x509.NewCertPool()
		}
		sni := make(chan string, 1)
		r.dial = func(_ context.Context, _, address string) (net.Conn, error) {
			if address != "8.8.8.8:443" {
				t.Fatal(address)
			}
			a, b := net.Pipe()
			go func() {
				defer b.Close()
				server := tls.Server(b, &tls.Config{GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
					sni <- hello.ServerName
					return &tls.Certificate{Certificate: [][]byte{leaf.Cert.Raw}, PrivateKey: leaf.Key}, nil
				}})
				_ = server.Handshake()
			}()
			return bufferedProbeConn{a, bufio.NewReaderSize(a, 16<<10)}, nil
		}
		if got := r.Check(t.Context(), p); got.Status != tc.want || tc.want == "down" && got.Reason != "tls" || <-sni != "api.example.com" {
			t.Fatal(got, tc)
		}
	}
}

func TestTargetPolicyHTTPSDeadline(t *testing.T) {
	r, _ := probeRunner(t)
	p := sampleProbe()
	p.Kind, p.Target, p.Expected = "https", "https://api.example.com", "200"
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	r.dial = func(_ context.Context, _, address string) (net.Conn, error) {
		if address != "8.8.8.8:443" {
			return nil, errors.New("not pinned")
		}
		return a, nil
	}
	done := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, b)
		done <- err
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	if got := r.Check(ctx, p); got.Reason != "timeout" {
		t.Fatal(got)
	}
	select {
	case err := <-done:
		recoveryOK(t, err)
	case <-time.After(time.Second):
		t.Fatal("TLS connection remained open after probe deadline")
	}
}

func TestProbeResultsLatencyBoundary(t *testing.T) {
	r, now := probeRunner(t)
	p := sampleProbe()
	p.MaxMS = 100
	r.dial = func(context.Context, string, string) (net.Conn, error) {
		*now = now.Add(100*time.Millisecond + time.Nanosecond)
		a, b := net.Pipe()
		b.Close()
		return a, nil
	}
	if got := r.Check(t.Context(), p); got.Reason != "latency" {
		t.Fatal(got)
	}
}

type echoSocket struct {
	net.PacketConn
	proto    int
	addr     net.Addr
	response []byte
	noise    int
}

func (s *echoSocket) Close() error                { return nil }
func (s *echoSocket) SetDeadline(time.Time) error { return nil }

func (s *echoSocket) WriteTo(p []byte, addr net.Addr) (int, error) {
	msg, err := icmp.ParseMessage(s.proto, p)
	if err != nil {
		return 0, err
	}
	switch msg.Type {
	case ipv4.ICMPTypeEcho:
		msg.Type = ipv4.ICMPTypeEchoReply
	case ipv6.ICMPTypeEchoRequest:
		msg.Type = ipv6.ICMPTypeEchoReply
	default:
		return 0, errors.New("not echo")
	}
	s.addr = addr
	s.response, err = msg.Marshal(nil)
	return len(p), err
}

func (s *echoSocket) ReadFrom(p []byte) (int, net.Addr, error) {
	if s.noise > 0 {
		s.noise--
		return len(p), &net.UDPAddr{IP: net.IPv4(8, 8, 4, 4)}, nil
	}
	return copy(p, s.response), s.addr, nil
}

func TestProbeResultsICMP(t *testing.T) {
	r, _ := probeRunner(t)
	p := sampleProbe()
	p.Kind, p.Target = "icmp", "api.example.com"
	for _, tc := range []struct {
		ip, network, bind string
		proto, noise      int
		reason            string
	}{{"8.8.8.8", "udp4", "0.0.0.0", 1, 1, ""}, {"2606:4700:4700::1111", "udp6", "::", 58, 1, ""}, {"8.8.8.8", "udp4", "0.0.0.0", 1, 50, "response_too_large"}} {
		s := &echoSocket{proto: tc.proto, noise: tc.noise}
		r.lookup = func(context.Context, string, string) ([]netip.Addr, error) { return probeIPs(tc.ip), nil }
		r.listen = func(network, bind string) (net.PacketConn, error) {
			if network != tc.network || bind != tc.bind {
				t.Fatalf("socket %s %s", network, bind)
			}
			return s, nil
		}
		if got := r.Check(t.Context(), p); got.Reason != tc.reason || s.addr.String() != net.JoinHostPort(tc.ip, "0") {
			t.Fatal(got, s.addr)
		}
	}
}

func TestProbeResults(t *testing.T) {
	r, now := probeRunner(t)
	p := sampleProbe()
	p.Kind, p.Target, p.Expected = "dns", "api.example.com", "2606:4700:4700::1111"
	if got := r.Check(t.Context(), p); got.Status != "down" || got.Reason != "dns_mismatch" {
		t.Fatal(got)
	}
	r.lookup = func(context.Context, string, string) ([]netip.Addr, error) {
		*now = now.Add(101 * time.Millisecond)
		return probeIPs("8.8.8.8", "2606:4700:4700::1111"), nil
	}
	for _, ip := range []string{"8.8.8.8", "2606:4700:4700::1111"} {
		p.Expected, p.MaxMS = ip, 101
		if got := r.Check(t.Context(), p); got.Status != "up" || got.DurationMS != 101 {
			t.Fatal(got)
		}
		p.MaxMS = 100
		if got := r.Check(t.Context(), p); got.Status != "down" || got.Reason != "latency" {
			t.Fatal(got)
		}
	}
	p.Kind, p.Expected, p.MaxMS = "icmp", "", 0
	if got := r.Check(t.Context(), p); got.Status != "unsupported" || got.Reason == "" {
		t.Fatal(got)
	}
	r.lookup = func(ctx context.Context, _, _ string) ([]netip.Addr, error) {
		until, ok := ctx.Deadline()
		if !ok || time.Until(until) > 2*time.Second {
			t.Fatal("unbounded DNS")
		}
		return nil, context.DeadlineExceeded
	}
	if got := r.Check(t.Context(), p); got.Status != "down" || got.Reason != "timeout" {
		t.Fatal(got)
	}
}
