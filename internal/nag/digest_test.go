package nag

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestSlotsSpreadTheWindow(t *testing.T) {
	ny, _ := time.LoadLocation("America/New_York")
	perTick := map[int]int{}
	for i := 0; i < 60; i++ {
		login := fmt.Sprintf("dev%d", i)
		s := SlotStart(login)
		if s < 13*60 || s+30 > 15*60 {
			t.Fatalf("%s slot %d outside 13:00-15:00", login, s)
		}
		for m := 13 * 60; m < 15*60; m += 5 {
			if InSlot(time.Date(2026, 11, 3, m/60, m%60, 0, 0, ny), login) {
				perTick[m]++
			}
		}
	}
	for m, n := range perTick {
		// 60 people spread over 90 possible starts: a 5-minute tick sees a handful of new digests, never 10.
		if n > 4*MaxDMsPerTick {
			t.Fatalf("tick %d has %d people in slot", m, n)
		}
	}
	if InSlot(time.Date(2026, 11, 7, SlotStart("dev1")/60, SlotStart("dev1")%60, 0, 0, ny), "dev1") {
		t.Fatal("slot open on a Saturday")
	}
}

func backoffPlanner(listings map[string][]string) *Planner {
	now := tuesday2pm
	// bob reviewed 3 PRs in catalog and carol 4: bob owes more, carol is the backup.
	h := []HistoryPR{
		hist("acme/catalog", 1, "alice", at(20, 9), nil, "bob", "carol"),
		hist("acme/catalog", 2, "alice", at(21, 9), nil, "bob", "carol"),
		hist("acme/catalog", 3, "alice", at(21, 9), nil, "bob", "carol"),
		hist("acme/catalog", 4, "alice", at(21, 9), nil, "carol"),
	}
	h = append(h, waitingDemand(4)...) // so both are under the over-target guard (target 4)
	return &Planner{Now: now, Router: NewRouter(now, h), People: people("bob", "carol", "admin-login"), Admin: "admin-login", Listings: listings}
}

func oldPR() PlanPR {
	since := time.Date(2026, 10, 26, 9, 0, 0, 0, time.UTC)
	return planPR(50, "x", Facts{Author: "alice", AuthorKind: "human", CreatedAt: since, LastCommitAt: since}, "standard")
}

func recipients(es []Entry) string {
	var out []string
	for _, e := range es {
		out = append(out, e.Recipient+"/"+e.Role)
	}
	return strings.Join(out, ",")
}

func TestBackoffRerouteAndEscalation(t *testing.T) {
	if got := recipients(backoffPlanner(nil).Plan([]PlanPR{oldPR()})); got != "bob/routed" {
		t.Fatalf("first pick = %s", got)
	}
	// bob was listed on one day since the PR entered his court and did nothing: it moves to the backup.
	one := map[string][]string{"acme/catalog#50|bob": {"2026-11-02"}}
	es := backoffPlanner(one).Plan([]PlanPR{oldPR()})
	if recipients(es) != "carol/backup,bob/moved-on" || !strings.Contains(es[0].Reason, "re-routed from bob after 1 digest") {
		t.Fatalf("after bob missed once: %s (%s)", recipients(es), es[0].Reason)
	}
	// Both missed once and nobody else is qualified: nobody is told, the admin least of all, and the page lists it
	// as everyone missed.
	one["acme/catalog#50|carol"] = []string{"2026-11-02"}
	es = backoffPlanner(one).Plan([]PlanPR{oldPR()})
	if recipients(es) != "nobody/routed" || es[0].Suppressed != "everyone-missed" || es[0].Why != "everyone missed it: bob, carol" {
		t.Fatalf("after both missed: %s %+v", recipients(es), es)
	}
	// A plain conversation comment isn't acting: with no ack the batch still moves on.
	pr := oldPR()
	pr.Facts.Comments = []Activity{act("bob", time.Date(2026, 11, 2, 22, 0, 0, 0, time.UTC))}
	bob := map[string][]string{"acme/catalog#50|bob": {"2026-11-02"}}
	if got := recipients(backoffPlanner(bob).Plan([]PlanPR{pr})); got != "carol/backup,bob/moved-on" {
		t.Fatalf("after bob only commented: %s", got)
	}
	// A comment review is a review: the PR is its author's until they push, then back to bob, exempt
	// from the miss rule like changes-addressed.
	reviewed := oldPR()
	reviewed.Facts.Reviews = []Review{rv("bob", "COMMENTED", time.Date(2026, 11, 2, 22, 0, 0, 0, time.UTC))}
	if got := recipients(backoffPlanner(bob).Plan([]PlanPR{reviewed})); got != "" {
		t.Fatalf("after bob's comment review: %s", got)
	}
	reviewed.Facts.LastCommitAt = time.Date(2026, 11, 2, 23, 0, 0, 0, time.UTC)
	if got := recipients(backoffPlanner(bob).Plan([]PlanPR{reviewed})); got != "bob/comment-addressed" {
		t.Fatalf("after a push following bob's comment review: %s", got)
	}
	pr.Facts.Reviews = nil
	// "I'll review this": an acked batch survives the missed digest and stays with bob.
	p := backoffPlanner(bob)
	p.Acked = map[string]time.Time{"acme/catalog#50|bob": time.Date(2026, 11, 2, 21, 0, 0, 0, time.UTC)}
	es = p.Plan([]PlanPR{pr})
	if recipients(es) != "bob/routed" || !strings.Contains(es[0].Why, "acked Mon Nov 2") {
		t.Fatalf("acked by bob: %s %+v", recipients(es), es)
	}
	// The admin's "they'll review this" is the same ack in someone else's name. In the admin's own name
	// it holds the batch with the admin, whom routing never picks.
	p = backoffPlanner(nil)
	p.Acked = map[string]time.Time{"acme/catalog#50|admin-login": time.Date(2026, 11, 2, 21, 0, 0, 0, time.UTC)}
	if got := recipients(p.Plan([]PlanPR{oldPR()})); got != "admin-login/routed" {
		t.Fatalf("acked for the admin: %s", got)
	}
	// An approval holds: it's out of the nag, so nobody is told and nothing moves on.
	pr.Facts.Reviews = append(pr.Facts.Reviews, rv("bob", "APPROVED", time.Date(2026, 11, 2, 23, 0, 0, 0, time.UTC)))
	if got := recipients(backoffPlanner(bob).Plan([]PlanPR{pr})); got != "" {
		t.Fatalf("after bob approved: %s", got)
	}
}

