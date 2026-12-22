package monitor

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
)

var globalIPv6 = netip.MustParsePrefix("2000::/3")

var excludedNetworks = func() []netip.Prefix {
	var out []netip.Prefix
	for _, block := range []string{
		"0.0.0.0/8", "100.64.0.0/10", "168.63.129.16/32", "192.0.0.0/24", "192.0.2.0/24",
		"192.31.196.0/24", "192.52.193.0/24", "192.88.99.0/24", "192.175.48.0/24",
		"198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4",
		"2001::/23", "2001:db8::/32", "2002::/16", "2620:4f:8000::/48", "3fff::/20",
	} {
		out = append(out, netip.MustParsePrefix(block))
	}
	return out
}()

func publicIP(ip netip.Addr) bool {
	if ip.Zone() != "" {
		return false
	}
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.Is6() && !globalIPv6.Contains(ip) {
		return false
	}
	for _, block := range excludedNetworks {
		if block.Contains(ip) {
			return false
		}
	}
	return true
}

func publicName(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if len(host) > 253 || !strings.Contains(host, ".") {
		return false
	}
	for _, suffix := range []string{".localhost", ".internal", ".local", ".home.arpa", ".onion", ".invalid"} {
		if strings.HasSuffix(host, suffix) {
			return false
		}
	}
	labels := strings.Split(host, ".")
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			allowed := c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-'
			if !allowed {
				return false
			}
		}
	}
	return strings.ContainsAny(labels[len(labels)-1], "abcdefghijklmnopqrstuvwxyz")
}

type endpoint struct {
	host, port string
	expected   netip.Addr
}

func (p Probe) endpoint() (endpoint, error) {
	var ep endpoint
	if !validText(p.Name, 60) || !validText(p.Target, 2048) || p.IntervalSec < 15 || int64(p.IntervalSec) > (1<<63-1)/int64(time.Second) ||
		p.TimeoutSec < 1 || p.TimeoutSec > 30 || p.TimeoutSec >= p.IntervalSec || p.Failures < 1 || p.Failures > 10 ||
		p.MaxMS < 0 || int64(p.MaxMS) > (1<<63-1)/int64(time.Millisecond) {
		return ep, errInvalidData
	}
	ep.host = p.Target
	switch p.Kind {
	case "http", "https":
		u, err := url.Parse(p.Target)
		status, parseErr := strconv.Atoi(p.Expected)
		if err != nil || u.Scheme != p.Kind || u.User != nil || strings.ContainsAny(p.Target, "#\\ ") || strings.HasSuffix(u.Host, ":") ||
			parseErr != nil || len(p.Expected) != 3 || status < 100 || status > 599 {
			return ep, errInvalidData
		}
		ep.host, ep.port = u.Hostname(), u.Port()
		if ep.port == "" {
			ep.port = "80"
			if p.Kind == "https" {
				ep.port = "443"
			}
		}
	case "tcp", "tls":
		host, port, err := net.SplitHostPort(p.Target)
		if err == nil {
			ep.host, ep.port = host, port
		} else if p.Kind == "tls" {
			ep.port = "443"
		}
		if ep.port == "" || p.Expected != "" {
			return ep, errInvalidData
		}
	case "dns":
		ip, err := netip.ParseAddr(p.Expected)
		if err != nil || !publicIP(ip) || !publicName(p.Target) {
			return ep, errInvalidData
		}
		ep.expected = ip.Unmap()
	case "icmp":
		if p.Expected != "" {
			return ep, errInvalidData
		}
	default:
		return ep, errInvalidData
	}
	if ep.port != "" {
		n, err := strconv.ParseUint(ep.port, 10, 16)
		if err != nil || n == 0 {
			return ep, errInvalidData
		}
	}
	if ip, err := netip.ParseAddr(ep.host); err == nil {
		if !publicIP(ip) || p.Kind == "dns" {
			return ep, errInvalidData
		}
	} else if !publicName(ep.host) {
		return ep, errInvalidData
	}
	return ep, nil
}

func (r *Runner) Check(ctx context.Context, p Probe) Result {
	start := r.engine.reg.now()
	result := Result{At: start.UTC(), Status: "unknown"}
	ep, err := p.endpoint()
	if err != nil {
		result.Reason = "invalid_target"
		return result
	}
	if !p.Enabled {
		result.Status = "paused"
		return result
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(p.TimeoutSec)*time.Second)
	defer cancel()
	reason, err := r.checkEndpoint(ctx, p, ep)
	elapsed := r.engine.reg.now().Sub(start)
	result.DurationMS = max(0, elapsed.Milliseconds())
	var netErr net.Error
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		reason = "canceled"
	case errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) || errors.As(err, &netErr) && netErr.Timeout():
		reason = "timeout"
	case reason == "" && p.MaxMS > 0 && elapsed > time.Duration(p.MaxMS)*time.Millisecond:
		reason = "latency"
	}
	result.Reason = reason
	switch reason {
	case "":
		result.Status = "up"
	case "blocked", "canceled":
		result.Status = "unknown"
	case "icmp_unavailable":
		result.Status = "unsupported"
	default:
		result.Status = "down"
	}
	return result
}

