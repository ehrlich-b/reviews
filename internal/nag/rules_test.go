package nag

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// rulesPlanner: bob, carol, dana and the admin each reviewed in acme/catalog. The admin reviewed least, so owes the
// most; then carol (3), dana (4), bob (5).
func rulesPlanner(listings map[string][]string) *Planner { return rulesPlannerBusy(listings, 0) }

// rulesPlannerBusy adds extra reviews each for bob and dana, so carol owes the most by far.
func rulesPlannerBusy(listings map[string][]string, extra int) *Planner {
	return rulesPlannerDemand(listings, extra, 0)
}

// rulesPlannerDemand adds demand open PRs nobody has reviewed, raising everyone's target.
func rulesPlannerDemand(listings map[string][]string, extra, demand int) *Planner {
	now := tuesday2pm
	var h []HistoryPR
	n := 1
	add := func(repo, who string, k int) {
		for i := 0; i < k; i++ {
			h = append(h, hist(repo, n, "alice", at(20, 9), nil, who))
			n++
		}
	}
	add("acme/catalog", "admin-login", 3)
	add("acme/catalog", "carol", 3)
	add("acme/catalog", "dana", 4)
	add("acme/catalog", "bob", 5+extra)
	add("acme/catalog", "dana", extra)
	h = append(h, waitingDemand(demand)...)
	return &Planner{Now: now, Router: NewRouter(now, h), People: people("bob", "carol", "dana", "admin-login"),
		Admin: "admin-login", Listings: listings}
}

func oldPRn(n int) PlanPR {
	since := time.Date(2026, 10, 26, 9, 0, 0, 0, time.UTC)
	return planPR(n, "x", Facts{Author: "alice", AuthorKind: "human", CreatedAt: since, LastCommitAt: since}, "standard")
}

// Each miss moves a routed PR to the next person in the ranking who hasn't missed it, past the old two picks, and
// the admin is never routed or escalated to, even owing the most.
func TestEscalationWalksTheRankingNeverTheAdmin(t *testing.T) {
	if got := recipients(rulesPlanner(nil).Plan([]PlanPR{oldPRn(50)})); got != "carol/routed" {
		t.Fatalf("first pick %s: want carol (the admin owes more but is never routed)", got)
	}
	l := map[string][]string{"acme/catalog#50|carol": {"2026-10-29"}, "acme/catalog#50|dana": {"2026-10-30"}}
	es := rulesPlanner(l).Plan([]PlanPR{oldPRn(50)})
	if got := recipients(es); got != "bob/backup,carol/moved-on,dana/moved-on" || !strings.Contains(es[0].Why, "re-routed from carol, dana") {
		t.Fatalf("after carol and dana missed: %s %q", got, es[0].Why)
	}
	l["acme/catalog#50|bob"] = []string{"2026-11-02"}
	es = rulesPlanner(l).Plan([]PlanPR{oldPRn(50)})
	if got := recipients(es); got != "nobody/routed" || es[0].Suppressed != "everyone-missed" || es[0].Why != "everyone missed it: carol, dana, bob" {
		t.Fatalf("after everyone missed: %s %+v", got, es)
	}
	for _, e := range es {
		if e.Recipient == "admin-login" || e.Court == "escalation" {
			t.Fatalf("escalated to the admin: %+v", e)
		}
	}
	// Prior reviewers who both missed a re-review: it stays with them (dana, the newest), never to carol, who never
	// reviewed it, nor the admin (before, it went on down the ranking to carol).
	pr := oldPRn(51)
	pr.Facts.Reviews = []Review{rv("bob", "COMMENTED", at(27, 9)), rv("dana", "COMMENTED", at(27, 10))}
	pr.Facts.LastCommitAt = at(28, 9)
	l = map[string][]string{"acme/catalog#51|bob": {"2026-10-29"}, "acme/catalog#51|dana": {"2026-10-29"}}
	es = rulesPlanner(l).Plan([]PlanPR{pr})
	if got := recipients(es); got != "dana/comment-addressed" {
		t.Fatalf("re-review after both prior reviewers missed: %s", got)
	}
}

