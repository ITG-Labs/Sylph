package monitor

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

type dnsFixture struct {
	*Runner
	queries  []string
	dials    []string
	reply    func(string, *dnsmessage.Message)
	editWire func([]byte) []byte
}

func newDNSFixture(t *testing.T) *dnsFixture {
	t.Helper()
	engine, _, _ := incidentFixture(t)
	f := &dnsFixture{Runner: NewRunner(engine, nil)}
	f.dnsFile = filepath.Join(t.TempDir(), "resolv.conf")
	recoveryOK(t, os.WriteFile(f.dnsFile, []byte("search internal\nnameserver resolver.example.com\n nameserver 127.0.0.11 # local\n"), 0600))
	f.dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("missing probe deadline")
		}
		if addr != "127.0.0.11:53" {
			f.dials = append(f.dials, network+" "+addr)
			a, b := net.Pipe()
			b.Close()
			return a, nil
		}
		return &dnsSocket{fixture: f, network: network}, nil
	}
	return f
}

type dnsSocket struct {
	net.Conn
	fixture  *dnsFixture
	network  string
	buf      bytes.Buffer
	deadline time.Time
}

func (s *dnsSocket) Close() error                  { return nil }
func (s *dnsSocket) SetDeadline(t time.Time) error { s.deadline = t; return nil }
func (s *dnsSocket) Read(p []byte) (int, error)    { return s.buf.Read(p) }
func (s *dnsSocket) Write(p []byte) (int, error) {
	if s.deadline.IsZero() || time.Until(s.deadline) > 2*time.Second {
		return 0, errors.New("unbounded DNS socket")
	}
	n := len(p)
	if s.network == "tcp" {
		if n < 2 || int(binary.BigEndian.Uint16(p)) != n-2 {
			return 0, errors.New("bad DNS framing")
		}
		p = p[2:]
	}
	var msg dnsmessage.Message
	if err := msg.Unpack(p); err != nil || msg.Response || !msg.RecursionDesired || len(msg.Questions) != 1 {
		return 0, errors.New("invalid request")
	}
	q := msg.Questions[0]
	if q.Class != dnsmessage.ClassINET {
		return 0, errors.New("bad class")
	}
	f := s.fixture
	f.queries = append(f.queries, s.network+" "+q.Type.String()+" "+q.Name.String())
	msg.Response = true
	f.reply(s.network, &msg)
	wire, err := msg.Pack()
	if err != nil {
		return 0, err
	}
	if s.network == "tcp" {
		s.buf.Write(binary.BigEndian.AppendUint16(nil, uint16(len(wire))))
	}
	if f.editWire != nil {
		wire = f.editWire(wire)
	}
	s.buf.Write(wire)
	return n, nil
}

func dnsRecord(owner, value string) dnsmessage.Resource {
	h := dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName(owner), Class: dnsmessage.ClassINET}
	ip, err := netip.ParseAddr(value)
	if err != nil {
		return dnsmessage.Resource{Header: h, Body: &dnsmessage.CNAMEResource{CNAME: dnsmessage.MustNewName(value)}}
	}
	if ip.Is4() {
		return dnsmessage.Resource{Header: h, Body: &dnsmessage.AResource{A: ip.As4()}}
	}
	return dnsmessage.Resource{Header: h, Body: &dnsmessage.AAAAResource{AAAA: ip.As16()}}
}

func TestTargetPolicyDNSWire(t *testing.T) {
	f := newDNSFixture(t)
	public := false
	f.reply = func(_ string, msg *dnsmessage.Message) {
		q := msg.Questions[0]
		if q.Type == dnsmessage.TypeA {
			msg.Answers = []dnsmessage.Resource{dnsRecord(q.Name.String(), "8.8.8.8")}
		} else if !public {
			msg.Answers = []dnsmessage.Resource{dnsRecord(q.Name.String(), "::ffff:10.0.0.1")}
		}
	}
	if got := f.Check(t.Context(), sampleProbe()); got.Reason != "blocked" || len(f.dials) != 0 {
		t.Fatal(got, f.dials)
	}
	public = true
	if got := f.Check(t.Context(), sampleProbe()); got.Status != "up" || len(f.dials) != 1 || f.dials[0] != "tcp 8.8.8.8:443" {
		t.Fatal(got, f.dials)
	}
	if len(f.queries) != 4 || f.queries[0] != "udp TypeA api.example.com." || f.queries[1] != "udp TypeAAAA api.example.com." {
		t.Fatal(f.queries)
	}
}

