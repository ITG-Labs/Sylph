package geodb

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/ITG-Labs/sylph/pkg/netaddr"
)

const (
	maxChecksum = 4 << 10
	timeout     = 5 * time.Minute
)

type Downloader struct {
	Client    *http.Client
	AllowHost func(string) bool
	MaxBytes  int64
}

var reserved = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("::/96"),
	netip.MustParsePrefix("::ffff:0:0:0/96"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
}

func PublicAddr(host string) bool {
	addr, err := netip.ParseAddr(host)
	if err != nil || addr.Zone() != "" {
		return false
	}
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() || netaddr.InternalIP(addr) {
		return false
	}
	for _, p := range reserved {
		if p.Contains(addr) {
			return false
		}
	}
	return true
}

var errInternal = errors.New("the link resolves to an internal address")

func PublicClient(tlsConfig *tls.Config, allow func(string) bool) *http.Client {
	dialer := &net.Dialer{Timeout: 30 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil || !allow(host) {
			return errInternal
		}
		return nil
	}}
	return &http.Client{Transport: &http.Transport{
		DialContext:           dialer.DialContext,
		TLSClientConfig:       tlsConfig,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		IdleConnTimeout:       30 * time.Second,
		ForceAttemptHTTP2:     true,
	}}
}

var defaultClient = PublicClient(nil, PublicAddr)

func (d Downloader) checkURL(u *url.URL) error {
	if u.Scheme != "https" || u.Hostname() == "" {
		return errors.New("only https links are allowed")
	}
	if u.User != nil {
		return errors.New("URL userinfo is not allowed")
	}
	allow := d.AllowHost
	if allow == nil {
		allow = netaddr.PublicHost
	}
	if !allow(u.Hostname()) {
		return errors.New("the link points to an internal host")
	}
	return nil
}

func (d Downloader) get(ctx context.Context, raw string, limit int64, w io.Writer) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return 0, errors.New("invalid download URL")
	}
	if err := d.checkURL(req.URL); err != nil {
		return 0, err
	}
	client := *d.Client
	var redirectErr error
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		req.Header.Del("Referer")
		redirectErr = d.checkURL(req.URL)
		if len(via) >= 5 {
			redirectErr = errors.New("too many redirects")
		}
		return redirectErr
	}
	resp, err := client.Do(req)
	if err != nil {
		switch {
		case ctx.Err() != nil:
			return 0, ctx.Err()
		case redirectErr != nil:
			return 0, redirectErr
		case errors.Is(err, errInternal):
			return 0, errInternal
		default:
			return 0, errors.New("https download failed")
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("download answered %d", resp.StatusCode)
	}
	n, err := io.Copy(w, io.LimitReader(resp.Body, limit+1))
	if err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		return 0, errors.New("could not save download")
	}
	if n > limit {
		return 0, fmt.Errorf("file is too big (over %d bytes)", limit)
	}
	return n, nil
}

func (d Downloader) download(ctx context.Context, f *os.File, kind, raw, checksumURL string) (Snapshot, error) {
	if d.Client == nil {
		d.Client = defaultClient
	}
	if d.MaxBytes <= 0 || d.MaxBytes > maxFile {
		d.MaxBytes = maxFile
	}
	hash := sha256.New()
	size, err := d.get(ctx, raw, d.MaxBytes, io.MultiWriter(f, hash))
	if err != nil {
		return Snapshot{}, err
	}
	sum := hex.EncodeToString(hash.Sum(nil))
	if checksumURL != "" {
		var buf strings.Builder
		if _, err := d.get(ctx, checksumURL, maxChecksum, &buf); err != nil {
			return Snapshot{}, fmt.Errorf("sha256 file: %w", err)
		}
		if fields := strings.Fields(buf.String()); len(fields) == 0 || !strings.EqualFold(fields[0], sum) {
			return Snapshot{}, errors.New("sha256 mismatch")
		}
	}
	catalog, err := scan(ctx, kind, f.Name())
	if err != nil {
		return Snapshot{}, err
	}
	return Snapshot{SHA256: sum, Size: size, Path: f.Name(), Catalog: catalog}, nil
}
