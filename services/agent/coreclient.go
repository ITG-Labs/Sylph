package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"regexp"

	"github.com/ITG-Labs/sylph/pkg/apiclient"
	"github.com/ITG-Labs/sylph/pkg/mtls"
	"github.com/ITG-Labs/sylph/pkg/noderoute"
)

type SyncUser struct {
	UUID     string   `json:"uuid"`
	PlanID   int64    `json:"plan_id,omitempty"`
	EgressIP string   `json:"egress_ip,omitempty"`
	Inbounds []string `json:"inbounds,omitempty"`
}

type GeoSource struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	URL       string `json:"url,omitempty"`
	SHA256URL string `json:"sha256_url,omitempty"`
	SHA256    string `json:"sha256,omitempty"`
	Size      int64  `json:"size,omitempty"`
}

type SyncGeo struct {
	Version    int         `json:"version,omitempty"`
	Generation int64       `json:"generation,omitempty"`
	Sources    []GeoSource `json:"sources"`
}

func (g *SyncGeo) managed() bool {
	return g != nil && g.Version == 2
}

var geoSHA = regexp.MustCompile(`^[0-9a-f]{64}$`)

func validGeoFile(sha string, size int64) bool {
	return geoSHA.MatchString(sha) && size > 0 && size <= 200<<20
}

type Reality struct {
	Dest        string   `json:"dest"`
	ServerNames []string `json:"server_names"`
	ShortIDs    []string `json:"short_ids"`
	Fingerprint string   `json:"fingerprint"`
	PrivateKey  string   `json:"private_key"`
}

type Inbound struct {
	Tag       string   `json:"tag"`
	Port      int      `json:"port"`
	Protocol  string   `json:"protocol"`
	Transport string   `json:"transport"`
	Security  string   `json:"security"`
	Flow      string   `json:"flow"`
	Reality   *Reality `json:"reality,omitempty"`
	XHTTP     *XHTTP   `json:"xhttp,omitempty"`
	TLS       *TLS     `json:"tls,omitempty"`
}

type SyncResp struct {
	Version     int64              `json:"version"`
	Users       []SyncUser         `json:"users"`
	Inbounds    []Inbound          `json:"inbounds"`
	Routing     *noderoute.Profile `json:"routing,omitempty"`
	ServiceKeys []string           `json:"service_keys,omitempty"`
	Geo         *SyncGeo           `json:"geo,omitempty"`
}

type Delta struct {
	KeyUUID   string `json:"key_uuid"`
	Inbound   string `json:"inbound,omitempty"`
	BytesUp   int64  `json:"bytes_up"`
	BytesDown int64  `json:"bytes_down"`
}

type Heartbeat struct {
	AgentVersion   string                `json:"agent_version"`
	XrayVersion    string                `json:"xray_version"`
	AgentUptimeSec int64                 `json:"agent_uptime_sec"`
	XrayUptimeSec  *int64                `json:"xray_uptime_sec"`
	ActiveUsers    *int                  `json:"active_users"`
	ConfigError    *string               `json:"config_error"`
	GeoStatus      map[string]GeoStatus  `json:"geo_status,omitempty"`
	RoutingError   *string               `json:"routing_error,omitempty"`
	Addresses      []AddressStatus       `json:"addresses"`
	Online         *[]OnlineKey          `json:"online,omitempty"`
	TLSStatus      map[string]CertStatus `json:"tls_status,omitempty"`
	Applied        []string              `json:"applied_inbounds"`
}

type OnlineKey struct {
	Key string     `json:"key"`
	IPs []OnlineIP `json:"ips"`
}

type OnlineIP struct {
	IP     string `json:"ip"`
	AgeSec int64  `json:"age_sec"`
}

type CoreClient struct {
	api *apiclient.Client
}

func NewCoreClient(cfg *Config, logger *slog.Logger) (*CoreClient, error) {
	certPEM, err := os.ReadFile(cfg.TLSCert)
	if err != nil {
		return nil, fmt.Errorf("read tls cert: %w", err)
	}
	keyPEM, err := os.ReadFile(cfg.TLSKey)
	if err != nil {
		return nil, fmt.Errorf("read tls key: %w", err)
	}
	caPEM, err := os.ReadFile(cfg.CACert)
	if err != nil {
		return nil, fmt.Errorf("read ca cert: %w", err)
	}
	tlsCfg, err := mtls.NewClientTLSConfig(mtls.ClientConfig{
		CertPEM:    certPEM,
		KeyPEM:     keyPEM,
		CAPEM:      caPEM,
		ServerName: cfg.ServerName,
	})
	if err != nil {
		return nil, fmt.Errorf("tls config: %w", err)
	}
	api, err := apiclient.New("agent", cfg.CoreURL, tlsCfg, logger)
	if err != nil {
		return nil, fmt.Errorf("api client: %w", err)
	}
	return &CoreClient{api: api}, nil
}

func newCoreClientForTest(cfg *Config, logger *slog.Logger) *CoreClient {
	api, err := apiclient.New("agent", cfg.CoreURL, nil, logger)
	if err != nil {
		panic(err)
	}
	return &CoreClient{api: api}
}

func (c *CoreClient) SyncUsers(ctx context.Context, knownVersion int64) (*SyncResp, error) {
	var resp SyncResp
	body := map[string]any{"known_version": knownVersion, "per_inbound": true, "xhttp": true, "geo_v2": true}
	if err := c.api.Do(ctx, http.MethodPost, "/v1/sync/users", body, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *CoreClient) DownloadGeo(ctx context.Context, sha string, dst io.Writer, size int64) error {
	if !validGeoFile(sha, size) {
		return fmt.Errorf("invalid geo sha256 or size")
	}
	hash := sha256.New()
	n, err := c.api.Download(ctx, "/v1/sync/geo/"+sha, io.MultiWriter(dst, hash), size)
	if err != nil {
		return err
	}
	if n != size || hex.EncodeToString(hash.Sum(nil)) != sha {
		return fmt.Errorf("geo size or sha256 mismatch")
	}
	return nil
}

func (c *CoreClient) ReportDeltas(ctx context.Context, batch *Batch) (bool, error) {
	var resp struct {
		Duplicate bool `json:"duplicate"`
	}
	if err := c.api.Do(ctx, http.MethodPost, "/v1/sync/deltas", batch, &resp); err != nil {
		return false, err
	}
	return resp.Duplicate, nil
}

func (c *CoreClient) Heartbeat(ctx context.Context, hb Heartbeat) error {
	return c.api.Do(ctx, http.MethodPost, "/v1/sync/heartbeat", hb, nil)
}

type GeoStatus struct {
	SHA256        string `json:"sha256,omitempty"`
	AppliedSHA256 string `json:"applied_sha256,omitempty"`
	Size          int64  `json:"size,omitempty"`
	DownloadedAt  string `json:"downloaded_at,omitempty"`
	Error         string `json:"error,omitempty"`
}
