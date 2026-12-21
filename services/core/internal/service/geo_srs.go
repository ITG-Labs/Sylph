package service

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/ITG-Labs/sylph/pkg/clientroute"
)

const (
	srsURL        = "https://github.com/runetfreedom/russia-v2ray-rules-dat/releases/latest/download/sing-box.zip"
	maxGeoTagsZip = 96 << 20
)

var releasePath = regexp.MustCompile(`/releases/download/([a-zA-Z0-9._-]{1,128})/sing-box\.zip$`)

func fetchGeoTags(ctx context.Context, client *http.Client, limit int64) (clientroute.Tags, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	var tags clientroute.Tags
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srsURL, nil)
	if err != nil {
		return tags, err
	}
	c := *client
	c.CheckRedirect = func(r *http.Request, via []*http.Request) error {
		r.Header.Del("Referer")
		if len(via) >= 5 || !publicGeoURL(r.URL) {
			return errors.New("unsafe redirect")
		}
		if m := releasePath.FindStringSubmatch(r.URL.Path); m != nil && tags.Release == "" {
			tags.Release = m[1]
		}
		return nil
	}
	resp, err := c.Do(req)
	if err != nil {
		return tags, errors.New("SRS download failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ContentLength > limit {
		return tags, errors.New("invalid SRS response")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || int64(len(body)) > limit {
		return tags, errors.New("invalid SRS archive size")
	}
	zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		return tags, errors.New("invalid SRS archive")
	}
	for _, file := range zr.File {
		if err := ctx.Err(); err != nil {
			return tags, err
		}
		name, ok := strings.CutSuffix(path.Base(file.Name), ".srs")
		if !ok || strings.HasSuffix(file.Name, "/") {
			continue
		}
		if code, ok := strings.CutPrefix(name, "geosite-"); ok && code != "" {
			tags.Geosite = append(tags.Geosite, code)
		} else if code, ok := strings.CutPrefix(name, "geoip-"); ok && code != "" {
			tags.Geoip = append(tags.Geoip, code)
		}
		if len(tags.Geosite) > maxGeoTags || len(tags.Geoip) > maxGeoTags {
			return tags, errors.New("too many SRS categories")
		}
	}
	if !tags.Loaded() {
		return tags, errors.New("missing SRS categories")
	}
	return tags, nil
}
