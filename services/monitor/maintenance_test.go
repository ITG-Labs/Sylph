package monitor

import (
	"context"
	"fmt"
	"testing"
	"time"

	"modernc.org/sqlite"
)

func scanHost(i int) string {
	return fmt.Sprintf("00000000-0000-4000-8000-%012d", i)
}

func scanFixture(t *testing.T, n int) (*session, *fakeMessenger, *time.Time) {
	t.Helper()
	e, msg, now := incidentFixture(t)
	e.chats = []int64{11, 22}
	registryExec(t, e.reg, `WITH RECURSIVE fleet(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM fleet WHERE i<?1)
		INSERT INTO hosts(id,name,status,generation)
		SELECT printf('00000000-0000-4000-8000-%012d',i),printf('node-%03d',i),'active',1 FROM fleet`, n)
	registryExec(t, e.reg, `INSERT INTO credentials(serial,host_id,generation,cert_der,expires_at)
		SELECT id,id,1,X'00',? FROM hosts`, now.Add(7*24*time.Hour-3*time.Minute).Unix())
	return &session{api: &API{reg: e.reg}, engine: e}, msg, now
}

func scanHooks(t *testing.T, s *session, commit sqlite.CommitHookFn, update sqlite.PreUpdateHookFn) {
	t.Helper()
	conn, err := s.api.reg.db.Conn(t.Context())
	recoveryOK(t, err)
	defer conn.Close()
	recoveryOK(t, conn.Raw(func(raw any) error {
		hooks := raw.(sqlite.HookRegisterer)
		hooks.RegisterCommitHook(commit)
		hooks.RegisterPreUpdateHook(update)
		return nil
	}))
}

func scanWithBudget(t *testing.T, s *session, commits int) error {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	scanHooks(t, s, func() int32 {
		commits--
		if commits == 0 {
			cancel()
		}
		return 0
	}, nil)
	defer scanHooks(t, s, nil, nil)
	err := s.collectors(ctx)
	if commits != 0 {
		t.Fatalf("remaining collector commits: %d", commits)
	}
	return err
}

func TestCollectorScanResumesAcrossBatches(t *testing.T) {
	s, _, now := scanFixture(t, 81)
	for range 9 {
		scanWithBudget(t, s, 1)
		*now = now.Add(3 * time.Second)
	}
	if got := incidentCount(t, s.engine, "rule='silence' AND closed_at IS NULL"); got != 81 {
		t.Fatalf("nine single-commit scans reached %d/81 overdue hosts", got)
	}
	scanWithBudget(t, s, 1)
	var pairs, total int
	recoveryOK(t, s.api.reg.db.QueryRow(`SELECT count(DISTINCT incident_id || ':' || chat),count(*) FROM outbox`).Scan(&pairs, &total))
	if pairs != 162 || total != pairs || incidentCount(t, s.engine, "1") != 81 {
		t.Fatalf("delivery pairs=%d total=%d", pairs, total)
	}
}

func TestCollectorScanMembership(t *testing.T) {
	s, _, now := scanFixture(t, 41)
	reg := s.api.reg
	registryExec(t, reg, `UPDATE hosts SET status='pending' WHERE id=?`, scanHost(20))
	scanWithBudget(t, s, 2)
	if got := incidentCount(t, s.engine, "closed_at IS NULL"); got != 19 {
		t.Fatalf("two commits reached %d/19 active hosts", got)
	}
	registryExec(t, reg, `DELETE FROM credentials WHERE host_id=?1; DELETE FROM hosts WHERE id=?1`, scanHost(20))
	registryExec(t, reg, `UPDATE hosts SET status='reenroll_required' WHERE id=?`, scanHost(1))
	*now = now.Add(3 * time.Second)
	scanWithBudget(t, s, 2)
	if got := incidentCount(t, s.engine, "closed_at IS NULL AND object<='"+scanHost(40)+"'"); got != 39 {
		t.Fatalf("after deleting the previous boundary reached %d/39", got)
	}
	registryExec(t, reg, `INSERT INTO hosts(id,name,status,generation) VALUES(?,'new','active',1)`, scanHost(0))
	registryExec(t, reg, `INSERT INTO credentials(serial,host_id,generation,cert_der,expires_at)
		VALUES('new',?,1,X'00',?)`, scanHost(0), now.Add(6*24*time.Hour).Unix())
	scanWithBudget(t, s, 1)
	if incidentCount(t, s.engine, "closed_at IS NULL") != 40 || incidentCount(t, s.engine, "reason='disabled'") != 1 {
		t.Fatal("missed last host, new host or disabled host on wraparound")
	}
}

func TestCollectorScanInterruptedBatch(t *testing.T) {
	for _, cause := range []string{"canceled", "offline"} {
		t.Run(cause, func(t *testing.T) {
			s, _, _ := scanFixture(t, 31)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			snapshots := 0
			scanHooks(t, s, nil, func(change sqlite.SQLitePreUpdateData) {
				if change.TableName == "incident_snapshots" {
					snapshots++
					if snapshots == 12 {
						if cause == "offline" {
							s.api.offline.Store(true)
						} else {
							cancel()
						}
					}
				}
			})
			err := s.collectors(ctx)
			scanHooks(t, s, nil, nil)
			if got := incidentCount(t, s.engine, "1"); got != 10 || err == nil {
				t.Fatalf("interrupted in second batch: committed=%d, want 10; err=%v", got, err)
			}
			s.api.offline.Store(false)
			scanWithBudget(t, s, 1)
			if got := incidentCount(t, s.engine, "object<='"+scanHost(20)+"'"); got != 20 {
				t.Fatalf("resumed past uncommitted hosts: %d/20", got)
			}
		})
	}
}