// The cap is RoutedCap new routings a local day. A PR someone has held since an earlier day doesn't count, nor do
// re-reviews; what earlier ticks handed them today does.
func TestCapIsNewRoutingsPerDay(t *testing.T) {
	p := rulesPlannerBusy(nil, 15)
	var prs []PlanPR
	// carol has held 4 PRs since yesterday (she acked each, so none is a miss).
	p.Acked = map[string]time.Time{}
	for i := 0; i < 4; i++ {
		pr := oldPRn(60 + i)
		prs = append(prs, pr)
		p.Listings = mergeListing(p.Listings, pr.key()+"|carol", "2026-11-02")
		p.Acked[pr.key()+"|carol"] = tuesday2pm.Add(-26 * time.Hour)
	}
	// 3 back to her after changes she requested: named, never counted.
	for i := 0; i < 3; i++ {
		pr := oldPRn(70 + i)
		pr.Facts.Reviews = []Review{rv("carol", "CHANGES_REQUESTED", at(27, 9))}
		pr.Facts.LastCommitAt = at(28, 9)
		prs = append(prs, pr)
	}
	// 6 new PRs: carol owes the most of those routable and takes 4 of them; the rest go on.
	for i := 0; i < 6; i++ {
		prs = append(prs, oldPRn(80+i))
	}
	count := map[string]int{}
	for _, e := range p.Plan(prs) {
		count[e.Recipient]++
	}
	if count["carol"] != 4+3+4 || p.NewToday["carol"] != 4 || count["admin-login"] != 0 {
		t.Fatalf("routing %v, new today %v: want carol keeping 4, 3 changes addressed and 4 new", count, p.NewToday)
	}

	// Earlier ticks today already handed her 3 PRs that are no longer open: one more today.
	p = rulesPlannerBusy(nil, 15)
	p.RoleDays = map[string][]string{}
	for i := 0; i < 3; i++ {
		p.RoleDays[fmt.Sprintf("acme/catalog#%d|carol|routed", 90+i)] = []string{"2026-11-03"}
	}
	p.RoleDays["acme/catalog#99|carol|routed"] = []string{"2026-11-02", "2026-11-03"} // first handed yesterday: not new
	prs = nil
	for i := 0; i < 3; i++ {
		prs = append(prs, oldPRn(80+i))
	}
	count = map[string]int{}
	for _, e := range p.Plan(prs) {
		count[e.Recipient]++
	}
	if count["carol"] != 1 || p.NewToday["carol"] != 4 {
		t.Fatalf("routing %v, new today %v: want carol taking one more", count, p.NewToday)
	}
}

func mergeListing(m map[string][]string, k, day string) map[string][]string {
	if m == nil {
		m = map[string][]string{}
	}
	m[k] = append(m[k], day)
	return m
}

// groupPlanner: erin reviewed in catalog, cms and connect; bob only in catalog, and owes more.
func groupPlanner(listings map[string][]string) *Planner {
	now := tuesday2pm
	var h []HistoryPR
	n := 1
	add := func(repo, who string, k int) {
		for i := 0; i < k; i++ {
			h = append(h, hist(repo, n, "alice", at(20, 9), nil, who))
			n++
		}
	}
	add("acme/catalog", "bob", 3)
	add("acme/catalog", "erin", 3)
	add("acme/cms", "erin", 3)
	add("acme/connect", "erin", 3)
	add("acme/cms", "carol", 3)
	add("acme/connect", "carol", 3)
	add("acme/catalog", "carol", 3)
	add("acme/catalog", "carol", 3)
	h = append(h, waitingDemand(12)...) // target 12: everyone under it, so qualification orders them (fair share first)
	return &Planner{Now: now, Router: NewRouter(now, h), People: people("bob", "carol", "erin", "admin-login"),
		Admin: "admin-login", Listings: listings}
}

func groupPRs() []PlanPR {
	var out []PlanPR
	for i, repo := range []string{"acme/cms", "acme/catalog", "acme/connect"} {
		pr := oldPRn(2036 + i)
		pr.Repo, pr.Group, pr.GroupLabel = repo, "ABC-1234", "ABC-1234"
		out = append(out, pr)
	}
	return out
}

