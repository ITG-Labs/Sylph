package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ITG-Labs/sylph/services/monitor"
)

type delivered struct{ monitor.Messenger }

func (delivered) Send(context.Context, int64, string) error { return nil }

func TestExportLegacyOffline(t *testing.T) {
	root := t.TempDir()
	dir, path := filepath.Join(root, "registry"), filepath.Join(root, "state.json")
	if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(root, "monitor")
	if err := exec.Command("go", "build", "-o", bin, ".").Run(); err != nil {
		t.Fatal(err)
	}
	export := func(dest string) error {
		return exec.Command(bin, "export-legacy", "-dir", dir, dest).Run()
	}
	if export(path) == nil {
		t.Fatal("missing registry")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("created registry")
	}
	reg, err := monitor.OpenRegistry(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if export(path) == nil {
		t.Fatal("contended registry")
	}
	e := monitor.NewEngine(reg, delivered{}, monitor.Config{ChatIDs: []int64{1}})
	problems := []monitor.Problem{{Key: "node:7", Category: "node", Text: "node"}}
	now := time.Now()
	for _, level := range []int{1, 2} {
		problems[0].Level = level
		now = now.Add(time.Second)
		if err := e.Observe(t.Context(), monitor.Snapshot{Source: "core", At: now, Complete: true, Problems: problems}); err != nil {
			t.Fatal(err)
		}
		if err := e.Deliver(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if err := reg.Close(); err != nil {
		t.Fatal(err)
	}
	if export(filepath.Join(dir, "bad")) == nil {
		t.Fatal("wrote inside registry")
	}
	if data, _ := os.ReadFile(path); string(data) != "original" {
		t.Fatal("modified original on failure")
	}
	other := filepath.Join(root, "other")
	if err := os.WriteFile(other, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, path+".tmp"); err != nil {
		t.Fatal(err)
	}
	if err := export(path); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(other); string(data) != "keep" {
		t.Fatal("followed temp symlink")
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("insecure output")
	}
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), "node:7") {
		t.Fatal("lost open incident")
	}
	legacy := monitor.NewTracker()
	if err := json.Unmarshal(data, legacy); err != nil {
		t.Fatal(err)
	}
	if alerts := legacy.Step(now.Add(time.Minute), problems); len(alerts) != 0 {
		t.Fatal("downgrade repeated delivered escalation")
	}
}
