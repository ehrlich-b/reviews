package nag

import (
	"strings"
	"testing"
	"time"
)

// Reviewer precedence inside a team rotation: listed today, then the earlier stack
// reviewer on the team, then an earlier day's holder, then the rotation's fair share. xavier approved layer 1;
// rotation work done: xavier 2, yara 1, zane 0 (even 1.0, so xavier is over the team's guard, which an earlier
// reviewer is exempt from).
func rotationStackPlanner() *Planner {
	p := stackPlanner(6)
	p.Teams = map[string][]string{"sigma": {"xavier", "yara", "zane"}}
	p.Rotations = map[string]*Rotation{"sigma": {Team: "sigma", Tag: "#team-sigma", Done: map[string]int{"xavier": 2, "yara": 1}, Needing: 3}}
	return p
}

func rotationLayer(n int) PlanPR {
	pr := layer(n)
	pr.Rotation = "sigma"
	return pr
}

func TestRotationEarlierStackReviewerBeforeAnEarlierDayHolder(t *testing.T) {
	setup := func() *Planner {
		p := rotationStackPlanner()
		p.Listings = map[string][]string{"acme/catalog#61|yara": {"2026-11-02"}}
		p.RoleDays = map[string][]string{"acme/catalog#61|yara|routed": {"2026-11-02"}}
		p.GroupReviews = map[string][]Review{"acme/catalog#61": {{Login: "yara", State: "COMMENTED", At: time.Date(2026, 11, 2, 21, 0, 0, 0, time.UTC)}}}
		return p
	}
	p := setup()
	p.EarlierReviews, p.Listings, p.RoleDays, p.GroupReviews = nil, map[string][]string{}, map[string][]string{}, nil
	if es := p.Plan([]PlanPR{rotationLayer(61)}); recipients(es) != "zane/routed" || es[0].Rotation != "#team-sigma" {
		t.Fatalf("fixture: the rotation alone gives it to zane (least done): %s", recipients(es))
	}
	p = setup()
	p.EarlierReviews = nil
	if got := recipients(p.Plan([]PlanPR{rotationLayer(61)})); got != "yara/routed" {
		t.Fatalf("no earlier reviewer: the holder from Monday keeps it: %s", got)
	}
	p = setup()
	es := p.Plan([]PlanPR{rotationLayer(61)})
	if got := recipients(es); got != "xavier/routed" || es[0].Earlier != "you reviewed catalog#60 in this stack" ||
		!strings.HasPrefix(es[0].Why, "earlier reviewer: approved catalog#60") {
		t.Fatalf("earlier stack reviewer vs a holder from Monday: %s (%s) note %q, want xavier over the team guard", got, es[0].Why, es[0].Earlier)
	}
}

func TestRotationListedTodayKeepsItOverAnEarlierReviewer(t *testing.T) {
	p := rotationStackPlanner()
	p.Listings = map[string][]string{"acme/catalog#61|yara": {"2026-11-03"}}
	p.RoleDays = map[string][]string{"acme/catalog#61|yara|routed": {"2026-11-03"}}
	if got := recipients(p.Plan([]PlanPR{rotationLayer(61)})); got != "yara/routed" {
		t.Fatalf("listed to yara today: %s, want yara", got)
	}
}

// One cap across rotation and general work: zane was routed catalog#50 (L, 3 units) by the general router earlier
// today, so the rotation's M batch (2 units) would take him past RoutedCap = 4: it goes to yara, the next by fair
// share, and /nag says why. Without that general work it's zane's.
func TestRotationCapCountsGeneralWorkHandedToday(t *testing.T) {
	setup := func(general bool) *Planner {
		p := rotationStackPlanner()
		p.EarlierReviews = nil
		p.PRLines = func(pk string) int {
			if pk == "acme/catalog#50" {
				return 900
			}
			return 0
		}
		if general {
			p.Listings = map[string][]string{"acme/catalog#50|zane": {"2026-11-03"}}
			p.RoleDays = map[string][]string{"acme/catalog#50|zane|routed": {"2026-11-03"}}
		}
		return p
	}
	pr := rotationLayer(61)
	pr.Lines = 300 // M: 2 units
	if got := recipients(setup(false).Plan([]PlanPR{pr})); got != "zane/routed" {
		t.Fatalf("fixture: no general work today, the rotation gives it to zane: %s", got)
	}
	p := setup(true)
	es := p.Plan([]PlanPR{pr})
	if got := recipients(es); got != "yara/routed" || !strings.Contains(es[0].Why, "skipped at today's cap: zane") {
		t.Fatalf("zane has 3 general units today: %s (%s), want yara with zane at the cap", got, es[0].Why)
	}
	if p.NewToday["yara"] != 2 || p.NewToday["zane"] != 3 {
		t.Fatalf("new today %v, want yara 2 (the rotation batch), zane 3 (the general one)", p.NewToday)
	}
}