// Escalation comes after one missed digest, and a digest is missed only once its day is over: a
// tick later on the day bob was first listed still plans him, not the backup.
func TestRerouteAfterOneMissedDigest(t *testing.T) {
	today := tuesday2pm.In(Location("")).Format("2006-01-02")
	if got := recipients(backoffPlanner(map[string][]string{"acme/catalog#50|bob": {today}}).Plan([]PlanPR{oldPR()})); got != "bob/routed" {
		t.Fatalf("listed only today: %s, want bob still (today's digest isn't missed yet)", got)
	}
	got := recipients(backoffPlanner(map[string][]string{"acme/catalog#50|bob": {"2026-11-02", today}}).Plan([]PlanPR{oldPR()}))
	if got != "carol/backup,bob/moved-on" {
		t.Fatalf("listed yesterday and today: %s, want carol/backup after one missed digest", got)
	}
}

// Whoever a routed PR was already listed to stays its pick, even if the ranking has moved since: otherwise the
// first choice can change day to day, misses never add up on anyone, and the PR never reaches the backup.
func TestRoutingIsSticky(t *testing.T) {
	es := backoffPlanner(map[string][]string{"acme/catalog#50|carol": {"2026-11-03"}}).Plan([]PlanPR{oldPR()})
	if got := recipients(es); got != "carol/routed" {
		t.Fatalf("carol was listed earlier today, this tick's pick: %s", got)
	}
	if !strings.Contains(es[0].Reason, "next bob") {
		t.Fatalf("reason = %s", es[0].Reason)
	}
}

func TestNotMeAndAway(t *testing.T) {
	p := backoffPlanner(nil)
	p.NotMe = map[string]bool{"acme/catalog#50|bob": true}
	if got := recipients(p.Plan([]PlanPR{oldPR()})); got != "carol/routed" {
		t.Fatalf("not me: %s", got)
	}
	p = backoffPlanner(nil)
	p.Away = func(l string) bool { return l == "bob" }
	if got := recipients(p.Plan([]PlanPR{oldPR()})); got != "carol/routed" {
		t.Fatalf("away: %s", got)
	}
}

// Someone with no Slack mapping can't be told, so they're never the one a PR waits on: the router skips them,
// and a named reviewer without a mapping is passed over as if away.
func TestUnmappedPeopleAreNotPicked(t *testing.T) {
	p := backoffPlanner(nil)
	p.People = people("carol", "admin-login")
	if got := recipients(p.Plan([]PlanPR{oldPR()})); got != "carol/routed" {
		t.Fatalf("routed with bob unmapped: %s", got)
	}
	pr := oldPR()
	pr.Facts.Requested = []string{"dave"}
	if got := recipients(p.Plan([]PlanPR{pr})); got != "carol/routed" {
		t.Fatalf("requested dave, unmapped: %s", got)
	}
}

