package nag

import (
	"strings"
	"testing"
	"time"
)

// Who a batch goes to, highest first: an explicit request or ask, the earlier stack reviewer,
// a batch held from an earlier day, teammates, everyone else. yara was listed layer 2 by Monday's digest and has acted
// on the batch since (a review on another of its PRs), so on Tuesday she holds it from an earlier day; xavier, who
// approved layer 1, comes first. (Live, yara's own review would make her an earlier reviewer too, and the most recent
// review goes first; here only xavier's is given, to test the order.) An acker stays first.
func TestEarlierReviewerBeforeEarlierDayHolder(t *testing.T) {
	setup := func() *Planner {
		p := stackPlanner(6)
		p.Listings = map[string][]string{"acme/catalog#61|yara": {"2026-11-02"}}
		p.RoleDays = map[string][]string{"acme/catalog#61|yara|routed": {"2026-11-02"}}
		p.GroupReviews = map[string][]Review{"acme/catalog#61": {{Login: "yara", State: "COMMENTED", At: time.Date(2026, 11, 2, 21, 0, 0, 0, time.UTC)}}}
		return p
	}
	p := setup()
	p.EarlierReviews = nil
	if got := recipients(p.Plan([]PlanPR{layer(61)})); got != "yara/routed" {
		t.Fatalf("fixture: without an earlier reviewer the holder keeps it: %s", got)
	}
	p = setup()
	es := p.Plan([]PlanPR{layer(61)})
	if got := recipients(es); got != "xavier/routed" || es[0].Earlier != "you reviewed catalog#60 in this stack" {
		t.Fatalf("earlier reviewer vs a holder from Monday: %s note %q, want xavier", got, es[0].Earlier)
	}
	p = setup()
	p.Acked = map[string]time.Time{"acme/catalog#61|yara": time.Date(2026, 11, 2, 20, 0, 0, 0, time.UTC)}
	if got := recipients(p.Plan([]PlanPR{layer(61)})); got != "yara/routed" {
		t.Fatalf("yara acked it: %s, want yara", got)
	}
}

// Someone a digest listed the batch to today keeps it at the next tick: the DM already went, and the earlier reviewer
// who turned up since doesn't take it from them the same day.
func TestListedTodayKeepsItOverAnEarlierReviewer(t *testing.T) {
	p := stackPlanner(6)
	p.Listings = map[string][]string{"acme/catalog#61|yara": {"2026-11-03"}}
	p.RoleDays = map[string][]string{"acme/catalog#61|yara|routed": {"2026-11-03"}}
	if got := recipients(p.Plan([]PlanPR{layer(61)})); got != "yara/routed" {
		t.Fatalf("listed to yara today: %s, want yara", got)
	}
}

// Someone no longer in the pool (no reviews in LoadWindow) isn't picked as an earlier reviewer: walt approved layer 1
// in August and has reviewed nothing since; layer 2 goes by the ranking.
func TestEarlierReviewerOutsideThePoolIsNotPicked(t *testing.T) {
	p := stackPlanner(6)
	p.People = people("xavier", "yara", "zane", "alice", "bob", "walt")
	p.EarlierReviews["acme/catalog#61"] = []Earlier{{Login: "walt", PR: "acme/catalog#60", State: "APPROVED", At: time.Date(2026, 11, 2, 16, 0, 0, 0, time.UTC), Via: "stack"}}
	if p.Router.InPool("walt") {
		t.Fatal("fixture: walt in the pool")
	}
	es := p.Plan([]PlanPR{layer(61)})
	if got := recipients(es); got != "yara/routed" || strings.Contains(es[0].Why, "earlier reviewer") {
		t.Fatalf("walt outside the pool: %s %q, want yara by the ranking", got, es[0].Why)
	}
}

// A listing someone declined says nothing about the rest of the stack: zane was listed layer 2 this morning and
// said "I can't review this"; layer 3 goes by the ranking, not to zane.
func TestDeclinedListingIsNoEarlierPick(t *testing.T) {
	p := stackPlanner(6)
	p.EarlierReviews = nil
	p.Listings = map[string][]string{"acme/catalog#61|zane": {"2026-11-03"}}
	p.NotMe = map[string]bool{"acme/catalog#61|zane": true}
	es := p.Plan([]PlanPR{layer(62)})
	if got := recipients(es); got != "yara/routed" || strings.Contains(es[0].Why, "earlier reviewer") {
		t.Fatalf("zane declined layer 2: %s %q, want yara", got, es[0].Why)
	}
}

// When the earlier-reviewer rule places someone who isn't the author's teammate, /nag's why doesn't claim the
// teammates were passed: zane (alice's teammate, the most recent earlier reviewer) is at today's cap, xavier (not on
// the team) takes it, and yara, alice's other teammate with room, was never tried. Without the rule, a spill note is
// still written when the ranking crosses teams.
func TestNoTeammatesPassedNoteOnAnEarlierPick(t *testing.T) {
	p := stackPlanner(6)
	p.Teams = map[string][]string{"cats": {"alice", "zane", "yara"}}
	p.EarlierReviews["acme/catalog#61"] = append(p.EarlierReviews["acme/catalog#61"],
		Earlier{Login: "zane", PR: "acme/catalog#60", State: "COMMENTED", At: tuesday2pm.Add(-4 * time.Hour), Via: "stack"})
	atCap(p, "zane")
	es := p.Plan([]PlanPR{layer(61)})
	if got := recipients(es); got != "xavier/routed" {
		t.Fatalf("got %s, want xavier", got)
	}
	if strings.Contains(es[0].Why, "teammates passed") || !strings.Contains(es[0].Why, "skipped at today's cap: zane") {
		t.Fatalf("why %q: no teammates-passed note when the earlier-reviewer rule placed them", es[0].Why)
	}
}

// An author on two teams: everyone on either team is a teammate, in today's order among themselves (xo, on blue,
// owes the most), and the why names the team they share. An author on an on team and an off team (sigma) counts
// only the on team: sam, on sigma with alice, is no teammate with sigma off.
func TestAuthorOnTwoTeams(t *testing.T) {
	p := teamPlanner(6, 7)
	p.Teams["blue"] = append(p.Teams["blue"], "alice")
	es := p.Plan([]PlanPR{oldPRn(50)})
	if got := recipients(es); got != "xo/routed" || !strings.HasPrefix(es[0].Why, "teammate (blue), ") {
		t.Fatalf("alice on red and blue: %s %q, want xo, teammate (blue)", got, es[0].Why)
	}
	r := p.Router.RankGroup(routePRs([]courtPR{{PlanPR: oldPRn(50)}}), nil, nil, nil)
	if strings.Join(logins(r), ",") != "xo,yu,tm1,tm2" {
		t.Fatalf("ranking %v: want all four teammates by what they owe", logins(r))
	}
	p = teamPlanner(6, 7)
	p.Teams["sigma"] = append(p.Teams["sigma"], "alice")
	p.TeamsOff = ParseTeamsOff("sigma")
	es = p.Plan([]PlanPR{oldPRn(50)})
	if got := recipients(es); got != "tm1/routed" || !strings.HasPrefix(es[0].Why, "teammate (red), ") {
		t.Fatalf("alice on red and off sigma: %s %q, want tm1 (red), not xo (sigma)", got, es[0].Why)
	}
}
