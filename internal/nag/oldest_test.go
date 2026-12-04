package nag

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// oldestPlanner: in acme/catalog, bea, dana and eve are qualified (3 reviews each). bea and dana were each handed 2 units
// earlier today, so each has room for 2 more; eve has been handed nothing.
func oldestPlanner() *Planner {
	now := tuesday2pm
	h := guardHistory("acme/catalog", "alice", "bea", 3, 1)
	h = append(h, guardHistory("acme/catalog", "alice", "dana", 3, 100)...)
	h = append(h, guardHistory("acme/catalog", "alice", "eve", 3, 200)...)
	h = append(h, waitingDemand(12)...)
	p := &Planner{Now: now, Router: NewRouter(now, h), People: people("alice", "bea", "dana", "eve"), Shadow: true,
		RoleDays: map[string][]string{}, Listings: map[string][]string{}}
	for i, l := range []string{"bea", "bea", "dana", "dana"} {
		p.RoleDays[fmt.Sprintf("acme/x#%d|%s|routed", i, l)] = []string{"2026-11-03"}
	}
	return p
}

// oldestBatches: an old L PR by eve (waiting since 10/26: bea and dana are its only candidates, and neither has room
// for 3 units), and a newer S PR by alice from yesterday morning, which would fit in bea's or dana's room.
func oldestBatches() []PlanPR {
	old := oldPRn(50)
	old.Facts.Author, old.Lines = "eve", 900
	since := time.Date(2026, 11, 2, 14, 0, 0, 0, time.UTC)
	young := planPR(60, "y", Facts{Author: "alice", AuthorKind: "human", CreatedAt: since, LastCommitAt: since}, "standard")
	young.Lines = 50
	return []PlanPR{young, old}
}

func entryFor(es []Entry, n int) Entry {
	for _, e := range es {
		if e.Number == n && e.Court == "reviewer" {
			return e
		}
	}
	return Entry{}
}

// No queue-jumping: batches route oldest first, and when an older batch can't be routed today because
// its candidates lack room, those candidates take no newer routed work today. Whoever wasn't a candidate for it
// (eve, its author) is unaffected and takes the newer one.
func TestNoQueueJumping(t *testing.T) {
	p := oldestPlanner()
	es := p.Plan(oldestBatches())
	old, young := entryFor(es, 50), entryFor(es, 60)
	if old.Recipient != "nobody" || old.Suppressed != "no-room" || !strings.HasPrefix(old.Why, "nobody has room today (at today's cap: ") {
		t.Fatalf("old batch: %+v", old)
	}
	if young.Recipient != "eve" || !strings.Contains(young.Why, "skipped, held for older work: ") || !strings.Contains(young.Why, "bea (catalog#50)") ||
		!strings.Contains(young.Why, "dana (catalog#50)") {
		t.Fatalf("new batch went to %s (%q): want eve, with bea and dana held for catalog#50", young.Recipient, young.Why)
	}
	if p.HeldFor["bea"] != "catalog#50" || p.HeldFor["dana"] != "catalog#50" || p.HeldFor["eve"] != "" {
		t.Fatalf("HeldFor %v", p.HeldFor)
	}
	// Their leftover room stays empty: nobody else can take the new one either, so it waits, not the old one.
	p = oldestPlanner()
	p.Away = func(l string) bool { return l == "eve" }
	es = p.Plan(oldestBatches())
	if young := entryFor(es, 60); young.Recipient != "nobody" || young.Why != "nobody has room today (held for older work: bea dana)" &&
		young.Why != "nobody has room today (held for older work: dana bea)" {
		t.Fatalf("new batch with eve away: %+v", young)
	}
	if p.NewToday["bea"] != 2 || p.NewToday["dana"] != 2 {
		t.Fatalf("new today %v: want bea and dana still at 2", p.NewToday)
	}
	// Exempt work is unchanged: bea acked the new one, so it stays with her.
	p = oldestPlanner()
	p.Away = func(l string) bool { return l == "eve" }
	p.Acked = map[string]time.Time{"acme/catalog#60|bea": tuesday2pm.Add(-time.Hour)}
	if young := entryFor(p.Plan(oldestBatches()), 60); young.Recipient != "bea" {
		t.Fatalf("acked by bea: %+v", young)
	}
	// With room for the old batch, everything routes and nobody is held.
	p = oldestPlanner()
	p.RoleDays = map[string][]string{}
	es = p.Plan(oldestBatches())
	if entryFor(es, 50).Recipient == "nobody" || entryFor(es, 60).Recipient == "nobody" || len(p.HeldFor) != 0 {
		t.Fatalf("with room: %s, held %v", recipients(es), p.HeldFor)
	}
}

// The held-back reason gives the dominant cause first, then the others, and says "everyone qualified is over target"
// only when that is the whole reason.
func TestHeldBackReasonIsHonest(t *testing.T) {
	twelve := strings.Fields("a b c d e f g h i j k l")
	for _, c := range []struct {
		capped, waiting, over, missed []string
		code, why                     string
	}{
		{twelve, nil, []string{"chet", "sela"}, nil, "no-room", "nobody has room today (at today's cap: 12; over target: chet, sela)"},
		{nil, nil, []string{"chet", "sela"}, nil, "over-target", "everyone qualified is over target: chet, sela"},
		{[]string{"a"}, nil, []string{"x", "y", "z"}, nil, "over-target", "most qualified are over target (over target: x, y, z; at today's cap: a)"},
		{[]string{"a", "b"}, []string{"c"}, nil, []string{"m"}, "no-room", "nobody has room today (at today's cap: a b; held for older work: c; missed: m)"},
		{nil, nil, nil, []string{"m", "n"}, "everyone-missed", "everyone missed it: m, n"},
		{[]string{"a"}, nil, nil, []string{"m", "n"}, "everyone-missed", "most qualified missed it (missed: m, n; at today's cap: a)"},
		{nil, nil, nil, nil, "no-candidate", "no routable reviewer"},
	} {
		code, why, full := HeldBackReason(c.capped, c.waiting, c.over, c.missed)
		if code != c.code || why != c.why {
			t.Errorf("HeldBackReason(%v, %v, %v, %v) = %s %q, want %s %q", c.capped, c.waiting, c.over, c.missed, code, why, c.code, c.why)
		}
		if len(c.capped) > 3 && !strings.Contains(full, strings.Join(c.capped, " ")) {
			t.Errorf("full reason %q doesn't name everyone", full)
		}
	}
	if h := HeldBackHeadline("nobody has room today (at today's cap: 12)"); h != "nobody has room today" {
		t.Errorf("headline %q", h)
	}
}
