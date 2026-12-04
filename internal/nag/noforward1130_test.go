package nag

import (
	"strings"
	"testing"
	"time"
)

// Don't re-assign or forward a review once a person has reviewed the PR: a person who reviewed a PR never loses
// it to someone who hasn't because of a miss.

// stays checks that es tells only login about PR 50 as role, with no moved-on line and no "re-routed" why, and
// that their page lists it under previous days as "still yours".
func stays(t *testing.T, p *Planner, es []Entry, login, role string) {
	t.Helper()
	if got := recipients(es); got != login+"/"+role {
		t.Fatalf("got %s, want %s/%s only (no moved-on line, nobody new)", got, login, role)
	}
	e := es[0]
	if strings.Contains(e.Why, "re-routed") || e.Held != "2026-11-02" {
		t.Fatalf("%s's entry: why %q held %q", login, e.Why, e.Held)
	}
	if l := p.Lists(login, es); len(l.Previous) != 1 || l.Previous[0].Status != "still yours" || len(l.Today) != 0 {
		t.Fatalf("%s's lists: %+v", login, l)
	}
}

var bobMissed = map[string][]string{"acme/catalog#50|bob": {"2026-11-02"}}

func TestNoForwardCommentAddressedMiss(t *testing.T) {
	pr := oldPR()
	pr.Facts.Reviews = []Review{rv("bob", "COMMENTED", at(27, 9))}
	pr.Facts.LastCommitAt = at(28, 9)
	p := backoffPlanner(bobMissed)
	stays(t, p, p.Plan([]PlanPR{pr}), "bob", "comment-addressed")
}

func TestNoForwardChangesAddressedMiss(t *testing.T) {
	pr := oldPR()
	pr.Facts.Reviews = []Review{rv("bob", "CHANGES_REQUESTED", at(27, 9))}
	pr.Facts.LastCommitAt = at(28, 9)
	p := backoffPlanner(bobMissed)
	stays(t, p, p.Plan([]PlanPR{pr}), "bob", "changes-addressed")
}

// Re-requested on GitHub after bob's review: an explicit request to someone who has reviewed it.
func TestNoForwardReRequestedMiss(t *testing.T) {
	pr := oldPR()
	pr.Facts.Reviews = []Review{rv("bob", "COMMENTED", at(27, 9))}
	pr.Facts.Requested = []string{"bob"}
	pr.Facts.RequestEvents = []Activity{act("bob", at(28, 9))}
	p := backoffPlanner(bobMissed)
	stays(t, p, p.Plan([]PlanPR{pr}), "bob", "requested")
}

// Two named reviewers: carol (newest comment) then bob. carol missed: bob, as today. Both missed: carol again,
// never dana, who never reviewed it.
func TestNoForwardTwoReviewersNeverAThird(t *testing.T) {
	pr := oldPRn(50)
	pr.Facts.Reviews = []Review{rv("bob", "COMMENTED", at(27, 9)), rv("carol", "COMMENTED", at(27, 10))}
	pr.Facts.LastCommitAt = at(28, 9)
	l := map[string][]string{"acme/catalog#50|carol": {"2026-11-02"}}
	es := rulesPlanner(l).Plan([]PlanPR{pr})
	if got := recipients(es); got != "bob/comment-addressed,carol/moved-on" || !strings.Contains(es[0].Why, "re-routed from carol") {
		t.Fatalf("carol missed: %s %q", got, es[0].Why)
	}
	l["acme/catalog#50|bob"] = []string{"2026-11-02"}
	p := rulesPlanner(l)
	es = p.Plan([]PlanPR{pr})
	stays(t, p, es, "carol", "comment-addressed")
	// Over several more missed days it stays between them.
	l["acme/catalog#50|carol"] = []string{"2026-11-02", "2026-11-03"}
	p = rulesPlanner(l)
	p.Now = tuesday2pm.AddDate(0, 0, 1)
	for _, e := range p.Plan([]PlanPR{pr}) {
		if e.Recipient != "carol" && e.Recipient != "bob" {
			t.Fatalf("a third person: %+v", e)
		}
	}
}

// A routed batch of two PRs listed to erin Monday: she left a comment review on cms#2036 Monday evening and
// nothing on catalog#2037. Her comment review is acting: catalog#2037 stays with her.
func commentedBatch() []PlanPR {
	prs := groupPRs()[:2]
	prs[0].Facts.Reviews = []Review{rv("erin", "COMMENTED", time.Date(2026, 11, 2, 22, 0, 0, 0, time.UTC))}
	return prs
}

func erinListed() map[string][]string {
	return map[string][]string{"acme/cms#2036|erin": {"2026-11-02"}, "acme/catalog#2037|erin": {"2026-11-02"}}
}