// Any approval takes a PR out of the reviewer nag, whatever requests are pending: here carol
// approved, so nobody is told, and the author hears nothing until the PR is open more than OpenDays.
func TestUnreachableRequestAfterReviewKeepsTheReviewCourt(t *testing.T) {
	p := backoffPlanner(nil)
	pr := oldPR()
	pr.Facts.Reviews = []Review{rv("carol", "APPROVED", time.Date(2026, 10, 27, 9, 0, 0, 0, time.UTC))}
	pr.Facts.Requested = []string{"dave"} // no Slack mapping
	if got := recipients(p.Plan([]PlanPR{pr})); got != "" {
		t.Fatalf("unmapped pending request after an approval: %s", got)
	}
	team := oldPR()
	team.Facts.Reviews = pr.Facts.Reviews
	team.Facts.RequestedTeams = []string{"core"}
	if got := recipients(p.Plan([]PlanPR{team})); got != "" {
		t.Fatalf("team request after an approval: %s", got)
	}
	// Not even a reachable person asked after the approval.
	pr.Facts.Requested = []string{"bob"}
	if got := recipients(p.Plan([]PlanPR{pr})); got != "" {
		t.Fatalf("bob asked after carol's approval: %s", got)
	}
}

// A PR nobody can be routed to (every candidate unmapped, away or "not me") is held back on the page, however
// long it waits: it never goes to the admin.
func TestNoCandidateIsHeldBack(t *testing.T) {
	p := backoffPlanner(nil)
	p.People = people("admin-login")
	es := p.Plan([]PlanPR{oldPR()})
	if got := recipients(es); got != "nobody/routed" || es[0].Suppressed != "no-candidate" || !strings.Contains(es[0].Reason, "no routable reviewer") {
		t.Fatalf("no candidate, long wait: %s (%v)", got, es)
	}
	fresh := oldPR()
	fresh.Facts.CreatedAt = p.Now.Add(-2 * time.Hour) // under the threshold: not held back yet
	fresh.Facts.LastCommitAt = fresh.Facts.CreatedAt
	if got := recipients(p.Plan([]PlanPR{fresh})); got != "" {
		t.Fatalf("no candidate, under the threshold: %s", got)
	}
}

// Changes requested, then a push: back to whoever requested them, at half the threshold, unless the
// PR has an approval. A comment-only review and a push is no special prompt.
func TestChangesAddressedGoesBackToTheRequester(t *testing.T) {
	// Tuesday 14:00 New York; the commit landed at 09:00, 5 working hours ago.
	commit := tuesday2pm.Add(-5 * time.Hour)
	f := Facts{Author: "alice", AuthorKind: "human", CreatedAt: at(1, 9), LastCommitAt: commit,
		Reviews: []Review{rv("bob", "CHANGES_REQUESTED", at(2, 9))}}
	p := &Planner{Now: tuesday2pm, People: people("bob", "carol")}
	es := p.Plan([]PlanPR{planPR(60, "x", f, "standard")})
	if recipients(es) != "bob/changes-addressed" || es[0].Why != "requested changes" {
		t.Fatalf("changes requested, pushed 5h ago (threshold 4h): %q %+v", recipients(es), es)
	}
	f.LastCommitAt = tuesday2pm.Add(-3 * time.Hour)
	if got := recipients(p.Plan([]PlanPR{planPR(60, "x", f, "standard")})); got != "" {
		t.Fatalf("pushed 3h ago: %q", got)
	}
	// Not pushed since: the author's court, out of the reviewer nag, routed to nobody.
	f.LastCommitAt = at(1, 9)
	if got := recipients(p.Plan([]PlanPR{planPR(60, "x", f, "standard")})); got != "" {
		t.Fatalf("changes requested, no push: %q", got)
	}
	// The same, but carol approved: out.
	f.LastCommitAt = commit
	f.Reviews = append(f.Reviews, rv("carol", "APPROVED", at(2, 10)))
	if got := recipients(p.Plan([]PlanPR{planPR(60, "x", f, "standard")})); got != "" {
		t.Fatalf("changes requested, pushed, approved by carol: %q", got)
	}
	// Approved, then a push: out, never told again.
	f.Reviews = []Review{rv("bob", "APPROVED", at(2, 9))}
	if got := recipients(p.Plan([]PlanPR{planPR(60, "x", f, "standard")})); got != "" {
		t.Fatalf("approved then pushed: %q", got)
	}
	// A comment review, then a push: back to bob like changes requested, "updated after your review".
	f.Reviews = []Review{rv("bob", "COMMENTED", at(2, 9))}
	es = p.Plan([]PlanPR{planPR(60, "x", f, "standard")})
	if recipients(es) != "bob/comment-addressed" || es[0].Why != "reviewed" {
		t.Fatalf("commented then pushed: %q %+v", recipients(es), es)
	}
	msg := dmFor(p, es, "bob", Links{BaseURL: "https://r", Now: tuesday2pm})
	if !strings.Contains(msg, "(updated after your review)") || strings.Contains(msg, "(open ") {
		t.Fatalf("comment-addressed DM line:\n%s", msg)
	}
	// A comment review with no push since: its author's court, nobody told.
	f.LastCommitAt = at(1, 9)
	if got := recipients(p.Plan([]PlanPR{planPR(60, "x", f, "standard")})); got != "" {
		t.Fatalf("commented, no push: %q", got)
	}
}

