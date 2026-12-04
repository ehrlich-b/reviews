package nag

import (
	"strings"
	"testing"
	"time"
)

func at(day int, hour int) time.Time { return time.Date(2026, 10, day, hour, 0, 0, 0, time.UTC) }

func rv(login, state string, t time.Time) Review { return Review{Login: login, State: state, At: t} }
func act(login string, t time.Time) Activity     { return Activity{Login: login, At: t} }

// One case per court state and edge case.
func TestCourt(t *testing.T) {
	base := func() Facts {
		return Facts{Author: "alice", AuthorKind: "human", CreatedAt: at(1, 9), LastCommitAt: at(1, 9)}
	}
	tests := []struct {
		name   string
		title  string
		draft  bool
		facts  func(f *Facts)
		whose  string
		state  string
		people string
		route  bool
		since  time.Time
	}{
		{name: "draft: nobody", draft: true, whose: "nobody", state: "draft"},
		{name: "WIP title: nobody", title: "wip: thing", whose: "nobody", state: "wip"},
		{name: "BLOCKED title: nobody", title: "BLOCKED on infra", whose: "nobody", state: "blocked"},
		{name: "bot-authored: nobody", facts: func(f *Facts) { f.AuthorKind = "bot" }, whose: "nobody", state: "bot-authored"},
		{name: "no review, requests pending: requested users", facts: func(f *Facts) { f.Requested = []string{"bob", "carol"} },
			whose: "reviewer", state: "requested", people: "bob,carol", since: at(1, 9)},
		{name: "no review, only a team requested: route within the team", facts: func(f *Facts) { f.RequestedTeams = []string{"backend"} },
			whose: "reviewer", state: "requested", route: true},
		{name: "no review, nothing requested: route", whose: "reviewer", state: "first-review", route: true, since: at(1, 9)},
		{name: "a comment is not a review", facts: func(f *Facts) { f.Comments = []Activity{act("bob", at(2, 9))} },
			whose: "reviewer", state: "first-review", route: true},
		{name: "reviewed, new commits: prior reviewers newest first", facts: func(f *Facts) {
			f.Reviews = []Review{rv("bob", "COMMENTED", at(2, 9)), rv("carol", "COMMENTED", at(3, 9))}
			f.LastCommitAt = at(4, 9)
		}, whose: "reviewer", state: "re-review", people: "carol,bob", since: at(4, 9)},
		{name: "re-requested after reviewing: that person, without new commits", facts: func(f *Facts) {
			f.Reviews = []Review{rv("bob", "COMMENTED", at(2, 9))}
			f.Requested = []string{"bob"}
			f.RequestEvents = []Activity{act("bob", at(1, 10)), act("bob", at(3, 9))}
		}, whose: "reviewer", state: "re-requested", people: "bob", since: at(3, 9)},
		{name: "a request from before the review is not a re-request", facts: func(f *Facts) {
			f.Reviews = []Review{rv("bob", "COMMENTED", at(2, 9))}
			f.Requested = []string{"bob"}
			f.RequestEvents = []Activity{act("bob", at(1, 10))}
		}, whose: "author", state: "author-respond"},
		{name: "reviewed, no new commits: author", facts: func(f *Facts) {
			f.Reviews = []Review{rv("bob", "COMMENTED", at(2, 9))}
		}, whose: "author", state: "author-respond", since: at(2, 9)},
		{name: "approved, nothing outstanding: author merges", facts: func(f *Facts) {
			f.Reviews = []Review{rv("bob", "APPROVED", at(2, 9))}
			f.LastCommitAt = at(3, 9)
		}, whose: "author", state: "approved", since: at(2, 9)},
		{name: "approval dismissed by a push: back to that reviewer", facts: func(f *Facts) {
			f.Reviews = []Review{rv("bob", "DISMISSED", at(2, 9))}
			f.Dismissed = []Activity{act("bob", at(3, 9))}
			f.LastCommitAt = at(3, 9)
		}, whose: "reviewer", state: "dismissed", people: "bob", since: at(3, 9)},
		{name: "a dismissed reviewer who has commented since has acted: commits rule", facts: func(f *Facts) {
			f.Reviews = []Review{rv("bob", "DISMISSED", at(2, 9)), rv("bob", "COMMENTED", at(4, 9))}
			f.Dismissed = []Activity{act("bob", at(3, 9))}
			f.LastCommitAt = at(3, 9)
		}, whose: "author", state: "author-respond", since: at(4, 9)},
		{name: "a dismissed reviewer who has left a comment since has acted", facts: func(f *Facts) {
			f.Reviews = []Review{rv("bob", "DISMISSED", at(2, 9))}
			f.Dismissed = []Activity{act("bob", at(3, 9))}
			f.Comments = []Activity{act("bob", at(4, 9))}
			f.LastCommitAt = at(3, 9)
		}, whose: "author", state: "author-respond", since: at(4, 9)},
		{name: "someone newly requested after another's review: the requested person", facts: func(f *Facts) {
			f.Reviews = []Review{rv("bob", "COMMENTED", at(2, 9))}
			f.Requested = []string{"carol"}
			f.RequestEvents = []Activity{act("carol", at(3, 9))}
		}, whose: "reviewer", state: "requested", people: "carol", since: at(3, 9)},
		{name: "approval plus changes requested, no new commits: author", facts: func(f *Facts) {
			f.Reviews = []Review{rv("bob", "APPROVED", at(2, 9)), rv("carol", "CHANGES_REQUESTED", at(2, 10))}
		}, whose: "author", state: "changes-requested", since: at(2, 10)},
		{name: "approval plus changes requested, new commits: the requester, not the approver", facts: func(f *Facts) {
			f.Reviews = []Review{rv("bob", "APPROVED", at(2, 9)), rv("carol", "CHANGES_REQUESTED", at(2, 10))}
			f.LastCommitAt = at(3, 9)
		}, whose: "reviewer", state: "changes-addressed", people: "carol", since: at(3, 9)},
		{name: "changes requested then approved by the same person: approved", facts: func(f *Facts) {
			f.Reviews = []Review{rv("carol", "CHANGES_REQUESTED", at(2, 9)), rv("carol", "APPROVED", at(3, 9))}
		}, whose: "author", state: "approved"},
		{name: "a comment after approval keeps it approved", facts: func(f *Facts) {
			f.Reviews = []Review{rv("bob", "APPROVED", at(2, 9)), rv("bob", "COMMENTED", at(3, 9))}
		}, whose: "author", state: "approved"},
		{name: "ready-for-review resets the clock", facts: func(f *Facts) { f.ReadyAt = at(5, 9) },
			whose: "reviewer", state: "first-review", route: true, since: at(5, 9)},
		{name: "unknown bridge author still has a court", facts: func(f *Facts) {
			f.Author, f.AuthorKind = "", "unknown-author"
			f.Reviews = []Review{rv("bob", "COMMENTED", at(2, 9))}
		}, whose: "author", state: "author-respond"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := base()
			if tt.facts != nil {
				tt.facts(&f)
			}
			title := tt.title
			if title == "" {
				title = "ABC-1 thing"
			}
			c := CourtOf(title, tt.draft, f)
			// Nobody named means the router picks.
			if c.Whose != tt.whose || c.State != tt.state || strings.Join(c.People, ",") != tt.people ||
				(c.Whose == "reviewer" && len(c.People) == 0) != tt.route {
				t.Fatalf("court = %+v, want %s/%s people=%q route=%v", c, tt.whose, tt.state, tt.people, tt.route)
			}
			if !tt.since.IsZero() && !c.Since.Equal(tt.since) {
				t.Fatalf("since = %s, want %s", c.Since, tt.since)
			}
		})
	}
}