func TestNoForwardRoutedBatchCommentReviewIsActing(t *testing.T) {
	p := groupPlanner(erinListed())
	p.RoleDays = map[string][]string{"acme/cms#2036|erin|routed": {"2026-11-02"}, "acme/catalog#2037|erin|routed": {"2026-11-02"}}
	es := p.Plan(commentedBatch())
	if got := byRecipient(es); strings.Join(got["erin"], " ") != "acme/catalog#2037" || len(got) != 1 {
		t.Fatalf("erin comment-reviewed one PR of the batch: %v (%s)", got, recipients(es))
	}
	for _, e := range es {
		if e.Role == "moved-on" || strings.Contains(e.Why, "re-routed") {
			t.Fatalf("moved on: %+v", e)
		}
	}
	// Without the comment review she missed it: it moves on, as today.
	p = groupPlanner(erinListed())
	p.RoleDays = map[string][]string{"acme/cms#2036|erin|routed": {"2026-11-02"}, "acme/catalog#2037|erin|routed": {"2026-11-02"}}
	if got := byRecipient(p.Plan(groupPRs()[:2])); len(got["erin"]) != 0 {
		t.Fatalf("erin missed it: %v", got)
	}
}

func TestNoForwardRotationBatchCommentReviewIsActing(t *testing.T) {
	setup := func() *Planner {
		p := groupPlanner(erinListed())
		p.RoleDays = map[string][]string{"acme/cms#2036|erin|routed": {"2026-11-02"}, "acme/catalog#2037|erin|routed": {"2026-11-02"}}
		p.Teams = map[string][]string{"sigma": {"bob", "carol", "erin"}}
		p.Rotations = map[string]*Rotation{"sigma": {Team: "sigma", Tag: "#team-sigma", Done: map[string]int{"erin": 2}, Needing: 3}}
		return p
	}
	rot := func(prs []PlanPR) []PlanPR {
		for i := range prs {
			prs[i].Rotation = "sigma"
		}
		return prs
	}
	es := setup().Plan(rot(commentedBatch()))
	if got := byRecipient(es); strings.Join(got["erin"], " ") != "acme/catalog#2037" || len(got) != 1 {
		t.Fatalf("rotation: erin comment-reviewed one PR of the batch: %v (%s)", got, recipients(es))
	}
	if got := byRecipient(setup().Plan(rot(groupPRs()[:2]))); len(got["erin"]) != 0 || len(got) != 1 {
		t.Fatalf("rotation: erin missed it: %v", got)
	}
}

// Guards, unchanged: bob reviewed it but is away, declined it, or unmapped → routed as today (carol).
func TestNoForwardGuardsDropOutAsToday(t *testing.T) {
	mk := func() PlanPR {
		pr := oldPR()
		pr.Facts.Reviews = []Review{rv("bob", "COMMENTED", at(27, 9))}
		pr.Facts.LastCommitAt = at(28, 9)
		return pr
	}
	p := backoffPlanner(bobMissed)
	p.Away = func(l string) bool { return l == "bob" }
	if got := recipients(p.Plan([]PlanPR{mk()})); !strings.HasPrefix(got, "carol/routed") {
		t.Fatalf("bob away: %s", got)
	}
	p = backoffPlanner(bobMissed)
	p.NotMe = map[string]bool{"acme/catalog#50|bob": true}
	if got := recipients(p.Plan([]PlanPR{mk()})); !strings.HasPrefix(got, "carol/routed") {
		t.Fatalf("bob declined: %s", got)
	}
	p = backoffPlanner(bobMissed)
	p.People = people("carol", "admin-login")
	if got := recipients(p.Plan([]PlanPR{mk()})); !strings.HasPrefix(got, "carol/routed") {
		t.Fatalf("bob unmapped: %s", got)
	}
}

// An explicit request to someone who never reviewed it, missed: routed as today, even when someone else commented
// earlier (dana's comment isn't in the named chain: the request is).
func TestNoForwardRequestToANonReviewerStillRoutes(t *testing.T) {
	pr := oldPR()
	pr.Facts.Requested = []string{"bob"}
	if got := recipients(backoffPlanner(bobMissed).Plan([]PlanPR{pr})); got != "carol/backup,bob/moved-on" {
		t.Fatalf("request to bob, who never reviewed, missed: %s", got)
	}
}

// An ack by someone who can't be told (away) doesn't undo the rule: the chain the acker would have led still keeps
// bob, the reviewer, rather than telling nobody.
func TestNoForwardAckerAwayStillKeepsTheReviewer(t *testing.T) {
	pr := oldPR()
	pr.Facts.Reviews = []Review{rv("bob", "COMMENTED", at(27, 9))}
	pr.Facts.LastCommitAt = at(28, 9)
	p := backoffPlanner(bobMissed)
	p.Acked = map[string]time.Time{"acme/catalog#50|carol": time.Date(2026, 11, 2, 21, 0, 0, 0, time.UTC)}
	p.Away = func(l string) bool { return l == "carol" }
	stays(t, p, p.Plan([]PlanPR{pr}), "bob", "comment-addressed")
}
