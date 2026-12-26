package acceptance

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/ITG-Labs/sylph/pkg/telemetry"
)

type host struct {
	id, dir string
	client  *telemetry.Client
}

type invitation struct {
	ID, Token string
	Host      string `json:"host_id"`
	URL       string `json:"monitor_url"`
	Pin       string `json:"root_fingerprint"`
	Server    string `json:"server_name"`
}

func (l *lab) claim(i invitation, dir string, show func(string)) error {
	if i.Pin != l.pin || i.Server != "monitor.sylph.internal" || i.URL != "" && i.URL != l.monitor {
		return fmt.Errorf("wrong invitation target")
	}
	ctx, cancel := context.WithTimeout(l.t.Context(), 90*time.Second)
	defer cancel()
	c, err := telemetry.Enroll(ctx, telemetry.Enrollment{URL: l.monitor, RootFingerprint: l.pin, ServerName: i.Server, KeyDir: dir}, i.Token, show)
	if err == nil && c.HostID != i.Host {
		return fmt.Errorf("unexpected host identity")
	}
	return err
}

func (l *lab) enroll(name, id string) host {
	t := l.t
	t.Helper()
	var i invitation
	if id == "" {
		l.api("POST", "hosts", map[string]any{"name": name, "logs_allowed": true}, 201, &i)
	} else {
		l.api("POST", "hosts/"+id+"/enroll", nil, 201, &i)
	}
	dir := l.dir + "/keys-" + name
	pin, done := make(chan string, 1), make(chan error, 1)
	go func() { done <- l.claim(i, dir, func(value string) { pin <- value }) }()
	var fingerprint string
	select {
	case fingerprint = <-pin:
	case err := <-done:
		t.Fatalf("claim: %v", err)
	}
	path := "requests/" + i.ID
	wait(t, "claimed SPKI", 20*time.Second, func() bool {
		var req struct{ Status, Fingerprint string }
		l.api("GET", path, nil, 200, &req)
		if req.Status == "pending" {
			return false
		}
		if req.Status != "claimed" || req.Fingerprint != fingerprint {
			t.Fatal("SPKI mismatch")
		}
		return true
	})
	l.api("POST", path+"/approve", map[string]string{"fingerprint": fingerprint}, 204, nil)
	check(t, <-done)
	client, err := telemetry.LoadClient(dir)
	check(t, err)
	return host{i.Host, dir, client}
}

func (l *lab) deny(hosts ...host) {
	for _, h := range hosts {
		version, err := os.ReadFile(h.dir + "/current")
		check(l.t, err)
		data, err := os.ReadFile(h.dir + "/" + strings.TrimSpace(string(version)) + "/bundle.json")
		check(l.t, err)
		var b struct{ KeyPEM []byte }
		check(l.t, json.Unmarshal(data, &b))
		key, err := tls.X509KeyPair(h.client.Credential().CertPEM, b.KeyPEM)
		check(l.t, err)
		cfg := &tls.Config{RootCAs: l.roots, ServerName: "monitor.sylph.internal", Certificates: []tls.Certificate{key}}
		client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: cfg, DisableKeepAlives: true}}
		for _, action := range []string{"metrics", "logs", "renew"} {
			resp, err := client.Post(l.monitor+"/v1/collector/"+action, "application/json", nil)
			check(l.t, err)
			resp.Body.Close()
			if resp.StatusCode != 403 {
				l.t.Fatalf("old certificate %s status=%d", action, resp.StatusCode)
			}
		}
	}
}

func (l *lab) packet(h host, stream string, n int) telemetry.Batch {
	at := time.Now().UTC().Truncate(time.Millisecond)
	b := telemetry.Batch{Version: 1, ID: fmt.Sprintf("case-%d", n), Generation: h.client.Credential().Generation, Stream: stream, Seq: uint64(n), At: at}
	if stream == "metrics" {
		b.Samples = []telemetry.Sample{{Metric: "cpu_percent", Value: 33}}
	} else {
		b.Logs = []telemetry.Record{{At: at, ID: fmt.Sprintf("%064x", n), Service: "core", Level: "INFO", Message: "starting"}}
	}
	return b
}

func (l *lab) upload(h host, stream string, n, want int) {
	l.t.Helper()
	l.send(h, l.packet(h, stream, n), want)
}

func (l *lab) send(h host, b telemetry.Batch, want int) {
	t := l.t
	t.Helper()
	check(t, telemetry.Validate(b, time.Now()))
	var data bytes.Buffer
	writer := gzip.NewWriter(&data)
	check(t, json.NewEncoder(writer).Encode(b))
	check(t, writer.Close())
	for attempt := 1; ; attempt++ {
		ack, status, err := h.client.Upload(t.Context(), b.Stream, data.Bytes())
		if status == want && (want == 200 && err == nil && ack.ID == b.ID || want >= 400 && err != nil) {
			return
		}
		if attempt >= 3 || want != 200 || status != 503 && status != 429 && status != 0 {
			t.Fatalf("%s %s: got %d want %d err=%v", b.Stream, b.ID, status, want, err)
		}
		t.Logf("%s %s attempt=%d status=%d retrying identical body", b.Stream, b.ID, attempt, status)
		time.Sleep(5 * time.Second)
	}
}

func (l *lab) card(h host, status string) {
	var card struct{ ID, Status string }
	l.api("GET", "hosts/"+h.id, nil, 200, &card)
	if card.ID != h.id || card.Status != status {
		l.t.Fatalf("wrong host state: %s want %s", card.Status, status)
	}
}

func window(id string) url.Values {
	now := time.Now().UTC()
	return url.Values{"host_id": {id}, "from": {now.Add(-time.Hour).Format(time.RFC3339)}, "to": {now.Format(time.RFC3339Nano)}}
}

func (l *lab) history(h host, ids ...int) {
	var logs struct{ Items []telemetry.Record }
	l.api("GET", "logs?"+window(h.id).Encode(), nil, 200, &logs)
	if len(logs.Items) != len(ids) {
		l.t.Fatalf("history length=%d want %d", len(logs.Items), len(ids))
	}
	for j, id := range ids {
		if logs.Items[j].ID != fmt.Sprintf("%064x", id) {
			l.t.Fatal("wrong record ID")
		}
	}
}