func hist(repo string, n int, author string, merged time.Time, files []string, reviewers ...string) HistoryPR {
	h := HistoryPR{Repo: repo, Number: n, Author: author, MergedAt: merged, Files: files, Reviewers: map[string]time.Time{}}
	for _, r := range reviewers {
		h.Reviewers[r] = merged.Add(-time.Hour)
	}
	return h
}

func TestWorkingHours(t *testing.T) {
	ny, _ := time.LoadLocation("America/New_York")
	// Friday 2026-10-30 15:00 to Monday 11-02 11:00 New York: 2h Friday + 2h Monday.
	from := time.Date(2026, 10, 30, 15, 0, 0, 0, ny)
	to := time.Date(2026, 11, 2, 11, 0, 0, 0, ny)
	if got := WorkingHours(from, to, ny); got != 4 {
		t.Fatalf("got %v working hours, want 4", got)
	}
	if got := WorkingHours(to, from, ny); got != 0 {
		t.Fatalf("backwards = %v", got)
	}
}

func planPR(n int, title string, f Facts, tier string) PlanPR {
	return PlanPR{Repo: "acme/catalog", Number: n, Title: title, URL: "u", Tier: tier, Facts: f}
}

func TestPlanner(t *testing.T) {
	now := tuesday2pm // 2026-11-03 14:00 New York
	// bob reviewed 3 PRs in catalog, carol 4: both qualified, and bob owes more.
	h := []HistoryPR{
		hist("acme/catalog", 1, "alice", at(20, 9), []string{"api/x.go"}, "bob"),
		hist("acme/catalog", 2, "alice", at(21, 9), []string{"api/x.go"}, "bob"),
		hist("acme/catalog", 3, "alice", at(21, 9), []string{"api/x.go"}, "bob", "carol"),
		hist("acme/catalog", 4, "alice", at(21, 9), []string{"api/x.go"}, "carol"),
		hist("acme/catalog", 5, "erin", at(22, 9), []string{"api/x.go"}, "carol"),
		hist("acme/catalog", 6, "erin", at(22, 9), []string{"api/x.go"}, "carol"),
	}
	p := &Planner{Now: now, Router: NewRouter(now, h), People: people("alice", "bob", "carol", "dave"), OpenDays: 7}
	old := now.Add(-72 * time.Hour)
	fresh := now.Add(-2 * time.Hour)
	es := p.Plan([]PlanPR{
		planPR(10, "routed old", Facts{Author: "alice", AuthorKind: "human", CreatedAt: old, LastCommitAt: old, Files: []string{"api/x.go"}}, "standard"),
		planPR(11, "too fresh for standard", Facts{Author: "alice", AuthorKind: "human", CreatedAt: fresh, LastCommitAt: fresh}, "standard"),
		planPR(12, "low is standard until the bot is live", Facts{Author: "alice", AuthorKind: "human", CreatedAt: old, Requested: []string{"dave"}}, "low"),
		planPR(13, "unknown bridge author", Facts{AuthorKind: "unknown-author", CreatedAt: old.Add(-7 * 24 * time.Hour),
			Reviews: []Review{rv("bob", "COMMENTED", old.Add(-6*24*time.Hour))}}, "standard"),
		planPR(14, "high waits 4 working hours", Facts{Author: "dave", AuthorKind: "human", CreatedAt: now.Add(-5 * time.Hour),
			Requested: []string{"carol"}}, "high"),
	})
	got := map[int][]string{}
	for _, e := range es {
		if e.Suppressed == "window" { // send slots are tested separately
			e.Suppressed = ""
		}
		got[e.Number] = append(got[e.Number], e.Recipient+"/"+e.Role+"/"+e.Suppressed)
	}
	want := map[int]string{
		10: "bob/routed/", // 13 is in its author's court after bob's comment review: bob owes most
		12: "dave/requested/",
		14: "carol/requested/",
	}
	for n, w := range want {
		if strings.Join(got[n], ";") != w {
			t.Errorf("PR %d: got %v, want %s", n, got[n], w)
		}
	}
	if len(got[13]) != 0 {
		t.Errorf("PR 13 has a comment review and no commit since: in its author's court, got %v", got[13])
	}
	if len(got[11]) != 0 {
		t.Errorf("PR 11 under threshold but planned: %v", got[11])
	}
	for _, e := range es {
		if e.Number == 13 && e.Court == "author" {
			t.Errorf("PR 13 has no known author but got an author line: %+v", e)
		}
	}

	// Outside 13:00-17:00 the entry is planned but suppressed by the window.
	p.Now = time.Date(2026, 11, 3, 14, 0, 0, 0, time.UTC) // 09:00 New York
	for _, e := range p.Plan([]PlanPR{planPR(12, "x", Facts{Author: "alice", AuthorKind: "human", CreatedAt: old, Requested: []string{"dave"}}, "standard")}) {
		if e.Suppressed != "window" {
			t.Errorf("09:00 entry not suppressed by window: %+v", e)
		}
	}
}