func TestProbeDNSRecords(t *testing.T) {
	f := newDNSFixture(t)
	p := sampleProbe()
	p.Kind, p.Target, p.Expected = "dns", "api.example.com", "8.8.8.8"
	f.reply = func(_ string, msg *dnsmessage.Message) {
		q := msg.Questions[0]
		if q.Type == dnsmessage.TypeAAAA {
			msg.Answers = []dnsmessage.Resource{dnsRecord(q.Name.String(), "::ffff:8.8.8.8")}
		}
	}
	if got := f.Check(t.Context(), p); got.Reason != "dns_mismatch" {
		t.Fatal(got)
	}
	p.Expected = "::ffff:8.8.8.8"
	if got := f.Check(t.Context(), p); got.Status != "up" {
		t.Fatal(got)
	}
	f.reply = func(_ string, msg *dnsmessage.Message) { msg.RCode = dnsmessage.RCodeNameError }
	if got := f.Check(t.Context(), p); got.Reason != "dns" || len(f.queries) < 5 || len(f.dials) != 0 {
		t.Fatal(got, f.queries, f.dials)
	}
	recoveryOK(t, os.WriteFile(f.dnsFile, []byte("nameserver attacker.example.com\nnameserver 10.1.1.1:8053\nnameserver ::ffff:0.0.0.0\n"), 0600))
	before := len(f.queries)
	if got := f.Check(t.Context(), p); got.Reason != "dns" || len(f.queries) != before || len(f.dials) != 0 {
		t.Fatal(got, f.queries, f.dials)
	}
}

func TestProbeDNSAliases(t *testing.T) {
	f := newDNSFixture(t)
	p := sampleProbe()
	p.Kind, p.Target, p.Expected = "dns", "api.example.com", "2606:4700:4700::1111"
	f.reply = func(network string, msg *dnsmessage.Message) {
		q := msg.Questions[0]
		if q.Name.String() == "api.example.com." {
			msg.Answers = []dnsmessage.Resource{dnsRecord("API.example.com.", "edge.example.com.")}
			return
		}
		if q.Name.String() != "edge.example.com." {
			t.Fatal(q)
		}
		if network == "udp" {
			msg.Truncated = true
			return
		}
		addr := "8.8.8.8"
		if q.Type == dnsmessage.TypeAAAA {
			addr = p.Expected
		}
		msg.Answers = []dnsmessage.Resource{dnsRecord("node.example.com.", addr), dnsRecord("edge.example.com.", "Node.example.com.")}
	}
	if got := f.Check(t.Context(), p); got.Status != "up" || len(f.queries) != 6 || len(f.dials) != 0 {
		t.Fatal(got, f.queries, f.dials)
	}
}

