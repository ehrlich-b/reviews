package nag

import (
	"strings"
	"testing"
)

// NAG_TEAMS_OFF lists teams left out of team routing: sam, on sigma only, routes as
// today, and so does an author whose only shared team with someone is off.
func TestTeamsOffRoutesAsToday(t *testing.T) {
	pr := oldPRn(50)
	pr.Facts.Author = "sam"
	p := teamPlanner(6, 7)
	if got := recipients(p.Plan([]PlanPR{pr})); got != "xo/routed" {
		t.Fatalf("sigma on: %s, want xo (sam's teammate, who also owes the most)", got)
	}
	// yu owes the most with xo gone; xo is sam's sigma teammate. With sigma on, xo is first; off, yu is.
	p = teamPlanner(6, 7)
	p.NotMe = map[string]bool{}
	p.Router.Reviewed["xo"] = 5
	if got := recipients(p.Plan([]PlanPR{pr})); got != "xo/routed" {
		t.Fatalf("sigma on: %s, want xo, sam's teammate", got)
	}
	p = teamPlanner(6, 7)
	p.Router.Reviewed["xo"] = 5
	p.TeamsOff = ParseTeamsOff(" SIGMA , nope")
	es := p.Plan([]PlanPR{pr})
	if got := recipients(es); got != "yu/routed" || strings.Contains(es[0].Why, "teammate") {
		t.Fatalf("sigma off: %s %q, want yu as today (owes 6, xo 5)", got, es[0].Why)
	}
}
