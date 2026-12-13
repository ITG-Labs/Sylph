package store

import (
	"context"
	"testing"
	"time"
)

func TestUserDailyTrafficFillsMissingDays(t *testing.T) {
	s := setupStore(t)
	ctx := context.Background()
	u, _ := userWithKey(t, s)
	other, _ := userWithKey(t, s)
	n := deltaNode(t, s)
	insertDaily(t, s, u.ID, n.ID, 0, 0, 100, 200)
	insertDaily(t, s, u.ID, n.ID, 0, 2, 50, 0)
	insertDaily(t, s, u.ID, n.ID, 0, 40, 999, 999)
	insertDaily(t, s, other.ID, n.ID, 0, 0, 7, 7)

	got, err := s.UserDailyTraffic(ctx, u.ID, 30)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 30 {
		t.Fatalf("days = %d", len(got))
	}
	today := time.Now().In(time.FixedZone("MSK", 3*60*60)).Format("2006-01-02")
	last := got[len(got)-1]
	if last.Day != today || last.Up != 100 || last.Down != 200 {
		t.Fatalf("today = %+v, want %s 100/200", last, today)
	}
	if two := got[len(got)-3]; two.Up != 50 || two.Down != 0 {
		t.Fatalf("two days ago = %+v", two)
	}
	if first := got[0]; first.Up != 0 || first.Down != 0 {
		t.Fatalf("empty day = %+v", first)
	}
	var total int64
	for _, d := range got {
		total += d.Up + d.Down
	}
	if total != 350 {
		t.Fatalf("total = %d, want 350 without the old and foreign rows", total)
	}

	week, err := s.UserDailyTraffic(ctx, u.ID, 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(week) != 7 || week[len(week)-1].Day != today || week[len(week)-3].Up != 50 {
		t.Fatalf("week = %+v", week)
	}
}
