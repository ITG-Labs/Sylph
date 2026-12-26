package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/ITG-Labs/sylph/pkg/telemetry"
)

func TestCollectorCLI(t *testing.T) {
	if os.Getenv("COLLECTOR_TEST_CLI") == "1" && len(os.Args) > 3 && os.Args[2] == "--" {
		os.Args = append([]string{"collector"}, os.Args[3:]...)
		main()
		os.Exit(0)
	}
	invoke := func(t *testing.T, want int, args ...string) []byte {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), os.Args[0], append([]string{"-test.run=^TestCollectorCLI$", "--"}, args...)...)
		cmd.Env = []string{"COLLECTOR_TEST_CLI=1"}
		out, err := cmd.Output()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != want {
			t.Fatalf("%s: expected exit %d, got %v", args[0], want, err)
		}
		return out
	}
	t.Run("run", func(t *testing.T) {
		out := invoke(t, 1, "run", "-keys", t.TempDir(), "-spool", t.TempDir())
		checkLifecycle(t, out, "ERROR", "fatal")
	})
	t.Run("sample", func(t *testing.T) {
		out := invoke(t, 0, "sample", "-interval", "1ns", "-filesystems", "")
		var batch telemetry.Batch
		if err := json.Unmarshal(out, &batch); err != nil || batch.Stream != "metrics" {
			t.Fatal("expected one sample batch", err, string(out))
		}
	})
	t.Run("adapter", func(t *testing.T) {
		if out := invoke(t, 2, "adapter", "extra"); len(out) != 0 {
			t.Fatal("adapter diagnostic on stdout", string(out))
		}
	})
}

func TestCollectorRunStopped(t *testing.T) {
	var out bytes.Buffer
	if err := runWithLogs(&out, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	checkLifecycle(t, out.Bytes(), "INFO", "stopped")
}

func checkLifecycle(t *testing.T, out []byte, level, message string) {
	t.Helper()
	lines := bytes.Split(out, []byte{'\n'})
	if len(lines) != 3 || len(lines[2]) != 0 {
		t.Fatalf("expected two lifecycle events, got %q", out)
	}
	for i, want := range [][2]string{{"INFO", "starting"}, {level, message}} {
		var row map[string]string
		if err := json.Unmarshal(lines[i], &row); err != nil || len(row) != 4 ||
			row["service"] != "collector" || row["level"] != want[0] || row["msg"] != want[1] {
			t.Fatal("unexpected event", string(lines[i]), err)
		}
		if _, err := time.Parse(time.RFC3339Nano, row["time"]); err != nil {
			t.Fatal(err)
		}
	}
}