func TestRender(t *testing.T) {
	l := Links{BaseURL: "https://reviews.example", Secret: "s3cret"}
	es := []Entry{
		{Recipient: "bob", Repo: "acme/catalog", Number: 1, Title: "a <b> & c", URL: "u1", Court: "reviewer", Reason: "needs first review"},
		{Recipient: "bob", Repo: "acme/bolt", Number: 2, Title: "mine", URL: "u2", Court: "author", Reason: "approved, not merged"},
	}
	msg := l.Render("bob", es, 3)
	for _, want := range []string{"*Reviews for you*", "<u1|catalog#1> a &lt;b&gt; &amp; c", "|not me>",
		"*These PRs have been open for more than 7 days.*",
		"<u2|bolt#2>", "and 3 more", "Manage your reviews: <https://reviews.example/me?user=bob&sig="} {
		if !strings.Contains(msg, want) {
			t.Errorf("render missing %q:\n%s", want, msg)
		}
	}
	// the DM has no mute links, only the link to the person's page.
	if strings.Contains(msg, "Mute") || strings.Contains(msg, "/nag/mute") {
		t.Errorf("DM still offers mute links:\n%s", msg)
	}
	if strings.Count(msg, "|not me>") != 1 {
		t.Errorf("not-me link on an author line:\n%s", msg)
	}
	if !l.Valid(l.Sign("notme", "bob", "acme/catalog#1"), "notme", "bob", "acme/catalog#1") ||
		l.Valid(l.Sign("notme", "bob", "acme/catalog#1"), "notme", "carol", "acme/catalog#1") {
		t.Fatal("signature check wrong")
	}
	if strings.Contains((Links{BaseURL: "x"}).Render("bob", es, 0), "|not me>") {
		t.Fatal("links rendered without a secret")
	}
}

// A BLOCKED PR open more than OpenDays is told every day like any other: there is one author nag now.
func TestBlockedIsLikeAnyOtherPR(t *testing.T) {
	f := Facts{Author: "alice", AuthorKind: "human", CreatedAt: at(1, 9)}
	p := &Planner{Now: tuesday2pm, People: people("alice"), OpenDays: 7}
	p.Listings = map[string][]string{"acme/catalog#70|alice": {"2026-11-02"}}
	if got := recipients(p.Plan([]PlanPR{planPR(70, "BLOCKED on infra", f, "")})); got != "alice/open-too-long" {
		t.Fatalf("blocked = %q", got)
	}
}

// Open too long counts from ready for review, no longer from when the PR was opened:
// a PR opened a month ago and readied yesterday has no line; readied 8 days ago, it has one.
func TestOpenTooLongCountsFromReady(t *testing.T) {
	f := Facts{Author: "alice", AuthorKind: "human", CreatedAt: at(1, 9), ReadyAt: tuesday2pm.Add(-24 * time.Hour),
		Reviews: []Review{rv("bob", "APPROVED", tuesday2pm.Add(-time.Hour))}}
	p := &Planner{Now: tuesday2pm, People: people("alice"), OpenDays: 7}
	if got := recipients(p.Plan([]PlanPR{planPR(80, "x", f, "")})); got != "" {
		t.Fatalf("a PR opened a month ago and readied yesterday: %q", got)
	}
	f.ReadyAt = tuesday2pm.Add(-8 * 24 * time.Hour)
	if got := recipients(p.Plan([]PlanPR{planPR(80, "x", f, "")})); got != "alice/open-too-long" {
		t.Fatalf("readied 8 days ago: %q", got)
	}
}
