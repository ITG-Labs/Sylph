package acceptance

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"testing"
	"time"
)

func TestMonitorEndToEnd(t *testing.T) {
	l := newLab(t)
	l.startCore()
	l.startBrowserMonitor()
	l.awaitSnapshot()
	l.stop("core")
	l.browser()
}

func TestMonitorFailureMatrix(t *testing.T) {
	l := newLab(t)
	l.startCore()
	l.startMonitor()
	l.awaitSnapshot()
	host := l.enroll("matrix", "")
	l.upload(host, "metrics", 1, 200)
	l.upload(host, "logs", 2, 200)
	l.databaseFailures(host)
	l.partition(host)
}

func TestRestoreTwoHosts(t *testing.T) {
	l := newLab(t)
	l.startMonitor()
	a, b := l.enroll("alpha", ""), l.enroll("beta", "")
	l.upload(a, "logs", 1, 200)
	l.upload(b, "logs", 2, 200)
	l.stop("monitor")
	l.offline("backup", "snapshot")
	l.startMonitor()
	l.api("POST", "hosts/"+a.id+"/revoke", nil, 204, nil)
	l.deny(a)
	l.upload(b, "logs", 3, 200)
	l.stop("monitor")
	l.offline("restore", "snapshot")
	l.startMonitor()
	l.deny(a, b)
	l.card(a, "reenroll_required")
	l.card(b, "reenroll_required")
	fresh := l.enroll("replacement", a.id)
	if fresh.id != a.id || fresh.client.Credential().Generation <= a.client.Credential().Generation {
		t.Fatal("wrong UUID or generation")
	}
	l.upload(fresh, "logs", 4, 200)
	l.stop("monitor")
	l.startMonitor()
	l.deny(a, b)
	l.upload(fresh, "metrics", 5, 200)
	l.card(fresh, "active")
	l.card(b, "reenroll_required")
	l.history(a, 4, 1)
	l.history(b, 3, 2)
	l.once("повторная регистрация Collector: 2")
	t.Log("oldCredentialsAccepted=0 historyPreserved=true deliveredPerChat=1")
}

func TestMonitorUpgrade(t *testing.T) {
	l := newLab(t)
	source := l.legacySource()
	legacy := func(alert string) {
		before := source.Load()
		path := l.dir + "/state.json"
		old, _ := os.Stat(path)
		l.launchMonitor()
		wait(t, "legacy tick", 15*time.Second, func() bool {
			current, err := os.Stat(path)
			if err != nil || old != nil && os.SameFile(old, current) {
				return false
			}
			b, err := os.ReadFile(path)
			return err == nil && source.Load() > before && bytes.Contains(b, []byte(alert))
		})
		l.stop("monitor")
	}
	legacy("upgrade-alert")
	if _, err := os.Stat(l.dir + "/registry"); !os.IsNotExist(err) {
		t.Fatal("legacy created a registry")
	}
	old, err := os.ReadFile(l.dir + "/state.json")
	check(t, err)
	check(t, os.WriteFile(l.dir+"/backup.json", old, 0600))
	l.startMonitor()
	var incidents json.RawMessage
	l.api(http.MethodGet, "incidents", nil, 200, &incidents)
	if !bytes.Contains(incidents, []byte("upgrade-alert")) {
		t.Fatal("missing imported incident")
	}
	l.once("upgrade-alert")
	l.escalate.Store(true)
	l.once("escalated-alert")
	l.stop("monitor")
	l.offline("export-legacy", "state.json")
	data, err := os.ReadFile(l.dir + "/state.json")
	check(t, err)
	if !bytes.Contains(data, []byte("escalated-alert")) || !bytes.Contains(data, []byte(`"sent_level":2`)) {
		t.Fatal("missing delivered escalation")
	}
	legacy("escalated-alert")
	l.once("upgrade-alert")
	l.once("escalated-alert")
	l.legacyChanged.Store(true)
	legacy("legacy-new")
	l.once("Починилось: escalated-alert")
	l.once("legacy-new")
	l.offline("import-legacy", "state.json")
	l.startMonitor()
	l.awaitSnapshot()
	l.api(http.MethodGet, "incidents", nil, 200, &incidents)
	if !bytes.Contains(incidents, []byte("legacy-new")) {
		t.Fatal("missing problem delivered in legacy mode")
	}
	l.once("Починилось: escalated-alert")
	l.once("legacy-new")
	backup, err := os.ReadFile(l.dir + "/backup.json")
	check(t, err)
	if !bytes.Equal(old, backup) {
		t.Fatal("backup changed")
	}
	t.Log("legacy → extended → legacy → extended, one poller, deliveredPerChat=1 per level")
}
