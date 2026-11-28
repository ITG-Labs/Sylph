package store

import (
	"context"
	"errors"
	"testing"

	"github.com/ITG-Labs/sylph/services/core/internal/model"
)

func TestLocationGroups(t *testing.T) {
	s := setupStore(t)
	ctx := context.Background()
	g, err := s.CreateLocationGroup(ctx, "premium")
	if err != nil {
		t.Fatal(err)
	}
	if g.Name != "premium" || g.ID == 0 {
		t.Fatalf("group = %+v", g)
	}
	list, err := s.ListLocationGroups(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[1].ID != g.ID {
		t.Fatalf("list = %+v", list)
	}
}

func TestPlans(t *testing.T) {
	s := setupStore(t)
	ctx := context.Background()
	limit := int64(100 * 1024 * 1024 * 1024)
	devices := 3
	p := &model.Plan{Name: "month", PriceRub: 200, PeriodDays: 30, DeviceLimit: &devices, HWIDRequired: true, LocationGroupID: sharedGroup(t, s),
		Pools: []model.PlanPool{{Name: "Основной", TrafficLimitBytes: &limit}}}
	if err := s.CreatePlan(ctx, p); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetPlan(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "month" || len(got.Pools) != 1 || *got.Pools[0].TrafficLimitBytes != limit || *got.DeviceLimit != 3 {
		t.Fatalf("got %+v", got)
	}
}

func TestNodesUpsertAndHeartbeat(t *testing.T) {
	s := setupStore(t)
	ctx := context.Background()
	n := &model.Node{CertCN: "node-1", Name: "Frankfurt-1", Address: "fra1.example.com"}
	if err := s.UpsertNode(ctx, n); err != nil {
		t.Fatal(err)
	}
	n2 := &model.Node{CertCN: "node-1", Name: "Frankfurt-1-re", Address: "fra1b.example.com"}
	if err := s.UpsertNode(ctx, n2); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetNodeByCN(ctx, "node-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "Frankfurt-1-re" || got.ID != n.ID || got.Address != "fra1b.example.com" {
		t.Fatalf("got %+v", got)
	}
	xrayUp, users := int64(7200), 412
	hb := model.NodeHeartbeat{AgentVersion: "0.1.0", XrayVersion: "25.1.1", AgentUptimeSec: 60, XrayUptimeSec: &xrayUp, ActiveUsers: &users}
	if err := s.TouchNodeHeartbeat(ctx, got.ID, hb); err != nil {
		t.Fatal(err)
	}
	got, _ = s.GetNodeByCN(ctx, "node-1")
	if got.LastHeartbeat == nil || got.AgentVersion == nil || *got.AgentVersion != "0.1.0" ||
		got.XrayVersion == nil || *got.XrayVersion != "25.1.1" ||
		got.AgentUptimeSec == nil || *got.AgentUptimeSec != 60 ||
		got.XrayUptimeSec == nil || *got.XrayUptimeSec != 7200 ||
		got.ActiveUsers == nil || *got.ActiveUsers != 412 {
		t.Fatalf("heartbeat not saved: %+v", got)
	}
	_, err = s.GetNodeByCN(ctx, "missing")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
}

func TestHeartbeatUnknownsBecomeNull(t *testing.T) {
	s := setupStore(t)
	ctx := context.Background()
	n := &model.Node{CertCN: "node-1", Name: "n1"}
	if err := s.UpsertNode(ctx, n); err != nil {
		t.Fatal(err)
	}
	xrayUp, users := int64(10), 3
	if err := s.TouchNodeHeartbeat(ctx, n.ID, model.NodeHeartbeat{AgentVersion: "v1", XrayVersion: "25.1.1", XrayUptimeSec: &xrayUp, ActiveUsers: &users}); err != nil {
		t.Fatal(err)
	}
	if err := s.TouchNodeHeartbeat(ctx, n.ID, model.NodeHeartbeat{AgentVersion: "v1", AgentUptimeSec: 5}); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetNodeByCN(ctx, "node-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.ActiveUsers != nil || got.XrayUptimeSec != nil || got.XrayVersion != nil {
		t.Fatalf("unknown values must be NULL, not stale or zero: users=%v uptime=%v xray=%v", got.ActiveUsers, got.XrayUptimeSec, got.XrayVersion)
	}
}

func TestTouchNodeSyncKeepsVersion(t *testing.T) {
	s := setupStore(t)
	ctx := context.Background()
	n := &model.Node{CertCN: "node-1", Name: "n1"}
	if err := s.UpsertNode(ctx, n); err != nil {
		t.Fatal(err)
	}
	mkUser(t, s)
	before, err := s.GetNodeByCN(ctx, "node-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.TouchNodeSync(ctx, n.ID, AgentCaps{PerInbound: true}); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetNodeByCN(ctx, "node-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.LastSyncAt == nil {
		t.Fatal("last_sync_at not set")
	}
	if got.UsersVersion != before.UsersVersion {
		t.Fatalf("sync mark bumped version %d -> %d", before.UsersVersion, got.UsersVersion)
	}
}

func TestPlansOnSale(t *testing.T) {
	s := setupStore(t)
	ctx := context.Background()
	keep := mkPlan(t, s)
	hide := mkPlan(t, s)
	if !keep.OnSale || !hide.OnSale {
		t.Fatalf("new plans must be on sale: %+v %+v", keep, hide)
	}
	hide.OnSale = false
	if err := s.UpdatePlan(ctx, hide); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetPlan(ctx, hide.ID)
	if err != nil || got.OnSale {
		t.Fatalf("hidden plan = %+v, %v", got, err)
	}
	list, err := s.ListPlansOnSale(ctx)
	if err != nil || len(list) != 1 || list[0].ID != keep.ID {
		t.Fatalf("on sale = %+v, %v", list, err)
	}
	all, err := s.ListPlans(ctx)
	if err != nil || len(all) != 2 {
		t.Fatalf("all plans = %+v, %v", all, err)
	}
}

func TestFreePlansAreNotOnSale(t *testing.T) {
	s := setupStore(t)
	ctx := context.Background()
	paid := mkPlan(t, s)
	free := &model.Plan{Name: "trial", PriceRub: 0, PeriodDays: 3, LocationGroupID: sharedGroup(t, s)}
	if err := s.CreatePlan(ctx, free); err != nil {
		t.Fatal(err)
	}
	list, err := s.ListPlansOnSale(ctx)
	if err != nil || len(list) != 1 || list[0].ID != paid.ID {
		t.Fatalf("on sale = %+v, %v", list, err)
	}
}

func TestPlanAccessAxesRoundTrip(t *testing.T) {
	s := setupStore(t)
	ctx := context.Background()
	devices := 2
	p := &model.Plan{Name: "trial", PriceRub: 0, PeriodDays: 3, DeviceLimit: &devices, HWIDRequired: true, Trial: true, Visibility: "private", LocationGroupID: sharedGroup(t, s)}
	if err := s.CreatePlan(ctx, p); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetPlan(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.HWIDRequired || !got.Trial || got.Visibility != "private" || !got.OnSale {
		t.Fatalf("got %+v", got)
	}
	got.DeviceLimit, got.HWIDRequired, got.Trial, got.Visibility = nil, false, false, "public"
	if err := s.UpdatePlan(ctx, got); err != nil {
		t.Fatal(err)
	}
	again, err := s.GetPlan(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if again.HWIDRequired || again.Trial || again.Visibility != "public" {
		t.Fatalf("after update %+v", again)
	}
	plain := &model.Plan{Name: "plain", PriceRub: 100, PeriodDays: 30, LocationGroupID: sharedGroup(t, s)}
	if err := s.CreatePlan(ctx, plain); err != nil {
		t.Fatal(err)
	}
	if plain.Visibility != "public" {
		t.Fatalf("default visibility %q", plain.Visibility)
	}
}

func TestSecondTrialOnSaleIsConflict(t *testing.T) {
	s := setupStore(t)
	ctx := context.Background()
	if err := s.CreatePlan(ctx, &model.Plan{Name: "t1", PeriodDays: 3, Trial: true, LocationGroupID: sharedGroup(t, s)}); err != nil {
		t.Fatal(err)
	}
	err := s.CreatePlan(ctx, &model.Plan{Name: "t2", PeriodDays: 3, Trial: true, LocationGroupID: sharedGroup(t, s)})
	if !errors.Is(err, ErrTrialOnSale) {
		t.Fatalf("second trial: %v", err)
	}
	other := &model.Plan{Name: "paid", PriceRub: 10, PeriodDays: 3, LocationGroupID: sharedGroup(t, s)}
	if err := s.CreatePlan(ctx, other); err != nil {
		t.Fatal(err)
	}
	err = s.CreatePlan(ctx, &model.Plan{Name: "paid", PriceRub: 10, PeriodDays: 3, LocationGroupID: sharedGroup(t, s)})
	if !errors.Is(err, ErrConflict) || errors.Is(err, ErrTrialOnSale) {
		t.Fatalf("duplicate name: %v", err)
	}
}