func TestCollectorScanRepeatedInterruptions(t *testing.T) {
	for _, tc := range []struct {
		name                             string
		hosts, poison, interrupt, passes int
	}{
		{"interrupted-retry", 10, 9, 12, 13},
		{"short-budget", 10, 0, 4, 13},
		{"short-budget-with-fault", 24, 9, 5, 27},
		{"later-batch", 24, 19, 12, 27},
		{"single-host-budget", 10, 0, 2, 13},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, now := scanFixture(t, tc.hosts)
			reg := s.api.reg
			want := tc.hosts
			source := "collector:" + scanHost(tc.poison)
			if tc.poison != 0 {
				registryExec(t, reg, `INSERT INTO incident_snapshots VALUES(?,1,1,0,X'00')`, source)
				want--
			}
			for range tc.passes {
				ctx, cancel := context.WithCancel(t.Context())
				writes := 0
				scanHooks(t, s, nil, func(change sqlite.SQLitePreUpdateData) {
					if change.TableName == "incident_snapshots" {
						writes++
						if writes == tc.interrupt {
							cancel()
						}
					}
				})
				err := s.collectors(ctx)
				cancel()
				scanHooks(t, s, nil, nil)
				if err == nil && (tc.poison != 0 || writes >= tc.interrupt) {
					t.Fatal("lost interruption or host error")
				}
				*now = now.Add(3 * time.Second)
			}
			if got := incidentCount(t, s.engine, "rule='silence' AND closed_at IS NULL"); got != want {
				t.Fatalf("after %d passes interrupted at write %d reached %d/%d healthy hosts", tc.passes, tc.interrupt, got, want)
			}
			if tc.poison != 0 {
				if incidentCount(t, s.engine, "source='"+source+"'") != 0 {
					t.Fatal("committed a partial decision for the poisoned host")
				}
				registryExec(t, reg, `DELETE FROM incident_snapshots WHERE source=?`, source)
			}
			for pass := range 2 {
				commits := 0
				scanHooks(t, s, func() int32 {
					commits++
					return 0
				}, nil)
				err := s.collectors(t.Context())
				scanHooks(t, s, nil, nil)
				recoveryOK(t, err)
				if commits > (tc.hosts+9)/10+1-pass {
					t.Fatalf("unrestricted pass %d took %d commits for %d hosts", pass+1, commits, tc.hosts)
				}
				var checked, pairs, total int
				recoveryOK(t, reg.db.QueryRow(`SELECT (SELECT count(*) FROM incident_snapshots WHERE at=?),
					count(DISTINCT incident_id || ':' || chat),count(*) FROM outbox`, now.UnixNano()).Scan(&checked, &pairs, &total))
				if checked != tc.hosts || pairs != 2*tc.hosts || total != pairs {
					t.Fatalf("checked=%d delivery pairs=%d total=%d", checked, pairs, total)
				}
				*now = now.Add(3 * time.Second)
			}
		})
	}
}

func TestCollectorScanIsolatesFaults(t *testing.T) {
	for _, fault := range []string{"snapshot", "FAIL", "ROLLBACK"} {
		t.Run(fault, func(t *testing.T) {
			s, msg, now := scanFixture(t, 10)
			reg := s.api.reg
			source := "collector:" + scanHost(2)
			if fault == "snapshot" {
				registryExec(t, reg, `INSERT INTO incident_snapshots VALUES(?,1,1,0,X'00')`, source)
			} else {
				registryExec(t, reg, `CREATE TEMP TRIGGER fail_second BEFORE INSERT ON outbox
					WHEN NEW.chat=22 AND (SELECT source FROM incidents WHERE id=NEW.incident_id)='`+source+`'
					BEGIN SELECT RAISE(`+fault+`,'second chat'); END`)
			}
			for range 12 {
				if err := scanWithBudget(t, s, 1); err == nil {
					t.Fatal("collector error hidden")
				}
				*now = now.Add(3 * time.Second)
			}
			if got := incidentCount(t, s.engine, "rule='silence' AND closed_at IS NULL"); got != 9 {
				t.Fatalf("under %s fault reached %d/9 healthy hosts", fault, got)
			}
			var partial, queued int
			recoveryOK(t, reg.db.QueryRow(`SELECT (SELECT count(*) FROM incidents WHERE source=?1)
				+ (SELECT count(*) FROM incident_snapshots WHERE source=?1 AND at<>1),
				(SELECT count(*) FROM outbox)`, source).Scan(&partial, &queued))
			if partial != 0 || queued != 18 {
				t.Fatalf("partial host changes=%d, queued=%d", partial, queued)
			}
			deliver := func(want int) {
				t.Helper()
				recoveryOK(t, s.engine.Deliver(t.Context()))
				counts := map[int64]int{}
				for _, m := range msg.take() {
					counts[m.chat]++
				}
				if counts[11] != want || counts[22] != want {
					t.Fatalf("deliveries=%v, want %d per chat", counts, want)
				}
			}
			deliver(9)
			if fault == "snapshot" {
				registryExec(t, reg, `DELETE FROM incident_snapshots WHERE source=?`, source)
			} else {
				registryExec(t, reg, `DROP TRIGGER fail_second`)
			}
			recoveryOK(t, scanWithBudget(t, s, 1))
			deliver(1)
			*now = now.Add(3 * time.Second)
			recoveryOK(t, scanWithBudget(t, s, 1))
			deliver(0)
		})
	}
}