// A group (one ticket, or one #reviews message) goes to one reviewer: the first in the ranking qualified in the most
// of its repos, ties by owes. It counts once toward the cap, sticks and escalates as a group, and whoever missed it
// hears once that it moved on.
func TestGroupRoutesTogether(t *testing.T) {
	p := groupPlanner(nil)
	es := p.Plan(groupPRs())
	if got := recipients(es); got != "erin/routed,erin/routed,erin/routed" {
		t.Fatalf("group split: %s (want erin, qualified in all three repos, over bob, who owes more but knows only catalog)", got)
	}
	if p.NewToday["erin"] != 1 || es[0].Group == "" || len(es[0].GroupPRs) != 3 || es[0].GroupLabel != "ABC-1234" {
		t.Fatalf("new today %v, entry %+v", p.NewToday, es[0])
	}
	// erin already has 3 new today: the group is her 4th, a single PR after it is over the cap.
	p = groupPlanner(nil)
	p.RoleDays = map[string][]string{"acme/x#1|erin|routed": {"2026-11-03"}, "acme/x#2|erin|routed": {"2026-11-03"},
		"acme/x#3|erin|routed": {"2026-11-03"}}
	single := oldPRn(3000)
	single.Repo = "acme/connect"
	single.Facts.CreatedAt = single.Facts.CreatedAt.Add(time.Hour) // younger than the group
	single.Facts.LastCommitAt = single.Facts.CreatedAt
	count := map[string]int{}
	for _, e := range p.Plan(append(groupPRs(), single)) {
		count[e.Recipient+"#"+fmt.Sprint(e.Number == 3000)]++
	}
	if count["erin#false"] != 3 || count["erin#true"] != 0 || p.NewToday["erin"] != 4 {
		t.Fatalf("counts %v new %v: the group counts once, the single PR is over the cap", count, p.NewToday)
	}
	// erin was listed the group yesterday and acted on none of it: all of it moves to the next, together.
	l := map[string][]string{}
	for _, pr := range groupPRs() {
		l[pr.key()+"|erin"] = []string{"2026-11-02"}
	}
	p = groupPlanner(l)
	es = p.Plan(groupPRs())
	if got := recipients(es); got != "carol/backup,carol/backup,carol/backup,erin/moved-on" {
		t.Fatalf("group after erin missed: %s", got)
	}
	moved := es[3]
	if moved.Ask != "I assigned this review to you and it moved on: ABC-1234 (now with carol)" {
		t.Fatalf("moved-on line %q", moved.Ask)
	}
	// Listed only one PR of the group before it was a group, and missed it: the group moves on, all of it.
	p = groupPlanner(map[string][]string{"acme/catalog#2037|erin": {"2026-11-02"}})
	if got := recipients(p.Plan(groupPRs())); got != "carol/backup,carol/backup,carol/backup,erin/moved-on" {
		t.Fatalf("erin missed one PR of the group: %s", got)
	}
	// Acting on one PR of the group (changes requested: that PR is with its author now) keeps the rest with her; a
	// comment doesn't.
	g := groupPRs()
	g[1].Facts.Comments = []Activity{act("erin", tuesday2pm.Add(-time.Hour))}
	if got := recipients(groupPlanner(l).Plan(g)); !strings.HasPrefix(got, "carol/backup") {
		t.Fatalf("erin only commented on one: %s", got)
	}
	g[1].Facts.Reviews = []Review{rv("erin", "CHANGES_REQUESTED", tuesday2pm.Add(-time.Hour))}
	if got := recipients(groupPlanner(l).Plan(g)); got != "erin/routed,erin/routed" {
		t.Fatalf("erin acted on one: %s", got)
	}
	// The moved-on line goes out once.
	p = groupPlanner(l)
	p.RoleDays = map[string][]string{"acme/catalog#2037|erin|moved-on": {"2026-11-03"}}
	if got := recipients(p.Plan(groupPRs())); got != "carol/backup,carol/backup,carol/backup" {
		t.Fatalf("moved-on repeated: %s", got)
	}
	// Away people never get a group, a moved-on line or a cap slot.
	p = groupPlanner(nil)
	p.Away = func(l string) bool { return l == "erin" }
	if got := recipients(p.Plan(groupPRs())); strings.Contains(got, "erin") || p.NewToday["erin"] != 0 {
		t.Fatalf("away erin: %s", got)
	}
}

// In the DM a group is one line: its ticket, then its PRs.
func TestRenderGroupIsOneLine(t *testing.T) {
	es := []Entry{
		{Recipient: "erin", Repo: "acme/cms", Number: 2036, Title: "t1", URL: "u1", Court: "reviewer", Says: "needs first review", Group: "group:ABC-1234", GroupLabel: "ABC-1234"},
		{Recipient: "erin", Repo: "acme/catalog", Number: 2588, Title: "t2", URL: "u2", Court: "reviewer", Says: "needs first review", Group: "group:ABC-1234", GroupLabel: "ABC-1234"},
		{Recipient: "erin", Repo: "acme/bolt", Number: 7, Title: "solo", URL: "u3", Court: "reviewer", Says: "needs first review"},
		{Recipient: "erin", Repo: "acme/bolt", Number: 8, Court: "moved", Says: MovedOnAsk("bolt#8", "bob")},
	}
	msg := (Links{BaseURL: "https://r", Secret: "s"}).Render("erin", es, 0)
	if strings.Count(msg, "• ") != 3 || !strings.Contains(msg, "• ABC-1234: <u1|cms#2036>, <u2|catalog#2588>: needs first review") {
		t.Fatalf("render:\n%s", msg)
	}
	if !strings.Contains(msg, "• I assigned this review to you and it moved on: bolt#8 (now with bob)") {
		t.Fatalf("moved-on line missing:\n%s", msg)
	}
}