func TestTargetPolicyDNSPartial(t *testing.T) {
	for _, bad := range []string{
		"servfail", "nxdomain", "wrong-id", "wrong-owner", "wrong-question", "wrong-type", "not-response",
		"loop", "conflict", "alias-private", "alias-length", "truncated-tcp", "short-tcp", "short-udp", "budget",
	} {
		t.Run(bad, func(t *testing.T) {
			f := newDNSFixture(t)
			f.reply = func(network string, msg *dnsmessage.Message) {
				q := msg.Questions[0]
				host := q.Name.String()
				if q.Type == dnsmessage.TypeA {
					msg.Answers = []dnsmessage.Resource{dnsRecord(host, "8.8.8.8")}
					return
				}
				switch bad {
				case "servfail":
					msg.RCode = dnsmessage.RCodeServerFailure
				case "nxdomain":
					msg.RCode = dnsmessage.RCodeNameError
				case "wrong-id":
					msg.ID++
				case "wrong-owner":
					msg.Answers = []dnsmessage.Resource{dnsRecord("other.example.com.", "2606:4700:4700::1111")}
				case "wrong-question":
					msg.Questions[0].Name = dnsmessage.MustNewName("other.example.com.")
				case "wrong-type":
					msg.Answers = []dnsmessage.Resource{dnsRecord(host, "8.8.8.8")}
				case "not-response":
					msg.Response = false
				case "loop":
					msg.Answers = []dnsmessage.Resource{dnsRecord(host, "other.example.com."), dnsRecord("other.example.com.", host)}
				case "conflict":
					msg.Answers = []dnsmessage.Resource{dnsRecord(host, "one.example.com."), dnsRecord(host, "two.example.com.")}
				case "alias-private":
					msg.Answers = []dnsmessage.Resource{dnsRecord(host, "other.example.com."), dnsRecord("other.example.com.", "fd00::1")}
				case "alias-length":
					if host == "api.example.com." {
						msg.Answers = []dnsmessage.Resource{dnsRecord(host, "other.example.com.")}
						f.editWire = func(wire []byte) []byte {
							f.editWire = nil
							off := bytes.LastIndex(wire, []byte("\x05other")) - 2
							binary.BigEndian.PutUint16(wire[off:], 65535)
							return wire
						}
					}
				case "truncated-tcp":
					msg.Truncated = true
				case "short-tcp", "short-udp":
					if bad == "short-tcp" && network == "udp" {
						msg.Truncated = true
						return
					}
					f.editWire = func(wire []byte) []byte { return wire[:len(wire)-1] }
					msg.Answers = []dnsmessage.Resource{dnsRecord(host, "2606:4700:4700::1111")}
				case "budget":
					if network == "udp" {
						msg.Truncated = true
						return
					}
					for range 2337 {
						msg.Answers = append(msg.Answers, dnsRecord(host, "2606:4700:4700::1111"))
					}
				}
			}
			if got := f.Check(t.Context(), sampleProbe()); got.Status == "up" || len(f.dials) != 0 || len(f.queries) < 2 || len(f.queries) > 3 {
				t.Fatal(got, f.queries, f.dials)
			}
		})
	}
}

func TestProbeDNSDeadline(t *testing.T) {
	f := newDNSFixture(t)
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	f.dial = func(context.Context, string, string) (net.Conn, error) { return a, nil }
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if got := f.Check(ctx, sampleProbe()); got.Reason != "timeout" {
		t.Fatal(got)
	}
}

func TestTargetPolicyDNSCNAMELength(t *testing.T) {
	for _, enc := range []struct {
		name string
		wire string
	}{
		{"compressed", "\x05other\xc0\x10"},
		{"uncompressed", "\x05other\x07example\x03com\x00"},
	} {
		for _, tc := range []struct {
			name   string
			length int
		}{
			{"valid", len(enc.wire)},
			{"undersized", 2},
			{"short-terminal", len(enc.wire) - 1},
			{"oversized", len(enc.wire) + 1},
		} {
			t.Run(enc.name+"/"+tc.name, func(t *testing.T) {
				f := newDNSFixture(t)
				f.reply = func(_ string, msg *dnsmessage.Message) {
					q := msg.Questions[0]
					if q.Type == dnsmessage.TypeA {
						msg.Answers = []dnsmessage.Resource{dnsRecord(q.Name.String(), "8.8.8.8")}
						return
					}
					if q.Name.String() == "other.example.com." {
						return
					}
					msg.Answers = []dnsmessage.Resource{dnsRecord("api.example.com.", "other.example.com.")}
					f.editWire = func(wire []byte) []byte {
						f.editWire = nil
						off := bytes.LastIndex(wire, []byte("\x05other"))
						if off < 2 {
							t.Fatal("missing CNAME")
						}
						binary.BigEndian.PutUint16(wire[off-2:], uint16(tc.length))
						wire = append(wire[:off], enc.wire...)
						if tc.length > len(enc.wire) {
							wire = append(wire, 0)
						}
						return wire
					}
				}
				got := f.Check(t.Context(), sampleProbe())
				if tc.name == "valid" {
					if got.Status != "up" || len(f.queries) != 3 || f.queries[2] != "udp TypeAAAA other.example.com." || len(f.dials) != 1 || f.dials[0] != "tcp 8.8.8.8:443" {
						t.Fatal(got, f.queries, f.dials)
					}
				} else if got.Reason != "dns" || len(f.queries) != 2 || len(f.dials) != 0 {
					t.Fatal(got, f.queries, f.dials)
				}
			})
		}
	}
}
