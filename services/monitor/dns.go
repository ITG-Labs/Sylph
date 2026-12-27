package monitor

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"net/netip"
	"os"
	"strings"

	"golang.org/x/net/dns/dnsmessage"
)

var errProbeDNS = errors.New("incomplete probe DNS response")

func dnsServer(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	config, err := io.ReadAll(io.LimitReader(file, (64<<10)+1))
	if err != nil || len(config) > 64<<10 {
		return "", errProbeDNS
	}
	for line := range strings.Lines(string(config)) {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "nameserver" {
			continue
		}
		ip, err := netip.ParseAddr(fields[1])
		if err != nil || ip.Zone() != "" {
			continue
		}
		ip = ip.Unmap()
		if !ip.IsUnspecified() && !ip.IsMulticast() {
			return netip.AddrPortFrom(ip, 53).String(), nil
		}
	}
	return "", errProbeDNS
}

type probeDNS struct {
	runner    *Runner
	server    string
	remaining int
}

func (r *Runner) lookupDNS(ctx context.Context, _ string, host string) ([]netip.Addr, error) {
	server, err := dnsServer(r.dnsFile)
	if err != nil {
		return nil, err
	}
	d := probeDNS{runner: r, server: server, remaining: 64 << 10}
	var answers []netip.Addr
	for _, kind := range []dnsmessage.Type{dnsmessage.TypeA, dnsmessage.TypeAAAA} {
		ips, err := d.resolve(ctx, strings.ToLower(host), kind)
		if err != nil {
			return nil, err
		}
		answers = append(answers, ips...)
	}
	return answers, nil
}

func (d *probeDNS) resolve(ctx context.Context, host string, kind dnsmessage.Type) ([]netip.Addr, error) {
	seen := map[string]bool{}
	for {
		msg, err := d.query(ctx, host, kind)
		if err != nil {
			return nil, err
		}
		if len(msg.Answers) == 0 {
			for _, rr := range msg.Authorities {
				if rr.Header.Type == dnsmessage.TypeNS {
					return nil, errProbeDNS
				}
			}
			return nil, nil
		}
		aliases := map[string]string{}
		var ips []netip.Addr
		var owner string
		for _, rr := range msg.Answers {
			name := strings.ToLower(rr.Header.Name.String())
			if rr.Header.Class != dnsmessage.ClassINET {
				return nil, errProbeDNS
			}
			if cname, ok := rr.Body.(*dnsmessage.CNAMEResource); ok {
				next := strings.ToLower(cname.CNAME.String())
				if !publicName(next) || aliases[name] != "" && aliases[name] != next {
					return nil, errProbeDNS
				}
				aliases[name] = next
				continue
			}
			if rr.Header.Type != kind || owner != "" && owner != name {
				return nil, errProbeDNS
			}
			owner = name
			switch record := rr.Body.(type) {
			case *dnsmessage.AResource:
				if rr.Header.Length != 4 {
					return nil, errProbeDNS
				}
				ips = append(ips, netip.AddrFrom4(record.A))
			case *dnsmessage.AAAAResource:
				if rr.Header.Length != 16 {
					return nil, errProbeDNS
				}
				ips = append(ips, netip.AddrFrom16(record.AAAA))
			default:
				return nil, errProbeDNS
			}
		}
		for aliases[host] != "" {
			seen[host] = true
			next := aliases[host]
			if seen[next] || len(seen) > 8 {
				return nil, errProbeDNS
			}
			delete(aliases, host)
			host = next
		}
		if len(aliases) != 0 || owner != "" && owner != host {
			return nil, errProbeDNS
		}
		if len(ips) > 0 {
			return ips, nil
		}
	}
}

func exactDNSName(data []byte) bool {
	for len(data) > 0 {
		n := int(data[0])
		switch {
		case n == 0:
			return len(data) == 1
		case n >= 0xc0:
			return len(data) == 2
		case n > 63 || n >= len(data):
			return false
		}
		data = data[n+1:]
	}
	return false
}

func validAnswerLengths(parser *dnsmessage.Parser) bool {
	for {
		header, err := parser.AnswerHeader()
		if err == dnsmessage.ErrSectionDone {
			return true
		}
		if err != nil {
			return false
		}
		if header.Type == dnsmessage.TypeCNAME {
			raw, err := parser.UnknownResource()
			if err != nil || !exactDNSName(raw.Data) {
				return false
			}
		} else if parser.SkipAnswer() != nil {
			return false
		}
	}
}

func (d *probeDNS) query(ctx context.Context, host string, kind dnsmessage.Type) (dnsmessage.Message, error) {
	var msg dnsmessage.Message
	name, err := dnsmessage.NewName(host)
	if err != nil {
		return msg, err
	}
	var id [2]byte
	_, _ = rand.Read(id[:])
	q := dnsmessage.Question{Name: name, Class: dnsmessage.ClassINET, Type: kind}
	request := dnsmessage.Message{Header: dnsmessage.Header{ID: binary.BigEndian.Uint16(id[:]), RecursionDesired: true}, Questions: []dnsmessage.Question{q}}
	wire, err := request.Pack()
	if err != nil {
		return msg, err
	}
	for _, network := range []string{"udp", "tcp"} {
		data, err := d.exchange(ctx, network, wire)
		if err != nil {
			return msg, err
		}
		var parser dnsmessage.Parser
		h, err := parser.Start(data)
		if err != nil || !h.Response || h.ID != request.ID || h.OpCode != 0 || h.RCode != dnsmessage.RCodeSuccess {
			return msg, errProbeDNS
		}
		if h.Truncated {
			continue
		}
		if parser.SkipAllQuestions() != nil || !validAnswerLengths(&parser) || parser.SkipAllAuthorities() != nil || parser.SkipAllAdditionals() != nil {
			return msg, errProbeDNS
		}
		if err := msg.Unpack(data); err != nil || len(msg.Questions) != 1 {
			return msg, errProbeDNS
		}
		got := msg.Questions[0]
		if got.Class != q.Class || got.Type != q.Type || !strings.EqualFold(got.Name.String(), host) {
			return msg, errProbeDNS
		}
		return msg, nil
	}
	return msg, errProbeDNS
}

func (d *probeDNS) exchange(ctx context.Context, network string, wire []byte) ([]byte, error) {
	deadline, ok := ctx.Deadline()
	if !ok || d.remaining < 12 {
		return nil, errProbeDNS
	}
	conn, err := d.runner.dial(ctx, network, d.server)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if err := conn.SetDeadline(deadline); err != nil {
		return nil, err
	}
	if network == "tcp" {
		wire = append(binary.BigEndian.AppendUint16(nil, uint16(len(wire))), wire...)
	}
	n, err := conn.Write(wire)
	if err != nil {
		return nil, err
	}
	if n != len(wire) {
		return nil, io.ErrShortWrite
	}
	if network == "tcp" {
		var size [2]byte
		if _, err := io.ReadFull(conn, size[:]); err != nil {
			return nil, err
		}
		n = int(binary.BigEndian.Uint16(size[:]))
		if n > d.remaining {
			return nil, errProbeDNS
		}
		d.remaining -= n
		buf := make([]byte, n)
		_, err = io.ReadFull(conn, buf)
		return buf, err
	}
	buf := make([]byte, d.remaining+1)
	n, err = conn.Read(buf)
	if err != nil {
		return nil, err
	}
	if n > d.remaining {
		return nil, errProbeDNS
	}
	d.remaining -= n
	return buf[:n], nil
}