func TestPlannerCapSpreadsRouting(t *testing.T) {
	now := tuesday2pm
	// bob reviewed 3 PRs, carol 9: bob owes 6 more, so he takes PRs until the cap and carol the rest.
	h := []HistoryPR{
		hist("acme/catalog", 1, "alice", at(20, 9), nil, "bob"),
		hist("acme/catalog", 2, "alice", at(21, 9), nil, "bob"),
		hist("acme/catalog", 3, "alice", at(21, 9), nil, "bob"),
	}
	for i := 0; i < 9; i++ {
		h = append(h, hist("acme/catalog", 10+i, "erin", at(22, 9), nil, "carol"))
	}
	h = append(h, waitingDemand(4)...) // target 8: carol is over it but under the over-target guard
	p := &Planner{Now: now, Router: NewRouter(now, h), People: people("bob", "carol")}
	var prs []PlanPR
	for i := 0; i < 6; i++ {
		since := now.Add(-time.Duration(100+i) * time.Hour)
		prs = append(prs, planPR(20+i, "x", Facts{Author: "alice", AuthorKind: "human", CreatedAt: since, LastCommitAt: since}, "standard"))
	}
	count := map[string]int{}
	for _, e := range p.Plan(prs) {
		count[e.Recipient]++
	}
	if count["bob"] != RoutedCap || count["carol"] != 2 {
		t.Fatalf("routing = %v, want bob capped at %d and carol taking the rest", count, RoutedCap)
	}
}
