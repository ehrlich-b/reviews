package nag

import (
	"testing"
	"time"
)

// Slots, from the login hash: bob 13:14, alice 13:59, carol 13:02, all local.
func TestSendAt(t *testing.T) {
	ny, la := loadLocation(DefaultTZ), loadLocation("America/Los_Angeles")
	at := func(day, h, m int, loc *time.Location) time.Time { return time.Date(2026, 11, day, h, m, 0, 0, loc) }
	p := &Planner{People: map[string]Person{"bob": {TZ: DefaultTZ}, "alice": {TZ: DefaultTZ}, "carol": {TZ: "America/Los_Angeles"}}}
	for _, c := range []struct {
		name, who string
		now, due  time.Time
		want      time.Time
	}{
		{"due, before today's slot", "bob", at(5, 11, 0, ny), at(4, 10, 0, ny), at(5, 13, 14, ny)},
		{"due, after today's slot", "bob", at(5, 16, 30, ny), at(4, 10, 0, ny), at(5, 13, 14, ny)},
		{"due long ago", "bob", at(5, 11, 0, ny), at(1, 10, 0, ny), at(5, 13, 14, ny)},
		{"no threshold: due now", "bob", at(5, 11, 0, ny), time.Time{}, at(5, 13, 14, ny)},
		{"comes due overnight", "bob", at(5, 16, 30, ny), at(6, 9, 30, ny), at(6, 13, 14, ny)},
		{"comes due over the weekend", "bob", at(6, 16, 30, ny), at(9, 10, 0, ny), at(9, 13, 14, ny)},
		{"comes due in the middle of the slot", "bob", at(5, 11, 0, ny), at(5, 13, 20, ny), at(5, 13, 20, ny)},
		{"comes due as the slot ends", "bob", at(5, 11, 0, ny), at(5, 13, 44, ny), at(6, 13, 14, ny)},
		{"due Friday evening lands on Monday", "bob", at(6, 12, 0, ny), at(6, 16, 50, ny), at(9, 13, 14, ny)},
		{"due on Saturday lands on Monday", "bob", at(7, 12, 0, ny), at(4, 10, 0, ny), at(9, 13, 14, ny)},
		{"a High-only recipient gets the same window", "alice", at(5, 9, 0, ny), at(4, 10, 0, ny), at(5, 13, 59, ny)},
		{"another zone", "carol", at(5, 12, 0, ny), at(4, 10, 0, ny), at(5, 16, 2, ny)},
		{"another zone, its own today", "carol", at(6, 0, 30, ny), at(4, 10, 0, la), at(5, 16, 2, ny)},
	} {
		t.Run(c.name, func(t *testing.T) {
			p.Now = c.now
			got := p.SendAt(Entry{Recipient: c.who, Due: c.due})
			if !got.Equal(c.want) {
				t.Fatalf("SendAt = %s, want %s", got.In(ny), c.want.In(ny))
			}
		})
	}
}

// InSlot and SendAt are one rule: a tick inside the slot SendAt names is in the slot, and one outside isn't.
func TestInSlotMatchesSendAt(t *testing.T) {
	ny := loadLocation(DefaultTZ)
	for _, who := range []string{"alice", "bob", "carol"} {
		s := NextSlot(time.Date(2026, 11, 5, 0, 0, 0, 0, ny), who)
		for m := -5; m <= 35; m += 5 {
			now := s.Add(time.Duration(m) * time.Minute)
			if in := m >= 0 && m < 30; InSlot(now, who) != in {
				t.Fatalf("%s: InSlot(%s) = %v", who, now, !in)
			}
		}
	}
}

func TestAddWorkingHoursInvertsWorkingHours(t *testing.T) {
	ny := loadLocation(DefaultTZ)
	for _, from := range []time.Time{
		time.Date(2026, 11, 5, 10, 15, 0, 0, ny), time.Date(2026, 11, 6, 16, 0, 0, 0, ny),
		time.Date(2026, 11, 7, 12, 0, 0, 0, ny), time.Date(2026, 11, 5, 20, 0, 0, 0, ny),
	} {
		for _, h := range []float64{0.5, 4, 8, 16, 37.5} {
			due := AddWorkingHours(from, h, ny)
			if got := WorkingHours(from, due, ny); got < h-1e-9 || got > h+1e-9 {
				t.Fatalf("WorkingHours(%s, AddWorkingHours(+%v) = %s) = %v", from, h, due, got)
			}
		}
	}
	if got := AddWorkingHours(time.Date(2026, 11, 6, 16, 0, 0, 0, ny), 4, ny); !got.Equal(time.Date(2026, 11, 9, 12, 0, 0, 0, ny)) {
		t.Fatalf("Friday 16:00 + 4h = %s, want Monday 12:00", got)
	}
}

// The Planner fills Due: since plus the threshold in working hours, in the recipient's zone.
func TestPlanFillsDue(t *testing.T) {
	ny := loadLocation(DefaultTZ)
	now := time.Date(2026, 11, 5, 15, 0, 0, 0, ny)
	since := time.Date(2026, 11, 4, 15, 0, 0, 0, ny)
	p := &Planner{Now: now, People: people("a", "r"), Shadow: true}
	es := p.Plan([]PlanPR{{Repo: "o/a", Number: 1, Facts: Facts{Author: "a", AuthorKind: "human", CreatedAt: since, Requested: []string{"r"}}}})
	if len(es) != 1 || es[0].Recipient != "r" {
		t.Fatalf("plan = %+v", es)
	}
	if want := time.Date(2026, 11, 5, 15, 0, 0, 0, ny); !es[0].Due.Equal(want) || es[0].Ask != "review: review requested" {
		t.Fatalf("due %s ask %q, want %s", es[0].Due, es[0].Ask, want)
	}
}

// Struck people leave the pool before its size, the even share and the targets are computed.
func TestStrikeLeavesThePool(t *testing.T) {
	now := time.Date(2026, 11, 5, 15, 0, 0, 0, time.UTC)
	var hist []HistoryPR
	for i := 0; i < 12; i++ {
		hist = append(hist, HistoryPR{Repo: "o/a", Number: i, Author: "x", MergedAt: now.Add(-time.Duration(i+1) * 24 * time.Hour),
			Reviewers: map[string]time.Time{[]string{"p", "q", "s"}[i%3]: now.Add(-time.Duration(i+1) * 24 * time.Hour)}})
	}
	r := NewRouter(now, hist)
	if len(r.Pool()) != 3 || r.Even() != 4 {
		t.Fatalf("pool %v even %v", r.Pool(), r.Even())
	}
	r.Strike(func(l string) bool { return l == "s" })
	if len(r.Pool()) != 2 || r.Even() != 6 || r.Target("p") != 6 {
		t.Fatalf("after strike: pool %v even %v target %v", r.Pool(), r.Even(), r.Target("p"))
	}
	for _, c := range r.Rank("o/a", "x", nil, "standard", nil, nil) {
		if c.Login == "s" {
			t.Fatal("struck person ranked")
		}
	}
}
