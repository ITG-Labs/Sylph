package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/ITG-Labs/sylph/pkg/logging"
	"github.com/ITG-Labs/sylph/pkg/telemetry"
	"github.com/ITG-Labs/sylph/services/collector"
)

func main() {
	var err error
	switch {
	case len(os.Args) >= 2 && os.Args[1] == "sample":
		err = sample(os.Args[2:])
	case len(os.Args) >= 2 && os.Args[1] == "run":
		err = run(os.Args[2:])
	case len(os.Args) == 2 && os.Args[1] == "adapter":
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		a := collector.Adapter{EngineSocket: "/var/run/docker.sock", ManifestPath: "/etc/sylph/installed.json"}
		err = a.Serve(ctx, "/run/sylph/adapter.sock")
		stop()
	default:
		fmt.Fprintln(os.Stderr, "usage: collector adapter | run [-keys dir] [-spool dir] [-interfaces eth0,eth1] [-filesystems root,data] | sample [-interfaces eth0,eth1] [-filesystems root,data] [-interval 10s]")
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	flags := flag.NewFlagSet("run", flag.ExitOnError)
	keys := flags.String("keys", "/var/lib/sylph/keys", "private enrollment directory")
	spool := flags.String("spool", "/var/lib/sylph/spool", "private queue directory")
	interfaces := flags.String("interfaces", "", "comma-separated host interfaces")
	filesystems := flags.String("filesystems", "root", "comma-separated filesystem aliases")
	if err := flags.Parse(args); err != nil {
		return err
	}
	return runWithLogs(os.Stdout, func() error {
		if flags.NArg() != 0 {
			return fmt.Errorf("run accepts no positional arguments")
		}
		return collect(*keys, *spool, names(*interfaces), names(*filesystems))
	})
}

func runWithLogs(out io.Writer, fn func() error) error {
	logger := logging.NewWithWriter("collector", "info", out)
	logger.Info("starting")
	if err := fn(); err != nil {
		logger.Error("fatal")
		return err
	}
	logger.Info("stopped")
	return nil
}

func collect(keys, spool string, interfaces, filesystems []string) error {
	client, err := telemetry.LoadClient(keys)
	if err != nil {
		return err
	}
	c := client.Credential()
	q, err := collector.OpenSpool(spool, c.HostID, c.Generation)
	if err != nil {
		return err
	}
	defer q.Close()
	sender := collector.Sender{
		Client: client, Spool: q, ManifestPath: "/etc/sylph/installed.json",
		Docker: &collector.DockerSource{Socket: "/run/sylph/adapter.sock"},
		Sampler: &collector.Sampler{
			Proc: os.DirFS("/host/proc"), Sys: os.DirFS("/host/sys"),
			Interfaces: interfaces, Filesystems: filesystems, Disk: diskUsage,
		},
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return sender.Run(ctx)
}

func sample(args []string) error {
	flags := flag.NewFlagSet("sample", flag.ExitOnError)
	interfaces := flags.String("interfaces", "", "comma-separated host interfaces")
	filesystems := flags.String("filesystems", "root", "comma-separated filesystem aliases")
	interval := flags.Duration("interval", 10*time.Second, "time between readings")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *interval <= 0 {
		return fmt.Errorf("sample requires a positive interval and no positional arguments")
	}
	s := collector.Sampler{
		Proc: os.DirFS("/host/proc"), Sys: os.DirFS("/host/sys"),
		Interfaces: names(*interfaces), Filesystems: names(*filesystems), Disk: diskUsage,
	}
	s.Read(time.Now())
	time.Sleep(*interval)
	now := time.Now()
	samples, events := s.Read(now)
	b := telemetry.Batch{
		Version: 1, Generation: 1, Seq: 1, ID: rand.Text(), Stream: "metrics",
		At: now.UTC(), Samples: samples, Events: events,
	}
	if err := telemetry.Validate(b, now); err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(b)
}

func names(list string) []string {
	if list == "" {
		return nil
	}
	return strings.Split(list, ",")
}

func diskUsage(device string) (collector.DiskUsage, error) {
	path := "/host/fs/" + device
	mounts, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return collector.DiskUsage{}, err
	}
	for line := range strings.SplitSeq(string(mounts), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 6 || fields[4] != path || !slices.Contains(strings.Split(fields[5], ","), "ro") {
			continue
		}
		var stat syscall.Statfs_t
		if err := syscall.Statfs(path, &stat); err != nil {
			return collector.DiskUsage{}, err
		}
		if stat.Bsize <= 0 || stat.Blocks > math.MaxUint64/uint64(stat.Bsize) || stat.Bfree > stat.Blocks || stat.Bavail > stat.Bfree {
			return collector.DiskUsage{}, fmt.Errorf("invalid filesystem counters")
		}
		size := uint64(stat.Bsize)
		return collector.DiskUsage{Total: stat.Blocks * size, Free: stat.Bfree * size, Available: stat.Bavail * size}, nil
	}
	return collector.DiskUsage{}, os.ErrNotExist
}