func (r *Runner) checkEndpoint(ctx context.Context, p Probe, ep endpoint) (string, error) {
	ip, err := netip.ParseAddr(ep.host)
	if err != nil {
		answers, err := r.lookup(ctx, "ip", strings.TrimSuffix(ep.host, ".")+".")
		if err != nil || len(answers) == 0 {
			return "dns", err
		}
		match := false
		for _, addr := range answers {
			if !publicIP(addr) {
				return "blocked", nil
			}
			if addr.Unmap() == ep.expected {
				match = true
			}
		}
		if p.Kind == "dns" {
			if !match {
				return "dns_mismatch", nil
			}
			return "", nil
		}
		ip = answers[0]
	}
	ip = ip.Unmap()
	if p.Kind == "icmp" {
		return r.ping(ctx, ip)
	}
	addr := net.JoinHostPort(ip.String(), ep.port)
	tlsCfg := &tls.Config{ServerName: ep.host, RootCAs: r.roots, MinVersion: tls.VersionTLS12}
	if p.Kind == "http" || p.Kind == "https" {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.Target, nil)
		if err != nil {
			return "http", err
		}
		tr := &http.Transport{
			DialContext:       func(context.Context, string, string) (net.Conn, error) { return r.dial(ctx, "tcp", addr) },
			DisableKeepAlives: true, DisableCompression: true, TLSClientConfig: tlsCfg, MaxResponseHeaderBytes: 64 << 10,
		}
		defer tr.CloseIdleConnections()
		resp, err := tr.RoundTrip(req)
		if err != nil {
			return "http", err
		}
		defer resp.Body.Close()
		if strconv.Itoa(resp.StatusCode) != p.Expected {
			return "http_" + strconv.Itoa(resp.StatusCode), nil
		}
		n, err := io.Copy(io.Discard, io.LimitReader(resp.Body, (64<<10)+1))
		if n > 64<<10 {
			return "response_too_large", nil
		}
		if err != nil {
			return "http", err
		}
		return "", nil
	}
	conn, err := r.dial(ctx, "tcp", addr)
	if err != nil {
		return "connect", err
	}
	defer conn.Close()
	if p.Kind == "tls" {
		if err := tls.Client(conn, tlsCfg).HandshakeContext(ctx); err != nil {
			return "tls", err
		}
	}
	return "", nil
}

func (r *Runner) ping(ctx context.Context, ip netip.Addr) (string, error) {
	network, bind, proto := "udp4", "0.0.0.0", 1
	var request, reply icmp.Type = ipv4.ICMPTypeEcho, ipv4.ICMPTypeEchoReply
	if ip.Is6() {
		network, bind, proto = "udp6", "::", 58
		request, reply = ipv6.ICMPTypeEchoRequest, ipv6.ICMPTypeEchoReply
	}
	conn, err := r.listen(network, bind)
	if err != nil {
		return "icmp_unavailable", err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		return "icmp_unavailable", err
	}
	payload := make([]byte, 16)
	_, _ = rand.Read(payload)
	msg := icmp.Message{Type: request, Body: &icmp.Echo{Seq: 1, Data: payload}}
	packet, err := msg.Marshal(nil)
	if err != nil {
		return "icmp_unavailable", err
	}
	if _, err := conn.WriteTo(packet, &net.UDPAddr{IP: ip.AsSlice()}); err != nil {
		if errors.Is(err, os.ErrPermission) {
			return "icmp_unavailable", err
		}
		return "icmp", err
	}
	buf := make([]byte, 1500)
	remaining := 64 << 10
	for {
		n, from, err := conn.ReadFrom(buf)
		if err != nil {
			return "icmp", err
		}
		remaining -= n
		if remaining < 0 {
			return "response_too_large", nil
		}
		src, ok := from.(*net.UDPAddr)
		if !ok || !src.IP.Equal(ip.AsSlice()) {
			continue
		}
		response, err := icmp.ParseMessage(proto, buf[:n])
		if err != nil || response.Type != reply || response.Code != 0 {
			continue
		}
		if echo, ok := response.Body.(*icmp.Echo); ok && echo.Seq == 1 && bytes.Equal(echo.Data, payload) {
			return "", nil
		}
	}
}
