package nag

import (
	"strings"
	"testing"
	"time"
)

// agora#42 was a draft from 11/8 until its ready_for_review event at 11/17 16:55:25Z; an 18:59Z DM that day must
// not tell its author it has been open more than 7 days. Open too long counts from ready: it gets no line until
// 11/24 16:55:25Z.
func TestOpenTooLongCountsFromReadyNotCreated(t *testing.T) {
	created := time.Date(2026, 11, 8, 14, 55, 13, 0, time.UTC)
	ready := time.Date(2026, 11, 17, 16, 55, 25, 0, time.UTC)
	pr := PlanPR{Repo: "acme/agora", Number: 42, Title: "[No ticket] Fix a typo in the README",
		URL:   "https://github.com/acme/agora/pull/42",
		Facts: Facts{Author: "scout-dev", AuthorKind: "human", CreatedAt: created, ReadyAt: ready, LastCommitAt: ready.Add(-time.Hour)}}
	author := func(now time.Time) (Entry, bool) {
		p := &Planner{Now: now, People: people("scout-dev", "bob"), OpenDays: 7, Cadence: Daily}
		for _, e := range p.Plan([]PlanPR{pr}) {
			if e.Court == "author" {
				return e, true
			}
		}
		return Entry{}, false
	}
	dm := time.Date(2026, 11, 17, 18, 59, 0, 0, time.UTC) // the author's DM that day
	if e, ok := author(dm); ok {
		t.Fatalf("11/17 18:59Z: agora#42 got an open-too-long line %q, ready for under a day", e.Says)
	}
	due := ready.Add(7 * 24 * time.Hour)
	if e, ok := author(due.Add(-time.Second)); ok {
		t.Fatalf("a second before 7 days ready: line %q", e.Says)
	}
	e, ok := author(due.Add(time.Minute))
	if !ok {
		t.Fatal("7 days after ready: no open-too-long line")
	}
	if !e.Due.Equal(due) || !e.Since.Equal(ready) || e.Says != "open 7 days" {
		t.Fatalf("due %v since %v says %q; want due %v, since the ready event, open 7 days", e.Due, e.Since, e.Says, due)
	}

	// The reviewer side shows the same age: "(open 2.0 hours)" counts from ready, not 9 days.
	p := &Planner{Now: dm, People: people("scout-dev", "bob"), Shadow: true}
	for _, e := range p.Plan([]PlanPR{pr}) {
		if e.Court == "reviewer" && strings.Contains(e.Says, "days") {
			t.Errorf("reviewer line counts from created: %q", e.Says)
		}
	}
	b := p.batch(pr.key(), "bob", []string{pr.key()})
	if !b.Opened.Equal(ready) || b.Open != "2 hours" {
		t.Errorf("batch opened %v open %q; want the ready time, 2 hours", b.Opened, b.Open)
	}
}

// Re-drafting and marking ready again restarts the clock: ReadyAt is the last ready event. A PR that was never a
// draft counts from when it was opened, as before.
func TestOpenTooLongReDraftRestarts(t *testing.T) {
	now := tuesday2pm
	day := 24 * time.Hour
	p := &Planner{Now: now, People: people("alice"), OpenDays: 7, Shadow: true}
	es := p.Plan([]PlanPR{
		planPR(1, "never a draft, open 8 days", Facts{Author: "alice", AuthorKind: "human", CreatedAt: now.Add(-8 * day)}, ""),
		planPR(2, "ready 20 days ago, re-drafted, ready again 2 days ago", Facts{Author: "alice", AuthorKind: "human",
			CreatedAt: now.Add(-20 * day), ReadyAt: now.Add(-2 * day)}, ""),
	})
	var got []int
	for _, e := range es {
		if e.Court == "author" {
			got = append(got, e.Number)
		}
	}
	if len(got) != 1 || got[0] != 1 {
		t.Fatalf("author lines for %v; want #1 only", got)
	}
}
