package nag

import (
	"testing"
	"time"
)

// The miss definitions: acted = an approval or "changes requested" before their next
// digest (a comment review is acting too); missed = neither, and the day is over; resolved = merged, closed or
// approved by someone else first (neither); acked = "I'll review this" in force, not a miss; pending = today's. A
// group is one routing, and there is no separate re-review count.
func TestMissDefinitions(t *testing.T) {
	ny := Location("")
	day := func(d, h int) time.Time { return time.Date(2026, 11, d, h, 0, 0, 0, ny) }
	now := day(6, 12) // Friday noon
	rows := []DigestRow{
		// bob: Mon #1, he left a comment review Tue: acted (a comment review is a review).
		{Login: "bob", PR: "o/a#1", Day: "2026-11-02", Role: "routed", Mode: "shadow", At: day(2, 14)},
		// bob: Mon #2, nobody did anything: missed.
		{Login: "bob", PR: "o/a#2", Day: "2026-11-02", Role: "routed", Mode: "shadow", At: day(2, 14)},
		// bob: Mon #3, carol reviewed it Tue first: resolved, not a miss.
		{Login: "bob", PR: "o/a#3", Day: "2026-11-02", Role: "routed", Mode: "shadow", At: day(2, 14)},
		// bob: Mon #4 merged Mon evening: resolved.
		{Login: "bob", PR: "o/a#4", Day: "2026-11-02", Role: "backup", Mode: "shadow", At: day(2, 14)},
		// bob: Wed his next digest; #5 back after changes he requested, approved Thu: acted, counted like any other.
		{Login: "bob", PR: "o/a#5", Day: "2026-11-04", Role: "changes-addressed", Mode: "shadow", At: day(4, 14)},
		// bob: Mon #11, he acked it, then left a comment review Tue: acted.
		{Login: "bob", PR: "o/a#11", Day: "2026-11-02", Role: "routed", Mode: "shadow", At: day(2, 14)},
		// bob: Wed group #6+#7, he reviewed #7 only: the group is one routing, acted.
		{Login: "bob", PR: "o/b#6", Day: "2026-11-04", Role: "routed", Mode: "shadow", At: day(4, 14)},
		{Login: "bob", PR: "o/b#7", Day: "2026-11-04", Role: "routed", Mode: "shadow", At: day(4, 14)},
		// bob: Fri #8, today: pending.
		{Login: "bob", PR: "o/a#8", Day: "2026-11-06", Role: "routed", Mode: "live", At: day(6, 10)},
		// carol: Mon #9, she reviewed it only after her next digest (Thu): missed.
		{Login: "carol", PR: "o/a#9", Day: "2026-11-02", Role: "routed", Mode: "shadow", At: day(2, 15)},
		{Login: "carol", PR: "o/a#10", Day: "2026-11-05", Role: "routed", Mode: "shadow", At: day(5, 15)},
	}
	fate := map[string]PRFate{
		"o/a#1":  {Author: "al", Reviews: []Review{rv("bob", "COMMENTED", day(3, 11))}},
		"o/a#3":  {Author: "al", Reviews: []Review{rv("carol", "APPROVED", day(3, 9)), rv("bob", "APPROVED", day(3, 15))}},
		"o/a#4":  {Author: "al", ClosedAt: day(2, 19)},
		"o/a#5":  {Author: "al", Reviews: []Review{rv("bob", "APPROVED", day(5, 10))}},
		"o/a#11": {Author: "al", Acked: map[string]time.Time{"bob": day(2, 16)}, Reviews: []Review{rv("bob", "COMMENTED", day(3, 9))}},
		"o/b#7":  {Author: "al", Reviews: []Review{rv("bob", "APPROVED", day(4, 16))}},
		"o/a#9":  {Author: "al", Reviews: []Review{rv("al", "COMMENTED", day(3, 9)), rv("carol", "APPROVED", day(5, 16))}},
		"o/a#10": {Author: "al"},
	}
	group := func(pr string) string {
		if pr == "o/b#6" || pr == "o/b#7" {
			return "ABC-1"
		}
		return pr
	}
	rs := Routings(rows, fate, group, now, func(string) *time.Location { return ny })
	got := map[string]string{}
	for _, r := range rs {
		got[r.Login+" "+r.Group] = r.Outcome
	}
	want := map[string]string{"bob o/a#1": Acted, "bob o/a#11": Acted, "bob o/a#2": Missed, "bob o/a#3": Resolved, "bob o/a#4": Resolved,
		"bob o/a#5": Acted, "bob ABC-1": Acted, "bob o/a#8": Pending, "carol o/a#9": Missed, "carol o/a#10": Missed}
	if len(got) != len(want) {
		t.Fatalf("routings %v", got)
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%s: %s, want %s", k, got[k], w)
		}
	}
	st := MissStats(rs, "2026-11-01")
	b := st["bob"]
	if b.Routed != 8 || b.Acted != 4 || b.Missed != 1 || b.Resolved != 2 || b.Acked != 0 || !b.Shadow {
		t.Fatalf("bob %+v", *b)
	}
	if b.MissRate != 0.2 { // 1 missed of 5 decided (acted or missed): resolved, acked and pending don't count
		t.Fatalf("bob miss rate %v", b.MissRate)
	}
	// Acted after 5 (#1), 3 (#11), 4 (#5) and 2 (ABC-1) working hours: median 3.5.
	if b.MedianHours != 3.5 {
		t.Fatalf("bob median %v", b.MedianHours)
	}
	if c := st["carol"]; c.Missed != 2 || c.MissRate != 1 || c.MedianHours != -1 {
		t.Fatalf("carol %+v", *c)
	}
	if w := MissStats(rs, "2026-11-04")["bob"]; w.Routed != 3 {
		t.Fatalf("window from Wed: %+v", *w)
	}
}
