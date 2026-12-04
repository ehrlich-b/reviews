package nag

import (
	"strings"
	"testing"
	"time"
)

// The author hears one thing, the way the old nag worked: a PR open more than 7 days, counted from
// when it was marked ready for review (before, from when it was opened), whatever its review or approval state, with the old words. Approved-not-merged, open-since-
// ready and the stale backlog entry are gone.
func TestAuthorNagIsOpenTooLongOnly(t *testing.T) {
	now := tuesday2pm
	p := &Planner{Now: now, People: people("alice", "bob", "carol"), OpenDays: 7,
		Away: func(l string) bool { return l == "carol" }}
	day := 24 * time.Hour
	approved := []Review{rv("bob", "APPROVED", now.Add(-50*time.Hour))}
	changes := []Review{rv("bob", "CHANGES_REQUESTED", now.Add(-80*time.Hour))}
	es := p.Plan([]PlanPR{
		planPR(1, "approved, open 3 days", Facts{Author: "alice", AuthorKind: "human", CreatedAt: now.Add(-3 * day), Reviews: approved}, ""),
		planPR(2, "changes requested, open 4 days", Facts{Author: "alice", AuthorKind: "human", CreatedAt: now.Add(-4 * day), Reviews: changes}, ""),
		planPR(3, "approved, open 10 days", Facts{Author: "alice", AuthorKind: "human", CreatedAt: now.Add(-10 * day), Reviews: approved}, ""),
		planPR(4, "readied today, opened 9 days ago", Facts{Author: "alice", AuthorKind: "human", CreatedAt: now.Add(-9 * day),
			ReadyAt: now.Add(-time.Hour), Reviews: changes}, ""),
		planPR(5, "open just under 7 days", Facts{Author: "alice", AuthorKind: "human", CreatedAt: now.Add(-7*day + time.Minute), Reviews: approved}, ""),
		planPR(6, "away author, open 12 days", Facts{Author: "carol", AuthorKind: "human", CreatedAt: now.Add(-12 * day), Reviews: approved}, ""),
		planPR(7, "bot, open 30 days", Facts{Author: "renovate", AuthorKind: "bot", CreatedAt: now.Add(-30 * day)}, ""),
	})
	got := map[int]Entry{}
	for _, e := range es {
		if e.Court == "author" {
			if _, dup := got[e.Number]; dup {
				t.Fatalf("two author entries for #%d", e.Number)
			}
			got[e.Number] = e
		}
	}
	for _, n := range []int{1, 2, 4, 5, 7} {
		if e, ok := got[n]; ok {
			t.Errorf("#%d: unexpected author entry %s/%s %q", n, e.Recipient, e.Role, e.Reason)
		}
	}
	for _, n := range []int{3} {
		e, ok := got[n]
		if !ok || e.Recipient != "alice" || e.Role != "open-too-long" || e.Suppressed == "away" {
			t.Fatalf("#%d: want alice/open-too-long, got %+v", n, e)
		}
		if e.Ask != "These PRs have been open for more than 7 days." {
			t.Errorf("#%d ask %q", n, e.Ask)
		}
		if !strings.HasPrefix(e.Reason, "open ") || !strings.HasSuffix(e.Reason, " days") {
			t.Errorf("#%d reason %q", n, e.Reason)
		}
	}
	if e := got[6]; e.Recipient != "carol" || e.Suppressed != "away" {
		t.Errorf("away author: %+v", e)
	}
	for _, e := range es {
		if e.Court == "author" && e.Role != "open-too-long" {
			t.Errorf("author entry of another kind: %+v", e)
		}
	}
}
